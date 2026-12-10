// Package navtest is a fake Microsoft Dynamics NAV 2018 (on-premises) OData
// V4 web service endpoint for tests and demos: the SalesOrder page (42)
// with its SalesOrderSalesLines part, and the Customer page (21), both
// published as web services for one company. Like NAV it takes Basic
// authentication with a user's name and web service access key, filters
// SalesOrder by External_Document_No eq '<x>', creates an order and its
// lines in one POST (deep insert, 201 and the order with its No), deletes
// one by its key (Document_Type='Order',No='<no>') with If-Match, and
// reports errors as {"error": {"code", "message"}}.
package navtest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
)

// Base is the service's path for the company CRONUS.
const Base = "/DynamicsNAV110/ODataV4/Company('CRONUS')"

// Server is a fake NAV service tier.
type Server struct {
	User, Key string
	srv       *httptest.Server
	mu        sync.Mutex
	next      int
	orders    map[string]map[string]any
	// Requests counts requests by method and page, for tests.
	Requests map[string]int
}

// Customers the CRONUS company starts with, and items with their prices.
var (
	Customers = map[string]string{"10000": "The Cannon Group PLC", "20000": "Selangorian Ltd."}
	Items     = map[string]float64{"1000": 100.00, "1100": 235.00}
)

// New starts a fake service tier for a user and web service access key.
func New(user, key string) *Server {
	s := Handler(user, key)
	s.srv = httptest.NewServer(s)
	return s
}

// Handler is a fake service tier not yet listening.
func Handler(user, key string) *Server {
	return &Server{User: user, Key: key, next: 101001, orders: map[string]map[string]any{}, Requests: map[string]int{}}
}

// URL is the company's OData V4 base.
func (s *Server) URL() string { return s.srv.URL + Base }

// Close stops the server.
func (s *Server) Close() { s.srv.Close() }

// Order returns a copy of an order by its No, or nil.
func (s *Server) Order(no string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.orders[no]
	if o == nil {
		return nil
	}
	b, _ := json.Marshal(o)
	var c map[string]any
	_ = json.Unmarshal(b, &c)
	return c
}

// Orders counts the orders.
func (s *Server) Orders() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.orders)
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; odata.metadata=minimal")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, code, msg string) {
	reply(w, status, map[string]any{"error": map[string]any{"code": code, "message": msg}})
}

var (
	orderKey = regexp.MustCompile(`^/SalesOrder\(Document_Type='Order',No='([^']+)'\)$`)
	custKey  = regexp.MustCompile(`^/Customer\('([^']+)'\)$`)
	extEq    = regexp.MustCompile(`^External_Document_No eq '((?:[^']|'')*)'$`)
)

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if u, k, ok := r.BasicAuth(); !ok || u != s.User || k != s.Key {
		w.Header().Set("WWW-Authenticate", `Basic realm=""`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	path, err := url.PathUnescape(r.URL.EscapedPath())
	if err != nil || !strings.HasPrefix(path, Base) {
		fail(w, http.StatusNotFound, "BadRequest_NotFound", "The request URI is not valid.")
		return
	}
	p := strings.TrimPrefix(path, Base)
	s.mu.Lock()
	defer s.mu.Unlock()
	page := strings.SplitN(strings.TrimPrefix(p, "/"), "(", 2)[0]
	s.Requests[r.Method+" "+page]++
	switch {
	case p == "" || p == "/":
		reply(w, http.StatusOK, map[string]any{"value": []any{map[string]any{"name": "SalesOrder", "kind": "EntitySet", "url": "SalesOrder"}, map[string]any{"name": "Customer", "kind": "EntitySet", "url": "Customer"}}})
	case custKey.MatchString(p) && r.Method == http.MethodGet:
		no := custKey.FindStringSubmatch(p)[1]
		name, ok := Customers[no]
		if !ok {
			fail(w, http.StatusNotFound, "Internal_RecordNotFound", fmt.Sprintf("The Customer does not exist. Identification fields and values: No.='%s'", no))
			return
		}
		reply(w, http.StatusOK, map[string]any{"No": no, "Name": name, "Blocked": " "})
	case p == "/SalesOrder" && r.Method == http.MethodGet:
		var out []any
		if f := r.URL.Query().Get("$filter"); f != "" {
			m := extEq.FindStringSubmatch(f)
			if m == nil {
				fail(w, http.StatusBadRequest, "BadRequest", "The fake filters on External_Document_No eq only.")
				return
			}
			want := strings.ReplaceAll(m[1], "''", "'")
			for _, o := range s.orders {
				if o["External_Document_No"] == want {
					out = append(out, o)
				}
			}
		} else {
			for _, o := range s.orders {
				out = append(out, o)
			}
		}
		if out == nil {
			out = []any{}
		}
		reply(w, http.StatusOK, map[string]any{"value": out})
	case p == "/SalesOrder" && r.Method == http.MethodPost:
		s.create(w, r)
	case orderKey.MatchString(p) && r.Method == http.MethodDelete:
		no := orderKey.FindStringSubmatch(p)[1]
		if r.Header.Get("If-Match") == "" {
			fail(w, http.StatusBadRequest, "BadRequest", "A precondition is required: send If-Match.")
			return
		}
		if s.orders[no] == nil {
			fail(w, http.StatusNotFound, "Internal_RecordNotFound", fmt.Sprintf("The Sales Header does not exist. Identification fields and values: Document Type='Order',No.='%s'", no))
			return
		}
		delete(s.orders, no)
		w.WriteHeader(http.StatusNoContent)
	default:
		fail(w, http.StatusNotFound, "BadRequest_NotFound", "The request URI is not valid.")
	}
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		fail(w, http.StatusBadRequest, "BadRequest", "Invalid JSON.")
		return
	}
	cust, _ := in["Sell_to_Customer_No"].(string)
	if _, ok := Customers[cust]; !ok {
		fail(w, http.StatusBadRequest, "Internal_RecordNotFound", fmt.Sprintf("The Customer does not exist. Identification fields and values: No.='%s'", cust))
		return
	}
	lines, _ := in["SalesOrderSalesLines"].([]any)
	if len(lines) == 0 {
		fail(w, http.StatusBadRequest, "Application_DialogException", "There is nothing to release for the document of type Order.")
		return
	}
	no := fmt.Sprintf("S-ORD%d", s.next)
	s.next++
	amount := 0.0
	var out []any
	for i, l := range lines {
		line, _ := l.(map[string]any)
		item, _ := line["No"].(string)
		price, ok := Items[item]
		if !ok {
			fail(w, http.StatusBadRequest, "Internal_RecordNotFound", fmt.Sprintf("The Item does not exist. Identification fields and values: No.='%s'", item))
			return
		}
		qty, _ := line["Quantity"].(float64)
		if p, ok := line["Unit_Price"].(float64); ok {
			price = p
		}
		amount += qty * price
		out = append(out, map[string]any{"Document_No": no, "Line_No": (i + 1) * 10000, "Type": "Item", "No": item, "Quantity": qty, "Unit_Price": price, "Line_Amount": qty * price})
	}
	o := map[string]any{"@odata.etag": fmt.Sprintf(`W/"JzQ0OzE%dOzAnOw=="`, s.next), "Document_Type": "Order", "No": no,
		"Sell_to_Customer_No": cust, "Sell_to_Customer_Name": Customers[cust], "Order_Date": in["Order_Date"],
		"External_Document_No": in["External_Document_No"], "Status": "Open", "Amount": amount, "SalesOrderSalesLines": out}
	s.orders[no] = o
	reply(w, http.StatusCreated, o)
}
