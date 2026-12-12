// Command fakesf runs the test fake of the Salesforce API for local demos.
// It prints the credentials JSON a connection's secret should hold and
// accepts new won deals on stdin, one "<AccountId> <Amount>" per line.
// Each is also published as a change event on the fake Pub/Sub API
// (-pubsub-listen), for connections that subscribe to
// /data/OpportunityChangeEvent. "account <AccountId> <ERP number> <name>"
// creates an account, and "accounts <n>" creates n numbered ones, for
// loading cross-references with the Bulk API (turgon xref load).
// "amount <OpportunityId> <Amount>" changes a deal, as a salesperson
// correcting it would.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fduser123-coding/turgon/pkg/connector/salesforce/sftest"
)

func main() {
	pubsubAddr := flag.String("pubsub-listen", "127.0.0.1:7443", "address of the fake Pub/Sub API (plaintext gRPC)")
	flag.Parse()
	sf := sftest.New()
	defer sf.Close()
	sf.PubSubAddr = *pubsubAddr
	// The org's schema, described before any record exists.
	sf.Fields = map[string][]string{
		"Account":     {"Name", "BillingCity", "BillingCountry", "Industry", "ERP_Customer_Number__c"},
		"Opportunity": {"StageName", "AccountId", "Amount", "CloseDate", "CurrencyIsoCode", "ERP_Order_Number__c"},
		"Invoice__c":  {"Name", "ERP_Invoice_Number__c", "Account__c", "Invoice_Date__c", "Due_Date__c", "Amount__c", "CurrencyIsoCode", "Status__c"},
	}
	sf.Types = map[string]string{"Opportunity.Amount": "currency", "Opportunity.CloseDate": "date", "Opportunity.StageName": "picklist"}
	var mu sync.Mutex
	rejected := map[string]bool{}
	sf.FailPatch = func(sobject, id string, _ map[string]any) (int, string, string) {
		mu.Lock()
		defer mu.Unlock()
		if rejected[id] {
			return 400, "FIELD_CUSTOM_VALIDATION_EXCEPTION", "Closed opportunities cannot be changed"
		}
		return 0, "", ""
	}
	fmt.Fprintf(os.Stderr, "fake Salesforce at %s, Pub/Sub API at %s\n", sf.URL, sf.PubSub())
	fmt.Println(sf.Credentials())
	n := 0
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		f := strings.Fields(in.Text())
		if len(f) >= 4 && f[0] == "account" {
			sf.Put("Account", f[1], map[string]any{"ERP_Customer_Number__c": f[2], "Name": strings.Join(f[3:], " ")}, time.Now())
			fmt.Fprintf(os.Stderr, "account %s: ERP customer %s\n", f[1], f[2])
			continue
		}
		if len(f) == 3 && f[0] == "amount" {
			opp := sf.Get("Opportunity", f[1])
			if len(opp) == 0 {
				fmt.Fprintf(os.Stderr, "no opportunity %s\n", f[1])
				continue
			}
			amount, _ := strconv.ParseFloat(f[2], 64)
			opp["Amount"] = amount
			delete(opp, "Id")
			delete(opp, "SystemModstamp")
			sf.Put("Opportunity", f[1], opp, time.Now())
			fmt.Fprintf(os.Stderr, "deal %s changed: %.2f\n", f[1], amount)
			continue
		}
		if len(f) == 2 && f[0] == "reject" {
			mu.Lock()
			rejected[f[1]] = true
			mu.Unlock()
			fmt.Fprintf(os.Stderr, "updates to %s are rejected by a validation rule\n", f[1])
			continue
		}
		if (len(f) == 3 || len(f) == 4) && f[0] == "managed" {
			replay := "LATEST"
			if len(f) == 4 {
				replay = strings.ToUpper(f[3])
			}
			sf.CreateManaged(f[1], f[2], replay)
			fmt.Fprintf(os.Stderr, "managed subscription %s on %s (new subscribers start at %s)\n", f[1], f[2], replay)
			continue
		}
		if len(f) == 2 && f[0] == "committed" {
			m, ok := sf.Managed(f[1])
			fmt.Fprintf(os.Stderr, "managed subscription %s: found %v, %d commits, committed %x\n", f[1], ok, m.Commits, m.Committed)
			continue
		}
		if len(f) == 2 && f[0] == "readonly" {
			sf.SetReadOnly(f[1])
			fmt.Fprintf(os.Stderr, "%s is read-only for the integration user\n", f[1])
			continue
		}
		if len(f) == 2 && f[0] == "accounts" {
			count, _ := strconv.Atoi(f[1])
			for i := 1; i <= count; i++ {
				sf.Put("Account", fmt.Sprintf("001%012dBBB", i), map[string]any{
					"ERP_Customer_Number__c": fmt.Sprintf("K-%07d", i), "Name": fmt.Sprintf("Customer %d GmbH", i)}, time.Now())
			}
			fmt.Fprintf(os.Stderr, "%d accounts created\n", count)
			continue
		}
		if len(f) != 2 {
			fmt.Fprintln(os.Stderr, "usage: <AccountId> <Amount> | amount <OpportunityId> <Amount> | account <AccountId> <ERP number> <name> | accounts <n> | reject <RecordId> | readonly <SObject.Field> | managed <Name> <topic> [EARLIEST] | committed <Name>")
			continue
		}
		amount, _ := strconv.ParseFloat(f[1], 64)
		n++
		id := fmt.Sprintf("006%012dAAA", n)
		sf.Put("Opportunity", id, map[string]any{
			"StageName": "Closed Won", "AccountId": f[0], "Amount": amount,
			"CloseDate": time.Now().Format("2006-01-02"), "CurrencyIsoCode": "EUR",
			"OpportunityLineItems": map[string]any{"totalSize": 1, "done": true, "records": []any{
				map[string]any{"Quantity": 1, "Product2": map[string]any{"ProductCode": "M-1"}},
			}},
		}, time.Now())
		sf.PublishChange(sftest.Change{Type: "UPDATE", RecordIDs: []string{id}, Fields: map[string]any{"StageName": "Closed Won"}})
		fmt.Fprintf(os.Stderr, "won deal %s for %s: %.2f\n", id, f[0], amount)
	}
	for {
		opp := sf.Get("Opportunity", "006000000000001AAA")
		fmt.Fprintf(os.Stderr, "stdin closed; opportunity 1 ERP number: %v\n", opp["ERP_Order_Number__c"])
		time.Sleep(time.Hour)
	}
}
