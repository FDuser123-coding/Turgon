package compiler

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fduser123-coding/turgon/apis/v1alpha1"
	"github.com/fduser123-coding/turgon/pkg/catalog"
	"github.com/fduser123-coding/turgon/pkg/verifier"
)

func compileNamed(t *testing.T, cat *catalog.Catalog, name string) *RuntimeSpec {
	t.Helper()
	obj, err := cat.Find(name)
	if err != nil {
		t.Fatal(err)
	}
	rt, rep, err := Compile(cat, obj, verifier.Options{})
	if err != nil {
		t.Fatalf("compile %s: %v (%+v)", name, err, rep.Errors())
	}
	return rt
}

func TestCompileIsReproducible(t *testing.T) {
	var first []byte
	for i := 0; i < 5; i++ {
		cat, err := catalog.Load("../../examples")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(compileNamed(t, cat, "eu-distributor-core"))
		if first == nil {
			first = b
		} else if string(b) != string(first) {
			t.Fatal("compiling the same inputs produced different output")
		}
	}
}

func TestDigestTracksInputs(t *testing.T) {
	cat, _ := catalog.Load("../../examples")
	before := compileNamed(t, cat, "salesforce-won-deals-to-sap-orders").Metadata.Digest

	m, _ := cat.Mapping("sf-opportunity-to-order@3")
	changed := *m
	changed.Metadata.Version = "3.0.1"
	changed.Spec.Fields = append([]v1alpha1.FieldMapping{}, m.Spec.Fields...)
	changed.Spec.Fields[0].Expression = "Id & '-SF'"
	if err := cat.Add(&changed); err != nil {
		t.Fatal(err)
	}
	after := compileNamed(t, cat, "salesforce-won-deals-to-sap-orders").Metadata.Digest
	if before == after {
		t.Fatal("digest did not change when a mapping changed")
	}
}

func TestRecipeRuntimeSpec(t *testing.T) {
	cat, _ := catalog.Load("../../examples")
	rt := compileNamed(t, cat, "salesforce-won-deals-to-sap-orders")
	if rt.Metadata.Level != "L0" || len(rt.Spec.Workflows) != 1 {
		t.Fatalf("metadata %+v, %d workflows", rt.Metadata, len(rt.Spec.Workflows))
	}
	w := rt.Spec.Workflows[0].Steps[2].Write
	if w == nil || w.Simulation != "testrun" || w.Compensation != "cancel-sales-order" || !w.Metered || w.Risk != "high" {
		t.Fatalf("write step = %+v", w)
	}
	var sap *ConnectorConfig
	for i := range rt.Spec.Connectors {
		if rt.Spec.Connectors[i].Name == "sap-ecc" {
			sap = &rt.Spec.Connectors[i]
		}
	}
	if sap == nil || sap.SecretRef != "openbao://sap/ecc/prod" || len(sap.Prohibited) != 2 {
		t.Fatalf("sap connector = %+v", sap)
	}
	// The write it performs, plus read-only tools for each endpoint's read
	// operations; get-customer exists on both, so both are qualified.
	var names []string
	for _, tl := range rt.Spec.Tools {
		names = append(names, tl.Name+":"+tl.Risk)
	}
	if strings.Join(names, ",") != "create_sales_order:high,salesforce_get_customer:read,sap_ecc_get_customer:read" {
		t.Fatalf("tools = %v", names)
	}
}

func TestBlueprintToolsFollowSlots(t *testing.T) {
	cat, _ := catalog.Load("../../examples")
	rt := compileNamed(t, cat, "eu-distributor-core")
	tools := map[string]Tool{}
	for _, tl := range rt.Spec.Tools {
		tools[tl.Name] = tl
	}
	if tl, ok := tools["create_sales_order"]; !ok || tl.Endpoint != "erp" || tl.Risk != "high" {
		t.Errorf("create_sales_order = %+v", tl)
	}
	// get-customer is offered by both crm and erp, so both are qualified.
	for _, name := range []string{"crm_get_customer", "erp_get_customer"} {
		if _, ok := tools[name]; !ok {
			t.Errorf("missing tool %s in %v", name, tools)
		}
	}
	// A connector named directly by a recipe shares its slot's deployment.
	seen := map[string]bool{}
	for _, c := range rt.Spec.Connectors {
		if seen[c.Name] {
			t.Errorf("connector %s deployed twice", c.Name)
		}
		seen[c.Name] = true
	}
	if len(rt.Spec.Connectors) != 5 || len(rt.Spec.Plugins) != 6 {
		t.Errorf("%d connectors, %d plugins", len(rt.Spec.Connectors), len(rt.Spec.Plugins))
	}
}

func TestBlueprintSlotsCarryTheirConnections(t *testing.T) {
	cat, _ := catalog.Load("../../examples")
	rt := compileNamed(t, cat, "eu-distributor-core")
	by := map[string]ConnectorConfig{}
	for _, c := range rt.Spec.Connectors {
		by[c.Endpoint] = c
	}
	erp := by["erp"]
	if erp.Connection != "ecc-prod" || erp.SecretRef != "openbao://sap/ecc/prod" || !strings.Contains(string(erp.Config), `"progid":"TURGON_IDOC"`) {
		t.Errorf("erp = %+v %s", erp, erp.Config)
	}
	commerce := by["commerce"]
	if commerce.Connection != "shopify-admin" || commerce.Limits.MaxConcurrentCalls != 2 || !strings.Contains(string(commerce.Config), "turgon-demo.myshopify.com") {
		t.Errorf("commerce = %+v %s", commerce, commerce.Config)
	}
	if b := by["billing"]; b.Connection != "stripe-invoicing" || b.SecretRef != "openbao://stripe-invoicing/restricted-key" || !strings.Contains(string(b.Config), "erp_payment_id") {
		t.Errorf("billing = %+v %s", b, b.Config)
	}
}

// Records are linked by the system they live in: in a stack, a slot's
// triggers and writes name their Connection, so links made through a slot
// are found by recipes that name the connection itself. On its own, a
// recipe's endpoint is the connection, and no system is named.
func TestBlueprintNamesSystemsByConnection(t *testing.T) {
	cat, _ := catalog.Load("../../examples")
	rt := compileNamed(t, cat, "eu-distributor-core")
	got := map[string]string{}
	for _, wf := range rt.Spec.Workflows {
		got[wf.Name+" trigger "+wf.Trigger.Endpoint] = wf.Trigger.System
		for _, st := range wf.Steps {
			if st.Write != nil {
				got[wf.Name+" write "+st.Write.Endpoint] = st.Write.System
			}
		}
	}
	want := map[string]string{
		"shopify-orders-to-sap trigger commerce":         "shopify-admin",
		"shopify-orders-to-sap write erp":                "ecc-prod",
		"salesforce-won-deals-to-sap-orders trigger crm": "salesforce-prod",
		"salesforce-won-deals-to-sap-orders write erp":   "ecc-prod",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: system %q, want %q (all: %v)", k, got[k], v, got)
		}
	}

	alone := compileNamed(t, cat, "shopify-store-orders-to-quickbooks")
	for _, wf := range alone.Spec.Workflows {
		if wf.Trigger.System != "" {
			t.Errorf("%s: trigger system %q", wf.Name, wf.Trigger.System)
		}
		for _, st := range wf.Steps {
			if st.Write != nil && st.Write.System != "" {
				t.Errorf("%s: write system %q", wf.Name, st.Write.System)
			}
		}
	}
	if SystemOf("", "quickbooks") != "quickbooks" || SystemOf("ecc-prod", "erp") != "ecc-prod" {
		t.Error("SystemOf")
	}
}

// In a stack whose CRM, ERP, commerce and billing slots all hold
// customers, credit-check reads them from the ERP its orders are created
// in, not from the first slot by name (billing).
func TestBlueprintPluginsReadFromTheSystemTheyReactTo(t *testing.T) {
	cat, _ := catalog.Load("../../examples")
	rt := compileNamed(t, cat, "eu-distributor-core")
	for _, p := range rt.Spec.Plugins {
		if p.Name == "credit-check" {
			if got := p.Reads["Customer"]; got.Endpoint != "erp" || got.Operation != "get-customer" {
				t.Fatalf("credit-check reads customers with %+v", got)
			}
			return
		}
	}
	t.Fatal("no credit-check in the stack")
}

func TestCompileRefusesBlockedRecipe(t *testing.T) {
	cat, _ := catalog.Load("../../examples")
	obj, _ := cat.Find("shopify-orders-to-sap") // slot-based; not deployable alone
	rt, rep, err := Compile(cat, obj, verifier.Options{})
	if !errors.Is(err, ErrNotDeployable) || rt != nil || rep == nil {
		t.Fatalf("rt=%v err=%v", rt, err)
	}
}

func TestConnectionConfigIsCompiledIn(t *testing.T) {
	cat, _ := catalog.Load("../../examples")
	rt := compileNamed(t, cat, "shop-orders-to-erp")
	byEndpoint := map[string]ConnectorConfig{}
	for _, c := range rt.Spec.Connectors {
		byEndpoint[c.Endpoint] = c
	}
	erp := byEndpoint["erp-db"]
	if erp.Name != "postgres" || erp.Connection != "erp-db" || erp.SecretRef != "openbao://erp-db/dsn" ||
		!strings.Contains(string(erp.Config), "erp.sales_orders") {
		t.Fatalf("erp-db = %+v", erp)
	}
	if w := rt.Spec.Workflows[0].Steps[2].Write; w.Simulation != "rollback" || w.Entity != "SalesOrder" {
		t.Fatalf("write = %+v", w)
	}
}

func TestPoliciesAreCompiledIn(t *testing.T) {
	cat, _ := catalog.Load("../../examples")
	rt := compileNamed(t, cat, "shop-orders-to-erp")
	if len(rt.Spec.Policies) != 1 || !strings.Contains(rt.Spec.Policies[0].Rego, "package turgon.writeback") {
		t.Fatalf("policies = %+v", rt.Spec.Policies)
	}
	if got := rt.Spec.Workflows[0].Policies; len(got) != 1 || got[0] != "writeback-default" {
		t.Fatalf("workflow policies = %v", got)
	}
}

// Every example compiles to a spec that parses strictly; a field the
// schema lacks, added anywhere, is refused even though the digest (which
// covers only known fields) still matches.
func TestParseSpecIsStrict(t *testing.T) {
	cat, err := catalog.Load("../../examples")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, obj := range cat.All() {
		switch obj.(type) {
		case *v1alpha1.Recipe, *v1alpha1.StackBlueprint:
		default:
			continue
		}
		spec, _, err := Compile(cat, obj, verifier.Options{})
		if err != nil {
			continue // not deployable; covered elsewhere
		}
		data, _ := json.Marshal(spec)
		if _, err := ParseSpec(data); err != nil {
			t.Errorf("%s: %v", obj.GetMeta().Name, err)
		}
		n++
	}
	if n < 10 {
		t.Fatalf("only %d specs compiled", n)
	}
	spec := compileNamed(t, cat, "shop-orders-to-erp")
	data, _ := json.Marshal(spec)
	for _, inject := range []struct{ after, add string }{
		{`"simulation":"rollback"`, `,"simulate":false`},
		{`"kind":"RuntimeSpec"`, `,"extra":1`},
		{`"autoMatchAbove":1`, `,"autoMatchBelow":0`},
	} {
		bad := strings.Replace(string(data), inject.after, inject.after+inject.add, 1)
		if bad == string(data) {
			t.Fatalf("%s not in the spec", inject.after)
		}
		if _, err := ParseSpec([]byte(bad)); err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("%s accepted: %v", inject.add, err)
		}
	}
	if _, err := ParseSpec(append(data, []byte(`{}`)...)); err == nil {
		t.Error("trailing data accepted")
	}
	tampered := strings.Replace(string(data), `"risk":"high"`, `"risk":"low"`, 1)
	if _, err := ParseSpec([]byte(tampered)); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Errorf("tampered: %v", err)
	}
}

// An agent's write tool is weighed and checked as the recipe write it
// comes from: the S/4HANA order tool checks SAP's total too.
func TestWriteToolsCarryTheRecipesAmountCheck(t *testing.T) {
	cat, _ := catalog.Load("../../examples")
	rt := compileNamed(t, cat, "shopify-store-orders-to-s4")
	for _, tl := range rt.Spec.Tools {
		if tl.Endpoint != "s4-prod" || tl.Operation != "create-sales-order" {
			continue
		}
		if c := tl.CheckAmount; c == nil || c.Preview != "record.TotalNetAmount" || c.Tolerance != 0.01 || !tl.Simulate {
			t.Fatalf("tool %+v", tl)
		}
		return
	}
	t.Fatalf("no S/4HANA order tool in %+v", rt.Spec.Tools)
}

// A recipe's trigger age is set on its source connection's event, in place
// of the connection's own; two recipes sharing the event must agree.
func TestTriggerAgeSetsTheEventsAge(t *testing.T) {
	cat, _ := catalog.Load("../../examples")
	name := "business-one-overdue-orders-to-shopify-note"
	age := func(rt *RuntimeSpec) any {
		for _, c := range rt.Spec.Connectors {
			if c.Endpoint != "business-one" {
				continue
			}
			var cfg struct {
				Events map[string]map[string]any `json:"events"`
			}
			if err := json.Unmarshal(c.Config, &cfg); err != nil {
				t.Fatal(err)
			}
			return cfg.Events["SalesOrder.Overdue"]["age"]
		}
		return nil
	}
	if got := age(compileNamed(t, cat, name)); got != "240h0m0s" {
		t.Fatalf("10d: %v", got)
	}
	r, err := cat.Recipe(name)
	if err != nil {
		t.Fatal(err)
	}
	r.Spec.Trigger.Age = "14d"
	rt, _, err := Compile(cat, r, verifier.Options{})
	if err != nil || age(rt) != "336h0m0s" {
		t.Fatalf("14d: %v %v", age(rt), err)
	}
	r.Spec.Trigger.Age = "ten days"
	if _, _, err := Compile(cat, r, verifier.Options{}); err == nil || !strings.Contains(err.Error(), "age") {
		t.Fatalf("a bad age: %v", err)
	}

	b := newBuilder(cat)
	b.ages["b1"] = map[string]time.Duration{"E": time.Hour}
	b.connectors["b1"] = &ConnectorConfig{Endpoint: "b1", Config: json.RawMessage(`{"baseURL":"x","events":{"E":{"path":"/o","age":"1m"}}}`)}
	b.setAges()
	if b.err != nil || string(b.connectors["b1"].Config) != `{"baseURL":"x","events":{"E":{"age":"1h0m0s","path":"/o"}}}` {
		t.Fatalf("%s %v", b.connectors["b1"].Config, b.err)
	}
}
