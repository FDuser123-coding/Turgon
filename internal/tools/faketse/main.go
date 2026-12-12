// Command faketse serves the fake TeamSystem Enterprise Web API for demos
// and load tests. On standard input, "customer <code> <city> <name...>"
// creates or changes a customer, and "invoice <number> <customer> <total>
// [paid]" posts (or pays) a sales invoice.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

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
			if (len(f) == 4 || len(f) == 5) && f[0] == "invoice" {
				status := "posted"
				if len(f) == 5 {
					status = f[4]
				}
				s.PutInvoice(tsetest.Invoice{Number: f[1], CustomerCode: f[2], Total: f[3], Currency: "EUR", Status: status,
					Date: time.Now().Format("2006-01-02"), DueDate: time.Now().AddDate(0, 0, 30).Format("2006-01-02")})
				fmt.Fprintf(os.Stderr, "invoice %s %s\n", f[1], status)
				continue
			}
			fmt.Fprintln(os.Stderr, "usage: customer <code> <city> <name...> | invoice <number> <customer> <total> [paid]")
		}
	}()
	if err := http.ListenAndServe(*addr, s); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
