package console

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// AlertSource lists the alerts that are pending or firing.
type AlertSource interface {
	Alerts(ctx context.Context) ([]Alert, error)
}

// Alert is one of Turgon's alerts, pending or firing, with the labels that
// tie it to a recipe: workflow (most), target (a circuit breaker: the
// recipes writing there) or endpoint (webhook rejections: the recipes it
// triggers).
type Alert struct {
	Name        string    `json:"name"`
	State       string    `json:"state"`
	Severity    string    `json:"severity,omitempty"`
	Workflow    string    `json:"workflow,omitempty"`
	Target      string    `json:"target,omitempty"`
	Endpoint    string    `json:"endpoint,omitempty"`
	Summary     string    `json:"summary,omitempty"`
	Description string    `json:"description,omitempty"`
	RunbookURL  string    `json:"runbookUrl,omitempty"`
	ActiveAt    time.Time `json:"activeAt"`
}

// Alerts is what /api/alerts answers: whether the console reads alerts
// at all (--prometheus-url), and those pending or firing.
type Alerts struct {
	Configured bool    `json:"configured"`
	Error      string  `json:"error,omitempty"`
	Alerts     []Alert `json:"alerts"`
}

// PrometheusAlerts reads the alerts from Prometheus's /api/v1/alerts,
// keeping Turgon's own (alertname Turgon...).
type PrometheusAlerts struct {
	// URL is Prometheus's base URL, e.g. http://prometheus-operated.monitoring:9090.
	URL    string
	Client *http.Client
}

// Alerts reads the active alerts.
func (p PrometheusAlerts) Alerts(ctx context.Context) ([]Alert, error) {
	u, err := url.Parse(strings.TrimRight(p.URL, "/") + "/api/v1/alerts")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	c := p.Client
	if c == nil {
		c = http.DefaultClient
	}
	res, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("prometheus: %s", res.Status)
	}
	var out struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			Alerts []struct {
				Labels      map[string]string `json:"labels"`
				Annotations map[string]string `json:"annotations"`
				State       string            `json:"state"`
				ActiveAt    time.Time         `json:"activeAt"`
			} `json:"alerts"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("prometheus: %w", err)
	}
	if out.Status != "success" {
		return nil, fmt.Errorf("prometheus: %s", out.Error)
	}
	alerts := []Alert{}
	for _, a := range out.Data.Alerts {
		name := a.Labels["alertname"]
		if !strings.HasPrefix(name, "Turgon") || (a.State != "firing" && a.State != "pending") {
			continue
		}
		alerts = append(alerts, Alert{
			Name: name, State: a.State, Severity: a.Labels["severity"],
			Workflow: a.Labels["workflow"], Target: a.Labels["target"], Endpoint: a.Labels["endpoint"],
			Summary: a.Annotations["summary"], Description: a.Annotations["description"],
			RunbookURL: safeURL(a.Annotations["runbook_url"]), ActiveAt: a.ActiveAt,
		})
	}
	// Firing first, then the oldest.
	sort.SliceStable(alerts, func(i, j int) bool {
		if (alerts[i].State == "firing") != (alerts[j].State == "firing") {
			return alerts[i].State == "firing"
		}
		return alerts[i].ActiveAt.Before(alerts[j].ActiveAt)
	})
	return alerts, nil
}

// safeURL keeps an http(s) URL, the console links it; anything else
// (javascript:, a relative path) is dropped.
func safeURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return ""
	}
	return u.String()
}

func (s *Server) alerts(w http.ResponseWriter, r *http.Request) {
	out := Alerts{Alerts: []Alert{}}
	if s.cfg.Alerts == nil {
		writeJSON(w, http.StatusOK, out)
		return
	}
	out.Configured = true
	as, err := s.cfg.Alerts.Alerts(r.Context())
	if err != nil {
		// The page still shows; the alerts say they could not be read.
		out.Error = "alerts: " + err.Error()
		writeJSON(w, http.StatusOK, out)
		return
	}
	out.Alerts = as
	writeJSON(w, http.StatusOK, out)
}
