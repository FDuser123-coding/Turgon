// Package x3test is a fake Sage X3 for tests: the SData 2.0 REST API of a
// folder, with customers (BPCUSTOMER) and sales orders (SORDER), as
// examples/connections/sage-x3.yaml expects them, and sales invoices
// (SINVOICE) listed by their last update. Like X3 it takes basic
// authentication and answers refusals with $diagnoses.
package x3test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Folder is the fake's X3 folder (endpoint).
const Folder = "SEED"

// Server is the fake.
type Server struct {
	srv        *httptest.Server
	user, pass string

	mu        sync.Mutex
	customers map[string]map[string]any
	orders    map[string]map[string]any
	invoices  map[string]map[string]any
	lastMod   time.Time
	next      int
	Creates   int
}

// New starts a fake with two customers.
func New(user, pass string) *Server {
	s := &Server{user: user, pass: pass, next: 1, customers: map[string]map[string]any{}, orders: map[string]map[string]any{}, invoices: map[string]map[string]any{}}
	s.customers["C-100"] = map[string]any{"BPCNUM": "C-100", "BPCNAM": "Lovelace GmbH", "CUR": "EUR"}
	s.customers["C-200"] = map[string]any{"BPCNUM": "C-200", "BPCNAM": "Hopper Industries", "CUR": "EUR"}
	s.srv = httptest.NewServer(s)
	return s
}

func (s *Server) Close() { s.srv.Close() }

// URL is the folder's SData endpoint, as baseURL.
func (s *Server) URL() string { return s.srv.URL + "/sdata/x3/erp/" + Folder }

// Orders returns copies of the sales orders.
func (s *Server) Orders() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []map[string]any
	for _, o := range s.orders {
		c := map[string]any{}
		for k, v := range o {
			c[k] = v
		}
		out = append(out, c)
	}
	return out
}

// PutInvoice posts or changes a sales invoice, stamping UPDDATTIM.
func (s *Server) PutInvoice(num, customer, date string, amount float64, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := time.Now().UTC().Truncate(time.Second)
	if !t.After(s.lastMod) {
		t = s.lastMod.Add(time.Second)
	}
	s.lastMod = t
	s.invoices[num] = map[string]any{"NUM": num, "BPR": customer, "ACCDAT": date, "AMTATI": amount, "CUR": "EUR",
		"STA": status, "UPDDATTIM": t.Format(time.RFC3339)}
}

func diag(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"$diagnoses": []any{map[string]any{"$severity": "error", "$message": msg}}})
}

var keyed = regexp.MustCompile(`^(SORDER|BPCUSTOMER)\('((?:[^']|'')+)'\)$`)

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if u, p, ok := r.BasicAuth(); !ok || u != s.user || p != s.pass {
		w.Header().Set("WWW-Authenticate", `Basic realm="Sage X3"`)
		diag(w, http.StatusUnauthorized, "Authentication failed")
		return
	}
	res, ok := strings.CutPrefix(r.URL.Path, "/sdata/x3/erp/"+Folder+"/")
	if !ok {
		diag(w, http.StatusNotFound, "unknown endpoint")
		return
	}
	rep := r.URL.Query().Get("representation")
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case res == "SINVOICE" && r.Method == http.MethodGet && rep == "SINVOICE.$query":
		// where=UPDDATTIM gt @2026-12-10T10:00:00Z@, orderBy=UPDDATTIM, count=N
		var after time.Time
		if w0 := r.URL.Query().Get("where"); w0 != "" {
			v, ok := strings.CutPrefix(w0, "UPDDATTIM gt @")
			t, err := time.Parse(time.RFC3339, strings.TrimSuffix(v, "@"))
			if !ok || err != nil {
				diag(w, http.StatusBadRequest, "unsupported where "+w0)
				return
			}
			after = t
		}
		list := []map[string]any{}
		for _, inv := range s.invoices {
			if t, _ := time.Parse(time.RFC3339, inv["UPDDATTIM"].(string)); t.After(after) {
				list = append(list, inv)
			}
		}
		sort.Slice(list, func(i, j int) bool { return list[i]["UPDDATTIM"].(string) < list[j]["UPDDATTIM"].(string) })
		if n, err := strconv.Atoi(r.URL.Query().Get("count")); err == nil && n < len(list) {
			list = list[:n]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"$resources": list})
	case res == "SORDER" && r.Method == http.MethodGet && rep == "SORDER.$query":
		// where=CUSORDREF eq 'X'
		ref, _ := strings.CutPrefix(r.URL.Query().Get("where"), "CUSORDREF eq '")
		ref = strings.ReplaceAll(strings.TrimSuffix(ref, "'"), "''", "'")
		list := []any{}
		for _, o := range s.orders {
			if o["CUSORDREF"] == ref {
				list = append(list, o)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"$resources": list})
	case res == "SORDER" && r.Method == http.MethodPost && rep == "SORDER.$edit":
		s.Creates++
		var in map[string]any
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			diag(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		cust, _ := in["BPCORD"].(string)
		lines, _ := in["SORDERQ"].([]any)
		switch {
		case in["SALFCY"] == nil || in["SALFCY"] == "":
			diag(w, http.StatusBadRequest, "Sales site: mandatory field")
			return
		case s.customers[cust] == nil:
			diag(w, http.StatusBadRequest, fmt.Sprintf("Sold-to customer %s: record does not exist", cust))
			return
		case len(lines) == 0:
			diag(w, http.StatusBadRequest, "Lines: at least one line is required")
			return
		}
		total := 0.0
		for i, x := range lines {
			l, _ := x.(map[string]any)
			q, _ := l["QTY"].(float64)
			p, _ := l["GROPRI"].(float64)
			if l["ITMREF"] == nil || q <= 0 {
				diag(w, http.StatusBadRequest, fmt.Sprintf("Line %d: product and a positive quantity are required", i+1))
				return
			}
			total += q * p
		}
		id := fmt.Sprintf("SON%07d", s.next)
		s.next++
		o := map[string]any{"SOHNUM": id, "$url": s.URL() + "/SORDER('" + id + "')", "ORDINVATI": total}
		for k, v := range in {
			o[k] = v
		}
		s.orders[id] = o
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(o)
	case keyed.MatchString(res):
		m := keyed.FindStringSubmatch(res)
		key := strings.ReplaceAll(m[2], "''", "'")
		table := s.orders
		if m[1] == "BPCUSTOMER" {
			table = s.customers
		}
		rec := table[key]
		if rec == nil {
			diag(w, http.StatusNotFound, fmt.Sprintf("%s %s: record does not exist", m[1], key))
			return
		}
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(rec)
		case http.MethodDelete:
			if m[1] != "SORDER" {
				diag(w, http.StatusMethodNotAllowed, "not allowed")
				return
			}
			if rec["ORDSTA"] == 2 {
				diag(w, http.StatusBadRequest, "Order "+key+" is closed: it cannot be deleted")
				return
			}
			delete(s.orders, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			diag(w, http.StatusMethodNotAllowed, "not allowed")
		}
	default:
		diag(w, http.StatusNotFound, "unknown resource "+res)
	}
}
