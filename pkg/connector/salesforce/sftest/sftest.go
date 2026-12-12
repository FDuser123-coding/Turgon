// Package sftest is an in-process fake of the Salesforce REST API for tests:
// OAuth (JWT bearer with signature checks, client credentials), SOQL queries
// with pagination, sObject reads and updates, and Salesforce-style errors.
package sftest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// OrgID is the fake org's ID.
const OrgID = "00D000000000001AAA"

// Server is a fake Salesforce org.
type Server struct {
	*httptest.Server
	Key      *rsa.PrivateKey
	ClientID string
	Username string
	// PageSize is the number of records per query page. Default 2000.
	PageSize int
	// ReadOnly lists "SObject.Field" names the integration user cannot edit.
	ReadOnly map[string]bool
	// Types overrides the type describe reports for "SObject.Field".
	Types map[string]string
	// Fields declares an sObject's fields, which describe reports with
	// those seen on stored records (an org's schema exists without data).
	Fields map[string][]string
	// FailPatch, if set, can reject an update with a Salesforce error code.
	FailPatch func(sobject, id string, fields map[string]any) (status int, code, msg string)

	mu       sync.Mutex
	records  map[string]map[string]map[string]any // sobject -> id -> record
	upserted int                                  // numbers the records upserts create
	tokens   map[string]bool
	cursors  map[string][]map[string]any
	nextID   int
	Logins   int
	Patches  int

	// JobPolls is how many status checks a Bulk API job takes to complete
	// (default 2); FailJobs, if set, fails every job with this message.
	JobPolls                 int
	FailJobs                 string
	jobs                     map[string]*bulkJob
	bulkCreated, bulkDeleted int

	// PubSubAddr is where PubSub listens (default a free loopback port).
	PubSubAddr string
	ps         *pubSub
	ms         *managedSubs
}

// New starts a fake org.
func New() *Server {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	s := &Server{
		Key: key, ClientID: "3MVG9test", Username: "turgon-integration@example.com", PageSize: 2000, JobPolls: 2,
		records: map[string]map[string]map[string]any{}, tokens: map[string]bool{}, cursors: map[string][]map[string]any{},
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// PrivateKeyPEM returns the integration user's key as PKCS#8 PEM.
func (s *Server) PrivateKeyPEM() string {
	der, _ := x509.MarshalPKCS8PrivateKey(s.Key)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// Credentials returns the JSON secret a connection would resolve.
func (s *Server) Credentials() string {
	b, _ := json.Marshal(map[string]string{
		"loginUrl": s.URL, "clientId": s.ClientID, "username": s.Username, "privateKey": s.PrivateKeyPEM(),
	})
	return string(b)
}

// ExpireTokens invalidates every issued access token.
func (s *Server) ExpireTokens() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens = map[string]bool{}
}

// Put creates or replaces a record and stamps SystemModstamp.
func (s *Server) Put(sobject, id string, fields map[string]any, modstamp time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := map[string]any{}
	for k, v := range fields {
		rec[k] = v
	}
	rec["Id"] = id
	rec["SystemModstamp"] = modstamp.UTC().Format("2006-01-02T15:04:05.000+0000")
	if s.records[sobject] == nil {
		s.records[sobject] = map[string]map[string]any{}
	}
	s.records[sobject][id] = rec
}

// Get returns a copy of a record.
func (s *Server) Get(sobject, id string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]any{}
	for k, v := range s.records[sobject][id] {
		out[k] = v
	}
	return out
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode([]map[string]string{{"errorCode": code, "message": msg}})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/services/oauth2/token" {
		s.token(w, r)
		return
	}
	s.mu.Lock()
	ok := s.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	s.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusUnauthorized, "INVALID_SESSION_ID", "Session expired or invalid")
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	// services/data/vXX.X/{query|sobjects}/...
	if len(parts) < 4 || parts[0] != "services" || parts[1] != "data" {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "unknown path")
		return
	}
	switch {
	case parts[3] == "tooling" && len(parts) >= 5:
		s.tooling(w, r, parts)
	case parts[3] == "jobs" && len(parts) >= 5 && parts[4] == "query":
		s.bulk(w, r, parts)
	case parts[3] == "query" && len(parts) == 4:
		s.query(w, r.URL.Query().Get("q"))
	case parts[3] == "query" && len(parts) == 5:
		s.page(w, parts[4])
	case parts[3] == "sobjects" && len(parts) == 6 && parts[5] == "describe":
		s.describe(w, parts[4])
	case parts[3] == "sobjects" && len(parts) == 6 && r.Method == http.MethodGet:
		s.read(w, parts[4], parts[5], r.URL.Query().Get("fields"))
	case parts[3] == "sobjects" && len(parts) == 6 && r.Method == http.MethodPatch:
		s.patch(w, r, parts[4], parts[5])
	case parts[3] == "sobjects" && len(parts) == 6 && r.Method == http.MethodDelete:
		s.delete(w, parts[4], parts[5])
	// sobjects/{SObject}/{ExternalIdField}/{value}: read or upsert by an
	// external ID field.
	case parts[3] == "sobjects" && len(parts) == 7 && s.ambiguous(parts[4], parts[5], parts[6]):
		writeErr(w, http.StatusMultipleChoices, "MULTIPLE_CHOICES", "more than one record has "+parts[5]+" = "+parts[6])
	case parts[3] == "sobjects" && len(parts) == 7 && r.Method == http.MethodGet:
		if id, ok := s.byExternal(parts[4], parts[5], parts[6]); ok {
			s.read(w, parts[4], id, r.URL.Query().Get("fields"))
		} else {
			writeErr(w, http.StatusNotFound, "NOT_FOUND", "The requested resource does not exist")
		}
	case parts[3] == "sobjects" && len(parts) == 7 && r.Method == http.MethodPatch:
		s.upsert(w, r, parts[4], parts[5], parts[6])
	default:
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "unknown path")
	}
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	switch r.Form.Get("grant_type") {
	case "urn:ietf:params:oauth:grant-type:jwt-bearer":
		if err := s.checkAssertion(r.Form.Get("assertion")); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant", "error_description": err.Error()})
			return
		}
	case "client_credentials":
		if r.Form.Get("client_id") != s.ClientID || r.Form.Get("client_secret") != "secret" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
			return
		}
	default:
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "unsupported_grant_type"})
		return
	}
	s.mu.Lock()
	s.Logins++
	tok := fmt.Sprintf("00Dtoken%d", s.Logins)
	s.tokens[tok] = true
	s.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]string{"access_token": tok, "instance_url": s.URL, "token_type": "Bearer",
		"id": s.URL + "/id/" + OrgID + "/005000000000001AAA"})
}

func (s *Server) checkAssertion(jwt string) error {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return fmt.Errorf("malformed assertion")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&s.Key.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
		return fmt.Errorf("invalid signature")
	}
	raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var c struct {
		Iss, Sub, Aud string
		Exp           int64
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return err
	}
	switch {
	case c.Iss != s.ClientID:
		return fmt.Errorf("client identifier invalid")
	case c.Sub != s.Username:
		return fmt.Errorf("user hasn't approved this consumer")
	case c.Aud != s.URL:
		return fmt.Errorf("audience is invalid")
	case time.Unix(c.Exp, 0).Before(time.Now()):
		return fmt.Errorf("expired assertion")
	}
	return nil
}

var (
	fromRE     = regexp.MustCompile(`FROM (\w+) WHERE`)
	stampRE    = regexp.MustCompile(`SystemModstamp > (\S+)`)
	soqlCondRE = regexp.MustCompile(`(\w+) (=|!=) (?:'([^']*)'|(null)\b)`)
)

// query supports the SOQL the connector issues:
// SELECT ... FROM X WHERE [(conditions) AND] SystemModstamp > T ORDER BY SystemModstamp, Id,
// and SELECT ... FROM X WHERE (Id = 'v') to read one record. The conditions
// are ANDed Field = 'v', Field != 'v', Field = null and Field != null.
func (s *Server) query(w http.ResponseWriter, soql string) {
	m := fromRE.FindStringSubmatch(soql)
	st := stampRE.FindStringSubmatch(soql)
	if m == nil || (st != nil && !strings.HasSuffix(soql, "ORDER BY SystemModstamp, Id")) {
		writeErr(w, http.StatusBadRequest, "MALFORMED_QUERY", "unsupported query: "+soql)
		return
	}
	var after time.Time
	if st != nil {
		var err error
		if after, err = time.Parse("2006-01-02T15:04:05.000Z", st[1]); err != nil {
			writeErr(w, http.StatusBadRequest, "MALFORMED_QUERY", "bad datetime literal "+st[1])
			return
		}
	}
	where := soql[strings.Index(soql, " WHERE ")+7:]
	if i := strings.Index(where, " ORDER BY "); i >= 0 {
		where = where[:i]
	}
	// Every condition must be one the fake evaluates: one it skipped would
	// return rows Salesforce filters out, and hide a wrong where clause.
	var conds [][]string
	for _, term := range strings.Split(strings.NewReplacer("(", "", ")", "").Replace(where), " AND ") {
		term = strings.TrimSpace(term)
		if strings.HasPrefix(term, "SystemModstamp > ") {
			continue
		}
		c := soqlCondRE.FindStringSubmatch(term)
		if c == nil || c[0] != term {
			writeErr(w, http.StatusBadRequest, "MALFORMED_QUERY", "the fake does not evaluate the condition "+term)
			return
		}
		conds = append(conds, c)
	}
	holds := func(rec map[string]any) bool {
		for _, c := range conds {
			v, set := rec[c[1]]
			var same bool
			if c[4] == "null" {
				same = !set || v == nil
			} else {
				same = set && v != nil && fmt.Sprint(v) == c[3]
			}
			if same != (c[2] == "=") {
				return false
			}
		}
		return true
	}
	s.mu.Lock()
	var out []map[string]any
	for _, rec := range s.records[m[1]] {
		ts, _ := time.Parse("2006-01-02T15:04:05.000-0700", rec["SystemModstamp"].(string))
		if !ts.After(after) || !holds(rec) {
			continue
		}
		cp := map[string]any{"attributes": map[string]any{"type": m[1]}}
		for k, v := range rec {
			cp[k] = v
		}
		out = append(out, cp)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i]["SystemModstamp"].(string), out[j]["SystemModstamp"].(string)
		if a != b {
			return a < b
		}
		return out[i]["Id"].(string) < out[j]["Id"].(string)
	})
	s.respondPage(w, out)
}

func (s *Server) respondPage(w http.ResponseWriter, recs []map[string]any) {
	size := s.PageSize
	page := recs
	res := map[string]any{"totalSize": len(recs), "done": true}
	if len(recs) > size {
		page = recs[:size]
		s.mu.Lock()
		s.nextID++
		id := fmt.Sprintf("01g%d-%d", s.nextID, size)
		s.cursors[id] = recs[size:]
		s.mu.Unlock()
		res["done"] = false
		res["nextRecordsUrl"] = "/services/data/v61.0/query/" + id
	}
	if page == nil {
		page = []map[string]any{}
	}
	res["records"] = page
	_ = json.NewEncoder(w).Encode(res)
}

func (s *Server) page(w http.ResponseWriter, id string) {
	s.mu.Lock()
	recs, ok := s.cursors[id]
	delete(s.cursors, id)
	s.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusBadRequest, "INVALID_QUERY_LOCATOR", "invalid query locator")
		return
	}
	s.respondPage(w, recs)
}

func (s *Server) read(w http.ResponseWriter, sobject, id, fields string) {
	s.mu.Lock()
	rec, ok := s.records[sobject][id]
	out := map[string]any{"attributes": map[string]any{"type": sobject}, "Id": id}
	if ok {
		for _, f := range strings.Split(fields, ",") {
			if f != "" {
				out[f] = rec[f]
			}
		}
	}
	s.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "The requested resource does not exist")
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Server) patch(w http.ResponseWriter, r *http.Request, sobject, id string) {
	var fields map[string]any
	if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON_PARSER_ERROR", err.Error())
		return
	}
	if s.FailPatch != nil {
		if status, code, msg := s.FailPatch(sobject, id, fields); status != 0 {
			writeErr(w, status, code, msg)
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[sobject][id]
	if !ok {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "The requested resource does not exist")
		return
	}
	for k, v := range fields {
		rec[k] = v
	}
	rec["SystemModstamp"] = time.Now().UTC().Format("2006-01-02T15:04:05.000+0000")
	s.Patches++
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) delete(w http.ResponseWriter, sobject, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.records[sobject][id]; !ok {
		writeErr(w, http.StatusNotFound, "ENTITY_IS_DELETED", "entity is deleted")
		return
	}
	delete(s.records[sobject], id)
	w.WriteHeader(http.StatusNoContent)
}

// ambiguous reports an external ID held by several records.
func (s *Server) ambiguous(sobject, field, value string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, rec := range s.records[sobject] {
		if fmt.Sprint(rec[field]) == value {
			n++
		}
	}
	return n > 1
}

func (s *Server) byExternal(sobject, field, value string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []string
	for id, rec := range s.records[sobject] {
		if fmt.Sprint(rec[field]) == value {
			found = append(found, id)
		}
	}
	if len(found) != 1 {
		return "", false
	}
	return found[0], true
}

// upsert creates the record with field = value, or updates the one that
// has it, as Salesforce's upsert by external ID does: 201 with the new ID,
// or 200 with created false.
func (s *Server) upsert(w http.ResponseWriter, r *http.Request, sobject, field, value string) {
	var fields map[string]any
	if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON_PARSER_ERROR", err.Error())
		return
	}
	if _, set := fields[field]; set {
		writeErr(w, http.StatusBadRequest, "INVALID_FIELD", "the external ID field cannot be set in the body")
		return
	}
	if s.FailPatch != nil {
		if status, code, msg := s.FailPatch(sobject, value, fields); status != 0 {
			writeErr(w, status, code, msg)
			return
		}
	}
	// A lookup set through the related record's external ID
	// ({"Account__r": {"ERP_Customer_Number__c": "C1"}}) becomes the
	// lookup field (Account__c) holding that record's ID.
	for k, v := range fields {
		ref, ok := v.(map[string]any)
		if !ok || len(ref) != 1 {
			continue
		}
		target, lookupField := "Account", strings.TrimSuffix(k, "__r")+"__c"
		if !strings.HasSuffix(k, "__r") {
			target, lookupField = k, k+"Id"
		}
		for extField, extValue := range ref {
			rid, found := s.byExternal(target, extField, fmt.Sprint(extValue))
			if !found {
				writeErr(w, http.StatusBadRequest, "INVALID_FIELD", fmt.Sprintf("Foreign key external ID: %v not found for field %s in entity %s", extValue, extField, target))
				return
			}
			delete(fields, k)
			fields[lookupField] = rid
		}
	}
	id, exists := s.byExternal(sobject, field, value)
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if exists {
		rec := s.records[sobject][id]
		for k, v := range fields {
			rec[k] = v
		}
		rec["SystemModstamp"] = time.Now().UTC().Format("2006-01-02T15:04:05.000+0000")
		s.Patches++
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "success": true, "created": false, "errors": []any{}})
		return
	}
	s.upserted++
	id = fmt.Sprintf("001UP%013d", s.upserted)
	rec := map[string]any{"Id": id, field: value}
	for k, v := range fields {
		rec[k] = v
	}
	rec["SystemModstamp"] = time.Now().UTC().Format("2006-01-02T15:04:05.000+0000")
	if s.records[sobject] == nil {
		s.records[sobject] = map[string]map[string]any{}
	}
	s.records[sobject][id] = rec
	s.Patches++
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "success": true, "created": true, "errors": []any{}})
}

// Count returns how many records of an sObject exist.
func (s *Server) Count(sobject string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.records[sobject])
}

// SetReadOnly takes away the integration user's edit access to a field
// ("SObject.Field"), as an admin changing its field-level security would.
func (s *Server) SetReadOnly(field string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ReadOnly == nil {
		s.ReadOnly = map[string]bool{}
	}
	s.ReadOnly[field] = true
}

// describe lists the sObject's declared fields and those seen on its
// stored records.
func (s *Server) describe(w http.ResponseWriter, sobject string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	recs, ok := s.records[sobject]
	declared, known := s.Fields[sobject]
	if !ok && !known {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "The requested resource does not exist")
		return
	}
	names := map[string]bool{"Id": true, "SystemModstamp": true}
	for _, n := range declared {
		names[n] = true
	}
	for _, rec := range recs {
		for k := range rec {
			names[k] = true
		}
	}
	var fields []map[string]any
	for n := range names {
		upd := n != "Id" && n != "SystemModstamp" && !s.ReadOnly[sobject+"."+n]
		f := map[string]any{"name": n, "label": n, "type": "string", "length": 255, "nillable": n != "Id",
			"updateable": upd, "createable": upd, "defaultedOnCreate": false, "referenceTo": []string{}}
		switch {
		case n == "Id":
			f["type"], f["length"] = "id", 18
		case n == "SystemModstamp":
			f["type"], f["length"] = "datetime", 0
		case strings.HasSuffix(n, "Id") && len(n) > 2: // a lookup, such as AccountId
			f["type"], f["length"] = "reference", 18
			f["referenceTo"], f["relationshipName"] = []string{strings.TrimSuffix(n, "Id")}, strings.TrimSuffix(n, "Id")
		}
		if v, ok := s.Types[sobject+"."+n]; ok {
			f["type"] = v
		}
		fields = append(fields, f)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"name": sobject, "label": sobject, "fields": fields})
}
