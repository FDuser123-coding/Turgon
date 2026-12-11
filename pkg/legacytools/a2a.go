package legacytools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/a2aproject/a2a-go/a2a"
	"github.com/a2aproject/a2a-go/a2asrv"
	"github.com/a2aproject/a2a-go/a2asrv/eventqueue"
)

// The A2A agent: skills legacy_analyze and legacy_translate, called with a
// data part {"skill": ..., "arguments": {...}} (the tools' input), answered
// with a message holding a data part (the tools' output).

const cardPath = "/.well-known/agent-card.json"

type actorKey struct{}

// WithActor is the context an A2A request runs in: who calls, for the audit log.
func WithActor(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, actorKey{}, actor)
}

type executor struct{ t *tools }

var _ a2asrv.AgentExecutor = executor{}

// A2A serves the agent card and the JSON-RPC endpoint at base (such as
// /a2a). Requests' contexts must carry the caller (WithActor).
func A2A(base, url, version string, opts Options) http.Handler {
	card := &a2a.AgentCard{
		Name: "Turgon legacy code tools",
		Description: "Reads legacy sources (COBOL, copybooks, SQL DDL, RPG) and drafts how Turgon connects to them; writes Java connector modules for programs no transport can call. " +
			`Send a data part {"skill": ..., "arguments": {...}}. Nothing is saved or deployed: drafts are for a person to review.`,
		URL:                url,
		Version:            version,
		ProtocolVersion:    "0.3.0",
		PreferredTransport: a2a.TransportProtocolJSONRPC,
		DefaultInputModes:  []string{"application/json"},
		DefaultOutputModes: []string{"application/json"},
		Skills: []a2a.AgentSkill{
			{ID: "legacy_analyze", Name: "Analyze legacy sources", Tags: []string{"legacy", "cobol", "rpg", "mainframe"},
				Description: "The programs found with their records, fields and logic; a drafted mainframe connection; a report. With arguments.suggestions (your reading of the programs), drafted mappings too.",
				Examples:    []string{`{"skill": "legacy_analyze", "arguments": {"files": [{"name": "ORDCRT.cbl", "content": "..."}], "system": "zos-orders"}}`}},
			{ID: "legacy_translate", Name: "Translate a legacy program into a connector", Tags: []string{"legacy", "cobol", "java"},
				Description: "A Java connector module for a program: a scaffold with its logic to read, or, with arguments.translation (your Java), the translated module with your test cases.",
				Examples:    []string{`{"skill": "legacy_translate", "arguments": {"files": [{"name": "PRICECALC.cbl", "content": "..."}], "program": "PRICECALC"}}`}},
		},
	}
	rpc := a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(executor{&tools{opts}}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == base+cardPath {
			c := *card
			if c.URL == "" {
				scheme := "http"
				if r.TLS != nil {
					scheme = "https"
				}
				c.URL = scheme + "://" + r.Host + base
			}
			a2asrv.NewStaticAgentCardHandler(&c).ServeHTTP(w, r)
			return
		}
		rpc.ServeHTTP(w, r)
	})
}

type skillCall struct {
	Skill     string          `json:"skill"`
	Arguments json.RawMessage `json:"arguments"`
}

func parse(m *a2a.Message) (skillCall, error) {
	if m != nil {
		for _, p := range m.Parts {
			d, ok := p.(a2a.DataPart)
			if !ok {
				continue
			}
			b, _ := json.Marshal(d.Data)
			var c skillCall
			dec := json.NewDecoder(strings.NewReader(string(b)))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&c); err != nil || c.Skill == "" {
				break
			}
			return c, nil
		}
	}
	return skillCall{}, errors.New(`send a data part {"skill": "legacy_analyze" or "legacy_translate", "arguments": {...}}`)
}

func decode(raw json.RawMessage, into any) error {
	if len(raw) == 0 {
		return errors.New("arguments are required")
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return fmt.Errorf("arguments: %w", err)
	}
	return nil
}

// Execute runs the skill and answers with its output, or the error as text.
func (e executor) Execute(ctx context.Context, rc *a2asrv.RequestContext, q eventqueue.Queue) error {
	answer := func(part a2a.Part) error {
		m := a2a.NewMessage(a2a.MessageRoleAgent, part)
		m.ContextID = rc.ContextID
		return q.Write(ctx, m)
	}
	failed := func(err error) error { return answer(a2a.TextPart{Text: "error: " + err.Error()}) }
	actor, _ := ctx.Value(actorKey{}).(string)
	if actor == "" {
		return failed(errors.New("not authenticated"))
	}
	c, err := parse(rc.Message)
	if err != nil {
		return failed(err)
	}
	var out any
	switch c.Skill {
	case "legacy_analyze":
		var in AnalyzeInput
		if err := decode(c.Arguments, &in); err != nil {
			return failed(err)
		}
		o, names, err := Analyze(in)
		if err != nil {
			return failed(err)
		}
		if err := e.t.record(actor, "legacy.tool.analyze", map[string]any{
			"via": "a2a", "files": names, "programs": len(o.Programs), "suggestions": in.Suggestions != nil, "mappings": len(o.Mappings),
		}); err != nil {
			return err
		}
		out = o
	case "legacy_translate":
		var in TranslateInput
		if err := decode(c.Arguments, &in); err != nil {
			return failed(err)
		}
		o, names, err := Translate(in)
		if err != nil {
			return failed(err)
		}
		if err := e.t.record(actor, "legacy.tool.translate", map[string]any{
			"via": "a2a", "files": names, "program": in.Program, "module": o.Module, "translated": o.Translated,
		}); err != nil {
			return err
		}
		out = o
	default:
		return failed(fmt.Errorf("no skill %q: legacy_analyze or legacy_translate", c.Skill))
	}
	b, err := json.Marshal(out)
	if err != nil {
		return err
	}
	var data map[string]any
	if err := json.Unmarshal(b, &data); err != nil {
		return err
	}
	return answer(a2a.DataPart{Data: data})
}

// Cancel has nothing to stop: a skill runs in one go.
func (executor) Cancel(context.Context, *a2asrv.RequestContext, eventqueue.Queue) error {
	return errors.New("legacy skills run in one go and cannot be canceled")
}
