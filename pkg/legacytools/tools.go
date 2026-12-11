// Package legacytools serves the legacy code tools (turgon legacy) to other
// AI agents, over MCP and A2A: GitHub Copilot, Cursor, Claude Code, or an
// agent of your own. The calling agent is the intelligence: Turgon reads
// the sources, finds the programs and their records, and drafts the
// connection, the mappings and the connector module; the agent reads the
// programs and hands back its own reading (operations and mappings) or its
// translation, which Turgon writes into the drafts. Nothing is saved or
// deployed: the drafts go through the same review as turgon legacy's.
package legacytools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fduser123-coding/turgon/pkg/audit"
	"github.com/fduser123-coding/turgon/pkg/legacy"
	"github.com/fduser123-coding/turgon/pkg/mapping"
)

// AnalyzeInput is legacy_analyze's input.
type AnalyzeInput struct {
	Files []legacy.File `json:"files" jsonschema:"the sources: COBOL programs (.cbl), copybooks (.cpy), SQL DDL (.sql), RPG (.rpgle); each with its file name and its text"`
	// System names the drafted connection.
	System string `json:"system,omitempty" jsonschema:"the connection's name, lower case letters, digits and hyphens (default legacy)"`
	// Transport is mq (z/OS CICS) or dtaq (IBM i).
	Transport string `json:"transport,omitempty" jsonschema:"mq (z/OS CICS through the DPL bridge, the default) or dtaq (IBM i data queues)"`
	Encoding  string `json:"encoding,omitempty" jsonschema:"the EBCDIC code page (default IBM037; IBM280 Italian, IBM273 German...)"`
	// Suggestions is the calling agent's reading of the programs.
	Suggestions *legacy.Suggestions `json:"suggestions,omitempty" jsonschema:"your reading of the online programs, once you have read them (call without it first): per program, its operation (kebab-case, such as create-order), the canonical entity, its risk (high, low or read), the program that undoes it, a summary, and fields mapping canonical document fields (customerId, orderDate as YYYY-MM-DD, lines[{material, quantity, price}], externalId) to its request fields as JSONata expressions. The drafts then carry your mappings with origin ai, for a data steward to review."`
}

// AnalyzeOutput is what legacy_analyze drafted.
type AnalyzeOutput struct {
	// Programs are the programs found: their record (interface), fields
	// and logic, to read.
	Programs []Program      `json:"programs"`
	Tables   []legacy.Table `json:"tables"`
	// Connection is the drafted mainframe connection (YAML), when a
	// transport can call a program.
	Connection string `json:"connection,omitempty"`
	// Mappings are drafted mappings (YAML) by name: only with suggestions.
	Mappings map[string]string `json:"mappings,omitempty"`
	Report   string            `json:"report"`
	// Error says why no connection could be drafted.
	Error       string   `json:"error,omitempty"`
	Unsupported []string `json:"unsupported,omitempty"`
}

// Program is a program found, with its logic.
type Program struct {
	legacy.Program
	// Logic is the program's PROCEDURE DIVISION (or RPG calculations),
	// sequence numbers and comment lines removed.
	Logic string `json:"logic"`
}

// maxLogic keeps one program's logic within what an agent reads at once.
const maxLogic = 60000

// TranslateInput is legacy_translate's input.
type TranslateInput struct {
	Files    []legacy.File `json:"files" jsonschema:"the program's source and its copybooks"`
	Program  string        `json:"program" jsonschema:"the program to translate: its PROGRAM-ID, or the RPG source's name"`
	Copybook string        `json:"copybook,omitempty" jsonschema:"the copybook of the record it works on, for a program without a LINKAGE SECTION"`
	// Translation is the calling agent's translation of the logic.
	Translation *legacy.Translation `json:"translation,omitempty" jsonschema:"your translation of the program's logic (call without it first to get the scaffold and the logic to read): body is the body of a Java 21 method static void run(com.fasterxml.jackson.databind.node.ObjectNode rec), where rec holds the record decoded from its copybook by COBOL field names (text as String, numbers as BigDecimal with their scale); it reads the input fields and sets the output fields as the program does, keeping COBOL arithmetic, and throws IllegalArgumentException on bad input and UnsupportedOperationException where the program does file or table I/O or calls other programs. imports are extra Java imports; cases are test cases (a record in, the fields expected after); unclear lists what a reviewer must check."`
}

// TranslateOutput is the connector module.
type TranslateOutput struct {
	Module string `json:"module"`
	// Translated is whether the module carries a translation, or only the
	// scaffold around the original logic, kept as a comment.
	Translated bool `json:"translated"`
	// Files are the module's files by path (Gradle build, Java sources,
	// tests, REVIEW.md).
	Files  map[string]string `json:"files"`
	Review string            `json:"review"`
}

// Caller says who calls a tool, for the audit log.
type Caller func(ctx context.Context, req *mcp.CallToolRequest) (actor string, err error)

// Options configure the tools.
type Options struct {
	// Audit records each call: who, which tool, which files.
	Audit audit.Recorder
	// Caller identifies the caller; nil means the local user (stdio).
	Caller Caller
}

type tools struct{ opts Options }

// Register adds legacy_analyze and legacy_translate to an MCP server.
func Register(s *mcp.Server, opts Options) {
	t := &tools{opts}
	mcp.AddTool(s, &mcp.Tool{
		Name:  "legacy_analyze",
		Title: "Analyze legacy sources",
		Description: "Reads legacy sources (COBOL, copybooks, SQL DDL, RPG) and drafts how Turgon connects to them: the programs found with their records, fields and logic; " +
			"a mainframe connection that calls the online programs with their own copybooks; and a report of what to check. " +
			"Call it first without suggestions, read the programs, then call it again with your suggestions to get the mappings drafted. Nothing is saved or deployed.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)},
	}, t.analyze)
	mcp.AddTool(s, &mcp.Tool{
		Name:  "legacy_translate",
		Title: "Translate a legacy program into a connector",
		Description: "Writes a Java connector module for a legacy program no transport can call: the Gradle build, the endpoint that decodes and encodes the program's record, tests, and a review checklist. " +
			"Without a translation it is a scaffold with the program's logic kept as a comment, to read; with your translation it carries it, with your test cases. " +
			"The module is returned, not written or deployed: a person reviews it.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)},
	}, t.translate)
}

func ptr[T any](v T) *T { return &v }

func (t *tools) caller(ctx context.Context, req *mcp.CallToolRequest) (string, error) {
	if t.opts.Caller != nil {
		return t.opts.Caller(ctx, req)
	}
	if u, err := user.Current(); err == nil && u.Username != "" {
		return "local:" + u.Username, nil
	}
	return "local", nil
}

func (t *tools) record(actor, action string, data map[string]any) error {
	if t.opts.Audit == nil {
		return nil
	}
	_, err := t.opts.Audit.Record(actor, action, data)
	return err
}

func (t *tools) analyze(ctx context.Context, req *mcp.CallToolRequest, in AnalyzeInput) (*mcp.CallToolResult, AnalyzeOutput, error) {
	actor, err := t.caller(ctx, req)
	if err != nil {
		return nil, AnalyzeOutput{}, err
	}
	out, names, err := Analyze(in)
	if err != nil {
		return nil, AnalyzeOutput{}, err
	}
	if err := t.record(actor, "legacy.tool.analyze", map[string]any{
		"files": names, "programs": len(out.Programs), "suggestions": in.Suggestions != nil, "mappings": len(out.Mappings),
	}); err != nil {
		return nil, AnalyzeOutput{}, err
	}
	return nil, out, nil
}

func (t *tools) translate(ctx context.Context, req *mcp.CallToolRequest, in TranslateInput) (*mcp.CallToolResult, TranslateOutput, error) {
	actor, err := t.caller(ctx, req)
	if err != nil {
		return nil, TranslateOutput{}, err
	}
	out, names, err := Translate(in)
	if err != nil {
		return nil, TranslateOutput{}, err
	}
	if err := t.record(actor, "legacy.tool.translate", map[string]any{
		"files": names, "program": in.Program, "module": out.Module, "translated": out.Translated,
	}); err != nil {
		return nil, TranslateOutput{}, err
	}
	return nil, out, nil
}

// Analyze runs legacy_analyze; it returns the names of the files read.
func Analyze(in AnalyzeInput) (AnalyzeOutput, []string, error) {
	if in.System == "" {
		in.System = "legacy"
	}
	if in.Transport != "" && in.Transport != "mq" && in.Transport != "dtaq" {
		return AnalyzeOutput{}, nil, errors.New("transport must be mq (z/OS CICS) or dtaq (IBM i)")
	}
	dir, names, err := legacy.WriteSources(in.Files)
	if err != nil {
		return AnalyzeOutput{}, nil, err
	}
	defer os.RemoveAll(dir)
	f, err := legacy.Analyze(dir)
	if err != nil {
		return AnalyzeOutput{}, nil, err
	}
	if in.Suggestions != nil {
		if err := checkSuggestions(f, in.Suggestions); err != nil {
			return AnalyzeOutput{}, nil, err
		}
	}
	opts := legacy.DraftOptions{System: in.System, Transport: in.Transport, Encoding: in.Encoding}
	out := AnalyzeOutput{Programs: []Program{}, Tables: f.Tables, Unsupported: f.Unsupported}
	for _, p := range f.Programs {
		logic := p.Procedure
		if len(logic) > maxLogic {
			logic = logic[:maxLogic] + "\n... (cut: the rest is in " + p.File + ")"
		}
		out.Programs = append(out.Programs, Program{Program: p, Logic: logic})
	}
	if out.Tables == nil {
		out.Tables = []legacy.Table{}
	}
	d, err := legacy.MakeDraft(f, in.Suggestions, opts)
	if err != nil {
		out.Error = err.Error()
		out.Report = string(legacy.Report(f, in.Suggestions, opts))
		return out, names, nil
	}
	out.Connection, out.Report = string(d.Connection), string(d.Report)
	if len(d.Mappings) > 0 {
		out.Mappings = map[string]string{}
		for n, m := range d.Mappings {
			out.Mappings[n] = string(m)
		}
	}
	return out, names, nil
}

// checkSuggestions refuses suggestions for programs that are not there,
// and mappings whose expressions are not JSONata.
func checkSuggestions(f *legacy.Findings, s *legacy.Suggestions) error {
	known := map[string]bool{}
	for _, p := range f.Programs {
		known[strings.ToUpper(p.Name)] = true
	}
	var unknown []string
	for _, op := range s.Operations {
		if !known[strings.ToUpper(op.Program)] {
			unknown = append(unknown, op.Program)
		}
		if op.Entity != "" && !legacy.ValidEntity(op.Entity) {
			return fmt.Errorf("%s: entity %q is not a canonical entity's name (such as SalesOrder)", op.Program, op.Entity)
		}
		for _, fm := range op.Fields {
			if fm.Target == "" || fm.Expression == "" {
				return errors.New(op.Program + ": a field mapping needs a target and an expression")
			}
			if err := mapping.Check(fm.Expression); err != nil {
				return fmt.Errorf("%s: %s: %w", op.Program, fm.Target, err)
			}
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return errors.New("suggestions name programs not in the sources: " + strings.Join(unknown, ", "))
	}
	return nil
}

// Translate runs legacy_translate; it returns the names of the files read.
func Translate(in TranslateInput) (TranslateOutput, []string, error) {
	if in.Program == "" {
		return TranslateOutput{}, nil, errors.New("program is required")
	}
	dir, names, err := legacy.WriteSources(in.Files)
	if err != nil {
		return TranslateOutput{}, nil, err
	}
	defer os.RemoveAll(dir)
	f, err := legacy.Analyze(dir)
	if err != nil {
		return TranslateOutput{}, nil, err
	}
	var p *legacy.Program
	var found []string
	for i := range f.Programs {
		found = append(found, f.Programs[i].Name)
		if strings.EqualFold(f.Programs[i].Name, in.Program) {
			p = &f.Programs[i]
		}
	}
	if p == nil {
		sort.Strings(found)
		return TranslateOutput{}, nil, errors.New("no program " + in.Program + " in the sources (found: " + strings.Join(found, ", ") + ")")
	}
	if strings.TrimSpace(in.Copybook) != "" {
		p.SetInterface(in.Copybook)
	}
	if in.Translation != nil && strings.TrimSpace(in.Translation.Body) == "" {
		return TranslateOutput{}, nil, errors.New("translation.body is empty: leave translation out for the scaffold")
	}
	m, err := legacy.Translate(*p, in.Translation)
	if err != nil {
		return TranslateOutput{}, nil, err
	}
	out := TranslateOutput{Module: m.Name, Translated: m.Translated, Files: map[string]string{}, Review: string(m.Files["REVIEW.md"])}
	for path, data := range m.Files {
		out.Files[path] = string(data)
	}
	return out, names, nil
}
