package legacy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// Advisor reads what the static analysis found and proposes what needs
// judgment: what each program does in business terms and how the canonical
// model maps to its fields, and Java translations of programs no transport
// can call. Its proposals are drafts for a person to review.
type Advisor interface {
	Suggest(ctx context.Context, f *Findings) (*Suggestions, error)
	Translate(ctx context.Context, p Program) (*Translation, error)
}

// Suggestions are the advisor's reading of the programs.
type Suggestions struct {
	Operations []OperationSuggestion `json:"operations"`
}

// OperationSuggestion names a program's operation and maps the canonical
// model to its request fields.
type OperationSuggestion struct {
	Program string `json:"program"`
	// Operation is a kebab-case name for what it does (create-order).
	Operation string `json:"operation"`
	// Entity is the canonical entity it acts on (SalesOrder, Customer...).
	Entity string `json:"entity"`
	// Risk is high (it creates or changes business records), low or read.
	Risk string `json:"risk"`
	// Undo names the program's operation that reverses it, if any.
	Undo    string         `json:"undo"`
	Summary string         `json:"summary"`
	Fields  []FieldMapping `json:"fields"`
}

// FieldMapping maps a canonical document field to a program field.
type FieldMapping struct {
	Target     string  `json:"target"`
	Expression string  `json:"expression"`
	Confidence float64 `json:"confidence"`
	Rationale  string  `json:"rationale"`
}

// Translation is a program translated to Java.
type Translation struct {
	// Body is the body of a Java method run(ObjectNode rec): it reads the
	// record's fields (COBOL names) and sets the reply's, as the program
	// does with its COMMAREA.
	Body string `json:"body"`
	// Imports are extra Java imports the body needs.
	Imports []string `json:"imports"`
	// Cases are examples drawn from the program's logic: a record in and
	// the fields it should hold after the program ran.
	Cases []Case `json:"cases"`
	// Unclear lists what the program does that the translation could not
	// follow faithfully (file I/O, CALLs, dates): what a reviewer must check.
	Unclear []string `json:"unclear"`
}

// Case is a translation's test case.
type Case struct {
	Name   string         `json:"name"`
	Input  map[string]any `json:"input"`
	Expect map[string]any `json:"expect"`
}

// Model answers one request with a JSON object that matches its schema.
// Each AI provider is a Model; Advise turns one into an Advisor.
type Model interface {
	Answer(ctx context.Context, req Request, out any) error
}

// Request is one question for a model: the answer is an object matching
// Schema (JSON Schema, every object closed and every property required),
// decoded into the out argument of Answer.
type Request struct {
	System      string
	Prompt      string
	Name        string // of the answer (a tool's name, a schema's name)
	Description string
	Schema      map[string]any
}

// Advise returns an Advisor that asks m.
func Advise(m Model) Advisor { return advisor{m} }

type advisor struct{ m Model }

// Claude is a Model on the Claude API (ANTHROPIC_API_KEY, or a profile
// from ant auth login).
type Claude struct {
	Client    anthropic.Client
	Model     string
	MaxTokens int64
}

// NewClaude returns an advisor on Claude Opus 5.5 with the environment's
// credentials (and options, such as a base URL).
func NewClaude(opts ...option.RequestOption) *Claude {
	return &Claude{Client: anthropic.NewClient(opts...), Model: "claude-opus-5-5", MaxTokens: 16000}
}

const system = `You are reviewing legacy source code for an integration platform, Turgon, which calls mainframe and IBM i programs with the records their copybooks describe, and maps them to a canonical model. Your output is a draft a person reviews before anything runs: be precise, and say what you are unsure of rather than guessing.`

// Answer asks for one answer through a tool with a strict schema, and
// decodes it into out.
func (c *Claude) Answer(ctx context.Context, req Request, out any) error {
	tool, schema := req.Name, req.Schema
	t := anthropic.ToolParam{
		Name:        tool,
		Description: anthropic.String(req.Description),
		InputSchema: anthropic.ToolInputSchemaParam{Properties: schema["properties"], Required: toStrings(schema["required"])},
		Strict:      anthropic.Bool(true),
	}
	t.InputSchema.ExtraFields = map[string]any{"additionalProperties": false}
	resp, err := c.Client.Messages.New(ctx, anthropic.MessageNewParams{
		Model:     c.Model,
		MaxTokens: c.MaxTokens,
		Thinking:  anthropic.ThinkingConfigParamUnion{OfAdaptive: &anthropic.ThinkingConfigAdaptiveParam{}},
		// Reading legacy logic faithfully is worth thinking about.
		OutputConfig: anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffortHigh},
		System:       []anthropic.TextBlockParam{{Text: req.System}},
		Tools:        []anthropic.ToolUnionParam{{OfTool: &t}},
		Messages:     []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(req.Prompt + "\n\nAnswer by calling the " + tool + " tool once."))},
	})
	if err != nil {
		var apiErr *anthropic.Error
		if errors.As(err, &apiErr) {
			return fmt.Errorf("claude: HTTP %d: %w", apiErr.StatusCode, err)
		}
		return fmt.Errorf("claude: %w", err)
	}
	if resp.StopReason == anthropic.StopReasonRefusal {
		return fmt.Errorf("claude declined: %s", resp.StopDetails.Explanation)
	}
	for _, block := range resp.Content {
		if u, ok := block.AsAny().(anthropic.ToolUseBlock); ok && u.Name == tool {
			if err := json.Unmarshal([]byte(u.JSON.Input.Raw()), out); err != nil {
				return fmt.Errorf("claude: %s: %w", tool, err)
			}
			return nil
		}
	}
	return fmt.Errorf("claude answered without calling %s (stop reason %s)", tool, resp.StopReason)
}

func toStrings(v any) []string {
	out, _ := v.([]string)
	return out
}

// ask puts a question to the model with the advisor's system prompt. The
// schema's top level is an object like the others.
func (a advisor) ask(ctx context.Context, prompt, name, desc string, schema map[string]any, out any) error {
	schema["type"], schema["additionalProperties"] = "object", false
	return a.m.Answer(ctx, Request{System: system, Prompt: prompt, Name: name, Description: desc, Schema: schema}, out)
}

func obj(props map[string]any, required ...string) map[string]any {
	return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
}

func str() map[string]any { return map[string]any{"type": "string"} }

// Suggest asks the model what the programs do and how the canonical model maps to them.
func (c advisor) Suggest(ctx context.Context, f *Findings) (*Suggestions, error) {
	var b strings.Builder
	b.WriteString("These programs were found. For each online program (it has an interface), name the operation it performs, the canonical entity, its risk, which other program undoes it, and map canonical document fields to its request fields as JSONata expressions over the canonical document (fields such as customerId, orderDate as YYYY-MM-DD, lines[{material, quantity, price}], externalId). Leave out output-only fields (return codes, numbers the program assigns).\n\n")
	for _, p := range f.Programs {
		if !p.Online {
			continue
		}
		fmt.Fprintf(&b, "## %s (%s, %s)\n\nInterface:\n```\n%s\n```\n\nLogic:\n```\n%s\n```\n\n", p.Name, p.Language, p.Direction, p.Interface, clip(p.Procedure, 12000))
	}
	mapping := obj(map[string]any{"target": str(), "expression": str(), "confidence": map[string]any{"type": "number"}, "rationale": str()},
		"target", "expression", "confidence", "rationale")
	op := obj(map[string]any{"program": str(), "operation": str(), "entity": str(), "risk": map[string]any{"type": "string", "enum": []string{"high", "low", "read"}},
		"undo": str(), "summary": str(), "fields": map[string]any{"type": "array", "items": mapping}},
		"program", "operation", "entity", "risk", "undo", "summary", "fields")
	schema := map[string]any{"properties": map[string]any{"operations": map[string]any{"type": "array", "items": op}}, "required": []string{"operations"}}
	var out Suggestions
	if err := c.ask(ctx, b.String(), "propose_operations", "Proposes each program's operation and field mapping.", schema, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Translate asks the model to translate a program's logic to Java.
func (c advisor) Translate(ctx context.Context, p Program) (*Translation, error) {
	prompt := fmt.Sprintf(`Translate the %s program %s to the body of a Java 21 method:

    static void run(com.fasterxml.jackson.databind.node.ObjectNode rec)

rec holds the program's interface record decoded from its copybook: each elementary field by its COBOL name (text as String, numbers as BigDecimal with their scale; groups as nested objects, OCCURS as arrays). Arithmetic that overflows a picture or bad input should throw an IllegalArgumentException with the program's message. The method must do what the program does to that record: read its input fields and set its output fields (rec.put(...)). Keep COBOL's arithmetic (BigDecimal, the pictures' scales, truncation where COBOL truncates). Where the program reads or writes files or tables, or calls other programs, do not invent data: list it in unclear and throw an UnsupportedOperationException naming it at that point. Propose test cases drawn from the logic.

Interface:
%s

Logic:
%s`, p.Language, p.Name, "```\n"+p.Interface+"\n```", "```\n"+clip(p.Procedure, 40000)+"\n```")
	// Strict tools take no free-form objects: the cases' records come as JSON text.
	tc := obj(map[string]any{"name": str(), "input": str(), "expect": str()}, "name", "input", "expect")
	schema := map[string]any{"properties": map[string]any{
		"body": str(), "imports": map[string]any{"type": "array", "items": str()},
		"cases": map[string]any{"type": "array", "items": tc}, "unclear": map[string]any{"type": "array", "items": str()},
	}, "required": []string{"body", "imports", "cases", "unclear"}}
	var raw struct {
		Body    string   `json:"body"`
		Imports []string `json:"imports"`
		Cases   []struct {
			Name   string `json:"name"`
			Input  string `json:"input"`
			Expect string `json:"expect"`
		} `json:"cases"`
		Unclear []string `json:"unclear"`
	}
	if err := c.ask(ctx, prompt+"\n\nGive each case's input and expect as a JSON object of COBOL field names, written as text.", "translation", "The program translated to Java, with test cases.", schema, &raw); err != nil {
		return nil, err
	}
	out := Translation{Body: raw.Body, Imports: raw.Imports, Unclear: raw.Unclear}
	for _, rc := range raw.Cases {
		c := Case{Name: rc.Name}
		if json.Unmarshal([]byte(rc.Input), &c.Input) != nil || json.Unmarshal([]byte(rc.Expect), &c.Expect) != nil {
			out.Unclear = append(out.Unclear, "the advisor's case "+rc.Name+" was not a JSON object: left out")
			continue
		}
		out.Cases = append(out.Cases, c)
	}
	return &out, nil
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "\n... (cut)"
}
