// Command faketse serves the fake TeamSystem Enterprise Web API for demos
// and load tests. On standard input, "customer <code> <city> <name...>"
// creates or changes a customer.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"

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
	go func() {
		in := bufio.NewScanner(os.Stdin)
		for in.Scan() {
			f := strings.Fields(in.Text())
			if len(f) >= 4 && f[0] == "customer" {
				s.PutCustomer(tsetest.Customer{Code: f[1], City: f[2], Name: strings.Join(f[3:], " ")})
				fmt.Fprintf(os.Stderr, "customer %s saved\n", f[1])
				continue
			}
			fmt.Fprintln(os.Stderr, "usage: customer <code> <city> <name...>")
		}
	}()
	if err := http.ListenAndServe(*addr, s); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
