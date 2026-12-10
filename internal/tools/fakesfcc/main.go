// Command fakesfcc runs the test fake of Salesforce Commerce Cloud's OCAPI
// Data API and Account Manager for local demos. Each "<email> <amount>" on
// stdin places an order for one M-1 at that price; each order's notes are
// printed when they change.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fduser123-coding/turgon/pkg/connector/rest/sfcctest"
)

func main() {
	addr := flag.String("listen", "127.0.0.1:9460", "address to listen on")
	flag.Parse()
	inst := sfcctest.Handler("api-client", "sfcc-demo", "RefArch")
	go func() { log.Fatal(http.ListenAndServe(*addr, inst)) }()
	fmt.Fprintf(os.Stderr, "fake Commerce Cloud at http://%s (client api-client / sfcc-demo, site RefArch)\n", *addr)
	var mu sync.Mutex
	seen := map[string]string{}
	go func() {
		for range time.Tick(time.Second) {
			mu.Lock()
			for no, last := range seen {
				if n := strings.Join(inst.Notes(no), " | "); n != last {
					fmt.Fprintf(os.Stderr, "order %s notes: %s\n", no, n)
					seen[no] = n
				}
			}
			mu.Unlock()
		}
	}()
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		f := strings.Fields(in.Text())
		price, err := 0.0, error(nil)
		if len(f) == 2 {
			price, err = strconv.ParseFloat(f[1], 64)
		}
		if len(f) != 2 || err != nil {
			fmt.Fprintln(os.Stderr, "usage: <email> <amount>")
			continue
		}
		no := inst.AddOrder(f[0], "EUR", sfcctest.Line{ProductID: "M-1", Qty: 1, Price: price})
		mu.Lock()
		seen[no] = ""
		mu.Unlock()
		fmt.Fprintf(os.Stderr, "order %s for %s: %.2f EUR\n", no, f[0], price)
	}
	select {}
}
