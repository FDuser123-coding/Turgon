package console

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/fduser123-coding/turgon/pkg/audit"
	"github.com/fduser123-coding/turgon/pkg/catalog"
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
	// A second document after the connection would reach the catalog
	// pull request without having been checked.
	extra := conn + "\n---\napiVersion: turgon.dev/v1alpha1\nkind: Recipe\nmetadata:\n  name: smuggled\n"
	if rec = do(t, s, "POST", "/api/onboarding/check", body(OnboardingCheckRequest{YAML: extra, Secret: "magento-eu-token"}), op); rec.Code != 400 {
		t.Fatalf("two documents: %d %s", rec.Code, rec.Body)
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

// fakeGitHub is the part of GitHub's REST API a catalog proposal uses.
type fakeGitHub struct {
	mu      sync.Mutex
	files   map[string]string // on the base branch
	added   map[string]string // on the new branch
	branch  string
	pr      map[string]any
	authErr bool
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer gh-token" {
		w.WriteHeader(401)
		w.Write([]byte(`{"message":"Bad credentials"}`))
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/repos/acme/catalog/")
	switch {
	case r.Method == "GET" && p == "git/ref/heads/main":
		w.Write([]byte(`{"object":{"sha":"abc123"}}`))
	case r.Method == "GET" && strings.HasPrefix(p, "contents/"):
		if _, ok := g.files[strings.TrimPrefix(p, "contents/")]; ok {
			w.Write([]byte(`{"sha":"f1"}`))
			return
		}
		w.WriteHeader(404)
		w.Write([]byte(`{"message":"Not Found"}`))
	case r.Method == "POST" && p == "git/refs":
		var b map[string]string
		json.NewDecoder(r.Body).Decode(&b)
		g.branch = strings.TrimPrefix(b["ref"], "refs/heads/")
		w.WriteHeader(201)
		w.Write([]byte(`{}`))
	case r.Method == "PUT" && strings.HasPrefix(p, "contents/"):
		var b map[string]string
		json.NewDecoder(r.Body).Decode(&b)
		data, _ := base64.StdEncoding.DecodeString(b["content"])
		if b["branch"] != g.branch {
			w.WriteHeader(422)
			return
		}
		g.added[strings.TrimPrefix(p, "contents/")] = string(data)
		w.WriteHeader(201)
		w.Write([]byte(`{}`))
	case r.Method == "POST" && p == "pulls":
		json.NewDecoder(r.Body).Decode(&g.pr)
		w.WriteHeader(201)
		w.Write([]byte(`{"html_url":"https://github.example/acme/catalog/pull/7"}`))
	default:
		w.WriteHeader(404)
		w.Write([]byte(`{"message":"Not Found"}`))
	}
}

// A drafted connection and its first recipe become a pull request on the
// catalog's repository: a new branch, the files under the catalog's
// directory, never one the base branch already has.
func TestOnboardingProposesAPullRequest(t *testing.T) {
	gh := &fakeGitHub{files: map[string]string{"examples/connections/magento-store.yaml": "x"}, added: map[string]string{}}
	srv := httptest.NewServer(gh)
	defer srv.Close()
	var log bytes.Buffer
	s := New(Config{Runs: newRuns(), Auth: operatorAuth(), Catalogs: []string{"../../examples"}, Recorder: audit.New(&log),
		CatalogRepo: &CatalogRepo{Repo: "acme/catalog", Base: "main", Dir: "examples", Token: "gh-token", API: srv.URL}})
	op := as("olga@example.com", "turgon-operators")
	rec := do(t, s, "GET", "/api/onboarding/templates", "", op)
	if !strings.Contains(rec.Body.String(), `"catalogRepo":"acme/catalog"`) {
		t.Fatal(rec.Body.String())
	}
	var list struct {
		Templates []OnboardingTemplate `json:"templates"`
	}
	json.Unmarshal(rec.Body.Bytes(), &list)
	var conn string
	for _, tp := range list.Templates {
		if tp.Name == "magento-store" {
			conn = strings.Replace(tp.YAML, "name: magento-store", "name: magento-eu", 1)
		}
	}
	body, _ := json.Marshal(OnboardingProposeRequest{OnboardingDraftRequest: OnboardingDraftRequest{YAML: conn, Template: "magento-store", Recipe: "magento-store-orders-to-netsuite"}, Note: "For the EU shop."})
	rec = do(t, s, "POST", "/api/onboarding/propose", string(body), op)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "https://github.example/acme/catalog/pull/7") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	for _, f := range []string{"examples/connections/magento-eu.yaml", "examples/mappings/magento-eu-magento-order-to-order.yaml", "examples/recipes/magento-eu-orders-to-netsuite.yaml"} {
		if gh.added[f] == "" {
			t.Errorf("%s not added: %v", f, gh.added)
		}
	}
	if !strings.HasPrefix(gh.branch, "turgon/connect-magento-eu-") || gh.pr["base"] != "main" || gh.pr["head"] != gh.branch ||
		!strings.Contains(gh.pr["body"].(string), "For the EU shop.") || !strings.Contains(gh.pr["body"].(string), "olga@example.com") {
		t.Fatalf("branch %s, pr %+v", gh.branch, gh.pr)
	}
	if !strings.Contains(log.String(), `"onboarding.proposed"`) {
		t.Fatalf("audit: %s", log.String())
	}

	// A file the catalog has is never replaced.
	gh.files["examples/connections/magento-eu.yaml"] = "x"
	if rec := do(t, s, "POST", "/api/onboarding/propose", string(body), op); rec.Code != 502 || !strings.Contains(rec.Body.String(), "already in the catalog") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	// Without a catalog repository, the page offers downloads only.
	off := New(Config{Runs: newRuns(), Auth: operatorAuth(), Catalogs: []string{"../../examples"}, Recorder: audit.New(&log)})
	if rec := do(t, off, "POST", "/api/onboarding/propose", string(body), op); rec.Code != 503 {
		t.Fatalf("no repo: %d", rec.Code)
	}
}

// Two steps through the same mapping get one copy, and a mapping's
// target naming the template is moved to the new connection too.
func TestDraftRecipeCopiesEachMappingOnce(t *testing.T) {
	cat, err := catalog.Load("../../examples")
	if err != nil {
		t.Fatal(err)
	}
	orig, err := cat.Mapping("magento-order-to-order@1")
	if err != nil {
		t.Fatal(err)
	}
	m := draftMapping(orig, "magento-store", "magento-eu")
	m.Spec.To = "magento-store.Order"
	if got := draftMapping(m, "magento-store", "magento-eu").Spec.To; got != "magento-eu.Order" {
		t.Fatalf("to: %s", got)
	}
}
