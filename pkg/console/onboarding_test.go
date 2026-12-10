package console

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/fduser123-coding/turgon/pkg/audit"
	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/connector/rest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/magentotest"
)

// An operator starts from the catalog's magento-store, names a second
// store, tests it against the shop (with --onboarding-check) and drafts a
// first recipe from one magento-store is used in, verified with the new
// connection in the catalog.
func TestOnboarding(t *testing.T) {
	shop := magentotest.New("magento-eu-token")
	var log bytes.Buffer
	s := New(Config{Runs: newRuns(), Auth: operatorAuth(), Catalogs: []string{"../../examples"}, Recorder: audit.New(&log),
		Connectors: connector.Registry{rest.Name: rest.Factory}, OnboardingChecks: true})
	op := as("olga@example.com", "turgon-operators")

	rec := do(t, s, "GET", "/api/onboarding/templates", "", op)
	var list struct {
		Templates []OnboardingTemplate `json:"templates"`
		Checks    bool                 `json:"checks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || !list.Checks {
		t.Fatalf("%v %s", err, rec.Body)
	}
	var mag OnboardingTemplate
	for _, tp := range list.Templates {
		if tp.Name == "magento-store" {
			mag = tp
		}
	}
	if !mag.Checkable || !strings.Contains(strings.Join(mag.Recipes, ","), "magento-store-orders-to-netsuite") || len(mag.Events) == 0 {
		t.Fatalf("%+v", mag)
	}

	conn := strings.Replace(mag.YAML, "name: magento-store", "name: magento-eu", 1)
	conn = strings.Replace(conn, "https://shop.acme.example/rest/V1", shop.URL(), 1)
	body := func(v any) string { b, _ := json.Marshal(v); return string(b) }

	rec = do(t, s, "POST", "/api/onboarding/check", body(OnboardingCheckRequest{YAML: conn, Secret: "magento-eu-token"}), op)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ok":true`) || strings.Contains(rec.Body.String(), `"ok":false`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	rec = do(t, s, "POST", "/api/onboarding/check", body(OnboardingCheckRequest{YAML: conn, Secret: "wrong"}), op)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ok":false`) {
		t.Fatalf("wrong secret: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(log.String(), "magento-eu-token") || !strings.Contains(log.String(), `"onboarding.checked"`) {
		t.Fatalf("audit: %s", log.String())
	}
	// A name the catalog has is refused.
	if rec := do(t, s, "POST", "/api/onboarding/check", body(OnboardingCheckRequest{YAML: mag.YAML}), op); rec.Code != 409 {
		t.Fatalf("existing name: %d %s", rec.Code, rec.Body)
	}

	rec = do(t, s, "POST", "/api/onboarding/draft", body(OnboardingDraftRequest{YAML: conn, Template: "magento-store", Recipe: "magento-store-orders-to-netsuite"}), op)
	var d OnboardingDraft
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil || rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if !d.Report.Deployable || !strings.Contains(d.Recipe, "name: magento-eu-orders-to-netsuite") || !strings.Contains(d.Recipe, "source: magento-eu") ||
		!strings.Contains(d.Recipe, "target: magento-eu") || !strings.Contains(d.Recipe, "from: magento-eu.Order") ||
		!strings.Contains(d.Recipe, "mapping: magento-eu-magento-order-to-order@0.1.0") || !strings.Contains(d.Mappings["magento-eu-magento-order-to-order"], "from: magento-eu.Order") {
		t.Fatalf("%+v\n%s", d.Report, d.Recipe)
	}
	if rec := do(t, s, "POST", "/api/onboarding/draft", body(OnboardingDraftRequest{YAML: conn, Template: "magento-store", Recipe: "shop-orders-to-erp"}), op); rec.Code != 400 {
		t.Fatalf("unrelated recipe: %d", rec.Code)
	}

	// Without --onboarding-check the console calls nobody.
	off := New(Config{Runs: newRuns(), Auth: operatorAuth(), Catalogs: []string{"../../examples"}, Recorder: audit.New(&log)})
	if rec := do(t, off, "POST", "/api/onboarding/check", body(OnboardingCheckRequest{YAML: conn}), op); rec.Code != 403 {
		t.Fatalf("checks off: %d", rec.Code)
	}
	if rec := do(t, s, "POST", "/api/onboarding/check", body(OnboardingCheckRequest{YAML: conn}), as("vera@example.com", "sales")); rec.Code != 403 {
		t.Fatalf("viewer: %d", rec.Code)
	}
}
