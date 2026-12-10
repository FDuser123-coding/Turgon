// Command fakemagento runs the test fake of Magento 2's REST API for local
// demos. Each "<email> <amount>" on stdin places an order for one M-1 at
// that price; each comment added to an order's history is printed.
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

	"github.com/fduser123-coding/turgon/pkg/connector/rest/magentotest"
)

func main() {
	addr := flag.String("listen", "127.0.0.1:9450", "address to listen on")
	token := flag.String("token", "magento-demo", "integration access token the store accepts")
	flag.Parse()
	store := magentotest.Handler(*token)
	go func() { log.Fatal(http.ListenAndServe(*addr, store)) }()
	fmt.Fprintf(os.Stderr, "fake Magento at http://%s/rest/V1 (bearer %s)\n", *addr, *token)
	var mu sync.Mutex
	seen := map[int]int{}
	go func() {
		for range time.Tick(time.Second) {
			mu.Lock()
			for id, n := range seen {
				if c := store.Comments(id); len(c) > n {
					for _, s := range c[:len(c)-n] {
						fmt.Fprintf(os.Stderr, "order %d comment: %s\n", id, s)
					}
					seen[id] = len(c)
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
		id := store.AddOrder(f[0], "EUR", magentotest.Line{SKU: "M-1", Qty: 1, Price: price})
		mu.Lock()
		seen[id] = 0
		mu.Unlock()
		fmt.Fprintf(os.Stderr, "order %d for %s: %.2f EUR\n", id, f[0], price)
	}
	select {}
}
