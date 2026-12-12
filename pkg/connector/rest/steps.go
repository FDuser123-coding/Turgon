package rest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

// Step is one call of a write that takes several, in order: an order's
// header, then each of its lines, then its confirmation, as Infor M3's
// OIS100MI wants (AddBatchHead, AddBatchLine, Confirm). A step's path and
// fields can use the payload's fields, the write's {{idempotencyKey}},
// what earlier steps returned ({{steps.head.ORNO}}) and, in a forEach
// step, the current item ({{item.material}}).
type Step struct {
	// Name keys the step's result under steps.<name>.
	Name   string `json:"name"`
	Method string `json:"method"`
	Path   string `json:"path"`
	// BodyFormat is "json" (default), "query" or "none", as an operation's.
	BodyFormat string `json:"bodyFormat,omitempty"`
	// Fields maps API fields to values: a payload field, item.<field>,
	// steps.<name>.<field> or idempotencyKey.
	Fields    map[string]string `json:"fields,omitempty"`
	Constants map[string]any    `json:"constants,omitempty"`
	// ForEach is a payload list: one call per item; the step's result is
	// then the list of the calls' results.
	ForEach    string `json:"forEach,omitempty"`
	ErrorField string `json:"errorField,omitempty"`
	// Result is the part of the response kept as the step's result.
	Result string `json:"result,omitempty"`
}

var stepNameRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)

func (op Operation) validateSteps(name string) error {
	if len(op.Steps) == 0 {
		return nil
	}
	if len(op.Fields) > 0 || len(op.Constants) > 0 || op.Capture != nil || op.Restore || op.KeyField != "" || op.BodyFormat != "" || op.IDFrom != "" {
		return fmt.Errorf("operation %s: with steps, fields, constants and the body belong to each step", name)
	}
	seen := map[string]bool{}
	for i, s := range op.Steps {
		where := fmt.Sprintf("operation %s step %d", name, i+1)
		if !stepNameRE.MatchString(s.Name) || seen[s.Name] {
			return fmt.Errorf("%s: a unique name of letters, digits and _ is required", where)
		}
		seen[s.Name] = true
		switch s.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		default:
			return fmt.Errorf("%s: method must be POST, PUT, PATCH or DELETE", where)
		}
		if !strings.HasPrefix(s.Path, "/") {
			return fmt.Errorf("%s: path must start with /", where)
		}
		switch s.BodyFormat {
		case "", "json", "query", "none":
		default:
			return fmt.Errorf("%s: bodyFormat must be json, query or none", where)
		}
	}
	for k := range op.Output {
		if !stepNameRE.MatchString(k) {
			return fmt.Errorf("operation %s: output name %q", name, k)
		}
	}
	return nil
}

// stepValues resolves a step's fields against the variables.
func (s Step) values(vars map[string]any) (map[string]any, error) {
	out := map[string]any{}
	for api, ref := range s.Fields {
		v := lookup(vars, ref)
		if v == nil {
			return nil, fmt.Errorf("%w: step %s needs %s for %s", writeguard.ErrInvalid, s.Name, ref, api)
		}
		out[api] = v
	}
	if len(s.Constants) > 0 {
		raw, _ := json.Marshal(s.Constants)
		var fixed map[string]any
		_ = json.Unmarshal(raw, &fixed)
		for k, v := range fixed {
			out[k] = v
		}
	}
	return out, nil
}

func (s Step) body(vals map[string]any) any {
	switch s.BodyFormat {
	case "none":
		return nil
	case "query":
		return queryBody(vals)
	}
	return nest(vals)
}

// items is the list a forEach step runs over, or one nil item.
func (s Step) items(doc map[string]any) ([]any, error) {
	if s.ForEach == "" {
		return []any{nil}, nil
	}
	list, ok := lookup(doc, s.ForEach).([]any)
	if !ok || len(list) == 0 {
		return nil, fmt.Errorf("%w: step %s runs for each of %s, which is not a list with items", writeguard.ErrInvalid, s.Name, s.ForEach)
	}
	return list, nil
}

// commitSteps runs a multi-call write. A step that fails stops the write:
// the calls before it stay made (an M3 batch order left unconfirmed), and
// a retry starts again from the first step.
func (c *Conn) commitSteps(ctx context.Context, op Operation, doc map[string]any, key string) (json.RawMessage, error) {
	results := map[string]any{}
	vars := make(map[string]any, len(doc)+2)
	for k, v := range doc {
		vars[k] = v
	}
	if key != "" {
		vars["idempotencyKey"] = key
	}
	vars["steps"] = results
	for _, s := range op.Steps {
		items, err := s.items(doc)
		if err != nil {
			return nil, err
		}
		var outs []any
		for _, item := range items {
			v := vars
			if s.ForEach != "" {
				v = make(map[string]any, len(vars)+1)
				for k, x := range vars {
					v[k] = x
				}
				v["item"] = item
			}
			path, _, err := render(s.Path, v)
			if err != nil {
				return nil, err
			}
			vals, err := s.values(v)
			if err != nil {
				return nil, err
			}
			var resp any
			if _, err := c.doH(ctx, s.Method, path, nil, headerOf(op.Headers), s.body(vals), &resp); err != nil {
				return nil, fmt.Errorf("step %s: %w", s.Name, classify(err))
			}
			if s.ErrorField != "" {
				if msg := lookup(resp, s.ErrorField); msg != nil && fmt.Sprint(msg) != "" {
					return nil, fmt.Errorf("%w: step %s refused: %v", writeguard.ErrInvalid, s.Name, msg)
				}
			}
			outs = append(outs, lookup(resp, s.Result))
		}
		if s.ForEach != "" {
			results[s.Name] = outs
		} else {
			results[s.Name] = outs[0]
		}
	}
	res := map[string]any{"steps": results}
	for name, ref := range op.Output {
		res[name] = lookup(vars, ref)
	}
	return json.Marshal(res)
}

// previewSteps lists the calls a multi-call write would make; values from
// earlier steps are shown as the references they are.
func (op Operation) previewSteps(doc map[string]any) (json.RawMessage, error) {
	var calls []any
	for _, s := range op.Steps {
		items, err := s.items(doc)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			v := map[string]any{"item": item}
			for k, x := range doc {
				v[k] = x
			}
			fields := map[string]any{}
			for api, ref := range s.Fields {
				if x := lookup(v, ref); x != nil {
					fields[api] = x
				} else {
					fields[api] = "{{" + ref + "}}"
				}
			}
			for k, x := range s.Constants {
				fields[k] = x
			}
			calls = append(calls, map[string]any{"step": s.Name, "request": s.Method + " " + s.Path, "fields": fields})
		}
	}
	return json.Marshal(map[string]any{"mode": "request", "calls": calls})
}
