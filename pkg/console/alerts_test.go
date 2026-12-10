package console

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fduser123-coding/turgon/pkg/audit"
)

// The console reads Turgon's alerts from Prometheus: firing ones first,
// other systems' alerts, another namespace's and inactive ones left out,
// and a runbook link kept only if it is an http(s) URL.
func TestAlertsFromPrometheus(t *testing.T) {
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/alerts" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"status":"success","data":{"alerts":[
 {"labels":{"alertname":"TurgonSweepOverdue","severity":"warning","namespace":"shop","workflow":"b1-notes"},
  "annotations":{"summary":"b1-notes: its sweep has not finished a round","runbook_url":"https://wiki.example.com/runbooks/TurgonSweepOverdue.md"},
  "state":"pending","activeAt":"2026-12-10T08:00:00Z"},
 {"labels":{"alertname":"TurgonCircuitOpen","severity":"critical","target":"ecc-prod"},
  "annotations":{"summary":"ecc-prod: writes are refused","runbook_url":"javascript:alert(1)"},
  "state":"firing","activeAt":"2026-12-10T09:00:00Z"},
 {"labels":{"alertname":"TurgonRunsFailing","namespace":"other-shop","workflow":"b1-notes"},"annotations":{},"state":"firing","activeAt":"2026-12-10T07:00:00Z"},
 {"labels":{"alertname":"KubePodCrashLooping"},"annotations":{},"state":"firing","activeAt":"2026-12-10T07:00:00Z"},
 {"labels":{"alertname":"TurgonRunsFailing","workflow":"x"},"annotations":{},"state":"inactive","activeAt":"2026-12-10T07:00:00Z"}
]}}`))
	}))
	defer prom.Close()

	s := New(Config{Runs: newRuns(), Auth: operatorAuth(), Alerts: PrometheusAlerts{URL: prom.URL + "/", Namespace: "shop"}})
	rec := do(t, s, "GET", "/api/alerts", "", as("vera@example.com", ""))
	var got Alerts
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if !got.Configured || got.Error != "" || len(got.Alerts) != 2 {
		t.Fatalf("%+v", got)
	}
	if a := got.Alerts[0]; a.Name != "TurgonCircuitOpen" || a.State != "firing" || a.Target != "ecc-prod" || a.RunbookURL != "" {
		t.Fatalf("firing first, its javascript: link dropped: %+v", a)
	}
	if a := got.Alerts[1]; a.Workflow != "b1-notes" || a.Namespace != "shop" || a.Severity != "warning" ||
		a.RunbookURL != "https://wiki.example.com/runbooks/TurgonSweepOverdue.md" || a.ActiveAt.IsZero() {
		t.Fatalf("%+v", a)
	}

	// Without --prometheus-url: not configured, no alerts.
	rec = do(t, New(Config{Runs: newRuns(), Auth: operatorAuth()}), "GET", "/api/alerts", "", as("vera@example.com", ""))
	if rec.Code != 200 || rec.Body.String() != `{"configured":false,"alerts":[]}`+"\n" {
		t.Fatalf("not configured: %d %s", rec.Code, rec.Body)
	}
	// Prometheus down: the answer says so, and the page still loads.
	prom.Close()
	rec = do(t, s, "GET", "/api/alerts", "", as("vera@example.com", ""))
	if json.Unmarshal(rec.Body.Bytes(), &got) != nil || rec.Code != 200 || !got.Configured || got.Error == "" || len(got.Alerts) != 0 {
		t.Fatalf("down: %d %s", rec.Code, rec.Body)
	}
}

// Operators silence an alert of Turgon's in Alertmanager, by all its
// labels, for at most a week and with a reason, audited before; the
// alerts then show the silence.
func TestOperatorsSilenceAlerts(t *testing.T) {
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"success","data":{"alerts":[
 {"labels":{"alertname":"TurgonSweepFailing","severity":"warning","namespace":"shop","workflow":"b1-notes"},
  "annotations":{"summary":"b1-notes: its sweep keeps failing"},"state":"firing","activeAt":"2026-12-10T08:00:00Z"}]}}`))
	}))
	defer prom.Close()
	var created []map[string]any
	am := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/silences" {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPost {
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			created = append(created, in)
			w.Write([]byte(`{"silenceID":"sil-1"}`))
			return
		}
		out := []map[string]any{}
		for _, in := range created {
			out = append(out, map[string]any{"id": "sil-1", "matchers": in["matchers"], "endsAt": in["endsAt"],
				"createdBy": in["createdBy"], "comment": in["comment"], "status": map[string]any{"state": "active"}})
		}
		// An expired silence and one for another alert never count.
		out = append(out, map[string]any{"id": "old", "status": map[string]any{"state": "expired"}, "endsAt": "2026-12-01T00:00:00Z",
			"matchers": []any{map[string]any{"name": "alertname", "value": "TurgonSweepFailing", "isRegex": false}}},
			map[string]any{"id": "other", "status": map[string]any{"state": "active"}, "endsAt": "2099-01-01T00:00:00Z",
				"matchers": []any{map[string]any{"name": "workflow", "value": "x.*", "isRegex": true}}})
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer am.Close()
	var log bytes.Buffer
	s := New(Config{Runs: newRuns(), Auth: operatorAuth(), Alerts: PrometheusAlerts{URL: prom.URL}, Silences: Alertmanager{URL: am.URL}, Recorder: audit.New(&log)})
	labels := `{"alertname":"TurgonSweepFailing","severity":"warning","namespace":"shop","workflow":"b1-notes"}`
	body := `{"labels":` + labels + `,"for":"4h","note":"Business One upgrade tonight"}`
	for name, c := range map[string]struct {
		body, groups string
		code         int
	}{
		"viewers are not operators": {body, "", http.StatusForbidden},
		"a reason is required":      {strings.Replace(body, "Business One upgrade tonight", " ", 1), "turgon-operators", http.StatusBadRequest},
		"at most a week":            {strings.Replace(body, `"4h"`, `"200h"`, 1), "turgon-operators", http.StatusBadRequest},
		"only an active alert":      {strings.Replace(body, "b1-notes", "other", 1), "turgon-operators", http.StatusNotFound},
		"all its labels":            {strings.Replace(body, `,"severity":"warning"`, "", 1), "turgon-operators", http.StatusNotFound},
	} {
		if rec := do(t, s, "POST", "/api/alerts/silence", c.body, as("olga@example.com", c.groups)); rec.Code != c.code {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if len(created) != 0 || log.Len() != 0 {
		t.Fatalf("refused requests changed state: %v\n%s", created, log.String())
	}
	var got Alerts
	rec := do(t, s, "GET", "/api/alerts", "", as("olga@example.com", "turgon-operators"))
	if json.Unmarshal(rec.Body.Bytes(), &got) != nil || !got.CanSilence || got.Alerts[0].Silenced != nil {
		t.Fatalf("before: %s", rec.Body)
	}
	rec = do(t, s, "POST", "/api/alerts/silence", body, as("olga@example.com", "turgon-operators"))
	if rec.Code != 200 || len(created) != 1 || !strings.Contains(rec.Body.String(), `"silenceID":"sil-1"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if created[0]["createdBy"] != "olga@example.com" || len(created[0]["matchers"].([]any)) != 4 ||
		!strings.Contains(created[0]["comment"].(string), "upgrade tonight") {
		t.Fatalf("silence %v", created[0])
	}
	if entries := log.String(); !strings.Contains(entries, `"action":"alert.silenced"`) || !strings.Contains(entries, "upgrade tonight") {
		t.Fatalf("audit:\n%s", entries)
	}
	rec = do(t, s, "GET", "/api/alerts", "", as("vera@example.com", ""))
	got = Alerts{}
	if json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.CanSilence || got.Alerts[0].Silenced == nil ||
		got.Alerts[0].Silenced.By != "olga@example.com" || time.Until(got.Alerts[0].Silenced.Until) < 3*time.Hour {
		t.Fatalf("after: %s", rec.Body)
	}
}
