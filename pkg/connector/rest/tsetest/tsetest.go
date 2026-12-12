// Package tsetest is a fake TeamSystem Enterprise Web API for tests: journal
// entries, customers and posted sales invoices, as
// examples/connections/teamsystem-enterprise.yaml expects them.
// Every call needs the token, the Authorization-Scope header and the
// company parameter; an entry whose debits and credits differ is refused.
package tsetest

import (
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Invoice is a posted sales invoice.
type Invoice struct {
	Number       string `json:"number"`
	CustomerCode string `json:"customerCode"`
	Date         string `json:"date"`
	DueDate      string `json:"dueDate"`
	Total        string `json:"total"`
	Currency     string `json:"currency"`
	Status       string `json:"status"` // posted, paid
	ModifiedAt   string `json:"modifiedAt"`
}

// Customer is a customer master record.
type Customer struct {
	Code       string `json:"code"`
	Name       string `json:"name"`
	VATNumber  string `json:"vatNumber"`
	City       string `json:"city"`
	Blocked    bool   `json:"blocked"`
	ModifiedAt string `json:"modifiedAt"`
}

// Entry is a posted journal entry.
type Entry struct {
	ID                string           `json:"id"`
	Number            string           `json:"number"`
	ExternalReference string           `json:"externalReference"`
	PostingDate       string           `json:"postingDate"`
	Description       string           `json:"description"`
	Lines             []map[string]any `json:"lines"`
	Status            string           `json:"status"`
	ReversedBy        string           `json:"reversedBy,omitempty"`
}

// Server is the fake.
type Server struct {
	srv              *httptest.Server
	token, scope, co string

	mu        sync.Mutex
	entries   []*Entry
	posts     int
	customers map[string]*Customer
	invoices  map[string]*Invoice
	lastMod   time.Time
}

// stamp returns the next modifiedAt, each later than the last. The caller
// holds s.mu.
func (s *Server) stamp() string {
	t := time.Now().UTC().Truncate(time.Millisecond)
	if !t.After(s.lastMod) {
		t = s.lastMod.Add(time.Millisecond)
	}
	s.lastMod = t
	return t.Format("2006-01-02T15:04:05.000Z")
}

// PutInvoice posts or changes an invoice (paid, for instance).
func (s *Server) PutInvoice(inv Invoice) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.invoices == nil {
		s.invoices = map[string]*Invoice{}
	}
	inv.ModifiedAt = s.stamp()
	s.invoices[inv.Number] = &inv
}

// PutCustomer creates or changes a customer, stamping modifiedAt (each
// change later than the last, as the server's clock would).
func (s *Server) PutCustomer(c Customer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.customers == nil {
		s.customers = map[string]*Customer{}
	}
	c.ModifiedAt = s.stamp()
	s.customers[c.Code] = &c
}

// New starts a fake that accepts one token, scope and company.
func New(token, scope, company string) *Server {
	s := &Server{token: token, scope: scope, co: company}
	s.srv = httptest.NewServer(s)
	return s
}

// URL is the Web API's base, as baseURL.
func (s *Server) URL() string { return s.srv.URL + "/api/v1" }

func (s *Server) Close() { s.srv.Close() }

// Entries are the posted entries.
func (s *Server) Entries() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Entry, len(s.entries))
	for i, e := range s.entries {
		out[i] = *e
	}
	return out
}

// Posts counts create requests, refused ones too.
func (s *Server) Posts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.posts
}

func fail(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": msg}})
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+s.token {
		fail(w, http.StatusUnauthorized, "invalid or expired token")
		return
	}
	if r.Header.Get("Authorization-Scope") != s.scope {
		fail(w, http.StatusBadRequest, "header Authorization-Scope is mandatory and must name an environment")
		return
	}
	if r.URL.Query().Get("company") != s.co {
		fail(w, http.StatusBadRequest, "unknown company "+r.URL.Query().Get("company"))
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v1")
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case path == "/accounting/journal-entries" && r.Method == http.MethodGet:
		list := []*Entry{}
		if f := r.URL.Query().Get("$filter"); f != "" {
			ref := strings.TrimSuffix(strings.TrimPrefix(f, "externalReference eq '"), "'")
			for _, e := range s.entries {
				if e.ExternalReference == ref {
					list = append(list, e)
				}
			}
		} else if len(s.entries) > 0 {
			list = s.entries[:1]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"value": list})
	case path == "/accounting/journal-entries" && r.Method == http.MethodPost:
		s.posts++
		var e Entry
		if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
			fail(w, http.StatusBadRequest, "body: "+err.Error())
			return
		}
		if e.ExternalReference == "" || e.PostingDate == "" || len(e.Lines) == 0 {
			fail(w, http.StatusUnprocessableEntity, "externalReference, postingDate and lines are required")
			return
		}
		for _, old := range s.entries {
			if old.ExternalReference == e.ExternalReference && old.Status == "posted" {
				fail(w, http.StatusConflict, "an entry with externalReference "+e.ExternalReference+" is already posted")
				return
			}
		}
		debit, credit := new(big.Rat), new(big.Rat)
		for i, l := range e.Lines {
			for _, side := range []struct {
				name string
				sum  *big.Rat
			}{{"debit", debit}, {"credit", credit}} {
				v, ok := new(big.Rat).SetString(fmt.Sprint(l[side.name]))
				if !ok {
					fail(w, http.StatusUnprocessableEntity, fmt.Sprintf("line %d: %s %v is not an amount", i+1, side.name, l[side.name]))
					return
				}
				side.sum.Add(side.sum, v)
			}
			if acc, _ := l["account"].(string); acc == "" {
				fail(w, http.StatusUnprocessableEntity, fmt.Sprintf("line %d: account is required", i+1))
				return
			}
		}
		if debit.Cmp(credit) != 0 {
			fail(w, http.StatusUnprocessableEntity, fmt.Sprintf("the entry is not balanced: debits %s, credits %s", debit.FloatString(2), credit.FloatString(2)))
			return
		}
		e.ID = fmt.Sprintf("JE-%d", len(s.entries)+1)
		e.Number = fmt.Sprintf("2026/%06d", len(s.entries)+1)
		e.Status = "posted"
		s.entries = append(s.entries, &e)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(e)
	case strings.HasPrefix(path, "/accounting/journal-entries/"):
		id, action, _ := strings.Cut(strings.TrimPrefix(path, "/accounting/journal-entries/"), "/")
		var e *Entry
		for _, x := range s.entries {
			if x.ID == id {
				e = x
			}
		}
		if e == nil {
			fail(w, http.StatusNotFound, "no journal entry "+id)
			return
		}
		if action == "reverse" && r.Method == http.MethodPost {
			if e.Status != "reversed" {
				e.Status = "reversed"
				e.ReversedBy = fmt.Sprintf("JE-R-%s", e.ID)
			}
		}
		_ = json.NewEncoder(w).Encode(e)
	case path == "/sales/invoices" && r.Method == http.MethodGet:
		after, ok := modifiedAfter(w, r)
		if !ok {
			return
		}
		list := []*Invoice{}
		for _, inv := range s.invoices {
			if t, _ := time.Parse(time.RFC3339Nano, inv.ModifiedAt); t.After(after) {
				list = append(list, inv)
			}
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ModifiedAt < list[j].ModifiedAt })
		if top, err := strconv.Atoi(r.URL.Query().Get("$top")); err == nil && top < len(list) {
			list = list[:top]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"value": list})
	case path == "/sales/customers" && r.Method == http.MethodGet:
		// $filter=modifiedAt gt <time>, $orderby=modifiedAt asc, $top=N.
		var after time.Time
		if f := r.URL.Query().Get("$filter"); f != "" {
			v, ok := strings.CutPrefix(f, "modifiedAt gt ")
			t, err := time.Parse(time.RFC3339Nano, strings.Trim(v, "'"))
			if !ok || err != nil {
				fail(w, http.StatusBadRequest, "unsupported $filter "+f)
				return
			}
			after = t
		}
		list := []*Customer{}
		for _, c := range s.customers {
			if t, _ := time.Parse(time.RFC3339Nano, c.ModifiedAt); t.After(after) {
				list = append(list, c)
			}
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ModifiedAt < list[j].ModifiedAt })
		if top, err := strconv.Atoi(r.URL.Query().Get("$top")); err == nil && top < len(list) {
			list = list[:top]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"value": list})
	default:
		fail(w, http.StatusNotFound, "no such resource")
	}
}

// modifiedAfter reads $filter=modifiedAt gt <time>, answering 400 itself
// for anything else.
func modifiedAfter(w http.ResponseWriter, r *http.Request) (time.Time, bool) {
	f := r.URL.Query().Get("$filter")
	if f == "" {
		return time.Time{}, true
	}
	v, ok := strings.CutPrefix(f, "modifiedAt gt ")
	t, err := time.Parse(time.RFC3339Nano, strings.Trim(v, "'"))
	if !ok || err != nil {
		fail(w, http.StatusBadRequest, "unsupported $filter "+f)
		return time.Time{}, false
	}
	return t, true
}
