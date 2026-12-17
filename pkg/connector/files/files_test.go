package files

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/fduser123-coding/turgon/pkg/compiler"
	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

var payroll = Format{Delimiter: ";", Encoding: "windows-1252", Header: true, Columns: []string{"conto", "descrizione", "dare", "avere", "centro"}}

func config(location string) Config {
	return Config{Location: location, Settle: "2s",
		Events: map[string]Event{"Payroll.Exported": {Dir: "in", Pattern: "PAGHE_*.csv", Format: payroll}},
		Operations: map[string]Operation{"write-journal": {Dir: "out", Key: "batch", Rows: "lines",
			Format: Format{Delimiter: ";", Header: true, Columns: []string{"account", "debit", "credit"}}}}}
}

// put writes a file with a modification time some seconds ago.
func put(t *testing.T, dir, name string, data []byte, ago time.Duration) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-ago)
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
}

// cp1252 is what Italian payroll exports are written in: "è" is one byte.
const export = "conto;descrizione;dare;avere;centro\r\n6410;Retribuzioni lorde di Gennaio \xe8;125000,50;;CDC01\r\n2310;Debiti v/dipendenti;;98000,00;\r\n"

func TestLocalFolder(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"in", "out"} {
		_ = os.Mkdir(filepath.Join(root, d), 0o755)
	}
	c := New(localStore{root: root}, config(root))
	ctx := context.Background()

	put(t, filepath.Join(root, "in"), "PAGHE_2026_01.csv", []byte(export), time.Minute)
	put(t, filepath.Join(root, "in"), "PAGHE_2026_02.csv", []byte(export), 30*time.Second)
	put(t, filepath.Join(root, "in"), "PAGHE_2026_03.csv", []byte("conto;des"), 0) // still uploading
	put(t, filepath.Join(root, "in"), "notes.txt", []byte("x"), time.Minute)

	evs, err := c.Poll(ctx, "Payroll.Exported", 0, 10)
	if err != nil || len(evs) != 2 {
		t.Fatalf("poll: %v %+v", err, evs)
	}
	var p struct {
		File  string              `json:"file"`
		Count int                 `json:"count"`
		Rows  []map[string]string `json:"rows"`
	}
	_ = json.Unmarshal(evs[0].Payload, &p)
	if p.File != "PAGHE_2026_01.csv" || p.Count != 2 || p.Rows[0]["descrizione"] != "Retribuzioni lorde di Gennaio è" || p.Rows[0]["dare"] != "125000,50" {
		t.Fatalf("payload %+v", p)
	}
	// Read once: past the second file's position nothing is new yet.
	if more, _ := c.Poll(ctx, "Payroll.Exported", evs[1].Position, 10); len(more) != 0 {
		t.Fatalf("read twice: %+v", more)
	}
	if one, _ := c.Poll(ctx, "Payroll.Exported", 0, 1); len(one) != 1 || one[0].ID != evs[0].ID {
		t.Fatalf("limit: %+v", one)
	}

	// A file whose header lacks a column is refused, not half-read.
	put(t, filepath.Join(root, "in"), "PAGHE_2026_04.csv", []byte("conto;dare\r\n1;2\r\n"), 10*time.Second)
	if _, err := c.Poll(ctx, "Payroll.Exported", evs[1].Position, 10); !errors.Is(err, ErrBadFile) {
		t.Fatalf("bad header: %v", err)
	}

	journal := json.RawMessage(`{"batch":"PAGHE_2026_01","lines":[{"account":"6410","debit":125000.50},{"account":"2310","credit":"98000.00"}]}`)
	sim, err := c.Simulate(ctx, "write-journal", journal)
	if err != nil || !strings.Contains(string(sim), "account;debit;credit") {
		t.Fatalf("simulate: %s %v", sim, err)
	}
	if _, err := os.Stat(filepath.Join(root, "out", "PAGHE_2026_01.csv")); !os.IsNotExist(err) {
		t.Fatal("the dry run wrote the file")
	}
	res, err := c.Commit(ctx, "write-journal", "k", journal)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(root, "out", "PAGHE_2026_01.csv"))
	if string(data) != "account;debit;credit\r\n6410;125000.50;\r\n2310;;98000.00\r\n" {
		t.Fatalf("file %q", data)
	}
	if err := c.Confirm(ctx, "write-journal", res); err != nil {
		t.Fatal(err)
	}
	// A retry finds its own file; other content under the name is refused.
	if again, err := c.Commit(ctx, "write-journal", "k", journal); err != nil || string(again) != string(res) {
		t.Fatalf("retry: %s %v", again, err)
	}
	other := json.RawMessage(`{"batch":"PAGHE_2026_01","lines":[{"account":"9999","debit":1}]}`)
	if _, err := c.Commit(ctx, "write-journal", "k", other); !errors.Is(err, writeguard.ErrInvalid) {
		t.Fatalf("overwrite: %v", err)
	}
	for _, bad := range []string{`{"batch":"../../etc/passwd","lines":[]}`, `{"batch":".hidden","lines":[]}`, `{"batch":"a/b","lines":[]}`} {
		if _, err := c.Commit(ctx, "write-journal", "k", json.RawMessage(bad)); !errors.Is(err, writeguard.ErrInvalid) {
			t.Errorf("%s: %v", bad, err)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(root, "out"))
	if len(entries) != 1 {
		t.Fatalf("left behind: %v", entries)
	}
}

func TestConfigIsChecked(t *testing.T) {
	for name, c := range map[string]Config{
		"relative local": {Location: "data"},
		"escaping dir":   {Location: "/srv", Events: map[string]Event{"E": {Dir: "../etc", Format: payroll}}},
		"absolute dir":   {Location: "/srv", Events: map[string]Event{"E": {Dir: "/etc", Format: payroll}}},
		"sftp no key":    {Location: "sftp://files.acme.it", User: "turgon"},
		"bad column":     {Location: "/srv", Events: map[string]Event{"E": {Dir: "in", Format: Format{Columns: []string{"a b"}}}}},
		"bad encoding":   {Location: "/srv", Events: map[string]Event{"E": {Dir: "in", Format: Format{Encoding: "ebcdic", Columns: []string{"a"}}}}},
	} {
		if err := c.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// sftpServer serves root over SFTP for one user and password.
func sftpServer(t *testing.T, root string) (addr, hostKey string) {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PasswordCallback: func(m ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
		if m.User() == "turgon" && string(pw) == "s3cret" {
			return nil, nil
		}
		return nil, errors.New("denied")
	}}
	cfg.AddHostKey(signer)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			nc, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					c, in, err := ch.Accept()
					if err != nil {
						continue
					}
					go func() {
						for r := range in {
							_ = r.Reply(r.Type == "subsystem" && string(r.Payload[4:]) == "sftp", nil)
						}
					}()
					srv, _ := sftp.NewServer(c, sftp.WithServerWorkingDirectory(root))
					go func() { _ = srv.Serve(); c.Close() }()
				}
			}()
		}
	}()
	return l.Addr().String(), strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
}

func TestSFTP(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"in", "out"} {
		_ = os.Mkdir(filepath.Join(root, d), 0o755)
	}
	put(t, filepath.Join(root, "in"), "PAGHE_2026_01.csv", []byte(export), time.Minute)
	addr, key := sftpServer(t, root)
	cfg := config("sftp://" + addr)
	cfg.User, cfg.HostKey = "turgon", key
	raw, _ := json.Marshal(cfg)
	ctx := context.Background()
	open := func(secret, hostKey string) connector.Instance {
		c := cfg
		c.HostKey = hostKey
		raw, _ = json.Marshal(c)
		inst, err := Factory(ctx, compiler.ConnectorConfig{Endpoint: "payroll-sftp", SecretRef: "openbao://payroll/sftp", Config: raw},
			connector.StaticSecrets{"openbao://payroll/sftp": secret})
		if err != nil {
			t.Fatal(err)
		}
		return inst
	}

	c := open("s3cret", key).(*Conn)
	defer c.Close()
	for _, r := range c.Check(ctx) {
		if !r.OK {
			t.Fatalf("check %s: %s", r.Name, r.Detail)
		}
	}
	evs, err := c.Poll(ctx, "Payroll.Exported", 0, 10)
	if err != nil || len(evs) != 1 || !strings.Contains(string(evs[0].Payload), `"count":2`) {
		t.Fatalf("poll: %v %+v", err, evs)
	}
	journal := json.RawMessage(`{"batch":"B1","lines":[{"account":"6410","debit":1}]}`)
	res, err := c.Commit(ctx, "write-journal", "k", journal)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := c.Commit(ctx, "write-journal", "k", journal); err != nil || string(again) != string(res) {
		t.Fatalf("retry over sftp: %s %v", again, err)
	}
	if data, _ := os.ReadFile(filepath.Join(root, "out", "B1.csv")); !strings.Contains(string(data), "6410;1;") {
		t.Fatalf("written: %q", data)
	}

	// Another server's key, or a wrong password, never gets in.
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	os2, _ := ssh.NewSignerFromKey(other)
	wrongKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(os2.PublicKey())))
	for name, inst := range map[string]connector.Instance{"host key": open("s3cret", wrongKey), "password": open("nope", key)} {
		rs := inst.(connector.Checker).Check(ctx)
		if len(rs) != 1 || rs[0].OK {
			t.Errorf("%s: %+v", name, rs)
		}
		inst.Close()
	}
}

// A file too large to travel as one run's input is refused by name, with
// what to do, rather than started and refused by Temporal on every poll.
func TestLargeFileIsRefusedWithTheReason(t *testing.T) {
	root := t.TempDir()
	_ = os.Mkdir(filepath.Join(root, "in"), 0o755)
	cfg := config(root)
	cfg.MaxEventBytes = 4096
	c := New(localStore{root: root}, cfg)
	var b strings.Builder
	b.WriteString("conto;descrizione;dare;avere;centro\r\n")
	for i := 0; i < 200; i++ {
		b.WriteString("6410;Retribuzione;1,00;;CDC01\r\n")
	}
	put(t, filepath.Join(root, "in"), "PAGHE_BIG.csv", []byte(b.String()), time.Minute)
	_, err := c.Poll(context.Background(), "Payroll.Exported", 0, 10)
	if !errors.Is(err, ErrBadFile) || !strings.Contains(err.Error(), "PAGHE_BIG.csv holds 200 rows") || !strings.Contains(err.Error(), "split the export") {
		t.Fatalf("%v", err)
	}
	if err := (Config{Location: "/srv", MaxEventBytes: 65 << 20}).validate(); err == nil {
		t.Fatal("a cap over 64 MiB was accepted")
	}
}

// Split makes a run of every N rows, read in order; a poll cut short by its
// limit resumes at the next part, and a later file follows the last part.
func TestSplitFileIntoParts(t *testing.T) {
	root := t.TempDir()
	_ = os.Mkdir(filepath.Join(root, "in"), 0o755)
	cfg := config(root)
	ev := cfg.Events["Payroll.Exported"]
	ev.Split = 2
	cfg.Events["Payroll.Exported"] = ev
	c := New(localStore{root: root}, cfg)
	ctx := context.Background()
	var b strings.Builder
	b.WriteString("conto;descrizione;dare;avere;centro\r\n")
	for i := 0; i < 5; i++ {
		b.WriteString("6410;R;1,00;;CDC01\r\n")
	}
	put(t, filepath.Join(root, "in"), "PAGHE_A.csv", []byte(b.String()), 2*time.Minute)
	put(t, filepath.Join(root, "in"), "PAGHE_B.csv", []byte(export), time.Minute)

	// A limit of 2 still reads A whole: the files modified in one
	// millisecond are read together, so the cursor never stops inside one.
	first, err := c.Poll(ctx, "Payroll.Exported", 0, 2)
	if err != nil || len(first) != 3 || !strings.HasSuffix(first[0].ID, "#1") || !strings.HasSuffix(first[2].ID, "#3") {
		t.Fatalf("first poll: %v %+v", err, first)
	}
	var last struct {
		File        string `json:"file"`
		Part, Parts int
		Count       int
		TotalRows   int `json:"totalRows"`
	}
	_ = json.Unmarshal(first[2].Payload, &last)
	if last.File != "PAGHE_A.csv" || last.Part != 3 || last.Parts != 3 || last.Count != 1 || last.TotalRows != 5 {
		t.Fatalf("third part: %+v", last)
	}
	rest, err := c.Poll(ctx, "Payroll.Exported", first[2].Position, 10)
	if err != nil || len(rest) != 1 || !strings.HasPrefix(rest[0].ID, "PAGHE_B.csv@") || rest[0].Position <= first[2].Position {
		t.Fatalf("next file: %v %+v", err, rest)
	}
	rest = append([]connector.Event{first[2]}, rest...)
	if none, _ := c.Poll(ctx, "Payroll.Exported", rest[1].Position, 10); len(none) != 0 {
		t.Fatalf("read twice: %+v", none)
	}
}

// Two split files modified in the same second: a poll cut short by its
// limit, then the next one from where it stopped, read every part of both.
func TestSplitFilesWithTheSameModificationTime(t *testing.T) {
	root := t.TempDir()
	_ = os.Mkdir(filepath.Join(root, "in"), 0o755)
	cfg := config(root)
	ev := cfg.Events["Payroll.Exported"]
	ev.Split = 2
	cfg.Events["Payroll.Exported"] = ev
	c := New(localStore{root: root}, cfg)
	var b strings.Builder
	b.WriteString("conto;descrizione;dare;avere;centro\r\n")
	for i := 0; i < 5; i++ {
		b.WriteString("6410;R;1,00;;CDC01\r\n")
	}
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	for _, n := range []string{"PAGHE_A.csv", "PAGHE_B.csv"} {
		p := filepath.Join(root, "in", n)
		if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(p, at, at)
	}
	ctx := context.Background()
	var ids []string
	var pos int64
	for i := 0; i < 10; i++ {
		page, err := c.Poll(ctx, "Payroll.Exported", pos, 3)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, e := range page {
			if e.Position <= pos {
				t.Fatalf("position went back: %d after %d", e.Position, pos)
			}
			ids = append(ids, e.ID)
			pos = e.Position
		}
	}
	if len(ids) != 6 || !strings.HasPrefix(ids[0], "PAGHE_A") || !strings.HasPrefix(ids[5], "PAGHE_B") {
		t.Fatalf("read %v", ids)
	}
}

// Turning split on or off keeps the place: no file is read again, and new
// files are still read.
func TestTurningSplitOnAndOffKeepsThePlace(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "in")
	_ = os.Mkdir(dir, 0o755)
	split := config(root)
	ev := split.Events["Payroll.Exported"]
	ev.Split = 2
	split.Events["Payroll.Exported"] = ev
	ctx := context.Background()

	put(t, dir, "PAGHE_A.csv", []byte(export), 3*time.Minute)
	got, _ := New(localStore{root: root}, split).Poll(ctx, "Payroll.Exported", 0, 100)
	cursor := got[len(got)-1].Position

	// Off: A is not read again, B is read.
	put(t, dir, "PAGHE_B.csv", []byte(export), 2*time.Minute)
	more, err := New(localStore{root: root}, config(root)).Poll(ctx, "Payroll.Exported", cursor, 100)
	if err != nil || len(more) != 1 || !strings.HasPrefix(more[0].ID, "PAGHE_B") {
		t.Fatalf("after turning split off: %v %v", more, err)
	}
	// On again: B is not read again, C is.
	put(t, dir, "PAGHE_C.csv", []byte(export), time.Minute)
	again, err := New(localStore{root: root}, split).Poll(ctx, "Payroll.Exported", more[0].Position, 100)
	if err != nil || len(again) == 0 {
		t.Fatalf("after turning split on: %v %v", again, err)
	}
	for _, e := range again {
		if !strings.HasPrefix(e.ID, "PAGHE_C") {
			t.Fatalf("read %s again", e.ID)
		}
	}
}

// A file split by the first release and read up to part 1 (its cursor was
// microseconds*1000+part): after the upgrade parts 2 and 3 are read. Part 1
// is read again with the same event ID, so it starts no second run.
func TestSplitCursorFromTheFirstReleaseIsNotLost(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "in")
	_ = os.Mkdir(dir, 0o755)
	cfg := config(root)
	ev := cfg.Events["Payroll.Exported"]
	ev.Split = 2
	cfg.Events["Payroll.Exported"] = ev
	var b strings.Builder
	b.WriteString("conto;descrizione;dare;avere;centro\r\n")
	for i := 0; i < 6; i++ {
		b.WriteString("6410;R;1,00;;CDC01\r\n")
	}
	p := filepath.Join(dir, "PAGHE_A.csv")
	os.WriteFile(p, []byte(b.String()), 0o644)
	at := time.Now().Add(-time.Minute).Truncate(time.Millisecond).Add(456 * time.Microsecond)
	os.Chtimes(p, at, at)
	old := at.UnixMicro()*1000 + 0
	got, err := New(localStore{root: root}, cfg).Poll(context.Background(), "Payroll.Exported", old, 100)
	if err != nil || len(got) != 3 {
		t.Fatalf("%v %+v", err, got)
	}
	want := fmt.Sprintf("PAGHE_A.csv@%d#", at.UnixMicro())
	for i, e := range got {
		if e.ID != want+strconv.Itoa(i+1) {
			t.Fatalf("event %d is %s, want the first release's ID %s%d", i, e.ID, want, i+1)
		}
	}
}

// A file that turns up later in a millisecond already read is not read (as
// a whole file is not, in a folder read without split), and what was read
// is not read again.
func TestSplitFileArrivingLateInAMillisecondReadAlready(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "in")
	_ = os.Mkdir(dir, 0o755)
	cfg := config(root)
	ev := cfg.Events["Payroll.Exported"]
	ev.Split = 2
	cfg.Events["Payroll.Exported"] = ev
	c := New(localStore{root: root}, cfg)
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	for _, name := range []string{"PAGHE_B.csv"} {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(export), 0o644)
		os.Chtimes(p, at, at)
	}
	first, _ := c.Poll(context.Background(), "Payroll.Exported", 0, 100)
	p := filepath.Join(dir, "PAGHE_A.csv")
	os.WriteFile(p, []byte(export), 0o644)
	os.Chtimes(p, at, at)
	more, err := c.Poll(context.Background(), "Payroll.Exported", first[len(first)-1].Position, 100)
	if err != nil || len(more) != 0 {
		t.Fatalf("%v %+v", err, more)
	}
}

// A run that could not start leaves the cursor inside a millisecond. If a
// file of that millisecond is then removed, the parts are numbered again:
// the next poll reads them all, none before the cursor, with the same IDs,
// so the part that never started is not lost.
func TestSplitCursorStoppedInsideAMillisecond(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "in")
	_ = os.Mkdir(dir, 0o755)
	cfg := config(root)
	ev := cfg.Events["Payroll.Exported"]
	ev.Split = 1
	cfg.Events["Payroll.Exported"] = ev
	c := New(localStore{root: root}, cfg)
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	for _, name := range []string{"PAGHE_A.csv", "PAGHE_B.csv"} {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(export), 0o644)
		os.Chtimes(p, at, at)
	}
	first, err := c.Poll(context.Background(), "Payroll.Exported", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	// Every part of A started, then B's first could not.
	var stop int
	for i, e := range first {
		if strings.HasPrefix(e.ID, "PAGHE_B") {
			stop = i
			break
		}
	}
	cursor := first[stop-1].Position
	os.Remove(filepath.Join(dir, "PAGHE_A.csv"))
	more, err := c.Poll(context.Background(), "Payroll.Exported", cursor, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(more) == 0 || more[0].ID != first[stop].ID {
		t.Fatalf("B's first part was lost: %+v", more)
	}
	for _, e := range more {
		if e.Position < cursor {
			t.Fatalf("%s placed before the cursor", e.ID)
		}
	}
}
