// Package files is the file exchange connector ("files"): CSV files in a
// folder, local or over SFTP, the way many enterprise systems (payroll,
// treasury, older ERPs) hand data over and take it in.
//
// An event is a new file: all its rows, in one payload. A file is read only
// once it has stopped changing for a while (settle), so a file still being
// uploaded is never read half-way; its position is its modification time,
// so a file is read once, in the order files arrived. Files are never moved
// or deleted: the sending system keeps its own housekeeping.
//
// A write is one file per record, named from the record's key: written
// under a temporary name and renamed, so the receiving system never sees
// half a file. A retried write that finds the same file returns it; a file
// of that name with other content is refused.
//
// Over SFTP the server's host key is required and checked on every
// connection; the secret is the user's password or private key.
package files

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/text/encoding/charmap"

	"github.com/fduser123-coding/turgon/pkg/compiler"
	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

// Name is the connector name this package implements.
const Name = "files"

// ErrBadFile marks a file that cannot become an event as it is: its sender
// must fix it (a missing column, an unreadable row, a file too large).
var ErrBadFile = errors.New("file cannot be read as an event")

// MaxFileBytes is the largest file read or written.
const MaxFileBytes = 64 << 20

// DefaultMaxEventBytes is the most JSON one event may carry. Events over
// 256 KiB are kept in Turgon's database rather than in Temporal (the
// engine's claim check), so a whole export fits; a larger one is refused
// with the reason, never read in part or skipped. Split divides a file into
// several events instead.
const DefaultMaxEventBytes = 32 << 20

// MaxParts is the most events Split makes of one file.
const MaxParts = 999

// With Split, a part's position is splitMark plus its file's modification
// time in milliseconds times splitScale, plus its number among the parts of
// all the files modified in that millisecond (in name order); the last of
// them takes the millisecond's last position. splitMark
// sets these apart from the positions the first release stored
// (microseconds*1000+part, at or above splitFloor) and from whole-file
// positions (microseconds, below splitFloor).
const (
	splitScale = 1_000_000
	splitMark  = int64(1) << 62
	splitFloor = int64(100_000_000_000_000_000)
)

// Config is Connection.spec.config.
type Config struct {
	// Location is where the folders are: a local path, or sftp://host[:port]
	// with User and HostKey.
	Location string `json:"location"`
	User     string `json:"user,omitempty"`
	// HostKey is the SFTP server's public key, as in known_hosts
	// ("ssh-ed25519 AAAA..."): required over SFTP.
	HostKey string `json:"hostKey,omitempty"`
	// Settle is how long a file must be unchanged before it is read
	// (default 10s).
	Settle string `json:"settle,omitempty"`
	// MaxEventBytes caps an event (default 32 MiB, at most 64 MiB).
	MaxEventBytes int                  `json:"maxEventBytes,omitempty"`
	Events        map[string]Event     `json:"events,omitempty"`
	Operations    map[string]Operation `json:"operations,omitempty"`
}

// Format is how a CSV file is written or read.
type Format struct {
	// Delimiter is one character (default ";", as in Italian exports).
	Delimiter string `json:"delimiter,omitempty"`
	// Encoding is utf-8 (default) or windows-1252 (also latin1).
	Encoding string `json:"encoding,omitempty"`
	// Columns names the fields; with Header, a read file's first row must
	// hold them (in any order), and a written file starts with them.
	Columns []string `json:"columns"`
	Header  bool     `json:"header,omitempty"`
}

// Event reads new files in a folder.
type Event struct {
	Format
	Dir string `json:"dir"`
	// Pattern selects files by name (default *.csv).
	Pattern string `json:"pattern,omitempty"`
	// Split makes an event of every Split rows (a run each) instead of one
	// of the whole file; each carries its part and the number of parts.
	// Turning it on or off later keeps the place: the files read so far
	// are not read again (a file modified in the same millisecond as the
	// last one read may be skipped).
	Split int `json:"split,omitempty"`
}

// Operation writes a record to a file of its own.
type Operation struct {
	Format
	Dir string `json:"dir"`
	// Key is the payload field the file is named after: <key>.csv.
	Key string `json:"key"`
	// Rows is the payload field holding the rows (an array of objects);
	// without it the payload itself is the one row.
	Rows string `json:"rows,omitempty"`
}

var (
	nameRE  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,200}$`)
	fieldRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,99}$`)
)

func checkDir(d string) error {
	if d == "" || strings.Contains(d, "..") || strings.ContainsAny(d, "\x00\\") {
		return fmt.Errorf("folder %q must be a plain relative path without ..", d)
	}
	if path.IsAbs(d) {
		return fmt.Errorf("folder %q must be relative to the location", d)
	}
	return nil
}

func (f Format) validate() error {
	if len([]rune(f.delim())) != 1 {
		return errors.New("delimiter must be one character")
	}
	switch strings.ToLower(f.Encoding) {
	case "", "utf-8", "utf8", "windows-1252", "cp1252", "latin1", "iso-8859-1":
	default:
		return fmt.Errorf("encoding %q: utf-8 or windows-1252", f.Encoding)
	}
	if len(f.Columns) == 0 {
		return errors.New("columns are required")
	}
	for _, c := range f.Columns {
		if !fieldRE.MatchString(c) {
			return fmt.Errorf("column %q is not a plain field name", c)
		}
	}
	return nil
}

func (f Format) delim() string {
	if f.Delimiter == "" {
		return ";"
	}
	return f.Delimiter
}

func (f Format) cp1252() bool {
	switch strings.ToLower(f.Encoding) {
	case "windows-1252", "cp1252", "latin1", "iso-8859-1":
		return true
	}
	return false
}

func (c Config) validate() error {
	if c.Location == "" {
		return errors.New("location is required")
	}
	if strings.HasPrefix(c.Location, "sftp://") {
		if c.User == "" || c.HostKey == "" {
			return errors.New("sftp needs user and hostKey (the server's key, as in known_hosts)")
		}
		if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(c.HostKey)); err != nil {
			return fmt.Errorf("hostKey: %w", err)
		}
	} else if !filepath.IsAbs(c.Location) {
		return errors.New("a local location must be an absolute path")
	}
	if c.Settle != "" {
		if _, err := time.ParseDuration(c.Settle); err != nil {
			return fmt.Errorf("settle: %w", err)
		}
	}
	if c.MaxEventBytes < 0 || c.MaxEventBytes > 64<<20 {
		return errors.New("maxEventBytes must be at most 67108864 (64 MiB)")
	}
	for name, e := range c.Events {
		if err := checkDir(e.Dir); err != nil {
			return fmt.Errorf("event %s: %w", name, err)
		}
		if _, err := path.Match(e.pattern(), "x"); err != nil {
			return fmt.Errorf("event %s: pattern: %w", name, err)
		}
		if err := e.Format.validate(); err != nil {
			return fmt.Errorf("event %s: %w", name, err)
		}
		if e.Split < 0 {
			return fmt.Errorf("event %s: split must be a number of rows", name)
		}
	}
	for name, op := range c.Operations {
		if err := checkDir(op.Dir); err != nil {
			return fmt.Errorf("operation %s: %w", name, err)
		}
		if !fieldRE.MatchString(op.Key) || (op.Rows != "" && !fieldRE.MatchString(op.Rows)) {
			return fmt.Errorf("operation %s: key and rows must be plain field names", name)
		}
		if err := op.Format.validate(); err != nil {
			return fmt.Errorf("operation %s: %w", name, err)
		}
	}
	return nil
}

func (e Event) pattern() string {
	if e.Pattern == "" {
		return "*.csv"
	}
	return e.Pattern
}

// store is a folder tree: local or over SFTP.
type store interface {
	ReadDir(dir string) ([]fs.FileInfo, error)
	ReadFile(name string) ([]byte, error)
	// WriteNew writes a file under a temporary name and renames it into
	// place; it fails if the name is taken.
	WriteNew(name string, data []byte) error
	Close() error
}

type localStore struct{ root string }

func (l localStore) abs(name string) string { return filepath.Join(l.root, filepath.FromSlash(name)) }

func (l localStore) ReadDir(dir string) ([]fs.FileInfo, error) {
	ents, err := os.ReadDir(l.abs(dir))
	if err != nil {
		return nil, err
	}
	out := make([]fs.FileInfo, 0, len(ents))
	for _, e := range ents {
		if fi, err := e.Info(); err == nil {
			out = append(out, fi)
		}
	}
	return out, nil
}

func (l localStore) ReadFile(name string) ([]byte, error) { return readLimited(os.Open(l.abs(name))) }

func (l localStore) WriteNew(name string, data []byte) error {
	tmp := l.abs(path.Join(path.Dir(name), ".turgon-"+path.Base(name)+".part"))
	if err := os.WriteFile(tmp, data, 0o640); err != nil {
		return err
	}
	// A hard link fails if the name is taken, unlike a rename.
	if err := os.Link(tmp, l.abs(name)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Remove(tmp)
}

func (localStore) Close() error { return nil }

func readLimited(f io.ReadCloser, err error) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
	if err == nil && len(data) > MaxFileBytes {
		return nil, fmt.Errorf("%w: the file is over %d MiB", writeguard.ErrInvalid, MaxFileBytes>>20)
	}
	return data, err
}

type sftpStore struct {
	ssh  *ssh.Client
	sftp *sftp.Client
	root string
}

func (s *sftpStore) abs(name string) string { return path.Join(s.root, name) }

func (s *sftpStore) ReadDir(dir string) ([]fs.FileInfo, error) { return s.sftp.ReadDir(s.abs(dir)) }

func (s *sftpStore) ReadFile(name string) ([]byte, error) {
	return readLimited(s.sftp.Open(s.abs(name)))
}

func (s *sftpStore) WriteNew(name string, data []byte) error {
	tmp := s.abs(path.Join(path.Dir(name), ".turgon-"+path.Base(name)+".part"))
	f, err := s.sftp.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// SFTP's rename (version 3) fails when the target exists.
	if err := s.sftp.Rename(tmp, s.abs(name)); err != nil {
		_ = s.sftp.Remove(tmp)
		return err
	}
	return nil
}

func (s *sftpStore) Close() error {
	s.sftp.Close()
	return s.ssh.Close()
}

func dialSFTP(ctx context.Context, c Config, secret string) (*sftpStore, error) {
	u := strings.TrimPrefix(c.Location, "sftp://")
	host, root, _ := strings.Cut(u, "/")
	if !strings.Contains(host, ":") {
		host += ":22"
	}
	want, _, _, _, err := ssh.ParseAuthorizedKey([]byte(c.HostKey))
	if err != nil {
		return nil, err
	}
	var auth ssh.AuthMethod
	if strings.Contains(secret, "PRIVATE KEY") {
		signer, err := ssh.ParsePrivateKey([]byte(secret))
		if err != nil {
			return nil, errors.New("the secret looks like a private key but cannot be read")
		}
		auth = ssh.PublicKeys(signer)
	} else {
		auth = ssh.Password(secret)
	}
	cfg := &ssh.ClientConfig{User: c.User, Auth: []ssh.AuthMethod{auth}, Timeout: 20 * time.Second,
		HostKeyCallback: ssh.FixedHostKey(want), HostKeyAlgorithms: []string{want.Type()}}
	d := net.Dialer{Timeout: 20 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	cc, chans, reqs, err := ssh.NewClientConn(conn, host, cfg)
	if err != nil {
		conn.Close()
		return nil, err
	}
	sc := ssh.NewClient(cc, chans, reqs)
	sf, err := sftp.NewClient(sc)
	if err != nil {
		sc.Close()
		return nil, err
	}
	if root == "" {
		root = "."
	} else {
		root = "/" + root
	}
	return &sftpStore{ssh: sc, sftp: sf, root: root}, nil
}

// Factory builds the connector.
func Factory(ctx context.Context, cfg compiler.ConnectorConfig, secrets connector.SecretResolver) (connector.Instance, error) {
	var c Config
	if len(cfg.Config) > 0 {
		if err := json.Unmarshal(cfg.Config, &c); err != nil {
			return nil, fmt.Errorf("files %s: config: %w", cfg.Endpoint, err)
		}
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("files %s: %w", cfg.Endpoint, err)
	}
	if !strings.HasPrefix(c.Location, "sftp://") {
		return New(localStore{root: c.Location}, c), nil
	}
	secret, err := secrets.Resolve(ctx, cfg.SecretRef)
	if err != nil {
		return nil, fmt.Errorf("files %s: %w", cfg.Endpoint, err)
	}
	conn := New(nil, c)
	conn.dial = func(ctx context.Context) (store, error) { return dialSFTP(ctx, c, secret) }
	return conn, nil
}

// Conn is a connector instance.
type Conn struct {
	cfg    Config
	settle time.Duration
	now    func() time.Time

	mu   sync.Mutex
	st   store
	dial func(ctx context.Context) (store, error)
}

// New uses a store (nil: dial on first use).
func New(st store, c Config) *Conn {
	settle := 10 * time.Second
	if c.Settle != "" {
		settle, _ = time.ParseDuration(c.Settle)
	}
	return &Conn{cfg: c, settle: settle, now: time.Now, st: st}
}

var (
	_ connector.Instance   = (*Conn)(nil)
	_ connector.Source     = (*Conn)(nil)
	_ connector.Checker    = (*Conn)(nil)
	_ writeguard.Confirmer = (*Conn)(nil)
)

func (c *Conn) maxEvent() int {
	if c.cfg.MaxEventBytes > 0 {
		return c.cfg.MaxEventBytes
	}
	return DefaultMaxEventBytes
}

func (c *Conn) store(ctx context.Context) (store, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.st != nil {
		return c.st, nil
	}
	st, err := c.dial(ctx)
	if err != nil {
		return nil, fmt.Errorf("files: %w", err)
	}
	c.st = st
	return st, nil
}

// drop forgets a store after an error, so the next call reconnects.
func (c *Conn) drop(st store) {
	if c.dial == nil {
		return
	}
	c.mu.Lock()
	if c.st == st {
		c.st = nil
		_ = st.Close()
	}
	c.mu.Unlock()
}

func (c *Conn) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.st != nil {
		_ = c.st.Close()
	}
}

// Poll reads files that settled after a position (a modification time in
// microseconds).
func (c *Conn) Poll(ctx context.Context, event string, after int64, limit int) ([]connector.Event, error) {
	e, ok := c.cfg.Events[event]
	if !ok {
		return nil, fmt.Errorf("files: event %s is not configured on this connection", event)
	}
	st, err := c.store(ctx)
	if err != nil {
		return nil, err
	}
	infos, err := st.ReadDir(e.Dir)
	if err != nil {
		c.drop(st)
		return nil, fmt.Errorf("files: list %s: %w", e.Dir, err)
	}
	cutoff := c.now().Add(-c.settle)
	after = e.convertCursor(after)
	var matching []fs.FileInfo
	for _, fi := range infos {
		if fi.IsDir() || strings.HasPrefix(fi.Name(), ".") {
			continue
		}
		if ok, _ := path.Match(e.pattern(), fi.Name()); !ok {
			continue
		}
		matching = append(matching, fi)
	}
	sort.Slice(matching, func(i, j int) bool {
		if !matching[i].ModTime().Equal(matching[j].ModTime()) {
			return matching[i].ModTime().Before(matching[j].ModTime())
		}
		return matching[i].Name() < matching[j].Name()
	})
	if e.Split > 0 {
		return c.pollSplit(st, e, event, matching, after, limit, cutoff)
	}
	var ready []fs.FileInfo
	for _, fi := range matching {
		if fi.ModTime().UnixMicro() <= after || fi.ModTime().After(cutoff) {
			continue
		}
		ready = append(ready, fi)
	}
	// A file cut off by the limit must not share its position with one
	// that was read: stop before a tie.
	var out []connector.Event
	for i, fi := range ready {
		if len(out) == limit {
			break
		}
		if i+1 < len(ready) && len(out)+1 == limit && ready[i+1].ModTime().Equal(fi.ModTime()) && len(out) > 0 {
			break
		}
		data, err := st.ReadFile(path.Join(e.Dir, fi.Name()))
		if err != nil {
			c.drop(st)
			return nil, fmt.Errorf("files: read %s: %w", fi.Name(), err)
		}
		rows, err := e.Format.parse(data)
		if err != nil {
			return nil, fmt.Errorf("files: %s: %w", fi.Name(), err)
		}
		pos := fi.ModTime().UnixMicro()
		body, err := json.Marshal(map[string]any{"file": fi.Name(), "modified": fi.ModTime().UTC().Format(time.RFC3339Nano),
			"size": fi.Size(), "count": len(rows), "rows": rows})
		if err != nil {
			return nil, err
		}
		if max := c.maxEvent(); len(body) > max {
			return nil, fmt.Errorf("%w: %s holds %d rows, %.1f MiB as an event, over the %.1f MiB one may carry: split the export (by company or period) so each file stays under it",
				ErrBadFile, fi.Name(), len(rows), float64(len(body))/(1<<20), float64(max)/(1<<20))
		}
		out = append(out, connector.Event{ID: fi.Name() + "@" + strconv.FormatInt(pos, 10), Position: pos, Name: event, Payload: body})
	}
	return out, nil
}

// convertCursor reads a position stored before Split was turned on or off,
// or by the release that numbered split parts differently, in the current
// scale. When in doubt it reads again rather than skip: a part read again
// has the same event ID, so it starts no second run.
func (e Event) convertCursor(after int64) int64 {
	switch {
	case e.Split > 0 && after >= splitMark:
		return after
	case e.Split > 0 && after >= splitFloor:
		// The previous release's microseconds*1000+part: read that
		// millisecond's files again.
		return splitMark + (after/1_000_000)*splitScale - 1
	case e.Split > 0 && after > 0:
		// Microseconds, whole files: everything in that millisecond was read.
		return splitMark + (after/1000)*splitScale + splitScale - 1
	case e.Split == 0 && after >= splitMark:
		return ((after-splitMark)/splitScale)*1000 + 999
	case e.Split == 0 && after >= splitFloor:
		return after / 1000
	}
	return after
}

// pollSplit reads files as events of Split rows each. The files modified
// in one millisecond are read together, in one poll (a limit is not cut
// inside them), and their parts numbered in name order: the cursor then
// never stops inside a millisecond, so no file arriving or leaving there
// can move a part below it.
func (c *Conn) pollSplit(st store, e Event, event string, files []fs.FileInfo, after int64, limit int, cutoff time.Time) ([]connector.Event, error) {
	var out []connector.Event
	for i := 0; i < len(files); {
		// A time before 1970 counts as 1970: below it, a position would
		// read as the first release's format.
		ms := max(files[i].ModTime().UnixMilli(), 0)
		j := i
		for j < len(files) && max(files[j].ModTime().UnixMilli(), 0) == ms {
			j++
		}
		group := files[i:j]
		i = j
		base := splitMark + ms*splitScale
		if base+splitScale-1 <= after {
			continue // read already
		}
		if group[len(group)-1].ModTime().After(cutoff) {
			break // still being written: wait for the whole millisecond
		}
		if len(out) >= limit {
			break
		}
		var offset int64
		var events []connector.Event
		for _, fi := range group {
			data, err := st.ReadFile(path.Join(e.Dir, fi.Name()))
			if err != nil {
				c.drop(st)
				return nil, fmt.Errorf("files: read %s: %w", fi.Name(), err)
			}
			rows, err := e.Format.parse(data)
			if err != nil {
				return nil, fmt.Errorf("files: %s: %w", fi.Name(), err)
			}
			parts, err := c.parts(e, event, fi, rows, base+offset)
			if err != nil {
				return nil, err
			}
			offset += int64(len(parts))
			if offset >= splitScale {
				return nil, fmt.Errorf("%w: the files modified at %s in %s make more than %d parts: raise split",
					ErrBadFile, fi.ModTime().UTC().Format(time.RFC3339Nano), e.Dir, splitScale-1)
			}
			events = append(events, parts...)
		}
		// The millisecond's last part ends it: once it is read, the cursor
		// is past the millisecond, and a file that turns up in it later
		// cannot renumber what was read.
		events[len(events)-1].Position = base + splitScale - 1
		if after >= base && after < base+splitScale-1 {
			// The cursor stopped inside this millisecond (a run that could
			// not start): its parts may be numbered differently now, so
			// all of them are read again, none placed before the cursor.
			// Their IDs are the same, so those already started are not
			// started twice.
			for _, ev := range events {
				ev.Position = max(ev.Position, after)
				out = append(out, ev)
			}
			continue
		}
		for _, ev := range events {
			if ev.Position > after {
				out = append(out, ev)
			}
		}
	}
	return out, nil
}

// parts makes the events of a split file whose first part is at base.
func (c *Conn) parts(e Event, event string, fi fs.FileInfo, rows []map[string]string, base int64) ([]connector.Event, error) {
	n := (len(rows) + e.Split - 1) / e.Split
	if n == 0 {
		n = 1 // an empty file is still one event: its sender said "nothing"
	}
	if n > MaxParts {
		return nil, fmt.Errorf("%w: %s has %d rows, %d parts of %d: at most %d parts; raise split", ErrBadFile, fi.Name(), len(rows), n, e.Split, MaxParts)
	}
	var out []connector.Event
	for k := 0; k < n; k++ {
		pos := base + int64(k)
		chunk := rows[min(k*e.Split, len(rows)):min((k+1)*e.Split, len(rows))]
		body, err := json.Marshal(map[string]any{"file": fi.Name(), "modified": fi.ModTime().UTC().Format(time.RFC3339Nano),
			"size": fi.Size(), "part": k + 1, "parts": n, "totalRows": len(rows), "count": len(chunk), "rows": chunk})
		if err != nil {
			return nil, err
		}
		if max := c.maxEvent(); len(body) > max {
			return nil, fmt.Errorf("%w: part %d of %s is %.1f MiB as an event, over the %.1f MiB one may carry: lower split", ErrBadFile, k+1, fi.Name(), float64(len(body))/(1<<20), float64(max)/(1<<20))
		}
		out = append(out, connector.Event{ID: fmt.Sprintf("%s@%d#%d", fi.Name(), fi.ModTime().UnixMicro(), k+1), Position: pos, Name: event, Payload: body})
	}
	return out, nil
}

// parse reads a CSV file's rows as objects named by the columns.
func (f Format) parse(data []byte) ([]map[string]string, error) {
	if f.cp1252() {
		dec, err := charmap.Windows1252.NewDecoder().Bytes(data)
		if err != nil {
			return nil, err
		}
		data = dec
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	r := csv.NewReader(bytes.NewReader(data))
	r.Comma = []rune(f.delim())[0]
	r.FieldsPerRecord = -1
	recs, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("%w: not a %q-separated file: %v", ErrBadFile, f.delim(), err)
	}
	cols := f.Columns
	if f.Header {
		if len(recs) == 0 {
			return nil, fmt.Errorf("%w: the header row is missing", ErrBadFile)
		}
		idx := map[string]int{}
		for i, h := range recs[0] {
			idx[strings.TrimSpace(h)] = i
		}
		order := make([]int, len(cols))
		for i, c := range cols {
			j, ok := idx[c]
			if !ok {
				return nil, fmt.Errorf("%w: the header has no column %s", ErrBadFile, c)
			}
			order[i] = j
		}
		out := make([]map[string]string, 0, len(recs)-1)
		for n, rec := range recs[1:] {
			row := map[string]string{}
			for i, c := range cols {
				if order[i] >= len(rec) {
					return nil, fmt.Errorf("%w: row %d has %d fields", ErrBadFile, n+2, len(rec))
				}
				row[c] = rec[order[i]]
			}
			out = append(out, row)
		}
		return out, nil
	}
	out := make([]map[string]string, 0, len(recs))
	for n, rec := range recs {
		if len(rec) < len(cols) {
			return nil, fmt.Errorf("%w: row %d has %d fields, not %d", ErrBadFile, n+1, len(rec), len(cols))
		}
		row := map[string]string{}
		for i, c := range cols {
			row[c] = rec[i]
		}
		out = append(out, row)
	}
	return out, nil
}

// render writes rows as a CSV file.
func (f Format) render(rows []map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	w.Comma = []rune(f.delim())[0]
	w.UseCRLF = true // what Windows-side systems expect
	if f.Header {
		_ = w.Write(f.Columns)
	}
	for _, row := range rows {
		rec := make([]string, len(f.Columns))
		for i, c := range f.Columns {
			rec[i] = cell(row[c])
		}
		if err := w.Write(rec); err != nil {
			return nil, err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, err
	}
	if !f.cp1252() {
		return buf.Bytes(), nil
	}
	out, err := charmap.Windows1252.NewEncoder().Bytes(buf.Bytes())
	if err != nil {
		return nil, fmt.Errorf("%w: a value cannot be written in windows-1252: %v", writeguard.ErrInvalid, err)
	}
	return out, nil
}

func cell(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case json.Number:
		return t.String()
	case bool:
		return strconv.FormatBool(t)
	default:
		b, _ := json.Marshal(t)
		return string(b)
	}
}

func (c *Conn) operation(name string) (Operation, error) {
	op, ok := c.cfg.Operations[name]
	if !ok {
		return Operation{}, fmt.Errorf("files: operation %q is not configured on this connection", name)
	}
	return op, nil
}

// file is the name and content a write produces.
func (op Operation) file(payload json.RawMessage) (string, []byte, error) {
	var in map[string]any
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	if err := dec.Decode(&in); err != nil {
		return "", nil, fmt.Errorf("%w: payload must be a JSON object: %v", writeguard.ErrInvalid, err)
	}
	key := cell(in[op.Key])
	if !nameRE.MatchString(key) || strings.HasPrefix(key, ".") {
		return "", nil, fmt.Errorf("%w: %s %q cannot name a file (letters, digits, . _ -)", writeguard.ErrInvalid, op.Key, key)
	}
	rows := []map[string]any{in}
	if op.Rows != "" {
		list, ok := in[op.Rows].([]any)
		if !ok {
			return "", nil, fmt.Errorf("%w: %s must be an array of rows", writeguard.ErrInvalid, op.Rows)
		}
		rows = rows[:0]
		for _, x := range list {
			r, ok := x.(map[string]any)
			if !ok {
				return "", nil, fmt.Errorf("%w: each of %s must be an object", writeguard.ErrInvalid, op.Rows)
			}
			rows = append(rows, r)
		}
	}
	data, err := op.Format.render(rows)
	if err != nil {
		return "", nil, err
	}
	if len(data) > MaxFileBytes {
		return "", nil, fmt.Errorf("%w: the file would be over %d MiB", writeguard.ErrInvalid, MaxFileBytes>>20)
	}
	return path.Join(op.Dir, key+".csv"), data, nil
}

func result(name string, data []byte) (json.RawMessage, error) {
	return json.Marshal(map[string]any{"file": name, "bytes": len(data)})
}

// Simulate renders the file, and checks its name is free or holds the same.
func (c *Conn) Simulate(ctx context.Context, name string, payload json.RawMessage) (json.RawMessage, error) {
	op, err := c.operation(name)
	if err != nil {
		return nil, err
	}
	fname, data, err := op.file(payload)
	if err != nil {
		return nil, err
	}
	st, err := c.store(ctx)
	if err != nil {
		return nil, err
	}
	if old, err := st.ReadFile(fname); err == nil && !bytes.Equal(old, data) {
		return nil, fmt.Errorf("%w: %s already exists with other content", writeguard.ErrInvalid, fname)
	}
	return json.Marshal(map[string]any{"mode": "render", "file": fname, "bytes": len(data), "preview": preview(data)})
}

func preview(data []byte) string {
	const max = 2048
	if len(data) > max {
		return string(data[:max]) + "…"
	}
	return string(data)
}

// Commit writes the file.
func (c *Conn) Commit(ctx context.Context, name, _ string, payload json.RawMessage) (json.RawMessage, error) {
	op, err := c.operation(name)
	if err != nil {
		return nil, err
	}
	fname, data, err := op.file(payload)
	if err != nil {
		return nil, err
	}
	st, err := c.store(ctx)
	if err != nil {
		return nil, err
	}
	if err := st.WriteNew(fname, data); err != nil {
		// Taken: a retry of this write returns the file it wrote.
		if old, rerr := st.ReadFile(fname); rerr == nil {
			if bytes.Equal(old, data) {
				return result(fname, data)
			}
			return nil, fmt.Errorf("%w: %s already exists with other content", writeguard.ErrInvalid, fname)
		}
		c.drop(st)
		return nil, fmt.Errorf("files: write %s: %w", fname, err)
	}
	return result(fname, data)
}

// Confirm reads a written file back.
func (c *Conn) Confirm(ctx context.Context, _ string, res json.RawMessage) error {
	var r struct {
		File  string `json:"file"`
		Bytes int    `json:"bytes"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return err
	}
	st, err := c.store(ctx)
	if err != nil {
		return err
	}
	data, err := st.ReadFile(r.File)
	if err != nil {
		return fmt.Errorf("%s not found: %w", r.File, err)
	}
	if len(data) != r.Bytes {
		return fmt.Errorf("%s has %d bytes, not %d", r.File, len(data), r.Bytes)
	}
	return nil
}

// Check lists each folder the connection reads or writes.
func (c *Conn) Check(ctx context.Context) []connector.CheckResult {
	var out []connector.CheckResult
	st, err := c.store(ctx)
	if err != nil {
		return append(out, connector.Fail("reach", err.Error(), "check the location, user, host key and secret"))
	}
	out = append(out, connector.Pass("reach", "signed in to "+c.cfg.Location))
	dirs := map[string]string{}
	for n, e := range c.cfg.Events {
		dirs[e.Dir] = "event " + n
	}
	for n, op := range c.cfg.Operations {
		dirs[op.Dir] = "operation " + n
	}
	names := make([]string, 0, len(dirs))
	for d := range dirs {
		names = append(names, d)
	}
	sort.Strings(names)
	for _, d := range names {
		if _, err := st.ReadDir(d); err != nil {
			out = append(out, connector.Fail(dirs[d], err.Error(), "the folder "+d+" must exist and be readable by "+c.cfg.User))
		} else {
			out = append(out, connector.Pass(dirs[d], "the folder "+d+" is there"))
		}
	}
	return out
}
