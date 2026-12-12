// Command fakem3 serves the fake Infor M3 (ION API token endpoint and MI
// transactions) for demos, and prints each customer order confirmed or
// deleted. Its tenant is m3test.Tenant; customer C10001 exists.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"time"

	"github.com/fduser123-coding/turgon/pkg/connector/rest/m3test"
)

func main() {
	addr := flag.String("listen", "127.0.0.1:9420", "address")
	flag.Parse()
	m3 := m3test.New("ci", "cs", "saak", "sask")
	defer m3.Close()
	// Serve the fake on a fixed address.
	target, _ := url.Parse(m3.TokenURL())
	target.Path = ""
	go func() { log.Fatal(http.ListenAndServe(*addr, httputil.NewSingleHostReverseProxy(target))) }()
	fmt.Fprintf(os.Stderr, "fake Infor M3: base http://%s/%s/M3/m3api-rest/v2/execute, token http://%s/%s/as/token.oauth2\n", *addr, m3test.Tenant, *addr, m3test.Tenant)
	fmt.Fprintln(os.Stderr, `secret: {"clientId": "ci", "clientSecret": "cs", "username": "saak", "password": "sask"}`)
	seen := map[string]bool{}
	for range time.Tick(500 * time.Millisecond) {
		now := map[string]bool{}
		for _, o := range m3.Orders() {
			now[o.ORNO] = true
			if !seen[o.ORNO] {
				fmt.Fprintf(os.Stderr, "customer order %s confirmed: customer %s, reference %s, %d lines %v\n", o.ORNO, o.CUNO, o.CUOR, len(o.Lines), o.Lines)
			}
		}
		for id := range seen {
			if !now[id] {
				fmt.Fprintf(os.Stderr, "customer order %s deleted\n", id)
			}
		}
		seen = now
	}
}
