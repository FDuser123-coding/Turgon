package console

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The console reads Turgon's alerts from Prometheus: firing ones first,
// other systems' alerts and inactive ones left out, and a runbook link
// kept only if it is an http(s) URL.
func TestAlertsFromPrometheus(t *testing.T) {
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/alerts" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"status":"success","data":{"alerts":[
 {"labels":{"alertname":"TurgonSweepOverdue","severity":"warning","workflow":"b1-notes"},
  "annotations":{"summary":"b1-notes: its sweep has not finished a round","runbook_url":"https://wiki.example.com/runbooks/TurgonSweepOverdue.md"},
  "state":"pending","activeAt":"2026-12-10T08:00:00Z"},
 {"labels":{"alertname":"TurgonCircuitOpen","severity":"critical","target":"ecc-prod"},
  "annotations":{"summary":"ecc-prod: writes are refused","runbook_url":"javascript:alert(1)"},
  "state":"firing","activeAt":"2026-12-10T09:00:00Z"},
 {"labels":{"alertname":"KubePodCrashLooping"},"annotations":{},"state":"firing","activeAt":"2026-12-10T07:00:00Z"},
 {"labels":{"alertname":"TurgonRunsFailing","workflow":"x"},"annotations":{},"state":"inactive","activeAt":"2026-12-10T07:00:00Z"}
]}}`))
	}))
	defer prom.Close()

	s := New(Config{Runs: newRuns(), Auth: operatorAuth(), Alerts: PrometheusAlerts{URL: prom.URL + "/"}})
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
	if a := got.Alerts[1]; a.Workflow != "b1-notes" || a.Severity != "warning" ||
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
