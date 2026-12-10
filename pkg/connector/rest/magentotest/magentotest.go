// Package magentotest is a fake Magento 2 / Adobe Commerce REST API
// (/rest/V1) for tests and demos: orders and their status history. Like
// Magento it takes an integration's access token as a bearer token, lists
// orders with searchCriteria (one filter on entity_id gt, sorted by
// entity_id, pageSize), reads an order by ID, adds a comment to an order's
// status history (POST /orders/{id}/comments, answering true), and reports
// errors as {"message"}.
package magentotest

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

// Store is a fake Magento store.
type Store struct {
	Token string
	srv   *httptest.Server
	mu    sync.Mutex
	next  int
	// orders by entity_id
	orders map[int]map[string]any
	now    func() time.Time
}

// New starts a fake store that takes this access token.
func New(token string) *Store {
	s := &Store{Token: token, next: 1, orders: map[int]map[string]any{}, now: time.Now}
	s.srv = httptest.NewServer(s)
	return s
}

// Handler is a fake store not yet listening, for a server of your own.
func Handler(token string) *Store {
	return &Store{Token: token, next: 1, orders: map[int]map[string]any{}, now: time.Now}
}

// URL is the REST base, …/rest/V1.
func (s *Store) URL() string { return s.srv.URL + "/rest/V1" }

// Close stops the server.
func (s *Store) Close() { s.srv.Close() }

// AddOrder places an order, as a customer checking out would: email,
// currency, and lines of sku, quantity and price. It returns its entity_id.
func (s *Store) AddOrder(email, currency string, lines ...Line) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.next
	s.next++
	var items []any
	sub := 0.0
	for _, l := range lines {
		items = append(items, map[string]any{"sku": l.SKU, "qty_ordered": l.Qty, "price": l.Price, "row_total": l.Qty * l.Price})
		sub += l.Qty * l.Price
	}
	s.orders[id] = map[string]any{
		"entity_id": id, "increment_id": fmt.Sprintf("%09d", id), "customer_email": email, "state": "new", "status": "pending",
		"created_at": s.now().UTC().Format("2006-01-02 15:04:05"), "order_currency_code": currency,
		"subtotal": sub, "grand_total": sub, "items": items, "status_histories": []any{},
	}
	return id
}

// Line is one order line.
type Line struct {
	SKU   string
	Qty   float64
	Price float64
}

// Comments returns an order's status history comments, newest first.
func (s *Store) Comments(id int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.orders[id]
	if o == nil {
		return nil
	}
	var out []string
	for _, h := range o["status_histories"].([]any) {
		out = append(out, h.(map[string]any)["comment"].(string))
	}
	return out
}

var (
	orderPath   = regexp.MustCompile(`^/rest/V1/orders/(\d+)$`)
	commentPath = regexp.MustCompile(`^/rest/V1/orders/(\d+)/comments$`)
)

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	reply(w, status, map[string]any{"message": msg})
}

func (s *Store) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+s.Token {
		fail(w, http.StatusUnauthorized, `The consumer isn't authorized to access %resources.`)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch p := r.URL.Path; {
	case p == "/rest/V1/store/storeConfigs" && r.Method == http.MethodGet:
		reply(w, http.StatusOK, []any{map[string]any{"id": 1, "code": "default", "base_currency_code": "EUR"}})
	case p == "/rest/V1/orders" && r.Method == http.MethodGet:
		s.list(w, r)
	case orderPath.MatchString(p) && r.Method == http.MethodGet:
		id, _ := strconv.Atoi(orderPath.FindStringSubmatch(p)[1])
		o := s.orders[id]
		if o == nil {
			fail(w, http.StatusNotFound, "The entity that was requested doesn't exist. Verify the entity and try again.")
			return
		}
		reply(w, http.StatusOK, o)
	case commentPath.MatchString(p) && r.Method == http.MethodPost:
		id, _ := strconv.Atoi(commentPath.FindStringSubmatch(p)[1])
		o := s.orders[id]
		if o == nil {
			fail(w, http.StatusNotFound, "The entity that was requested doesn't exist. Verify the entity and try again.")
			return
		}
		var in struct {
			StatusHistory struct {
				Comment string `json:"comment"`
			} `json:"statusHistory"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || strings.TrimSpace(in.StatusHistory.Comment) == "" {
			fail(w, http.StatusBadRequest, `"statusHistory.comment" is required. Enter and try again.`)
			return
		}
		h := map[string]any{"comment": in.StatusHistory.Comment, "created_at": s.now().UTC().Format("2006-01-02 15:04:05"), "is_customer_notified": 0}
		o["status_histories"] = append([]any{h}, o["status_histories"].([]any)...)
		reply(w, http.StatusOK, true)
	default:
		fail(w, http.StatusNotFound, "Request does not match any route.")
	}
}

// list answers searchCriteria with at most one filter, entity_id gt <n>,
// sorted by entity_id, pageSize at most 300.
func (s *Store) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after := 0
	if f := q.Get("searchCriteria[filterGroups][0][filters][0][field]"); f != "" {
		if f != "entity_id" || q.Get("searchCriteria[filterGroups][0][filters][0][conditionType]") != "gt" {
			fail(w, http.StatusBadRequest, "The fake supports only entity_id gt filters.")
			return
		}
		after, _ = strconv.Atoi(q.Get("searchCriteria[filterGroups][0][filters][0][value]"))
	}
	size, err := strconv.Atoi(q.Get("searchCriteria[pageSize]"))
	if err != nil || size <= 0 || size > 300 {
		fail(w, http.StatusBadRequest, "searchCriteria[pageSize] must be 1 to 300.")
		return
	}
	var ids []int
	for id := range s.orders {
		if id > after {
			ids = append(ids, id)
		}
	}
	sort.Ints(ids)
	total := len(ids)
	if len(ids) > size {
		ids = ids[:size]
	}
	items := make([]any, len(ids))
	for i, id := range ids {
		items[i] = s.orders[id]
	}
	reply(w, http.StatusOK, map[string]any{"items": items, "total_count": total, "search_criteria": map[string]any{"page_size": size}})
}
