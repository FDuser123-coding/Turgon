package legacy

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"

	v1 "github.com/fduser123-coding/turgon/apis/v1alpha1"
)

// DraftOptions say what the drafts are for.
type DraftOptions struct {
	// System names the connection (zos-orders, ibmi-erp...).
	System string
	// Transport is mq (z/OS CICS through the DPL bridge) or dtaq (IBM i).
	Transport string
	// Encoding is the EBCDIC code page: IBM037 by default, IBM280 Italian...
	Encoding string
}

// Draft is what Analyze's findings become: files for a person to review.
type Draft struct {
	// Connection is a mainframe Connection YAML for the online programs.
	Connection []byte
	// Mappings are one Mapping YAML per write the advisor mapped, by name.
	Mappings map[string][]byte
	// Report is a Markdown report of what was found and what to check.
	Report []byte
}

// MakeDraft drafts a connection, mappings (when the advisor suggested
// them) and a report from the findings.
func MakeDraft(f *Findings, s *Suggestions, o DraftOptions) (*Draft, error) {
	o, err := o.defaults()
	if err != nil {
		return nil, err
	}
	byProgram := suggestionsBy(s)
	d := &Draft{Mappings: map[string][]byte{}}

	programs := map[string]any{}
	entities := map[string]bool{}
	left := leftOut(f, o)
	var names []string
	for _, p := range f.Programs {
		if !p.Online || p.Interface == "" || p.Language != "cobol" {
			continue
		}
		if _, out := left[p.Name]; out {
			continue
		}
		op := opName(p, byProgram)
		if sg, ok := byProgram[p.Name]; ok && sg.Entity != "" && entityRE.MatchString(sg.Entity) {
			entities[sg.Entity] = true
		}
		pc := map[string]any{"program": p.Name, "request": Copybook(p.Interface)}
		write := p.Direction != "read"
		if sg, ok := byProgram[p.Name]; ok && sg.Risk == "read" {
			write = false
		}
		if write {
			if p.KeyField != "" && keyFits(p, p.KeyField) {
				pc["keyField"] = p.KeyField
			}
		} else {
			pc["direction"] = "read"
			if p.IDField != "" {
				pc["idField"] = p.IDField
			}
		}
		if p.StatusField != "" {
			st := map[string]any{"field": p.StatusField, "ok": []string{"00"}}
			if p.MessageField != "" {
				st["message"] = p.MessageField
			}
			pc["status"] = st
		}
		programs[op] = pc
		names = append(names, op)
	}
	if len(programs) == 0 {
		return nil, fmt.Errorf("no online COBOL program with an interface was found: there is nothing a transport can call (see the report)")
	}
	cfg := map[string]any{"transport": o.Transport, "encoding": o.Encoding, "timeoutSeconds": 30, "programs": programs}
	switch o.Transport {
	case "mq":
		cfg["mq"] = map[string]string{"host": "CHANGE-ME", "port": "1414", "channel": "TURGON.SVRCONN", "queueManager": "CHANGE-ME",
			"requestQueue": "SYSTEM.CICS.BRIDGE.QUEUE", "replyQueue": "TURGON.REPLY"}
	case "dtaq":
		cfg["dtaq"] = map[string]string{"system": "CHANGE-ME", "library": "TURGON", "requestQueue": "REQ", "replyQueue": "RPY"}
	}
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	rawJSON, err := yaml.YAMLToJSON(raw)
	if err != nil {
		return nil, err
	}
	var ents []string
	for e := range entities {
		ents = append(ents, e)
	}
	sort.Strings(ents)
	sort.Strings(names)
	conn := v1.Connection{
		TypeMeta: v1.TypeMeta{APIVersion: "turgon.dev/v1alpha1", Kind: "Connection"},
		Metadata: v1.ObjectMeta{Name: o.System, Description: fmt.Sprintf("Drafted by turgon legacy analyze from %d programs (%s): review before use.", len(names), strings.Join(names, ", "))},
		Spec: v1.ConnectionSpec{
			Connector: "mainframe@^0.1",
			SecretRef: "openbao://mainframe/" + o.System,
			Entities:  ents,
			Limits:    &v1.Limits{MaxConcurrentCalls: 4, RequestsPerSecond: 10},
			Config:    rawJSON,
		},
	}
	body, err := yaml.Marshal(conn)
	if err != nil {
		return nil, err
	}
	d.Connection = append([]byte("# Drafted by turgon legacy analyze: check every program's operation\n# name, keyField, idField and status codes against the programs, and set\n# the transport's CHANGE-ME values. The copybooks are the programs' own.\n"), body...)

	for _, p := range f.Programs {
		sg, ok := byProgram[p.Name]
		if !ok || len(sg.Fields) == 0 || sg.Risk == "read" {
			continue
		}
		entity := sg.Entity
		if entity == "" {
			entity = "SalesOrder"
		}
		if !entityRE.MatchString(entity) {
			continue // not an entity's name: it would name a file anywhere
		}
		name := fmt.Sprintf("%s-to-%s", kebab(entity), strings.ToLower(p.Name))
		m := v1.Mapping{
			TypeMeta: v1.TypeMeta{APIVersion: "turgon.dev/v1alpha1", Kind: "Mapping"},
			Metadata: v1.ObjectMeta{Name: name, Version: "0.1.0", Description: fmt.Sprintf("Drafted by the advisor for %s: %s", p.Name, sg.Summary)},
			Spec:     v1.MappingSpec{From: "model." + entity, To: "model." + entity},
		}
		for _, fm := range sg.Fields {
			c := fm.Confidence
			if c < 0 || c > 1 {
				c = 0.5
			}
			m.Spec.Fields = append(m.Spec.Fields, v1.FieldMapping{Target: fm.Target, Expression: fm.Expression, Origin: v1.OriginAI, Confidence: c, Rationale: fm.Rationale})
		}
		out, err := yaml.Marshal(m)
		if err != nil {
			return nil, err
		}
		d.Mappings[name] = append([]byte("# Drafted by the advisor: origin ai, so every field waits in the review queue.\n"), out...)
	}
	d.Report = report(f, byProgram, left, o)
	return d, nil
}

// Report is MakeDraft's report alone: what was found, and why no
// connection could be drafted when none could.
func Report(f *Findings, s *Suggestions, o DraftOptions) []byte {
	o, err := o.defaults()
	if err != nil {
		o.Transport = "mq"
	}
	return report(f, suggestionsBy(s), leftOut(f, o), o)
}

func (o DraftOptions) defaults() (DraftOptions, error) {
	if o.System == "" {
		o.System = "legacy"
	}
	if o.Transport == "" {
		o.Transport = "mq"
	}
	if o.Encoding == "" {
		o.Encoding = "IBM037"
	}
	if o.Transport != "mq" && o.Transport != "dtaq" {
		return o, fmt.Errorf("transport must be mq or dtaq, got %q", o.Transport)
	}
	if !systemRE.MatchString(o.System) {
		return o, fmt.Errorf("system %q must be lower case letters, digits and hyphens", o.System)
	}
	return o, nil
}

func suggestionsBy(s *Suggestions) map[string]OperationSuggestion {
	by := map[string]OperationSuggestion{}
	if s != nil {
		for _, op := range s.Operations {
			by[strings.ToUpper(op.Program)] = op
		}
	}
	return by
}

// leftOut is the callable programs the transport cannot call by name.
func leftOut(f *Findings, o DraftOptions) map[string]string {
	left := map[string]string{}
	maxName := map[string]int{"mq": 8, "dtaq": 10}[o.Transport]
	for _, p := range f.Programs {
		if p.Online && p.Interface != "" && p.Language == "cobol" && len(p.Name) > maxName {
			left[p.Name] = fmt.Sprintf("its name is %d characters; %s programs have at most %d: call it from a program with a shorter name, or translate it", len(p.Name),
				map[string]string{"mq": "CICS", "dtaq": "IBM i"}[o.Transport], maxName)
		}
	}
	return left
}

var (
	// entityRE is a canonical entity's name (SalesOrder): the advisor's
	// answer names files and the connection's entities with it.
	entityRE = regexp.MustCompile(`^[A-Z][A-Za-z0-9]{0,62}$`)
	// systemRE is a connection's name, which also names its secret.
	systemRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

// ValidEntity is whether s can name a canonical entity (SalesOrder).
func ValidEntity(s string) bool { return entityRE.MatchString(s) }

var textPicRE = regexp.MustCompile(`^X(?:\((\d+)\))?$|^X+$`)

// keyFits is whether a field can hold an idempotency key: text of at
// least 12 characters (the mainframe connector cuts a longer key with a
// hash, and refuses a shorter field).
func keyFits(p Program, name string) bool {
	for _, f := range p.Fields {
		if f.Name != name || !f.Top {
			continue
		}
		m := textPicRE.FindStringSubmatch(f.Picture)
		if m == nil {
			return false
		}
		n := len(f.Picture)
		if m[1] != "" {
			n, _ = strconv.Atoi(m[1])
		}
		return n >= 12
	}
	return false
}

func opName(p Program, by map[string]OperationSuggestion) string {
	if sg, ok := by[p.Name]; ok && validOp(sg.Operation) {
		return sg.Operation
	}
	return strings.ToLower(p.Name)
}

func validOp(s string) bool {
	if s == "" || len(s) > 63 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return s[0] != '-' && s[len(s)-1] != '-'
}

func kebab(s string) string {
	var b strings.Builder
	for i, c := range s {
		if c >= 'A' && c <= 'Z' {
			if i > 0 {
				b.WriteByte('-')
			}
			c += 'a' - 'A'
		}
		b.WriteRune(c)
	}
	return b.String()
}

func report(f *Findings, by map[string]OperationSuggestion, left map[string]string, o DraftOptions) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "# Legacy analysis: %s\n\n", o.System)
	fmt.Fprintf(&b, "%d programs, %d tables. Everything below is a draft: check it against the programs before it runs.\n\n", len(f.Programs), len(f.Tables))
	b.WriteString("## Programs\n\n| Program | Language | Callable | Does | Operation | Key / ID | Status |\n|---|---|---|---|---|---|---|\n")
	for _, p := range f.Programs {
		call := "no"
		if _, out := left[p.Name]; out {
			call = "not as named"
		} else if p.Online && p.Language == "cobol" {
			call = "yes (" + map[bool]string{true: "CICS", false: "CALL"}[p.CICS] + ")"
		} else if p.Online {
			call = "after a copybook is written"
		}
		op := "-"
		if strings.HasPrefix(call, "yes") {
			op = opName(p, by)
		}
		kid := strings.Trim(p.KeyField+" / "+p.IDField, " /")
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s |\n", p.Name, p.Language, call, p.Direction, op, or(kid, "-"), or(p.StatusField, "-"))
	}
	for _, p := range f.Programs {
		sg, ok := by[p.Name]
		noKey := p.Online && p.Language == "cobol" && p.Direction == "write" && (p.KeyField == "" || !keyFits(p, p.KeyField))
		why, out := left[p.Name]
		if len(p.Notes) == 0 && len(p.Tables) == 0 && !ok && !noKey && !out {
			continue
		}
		fmt.Fprintf(&b, "\n### %s (%s)\n\n", p.Name, p.File)
		if ok {
			fmt.Fprintf(&b, "Advisor: %s (%s, risk %s", sg.Summary, sg.Entity, sg.Risk)
			if sg.Undo != "" {
				fmt.Fprintf(&b, ", undone by %s", sg.Undo)
			}
			b.WriteString(").\n\n")
		}
		if len(p.Tables) > 0 {
			fmt.Fprintf(&b, "Tables: %s.\n", strings.Join(p.Tables, ", "))
			if len(p.Notes) > 0 {
				b.WriteString("\n")
			}
		}
		if out {
			fmt.Fprintf(&b, "- left out of the connection: %s\n", why)
		}
		for _, n := range p.Notes {
			fmt.Fprintf(&b, "- %s\n", n)
		}
		if noKey {
			b.WriteString("- no field looks like a reference the program could find a write again by: a retried call may make it twice. Add one (e.g. ORD-REF PIC X(20)) and have the program look it up, or keep retries off.\n")
		}
		if !p.Online || p.Language != "cobol" || out {
			cb := ""
			if p.Interface == "" {
				cb = " --copybook RECORD.cpy"
			}
			fmt.Fprintf(&b, "- to run its logic in a connector instead: `turgon legacy translate SOURCE-DIR --program %s%s --out connectors/legacy-%s`\n", p.Name, cb, strings.ToLower(p.Name))
		}
	}
	if len(f.Tables) > 0 {
		b.WriteString("\n## Tables\n\nChange capture (the debezium connector, from Db2 for z/OS or Db2 for i journals) can follow these to raise events when they change:\n\n| Table | Key | Columns |\n|---|---|---|\n")
		for _, t := range f.Tables {
			fmt.Fprintf(&b, "| %s | %s | %s |\n", t.Name, or(strings.Join(t.Key, ", "), "none: change capture needs one"), strings.Join(t.Columns, ", "))
		}
	}
	if len(f.Unsupported) > 0 {
		b.WriteString("\n## Not understood\n\n")
		for _, u := range f.Unsupported {
			fmt.Fprintf(&b, "- %s\n", u)
		}
	}
	return []byte(b.String())
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
