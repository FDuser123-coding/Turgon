package legacy

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fduser123-coding/turgon/pkg/mapping"
)

// The sample sources an agent check sends: Turgon's own test programs, never
// a customer's code.
//
//go:embed testdata/src/cobol/ORDCRT.cbl testdata/src/copy/ORDCOMM.cpy testdata/src/cobol/PRICECALC.cbl
var sample embed.FS

// Step is one part of an agent check.
type Step struct {
	OK    bool          `json:"ok"`
	Took  time.Duration `json:"took"`
	Error string        `json:"error,omitempty"`
	// Detail says what the agent answered, in a few words.
	Detail string `json:"detail,omitempty"`
}

// CheckResult is what checking an agent found.
type CheckResult struct {
	Agent     string    `json:"agent"`
	At        time.Time `json:"at"`
	Suggest   Step      `json:"suggest"`
	Translate Step      `json:"translate"`
}

// OK is whether both steps passed.
func (r CheckResult) OK() bool { return r.Suggest.OK && r.Translate.OK }

// SampleFindings is the analysis of the sample sources an agent check uses.
func SampleFindings() (*Findings, error) {
	dir, err := os.MkdirTemp("", "turgon-agent-check-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	for _, p := range []string{"testdata/src/cobol/ORDCRT.cbl", "testdata/src/copy/ORDCOMM.cpy", "testdata/src/cobol/PRICECALC.cbl"} {
		b, err := sample.ReadFile(p)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(p)), b, 0o600); err != nil {
			return nil, err
		}
	}
	return Analyze(dir)
}

// Check asks the agent what it would be asked for real, about Turgon's
// sample programs: to propose ORDCRT's operation and mappings, and to
// translate PRICECALC. It checks the answers are usable (the program it
// was asked about, expressions that compile, a module that can be
// written), not that they are right: that is a person's review.
func Check(ctx context.Context, a Agent) CheckResult {
	r := CheckResult{Agent: a.Name, At: time.Now().UTC()}
	f, err := SampleFindings()
	if err != nil {
		r.Suggest.Error, r.Translate.Error = err.Error(), err.Error()
		return r
	}
	r.Suggest = step(func() (string, error) {
		s, err := a.Advisor.Suggest(ctx, f)
		if err != nil {
			return "", err
		}
		for _, op := range s.Operations {
			if !strings.EqualFold(op.Program, "ORDCRT") {
				continue
			}
			if len(op.Fields) == 0 {
				return "", errors.New("it named ORDCRT's operation but mapped no field")
			}
			for _, fm := range op.Fields {
				if err := mapping.Check(fm.Expression); err != nil {
					return "", fmt.Errorf("its expression for %s is not JSONata: %v", fm.Target, err)
				}
			}
			return fmt.Sprintf("ORDCRT: %s, %d fields mapped", op.Operation, len(op.Fields)), nil
		}
		return "", fmt.Errorf("it proposed nothing for ORDCRT (%d operations)", len(s.Operations))
	})
	var calc *Program
	for i := range f.Programs {
		if f.Programs[i].Name == "PRICECALC" {
			calc = &f.Programs[i]
		}
	}
	r.Translate = step(func() (string, error) {
		if calc == nil {
			return "", errors.New("the sample has no PRICECALC")
		}
		t, err := a.Advisor.Translate(ctx, *calc)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(t.Body) == "" {
			return "", errors.New("it answered with an empty method body")
		}
		m, err := Translate(*calc, t)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s: %d lines of Java, %d test cases", m.Name, strings.Count(t.Body, "\n")+1, len(t.Cases)), nil
	})
	return r
}

func step(fn func() (string, error)) Step {
	start := time.Now()
	detail, err := fn()
	s := Step{OK: err == nil, Took: time.Since(start).Round(time.Millisecond), Detail: detail}
	if err != nil {
		s.Error = clip(err.Error(), 600)
	}
	return s
}

// AgentState is what the console keeps about an agent: whether an operator
// turned it off, who and why, and its last check.
type AgentState struct {
	Enabled   bool         `json:"enabled"`
	ChangedBy string       `json:"changedBy,omitempty"`
	ChangedAt *time.Time   `json:"changedAt,omitempty"`
	Reason    string       `json:"reason,omitempty"`
	LastCheck *CheckResult `json:"lastCheck,omitempty"`
}
