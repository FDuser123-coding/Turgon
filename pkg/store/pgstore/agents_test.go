package pgstore

import (
	"context"
	"testing"
	"time"

	"github.com/fduser123-coding/turgon/pkg/legacy"
)

func TestAgentStates(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	a := st.Agents()
	// A check of an agent nobody turned off leaves it on.
	if err := a.Checked(ctx, legacy.CheckResult{Agent: "claude", At: time.Now(), Suggest: legacy.Step{OK: true, Detail: "ORDCRT"}}); err != nil {
		t.Fatal(err)
	}
	if err := a.SetEnabled(ctx, "local", false, "olga@example.com", "GPU node down"); err != nil {
		t.Fatal(err)
	}
	all, err := a.All(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("%+v %v", all, err)
	}
	if c := all["claude"]; !c.Enabled || c.LastCheck == nil || c.LastCheck.Suggest.Detail != "ORDCRT" {
		t.Fatalf("claude: %+v", c)
	}
	if l := all["local"]; l.Enabled || l.ChangedBy != "olga@example.com" || l.Reason != "GPU node down" || l.ChangedAt == nil {
		t.Fatalf("local: %+v", l)
	}
	// Turned back on, its last check kept.
	if err := a.Checked(ctx, legacy.CheckResult{Agent: "local", Translate: legacy.Step{Error: "timeout"}}); err != nil {
		t.Fatal(err)
	}
	if err := a.SetEnabled(ctx, "local", true, "olga@example.com", ""); err != nil {
		t.Fatal(err)
	}
	all, _ = a.All(ctx)
	if l := all["local"]; !l.Enabled || l.LastCheck == nil || l.LastCheck.Translate.Error != "timeout" {
		t.Fatalf("local: %+v", l)
	}
}
