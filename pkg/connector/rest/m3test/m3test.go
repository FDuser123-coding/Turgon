// Package m3test is a fake Infor M3 for tests: the ION API's token
// endpoint (resource owner password grant) and the M3 REST API's MI
// transactions for customers (CRS610MI), as
// examples/connections/infor-m3.yaml expects them. Like M3, a refused
// transaction still answers 200, with results[0].errorMessage.
package m3test

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
)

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
}

// New starts a fake accepting one ION API client and service account.
func New(clientID, clientSecret, user, password string) *Server {
	s := &Server{clientID: clientID, clientSecret: clientSecret, user: user, pw: password,
		tokens: map[string]bool{}, customers: map[string]map[string]string{}, Calls: map[string]int{}}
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
	name := strings.TrimPrefix(tx, "CRS610MI/")
	switch tx {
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
