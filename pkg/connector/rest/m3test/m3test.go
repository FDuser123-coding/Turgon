// Package m3test is a fake Infor M3 for tests: the ION API's token
// endpoint (resource owner password grant) and the M3 REST API's MI
// transactions for customers (CRS610MI) and customer orders (OIS100MI's
// batch entry, EXPORTMI to find an order by its customer reference), as
// examples/connections/infor-m3.yaml expects them. Like M3, a refused
// transaction still answers 200, with results[0].errorMessage.
package m3test

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Order is a confirmed customer order.
type Order struct {
	ORNO, CUNO, CUOR, ORTP string
	Lines                  []map[string]string
	STAT                   string
}

// Items are the item numbers the fake knows.
var Items = map[string]bool{"A00001": true, "A00002": true, "BMSMN0001": true}

// Invoice is a customer invoice header (OINVOH).
type Invoice struct {
	IVNO, CUNO, IVDT, CUAM, CUCD string
	LMTS                         int64 // last changed, milliseconds
}

var invoiceQuery = regexp.MustCompile(`^UHIVNO, UHCUNO, UHIVDT, UHCUAM, UHCUCD, UHLMTS from OINVOH where UHCONO = 100 and UHLMTS > (\d+)$`)

var exportQuery = regexp.MustCompile(`^OAORNO from OOHEAD where OACONO = 100 and OACUOR = '((?:[^']|'')*)'$`)

// Tenant is the fake's tenant, in its URLs as in Infor CloudSuite's.
const Tenant = "ACME_PRD"

// Server is the fake.
type Server struct {
	srv                              *httptest.Server
	clientID, clientSecret, user, pw string

	mu        sync.Mutex
	tokens    map[string]bool
	customers map[string]map[string]string // CUNO -> fields
	Calls     map[string]int               // "CRS610MI/Add" -> count
	batches   map[string]*Order            // unconfirmed, by batch number
	orders    map[string]*Order            // confirmed, by order number
	next      int
	invoices  map[string]*Invoice
	lastLMTS  int64
	// FailLine makes AddBatchLine refuse this item.
	FailLine string
}

// PutInvoice posts or changes an invoice, stamping LMTS.
func (s *Server) PutInvoice(inv Invoice) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.invoices == nil {
		s.invoices = map[string]*Invoice{}
	}
	// An invoice given its change time keeps it: a batch stamps many
	// invoices with the same millisecond.
	if inv.LMTS == 0 {
		s.lastLMTS = max(s.lastLMTS+1, time.Now().UnixMilli())
		inv.LMTS = s.lastLMTS
	}
	s.invoices[inv.IVNO] = &inv
}

// Orders returns copies of the confirmed orders.
func (s *Server) Orders() []Order {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Order
	for _, o := range s.orders {
		out = append(out, *o)
	}
	return out
}

// Batches counts orders entered but never confirmed.
func (s *Server) Batches() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.batches)
}

// New starts a fake accepting one ION API client and service account.
func New(clientID, clientSecret, user, password string) *Server {
	s := &Server{clientID: clientID, clientSecret: clientSecret, user: user, pw: password,
		tokens: map[string]bool{}, customers: map[string]map[string]string{}, Calls: map[string]int{},
		batches: map[string]*Order{}, orders: map[string]*Order{}, next: 1}
	s.customers["C10001"] = map[string]string{"CUNO": "C10001", "CUNM": "Lovelace GmbH", "STAT": "20"}
	s.srv = httptest.NewServer(s)
	return s
}

func (s *Server) Close() { s.srv.Close() }

// TokenURL is the ION API's token endpoint (the .ionapi file's pu + ot).
func (s *Server) TokenURL() string { return s.srv.URL + "/" + Tenant + "/as/token.oauth2" }

// BaseURL is the M3 REST API's execute endpoint through the ION API.
func (s *Server) BaseURL() string { return s.srv.URL + "/" + Tenant + "/M3/m3api-rest/v2/execute" }

// Customer returns a copy of a customer's fields, or nil.
func (s *Server) Customer(cuno string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.customers[cuno]
	if c == nil {
		return nil
	}
	out := map[string]string{}
	for k, v := range c {
		out[k] = v
	}
	return out
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/"+Tenant+"/as/token.oauth2" {
		s.token(w, r)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")] {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_token"}`))
		return
	}
	prefix := "/" + Tenant + "/M3/m3api-rest/v2/execute/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}
	tx := strings.TrimPrefix(r.URL.Path, prefix)
	s.Calls[tx]++
	q := r.URL.Query()
	if q.Get("cono") != "100" {
		reply(w, "", nil, "Company "+q.Get("cono")+" does not exist", "CONO")
		return
	}
	cuno := q.Get("CUNO")
	name := tx[strings.IndexByte(tx, '/')+1:]
	switch tx {
	case "OIS100MI/AddBatchHead":
		switch {
		case s.customers[cuno] == nil:
			reply(w, name, nil, "Customer "+cuno+" does not exist", "CUNO")
		case q.Get("ORTP") == "":
			reply(w, name, nil, "Order type must be entered", "ORTP")
		default:
			id := fmt.Sprintf("B%07d", s.next)
			s.next++
			s.batches[id] = &Order{ORNO: id, CUNO: cuno, CUOR: q.Get("CUOR"), ORTP: q.Get("ORTP")}
			reply(w, name, []map[string]string{{"ORNO": id}}, "", "")
		}
	case "OIS100MI/AddBatchLine":
		b := s.batches[q.Get("ORNO")]
		qty, err := strconv.ParseFloat(q.Get("ORQA"), 64)
		switch {
		case b == nil:
			reply(w, name, nil, "Order number "+q.Get("ORNO")+" does not exist", "ORNO")
		case !Items[q.Get("ITNO")] || q.Get("ITNO") == s.FailLine:
			reply(w, name, nil, "Item number "+q.Get("ITNO")+" does not exist", "ITNO")
		case err != nil || qty <= 0:
			reply(w, name, nil, "Quantity "+q.Get("ORQA")+" is invalid", "ORQA")
		default:
			b.Lines = append(b.Lines, map[string]string{"ITNO": q.Get("ITNO"), "ORQA": q.Get("ORQA")})
			reply(w, name, []map[string]string{}, "", "")
		}
	case "OIS100MI/Confirm":
		b := s.batches[q.Get("ORNO")]
		if b == nil || len(b.Lines) == 0 {
			reply(w, name, nil, "Order "+q.Get("ORNO")+" has no lines to confirm", "ORNO")
			return
		}
		delete(s.batches, b.ORNO)
		b.ORNO = fmt.Sprintf("10%08d", s.next)
		s.next++
		b.STAT = "22"
		s.orders[b.ORNO] = b
		reply(w, name, []map[string]string{{"ORNO": b.ORNO, "STAT": b.STAT}}, "", "")
	case "OIS100MI/DltHead":
		o := s.orders[q.Get("ORNO")]
		switch {
		case o == nil:
			reply(w, name, nil, "Order number "+q.Get("ORNO")+" does not exist", "ORNO")
		case o.STAT >= "33":
			reply(w, name, nil, "Order "+o.ORNO+" is delivered and cannot be deleted", "ORNO")
		default:
			delete(s.orders, o.ORNO)
			reply(w, name, []map[string]string{}, "", "")
		}
	case "EXPORTMI/Select":
		if m := invoiceQuery.FindStringSubmatch(q.Get("QERY")); m != nil {
			after, _ := strconv.ParseInt(m[1], 10, 64)
			// EXPORTMI answers in no particular order, one string per
			// row, padded; maxrecs=0 means all.
			recs := []map[string]string{}
			for _, inv := range s.invoices {
				if inv.LMTS > after {
					recs = append(recs, map[string]string{"REPL": strings.Join([]string{inv.IVNO + "   ", inv.CUNO, inv.IVDT, inv.CUAM, inv.CUCD, strconv.FormatInt(inv.LMTS, 10)}, q.Get("SEPC"))})
				}
			}
			if n, _ := strconv.Atoi(q.Get("maxrecs")); n > 0 && n < len(recs) {
				recs = recs[:n]
			}
			reply(w, name, recs, "", "")
			return
		}
		m := exportQuery.FindStringSubmatch(q.Get("QERY"))
		if m == nil {
			reply(w, name, nil, "Query not supported by the fake: "+q.Get("QERY"), "QERY")
			return
		}
		recs := []map[string]string{}
		for _, o := range s.orders {
			if o.CUOR == strings.ReplaceAll(m[1], "''", "'") {
				recs = append(recs, map[string]string{"REPL": o.ORNO})
			}
		}
		reply(w, name, recs, "", "")
	case "CRS610MI/GetBasicData":
		c := s.customers[cuno]
		if c == nil {
			reply(w, name, nil, "Customer number "+cuno+" does not exist", "CUNO")
			return
		}
		reply(w, name, []map[string]string{c}, "", "")
	case "CRS610MI/Add":
		switch {
		case cuno == "" || q.Get("CUNM") == "":
			reply(w, name, nil, "Customer number and name must be entered", "CUNO")
		case s.customers[cuno] != nil:
			reply(w, name, nil, "Customer number "+cuno+" already exists", "CUNO")
		case q.Get("CUTM") == "":
			reply(w, name, nil, "Customer template must be entered", "CUTM")
		default:
			c := map[string]string{"STAT": "20"}
			for k, v := range q {
				if k != "cono" {
					c[k] = v[0]
				}
			}
			s.customers[cuno] = c
			reply(w, name, []map[string]string{}, "", "")
		}
	case "CRS610MI/ChgBasicData":
		c := s.customers[cuno]
		if c == nil {
			reply(w, name, nil, "Customer number "+cuno+" does not exist", "CUNO")
			return
		}
		for k, v := range q {
			if k != "cono" && k != "CUNO" {
				c[k] = v[0]
			}
		}
		reply(w, name, []map[string]string{}, "", "")
	default:
		reply(w, tx, nil, "Transaction "+tx+" does not exist", "")
	}
}

// reply answers as the M3 REST API v2 does: always 200, a refused
// transaction carrying errorMessage.
func reply(w http.ResponseWriter, tx string, records []map[string]string, errMsg, errField string) {
	res := map[string]any{"transaction": tx, "records": records}
	ok, failed := 1, 0
	if errMsg != "" {
		res["errorMessage"], res["errorType"], res["errorField"] = errMsg, "ServerReturnedNOK", errField
		res["records"] = []any{}
		ok, failed = 0, 1
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{res}, "wasTerminated": false,
		"nrOfSuccessfulTransactions": ok, "nrOfFailedTransactions": failed})
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	id, secret, basic := r.BasicAuth()
	_ = r.ParseForm()
	if !basic {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	w.Header().Set("Content-Type", "application/json")
	if r.PostForm.Get("grant_type") != "password" || id != s.clientID || secret != s.clientSecret ||
		r.PostForm.Get("username") != s.user || r.PostForm.Get("password") != s.pw {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Bad credentials"}`))
		return
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	tok := hex.EncodeToString(b)
	s.mu.Lock()
	s.tokens[tok] = true
	s.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": 7200})
}
