package console

import (
	"context"
	"net/http"
	"strings"

	"github.com/fduser123-coding/turgon/pkg/connector"
)

// SweepLister lists how the sweeps stand (pgstore.Store).
type SweepLister interface {
	SweepStatuses(ctx context.Context) ([]connector.SweepStatus, error)
}

// Sweep is a sweep's status with its workflow, endpoint and event apart.
type Sweep struct {
	connector.SweepStatus
	Workflow string `json:"workflow"`
	Endpoint string `json:"endpoint"`
	Event    string `json:"event"`
}

// SplitSweep reads a sweep's name, workflow@endpoint/event#sweep.
func SplitSweep(st connector.SweepStatus) Sweep {
	out := Sweep{SweepStatus: st}
	name := strings.TrimSuffix(st.Sweep, "#sweep")
	wf, rest, ok := strings.Cut(name, "@")
	if !ok {
		out.Workflow = name
		return out
	}
	out.Workflow = wf
	out.Endpoint, out.Event, _ = strings.Cut(rest, "/")
	return out
}

func (s *Server) sweeps(w http.ResponseWriter, r *http.Request) {
	out := []Sweep{}
	if s.cfg.Sweeps == nil {
		writeJSON(w, http.StatusOK, out)
		return
	}
	sts, err := s.cfg.Sweeps.SweepStatuses(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "sweeps: "+err.Error())
		return
	}
	for _, st := range sts {
		out = append(out, SplitSweep(st))
	}
	writeJSON(w, http.StatusOK, out)
}
