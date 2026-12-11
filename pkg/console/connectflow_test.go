package console

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/fduser123-coding/turgon/pkg/audit"
	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/connector/rest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/magentotest"
	"github.com/fduser123-coding/turgon/pkg/secrets"
)

type memSecrets struct {
	stored map[string]string
	log    *bytes.Buffer
	order  []string // what the audit log held when each secret was stored
}

func (m *memSecrets) Create(_ context.Context, ref, value string) error {
	if _, ok := m.stored[ref]; ok {
		return fmt.Errorf("secret %s: %w", ref, secrets.ErrExists)
	}
	m.stored[ref] = value
	m.order = append(m.order, m.log.String())
	return nil
}

func connectBody(t *testing.T, req ConnectRequest) string {
	t.Helper()
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A person connects a second Magento store without writing YAML: picks it
// from the gallery, types its address and token, tests it, stores the
// token in the vault, picks a flow, sees how its fields match, and turns
// it on, which proposes the files to the catalog.
func TestConnectASystemWithoutYAML(t *testing.T) {
	shop := magentotest.New("magento-milano-token")
	gh := &fakeGitHub{files: map[string]string{}, added: map[string]string{}}
	srv := httptest.NewServer(gh)
	defer srv.Close()
	var log bytes.Buffer
	vault := &memSecrets{stored: map[string]string{}, log: &log}
	s := New(Config{Runs: newRuns(), Auth: operatorAuth(), Catalogs: []string{"../../examples"}, Recorder: audit.New(&log),
		Connectors: connector.Registry{rest.Name: rest.Factory}, OnboardingChecks: true, SecretStore: vault,
		CatalogRepo: &CatalogRepo{Repo: "acme/catalog", Base: "main", Dir: "examples", Token: "gh-token", API: srv.URL}})
	op := as("olga@example.com", "turgon-operators")

	rec := do(t, s, "GET", "/api/connect/systems", "", op)
	var list struct {
		Systems      []ConnectSystem `json:"systems"`
		StoreSecrets bool            `json:"storeSecrets"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || !list.StoreSecrets {
		t.Fatalf("%v %s", err, rec.Body)
	}
	bySys := map[string]ConnectSystem{}
	for _, sys := range list.Systems {
		bySys[sys.Template] = sys
	}
	mag, b1 := bySys["magento-store"], bySys["business-one"]
	if mag.Title != "Magento (Adobe Commerce)" || mag.Group != "store" || !mag.Checkable || len(mag.Secret) != 1 || mag.Secret[0].Key != "value" ||
		len(mag.Fields) != 1 || mag.Fields[0].Example != "https://shop.acme.example/rest/V1" || len(mag.Recipes) == 0 {
		t.Fatalf("magento: %+v", mag)
	}
	if len(b1.Secret) != 3 || !b1.Secret[2].Hidden || b1.Group != "erp" {
		t.Fatalf("business one: %+v", b1)
	}
	if _, ok := bySys["erp-db"]; ok {
		t.Fatal("a connection without a form is offered")
	}

	req := ConnectRequest{Template: "magento-store", Title: "Magento – Milano", Values: map[string]string{"baseURL": shop.URL() + "/"},
		Secret: map[string]string{"value": "magento-milano-token"}}
	rec = do(t, s, "POST", "/api/connect/check", connectBody(t, req), op)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"connection":"magento-milano"`) || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("check: %d %s", rec.Code, rec.Body)
	}
	bad := req
	bad.Secret = map[string]string{"value": "wrong"}
	if rec = do(t, s, "POST", "/api/connect/check", connectBody(t, bad), op); !strings.Contains(rec.Body.String(), `"ok":false`) {
		t.Fatalf("wrong token: %s", rec.Body)
	}

	rec = do(t, s, "POST", "/api/connect/secret", connectBody(t, req), op)
	if rec.Code != 200 || vault.stored["openbao://turgon-console/magento-milano/integration-token"] != "magento-milano-token" {
		t.Fatalf("secret: %d %s %v", rec.Code, rec.Body, vault.stored)
	}
	if !strings.Contains(vault.order[0], `"connect.secret.stored"`) || strings.Contains(log.String(), "magento-milano-token") {
		t.Fatalf("the secret was stored before its audit entry, or logged:\n%s", log.String())
	}
	// A secret already there is never replaced.
	if rec = do(t, s, "POST", "/api/connect/secret", connectBody(t, req), op); rec.Code != 409 {
		t.Fatalf("stored twice: %d %s", rec.Code, rec.Body)
	}

	req.Recipes = []string{"magento-store-orders-to-netsuite"}
	rec = do(t, s, "POST", "/api/connect/plan", connectBody(t, req), op)
	var plan struct {
		Plans []ConnectPlan `json:"plans"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil || rec.Code != 200 || len(plan.Plans) != 1 {
		t.Fatalf("plan: %d %s", rec.Code, rec.Body)
	}
	p := plan.Plans[0]
	if p.Recipe != "magento-milano-orders-to-netsuite" || !p.Deployable || len(p.Fields) == 0 || len(p.Writes) == 0 {
		t.Fatalf("plan: %+v", p)
	}
	for _, wr := range p.Writes {
		if wr.Approval != "required" {
			t.Fatalf("writes do not wait for a person by default: %+v", p.Writes)
		}
	}

	req.Note = "Second shop."
	rec = do(t, s, "POST", "/api/connect/turn-on", connectBody(t, req), op)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "https://github.example/acme/catalog/pull/7") {
		t.Fatalf("turn on: %d %s", rec.Code, rec.Body)
	}
	conn := gh.added["examples/connections/magento-milano.yaml"]
	if !strings.Contains(conn, "baseURL: "+shop.URL()+"\n") || !strings.Contains(conn, "secretRef: openbao://turgon-console/magento-milano/integration-token") ||
		strings.Contains(conn, "form:") || strings.Contains(conn, "magento-milano-token") || !strings.Contains(conn, "Magento – Milano") {
		t.Fatalf("connection file:\n%s", conn)
	}
	if !strings.Contains(gh.added["examples/recipes/magento-milano-orders-to-netsuite.yaml"], "approval: required") {
		t.Fatalf("recipe: %v", gh.added)
	}
	if !strings.Contains(gh.pr["title"].(string), "Connect Magento – Milano") || !strings.Contains(gh.pr["body"].(string), "Second shop.") {
		t.Fatalf("pr: %+v", gh.pr)
	}
	if !strings.Contains(log.String(), `"connect.proposed"`) {
		t.Fatalf("audit:\n%s", log.String())
	}
}

// An address setting carries the settings derived from it, and the
// secret's parts make the value the connector reads.
func TestConnectBuildsFromTheForm(t *testing.T) {
	s := New(Config{Runs: newRuns(), Auth: operatorAuth(), Catalogs: []string{"../../examples"}})
	b, e := s.buildConnection(ConnectRequest{Template: "business-one", Title: "Business One Milano",
		Values: map[string]string{"baseURL": "https://b1.milano.example:50000/b1s/v2"},
		Secret: map[string]string{"CompanyDB": "SBO_MI", "UserName": "turgon", "Password": `p"w`}}, "olga")
	if e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(b.yaml, "loginURL: https://b1.milano.example:50000/b1s/v2/Login") || strings.Contains(b.yaml, "acme.internal") {
		t.Fatalf("the login address did not follow:\n%s", b.yaml)
	}
	var sec map[string]string
	if err := json.Unmarshal([]byte(b.secret), &sec); err != nil || sec["Password"] != `p"w` || sec["CompanyDB"] != "SBO_MI" {
		t.Fatalf("secret %q", b.secret)
	}
	s4, e := s.buildConnection(ConnectRequest{Template: "s4-prod", Title: "S4 Roma", Values: map[string]string{"baseURL": "https://my1-api.s4hana.cloud.sap"},
		Secret: map[string]string{"user": "COMM_TURGON", "password": "a:b"}}, "olga")
	if e != nil || s4.secret != "COMM_TURGON:a:b" {
		t.Fatalf("joined secret %v %v", s4, e)
	}
	if slugOf("Società Ünità – Città 2") != "societa-unita-citta-2" {
		t.Fatal(slugOf("Società Ünità – Città 2"))
	}

	for name, req := range map[string]ConnectRequest{
		"a setting the form does not ask": {Template: "odoo-erp", Title: "Odoo 2", Values: map[string]string{"baseURL": "https://x.odoo.com", "auth.type": "none"}, Secret: map[string]string{"value": "k"}},
		"not an address":                  {Template: "odoo-erp", Title: "Odoo 2", Values: map[string]string{"baseURL": "javascript:alert(1)"}, Secret: map[string]string{"value": "k"}},
		"an address with a password":      {Template: "odoo-erp", Title: "Odoo 2", Values: map[string]string{"baseURL": "https://u:p@x.odoo.com"}, Secret: map[string]string{"value": "k"}},
		"a missing secret part":           {Template: "business-one", Title: "B1 2", Values: map[string]string{"baseURL": "https://b1.example"}, Secret: map[string]string{"UserName": "u", "Password": "p"}},
		"a user with the separator":       {Template: "s4-prod", Title: "S4 2", Values: map[string]string{"baseURL": "https://x.example"}, Secret: map[string]string{"user": "a:b", "password": "p"}},
		"a template without a form":       {Template: "erp-db", Title: "DB 2", Secret: map[string]string{"value": "k"}},
		"a name already connected":        {Template: "odoo-erp", Title: "Odoo ERP", Values: map[string]string{"baseURL": "https://x.odoo.com"}, Secret: map[string]string{"value": "k"}},
		"a name with a newline":           {Template: "odoo-erp", Title: "Odoo\nX", Values: map[string]string{"baseURL": "https://x.odoo.com"}, Secret: map[string]string{"value": "k"}},
	} {
		if _, e := s.buildConnection(req, "olga"); e == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Without a catalog repository, turning on hands the files over; without
// a vault the secret cannot be stored; viewers cannot connect anything.
func TestConnectWithoutRepositoryOrVault(t *testing.T) {
	var log bytes.Buffer
	s := New(Config{Runs: newRuns(), Auth: operatorAuth(), Catalogs: []string{"../../examples"}, Recorder: audit.New(&log)})
	op := as("olga@example.com", "turgon-operators")
	req := ConnectRequest{Template: "magento-store", Title: "Magento Roma", Values: map[string]string{"baseURL": "https://roma.example/rest/V1"},
		Secret: map[string]string{"value": "t"}, Recipes: []string{"magento-store-orders-to-netsuite"}}
	if rec := do(t, s, "POST", "/api/connect/secret", connectBody(t, req), op); rec.Code != 503 {
		t.Fatalf("no vault: %d", rec.Code)
	}
	if rec := do(t, s, "POST", "/api/connect/turn-on", connectBody(t, req), as("vic@example.com", "turgon-viewers")); rec.Code != 403 {
		t.Fatalf("viewer: %d", rec.Code)
	}
	rec := do(t, s, "POST", "/api/connect/turn-on", connectBody(t, req), op)
	var out struct {
		Zip string `json:"zip"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	raw, _ := base64.StdEncoding.DecodeString(out.Zip)
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if rec.Code != 200 || err != nil {
		t.Fatalf("%d %v %s", rec.Code, err, rec.Body)
	}
	names := []string{}
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	if got := strings.Join(names, " "); !strings.Contains(got, "connections/magento-roma.yaml") || !strings.Contains(got, "recipes/magento-roma-orders-to-netsuite.yaml") {
		t.Fatalf("zip: %s", got)
	}
}

// The demo console's Connect a system answers from what this console
// answers for the catalog in examples: TURGON_UPDATE_DEMO=1 go test
// ./pkg/console -run TestConnectDemoData writes it again.
func TestConnectDemoData(t *testing.T) {
	s := New(Config{Runs: newRuns(), Auth: operatorAuth(), Catalogs: []string{"../../examples"}})
	op := as("olga@example.com", "turgon-operators")
	rec := do(t, s, "GET", "/api/connect/systems", "", op)
	var list struct {
		Systems []ConnectSystem `json:"systems"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	plans := map[string]map[string]ConnectPlan{}
	for _, sys := range list.Systems {
		plans[sys.Template] = map[string]ConnectPlan{}
		for _, rc := range sys.Recipes {
			b, e := s.buildConnection(demoRequest(sys), "demo")
			if e != nil {
				t.Fatalf("%s: %v", sys.Template, e)
			}
			d, e := s.draftRecipe(context.Background(), OnboardingDraftRequest{YAML: b.yaml, Template: sys.Template, Recipe: rc.Name}, "demo", true)
			if e != nil {
				t.Fatalf("%s %s: %v", sys.Template, rc.Name, e)
			}
			plans[sys.Template][rc.Name] = planOf(d)
		}
	}
	got, err := json.MarshalIndent(map[string]any{"systems": list.Systems, "plans": plans}, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	const path = "../../console/src/demo-connect.json"
	if os.Getenv("TURGON_UPDATE_DEMO") != "" {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(want, got) {
		t.Fatal("console/src/demo-connect.json is out of date: TURGON_UPDATE_DEMO=1 go test ./pkg/console -run TestConnectDemoData")
	}
}

// demoRequest fills a system's form with its examples, as "Zzdemo": the
// demo console puts the name a person types in its place.
func demoRequest(sys ConnectSystem) ConnectRequest {
	req := ConnectRequest{Template: sys.Template, Title: "Zzdemo", Values: map[string]string{}, Secret: map[string]string{}}
	for _, f := range sys.Fields {
		req.Values[f.Key] = f.Example
	}
	for _, f := range sys.Secret {
		req.Secret[f.Key] = "x"
	}
	return req
}
