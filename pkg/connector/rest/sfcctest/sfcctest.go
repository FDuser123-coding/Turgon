// Package sfcctest is a fake Salesforce Commerce Cloud (B2C Commerce)
// instance for tests and demos: Account Manager's client credentials grant
// (POST /dwsso/oauth2/access_token, Basic client auth) and the OCAPI Data
// API's orders (/s/-/dw/data/v24_5/sites/{site}/...). Like OCAPI it
// searches orders with order_search (a range_filter on creation_date,
// exclusive, sorted ascending, count), answers hits of {"data": order},
// adds a note to an order (POST …/orders/{no}/notes, answering the note),
// deletes one (DELETE …/notes/{id}), and reports errors as
// {"fault": {"type", "message"}}.
package sfcctest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Data is the Data API's base path for a site, without the site.
const Data = "/s/-/dw/data/v24_5"

// Instance is a fake B2C Commerce instance with one site.
type Instance struct {
	ClientID, ClientSecret, Site string
	srv                          *httptest.Server
	mu                           sync.Mutex
	tokens                       map[string]bool
	next, notes                  int
	orders                       map[string]map[string]any
	now                          func() time.Time
	// Tokens counts the access tokens issued.
	Tokens int
}

// New starts a fake instance for an API client and a site.
func New(clientID, clientSecret, site string) *Instance {
	i := &Instance{ClientID: clientID, ClientSecret: clientSecret, Site: site, tokens: map[string]bool{}, next: 1, orders: map[string]map[string]any{}, now: time.Now}
	i.srv = httptest.NewServer(i)
	return i
}

// Handler is a fake instance not yet listening, for a server of your own.
func Handler(clientID, clientSecret, site string) *Instance {
	return &Instance{ClientID: clientID, ClientSecret: clientSecret, Site: site, tokens: map[string]bool{}, next: 1, orders: map[string]map[string]any{}, now: time.Now}
}

// URL is the server's base URL.
func (i *Instance) URL() string { return i.srv.URL }

// Close stops the server.
func (i *Instance) Close() { i.srv.Close() }

// Line is an order's product item.
type Line struct {
	ProductID string
	Qty       float64
	Price     float64
}

// AddOrder places an order, as a shopper checking out would, and returns
// its order_no.
func (i *Instance) AddOrder(email, currency string, lines ...Line) string {
	i.mu.Lock()
	defer i.mu.Unlock()
	no := fmt.Sprintf("%08d", i.next)
	i.next++
	var items []any
	sub := 0.0
	for _, l := range lines {
		items = append(items, map[string]any{"product_id": l.ProductID, "quantity": l.Qty, "base_price": l.Price, "price": l.Qty * l.Price})
		sub += l.Qty * l.Price
	}
	// Milliseconds apart, as the instance stamps them.
	at := i.now().UTC().Add(time.Duration(i.next) * time.Millisecond)
	i.orders[no] = map[string]any{
		"_type": "order", "order_no": no, "creation_date": at.Format("2006-01-02T15:04:05.000Z"), "currency": currency,
		"customer_info": map[string]any{"email": email}, "product_items": items, "product_sub_total": sub, "order_total": sub,
		"status": "new", "notes": []any{},
	}
	return no
}

// Notes returns an order's note texts, oldest first.
func (i *Instance) Notes(no string) []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	var out []string
	if o := i.orders[no]; o != nil {
		for _, n := range o["notes"].([]any) {
			out = append(out, n.(map[string]any)["text"].(string))
		}
	}
	return out
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fault(w http.ResponseWriter, status int, typ, msg string) {
	reply(w, status, map[string]any{"_v": "24.5", "fault": map[string]any{"type": typ, "message": msg}})
}

var (
	notesPath = regexp.MustCompile(`^/orders/([^/]+)/notes$`)
	notePath  = regexp.MustCompile(`^/orders/([^/]+)/notes/([^/]+)$`)
)

func (i *Instance) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if r.URL.Path == "/dwsso/oauth2/access_token" && r.Method == http.MethodPost {
		id, secret, ok := r.BasicAuth()
		if !ok || id != i.ClientID || secret != i.ClientSecret || r.FormValue("grant_type") != "client_credentials" {
			reply(w, http.StatusUnauthorized, map[string]any{"error": "invalid_client"})
			return
		}
		i.Tokens++
		tok := fmt.Sprintf("am-%d", i.Tokens)
		i.tokens[tok] = true
		reply(w, http.StatusOK, map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": 1799})
		return
	}
	base := Data + "/sites/" + i.Site
	if !strings.HasPrefix(r.URL.Path, base) {
		fault(w, http.StatusNotFound, "SiteNotFoundException", "No site with ID found.")
		return
	}
	if !i.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")] {
		fault(w, http.StatusUnauthorized, "InvalidAccessTokenException", "The request is unauthorized, the access token is invalid.")
		return
	}
	p := strings.TrimPrefix(r.URL.Path, base)
	switch {
	case p == "" && r.Method == http.MethodGet:
		reply(w, http.StatusOK, map[string]any{"_type": "site", "id": i.Site})
	case p == "/order_search" && r.Method == http.MethodPost:
		i.search(w, r)
	case notesPath.MatchString(p) && r.Method == http.MethodPost:
		no := notesPath.FindStringSubmatch(p)[1]
		o := i.orders[no]
		if o == nil {
			fault(w, http.StatusNotFound, "OrderNotFoundException", "No order with number '"+no+"' was found.")
			return
		}
		var in struct{ Subject, Text string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Text == "" {
			fault(w, http.StatusBadRequest, "MissingElementException", "The 'text' element is required.")
			return
		}
		i.notes++
		n := map[string]any{"_type": "note", "id": fmt.Sprintf("note%04d", i.notes), "subject": in.Subject, "text": in.Text,
			"created_by": i.ClientID, "creation_date": i.now().UTC().Format(time.RFC3339)}
		o["notes"] = append(o["notes"].([]any), n)
		reply(w, http.StatusOK, n)
	case notePath.MatchString(p) && r.Method == http.MethodDelete:
		m := notePath.FindStringSubmatch(p)
		o := i.orders[m[1]]
		if o == nil {
			fault(w, http.StatusNotFound, "OrderNotFoundException", "No order with number '"+m[1]+"' was found.")
			return
		}
		var keep []any
		for _, n := range o["notes"].([]any) {
			if n.(map[string]any)["id"] != m[2] {
				keep = append(keep, n)
			}
		}
		if len(keep) == len(o["notes"].([]any)) {
			fault(w, http.StatusNotFound, "OrderNoteNotFoundException", "No note with ID '"+m[2]+"' was found.")
			return
		}
		if keep == nil {
			keep = []any{}
		}
		o["notes"] = keep
		w.WriteHeader(http.StatusNoContent)
	default:
		fault(w, http.StatusNotFound, "ResourcePathNotFoundException", "Unknown resource path.")
	}
}

// search answers a filtered_query with a range_filter on creation_date
// (exclusive from), sorted by creation_date ascending, at most count hits.
func (i *Instance) search(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Query struct {
			Filtered struct {
				Filter struct {
					Range *struct {
						Field string `json:"field"`
						From  string `json:"from"`
					} `json:"range_filter"`
				} `json:"filter"`
			} `json:"filtered_query"`
		} `json:"query"`
		Count int `json:"count"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Count <= 0 || in.Count > 200 {
		fault(w, http.StatusBadRequest, "InvalidSearchQueryException", "count must be 1 to 200.")
		return
	}
	from := time.Time{}
	if rf := in.Query.Filtered.Filter.Range; rf != nil {
		t, err := time.Parse(time.RFC3339Nano, rf.From)
		if rf.Field != "creation_date" || err != nil {
			fault(w, http.StatusBadRequest, "InvalidSearchQueryException", "The fake filters creation_date from an ISO time only.")
			return
		}
		from = t
	}
	var hits []map[string]any
	for _, o := range i.orders {
		t, _ := time.Parse(time.RFC3339Nano, o["creation_date"].(string))
		if t.After(from) {
			hits = append(hits, o)
		}
	}
	sort.Slice(hits, func(a, b int) bool { return hits[a]["creation_date"].(string) < hits[b]["creation_date"].(string) })
	total := len(hits)
	if len(hits) > in.Count {
		hits = hits[:in.Count]
	}
	out := make([]any, len(hits))
	for k, o := range hits {
		out[k] = map[string]any{"_type": "order_search_hit", "data": o}
	}
	reply(w, http.StatusOK, map[string]any{"_type": "order_search_result", "count": len(out), "hits": out, "total": total})
}
