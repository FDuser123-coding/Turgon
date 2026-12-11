// Package legacy reads legacy source code (COBOL programs and copybooks,
// SQL DDL, RPG) and drafts how Turgon connects to it: a mainframe
// connection whose programs are called with their own copybooks, the
// tables change capture can follow, and, with an AI agent as an advisor,
// mappings to the canonical model and translations of programs that
// cannot be called as they are. Everything it writes is a draft for a
// person to review: mappings it suggests carry origin "ai", which the
// verifier queues for review, and translated code is never deployed by it.
package legacy

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Findings is what a source tree holds.
type Findings struct {
	Programs []Program `json:"programs"`
	Tables   []Table   `json:"tables"`
	// Copybooks are the copy members found, by member name.
	Copybooks map[string]string `json:"-"`
	// Unsupported lists files read but not understood, with why.
	Unsupported []string `json:"unsupported,omitempty"`
}

// Program is a program found in the source.
type Program struct {
	Name string `json:"name"`
	File string `json:"file"`
	// Language is cobol or rpg.
	Language string `json:"language"`
	// Online is whether it runs as a callable unit: a CICS program with a
	// COMMAREA (EXEC CICS, DFHCOMMAREA) or a program with parameters
	// (PROCEDURE DIVISION USING, RPG's entry parameters).
	Online bool `json:"online"`
	CICS   bool `json:"cics"`
	// Direction is write (it inserts, updates or deletes), read (it only
	// selects or reads) or unknown.
	Direction string `json:"direction"`
	// Interface is the copybook text of the record it takes (its LINKAGE
	// SECTION, COPY members resolved), "" when it has none.
	Interface string  `json:"interface,omitempty"`
	Fields    []Field `json:"fields,omitempty"`
	// StatusField, KeyField and IDField are guesses from the field names:
	// the return code, a reference a write could be found again by, and
	// the ID a read takes.
	StatusField  string   `json:"statusField,omitempty"`
	MessageField string   `json:"messageField,omitempty"`
	KeyField     string   `json:"keyField,omitempty"`
	IDField      string   `json:"idField,omitempty"`
	Tables       []string `json:"tables,omitempty"`
	// Procedure is the program's logic (PROCEDURE DIVISION, or the RPG
	// calculations), kept for translation.
	Procedure string   `json:"-"`
	Notes     []string `json:"notes,omitempty"`
}

// Field is an elementary item of a program's interface.
type Field struct {
	// Top is whether it is a field of the record itself, in no group or
	// OCCURS: the only fields a transport puts a key or ID in, or reads a
	// status from.
	Top     bool   `json:"top,omitempty"`
	Name    string `json:"name"`
	Picture string `json:"picture"`
	Usage   string `json:"usage,omitempty"`
	Occurs  int    `json:"occurs,omitempty"`
}

// Table is a table SQL DDL creates.
type Table struct {
	Name    string   `json:"name"`
	File    string   `json:"file"`
	Columns []string `json:"columns"`
	Key     []string `json:"key,omitempty"`
}

var (
	programIDRE = regexp.MustCompile(`(?i)PROGRAM-ID\.\s*([A-Z0-9#$@-]+)`)
	linkageRE   = regexp.MustCompile(`(?is)LINKAGE\s+SECTION\.(.*?)PROCEDURE\s+DIVISION`)
	procedureRE = regexp.MustCompile(`(?is)PROCEDURE\s+DIVISION(.*)$`)
	usingRE     = regexp.MustCompile(`(?i)PROCEDURE\s+DIVISION\s+USING`)
	copyRE      = regexp.MustCompile(`(?i)\bCOPY\s+([A-Z0-9#$@-]+)\s*\.`)
	cicsRE      = regexp.MustCompile(`(?i)EXEC\s+CICS`)
	sqlWriteRE  = regexp.MustCompile(`(?is)EXEC\s+SQL\s+(INSERT\s+INTO|UPDATE|DELETE\s+FROM)\s+([A-Z0-9_.]+)`)
	sqlReadRE   = regexp.MustCompile(`(?is)EXEC\s+SQL\s+SELECT\b.*?\bFROM\s+([A-Z0-9_.]+)`)
	fileWriteRE = regexp.MustCompile(`(?i)\b(WRITE|REWRITE|DELETE)\s+[A-Z0-9-]+-REC`)
	fieldRE     = regexp.MustCompile(`(?i)^\s*(\d{1,2})\s+([A-Z0-9-]+)(.*)$`)
	picRE       = regexp.MustCompile(`(?i)\bPIC(?:TURE)?\s+(?:IS\s+)?(\S+?)\.?(?:\s|$)`)
	usageRE     = regexp.MustCompile(`(?i)\b(COMP(?:UTATIONAL)?(?:-[345])?|BINARY|PACKED-DECIMAL)\b`)
	occursRE    = regexp.MustCompile(`(?i)\bOCCURS\s+(\d+)`)
	createRE    = regexp.MustCompile(`(?is)CREATE\s+TABLE\s+([A-Z0-9_."]+)\s*\((.*?)\)\s*;`)
	rpgEntryRE  = regexp.MustCompile(`(?i)\bdcl-pi\s+([A-Z0-9_#$@]+)|\*ENTRY\s+PLIST`)
	rpgFileRE   = regexp.MustCompile(`(?i)\bdcl-f\s+([A-Z0-9_]+)`)
)

// Analyze reads the source tree under dir.
func Analyze(dir string) (*Findings, error) {
	f := &Findings{Copybooks: map[string]string{}}
	var cobol []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		ext := strings.ToLower(filepath.Ext(path))
		switch ext {
		case ".cpy", ".copy", ".cbx":
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			name := strings.ToUpper(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
			f.Copybooks[name] = string(data)
		case ".cbl", ".cob", ".cobol":
			cobol = append(cobol, path)
		case ".sql", ".ddl":
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			f.Tables = append(f.Tables, tables(rel(dir, path), string(data))...)
		case ".rpgle", ".sqlrpgle", ".rpg":
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			f.Programs = append(f.Programs, rpg(rel(dir, path), string(data)))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, path := range cobol {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		p, err := cobolProgram(rel(dir, path), string(data), f.Copybooks)
		if err != nil {
			f.Unsupported = append(f.Unsupported, fmt.Sprintf("%s: %v", rel(dir, path), err))
			continue
		}
		f.Programs = append(f.Programs, p)
	}
	sort.Slice(f.Programs, func(i, j int) bool { return f.Programs[i].Name < f.Programs[j].Name })
	sort.Slice(f.Tables, func(i, j int) bool { return f.Tables[i].Name < f.Tables[j].Name })
	return f, nil
}

func rel(dir, path string) string {
	if r, err := filepath.Rel(dir, path); err == nil {
		return r
	}
	return path
}

// Source is a copybook or program's text as the analysis reads it:
// fixed-format sequence numbers, indicator area and comments removed.
func Source(text string) string { return strings.TrimSpace(source(text)) }

// source is the program's text without sequence numbers, comment lines
// and the identification area (fixed format), or as written (free format).
func source(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	fixed := fixedFormat(lines)
	var b strings.Builder
	for _, line := range lines {
		if fixed && len(line) >= 7 {
			if c := line[6]; c == '*' || c == '/' {
				continue
			}
			end := len(line)
			if end > 72 {
				end = 72
			}
			line = line[7:end]
		}
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "*>") || (!fixed && strings.HasPrefix(t, "*")) {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// fixedFormat is whether source is fixed format (columns 1-6 a sequence
// area, 7 the indicator), decided for the whole text as the mainframe
// connector decides it: some line has six digits in columns 1-6, or every
// line leaves columns 1-6 blank with an indicator or blank in 7. An
// indented free-format line ("    05 ORDER-NO PIC X(10).") must not lose
// its level number to a sequence area.
func fixedFormat(lines []string) bool {
	any := false
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		any = true
		if len(l) >= 7 && isDigits(l[:6]) {
			return true
		}
	}
	if !any {
		return false
	}
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if len(l) < 8 || strings.TrimSpace(l[:6]) != "" || !strings.ContainsRune(" */-", rune(l[6])) {
			return false
		}
	}
	return true
}

func isDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}

// SetInterface gives a program the record it works on from a copybook (a
// batch program has none in its source), and guesses its fields again.
func (p *Program) SetInterface(copybook string) {
	p.Interface = Source(copybook)
	p.Fields = fields(p.Interface)
	p.StatusField, p.MessageField, p.KeyField, p.IDField = "", "", "", ""
	guess(p)
}

func cobolProgram(file, text string, copybooks map[string]string) (Program, error) {
	src := source(text)
	m := programIDRE.FindStringSubmatch(src)
	if m == nil {
		return Program{}, fmt.Errorf("no PROGRAM-ID")
	}
	p := Program{Name: strings.ToUpper(m[1]), File: file, Language: "cobol", Direction: "unknown"}
	p.CICS = cicsRE.MatchString(src)
	if l := linkageRE.FindStringSubmatch(src); l != nil {
		iface := copyRE.ReplaceAllStringFunc(l[1], func(s string) string {
			name := strings.ToUpper(copyRE.FindStringSubmatch(s)[1])
			if cb, ok := copybooks[name]; ok {
				return source(cb)
			}
			p.Notes = append(p.Notes, "copy member "+name+" was not found: add it to the source tree")
			return ""
		})
		p.Interface = unwrap(strings.TrimSpace(iface))
	}
	p.Online = p.Interface != "" && (p.CICS || usingRE.MatchString(src))
	if n := len(level01RE.FindAllString(p.Interface, -1)); n > 1 {
		p.Notes = append(p.Notes, fmt.Sprintf("it takes %d records (01 levels); a transport sends one: put them under one 01 level, in the order the program expects, before using the drafted copybook", n))
	}
	if pr := procedureRE.FindStringSubmatch(src); pr != nil {
		p.Procedure = strings.TrimSpace(pr[1])
		// PROCEDURE DIVISION USING X. or a bare period: the logic follows.
		if i := strings.Index(p.Procedure, "."); i >= 0 && !strings.Contains(p.Procedure[:i], "\n") {
			p.Procedure = strings.TrimPrefix(strings.TrimLeft(p.Procedure[i+1:], " "), "\n")
		}
	}
	seen := map[string]bool{}
	for _, w := range sqlWriteRE.FindAllStringSubmatch(src, -1) {
		p.Direction = "write"
		if t := strings.ToUpper(w[2]); !seen[t] {
			seen[t] = true
			p.Tables = append(p.Tables, t)
		}
	}
	if p.Direction == "unknown" && fileWriteRE.MatchString(src) {
		p.Direction = "write"
	}
	for _, r := range sqlReadRE.FindAllStringSubmatch(src, -1) {
		if p.Direction == "unknown" {
			p.Direction = "read"
		}
		if t := strings.ToUpper(r[1]); !seen[t] {
			seen[t] = true
			p.Tables = append(p.Tables, t)
		}
	}
	p.Fields = fields(p.Interface)
	guess(&p)
	switch {
	case p.Interface == "":
		p.Notes = append(p.Notes, "no LINKAGE SECTION: a batch program, which no transport can call; translate it, or call the job that runs it")
	case !p.Online:
		p.Notes = append(p.Notes, "it has a LINKAGE SECTION but no PROCEDURE DIVISION USING or EXEC CICS: check how it is called")
	case !p.CICS:
		p.Notes = append(p.Notes, "a CALLed subprogram: through MQ it needs a CICS program that LINKs to it with this record; on IBM i the data queue dispatcher CALLs it as it is")
	}
	return p, nil
}

var level01RE = regexp.MustCompile(`(?im)^\s*01\s+[A-Z0-9-]+\s*\.\s*$`)

// unwrap drops an empty 01 level wrapped around a copy member that brings
// its own (01 DFHCOMMAREA. COPY ORDCOMM.): the record is the member's.
func unwrap(iface string) string {
	locs := level01RE.FindAllStringIndex(iface, -1)
	if len(locs) == 2 && locs[0][0] == 0 && strings.TrimSpace(iface[locs[0][1]:locs[1][0]]) == "" {
		return strings.TrimSpace(iface[locs[1][0]:])
	}
	return iface
}

// Copybook returns a record's copybook as the mainframe connector reads
// it: free format, its least indented line at column 1, so no line is cut
// at column 72 and no literal is split. (A fixed-format reader would cut a
// long free-format line; the connector detects the format, and a line at
// column 1 is free format.)
func Copybook(text string) string {
	var lines []string
	least := -1
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		line = strings.TrimRight(line, " \t")
		if strings.TrimSpace(line) == "" {
			continue
		}
		if n := len(line) - len(strings.TrimLeft(line, " ")); least < 0 || n < least {
			least = n
		}
		lines = append(lines, line)
	}
	var b strings.Builder
	for _, line := range lines {
		b.WriteString(line[least:] + "\n")
	}
	return b.String()
}

// fields lists a record's elementary items (the copybook as source returns it).
func fields(copybook string) []Field {
	var out []Field
	var stmt strings.Builder
	// The levels of the groups open above the next entry; the record's own
	// 01 level does not count.
	var open []int
	// redefines is the level of a group that REDEFINES another, while its
	// items are read: they are the same storage again, not more fields.
	redefines := 0
	flush := func() {
		s := strings.TrimSpace(stmt.String())
		stmt.Reset()
		m := fieldRE.FindStringSubmatch(s)
		if m == nil || m[1] == "88" || m[1] == "66" {
			return
		}
		level := 0
		fmt.Sscan(m[1], &level)
		for len(open) > 0 && open[len(open)-1] >= level {
			open = open[:len(open)-1]
		}
		if redefines > 0 && level <= redefines {
			redefines = 0
		}
		if redefines > 0 {
			return
		}
		redefining := strings.Contains(strings.ToUpper(m[3]), "REDEFINES")
		pm := picRE.FindStringSubmatch(m[3])
		if pm == nil {
			if level > 1 {
				open = append(open, level) // a group
				if redefining {
					redefines = level
				}
			}
			return
		}
		if redefining {
			return
		}
		f := Field{Name: strings.ToUpper(m[2]), Picture: strings.ToUpper(pm[1]), Top: len(open) == 0}
		if u := usageRE.FindStringSubmatch(m[3]); u != nil {
			f.Usage = strings.Replace(strings.ToUpper(u[1]), "COMPUTATIONAL", "COMP", 1)
		}
		if o := occursRE.FindStringSubmatch(m[3]); o != nil {
			fmt.Sscan(o[1], &f.Occurs)
			f.Top = false
		}
		if f.Name != "FILLER" {
			out = append(out, f)
		}
	}
	for _, line := range strings.Split(copybook, "\n") {
		stmt.WriteString(" " + line)
		if strings.HasSuffix(strings.TrimSpace(line), ".") {
			flush()
		}
	}
	flush()
	return out
}

// guess names the status, message, key and ID fields from their names.
func guess(p *Program) {
	for _, f := range p.Fields {
		if !f.Top {
			continue // the connector reads and writes top-level fields only
		}
		n := f.Name
		switch {
		case p.StatusField == "" && (n == "RETURN-CODE" || n == "RC" || strings.HasSuffix(n, "-RC") || strings.HasSuffix(n, "RETURN-CODE") || strings.HasSuffix(n, "STATUS-CODE")):
			p.StatusField = n
		case p.MessageField == "" && (strings.HasSuffix(n, "-MSG") || strings.HasSuffix(n, "MESSAGE") || strings.HasSuffix(n, "-TEXT")):
			p.MessageField = n
		case p.KeyField == "" && (strings.HasSuffix(n, "-REF") || strings.Contains(n, "IDEMP") || strings.HasSuffix(n, "-KEY")) && strings.HasPrefix(f.Picture, "X"):
			p.KeyField = n
		case p.IDField == "" && (strings.HasSuffix(n, "-NO") || strings.HasSuffix(n, "-ID") || strings.HasSuffix(n, "-NUM")):
			p.IDField = n
		}
	}
}

func tables(file, ddl string) []Table {
	var out []Table
	for _, m := range createRE.FindAllStringSubmatch(ddl, -1) {
		t := Table{Name: strings.ToUpper(strings.Trim(m[1], `"`)), File: file}
		for _, part := range splitTop(m[2]) {
			part = strings.TrimSpace(part)
			up := strings.ToUpper(part)
			switch {
			case strings.HasPrefix(up, "PRIMARY KEY"):
				if i, j := strings.Index(part, "("), strings.LastIndex(part, ")"); i >= 0 && j > i {
					for _, k := range strings.Split(part[i+1:j], ",") {
						t.Key = append(t.Key, strings.ToUpper(strings.Trim(strings.TrimSpace(k), `"`)))
					}
				}
			case strings.HasPrefix(up, "CONSTRAINT"), strings.HasPrefix(up, "FOREIGN KEY"), strings.HasPrefix(up, "UNIQUE"), part == "":
			default:
				col := strings.ToUpper(strings.Trim(strings.Fields(part)[0], `"`))
				t.Columns = append(t.Columns, col)
				if strings.Contains(up, "PRIMARY KEY") {
					t.Key = append(t.Key, col)
				}
			}
		}
		out = append(out, t)
	}
	return out
}

// splitTop splits on commas outside parentheses.
func splitTop(s string) []string {
	var out []string
	depth, start := 0, 0
	for i, c := range s {
		switch c {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	return append(out, s[start:])
}

func rpg(file, text string) Program {
	name := strings.ToUpper(strings.TrimSuffix(filepath.Base(file), filepath.Ext(file)))
	p := Program{Name: name, File: file, Language: "rpg", Direction: "unknown", Procedure: text}
	if m := rpgEntryRE.FindStringSubmatch(text); m != nil {
		p.Online = true
		p.Notes = append(p.Notes, "an RPG program with entry parameters: write its parameter's layout as a copybook (or let the advisor draft it) to call it through data queues")
	} else {
		p.Notes = append(p.Notes, "an RPG program without entry parameters: translate it, or call the job that runs it")
	}
	up := strings.ToUpper(text)
	if strings.Contains(up, "WRITE ") || strings.Contains(up, "UPDATE ") || strings.Contains(up, "INSERT INTO") {
		p.Direction = "write"
	} else if strings.Contains(up, "CHAIN ") || strings.Contains(up, "SELECT ") {
		p.Direction = "read"
	}
	for _, f := range rpgFileRE.FindAllStringSubmatch(text, -1) {
		p.Tables = append(p.Tables, strings.ToUpper(f[1]))
	}
	return p
}
