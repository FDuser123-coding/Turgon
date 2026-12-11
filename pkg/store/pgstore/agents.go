package pgstore

import (
	"context"
	"encoding/json"

	"github.com/fduser123-coding/turgon/pkg/legacy"
)

// Agents stores the console's AI agents' state.
type Agents struct{ s *Store }

// Agents returns the store of AI agents' state.
func (s *Store) Agents() Agents { return Agents{s} }

// All returns the state of every agent that has one; an agent not listed
// is enabled and was never checked.
func (a Agents) All(ctx context.Context) (map[string]legacy.AgentState, error) {
	ctx, cancel := context.WithTimeout(ctx, a.s.Timeout)
	defer cancel()
	rows, err := a.s.pool.Query(ctx, `SELECT name, enabled, changed_by, changed_at, reason, last_check FROM turgon_legacy_agents`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]legacy.AgentState{}
	for rows.Next() {
		var name string
		var st legacy.AgentState
		var check []byte
		if err := rows.Scan(&name, &st.Enabled, &st.ChangedBy, &st.ChangedAt, &st.Reason, &check); err != nil {
			return nil, err
		}
		if check != nil {
			var r legacy.CheckResult
			if json.Unmarshal(check, &r) == nil {
				st.LastCheck = &r
			}
		}
		out[name] = st
	}
	return out, rows.Err()
}

// SetEnabled turns an agent on or off.
func (a Agents) SetEnabled(ctx context.Context, name string, enabled bool, by, reason string) error {
	ctx, cancel := context.WithTimeout(ctx, a.s.Timeout)
	defer cancel()
	_, err := a.s.pool.Exec(ctx, `
		INSERT INTO turgon_legacy_agents (name, enabled, changed_by, changed_at, reason) VALUES ($1, $2, $3, now(), $4)
		ON CONFLICT (name) DO UPDATE SET enabled = EXCLUDED.enabled, changed_by = EXCLUDED.changed_by,
			changed_at = EXCLUDED.changed_at, reason = EXCLUDED.reason`, name, enabled, by, reason)
	return err
}

// Checked records an agent's last check.
func (a Agents) Checked(ctx context.Context, r legacy.CheckResult) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, a.s.Timeout)
	defer cancel()
	_, err = a.s.pool.Exec(ctx, `
		INSERT INTO turgon_legacy_agents (name, last_check) VALUES ($1, $2)
		ON CONFLICT (name) DO UPDATE SET last_check = EXCLUDED.last_check`, r.Agent, b)
	return err
}
