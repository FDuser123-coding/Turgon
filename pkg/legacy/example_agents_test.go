package legacy

import (
	"path/filepath"
	"testing"
)

// The example agents file is valid.
func TestExampleAgents(t *testing.T) {
	agents, err := LoadAgents(filepath.Join("..", "..", "deploy", "legacy", "agents.yaml"))
	if err != nil || len(agents) != 7 {
		t.Fatalf("%d %v", len(agents), err)
	}
	for _, a := range agents {
		if _, err := a.info(); err != nil {
			t.Fatalf("%s: %v", a.Name, err)
		}
	}
}
