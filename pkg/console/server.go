// Package console serves Turgon's web console (architecture §12): runs,
// the approval queue with dry-run previews, the audit log with chain
// verification, and verifier reports for the catalog, including fields
// waiting in the mapping review queue.
package console

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/fduser123-coding/turgon/apis/v1alpha1"
	"github.com/fduser123-coding/turgon/pkg/audit"
	"github.com/fduser123-coding/turgon/pkg/catalog"
	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/engine"
	"github.com/fduser123-coding/turgon/pkg/legacy"
	"github.com/fduser123-coding/turgon/pkg/verifier"
)

// The React app is built into dist by `make console`; see console/.
//
//go:embed all:dist
var dist embed.FS

// Config assembles a console server.
type Config struct {
	Runs     Runs
	Auth     Authenticator
	Catalogs []string
	Audit    []AuditSource
	// Steward, Xref and Recorder enable the data-steward queue: failed runs
	// waiting for a master record, the cross-reference store stewards
	// write to, and the audit log that records each link.
	Steward  StewardRuns
	Xref     XrefStore
	Recorder audit.Recorder
	// Retry lets operators start failed runs again (audited in Recorder).
	Retry Retrier
	// UndoRetry lets operators undo again a write a run could not undo,
	// and UndoFixes keeps those they fixed by hand (both audited).
	UndoRetry UndoRetrier
	UndoFixes UndoFixes
	// Reviews keeps stewards' decisions on the catalog's mapping review
	// queue (audited in Recorder).
	Reviews ReviewStore
	// Meta reads the metadata graph: what each system holds, as `turgon
	// discover` found it, and how it changed.
	Meta MetaStore
	// Ledger lists the open requests for approval and releases orphaned
	// ones (audited in Recorder), and Waker wakes the runs that waited.
	Ledger Ledger
	Waker  Waker
	// Sweeps lists how the sweeps stand: what each found gone, when it is
	// next due, and its last error.
	Sweeps SweepLister
	// Alerts lists Turgon's alerts pending or firing (Prometheus), shown
	// with the recipes they concern.
	Alerts AlertSource
	// Silences lets operators silence an alert in Alertmanager (audited in
	// Recorder), and shows which alerts are silenced.
	Silences Silencer
	// LegacyAgents are the AI agents the Legacy code page may ask for
	// operation names, mappings and translations; operators pick one, and
	// the uploaded sources are sent to it (audited first).
	LegacyAgents []legacy.Agent
	// AgentStates keeps which agents operators turned off, and their last
	// checks (the AI agents page); without it every agent is on.
	AgentStates AgentStore
	// Connectors builds connectors for onboarding's connection tests, which
	// run only with OnboardingChecks (the console then calls the hosts an
	// operator names).
	Connectors       connector.Registry
	OnboardingChecks bool
	// CatalogRepo, when set, lets onboarding open a pull request with the
	// drafted connection, mappings and recipe on the catalog's repository.
	CatalogRepo *CatalogRepo
	// SecretStore, when set, lets Connect a system put the secret a
	// person types in the vault (audited; the value is never logged).
	SecretStore SecretStore
	// Assets overrides the embedded web app; for tests and development.
	Assets fs.FS
}

// Server is the console HTTP handler.
type Server struct {
	cfg Config
	mux *http.ServeMux
	// draftKey signs the mappings the Legacy code page drafts.
	draftKey []byte
}

// New returns a console server.
func New(cfg Config) *Server {
	if cfg.Assets == nil {
		sub, _ := fs.Sub(dist, "dist")
		cfg.Assets = sub
	}
	s := &Server{cfg: cfg, mux: http.NewServeMux(), draftKey: make([]byte, 32)}
	if k := os.Getenv("TURGON_CONSOLE_SESSION_KEY"); len(k) >= 32 {
		// Replicas share the session key: a draft one made, another reviews.
		mac := hmac.New(sha256.New, []byte(k))
		mac.Write([]byte("turgon legacy drafts"))
		s.draftKey = mac.Sum(nil)
	} else if _, err := rand.Read(s.draftKey); err != nil {
		panic(err) // no randomness: nothing else here would be safe either
	}
	s.mux.HandleFunc("GET /api/me", s.me)
	s.mux.HandleFunc("GET /api/runs", s.listRuns)
	s.mux.HandleFunc("GET /api/undos", s.listUndos)
	s.mux.HandleFunc("POST /api/undos/retry", s.retryUndo)
	s.mux.HandleFunc("POST /api/undos/fixed", s.fixUndo)
	s.mux.HandleFunc("GET /api/runs/{id...}", s.getRun)
	s.mux.HandleFunc("POST /api/decisions", s.decide)
	s.mux.HandleFunc("POST /api/runs/retry", s.retryRun)
	s.mux.HandleFunc("GET /api/audit", s.audit)
	s.mux.HandleFunc("GET /api/catalog", s.catalog)
	s.mux.HandleFunc("GET /api/integrations", s.integrations)
	s.mux.HandleFunc("GET /api/steward", s.stewardQueue)
	s.mux.HandleFunc("POST /api/steward/links", s.stewardLink)
	s.mux.HandleFunc("POST /api/reviews", s.reviewField)
	s.mux.HandleFunc("GET /api/ledger", s.ledger)
	s.mux.HandleFunc("POST /api/ledger/release", s.releaseRequest)
	s.mux.HandleFunc("GET /api/sweeps", s.sweeps)
	s.mux.HandleFunc("GET /api/alerts", s.alerts)
	s.mux.HandleFunc("POST /api/alerts/silence", s.silenceAlert)
	s.mux.HandleFunc("GET /api/legacy", s.legacyInfo)
	s.mux.HandleFunc("GET /api/legacy/agents", s.agentsList)
	s.mux.HandleFunc("POST /api/legacy/agents/check", s.agentsCheck)
	s.mux.HandleFunc("POST /api/legacy/agents/state", s.agentsState)
	s.mux.HandleFunc("POST /api/legacy/analyze", s.legacyAnalyze)
	s.mux.HandleFunc("POST /api/legacy/mapping", s.legacyMapping)
	s.mux.HandleFunc("POST /api/legacy/translate", s.legacyTranslate)
	s.mux.HandleFunc("GET /api/onboarding/templates", s.onboardingTemplates)
	s.mux.HandleFunc("POST /api/onboarding/check", s.onboardingCheck)
	s.mux.HandleFunc("POST /api/onboarding/draft", s.onboardingDraft)
	s.mux.HandleFunc("POST /api/onboarding/propose", s.onboardingPropose)
	s.mux.HandleFunc("GET /api/connect/systems", s.connectSystems)
	s.mux.HandleFunc("POST /api/connect/check", s.connectCheck)
	s.mux.HandleFunc("POST /api/connect/secret", s.connectSecret)
	s.mux.HandleFunc("POST /api/connect/plan", s.connectPlan)
	s.mux.HandleFunc("POST /api/connect/turn-on", s.connectTurnOn)
	s.mux.HandleFunc("GET /api/meta", s.metaOverview)
	s.mux.HandleFunc("GET /api/meta/{endpoint}", s.metaDetail)
	s.mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "no such endpoint")
	})
	s.mux.HandleFunc("/", s.static)
	return s
}

// ServeHTTP authenticates every request and applies security headers.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" { // for probes; reveals nothing
		_, _ = w.Write([]byte("ok\n"))
		return
	}
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	interactive, _ := s.cfg.Auth.(Interactive)
	if interactive != nil && strings.HasPrefix(r.URL.Path, "/auth/") {
		interactive.ServeAuth(w, r)
		return
	}
	user, err := s.cfg.Auth.Authenticate(r)
	switch {
	case err != nil && interactive != nil && r.Method == http.MethodGet && !strings.HasPrefix(r.URL.Path, "/api/"):
		// A page load without a session: sign in, then come back here.
		http.Redirect(w, r, interactive.LoginURL(r.URL.RequestURI()), http.StatusFound)
		return
	case err != nil && interactive != nil:
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "your session ended; sign in again", "login": interactive.LoginURL("/")})
		return
	case err != nil:
		writeError(w, http.StatusUnauthorized, "sign in through your identity provider to use the console")
		return
	case !user.Has(RoleViewer):
		writeError(w, http.StatusForbidden, "your account may not use this console")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if err := sameOrigin(r); err != nil {
			writeError(w, http.StatusForbidden, err.Error())
			return
		}
	}
	s.mux.ServeHTTP(w, withUser(r, user))
}

// sameOrigin rejects cross-site state changes: they must be JSON (which a
// plain HTML form cannot send) and, when the browser says where they came
// from, come from this host.
func sameOrigin(r *http.Request) error {
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		return errors.New("state-changing requests must be application/json")
	}
	if o := r.Header.Get("Origin"); o != "" {
		u, err := url.Parse(o)
		if err != nil || u.Host != r.Host {
			return errors.New("cross-origin request refused")
		}
	}
	return nil
}

// Serve listens on addr. Dev authentication is refused on anything but a
// loopback address.
func (s *Server) Serve(addr string) error {
	if _, dev := s.cfg.Auth.(DevAuth); dev {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return err
		}
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return fmt.Errorf("dev authentication only listens on loopback addresses, not %s", addr)
		}
	}
	srv := &http.Server{Addr: addr, Handler: s, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute}
	return srv.ListenAndServe()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// Me is the signed-in user, with the sign-out URL when the console signs
// people in itself.
type Me struct {
	User
	Logout string `json:"logout,omitempty"`
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	m := Me{User: userFrom(r)}
	if i, ok := s.cfg.Auth.(Interactive); ok {
		m.Logout = i.LogoutURL()
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) listRuns(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n <= 500 {
		limit = n
	}
	runs, err := s.cfg.Runs.List(r.Context(), limit)
	if err != nil {
		writeError(w, http.StatusBadGateway, "workflow engine: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, runs)
}

func (s *Server) getRun(w http.ResponseWriter, r *http.Request) {
	d, err := s.cfg.Runs.Get(r.Context(), r.PathValue("id"))
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "run not found")
	case err != nil:
		writeError(w, http.StatusBadGateway, "workflow engine: "+err.Error())
	default:
		s.withFixes(r.Context(), d.ID, d.RunID, d.Undos)
		writeJSON(w, http.StatusOK, d)
	}
}

// Decision is an approver's answer to a pending approval.
type Decision struct {
	RunID    string `json:"runId"`
	Step     string `json:"step"`
	Digest   string `json:"digest"`
	Decision string `json:"decision"` // approve or reject
	Note     string `json:"note,omitempty"`
}

func (s *Server) decide(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if !user.Has(RoleApprover) {
		writeError(w, http.StatusForbidden, "you are not an approver")
		return
	}
	var d Decision
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		writeError(w, http.StatusBadRequest, "invalid decision: "+err.Error())
		return
	}
	status := map[string]string{"approve": "approved", "reject": "rejected"}[d.Decision]
	if status == "" || d.RunID == "" || d.Step == "" || d.Digest == "" {
		writeError(w, http.StatusBadRequest, "runId, step, digest and decision (approve or reject) are required")
		return
	}
	// The decision must be about what the run is waiting for right now.
	p, err := s.cfg.Runs.Pending(r.Context(), d.RunID)
	if err != nil {
		writeError(w, http.StatusBadGateway, "workflow engine: "+err.Error())
		return
	}
	if p == nil || p.Step != d.Step || p.Digest != d.Digest {
		writeError(w, http.StatusConflict, "this run is no longer waiting for that decision; reload")
		return
	}
	// Identities compare without case or surrounding space: the identity
	// provider and an agent's on-behalf-of claim may spell an email apart.
	if sameIdentity(p.Request.Subject.ID, user.ID) || sameIdentity(p.Request.Subject.OnBehalfOf, user.ID) {
		writeError(w, http.StatusForbidden, "you cannot approve a write made on your own behalf")
		return
	}
	sig := engine.ApprovalSignal{Step: d.Step, Digest: d.Digest, Status: status, By: user.ID, Note: d.Note}
	if err := s.cfg.Runs.Signal(r.Context(), d.RunID, sig); err != nil {
		writeError(w, http.StatusBadGateway, "workflow engine: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": status})
}

// AuditLog is one audit file's verification result and latest entries.
type AuditLog struct {
	File    string        `json:"file"`
	OK      bool          `json:"ok"`
	Error   string        `json:"error,omitempty"`
	Count   uint64        `json:"count"`
	Head    string        `json:"head,omitempty"`
	Entries []audit.Entry `json:"entries"`
}

func (s *Server) audit(w http.ResponseWriter, r *http.Request) {
	limit := 200
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n <= 2000 {
		limit = n
	}
	out := make([]AuditLog, 0, len(s.cfg.Audit))
	for _, src := range s.cfg.Audit {
		out = append(out, src.Read(r.Context(), limit))
	}
	writeJSON(w, http.StatusOK, out)
}

// AuditSource is an audit log the console shows and verifies.
type AuditSource interface {
	Read(ctx context.Context, limit int) AuditLog
}

// AuditFile is a file-based audit log.
type AuditFile string

func (f AuditFile) Read(_ context.Context, limit int) AuditLog {
	return readAudit(string(f), limit)
}

// AuditTable is an audit log stored in Postgres.
type AuditTable struct {
	Name string
	Log  interface {
		Verify(ctx context.Context) (*audit.Entry, error)
		Tail(ctx context.Context, limit int) ([]audit.Entry, error)
	}
}

func (a AuditTable) Read(ctx context.Context, limit int) AuditLog {
	l := AuditLog{File: a.Name, Entries: []audit.Entry{}}
	last, err := a.Log.Verify(ctx)
	l.OK = err == nil
	if err != nil {
		l.Error = err.Error()
	}
	if last != nil {
		l.Count, l.Head = last.Seq, last.Hash
	}
	if tail, err := a.Log.Tail(ctx, limit); err == nil {
		l.Entries = tail
	} else if l.Error == "" {
		l.Error = err.Error()
	}
	return l
}

func readAudit(path string, limit int) AuditLog {
	l := AuditLog{File: path, Entries: []audit.Entry{}}
	data, err := os.ReadFile(path)
	if err != nil {
		l.Error = err.Error()
		return l
	}
	last, err := audit.Verify(strings.NewReader(string(data)))
	l.OK = err == nil
	if err != nil {
		l.Error = err.Error()
	}
	if last != nil {
		l.Count, l.Head = last.Seq, last.Hash
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	for i := len(lines) - 1; i >= 0 && len(l.Entries) < limit; i-- {
		var e audit.Entry
		if json.Unmarshal([]byte(lines[i]), &e) == nil {
			l.Entries = append(l.Entries, e)
		}
	}
	return l
}

// CatalogReport is the verifier's view of the catalog.
type CatalogReport struct {
	Error   string             `json:"error,omitempty"`
	Reports []*verifier.Report `json:"reports"`
}

func (s *Server) catalog(w http.ResponseWriter, r *http.Request) {
	out := CatalogReport{Reports: []*verifier.Report{}}
	if len(s.cfg.Catalogs) == 0 {
		writeJSON(w, http.StatusOK, out)
		return
	}
	cat, err := catalog.Load(s.cfg.Catalogs...)
	if err != nil {
		out.Error = err.Error()
		writeJSON(w, http.StatusOK, out)
		return
	}
	opts, err := s.verifierOptions(r.Context())
	if err != nil {
		out.Error = "mapping reviews: " + err.Error()
	}
	v := verifier.New(cat, opts)
	for _, obj := range cat.All() {
		switch obj.GetTypeMeta().Kind {
		case v1alpha1.KindRecipe, v1alpha1.KindStackBlueprint:
			out.Reports = append(out.Reports, v.Verify(obj))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// queued returns the review queue of a recipe or blueprint, including its
// children's (a blueprint's recipes).
func queued(v *verifier.Verifier, obj v1alpha1.Object) []verifier.ReviewItem {
	switch obj.GetTypeMeta().Kind {
	case v1alpha1.KindRecipe, v1alpha1.KindStackBlueprint:
	default:
		return nil
	}
	var items []verifier.ReviewItem
	var walk func(r *verifier.Report)
	walk = func(r *verifier.Report) {
		items = append(items, r.ReviewQueue...)
		for _, c := range r.Children {
			walk(c)
		}
	}
	walk(v.Verify(obj))
	return items
}

// static serves the single-page app, falling back to index.html.
func (s *Server) static(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name != "" {
		if f, err := s.cfg.Assets.Open(name); err == nil {
			st, _ := f.Stat()
			f.Close()
			if st != nil && !st.IsDir() {
				if strings.HasPrefix(name, "assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				http.ServeFileFS(w, r, s.cfg.Assets, name)
				return
			}
		}
	}
	if _, err := fs.Stat(s.cfg.Assets, "index.html"); err != nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintln(w, "The console web app is not built into this binary. Run `make console` and rebuild; the API is at /api/.")
		return
	}
	http.ServeFileFS(w, r, s.cfg.Assets, "index.html")
}

// sameIdentity reports whether two non-empty identities name one person.
func sameIdentity(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	return a != "" && strings.EqualFold(a, b)
}
