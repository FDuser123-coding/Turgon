package console

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode"

	"sigs.k8s.io/yaml"

	"github.com/fduser123-coding/turgon/apis/v1alpha1"
	"github.com/fduser123-coding/turgon/pkg/catalog"
	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/secrets"
	"github.com/fduser123-coding/turgon/pkg/verifier"
)

// Connect a system, without YAML: a person picks a system from the
// catalog's connections that describe a form (spec.form), fills in its
// settings and secret, tests it, picks the recipes to run with it, checks
// how their fields match, and turns it on. Turning it on proposes the
// connection, its mappings and recipes to the catalog repository, where
// they are reviewed, compiled, signed and deployed as any other change;
// the secret goes to the vault, never into a file.

// SecretStore creates a secret where the worker reads it from. Create must
// refuse a reference that already holds a value: the console adds
// credentials, it never replaces one.
type SecretStore interface {
	Create(ctx context.Context, ref, value string) error
}

// SecretPrefix is the vault path under which the console creates secrets.
// Give the console's vault role create on <mount>/data/turgon-console/*
// only.
const SecretPrefix = "turgon-console/"

// ConnectSystem is a system the console can connect without YAML.
type ConnectSystem struct {
	Template    string         `json:"template"`
	Title       string         `json:"title"`
	Group       string         `json:"group"`
	Description string         `json:"description,omitempty"`
	Help        string         `json:"help,omitempty"`
	Grants      []string       `json:"grants,omitempty"`
	Fields      []ConnectField `json:"fields"`
	Secret      []ConnectField `json:"secret"`
	// Checkable is whether this console can test the connection.
	Checkable bool            `json:"checkable"`
	Recipes   []ConnectRecipe `json:"recipes"`
}

// ConnectField is a setting or secret part to fill in.
type ConnectField struct {
	Key     string `json:"key"`
	Label   string `json:"label"`
	Hint    string `json:"hint,omitempty"`
	Example string `json:"example,omitempty"`
	Hidden  bool   `json:"hidden,omitempty"`
}

// ConnectRecipe is a ready-made flow a connected system can run.
type ConnectRecipe struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Trigger     string   `json:"trigger"`
	Writes      []string `json:"writes,omitempty"`
	// Others are the other systems it uses, all already in the catalog.
	Others []string `json:"others,omitempty"`
}

// ConnectRequest is what a person filled in.
type ConnectRequest struct {
	Template string `json:"template"`
	// Title is the person's name for the system, e.g. "Business One – Milano".
	Title  string            `json:"title"`
	Values map[string]string `json:"values,omitempty"`
	// Secret is the secret's parts by key; a one-value secret is "value".
	Secret  map[string]string `json:"secret,omitempty"`
	Recipes []string          `json:"recipes,omitempty"`
	// Approve makes each write wait for a person (default true).
	Approve *bool  `json:"approve,omitempty"`
	Note    string `json:"note,omitempty"`
}

func (r ConnectRequest) approve() bool { return r.Approve == nil || *r.Approve }

// systemForm is a connection's form: its own, or the address and one
// secret when it has none.
func systemForm(c *v1alpha1.Connection) *v1alpha1.ConnectionForm {
	if c.Spec.Form != nil {
		return c.Spec.Form
	}
	f := &v1alpha1.ConnectionForm{Title: c.Metadata.Name, Group: "other", SecretLabel: "Secret"}
	var cfg map[string]any
	_ = json.Unmarshal(c.Spec.Config, &cfg)
	if _, ok := v1alpha1.ConfigString(cfg, "baseURL"); ok {
		f.Fields = []v1alpha1.FormField{{Path: "baseURL", Label: "Address"}}
	}
	return f
}

func (s *Server) connectSystems(w http.ResponseWriter, r *http.Request) {
	cat, err := catalog.Load(s.cfg.Catalogs...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "catalog: "+err.Error())
		return
	}
	recipes := map[string][]ConnectRecipe{}
	for _, o := range cat.All() {
		rc, ok := o.(*v1alpha1.Recipe)
		if !ok {
			continue
		}
		eps := recipeEndpoints(rc)
		sort.Strings(eps)
		var writes []string
		for _, st := range rc.Spec.Steps {
			if st.Write != nil {
				writes = append(writes, st.Write.Target+"."+st.Write.Operation)
			}
		}
		for _, ep := range eps {
			cr := ConnectRecipe{Name: rc.Metadata.Name, Description: rc.Metadata.Description,
				Trigger: rc.Spec.Trigger.Source + "." + rc.Spec.Trigger.Event, Writes: writes}
			for _, other := range eps {
				if other != ep {
					cr.Others = append(cr.Others, other)
				}
			}
			recipes[ep] = append(recipes[ep], cr)
		}
	}
	out := []ConnectSystem{}
	for _, o := range cat.All() {
		c, ok := o.(*v1alpha1.Connection)
		if !ok || c.Spec.Form == nil {
			continue // only what a person can fill in without YAML
		}
		f := c.Spec.Form
		var cfg map[string]any
		_ = json.Unmarshal(c.Spec.Config, &cfg)
		sys := ConnectSystem{Template: c.Metadata.Name, Title: f.Title, Group: f.Group, Description: c.Metadata.Description,
			Help: f.Help, Grants: f.Grants, Fields: []ConnectField{}, Secret: []ConnectField{}, Recipes: recipes[c.Metadata.Name]}
		if sys.Title == "" {
			sys.Title = c.Metadata.Name
		}
		if sys.Group == "" {
			sys.Group = "other"
		}
		for _, fl := range f.Fields {
			ex, _ := v1alpha1.ConfigString(cfg, fl.Path)
			sys.Fields = append(sys.Fields, ConnectField{Key: fl.Path, Label: fl.Label, Hint: fl.Hint, Example: ex})
		}
		for _, fl := range f.Secret {
			sys.Secret = append(sys.Secret, ConnectField{Key: fl.Path, Label: fl.Label, Hint: fl.Hint, Hidden: fl.Hidden})
		}
		if len(f.Secret) == 0 {
			label := f.SecretLabel
			if label == "" {
				label = "Secret"
			}
			sys.Secret = append(sys.Secret, ConnectField{Key: "value", Label: label, Hidden: true})
		}
		if sys.Recipes == nil {
			sys.Recipes = []ConnectRecipe{}
		}
		sort.Slice(sys.Recipes, func(i, j int) bool { return sys.Recipes[i].Name < sys.Recipes[j].Name })
		ref, constraint := v1alpha1.ParseRef(c.Spec.Connector)
		if m, err := cat.Connector(ref, constraint); err == nil {
			_, sys.Checkable = s.cfg.Connectors[m.Metadata.Name]
		}
		sys.Checkable = sys.Checkable && s.cfg.OnboardingChecks
		out = append(out, sys)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Title < out[j].Title })
	writeJSON(w, http.StatusOK, map[string]any{
		"systems":      out,
		"checks":       s.cfg.OnboardingChecks,
		"storeSecrets": s.cfg.SecretStore != nil,
		"catalogRepo":  s.cfg.CatalogRepo != nil,
	})
}

// slugOf turns a person's name for a system into a connection name.
func slugOf(title string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(title) {
		switch {
		case r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r)):
			b.WriteRune(r)
			dash = false
		case unicode.IsLetter(r):
			b.WriteRune(foldAccent(r))
			dash = false
		default:
			if !dash && b.Len() > 0 {
				b.WriteByte('-')
				dash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 50 {
		out = strings.TrimRight(out[:50], "-")
	}
	return out
}

// foldAccent maps the accented letters of Western European names to
// plain ones; any other letter becomes "x".
func foldAccent(r rune) rune {
	const from, to = "àáâãäåèéêëìíîïòóôõöùúûüýÿñç", "aaaaaaeeeeiiiiooooouuuuyync"
	for i, f := range []rune(from) {
		if f == r {
			return []rune(to)[i]
		}
	}
	return 'x'
}

func plainText(v string, max int) bool {
	if len(v) > max {
		return false
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// built is a connection made from a form.
type built struct {
	conn   *v1alpha1.Connection
	yaml   string
	secret string
	ref    string
	title  string
}

// buildConnection makes the connection a person filled in, from its
// template, and its secret's value.
func (s *Server) buildConnection(req ConnectRequest, by string) (*built, *apiError) {
	cat, err := catalog.Load(s.cfg.Catalogs...)
	if err != nil {
		return nil, errorf(http.StatusInternalServerError, "catalog: %v", err)
	}
	tmpl, err := cat.Connection(req.Template)
	if err != nil || tmpl.Spec.Form == nil {
		return nil, errorf(http.StatusBadRequest, "%q is not a system the console can connect", req.Template)
	}
	form := tmpl.Spec.Form
	title := strings.TrimSpace(req.Title)
	if title == "" || !plainText(title, 80) {
		return nil, errorf(http.StatusBadRequest, "give the system a name of up to 80 characters")
	}
	name := slugOf(title)
	if !systemName.MatchString(name) {
		return nil, errorf(http.StatusBadRequest, "give the system a name with letters or digits")
	}
	if _, err := cat.Connection(name); err == nil {
		return nil, errorf(http.StatusConflict, "a system called %s is already connected: choose another name", name)
	}
	var cfg map[string]any
	if err := json.Unmarshal(tmpl.Spec.Config, &cfg); err != nil {
		return nil, errorf(http.StatusInternalServerError, "template config: %v", err)
	}
	asked := map[string]bool{}
	for _, fl := range form.Fields {
		asked[fl.Path] = true
		v, ok := req.Values[fl.Path]
		v = strings.TrimSpace(v)
		if !ok || v == "" {
			return nil, errorf(http.StatusBadRequest, "fill in %s", fl.Label)
		}
		if !plainText(v, 2048) {
			return nil, errorf(http.StatusBadRequest, "%s must be one line of text", fl.Label)
		}
		old, _ := v1alpha1.ConfigString(cfg, fl.Path)
		if isAddress(old) {
			u, err := url.Parse(v)
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
				return nil, errorf(http.StatusBadRequest, "%s must be an address such as %s", fl.Label, old)
			}
			v = strings.TrimRight(v, "/")
			moveAddress(cfg, strings.TrimRight(old, "/"), v)
		}
		setConfig(cfg, fl.Path, v)
	}
	for k := range req.Values {
		if !asked[k] {
			return nil, errorf(http.StatusBadRequest, "%q is not a setting of %s", k, form.Title)
		}
	}
	secret, e := composeSecret(form, req.Secret)
	if e != nil {
		return nil, e
	}
	ref := tmpl.Spec.SecretRef
	if ref == "" {
		m, err := cat.Connector(v1alpha1.ParseRef(tmpl.Spec.Connector))
		if err == nil {
			ref = m.Spec.Auth.SecretRef
		}
	}
	if ref != "" {
		// Secrets the console creates live apart from those a team manages
		// (SecretPrefix), where the console's vault role may only add.
		scheme, rest, _ := strings.Cut(ref, "://")
		key := rest[strings.LastIndexByte(rest, '/')+1:]
		ref = scheme + "://" + SecretPrefix + name + "/" + key
	}
	raw, _ := json.Marshal(tmpl)
	var c v1alpha1.Connection
	_ = json.Unmarshal(raw, &c)
	c.Metadata = v1alpha1.ObjectMeta{Name: name, Description: title}
	c.Spec.SecretRef = ref
	c.Spec.Form = nil // the template's form; this connection is the person's
	if c.Spec.Config, err = json.Marshal(cfg); err != nil {
		return nil, errorf(http.StatusInternalServerError, "%v", err)
	}
	if es := c.Validate(); len(es) > 0 {
		return nil, errorf(http.StatusBadRequest, "%s", es.Error())
	}
	body, err := yaml.Marshal(&c)
	if err != nil {
		return nil, errorf(http.StatusInternalServerError, "%v", err)
	}
	head := fmt.Sprintf("# %s: connected in the console by %s, from the template %s (%s).\n", title, by, tmpl.Metadata.Name, form.Title)
	return &built{conn: &c, yaml: head + string(body), secret: secret, ref: ref, title: title}, nil
}

func isAddress(v string) bool {
	return strings.HasPrefix(v, "https://") || strings.HasPrefix(v, "http://")
}

// moveAddress moves each text setting that starts with old to start with
// new: a login address follows the API's.
func moveAddress(v any, old, new string) {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			if s, ok := x.(string); ok {
				if s == old || strings.HasPrefix(s, old+"/") || strings.HasPrefix(s, old+"?") {
					t[k] = new + s[len(old):]
				}
				continue
			}
			moveAddress(x, old, new)
		}
	case []any:
		for i, x := range t {
			if s, ok := x.(string); ok {
				if s == old || strings.HasPrefix(s, old+"/") {
					t[i] = new + s[len(old):]
				}
				continue
			}
			moveAddress(x, old, new)
		}
	}
}

func setConfig(cfg map[string]any, path, v string) {
	parts := strings.Split(path, ".")
	cur := cfg
	for _, p := range parts[:len(parts)-1] {
		cur = cur[p].(map[string]any) // the form's paths are checked against the config
	}
	cur[parts[len(parts)-1]] = v
}

// composeSecret makes the secret's value from its parts.
func composeSecret(form *v1alpha1.ConnectionForm, parts map[string]string) (string, *apiError) {
	if len(form.Secret) == 0 {
		v := parts["value"]
		if strings.TrimSpace(v) == "" {
			label := form.SecretLabel
			if label == "" {
				label = "the secret"
			}
			return "", errorf(http.StatusBadRequest, "fill in %s", label)
		}
		if len(parts) > 1 {
			return "", errorf(http.StatusBadRequest, "this system's secret is one value")
		}
		return v, nil
	}
	if len(parts) > len(form.Secret) {
		return "", errorf(http.StatusBadRequest, "unexpected secret parts")
	}
	vals := make([]string, 0, len(form.Secret))
	obj := map[string]string{}
	for _, fl := range form.Secret {
		v := parts[fl.Path]
		if v == "" {
			return "", errorf(http.StatusBadRequest, "fill in %s", fl.Label)
		}
		if form.SecretJoin != "" && strings.Contains(v, form.SecretJoin) && fl.Path != form.Secret[len(form.Secret)-1].Path {
			return "", errorf(http.StatusBadRequest, "%s cannot contain %q", fl.Label, form.SecretJoin)
		}
		vals = append(vals, v)
		obj[fl.Path] = v
	}
	if form.SecretJoin != "" {
		return strings.Join(vals, form.SecretJoin), nil
	}
	b, _ := json.Marshal(obj)
	return string(b), nil
}

func decodeConnect(w http.ResponseWriter, r *http.Request) (ConnectRequest, bool) {
	var req ConnectRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request: "+err.Error())
		return req, false
	}
	return req, true
}

func (s *Server) connectCheck(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if !user.Has(RoleOperator) {
		writeError(w, http.StatusForbidden, "only operators can connect systems")
		return
	}
	if !s.cfg.OnboardingChecks {
		writeError(w, http.StatusForbidden, "connection tests are off on this console (start it with --onboarding-check)")
		return
	}
	if s.cfg.Recorder == nil {
		writeError(w, http.StatusServiceUnavailable, "connection tests are audited: start the console with --database-url")
		return
	}
	req, ok := decodeConnect(w, r)
	if !ok {
		return
	}
	b, e := s.buildConnection(req, user.ID)
	if e != nil {
		e.write(w)
		return
	}
	c, cat, e := s.parseConnection(b.yaml)
	if e != nil {
		e.write(w)
		return
	}
	results, e := s.checkConnection(r.Context(), user.ID, "connect.checked", c, cat, b.secret)
	if e != nil {
		e.write(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"connection": c.Metadata.Name, "results": results, "ok": allPassed(results)})
}

func allPassed(rs []connector.CheckResult) bool {
	for _, r := range rs {
		if !r.OK {
			return false
		}
	}
	return len(rs) > 0
}

// connectSecret stores the secret in the vault.
func (s *Server) connectSecret(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if !user.Has(RoleOperator) {
		writeError(w, http.StatusForbidden, "only operators can connect systems")
		return
	}
	if s.cfg.SecretStore == nil {
		writeError(w, http.StatusServiceUnavailable, "this console does not write to the vault (turgon console --store-secrets)")
		return
	}
	if s.cfg.Recorder == nil {
		writeError(w, http.StatusServiceUnavailable, "storing secrets is audited: start the console with --database-url")
		return
	}
	req, ok := decodeConnect(w, r)
	if !ok {
		return
	}
	b, e := s.buildConnection(req, user.ID)
	if e != nil {
		e.write(w)
		return
	}
	if b.ref == "" {
		writeError(w, http.StatusBadRequest, "this system's connection names no secret")
		return
	}
	if _, err := s.record(user.ID, "connect.secret.stored", map[string]any{"connection": b.conn.Metadata.Name, "ref": b.ref}); err != nil {
		writeError(w, http.StatusBadGateway, "audit log: "+err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.cfg.SecretStore.Create(ctx, b.ref, b.secret); err != nil {
		if errors.Is(err, secrets.ErrExists) {
			writeError(w, http.StatusConflict, "a secret is already stored for "+b.conn.Metadata.Name+": choose another name, or ask an administrator to remove the old one")
			return
		}
		writeError(w, http.StatusBadGateway, "vault: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"connection": b.conn.Metadata.Name, "ref": b.ref})
}

// ConnectPlan is a recipe drafted for the new system, and how its fields
// match.
type ConnectPlan struct {
	Recipe      string          `json:"recipe"`
	From        string          `json:"from"`
	Description string          `json:"description,omitempty"`
	Deployable  bool            `json:"deployable"`
	Level       string          `json:"level"`
	Fields      []ConnectMatch  `json:"fields"`
	Findings    []ConnectNotice `json:"findings"`
	Writes      []ConnectWrite  `json:"writes"`
}

// ConnectMatch is a field a mapping fills: matched (certified, or approved
// by a person), suggested (proposed, confident) or review (a person must
// look at it before the recipe can run).
type ConnectMatch struct {
	Mapping    string `json:"mapping"`
	Target     string `json:"target"`
	Expression string `json:"expression"`
	Status     string `json:"status"`
	Rationale  string `json:"rationale,omitempty"`
}

// ConnectNotice is something the verifier says, in its words.
type ConnectNotice struct {
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

// ConnectWrite is a write the recipe makes.
type ConnectWrite struct {
	Target    string `json:"target"`
	Operation string `json:"operation"`
	Approval  string `json:"approval"`
}

func (s *Server) planAll(ctx context.Context, req ConnectRequest, by string) (*built, []*drafted, *apiError) {
	b, e := s.buildConnection(req, by)
	if e != nil {
		return nil, nil, e
	}
	if len(req.Recipes) == 0 || len(req.Recipes) > 10 {
		return nil, nil, errorf(http.StatusBadRequest, "pick between one and ten flows")
	}
	seen := map[string]bool{}
	var ds []*drafted
	for _, name := range req.Recipes {
		if seen[name] {
			continue
		}
		seen[name] = true
		d, e := s.draftRecipe(ctx, OnboardingDraftRequest{YAML: b.yaml, Template: req.Template, Recipe: name}, by, req.approve())
		if e != nil {
			return nil, nil, e
		}
		ds = append(ds, d)
	}
	return b, ds, nil
}

func planOf(d *drafted) ConnectPlan {
	p := ConnectPlan{Recipe: d.recipeName, From: d.base, Description: d.rc.Metadata.Description, Deployable: d.report.Deployable,
		Level: d.report.Level, Fields: []ConnectMatch{}, Findings: []ConnectNotice{}, Writes: []ConnectWrite{}}
	queued := map[string]bool{}
	var walk func(r *verifier.Report)
	walk = func(r *verifier.Report) {
		for _, it := range r.ReviewQueue {
			queued[it.Mapping+"\x00"+it.Target] = true
		}
		for _, f := range r.Findings {
			if f.Severity != verifier.SeverityInfo {
				p.Findings = append(p.Findings, ConnectNotice{Severity: string(f.Severity), Message: f.Message})
			}
		}
		for _, c := range r.Children {
			walk(c)
		}
	}
	walk(d.report)
	seen := map[string]bool{}
	for _, st := range d.rc.Spec.Steps {
		if st.Write != nil {
			approval := st.Write.Approval
			if approval == "" {
				approval = v1alpha1.ApprovalPolicy
			}
			p.Writes = append(p.Writes, ConnectWrite{Target: st.Write.Target, Operation: st.Write.Operation, Approval: approval})
		}
		if st.Map == nil || seen[st.Map.Mapping] {
			continue
		}
		seen[st.Map.Mapping] = true
		m, err := d.cat.Mapping(st.Map.Mapping)
		if err != nil {
			continue
		}
		for _, f := range m.Spec.Fields {
			status := "matched"
			switch {
			case queued[m.Metadata.Name+"\x00"+f.Target] || queued[st.Map.Mapping+"\x00"+f.Target]:
				status = "review"
			case f.Origin == v1alpha1.OriginAI && !f.Approved:
				status = "suggested"
			}
			p.Fields = append(p.Fields, ConnectMatch{Mapping: m.Metadata.Name, Target: f.Target, Expression: f.Expression, Status: status, Rationale: f.Rationale})
		}
	}
	return p
}

func (s *Server) connectPlan(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if !user.Has(RoleOperator) {
		writeError(w, http.StatusForbidden, "only operators can connect systems")
		return
	}
	req, ok := decodeConnect(w, r)
	if !ok {
		return
	}
	b, ds, e := s.planAll(r.Context(), req, user.ID)
	if e != nil {
		e.write(w)
		return
	}
	plans := make([]ConnectPlan, 0, len(ds))
	for _, d := range ds {
		plans = append(plans, planOf(d))
	}
	writeJSON(w, http.StatusOK, map[string]any{"connection": b.conn.Metadata.Name, "secretRef": b.ref, "plans": plans})
}

// connectFiles is what turning a system on adds to the catalog.
func connectFiles(b *built, ds []*drafted) ([]CatalogFile, *apiError) {
	name := b.conn.Metadata.Name
	files := []CatalogFile{{Path: "connections/" + name + ".yaml", Content: b.yaml}}
	mappings := map[string]string{}
	for _, d := range ds {
		for n, m := range d.mappings {
			if old, ok := mappings[n]; ok && old != m {
				return nil, errorf(http.StatusConflict, "two flows copy the mapping %s differently: turn them on one at a time", n)
			}
			mappings[n] = m
		}
		files = append(files, CatalogFile{Path: "recipes/" + d.recipeName + ".yaml", Content: d.recipe})
	}
	for n, m := range mappings {
		files = append(files, CatalogFile{Path: "mappings/" + n + ".yaml", Content: m})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

// connectTurnOn proposes the connection, its mappings and recipes to the
// catalog repository; without one it hands the files over as a zip.
func (s *Server) connectTurnOn(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if !user.Has(RoleOperator) {
		writeError(w, http.StatusForbidden, "only operators can connect systems")
		return
	}
	if s.cfg.Recorder == nil {
		writeError(w, http.StatusServiceUnavailable, "turning systems on is audited: start the console with --database-url")
		return
	}
	req, ok := decodeConnect(w, r)
	if !ok {
		return
	}
	if len(req.Note) > 2000 {
		writeError(w, http.StatusBadRequest, "the note is too long")
		return
	}
	b, ds, e := s.planAll(r.Context(), req, user.ID)
	if e != nil {
		e.write(w)
		return
	}
	var blocked []string
	for _, d := range ds {
		if !d.report.Deployable {
			blocked = append(blocked, d.recipeName)
		}
	}
	if len(blocked) > 0 {
		writeError(w, http.StatusConflict, "the verifier blocks "+strings.Join(blocked, ", ")+": fix what it says before turning it on")
		return
	}
	files, e := connectFiles(b, ds)
	if e != nil {
		e.write(w)
		return
	}
	name := b.conn.Metadata.Name
	recipes := make([]string, 0, len(ds))
	for _, d := range ds {
		recipes = append(recipes, d.recipeName)
	}
	if s.cfg.CatalogRepo == nil {
		if _, err := s.record(user.ID, "connect.downloaded", map[string]any{"connection": name, "recipes": recipes}); err != nil {
			writeError(w, http.StatusBadGateway, "audit log: "+err.Error())
			return
		}
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for _, f := range files {
			fw, err := zw.Create(f.Path)
			if err == nil {
				_, err = fw.Write([]byte(f.Content))
			}
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		if err := zw.Close(); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"connection": name, "zip": base64.StdEncoding.EncodeToString(buf.Bytes()), "files": len(files)})
		return
	}
	var body strings.Builder
	fmt.Fprintf(&body, "**%s** connected from the Turgon console by %s, from the template `%s`.\n\n", b.title, user.ID, req.Template)
	fmt.Fprintf(&body, "- connection `%s`; its secret is in the vault at `%s`, not in this change\n", name, b.ref)
	for _, d := range ds {
		approval := "each write waits for a person"
		if !req.approve() {
			approval = "writes follow the approval policy"
		}
		fmt.Fprintf(&body, "- recipe `%s`, from `%s`: the verifier says %s; %s\n", d.recipeName, d.base, d.report.Level, approval)
	}
	if n := strings.TrimSpace(req.Note); n != "" {
		fmt.Fprintf(&body, "\n%s\n", n)
	}
	body.WriteString("\nMerging deploys it as any other catalog change: compiled, signed and rolled out.\n")
	branch := fmt.Sprintf("turgon/connect-%s-%d", name, time.Now().Unix())
	if _, err := s.record(user.ID, "connect.proposed", map[string]any{"connection": name, "recipes": recipes, "repo": s.cfg.CatalogRepo.Repo, "branch": branch}); err != nil {
		writeError(w, http.StatusBadGateway, "audit log: "+err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	u, err := s.cfg.CatalogRepo.Propose(ctx, branch, "Connect "+b.title, body.String(), files)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"connection": name, "url": u, "branch": branch, "files": len(files)})
}
