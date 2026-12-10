package console

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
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
	Namespace   string    `json:"namespace,omitempty"`
	Workflow    string    `json:"workflow,omitempty"`
	Target      string    `json:"target,omitempty"`
	Endpoint    string    `json:"endpoint,omitempty"`
	Summary     string    `json:"summary,omitempty"`
	Description string    `json:"description,omitempty"`
	RunbookURL  string    `json:"runbookUrl,omitempty"`
	ActiveAt    time.Time `json:"activeAt"`
	// Labels are all the alert's labels, which name it to silence.
	Labels map[string]string `json:"labels"`
	// Silenced is the Alertmanager silence that mutes it, if one does.
	Silenced *Silence `json:"silenced,omitempty"`
}

// Alerts is what /api/alerts answers: whether the console reads alerts
// at all (--prometheus-url), and those pending or firing.
type Alerts struct {
	Configured bool    `json:"configured"`
	Error      string  `json:"error,omitempty"`
	Alerts     []Alert `json:"alerts"`
	// CanSilence is whether this user may silence them here: an operator,
	// with --alertmanager-url and the audit log.
	CanSilence bool `json:"canSilence,omitempty"`
}

// PrometheusAlerts reads the alerts from Prometheus's /api/v1/alerts,
// keeping Turgon's own (alertname Turgon...).
type PrometheusAlerts struct {
	// URL is Prometheus's base URL, e.g. http://prometheus-operated.monitoring:9090.
	URL    string
	Client *http.Client
	// Namespace keeps only the alerts of the Turgon in this Kubernetes
	// namespace (their namespace label), when Prometheus watches several;
	// alerts without the label are kept.
	Namespace string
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
		if ns := a.Labels["namespace"]; p.Namespace != "" && ns != "" && ns != p.Namespace {
			continue
		}
		alerts = append(alerts, Alert{
			Name: name, State: a.State, Severity: a.Labels["severity"],
			Namespace: a.Labels["namespace"], Workflow: a.Labels["workflow"], Target: a.Labels["target"], Endpoint: a.Labels["endpoint"],
			Summary: a.Annotations["summary"], Description: a.Annotations["description"],
			RunbookURL: safeURL(a.Annotations["runbook_url"]), ActiveAt: a.ActiveAt, Labels: a.Labels,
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
	out.CanSilence = s.cfg.Silences != nil && s.cfg.Recorder != nil && userFrom(r).Has(RoleOperator)
	as, err := s.cfg.Alerts.Alerts(r.Context())
	if err != nil {
		// The page still shows; the alerts say they could not be read.
		out.Error = "alerts: " + err.Error()
		writeJSON(w, http.StatusOK, out)
		return
	}
	if s.cfg.Silences != nil {
		sils, err := s.cfg.Silences.Silences(r.Context())
		if err != nil {
			out.Error = "silences: " + err.Error()
		}
		for i := range as {
			for _, sil := range sils {
				if sil.Mutes(as[i].Labels) && (as[i].Silenced == nil || sil.Until.After(as[i].Silenced.Until)) {
					as[i].Silenced = &sil
				}
			}
		}
	}
	out.Alerts = as
	writeJSON(w, http.StatusOK, out)
}

// Silencer reads and creates Alertmanager silences.
type Silencer interface {
	// Silences lists the active silences.
	Silences(ctx context.Context) ([]Silence, error)
	// Silence mutes the alerts with these labels until a time, and
	// returns the silence's ID.
	Silence(ctx context.Context, labels map[string]string, until time.Time, by, comment string) (string, error)
}

// Silence is an active Alertmanager silence.
type Silence struct {
	ID       string    `json:"id"`
	Until    time.Time `json:"until"`
	By       string    `json:"by"`
	Comment  string    `json:"comment"`
	Matchers []Matcher `json:"-"`
}

// Matcher is one of a silence's label matchers.
type Matcher struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	IsRegex bool   `json:"isRegex"`
	IsEqual *bool  `json:"isEqual,omitempty"`
}

// Mutes reports whether the silence matches an alert's labels.
func (s Silence) Mutes(labels map[string]string) bool {
	if len(s.Matchers) == 0 {
		return false
	}
	for _, m := range s.Matchers {
		v := labels[m.Name]
		ok := v == m.Value
		if m.IsRegex {
			re, err := regexp.Compile("^(?:" + m.Value + ")$")
			ok = err == nil && re.MatchString(v)
		}
		if m.IsEqual != nil && !*m.IsEqual {
			ok = !ok
		}
		if !ok {
			return false
		}
	}
	return true
}

// Alertmanager reads and creates silences through its API v2.
type Alertmanager struct {
	// URL is Alertmanager's base URL, e.g. http://alertmanager-operated.monitoring:9093.
	URL    string
	Client *http.Client
}

func (a Alertmanager) do(ctx context.Context, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(a.URL, "/")+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c := a.Client
	if c == nil {
		c = http.DefaultClient
	}
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return err
	}
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("alertmanager: %s: %s", res.Status, strings.TrimSpace(string(data)))
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("alertmanager: %w", err)
	}
	return nil
}

// Silences lists the active silences.
func (a Alertmanager) Silences(ctx context.Context) ([]Silence, error) {
	var in []struct {
		ID       string    `json:"id"`
		Matchers []Matcher `json:"matchers"`
		EndsAt   time.Time `json:"endsAt"`
		By       string    `json:"createdBy"`
		Comment  string    `json:"comment"`
		Status   struct {
			State string `json:"state"`
		} `json:"status"`
	}
	if err := a.do(ctx, http.MethodGet, "/api/v2/silences", nil, &in); err != nil {
		return nil, err
	}
	var out []Silence
	for _, s := range in {
		if s.Status.State == "active" {
			out = append(out, Silence{ID: s.ID, Until: s.EndsAt, By: s.By, Comment: s.Comment, Matchers: s.Matchers})
		}
	}
	return out, nil
}

// Silence mutes the alerts with exactly these labels until a time.
func (a Alertmanager) Silence(ctx context.Context, labels map[string]string, until time.Time, by, comment string) (string, error) {
	yes := true
	var ms []Matcher
	for k, v := range labels {
		ms = append(ms, Matcher{Name: k, Value: v, IsEqual: &yes})
	}
	sort.Slice(ms, func(i, j int) bool { return ms[i].Name < ms[j].Name })
	var out struct {
		ID string `json:"silenceID"`
	}
	err := a.do(ctx, http.MethodPost, "/api/v2/silences", map[string]any{
		"matchers": ms, "startsAt": time.Now().UTC(), "endsAt": until.UTC(), "createdBy": by, "comment": comment,
	}, &out)
	return out.ID, err
}

// SilenceRequest asks to silence one alert, named by its labels.
type SilenceRequest struct {
	Labels map[string]string `json:"labels"`
	// For is how long, a Go duration of at most a week ("4h").
	For  string `json:"for"`
	Note string `json:"note"`
}

// MaxSilence is the longest silence the console creates.
const MaxSilence = 7 * 24 * time.Hour

func (s *Server) silenceAlert(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if !user.Has(RoleOperator) {
		writeError(w, http.StatusForbidden, "you are not an operator")
		return
	}
	if s.cfg.Alerts == nil || s.cfg.Silences == nil || s.cfg.Recorder == nil {
		writeError(w, http.StatusServiceUnavailable, "silencing alerts needs --prometheus-url, --alertmanager-url and Turgon's state database for the audit log")
		return
	}
	var req SilenceRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid silence: "+err.Error())
		return
	}
	req.Note = strings.TrimSpace(req.Note)
	d, err := time.ParseDuration(req.For)
	if err != nil || d < time.Minute || d > MaxSilence || req.Note == "" || len(req.Note) > 500 || len(req.Labels) == 0 {
		writeError(w, http.StatusBadRequest, "labels, for (a minute to a week, such as 4h) and a note (why, at most 500 characters) are required")
		return
	}
	// Only an alert of Turgon's that is active now, by all its labels: the
	// console never silences anything else.
	as, err := s.cfg.Alerts.Alerts(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "alerts: "+err.Error())
		return
	}
	var found *Alert
	for i := range as {
		if maps.Equal(as[i].Labels, req.Labels) {
			found = &as[i]
		}
	}
	if found == nil {
		writeError(w, http.StatusNotFound, "no such alert is pending or firing; reload")
		return
	}
	until := time.Now().Add(d).UTC()
	data := map[string]any{"alert": found.Name, "labels": found.Labels, "until": until.Format(time.RFC3339), "reason": req.Note}
	// Recorded before the silence, so none is ever unaudited.
	if _, err := s.record(user.ID, "alert.silenced", data); err != nil {
		writeError(w, http.StatusBadGateway, "audit log: "+err.Error())
		return
	}
	id, err := s.cfg.Silences.Silence(r.Context(), found.Labels, until, user.ID, req.Note+" (Turgon console)")
	if err != nil {
		_, _ = s.record(user.ID, "alert.silence-failed", map[string]any{"alert": found.Name, "labels": found.Labels, "error": err.Error()})
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"silenceID": id, "until": until})
}
