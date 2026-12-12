// Command faketse serves the fake TeamSystem Enterprise Web API for demos
// and load tests.
package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"

	"github.com/fduser123-coding/turgon/pkg/connector/rest/tsetest"
)

func main() {
	addr := flag.String("listen", "127.0.0.1:9410", "address")
	token := flag.String("token", "tse-token", "accepted API token")
	scope := flag.String("scope", "production", "accepted Authorization-Scope")
	company := flag.String("company", "1", "accepted company")
	flag.Parse()
	s := tsetest.New(*token, *scope, *company)
	defer s.Close()
	fmt.Fprintf(os.Stderr, "fake TeamSystem Enterprise on http://%s/api/v1\n", *addr)
	if err := http.ListenAndServe(*addr, s); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
