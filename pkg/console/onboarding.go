package console

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	yamlv3 "go.yaml.in/yaml/v3"
	"sigs.k8s.io/yaml"

	"github.com/fduser123-coding/turgon/apis/v1alpha1"
	"github.com/fduser123-coding/turgon/pkg/catalog"
	"github.com/fduser123-coding/turgon/pkg/compiler"
	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/verifier"
)

// Onboarding ("Connect a system"): an operator starts from a connection in
// the catalog as a template, names and configures the new one, tests it
// against the system (when the console was started with
// --onboarding-check), and drafts a first recipe from one the template is
// used in, verified against the catalog with the new connection in it.
// The console saves nothing: the connection and recipe are files to add to
// the catalog through its usual review.

// OnboardingTemplate is a catalog connection offered as a starting point.
type OnboardingTemplate struct {
	Name        string   `json:"name"`
	Connector   string   `json:"connector"`
	System      string   `json:"system,omitempty"`
	Description string   `json:"description,omitempty"`
	Entities    []string `json:"entities,omitempty"`
	Events      []string `json:"events,omitempty"`
	Operations  []string `json:"operations,omitempty"`
	// SecretRef is where the connection's secret is read from.
	SecretRef string `json:"secretRef,omitempty"`
	YAML      string `json:"yaml"`
	// Recipes are the catalog's recipes that use the connection: first
	// recipes for the new one.
	Recipes []string `json:"recipes,omitempty"`
	// Checkable is whether this console can test the connection itself
	// (its connector is built in, or its sidecar is configured).
	Checkable bool `json:"checkable"`
}

// OnboardingCheckRequest tests a connection with its secret.
type OnboardingCheckRequest struct {
	YAML   string `json:"yaml"`
	Secret string `json:"secret"`
}

// OnboardingDraftRequest drafts a first recipe for a new connection.
type OnboardingDraftRequest struct {
	YAML     string `json:"yaml"`
	Template string `json:"template"`
	Recipe   string `json:"recipe"`
}

// OnboardingDraft is a drafted recipe and what the verifier says of it.
type OnboardingDraft struct {
	Recipe string `json:"recipe"`
	// Mappings are copies of the mappings that read from the template's
	// connection, reading from the new one: a mapping names its source.
	Mappings map[string]string `json:"mappings"`
	Report   *verifier.Report  `json:"report"`
}

func (s *Server) onboardingTemplates(w http.ResponseWriter, r *http.Request) {
	cat, err := catalog.Load(s.cfg.Catalogs...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "catalog: "+err.Error())
		return
	}
	uses := map[string][]string{}
	for _, o := range cat.All() {
		if rc, ok := o.(*v1alpha1.Recipe); ok {
			for _, ep := range recipeEndpoints(rc) {
				uses[ep] = append(uses[ep], rc.Metadata.Name)
			}
		}
	}
	out := []OnboardingTemplate{}
	for _, o := range cat.All() {
		c, ok := o.(*v1alpha1.Connection)
		if !ok {
			continue
		}
		t := OnboardingTemplate{Name: c.Metadata.Name, Connector: c.Spec.Connector, Description: c.Metadata.Description,
			Entities: c.Spec.Entities, SecretRef: c.Spec.SecretRef, Recipes: uses[c.Metadata.Name]}
		ref, constraint := v1alpha1.ParseRef(c.Spec.Connector)
		if m, err := cat.Connector(ref, constraint); err == nil {
			eff := c.Effective(m)
			t.System = m.Spec.System
			if t.SecretRef == "" {
				t.SecretRef = m.Spec.Auth.SecretRef
			}
			for _, e := range eff.Spec.Events {
				t.Events = append(t.Events, e.Name)
			}
			for _, op := range eff.Spec.Operations {
				t.Operations = append(t.Operations, op.Name)
			}
			_, t.Checkable = s.cfg.Connectors[m.Metadata.Name]
		}
		t.Checkable = t.Checkable && s.cfg.OnboardingChecks
		body, err := yaml.Marshal(c)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		t.YAML = string(body)
		sort.Strings(t.Recipes)
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	repo := ""
	if s.cfg.CatalogRepo != nil {
		repo = s.cfg.CatalogRepo.Repo
	}
	writeJSON(w, http.StatusOK, map[string]any{"templates": out, "checks": s.cfg.OnboardingChecks, "catalogRepo": repo})
}

// recipeEndpoints is the connections a recipe reads from or writes to.
func recipeEndpoints(rc *v1alpha1.Recipe) []string {
	seen := map[string]bool{rc.Spec.Trigger.Source: true}
	for _, st := range rc.Spec.Steps {
		if st.Write != nil {
			seen[st.Write.Target] = true
		}
		if st.Map != nil {
			if i := strings.Index(st.Map.From, "."); i > 0 && !strings.HasPrefix(st.Map.From, "model.") {
				seen[st.Map.From[:i]] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	return out
}

// apiError is a failure with the HTTP status to answer it with.
type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string { return e.msg }

func errorf(status int, format string, args ...any) *apiError {
	return &apiError{status: status, msg: fmt.Sprintf(format, args...)}
}

func (e *apiError) write(w http.ResponseWriter) { writeError(w, e.status, e.msg) }

// newConnection reads the connection an operator wrote, and the catalog
// with it added; it answers the request itself when either fails.
func (s *Server) newConnection(w http.ResponseWriter, text string) (*v1alpha1.Connection, *catalog.Catalog, bool) {
	c, cat, e := s.parseConnection(text)
	if e != nil {
		e.write(w)
		return nil, nil, false
	}
	return c, cat, true
}

// parseConnection reads a new connection's YAML, and the catalog with it
// added.
func (s *Server) parseConnection(text string) (*v1alpha1.Connection, *catalog.Catalog, *apiError) {
	// The text goes into the catalog pull request as written, so it must
	// be the one document that was checked: a second one after "---" would
	// reach the catalog unverified.
	if n, err := yamlDocuments(text); err != nil || n != 1 {
		return nil, nil, errorf(http.StatusBadRequest, "the connection must be exactly one YAML document")
	}
	var c v1alpha1.Connection
	if err := yaml.UnmarshalStrict([]byte(text), &c); err != nil {
		return nil, nil, errorf(http.StatusBadRequest, "not a connection: %v", err)
	}
	if c.Kind != "Connection" {
		return nil, nil, errorf(http.StatusBadRequest, "kind must be Connection")
	}
	if es := c.Validate(); len(es) > 0 {
		return nil, nil, errorf(http.StatusBadRequest, "%s", es.Error())
	}
	if !systemName.MatchString(c.Metadata.Name) {
		return nil, nil, errorf(http.StatusBadRequest, "the connection's name must be lower case letters, digits and hyphens")
	}
	cat, err := catalog.Load(s.cfg.Catalogs...)
	if err != nil {
		return nil, nil, errorf(http.StatusInternalServerError, "catalog: %v", err)
	}
	if _, err := cat.Connection(c.Metadata.Name); err == nil {
		return nil, nil, errorf(http.StatusConflict, "the catalog already has a connection %s: choose another name", c.Metadata.Name)
	}
	if err := cat.Add(&c); err != nil {
		return nil, nil, errorf(http.StatusBadRequest, "%v", err)
	}
	return &c, cat, nil
}

func (s *Server) onboardingCheck(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if !user.Has(RoleOperator) {
		writeError(w, http.StatusForbidden, "only operators can test connections")
		return
	}
	if !s.cfg.OnboardingChecks {
		// The console would call any host an operator names, from inside
		// the network: off unless asked for.
		writeError(w, http.StatusForbidden, "connection tests are off on this console (start it with --onboarding-check); test it with turgon check where the worker runs")
		return
	}
	if s.cfg.Recorder == nil {
		writeError(w, http.StatusServiceUnavailable, "connection tests are audited: start the console with --database-url")
		return
	}
	var req OnboardingCheckRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	c, cat, ok := s.newConnection(w, req.YAML)
	if !ok {
		return
	}
	results, e := s.checkConnection(r.Context(), user.ID, "onboarding.checked", c, cat, req.Secret)
	if e != nil {
		e.write(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

// checkConnection tests a new connection against its system with its
// secret, audited first as action.
func (s *Server) checkConnection(ctx context.Context, by, action string, c *v1alpha1.Connection, cat *catalog.Catalog, secret string) ([]connector.CheckResult, *apiError) {
	cfg, err := compiler.ConnectionConfig(cat, c.Metadata.Name)
	if err != nil {
		return nil, errorf(http.StatusBadRequest, "%v", err)
	}
	factory, ok := s.cfg.Connectors[cfg.Name]
	if !ok {
		return nil, errorf(http.StatusBadRequest, "the %s connector runs in a sidecar this console has no address for: test the connection with turgon check where the worker runs", cfg.Name)
	}
	// Recorded before the console calls out, whatever the system answers.
	// The settings' digest, not the settings: an operator may have pasted a
	// credential into them.
	sum := sha256.Sum256(c.Spec.Config)
	if _, err := s.record(by, action, map[string]any{"connection": c.Metadata.Name, "connector": c.Spec.Connector, "configSha256": hex.EncodeToString(sum[:])}); err != nil {
		return nil, errorf(http.StatusBadGateway, "audit log: %v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	results := []connector.CheckResult{}
	inst, err := factory(ctx, cfg, connector.StaticSecrets{cfg.SecretRef: secret})
	if err != nil {
		results = append(results, connector.Fail("configure", err.Error(), "check the settings and the secret"))
	} else {
		defer inst.Close()
		if chk, ok := inst.(connector.Checker); ok {
			results = append(results, chk.Check(ctx)...)
		} else {
			results = append(results, connector.Pass("configure", "the connector accepted the settings; it has no checks of its own"))
		}
	}
	return results, nil
}

func (s *Server) onboardingDraft(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if !user.Has(RoleOperator) {
		writeError(w, http.StatusForbidden, "only operators can draft recipes")
		return
	}
	var req OnboardingDraftRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	d, ok := s.draft(w, r, req, user.ID)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, OnboardingDraft{Recipe: d.recipe, Mappings: d.mappings, Report: d.report})
}

// drafted is a connection's first recipe, drafted and verified.
type drafted struct {
	conn       *v1alpha1.Connection
	connection string // the connection's YAML as the operator wrote it
	recipeName string
	recipe     string
	mappings   map[string]string
	report     *verifier.Report
	base       string
	rc         *v1alpha1.Recipe
	cat        *catalog.Catalog
}

// draft drafts and verifies a first recipe; it answers the request itself
// when it fails.
func (s *Server) draft(w http.ResponseWriter, r *http.Request, req OnboardingDraftRequest, by string) (*drafted, bool) {
	d, e := s.draftRecipe(r.Context(), req, by, false)
	if e != nil {
		e.write(w)
		return nil, false
	}
	return d, true
}

// draftRecipe drafts and verifies a first recipe for a new connection;
// with approve, each of its writes waits for a person.
func (s *Server) draftRecipe(ctx context.Context, req OnboardingDraftRequest, by string, approve bool) (*drafted, *apiError) {
	c, cat, e := s.parseConnection(req.YAML)
	if e != nil {
		return nil, e
	}
	base, err := cat.Recipe(req.Recipe)
	if err != nil {
		return nil, errorf(http.StatusBadRequest, "no recipe %s in the catalog", req.Recipe)
	}
	uses := false
	for _, ep := range recipeEndpoints(base) {
		uses = uses || ep == req.Template
	}
	if !uses {
		return nil, errorf(http.StatusBadRequest, "%s does not use %s", req.Recipe, req.Template)
	}
	rc := draftRecipe(base, req.Template, c.Metadata.Name)
	if approve {
		for i := range rc.Spec.Steps {
			if wr := rc.Spec.Steps[i].Write; wr != nil {
				wr.Approval = v1alpha1.ApprovalRequired
			}
		}
	}
	mappings := map[string]string{}
	copied := map[string]string{} // a mapping's ref: its copy's
	for i := range rc.Spec.Steps {
		ms := rc.Spec.Steps[i].Map
		if ms == nil || !strings.HasPrefix(ms.From, c.Metadata.Name+".") {
			continue
		}
		if ref, ok := copied[ms.Mapping]; ok {
			ms.Mapping = ref // two steps through the same mapping: one copy
			continue
		}
		orig, err := cat.Mapping(ms.Mapping)
		if err != nil {
			return nil, errorf(http.StatusBadRequest, "%v", err)
		}
		m := draftMapping(orig, req.Template, c.Metadata.Name)
		if err := cat.Add(m); err != nil {
			return nil, errorf(http.StatusBadRequest, "%v", err)
		}
		copied[ms.Mapping] = m.Metadata.Name + "@" + m.Metadata.Version
		ms.Mapping = copied[ms.Mapping]
		body, err := yaml.Marshal(m)
		if err != nil {
			return nil, errorf(http.StatusInternalServerError, "%v", err)
		}
		mappings[m.Metadata.Name] = "# Copied in the console from " + orig.Metadata.Name + "@" + orig.Metadata.Version + " to read from " + c.Metadata.Name + ".\n" + string(body)
	}
	if err := cat.Add(rc); err != nil {
		return nil, errorf(http.StatusBadRequest, "%v", err)
	}
	opts, err := s.verifierOptions(ctx)
	if err != nil {
		return nil, errorf(http.StatusBadGateway, "%v", err)
	}
	rep := verifier.New(cat, opts).Recipe(rc)
	body, err := yaml.Marshal(rc)
	if err != nil {
		return nil, errorf(http.StatusInternalServerError, "%v", err)
	}
	head := "# Drafted in the console from " + base.Metadata.Name + "@" + base.Metadata.Version + " for the connection " +
		c.Metadata.Name + " (by " + by + "): check its mappings and keys, then add it to the catalog.\n"
	return &drafted{conn: c, connection: req.YAML, recipeName: rc.Metadata.Name, recipe: head + string(body), mappings: mappings,
		report: rep, base: base.Metadata.Name + "@" + base.Metadata.Version, rc: rc, cat: cat}, nil
}

// OnboardingProposeRequest proposes a drafted connection and recipe to
// the catalog repository as a pull request.
type OnboardingProposeRequest struct {
	OnboardingDraftRequest
	Note string `json:"note,omitempty"`
}

func (s *Server) onboardingPropose(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if !user.Has(RoleOperator) {
		writeError(w, http.StatusForbidden, "only operators can propose catalog changes")
		return
	}
	if s.cfg.CatalogRepo == nil {
		writeError(w, http.StatusServiceUnavailable, "no catalog repository is configured (turgon console --catalog-repo): download the files instead")
		return
	}
	if s.cfg.Recorder == nil {
		writeError(w, http.StatusServiceUnavailable, "proposals are audited: start the console with --database-url")
		return
	}
	var req OnboardingProposeRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	// The files are drafted again here, from the same request: what the
	// pull request holds is what this console drafted and verified.
	d, ok := s.draft(w, r, req.OnboardingDraftRequest, user.ID)
	if !ok {
		return
	}
	if !d.report.Deployable {
		writeError(w, http.StatusConflict, "the verifier blocks the draft: fix what it says before proposing it")
		return
	}
	name := d.conn.Metadata.Name
	files := []CatalogFile{{Path: "connections/" + name + ".yaml", Content: d.connection}}
	for n, m := range d.mappings {
		files = append(files, CatalogFile{Path: "mappings/" + n + ".yaml", Content: m})
	}
	files = append(files, CatalogFile{Path: "recipes/" + d.recipeName + ".yaml", Content: d.recipe})
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	var body strings.Builder
	fmt.Fprintf(&body, "Proposed from the Turgon console's *Connect a system* by %s.\n\n", user.ID)
	fmt.Fprintf(&body, "- connection `%s` (from the template `%s`)\n- recipe `%s`, drafted from `%s`; the verifier says %s, deployable\n", name, req.Template, d.recipeName, d.base, d.report.Level)
	for n := range d.mappings {
		fmt.Fprintf(&body, "- mapping `%s`, copied to read from `%s`\n", n, name)
	}
	if strings.TrimSpace(req.Note) != "" {
		fmt.Fprintf(&body, "\n%s\n", strings.TrimSpace(req.Note))
	}
	body.WriteString("\nCheck the connection's settings, the mappings and the idempotency keys before merging. The connection was not stored with its secret.\n")
	branch := fmt.Sprintf("turgon/connect-%s-%d", name, time.Now().Unix())
	if _, err := s.record(user.ID, "onboarding.proposed", map[string]any{"connection": name, "recipe": d.recipeName, "repo": s.cfg.CatalogRepo.Repo, "branch": branch}); err != nil {
		writeError(w, http.StatusBadGateway, "audit log: "+err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	url, err := s.cfg.CatalogRepo.Propose(ctx, branch, "Connect "+name+": "+d.recipeName, body.String(), files)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": url, "branch": branch})
}

// draftMapping copies a mapping to read from another connection.
func draftMapping(orig *v1alpha1.Mapping, from, to string) *v1alpha1.Mapping {
	raw, _ := json.Marshal(orig)
	var m v1alpha1.Mapping
	_ = json.Unmarshal(raw, &m)
	for _, side := range []*string{&m.Spec.From, &m.Spec.To} {
		if strings.HasPrefix(*side, from+".") {
			*side = to + (*side)[len(from):]
		}
	}
	name := strings.Replace(orig.Metadata.Name, from, to, 1)
	if name == orig.Metadata.Name {
		name = to + "-" + orig.Metadata.Name
	}
	if len(name) > 63 {
		name = strings.TrimRight(name[:63], "-")
	}
	m.Metadata.Name, m.Metadata.Version = name, "0.1.0"
	return &m
}

// draftRecipe copies a recipe with one connection put in place of another.
func draftRecipe(base *v1alpha1.Recipe, from, to string) *v1alpha1.Recipe {
	raw, _ := json.Marshal(base)
	var rc v1alpha1.Recipe
	_ = json.Unmarshal(raw, &rc)
	swap := func(s string) string {
		if s == from {
			return to
		}
		if strings.HasPrefix(s, from+".") {
			return to + s[len(from):]
		}
		return s
	}
	rc.Spec.Trigger.Source = swap(rc.Spec.Trigger.Source)
	for i := range rc.Spec.Steps {
		if m := rc.Spec.Steps[i].Map; m != nil {
			m.From, m.To = swap(m.From), swap(m.To)
		}
		if wr := rc.Spec.Steps[i].Write; wr != nil {
			wr.Target = swap(wr.Target)
		}
	}
	name := strings.Replace(base.Metadata.Name, from, to, 1)
	if name == base.Metadata.Name {
		name = to + "-" + base.Metadata.Name
	}
	if len(name) > 63 {
		name = strings.TrimRight(name[:63], "-")
	}
	rc.Metadata.Name = name
	rc.Metadata.Version = "0.1.0"
	return &rc
}

// yamlDocuments counts the YAML documents in text.
func yamlDocuments(text string) (int, error) {
	dec := yamlv3.NewDecoder(strings.NewReader(text))
	n := 0
	for {
		var node yamlv3.Node
		if err := dec.Decode(&node); err == io.EOF {
			return n, nil
		} else if err != nil {
			return n, err
		}
		n++
	}
}
