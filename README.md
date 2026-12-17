# Turgon

Turgon is a universal connector for legacy systems and best-of-breed integrations: a neutral,
customer-side integrator that connects legacy cores, custom software, SaaS, data platforms and AI
agents from inside the customer's own environment, on open standards.

This repository starts with the declarative core that the architecture (v0.2) says Turgon builds
itself: the object model, the verifier, the integration compiler, and the trust primitives for
governed write-back. Everything else in the stack (Temporal, Kafka, Camel, OPA, OpenBao, Flux...)
is adopted open source that these pieces configure.

## Quick start

```sh
make test                                                  # go test -race ./...
go run ./cmd/turgon validate examples                      # schema-check every spec
go run ./cmd/turgon verify  -c examples salesforce-won-deals-to-sap-orders
go run ./cmd/turgon verify  -c examples eu-distributor-core
go run ./cmd/turgon compile -c examples eu-distributor-core -o runtime-spec.json
go run ./cmd/turgon audit verify path/to/audit.jsonl
```

`verify` reports every finding and the one-click level reached (L0 certified, L1 assisted,
L2 guided, L3 engineered). `compile` refuses anything that isn't deployable and otherwise
emits a reproducible runtime spec whose `sha256` digest changes only when its inputs do.

## Run the prototype flow

`shop-orders-to-erp` is the prototype's end-to-end flow (§19.1): an order written to a web
shop's transactional outbox becomes a sales order in an ERP database. It's mapped with
JSONata, the customer is resolved to a master record, the insert is dry-run inside a
rolled-back transaction, and the order is committed only after a person approves it.
Needs Postgres and a Temporal server (`temporal server start-dev`).

```sh
export TURGON_DATABASE_URL=postgres://localhost:5432/turgon_demo
psql "$TURGON_DATABASE_URL" -f examples/sql/demo.sql           # demo shop + ERP schemas
make spec                                                      # -> runtime-spec.json
bin/turgon secrets runtime-spec.json                           # env vars (or OpenBao paths) for each secretRef
export TURGON_SECRET_SHOP_DB_DSN=$TURGON_DATABASE_URL TURGON_SECRET_ERP_DB_DSN=$TURGON_DATABASE_URL
bin/turgon xref set --entity Customer --system shop-db --source ada@example.com --master C-100
bin/turgon run -s runtime-spec.json &                          # worker + event dispatcher

psql "$TURGON_DATABASE_URL" -c "insert into shop.outbox (event, payload) values ('Order.Created',
  '{\"order_number\": 2001, \"created_at\": \"2026-09-24T11:00:00Z\", \"total\": \"349.90\",
    \"currency\": \"eur\", \"customer\": {\"email\": \"ada@example.com\"},
    \"items\": [{\"sku\": \"M-7\", \"qty\": 1}]}')"
bin/turgon pending shop-orders-to-erp/1                        # the write and its dry-run preview
bin/turgon approve shop-orders-to-erp/1 --by you@example.com   # or --reject
bin/turgon retry   shop-orders-to-erp/1                        # re-run a failed run (optionally --spec)
bin/turgon audit verify turgon-audit.jsonl
```

### Salesforce to ERP

`salesforce-won-deals-to-erp` is a saga across two systems: a won opportunity becomes an ERP
sales order, then the ERP order number is written back to the opportunity. If the write-back
fails (say, a validation rule rejects it), the ERP order is cancelled. The connection
authenticates as an integration user with the OAuth 2.0 JWT bearer flow. Without an org, run
the test fake, which checks JWT signatures and pages SOQL results like the real API:

```sh
go build -o bin/fakesf ./internal/tools/fakesf
touch sf.cmds && (tail -f sf.cmds | bin/fakesf > sf.creds &)   # prints the credentials JSON
export TURGON_SECRET_SALESFORCE_PROD_JWT="$(cat sf.creds)"
bin/turgon compile -c examples salesforce-won-deals-to-erp -o sf.json
bin/turgon xref set --entity Customer --system salesforce-prod --source 001000000000001AAA --master C-100
bin/turgon run -s sf.json --audit-log sf-audit.jsonl &
echo "001000000000001AAA 7800" >> sf.cmds                      # a deal is won
bin/turgon approve salesforce-won-deals-to-erp/006000000000001AAA --by you@example.com
```

#### Change data capture over the Pub/Sub API

`salesforce-won-deals-to-erp-cdc` runs the same saga, but the won deal is pushed to the worker
as it happens instead of being polled. The connection subscribes to Salesforce's change events
(or to a platform event) over the Pub/Sub API (gRPC). It uses the same integration user and
token:

```yaml
events:
  - { name: Opportunity.Won, entity: Opportunity, interface: change-data-capture }
config:
  subscriptions:
    Opportunity.Won:
      topic: /data/OpportunityChangeEvent      # or /event/Order_Placed__e
      changeTypes: [UPDATE]
      match: { StageName: Closed Won }         # an update carries only what it changed
      fields: [AccountId, Amount, CloseDate, CurrencyIsoCode,
               "(SELECT Product2.ProductCode, Quantity FROM OpportunityLineItems)"]
```

- **Every event is kept, in order.** Each event is stored in Turgon's inbox together with the
  replay ID to resume after it, in one transaction. A worker that crashes or restarts
  resumes after the last stored event, with nothing lost and nothing read twice. Replay IDs
  are kept as the opaque bytes Salesforce sends.
- **Resuming after a long outage.** Salesforce keeps events for three days. After a longer
  outage the stored replay ID is rejected, and the subscription starts again from the oldest
  event Salesforce still holds. The inbox drops the events it already has.
- **One subscriber per event.** Workers take a lock in Postgres: one holds the subscription
  and the others stand by. When the holder dies, another worker takes over within seconds.
  Events are requested in batches (`batch`, 100 by default), and Salesforce's keepalives
  move the stored position forward even when nothing happens.
- **Payload.**
  - A change event becomes one event per changed record, with its `Id` and the
    `ChangeEventHeader`. The header's field bitmaps (`changedFields`, `nulledFields`,
    `diffFields`) are decoded to field names, including compound fields such as
    `Name.FirstName`.
  - Fields the change did not touch are left out, and fields it cleared are `null`.
  - With `fields` set, the payload is the record as it is now, read with SOQL. It then has
    the same shape as the polled event, so the same mapping serves both.
- **`turgon check`** asks the Pub/Sub API whether each topic exists and whether the
  integration user may subscribe to it.

Measured against a Temporal 1.28 dev server and the fake org, with two workers:
- **Normal run:** a won deal's change event started its run at once. After approval it became an
  ERP order.
- **Failover:** the worker holding the subscription was killed with `kill -9`, and a deal was won
  right after. The standby worker took the subscription over and started that deal's run within
  seconds.

**Managed subscriptions.** With `managed: <DeveloperName>` on a subscription, Turgon subscribes
through a managed event subscription (Pub/Sub API `ManagedSubscribe`), and Salesforce keeps the
position. Each batch's replay ID is committed only after the inbox has stored the batch. A worker
that starts with an empty database (a new deployment, a restore, another region) resumes after the
last event Turgon stored, not at the start of the stream. A commit lost to a crash only sends again
events the inbox already holds, and a failed commit reopens the subscription at the last committed
position. Where a subscription that never committed starts is the managed subscription's
`defaultReplay`, so `start` is not set alongside `managed`. Salesforce's `pubsub_api.proto` still
marks `ManagedSubscribe` as a beta feature; check that your org has it.

`turgon check` reads the managed subscription with the Tooling API: it must exist, follow the
subscription's topic, and be running. When it is missing, the fix is the Tooling API request that
creates it:

```sh
bin/turgon check -s sf-cdc.json
# FAIL  salesforce-prod  subscription Opportunity.Won: no managed subscription Turgon_Won_Deals
#       fix: Create it with the Tooling API: POST /services/data/v61.0/tooling/sobjects/ManagedEventSubscription
#       {"FullName":"Turgon_Won_Deals","Metadata":{"label":"Turgon_Won_Deals","topicName":"/data/OpportunityChangeEvent",
#       "defaultReplay":"LATEST","errorRecoveryReplay":"LATEST","state":"RUN"}} (a user with Customize Application; ...)
# after the POST:
# ok    salesforce-prod  subscription Opportunity.Won: /data/OpportunityChangeEvent through managed subscription
#       Turgon_Won_Deals (new subscribers start at latest)
```

The fake org also serves the Pub/Sub API (plaintext gRPC on `127.0.0.1:7443`; Turgon uses
TLS for every endpoint except a loopback one). Each deal won through `sf.cmds` is published
as a change event. In a catalog whose connection sets `pubsubEndpoint: 127.0.0.1:7443`:

```sh
bin/turgon compile -c my-catalog salesforce-won-deals-to-erp-cdc -o sf-cdc.json
bin/turgon run -s sf-cdc.json & bin/turgon run -s sf-cdc.json &   # one subscribes, one stands by
echo "001000000000001AAA 7800" >> sf.cmds                          # the run starts at once
```

For a managed subscription, uncomment `managed: Turgon_Won_Deals` in the connection, and create it
in the fake org with the Tooling API request `turgon check` prints, or with
`echo "managed Turgon_Won_Deals /data/OpportunityChangeEvent" >> sf.cmds`.
`echo "committed Turgon_Won_Deals" >> sf.cmds` prints the position Salesforce holds. Stop the
workers, delete `turgon_stream_positions`, win another deal, and start a worker: it delivers only
that deal.

#### Linking accounts at go-live with the Bulk API

A flow resolves each record to a master record: the Salesforce account behind a won deal to the
ERP customer. At go-live, most accounts already carry their ERP customer number, so there is no
need for a data steward to link them one by one. `turgon xref load` links them all at once from
an export the connection defines:

```yaml
config:
  exports:
    Account.ERPNumbers:
      sobject: Account
      fields: [Id, Name, ERP_Customer_Number__c]   # relationship fields (Owner.Email) too; no subqueries
      where: "ERP_Customer_Number__c != null"
      # all: true reads deleted and archived records too (queryAll)
```

```sh
bin/turgon xref load salesforce-prod Account.ERPNumbers -c my-catalog --entity Customer \
  --master ERP_Customer_Number__c --match Name:name --dry-run      # then again without --dry-run
```

- **The Bulk API 2.0.** The export runs as a query job. Turgon creates it, waits for it, then
  reads the CSV results a page at a time (50,000 records per call). It checks that it read as
  many records as the job processed, and deletes the job when done. An interrupted wait aborts
  the job. A job reads millions of records in a few API calls; the REST API needs one call per
  2,000.
- **Stewards' decisions are kept.**
  - A record already linked to another master record is listed and left alone. `--replace`
    moves it.
  - Records without a master value are counted and skipped.
  - `--dry-run` writes nothing and shows what would change.
- **Matching improves.** With `--match` (`FIELD:KIND`, kinds `email`, `domain`, `name` or
  `exact`), each record's identifying fields are kept. Later records from other systems are
  then matched against them.
- **Written in bulk and audited.** Links are written with `COPY`, 5,000 per transaction.
  Links that did not change are not rewritten. Against the fake org, 100,000 accounts load in
  5.4 s, of which about 3 s is waiting for the job, and a reload with nothing changed takes
  3.9 s. Each load is one `xref.loaded` audit entry, with the counts and a SHA-256 of the
  links it made.
- **`turgon check`** covers the export's fields: each must exist and be visible to the
  integration user.

With the fake org, `account <AccountId> <ERP number> <name>` on `sf.cmds` creates an account,
and `accounts 100000` creates many. After the load, a won deal for a loaded account resolves
without `turgon xref set`.

### Change capture from SQL Server, Oracle, MySQL and Db2: Debezium

Turgon reads Postgres' log itself (`logical-replication`, above). For the other databases,
[Debezium](https://debezium.io) reads the log (the SQL Server change tables, Oracle LogMiner,
the MySQL binlog, Db2 ASN) and writes each row change to a Kafka topic, and the `debezium`
connector consumes that topic. Debezium runs as Kafka Connect or as Debezium Server; Turgon
only needs the topic. `legacy-orders-to-erp` uses it: every open order inserted into a legacy
SQL Server system becomes an ERP sales order, and the legacy system is never queried or
written to.

```yaml
spec:
  connector: debezium@^1
  secretRef: openbao://legacy-erp/kafka          # {"username", "password"} with sasl
  events:
    - { name: Order.Placed, entity: Order, interface: debezium }
  config:
    brokers: [kafka-1.internal:9093, kafka-2.internal:9093]
    tls: true                                  # required unless the brokers are on this host
    sasl: scram-sha-512                        # or scram-sha-256, or plain (over TLS)
    events:
      Order.Placed:
        topic: legacy.dbo.Orders               # <topic.prefix>.<schema>.<table>
        operations: [create]                   # create, update, delete, read (snapshot rows)
        match: { status: open }
        # start: earliest reads what the topic still holds, the snapshot included
```

- **Nothing lost, nothing read twice.**
  - Changes are stored in Turgon's inbox in one transaction with the Kafka offsets to resume
    after them, the same as Salesforce subscriptions.
  - A new subscription first stores where it starts (the topic's end, or its start with
    `earliest`). A worker that restarts before the first change therefore does not skip one.
  - If Kafka deleted changes that were never read (retention), the subscription stops and says
    so instead of skipping them.
- **Replays are recognized.**
  - After Debezium restarts, it sends changes again from its last committed position.
  - Each change's ID comes from its position in the database log (SQL Server's
    `change_lsn`/`commit_lsn`/`event_serial_no`, Oracle's SCN, the binlog file and position,
    Postgres' LSN), plus the row's key and the operation.
  - The inbox therefore drops the second copy, even though it sits at another Kafka offset.
- **Values mean what the database stored.** With the JSON converter's schemas on (Kafka
  Connect's default), Connect's encodings are decoded:
  - `Decimal` and `VariableScaleDecimal` become exact numbers;
  - `Date` becomes a date;
  - `Timestamp`, `MicroTimestamp` and `NanoTimestamp` become UTC timestamps;
  - `Time` becomes a time of day;
  - `Json` columns become documents.
  Without schemas, set `decimal.handling.mode=string`.
- **The payload** is the row: after the change, or the deleted row for a delete. Under
  `debezium` it also carries:
  - the operation (`op`);
  - the table (`source`);
  - the time (`ts`);
  - for an update, the row before it (`before`), so a flow can react to a status changing.

  Tombstones are skipped. A flattened event (the `ExtractNewRecordState` transform) is refused
  with an explanation, because Turgon needs the envelope.
- **Avro, JSON Schema or Protobuf with a schema registry.** When Debezium writes in the
  Confluent wire format, set the connection's `schemaRegistry`. The converter is Confluent's
  `AvroConverter`, `JsonSchemaConverter` or `ProtobufConverter`, or Apicurio's with
  `apicurio.registry.as-confluent=true`, `headers.enabled=false` and `use-id=contentId`. The
  registry URL is a Confluent-compatible API: Confluent Schema Registry, Apicurio's
  `/apis/ccompat/v7`, Karapace or Redpanda.
  - Each record's schema is fetched once by its ID and kept, by its type (`schemaType`). So are
    the schemas a Protobuf schema imports (its references, such as `confluent/type/decimal.proto`).
  - **Protobuf:** the record's message indexes pick the message. Connect's logical types come as
    `confluent.type.Decimal`, `google.type.Date`, `google.type.TimeOfDay` and
    `google.protobuf.Timestamp`, so set `time.precision.mode=connect` for dates and times. With
    Debezium's own time types they arrive as numbers, unless the converter kept their name in
    `confluent.field_meta`. Wrappers (`wrapper.for.nullables`) are read as their values.
  - Values are decoded into the same JSON as the JSON converter gives, keys too. So switching
    converters changes neither the payloads nor the change IDs, and the inbox still drops replays.
  - Discovery reads the columns from the record's schema, named as Connect names them. Protobuf
    cannot say whether a message-typed column is required: only `optional` and wrappers make a
    column optional.
  - A registry that needs credentials (Confluent Cloud's API key) takes `auth: basic`, with
    `{"registry": {"username": ..., "password": ...}}` in the connection's secret.
  - A record in the wire format on a connection without a registry is refused with that
    explanation.

  ```yaml
  config:
    brokers: [kafka-1.internal:9093]
    tls: true
    schemaRegistry: { url: https://schema-registry.internal:8081, auth: basic }
  ```
- **`turgon check`** connects to the brokers and finds each topic, and lists the schema
  registry's subjects. If a topic is missing, it explains Debezium's naming and the Kafka ACLs
  the user needs.

Measured with Postgres 16, Debezium Server 3.7.0 (Kafka sink), Apache Kafka 4.3.1 (KRaft)
and two workers:
- **Normal run.** An order row inserted into the legacy database became a run with its
  `DECIMAL`, `DATE` and JSON columns decoded, and was written to the ERP after approval.
  Draft rows and the snapshot were left alone.
- **Workers killed.** After `kill -9` of the worker holding the subscription, 5 new rows gave 5
  events. With every worker down, 3 more rows were read when a worker came back.
- **Replays.** After Debezium's own `kill -9`, and with 4 changes replayed onto the topic, the
  inbox held 9 events with 9 distinct IDs.
- **Throughput.** A burst of 1,000 inserted rows reached the inbox in 3.3 s.
- **Avro.** Kafka Connect 4.3.1 ran Debezium's Postgres connector 3.7.0 with Apicurio Registry
  2.6.13's `AvroConverter` (Confluent wire format), and Turgon read through Apicurio's ccompat API:
  - `turgon check` listed the registry's 2 subjects;
  - `turgon discover` described the table exactly as from JSON changes;
  - an inserted order became an ERP order with its `NUMERIC`, `DATE` and `JSONB` columns decoded.

### Any HTTP API: Shopify to ERP

The `rest` connector integrates HTTP JSON APIs (Shopify, Stripe, HubSpot, in-house services) with
configuration only: each Connection declares its events, reads and writes as HTTP requests
(`examples/connections/shopify-store.yaml`).

- **Events** are list requests polled with a cursor the API understands (`since_id`,
  `created[gt]`, `updated_at_min`), or search requests with a JSON body (HubSpot's
  `POST .../search`); timestamp cursors never split a group of equal timestamps. An event can
  also arrive by **signed webhook** (see below).
  Newest-first lists (Stripe) are paged back to the cursor with `starting_after` / `has_more`,
  so a burst of new items is read oldest first across polls and never skipped.
- **Reads** fetch one record by ID and return business field names; they become agent tools.
- **Writes** are one request each: a method, a path templated from the payload (values escaped as
  path segments), and a body built from mapped fields, optionally wrapped (`{"order": {...}}`),
  as JSON or form-encoded (`metadata[erp_payment_id]=42`, as Stripe takes it).
  Where the API takes one, the idempotency key is sent as a header (`Idempotency-Key`).
- **Updates can capture** the fields they change first. That previews the change for the approver
  (current and proposed values), confirms it by reading it back, and lets a `restore` operation
  undo it exactly in a saga (`nullValue: ""` clears a field for APIs such as HubSpot that do
  not take null). A create is undone by a request templated from its own result
  (`DELETE /invoices/{{id}}`).
- **Auth**: a bearer token, an API-key header, basic, OAuth 2.0 client credentials (refreshed
  before expiry and after a 401), OAuth 1.0a request signing with HMAC-SHA256 (NetSuite's
  token-based authentication), or a session login whose cookies authenticate later requests
  (SAP Business One's Service Layer; signed in again at the session's timeout and after a 401),
  always from the connection's secret; or an OAuth 2.0 refresh token the server rotates
  (`oauth2-refresh`, QuickBooks Online), which the secret seeds and Turgon's database keeps.
- **APIs that upsert by an external key** take the write's idempotency key in the path
  (`{{idempotencyKey}}`), quoted safely inside OData key literals. A retried write then finds its
  record. **APIs that answer 204 with no body** give the record's ID in a header
  (`idFrom: Location` or `OData-EntityId`), and the compensating delete is templated from it.
- **APIs that can neither upsert nor take an idempotency key** (Business Central) look a retried
  create's record up first. `existing` is a list request templated with the payload and
  `{{idempotencyKey}}` (`$filter: "externalDocumentNumber eq '{{idempotencyKey}}'"`; a quote in a
  value inside a quoted literal is doubled). When it lists a record, the create is not sent and
  that record is the result, with `"existing": true`. `keyField` names the API field the create
  stores the key in, so the lookup and the record agree. An answer that lacks the list at its top
  level is an error, not "no record". A lookup that does not use the key (a customer found by
  its tax code, a record that was there before Turgon) marks the result as found already there,
  and its undo is then skipped: Turgon never deletes or blocks a record it did not create.
- **Creates are previewed** as the request they would send, so approvers see the exact body, and a
  payload missing a field fails before anyone approves.
- Client errors fail the step at once; rate limits and server errors are retried.
- **Limits**: each connection declares its API's own rate and concurrency limits
  (`spec.limits`), which the verifier checks the recipe's peak load against and the rate governor
  enforces. A connector with its own operations (such as SAP) can only have them lowered.

`shopify-store-orders-to-erp` is a saga: each new Shopify order becomes an ERP sales order (a
person approves it), then the ERP order number is written into the Shopify order's note. If
Shopify rejects the note, the ERP order is cancelled. Without a store, run the test fake:

```sh
go build -o bin/fakeshop ./internal/tools/fakeshop
touch shop.cmds && (tail -f shop.cmds | bin/fakeshop &)        # http://127.0.0.1:9300, token shpat_demo
cp -r examples my-catalog && sed -i 's|https://turgon-demo.myshopify.com|http://127.0.0.1:9300|' \
  my-catalog/connections/shopify-store.yaml
bin/turgon compile -c my-catalog shopify-store-orders-to-erp -o shopify.json
export TURGON_SECRET_SHOPIFY_STORE_TOKEN=shpat_demo
bin/turgon check -s shopify.json                                # credential, events, ERP tables
bin/turgon xref set --entity Customer --system shopify-store --source ada@example.com --master C-100
bin/turgon run -s shopify.json &
echo "ada@example.com 310.00" >> shop.cmds                      # an order is placed
```

Approve it in the console (or with `turgon approve`); the fake prints the order's new note.

### Stripe to ERP: cash application

`stripe-payments-to-erp` records every paid Stripe invoice as an ERP payment and writes the ERP
payment ID into the invoice's metadata; if Stripe rejects that, the ERP payment is voided.
Payments are low risk, so they flow without a person, except amounts above the approval
threshold (50,000 by default), which wait for approval like any other write.

```sh
go build -o bin/fakestripe ./internal/tools/fakestripe
touch stripe.cmds && (tail -f stripe.cmds | bin/fakestripe &)  # http://127.0.0.1:9400, key rk_test_demo
cp -r examples my-catalog && sed -i 's|https://api.stripe.com|http://127.0.0.1:9400|' \
  my-catalog/connections/stripe-billing.yaml
bin/turgon compile -c my-catalog stripe-payments-to-erp -o stripe.json
export TURGON_SECRET_STRIPE_BILLING_RESTRICTED_KEY=rk_test_demo
bin/turgon check -s stripe.json
bin/turgon xref set --entity Customer --system stripe-billing --source cus_ada --master C-100
bin/turgon run -s stripe.json &
echo "cus_ada 49.90" >> stripe.cmds                              # recorded at once
echo "cus_ada 75000" >> stripe.cmds                              # waits for approval
```

#### The `stripe` connector: invoices from the Camel/Java sidecar

The `stripe` connector (`connectors/stripe`), in a sidecar, also creates invoices, which the
`rest` connection does not. It fills the `billing` slot of `eu-distributor-core`
(`examples/connections/stripe-invoicing.yaml`). The secret is a restricted key with
Customers: Read, Invoices: Write and Events: Read.

| | What it does |
|---|---|
| `Invoice.Paid` | Stripe's `invoice.paid` events, in the shape a webhook gets; Stripe lists them newest first, so a poll pages back to the cursor and hands them over oldest first |
| `create-invoice` | An invoice with one item per line (amounts in the currency's major unit, converted to Stripe's minor unit; JPY has none, KWD three), finalized. Its dry run is Stripe's invoice preview, with totals and taxes |
| `void-invoice` | `create-invoice`'s compensation: deletes a draft, voids an open invoice, refuses a paid one (refund it instead) |
| `link-invoice`, `unlink-invoice` | Sets the ERP payment ID in the invoice's metadata, and puts the previous value back |
| `get-invoice`, `get-customer` | Reads by ID |

Each request of a write carries an idempotency key derived from the write's, so a retried
create returns the same invoice and adds no second set of lines.

Errors:
- **Retried:** rate limits, Stripe's own failures, and what Stripe marks `Stripe-Should-Retry`.
- **Not retried:** invalid requests, and a permission the restricted key lacks (it names the
  permission).

`Invoice.Paid` also arrives by webhook: a Stripe webhook endpoint for `invoice.paid` pointing at
`/webhooks/stripe-invoicing/Invoice.Paid`, verified by `Stripe-Signature` with the endpoint's
signing secret (`webhook.secretRef`) within `webhook.toleranceSeconds` (300 by default), and
keyed by the event's `evt_` ID, as polled.

`turgon check` reports the key's mode (test or live) and whether it can read customers,
invoices and events. Writes cannot be probed without writing, so the first create reports a
missing write permission.

The recipe `stripe-invoicing-payments-to-erp` is the cash application above, through this
connector. The Java fake (`connectors/stripe-fake`) runs with
`--port 9600 --key rk_test_demo --customer ada@example.com=Ada`. It prints the customer's ID, and
`POST /fake/pay?invoice=in_...` pays an invoice.

Measured end to end with a Temporal 1.28 dev server (`temporal server start-dev`), the Java
sidecar and fake, Postgres 16, and one worker run with `--webhook-listen` and
`--reconcile 30s`:
- **Webhook:** a paid invoice's `invoice.paid` delivery, signed with the endpoint's secret, started
  its run at once. The run recorded the ERP payment, and the invoice's metadata then held
  `erp_payment_id`.
- **Forged delivery:** a delivery with a wrong signature got 401.
- **Missed delivery:** an invoice paid with no delivery reached the ERP at the next reconcile,
  within 30 seconds.
- **Redelivery:** delivering the first event again stored nothing new (`"new":0`), and no second
  run started.

### HubSpot to ERP: order entry from the CRM

`hubspot-won-deals-to-erp` turns every deal won in HubSpot into an ERP sales order (a person
approves it) and records the ERP order number on the deal. Won deals are found with the search
API: deals in the closed-won stage without an ERP order number, in order of their last change
(`examples/connections/hubspot-crm.yaml`). Writing the number takes the deal out of that
search, so the write-back never starts a second run. If HubSpot rejects the update, the ERP
order is cancelled. The buyer is matched by email and company domain against customers known
from other systems; a new buyer at a known company goes to a data steward with the company
suggested.

```sh
go build -o bin/fakehubspot ./internal/tools/fakehubspot
touch hs.cmds && (tail -f hs.cmds | bin/fakehubspot &)          # http://127.0.0.1:9500, token pat-demo
cp -r examples my-catalog && sed -i 's|https://api.hubapi.com|http://127.0.0.1:9500|' \
  my-catalog/connections/hubspot-crm.yaml
bin/turgon compile -c my-catalog hubspot-won-deals-to-erp -o hubspot.json
export TURGON_SECRET_HUBSPOT_CRM_PRIVATE_APP_TOKEN=pat-demo
bin/turgon check -s hubspot.json
bin/turgon xref set --entity Customer --system shop-db --source ada@lovelace-gmbh.example \
  --email ada@lovelace-gmbh.example --master C-100
bin/turgon run -s hubspot.json &
echo "won ada@lovelace-gmbh.example 1500" >> hs.cmds              # matched, waits for approval
echo "won grace@lovelace-gmbh.example 900" >> hs.cmds             # goes to the steward queue
```

The deal needs two custom properties: `customer_email` (a HubSpot workflow can copy it from the
deal's primary contact) and `erp_order_number`.

Measured against a Temporal 1.28 dev server and the fake account:
- **Matched deal:** the matched deal waited for approval, became ERP order 6, and the deal then
  carried `erp_order_number: "6"`.
- **Unmatched deal:** the deal without a master record stopped with "needs a data steward". Once
  a steward linked the contact (`turgon xref set`), `turgon retry` ran it again, and its deal got
  `erp_order_number: "8"`.

### Dynamics 365, NetSuite, Business Central and SAP Business One: ERPs through the REST connector

Four more ERPs need no new connector, only configuration of `rest`
(`examples/connections/dynamics-crm.yaml`, `netsuite-erp.yaml`, `business-central.yaml`,
`business-one.yaml`):

- **Dynamics 365 (Dataverse Web API).**
  - **Auth:** an app registration's client credentials against Entra ID.
  - **Creating orders:** sales orders are upserted by an alternate key,
    `PATCH /salesorders(turgon_externalref='<key>')`, with the account bound by
    `customerid_account@odata.bind`. Lines are write-in products, so no product catalog is needed.
  - **Result:** the order's GUID comes from `OData-EntityId`.
  - **Events:** changed orders are polled on `modifiedon`.
- **NetSuite (SuiteTalk REST).**
  - **Auth:** token-based authentication (OAuth 1.0a, HMAC-SHA256, the account as realm).
  - **Creating orders:** sales orders are upserted by external ID,
    `PUT /salesOrder/eid:<key>`. Items are referenced by internal ID through a mapping table
    kept per deployment.
  - **Result:** the order's ID comes from `Location`.
  - **Events:** changed orders are read with SuiteQL (`Prefer: transient`).
- **Dynamics 365 Business Central (API v2.0).**
  - **Auth:** an app registration's client credentials against Entra ID, for the scope
    `https://api.businesscentral.dynamics.com/.default`. The app is entered in Business
    Central's *Microsoft Entra Applications* page with sales permission sets.
  - **Creating orders:** the company is part of the base URL. An order and its lines go in one
    `POST /salesOrders` (deep insert). Lines are items by number, through a mapping table kept per
    deployment. A line's `unitPrice` is the shop's, and a line without one is priced from the
    item card.
  - **Retries:** Business Central has no upsert by an external key and takes no idempotency key.
    The key goes into `externalDocumentNumber`, and the operation's `existing` lookup
    (`GET /salesOrders?$filter=externalDocumentNumber eq '<key>'`) runs before the create. A
    retried create that finds its order returns it, marked `"existing": true`, instead of making
    a second one. `existing` is a general `rest` option for APIs like this.
  - **Result:** the order as Business Central answers it. Its `number` goes into the Shopify
    note (`sales-order-to-shopify-note` 1.1 takes an ERP's `number` where the result has one).
  - **Undo:** `DELETE /salesOrders(<id>)` with `If-Match: *`.
  - **Events:** changed orders are polled on `lastModifiedDateTime`.
- **SAP Business One (Service Layer, OData v4, `/b1s/v2`).**
  - **Auth:** a session. The secret is the login, `{"CompanyDB", "UserName", "Password"}`,
    posted to `/Login` (`auth.type: session`). The `B1SESSION` and `ROUTEID` cookies it sets
    authenticate later requests. When the session times out (`SessionTimeout` minutes without
    use) or the server answers 401, the connector signs in again.
  - **Creating orders:** an order and its `DocumentLines` go in one `POST /Orders`. Lines are
    items by `ItemCode`, through a mapping table kept per deployment. A line's `UnitPrice` is the
    shop's, and a line without one is priced from the price list.
  - **Retries:** the idempotency key goes into `NumAtCard` (the customer's reference), and the
    `existing` lookup finds a retried create's order by it, as with Business Central.
  - **Result:** the order as the Service Layer answers it. Its `DocNum` goes into the Shopify note.
  - **Undo:** `POST /Orders(<DocEntry>)/Cancel`, a request without a body (`bodyFormat: none`).
  - **Events:** new orders are polled on `DocEntry`.

`hubspot-won-deals-to-dynamics` turns won HubSpot deals into Dynamics orders and records the
order's GUID on the deal. `shopify-store-orders-to-netsuite` is the Shopify saga with NetSuite,
`shopify-store-orders-to-business-central` the same saga with Business Central, and
`shopify-store-orders-to-business-one` with SAP Business One.
Without the systems, run the test fakes:

```sh
go build -o bin/fakedynamics ./internal/tools/fakedynamics    # http://127.0.0.1:9700, client turgon-app / demo
go build -o bin/fakenetsuite ./internal/tools/fakenetsuite    # http://127.0.0.1:9900, account 1234567_SB1
go build -o bin/fakebc ./internal/tools/fakebc                # http://127.0.0.1:9800, client turgon-app / demo
go build -o bin/fakeb1 ./internal/tools/fakeb1                # http://127.0.0.1:9950, SBODEMOUS, turgon / demo
sed -i 's|https://login.microsoftonline.com/contoso.onmicrosoft.com/oauth2/v2.0/token|http://127.0.0.1:9700/oauth2/v2.0/token|; s|https://contoso.crm4.dynamics.com|http://127.0.0.1:9700|' \
  my-catalog/connections/dynamics-crm.yaml
sed -i 's|https://1234567-sb1.suitetalk.api.netsuite.com|http://127.0.0.1:9900|' my-catalog/connections/netsuite-erp.yaml
sed -i 's|https://login.microsoftonline.com|http://127.0.0.1:9800|; s|https://api.businesscentral.dynamics.com/v2.0|http://127.0.0.1:9800/v2.0|' \
  my-catalog/connections/business-central.yaml
sed -i 's|https://b1.acme.internal:50000|http://127.0.0.1:9950|' my-catalog/connections/business-one.yaml
export TURGON_SECRET_DYNAMICS_CRM_APP_REGISTRATION='{"clientId":"turgon-app","clientSecret":"demo"}'
export TURGON_SECRET_BUSINESS_ONE_SERVICE_LAYER='{"CompanyDB":"SBODEMOUS","UserName":"turgon","Password":"demo"}'
export TURGON_SECRET_BUSINESS_CENTRAL_APP_REGISTRATION='{"clientId":"turgon-app","clientSecret":"demo"}'
export TURGON_SECRET_NETSUITE_ERP_TBA='{"consumerKey":"ck-demo","consumerSecret":"cs-demo","tokenId":"ti-demo","tokenSecret":"ts-demo"}'
bin/turgon xref set --entity Customer --system shopify-store --source ada@example.com --master 1001   # Business Central: --master 10000; Business One: --master C20000
bin/turgon xref set --entity Customer --system hubspot-crm --source ada@lovelace-gmbh.example \
  --master 6a1c0e2f-8b3d-4f5a-9c7e-1d2b3a4c5e6f
```

Measured against a Temporal 1.28 dev server and the fakes:
- **Dynamics 365:** a won HubSpot deal became a Dynamics sales order after approval, upserted by
  its alternate key, and the order's GUID was written onto the deal.
- **NetSuite:** a Shopify order became NetSuite sales order SO5465540, and the Shopify order's
  note was set to `ERP order 5465540`.
- **NetSuite prices:** `sales-order-to-netsuite-order` 1.1 sends each line's unit price from the
  shop as the line's `rate`, so the NetSuite order keeps the shop's total. A line without a price
  is priced from NetSuite's item list. Measured live with the fake account: a 420.00 shop order
  of an item NetSuite lists at 10.00 became sales order SO7331740 with a total of 420.
- **Business Central:** a 420.00 Shopify order for an item Business Central lists at 1000.80
  became sales order 971211 at 420, and the Shopify order's note was set to `ERP order 971211`.
  When Shopify then refused a note (it required `tags`), the saga deleted the next order, 971212,
  with `If-Match: *`. The retry lookup is tested against the fake (a second create returns the
  first order, with one POST); it was not provoked live.
- **SAP Business One:** the worker signed in to the Service Layer, and a 420.00 Shopify order
  became sales order 911780, noted on the Shopify order as `ERP order 911780`. When Shopify
  then refused a note, the saga cancelled the next order, 911781 (`Cancelled: tYES`). Signing in
  again after a session timed out is tested against the fake.

#### Orders deleted in Business Central: back to the Shopify order

`business-central-deleted-orders-to-shopify-note` notes on the Shopify order when a person deletes
in Business Central the order the saga made: `ERP order deleted in Business Central on
2026-12-03`.

- **Swept only:** Business Central's API lists no deletions, so `SalesOrder.Deleted` has no
  `path`, only a `sweep`.
  - Every 6 hours the orders Turgon linked are looked up, 20 at a time
    (`$filter=id eq … or id eq …`).
  - An order gone two rounds running starts the event, dated when it was found gone (`deletedAt`).
- **Posted is not deleted:** Business Central also deletes an order once it is posted (shipped
  and invoiced), leaving a posted sales invoice that names it by `orderId`.
  - The sweep's `unless` asks `salesInvoices` about the orders gone (`orderId eq … or …`). One
    found there is counted as handled, and starts nothing.
  - `unless` is general: a GET with its own `path`, `params`, `each`, `join`, `items` and the `id`
    field naming the gone record.
- **The saga's own undo** deletes its order, and removes the order's link first, so the sweep
  never sees it.
- **The fake:** `bctest` filters orders by ID and keeps posted invoices. `delete <order number>`
  and `post <order number>` on `fakebc`'s standard input delete or post an order, as a person
  would.

Measured against a Temporal dev server, Postgres, `fakeshop` and `fakebc`, with both recipes and
`every: 1m`:
- **The orders:** three Shopify orders became sales orders 125441, 125442 and 125443.
- **Deleted, posted, kept:** 125441 was deleted and 125442 posted.
  - 81 seconds later, at the sweep's second round, 125441's Shopify order read `ERP order
    deleted in Business Central on 2026-12-03`.
  - 125442's note stayed `ERP order 125442`, and 125443 was left alone.
  - `turgon sweeps` showed 0 pending and 2 started (the deletion, and the posted order counted
    as handled). Posted orders are now counted apart, as skipped: this run would show 1 started
    and 1 skipped.

#### Orders closed, cancelled or deleted in NetSuite: back to the Shopify order

`netsuite-erp-closed-orders-to-shopify-note` notes on the Shopify order when the NetSuite order the
saga made ends: `ERP order SO5000 closed in NetSuite on 2026-12-03`, `… cancelled …`, or `ERP
order deleted in NetSuite on 2026-12-03`.

- **Closed or cancelled:** `SalesOrder.Closed` reads with SuiteQL the sales orders in status H
  (every line closed) or C (cancelled before approval), by `lastmodifieddate`. It is
  `versioned: false`: each order starts one run, however often it changes after that.
  - Its positions are to the second, so it reads only orders a minute old (`settle: 60s`), as
    `SalesOrder.Changed` now does too. An order stamped in the second last read, but committed
    after the poll, is not skipped.
  - SuiteQL answers dates in the time zone of the integration user's preferences. Set it to UTC
    (GMT): the queries label `lastmodifieddate` as UTC, and the notes take their day from it.
- **Deleted:** a deleted order leaves the `transaction` table. NetSuite also records deletions
  in SuiteQL's `DeletedRecord`, but what it shows depends on the account's features and the
  role, so the event sweeps instead.
  - Every 6 hours the orders Turgon linked are looked up, 200 at a time, with SuiteQL
    (`… WHERE id IN (5000, 5001)`). The IDs go in unquoted, so the sweep asks only about those
    matching `idPattern: "^[0-9]+$"`. Business Central's sweep asks only about GUIDs in the same
    way.
  - An order gone two rounds running starts the event with `status: deleted`, dated when it
    was found gone.
  - An order closed and then deleted starts one run, the first: its own event marked it
    handled, and the sweep no longer asks about it. An event marks only orders Turgon linked, so
    orders closed by hand add nothing to the sweep's state.
- **Sweeps can POST:** a sweep takes `method: POST`, a `body` whose strings render `{{ids}}`
  and `{{limit}}`, and `headers` (here `Prefer: transient`, which SuiteQL requires).
- **Notes for any ERP:** `netsuite-closed-order-to-sales-order` names how the order ended
  (`endedAs`) and `ended-sales-order-to-shopify-note` writes it.
- **The fake:** `netsuitetest` answers SuiteQL's `status IN (…)` and `id IN (…)`.
  `close <internal ID>`, `cancel <internal ID>` and `delete <internal ID>` on `fakenetsuite`'s
  standard input do the same as a person would in NetSuite.

Measured against a Temporal dev server, Postgres, `fakeshop` and `fakenetsuite`, with both recipes
and `every: 1m`:
- **The orders:** four Shopify orders became sales orders 3044920 to 3044923.
- **Closed and cancelled:** 3044920 was closed and 3044921 cancelled. At the next poll their
  Shopify orders read `ERP order SO3044920 closed in NetSuite on 2026-12-03` and `ERP order
  SO3044921 cancelled in NetSuite on 2026-12-03`.
- **Deleted:** 3044922 was deleted. 66 seconds later, at the sweep's second round, its Shopify
  order read `ERP order deleted in NetSuite on 2026-12-03`.
- **Closed, then deleted:** 3044920 was then deleted too. Two more rounds started nothing, and
  its note stayed `closed`.
- **Left alone:** 3044923 was never touched, and its note stayed `ERP order 3044923`.
- **Sweep status:** `turgon sweeps` showed 0 pending and 3 started.

#### Deleted NetSuite orders within a minute: DeletedRecord

`netsuite-erp-deleted-orders-to-shopify-note` reads deletions from SuiteQL's `DeletedRecord`,
for an account whose role can read it. A deleted order is noted within a minute, instead of
after the sweep's two rounds.

- **The event:** `SalesOrder.Deleted` selects `recordid AS id`, `'deleted' AS status` and the
  `deleteddate`, by `deleteddate`, with `settle: 60s` and `versioned: false`.
  - Its rows read like the sweep's, so `netsuite-closed-order-to-sales-order` maps them too.
  - The type is compared without case, spaces or underscores. Accounts are reported to show it
    as `salesorder`, `SALES_ORDER` or `Sales Order`.
- **One note per order:** this recipe and the closed-orders recipe write with the same
  idempotency key, `NETSUITE-CLOSED-<id>`, and the write guard keys by target, operation and
  key, not by recipe.
  - An order closed and then deleted keeps its `closed` note.
  - The sweep stays as the backstop. When it later finds a deleted order, its run finds the
    write already made, and writes nothing.
- **The saga's own undo** deletes its order and removes the link first, so that run ends without
  writing (`ifUnknown: skip`).
- **No access:** in an account whose role cannot read `DeletedRecord`, the poll fails with
  NetSuite's message (`Record 'DeletedRecord' was not found`). Leave this recipe out there: the
  sweep covers deletions alone.
- **The fake:** `netsuitetest` lists the orders deleted, through the API or by `Remove`, in
  `DeletedRecord`. `NoDeletedRecord` refuses the query, as such an account does.

Measured against a Temporal dev server, Postgres, `fakeshop` and `fakenetsuite`, with the three
recipes and `every: 1m`:
- **Noted within a minute:** sales order 8413940 was deleted, and 65 seconds later its Shopify
  order read `ERP order deleted in NetSuite on 2026-12-09`. The settle accounts for the minute.
- **No second note:** the sweep found the order gone two rounds later and started its run,
  which completed without writing a second note.

#### Orders cancelled in SAP Business One: back to the Shopify order

`business-one-cancelled-orders-to-shopify-note` notes on the Shopify order when a person cancels in
Business One the order the saga made: `ERP order cancelled in Business One on 2026-12-09`.

- **Swept, with a filter:** Business One keeps every order it added. A person cancels one
  (`Cancelled: tYES`) rather than delete it, and the Service Layer lists no changes by time. So
  `SalesOrder.Cancelled` has no `path`, only a `sweep`.
  - Every hour the orders Turgon linked are asked about among those not cancelled, 20 at a
    time: `(DocEntry eq 5 or DocEntry eq 6) and Cancelled eq 'tNO'`.
  - An order missing from the answer two rounds running starts the event, dated when it was
    found cancelled (`CancelledAt`).
  - IDs go in unquoted, so only numbers are asked about (`idPattern`). The batch matches the
    Service Layer's page (20 by default), and an answer with an `@odata.nextLink` fails the
    pass.
- **Closed is not cancelled:** an order closed when it is delivered, or closed by hand, stays in
  the answer, and starts nothing.
- **The saga's own undo** cancels its order, and removes the order's link first, so the sweep
  never sees it.
- **The note:** `business-one-cancelled-order-to-sales-order` maps the event, and
  `ended-sales-order-to-shopify-note` (from the NetSuite recipe) writes it.
- **The fake:** `b1test` answers the sweep's filter and pages at 20, as the Service Layer does.
  `cancel <document number>` on `fakeb1`'s standard input cancels an order, as a person would.

Measured against a Temporal dev server, Postgres, `fakeshop` and `fakeb1`, with both recipes and
`every: 1m`:
- **The orders:** two Shopify orders became sales orders 170640 and 170641.
- **Cancelled:** 170640 was cancelled. 92 seconds later, at the sweep's second round, its Shopify
  order read `ERP order cancelled in Business One on 2026-12-09`.
- **Left alone:** 170641's note stayed `ERP order 170641`.
- **Sweep status:** `turgon sweeps` showed 0 pending, 1 started and 0 skipped.

#### Orders left open in the ERP: a warning on the Shopify order

A recipe per ERP notes on the Shopify order when the order its saga made is still open some days
after it was made: `ERP order 42 still open in Business One after 10 days (made on 2026-12-01)`.
The shop can then tell the customer, or chase the warehouse.

| Recipe | Still open means | Read by |
| --- | --- | --- |
| `business-one-overdue-orders-to-shopify-note` | `DocumentStatus` open, not cancelled | `DocEntry`, `CreationDate le '{{cutoffDate}}'` |
| `netsuite-erp-overdue-orders-to-shopify-note` | status pending approval or fulfillment, or partly fulfilled (`A`, `B`, `D`, `E`) | `id`, `createddate <= TO_DATE('{{cutoffDate}}')` |
| `odoo-erp-overdue-orders-to-shopify-note` | a quotation, or confirmed and not delivered in full (`delivery_status`, with the Inventory app) | `create_date` (`order: create_date`) |
| `s4-prod-overdue-orders-to-shopify-note` | not completely processed nor rejected | `CreationDate` (`changedType: Edm.DateTime`) |

- **How old, per recipe:** the recipe's trigger says it, `trigger: { …, age: 10d }` (whole days,
  or a Go duration). The compiler sets it on the source connection's event (`events.<event>.age`)
  in place of the connection's own (240h). Two recipes on one event must agree, or compilation
  fails.
- **`age` on `rest`, `odoo` and `sap-odata` events:** only records at least that old are read,
  each once, when it is that old:
  - `rest`: the params and body may use `{{cutoffDate}}` (`2026-12-01`) and `{{cutoffTime}}` (RFC
    3339), the poll's time less the age, in UTC;
  - `odoo`: `order: create_date` reads records by when they were made (default `write_date`),
    and the age replaces the settle time;
  - `sap-odata`: the age bounds `changed`; `changedType: Edm.DateTime` takes a date property such
    as `CreationDate`. A day's orders come together, the day they are old enough.
- **The note's days:** each event's payload carries the age in whole days, `turgonAgeDays`. The
  ERP's mapping (`<erp>-overdue-order-to-sales-order`) maps it to `openDays`, and the shared
  `overdue-sales-order-to-shopify-note` writes the note, so changing the recipe's age changes both
  the filter and the note.
- **Each order once:** an order delivered, closed or cancelled before then never comes, and a
  later change to one that came is not a new event. A later note, such as the order cancelled,
  replaces this one.
- **Only Turgon's orders:** the event resolves to the Shopify order through the saga's link; an
  order made in the ERP by hand resolves to nothing, and its run is skipped.
- **Dates and time zones:** the cutoff is UTC. Business One's `CreationDate` is in the company's
  time zone and NetSuite compares `createddate` in the integration user's, so an order can come up
  to a day early or late; set the NetSuite user's time zone to UTC.
- **First poll:** the event reads every order still open and older than the age, not only those
  made from then on.
- **The fakes:** `b1test`, `netsuitetest`, `odootest` and `saptest` store when an order was made,
  answer the events' filters, and can backdate an order or close, fulfil, deliver or complete it.
  On `fakeb1`'s standard input, `close <document number>` closes an order (delivered), and `age
  <document number> <days>` makes it that many days old.

### QuickBooks Online: refresh tokens that rotate

QuickBooks Online needs no new connector either (`examples/connections/quickbooks.yaml`), but its
credential is new to Turgon. It is an OAuth 2.0 authorization a person gave the app, and Intuit
rotates its refresh token: every refresh answers a new refresh token, and the old one stops
working. Xero does the same.

- **The secret only seeds it:** `{"clientId", "clientSecret", "refreshToken"}`, with
  `auth.type: oauth2-refresh` and Intuit's `tokenURL`.
- **The current token lives in Turgon's database,** in `turgon_tokens`, sealed with AES-256-GCM
  under `TURGON_TOKEN_KEYS`. These are the same kind of keys as the payload keys: `id:base64key,...`,
  32 random bytes each, the first one seals and every one opens. Postgres never sees them, and a
  sealed value only opens under the key it was stored for. In Helm, `database.tokenKeys`
  names the Secret.
- **Workers spend it one at a time:**
  - The refresh and the storing of the rotated token happen under one row lock, so two workers
    never spend the same single-use token.
  - The access token is stored too, so the other workers use it instead of refreshing again.
  - A 401 drops it, unless another request has refreshed it since.
  - The refresh and the storing run to the end even when the caller gives up. If the store
    still fails, the worker keeps the rotated token in memory and stores it on its next call,
    rather than lose it and spend the old one.
- **Each authorization has its own row,** keyed by the connection, the app and the seed.
  - Authorizing the app again puts a new refresh token in the secret, which starts a new row.
  - Going back to an earlier seed finds the token it rotated to.
  - A stack's slot and a recipe on its own that use one connection share its row. QuickBooks
    keeps only the last refresh token it handed out, so a row per endpoint would spend the seed
    twice.
  - Rows that earlier releases kept by endpoint name are read once, when the connection has no
    row yet.
- **Token and login requests don't follow redirects,** since their bodies carry credentials. A
  `session` login must share the API's scheme and host, because its cookies go to the API.
- **Commands that open connections** (`run`, `check`, `discover`, `mcp` with a Postgres audit
  log) use the vault when they have the state database and `TURGON_TOKEN_KEYS`. Without both, an
  `oauth2-refresh` connection refuses to refresh rather than spend the token and lose its
  successor. A spent or revoked token (`invalid_grant`) says to authorize the app again.

The rest is configuration of `rest`:

- **Creating receipts:** a paid shop order becomes a sales receipt, `POST /salesreceipt`. Each
  line's `Amount` is its quantity at the shop's price, which QuickBooks checks against
  `UnitPrice * Qty`. The realm (company ID) is part of the base URL.
- **Retries:** the write's idempotency key is QuickBooks' own `requestid`, so a retried create is
  answered with the first one's receipt.
- **Result:** the receipt. Its `DocNumber` goes into the Shopify note
  (`sales-order-to-shopify-note` 1.3).
- **Undo:** `POST /salesreceipt?operation=void`, with the `Id` and `SyncToken` from the create's
  result.
- **Events:** changed receipts are queried on `MetaData.LastUpdatedTime`. A query that finds
  nothing leaves its list out (`{"QueryResponse": {}}`), which `rest` reads as an empty list.
  A path that leads nowhere is still an error.

`shopify-store-orders-to-quickbooks` is the Shopify saga with it. Without a company, run the test
fake. It prints the first refresh token, as a person's authorization would give it:

```sh
go build -o bin/fakeqbo ./internal/tools/fakeqbo
bin/fakeqbo > qbo.seed &                                  # http://127.0.0.1:9870, client qb-demo
sed -i 's|https://oauth.platform.intuit.com|http://127.0.0.1:9870|; s|https://quickbooks.api.intuit.com|http://127.0.0.1:9870|' \
  my-catalog/connections/quickbooks.yaml
export TURGON_TOKEN_KEYS="t1:$(openssl rand -base64 32)"
export TURGON_SECRET_QUICKBOOKS_OAUTH="{\"clientId\":\"qb-demo\",\"clientSecret\":\"qb-demo-secret\",\"refreshToken\":\"$(cat qbo.seed)\"}"
bin/turgon xref set --entity Customer --system shopify-store --source ada@example.com --master 1
```

Measured against a Temporal 1.28 dev server, Postgres, `fakeshop` and `fakeqbo`:
- **Without `TURGON_TOKEN_KEYS`,** `turgon check` refused to refresh, naming the missing
  database and keys.
- **With them,** `check` refreshed once, and Postgres held only the sealed token (203 bytes under
  key `t1`, no token in the clear).
- **Sharing the token:** the worker, a separate process, used the stored access token without
  refreshing, as did a second worker started later. Intuit counted one refresh in all.
- **The order:** a 420.00 Shopify order became sales receipt SHOP1793902759001 at 420, noted on
  the Shopify order as `ERP order SHOP1793902759001`.
- **The undo:** when Shopify refused the next note, the saga voided its receipt.
- **A bug in the mapping library:** this run also found the jsonata-go bug described under
  `pkg/mapping`. The first mapping of `docNumber` with `~>` worked, and the second failed with
  "substring takes 3 arguments, got 4".

#### Receipts deleted in QuickBooks: back to the Shopify order

`quickbooks-deleted-receipts-to-shopify-note` works as the Exact Online and Odoo recipes do. When
a person deletes in QuickBooks a sales receipt the saga made, the Shopify order's note says so:
`ERP order deleted in QuickBooks Online on 2026-11-11`. The saga's own undo voids a receipt,
which is not a deletion.

- **Where deletions come from:** a query never returns a deleted receipt. The event
  `SalesReceipt.Deleted` reads QuickBooks' change data capture instead
  (`/cdc?entities=SalesReceipt&changedSince=…`). It answers every receipt changed since a time,
  a deleted one as `{"status": "Deleted", "Id", "MetaData": {"LastUpdatedTime"}}`.
  - The event's `filter: {status: Deleted}` keeps the deleted ones, and the cursor moves past the
    rest.
  - The receipt's `Id` alone names the event, since a receipt is deleted once.
- **`start: now`, for any `rest`, `sap-odata` or `odoo` event with a time position:** the first
  poll reads from the time the event is first polled, not from the beginning. The engine stores
  that position as the cursor, so a restart does not move it. Without it, deploying a recipe on
  "orders closed" starts a run for every order ever closed. These events use it:
  - `SalesOrder.Closed` and `SalesOrder.Deleted` on NetSuite;
  - `SalesOrder.Rejected` on S/4HANA;
  - `SalesOrder.Cancelled` on Odoo, from the second it is first polled;
  - `Invoice.Voided` on Xero.
- **`lookback`, a new `rest` event setting:** change data capture refuses a `changedSince` more
  than 30 days back. With `lookback: 720h`, a cursor older than that is moved up to it, starting
  with the first poll's, which would otherwise ask from 1970. The API has nothing older to give.
  It works only with a time position.
  - **A stored cursor older than the window** is moved up too, with a warning in the worker's log
    (`the cursor is older than the event's lookback`): the changes between them cannot be read.
- **More than 1000 changes between two polls (`unordered`, a new `rest` event setting):**
  - **What QuickBooks does:**
    - Change data capture answers 1000 objects at most, with no paging.
    - Deleted objects come after active ones.
    - Nothing in the answer says what it left out.
    - So a busy company's ordinary changes crowd out the deletions. The cursor then moved past
      deletions it had never seen, whichever end of the list QuickBooks kept.
  - **With `unordered: true` (and `maxItems: 1000`) on `SalesReceipt.Deleted`:**
    - A full answer is not used.
    - The poll asks again from later positions, halving the window, until an answer is
      complete. That is at most 24 more requests, and the window then ends within a second.
    - Every deletion in that newest window is read, and so is every deletion the full answer
      did list before it.
    - The worker's log names the window before it (`unread_from`, `unread_to`).
    - When the cursor is already as late as `settle` allows, no later window can be read yet.
      The poll then fails, naming the cursor, until fewer than 1000 objects have changed
      since it.
  - **What change data capture cannot show:** a deletion followed by more than 999 other
    changes before the next poll, or one more than 30 days old. Change data capture shows the
    first only with an earlier `changedSince`, and that answer is always full. The sweep below
    finds both.
  - **Measured live:** `bulk 1200` on `fakeqbo` made 1200 receipts. The saga's receipt was
    deleted 3 seconds later, and the Shopify note came 65 seconds after that: the minute of
    `settle`, plus the poll.
- **Changes in the same second (`settle`, a new `rest` event setting):** QuickBooks stamps
  changes to the second, and the cursor reads strictly after its position. A receipt stamped in
  the second last read, but made after that poll, used to be skipped.
  - With `settle: 60s` on both QuickBooks events, an item is read only once it is a minute old.
    By then every receipt stamped in its second is there.
  - The cost is a minute's delay. Measured live, the deletion note came 62 seconds after
    `delete`.
  - `settle` works with any event that has a time position.
- **The sweep (`sweep`, a new `rest` event setting):** every 6 hours the worker looks up the
  receipts Turgon linked, 100 at a time
  (`select Id from SalesReceipt where Id in (…)`).
  - **A receipt gone two rounds running** starts `SalesReceipt.Deleted` as change data capture
    would have reported it. It carries the time it was found gone, so the note gives that day.
    - Found gone once, a receipt only waits for the next round. Meanwhile change data capture
      may still report it, once its `settle` minute has passed, or once a poll that failed works
      again. Its own event then starts its run with the time it was deleted.
  - **Only once:** a receipt whose own event started a run is never started by the sweep,
    whatever became of that run: one a person rejected stays rejected. A receipt started either
    way is not asked about again (`turgon_swept`). A sweep's run also starts only if no run with
    its ID ever ran, failed ones included.
  - **Paced:** a dispatcher pass reads at most 10 batches, and the next pass carries on from
    there, so a large sweep never holds up the other workflows' events. A sweep that fails is
    tried again 10 minutes later (or after its period, if shorter), from the batch that failed.
  - **What a sweep needs:**
    - an `entity` whose links name the records;
    - `every` (a minute or more);
    - a GET `path` with `params`, where `{{ids}}` renders the IDs and `{{limit}}` their number.
      Each ID renders by `each` (default `'{{id}}'`), and the IDs are joined by `join` (default
      `,`). Exact Online's OData takes `OrderID eq guid'{{id}}'` joined by ` or `;
    - the answer's `items`, with `id` naming each record's ID field when it is not the event's;
    - the `missing` fields of the event made for a gone record. There, `{{now}}` is the time it
      was found gone, and `{{nowMillis}}` the same time in Unix milliseconds, for a Microsoft
      JSON date: `/Date({{nowMillis}})/`.
    - `batch`, the most IDs asked about at once (default 100). The answer must fit one page: a
      sweep that is answered with more pages (`hasMore`, `@odata.nextLink`, `d.__next`) fails
      the pass, rather than take the records on the next page for gone;
    - `idPattern`, for a query that takes the IDs unquoted: an ID that does not match it is left
      out, as an ID holding a quote always is, rather than break its whole batch. It is taken as
      present (never gone), and still counts in the pass's `asked`.
    - The event must not be versioned.
  - **Exact Online, Odoo and Business Central sweep too,** in their own sections. Business
    Central's deletion event is swept only, and its sweep leaves out orders that were posted
    (`unless`). Xero's voided invoices need no sweep (see its section).
  - **Where it runs:** the dispatcher sweeps after it reads events. Each sweep's progress, when
    it is next due and where its round stopped, is kept in `turgon_sweeps`, so a restarted
    worker carries on rather than starting over.
  - **Watching them:** the console's Runs page lists the sweeps, and so does `turgon sweeps`. Each
    shows its workflow and event, the records pending, started and skipped (gone another way,
    such as a posted order), when its last round ended, when it is next due (or that a round is
    under way), and its last pass's error until a pass works again.
  - **Their last 14 days:** each pass is logged in `turgon_sweep_passes`, kept 14 days. It records
    the records asked about, those found gone for the first time, started or skipped, and the
    error. Under each sweep, the Runs page charts them by UTC day:
    - stacked bars of started, skipped and found gone;
    - a tick on a day whose passes found nothing;
    - a cross under a day with a failed pass.
    Hovering a day shows its numbers, and a table view lists them. `GET /api/sweeps` returns
    the days as `history`.
  - **Records that are only hidden** do not count as gone. The Odoo sweep searches with
    `active_test: false`, so an archived record is still there.
- **The shared note mapping:** `deleted-sales-order-to-shopify-note` (1.1) names the ERP from the
  document's `erpSystem`. It falls back to Exact Online, whose mapping (1.1) now sets it too.

`delete <document number>` on `fakeqbo`'s standard input deletes a receipt, as a person in
QuickBooks would. `bulk <n>` makes n receipts at once, as another app might. `forget <id>`
drops a deleted receipt from change data capture, as QuickBooks does after 30 days.

Measured against a Temporal 1.28 dev server, Postgres, `fakeshop` and `fakeqbo`, with both
recipes running:
- **The link:** a 420.00 Shopify order became sales receipt SHOP1794413678001 (id 37780), noted
  as `ERP order SHOP1794413678001`, and the saga linked it (`quickbooks`, `37780`) to the Shopify
  order.
- **The deletion:** the deletion worker polled change data capture every second, with no error.
  After `delete SHOP1794413678001`, one run set the note to `ERP order deleted in QuickBooks
  Online on 2026-11-11`.
- **The token:** the two workers shared one token through the vault, and Intuit counted one
  refresh in all.

### Xero: the same refresh tokens, and Xero's own conventions

Xero (`examples/connections/xero.yaml`) authorizes an app with the same kind of rotating refresh
token, so it uses `oauth2-refresh` and the token vault exactly as QuickBooks does. Its API needed
four general additions to `rest`:

- **List indexes in paths:** Xero answers every write and read with a list
  (`{"Invoices": [...]}`), so a path may index one: `result: Invoices.0`, and a read's field
  `Contacts.0.Name`.
- **`constants`:** fixed field values sent with the mapped ones. A create sends
  `Type: ACCREC, Status: AUTHORISED`, and the undo posts `Status: VOIDED` to
  `/Invoices/{{InvoiceID}}` from the create's result.
- **`positionFormat: msjson`:** Xero dates records as `/Date(1730803200000+0000)/`.
- **Templated event headers, with `{{positionTime}}`:** changed invoices are read with
  `If-Modified-Since: {{positionTime}}`, the cursor as a UTC time. Xero includes records
  modified at that time, and the poll skips any it has already passed on.

Every call names the organisation in the `xero-tenant-id` header. Writes carry Xero's
`Idempotency-Key`, so a retried create is answered with the first one's invoice. The invoice's
`InvoiceNumber` goes into the Shopify note (`sales-order-to-shopify-note` 1.4).
`shopify-store-orders-to-xero` is the Shopify saga with it. Its peak is 0.5 orders a second,
because Xero allows 60 calls a minute per organisation. The fake is `internal/tools/fakexero`
(http://127.0.0.1:9880, client `xero-demo`), which prints the first refresh token as `fakeqbo`
does.

Measured against a Temporal 1.28 dev server, Postgres, `fakeshop` and `fakexero`:
- **One refresh in all:** `turgon check` refreshed once, and the worker used the stored access
  token.
- **The order:** a 420.00 Shopify order became authorised invoice INV-3761, noted on the Shopify
  order as `ERP order INV-3761`.
- **The undo:** when Shopify refused the next note, the saga voided its invoice, INV-3762.

#### Invoices voided in Xero: back to the Shopify order

`xero-voided-invoices-to-shopify-note` works as the Exact Online, Odoo and QuickBooks recipes do.
When a person voids in Xero an invoice the saga made, the Shopify order's note says so: `ERP
invoice INV-1351 voided in Xero on 2026-12-02`.

- **Voided, not deleted:** Xero never deletes an authorised invoice. A person voids it, and it
  stays, in `Status` `VOIDED`.
  - The event `Invoice.Voided` reads voided invoices as `Invoice.Changed` reads changed ones,
    with `If-Modified-Since` and narrowed by `where: Type=="ACCREC" AND Status=="VOIDED"`.
  - An invoice is voided once, so its `InvoiceID` alone names the event (`versioned: false`).
- **No sweep:** voided invoices stay readable, and `If-Modified-Since` reaches any time back, so
  nothing a sweep could find is lost.
- **The saga's write link** leads the invoice back to its Shopify order, and `ifUnknown: skip`
  ends the run without writing for an invoice made in Xero by hand.
- **The saga's own undo** voids the invoice too, and removes its link, so that voiding writes
  nothing.
- **The note:** the mappings `xero-voided-invoice-to-sales-order` and
  `voided-sales-order-to-shopify-note` give the invoice's number and the day it was voided
  (`UpdatedDateUTC`, UTC).
- **The fake:** `xerotest` now filters by a `where` of `Type`, `Status` or `InvoiceID` terms, and
  `void <invoice number>` on `fakexero`'s standard input voids an invoice, as a person would.

Measured against a Temporal dev server, Postgres, `fakeshop` and `fakexero`, with both recipes
running:
- **The link:** a 420.00 Shopify order became invoice INV-1351, which the saga linked.
- **The void:** after `void INV-1351`, the note `ERP invoice INV-1351 voided in Xero on
  2026-12-02` came 2 seconds later. There is no settle on this event.

### Exact Online: OData, rotating refresh tokens and the sync API

Exact Online (`examples/connections/exact-online.yaml`) also authorizes an app with a refresh
token that rotates on every refresh, so it uses `oauth2-refresh` and the token vault as
QuickBooks and Xero do. Exact differs in a few ways:

- **Token requests:** the client's credentials go in the form (`clientAuth: body`), and Exact
  gives the token's lifetime as a string (`"expires_in": "600"`), which `rest` now reads as well
  as a number.
- **The division (the company) is part of the base URL,** under the country's host
  (`start.exactonline.nl`, `.be`, `.co.uk`, `.de`, and so on).
- **OData v2 answers:** one entity as `{"d": {...}}` (`result: d`) and lists as
  `{"d": {"results": [...]}}` (`items: d.results`).
- **Creating orders:** a sales order and its lines go in one POST. Accounts and items are GUIDs:
  the customer is the master record's ID, and `sales-order-to-exact-online-order` keeps this
  division's item GUIDs for the shop's SKUs.
- **Retries:** Exact has no upsert by an external key, so the idempotency key goes into `YourRef`
  (`keyField`). A retried create finds the first order by it instead of making a second.
- **Result:** the order. Its `OrderNumber` goes into the Shopify note
  (`sales-order-to-shopify-note` 1.5).
- **Undo:** `DELETE /salesorder/SalesOrders(guid'…')`, which Exact refuses once the order is
  delivered. That refusal is final, and an operator is told.
- **Events:** changed orders come from Exact's sync API
  (`/sync/SalesOrder/SalesOrderHeaders`, `$filter=Timestamp gt {{position}}`). `Timestamp` is a
  row version that every change raises, not a date. Rows come in `Timestamp` order, 1000 a page
  (`maxItems: 1000`), and the API takes no other parameter but `$select`.
  - **No daylight-saving gap:** the cursor never goes back when the clocks do. The regular
    endpoint dates records in the company's local time, so polling it on `Modified` would miss
    changes made in the repeated autumn hour.
  - **No 60-row pages:** the regular endpoints answer at most 60 rows. Polled on a timestamp
    with 60 rows, more than 60 orders changed within one second would fill every page.
- **Deleted orders** (`SalesOrder.Deleted`) come from the sync API's record of deletions
  (`/sync/Deleted`), by the same row versions. Each row names the deleted record by
  `EntityKey` (the order's `OrderID`) and its entity by `EntityType`. The sync API cannot be
  asked for one entity, so the event's `filter: {EntityType: "32"}` keeps sales orders.
  - **The cursor still moves past the other entities' deletions.** A poll whose filter left
    items out ends with a skip marker (`connector.Event.Skip`) at the last one. The engine moves
    the cursor to it and starts no run, whether it polls the event or reconciles it into a
    webhook inbox. Without it, a thousand deleted accounts would fill every page.
  - **A deletion happens once,** so its key alone names the event (`versioned: false`).
  - **`filter` is general:** any `rest` event can keep the items whose dotted fields have given
    values, as a webhook's `filter` does. It applies to the event's webhook deliveries too, so
    an item a poll would skip starts no run when it is pushed.
- **Two general additions to `rest`** came out of the first version, which polled the regular
  endpoint:
  - `maxItems` caps a poll's request at what the API answers at once, so a full page is known to
    be cut short and the timestamp it ends in waits whole for the next poll. A full page whose
    items all share one timestamp is an error, since asking again would get the same page.
  - `{{positionTimeMillis}}` renders the cursor with its milliseconds, for APIs that keep them.
- **Token refresh:** Exact's access tokens live ten minutes, and Exact refuses a refresh in the
  first 570 seconds. `rest` refreshes a token a minute before it expires, or a twentieth of its
  life when that is shorter: for Exact, at 570 seconds.
- **Peak:** 0.5 orders a second, since Exact allows 60 calls a minute per company.

`shopify-store-orders-to-exact-online` is the Shopify saga with it. The fake is
`internal/tools/fakeexact` (http://127.0.0.1:9890, client `exact-demo`, division 3191512). It
prints the first refresh token as `fakeqbo` does.

```sh
go build -o bin/fakeexact ./internal/tools/fakeexact
bin/fakeexact > exact.seed &
sed -i 's|https://start.exactonline.nl|http://127.0.0.1:9890|' my-catalog/connections/exact-online.yaml
export TURGON_TOKEN_KEYS="t1:$(openssl rand -base64 32)"
export TURGON_SECRET_EXACT_ONLINE_OAUTH="{\"clientId\":\"exact-demo\",\"clientSecret\":\"exact-demo-secret\",\"refreshToken\":\"$(cat exact.seed)\"}"
bin/turgon xref set --entity Customer --system shopify-store --source ada@example.com \
  --master 4b2fd0b1-3c8a-4b8e-9a3e-1d2c3b4a5f60
```

Measured against a Temporal 1.28 dev server, Postgres, `fakeshop` and `fakeexact`:
- **One refresh in all:** `turgon check` refreshed once and stored the sealed token (202 bytes
  under key `t1`). The worker used the stored access token.
- **Reads:** `get-customer` filters the accounts by ID and takes the first (`result:
  d.results.0`), so an account that does not exist is not found, rather than read as an empty one.
- **The order:** a 420.00 Shopify order became Exact sales order 1181 at 420, noted on the
  Shopify order as `ERP order 1181`.
- **The undo:** when Shopify refused the next note, the saga deleted that order, 1182.

#### Orders deleted in Exact: back to the Shopify order

`exact-online-deleted-orders-to-shopify-note` reacts to `SalesOrder.Deleted`. When a person deletes
in Exact an order the saga made, the Shopify order's note says so: `ERP order deleted in Exact
Online on 2026-11-10`. A deletion row names only the order's `OrderID`, so two general additions
connect it to the Shopify order:

- **A write can link what it made** (`link` on a write step). The saga's create records the cross-reference
  (`SalesOrder`, `exact-online`, the `OrderID` in its result) → the document's `shopifyId`. It
  does so after the write commits, or when a retry finds the write already done. The link is
  idempotent, and the verifier checks that a mapping sets the master field.
- **A resolve step can skip what it does not know** (`ifUnknown: skip`, exact strategy only).
  The deletion recipe resolves the deleted `OrderID` back to the Shopify order through that
  link. An order made in Exact by hand has no link, so its run ends without writing, with a
  reason (`RunResult.Skipped`) and no data steward.

- **The sweep:** Exact does not keep its record of deletions for ever, and a cursor can be reset.
  Every 6 hours, `SalesOrder.Deleted` looks up the orders Turgon linked, 20 at a time
  (`$filter=OrderID eq guid'…' or …`, `$select=OrderID`).
  - An order that is gone starts the event with `EntityType 32`, and `DeletedDate` set to when
    it was found gone.
  - A deletion read both ways starts one run (`EntityKey` is the order's ID).

Lines on `fakeexact`'s standard input act as a person in Exact: `delete <order number>` deletes a
sales order, and `delete-account <ID>` records an account's deletion.

```sh
touch exact.cmds && (tail -f exact.cmds | bin/fakeexact > exact.seed &)
bin/turgon compile -c my-catalog exact-online-deleted-orders-to-shopify-note -o deleted.json
bin/turgon run -s deleted.json &
echo "delete 5031" >> exact.cmds                                 # a person deletes the order
```

Measured against a Temporal 1.28 dev server, Postgres, `fakeshop` and `fakeexact`, with both
recipes running:
- **The link:** a 420.00 Shopify order became Exact order 5031, noted as `ERP order 5031`. The
  saga linked the order's `OrderID` to the Shopify order's ID.
- **The deletion:** a deleted account, then order 5031, were deleted in Exact. The account's
  row started no run. The order's started one run, which replaced the Shopify note with `ERP
  order deleted in Exact Online on 2026-11-10`.

### Odoo: quotations through the JSON-2 API

The `odoo` connector (`examples/connectors/odoo.yaml`) reaches Odoo 19 and later only through its
external JSON-2 API (`POST /json/2/<model>/<method>`, the method's arguments by name). It
authenticates with an API key as a bearer token, and sends `X-Odoo-Database` when the
connection names a database. Writes go through Odoo's ORM, so its constraints, computed fields,
access rights and chatter apply. The manifest prohibits Odoo's database and the deprecated
XML-RPC. As with `rest` and `sap-odata`, each Connection (`examples/connections/odoo-erp.yaml`)
declares what it uses:

- **Creating quotations:** one `create` with the order and its lines as one2many commands
  (`[0, 0, {...}]`).
  - **Field types:** values are converted by the types `fields_get` declares, so a mapping may
    hand over IDs and amounts as strings.
  - **Prices:** a line without a price is priced by Odoo's pricelist.
  - **Retries:** the idempotency key goes into `client_order_ref` (the Customer Reference), and
    a retried create finds the quotation by it instead of making a second.
- **Dry run:** `onchange`, as Odoo's web client computes a form before saving. Odoo prices the
  lines and totals the quotation, and stores nothing. The preview has `amount_untaxed` and each
  line's `price_subtotal`, so `checkAmount: { preview: record.amount_untaxed }` compares Odoo's
  pricing with the source's. `shopify-store-orders-to-odoo` does this.
- **Result:** the quotation's ID and number (`S00042`), which goes into the Shopify note.
- **Undo:** `action_cancel`, so the quotation stays visible as cancelled, or `unlink`. Either is
  confirmed by reading the quotation back. `action_cancel` is sent with the context
  `disable_cancel_warning`, so a quotation sent or confirmed in the meantime is cancelled rather
  than answered with Odoo's confirmation wizard. Any other answer that is an action fails the undo,
  naming it. A record deleted in the meantime counts as gone.
- **The reference field** must be a char field that holds the whole key. Odoo would cut a longer
  key, and the retry's lookup would then miss it. A mapped field missing from the payload is not
  sent, so Odoo's default applies.
- **Events:** changed records are read with `search_read` in `(write_date, id)` order. The cursor
  is both, so a poll may end inside a second and the next one reads the rest of it, however many
  records share it. A record younger than `settleSeconds` (60 by default) waits for a later
  poll: Odoo stamps `write_date` when its transaction starts, so a long transaction commits
  records stamped before others already read.
- **Reads:** `get-customer` reads a partner. A many2one field reads as its ID.
- **Check** signs in (`res.users/context_get`), reads every model's fields with `fields_get`,
  and counts its records, so a misspelled field, a missing app or a user without rights fails
  before the first order.
- **Discovery** reads `fields_get` for every model the connection uses. Its users are the
  operations and events, and a create's lines count as whole records. A field a module or
  Studio makes required is then reported as breaking the create.

Without a database, run the test fake:

```sh
go build -o bin/fakeodoo ./internal/tools/fakeodoo     # http://127.0.0.1:9850, API key odoo-demo
sed -i 's|https://acme.odoo.com|http://127.0.0.1:9850|' my-catalog/connections/odoo-erp.yaml
export TURGON_SECRET_ODOO_ERP_API_KEY=odoo-demo
bin/turgon xref set --entity Customer --system shopify-store --source ada@example.com --master 7
```

Measured against a Temporal 1.28 dev server, `fakeshop` and `fakeodoo`:
- **The order:** a 420.00 Shopify order was priced by Odoo's dry run at 420 (`amount_untaxed`),
  so it waited only as a high-risk write. Once approved, it became quotation S07040, and the
  Shopify order's note was set to `ERP order S07040`.
- **The undo:** when Shopify then refused a note (it required `tags`), the saga cancelled the next
  quotation, S07041, which reads back as `cancel`.
- **Drift:** after `require sale.order note` on the fake, the next `turgon discover` reported
  `BREAKING became-required sale.order.note; used by operation create-sales-order (writes)`.

#### Orders cancelled in Odoo: back to the Shopify order

`odoo-erp-cancelled-orders-to-shopify-note` reacts to `SalesOrder.Cancelled`: the orders in state
`cancel`, polled on `write_date` like `SalesOrder.Changed` (a domain, `[[state, "=", cancel]]`).
When a person cancels in Odoo a quotation the saga made, the Shopify order's note says so: `ERP
order S54210 cancelled in Odoo on 2026-11-11`. It works as the Exact Online recipe does:

- **The saga's write link** leads the cancelled order's ID back to its Shopify order.
- **`ifUnknown: skip`** ends the run without writing for an order made in Odoo by hand.
- **An order changed again once cancelled** is a new version of the event, and its run's write
  is a duplicate of the first (`ODOO-CANCELLED-{{ source.id }}`), so the note is written once.
- **The saga's own undo cancels the quotation too, and removes its link.** Its cancellation then
  ends without writing, rather than writing a note to the Shopify order whose refusal caused the
  undo.

- **Orders deleted in Odoo:** a quotation deleted, or an order cancelled and deleted before a
  poll read it, is gone from the search. Every 6 hours `SalesOrder.Cancelled` looks the orders
  Turgon linked up by ID (`search_read` on `[["id", "in", …]]`).
  - **One that is gone** starts the event as a cancellation (`missing: {state: cancel}`), dated
    when it was found gone.
  - **The note:** it has no number left to give, so `cancelled-sales-order-to-shopify-note`
    (1.1) leaves the number out: `ERP order cancelled in Odoo on 2026-12-02`.
  - **One note per order:** the event's own IDs name a version, so a sweep's run has its own
    ID. The recipe's idempotency key still keeps the order to one note.

`cancel <id>` on `fakeodoo`'s standard input cancels an order, as a person in Odoo would, and
`unlink <id>` deletes one.

Measured against a Temporal 1.28 dev server, Postgres, `fakeshop` and `fakeodoo`, with both
recipes running:
- **The link:** a 420.00 Shopify order became quotation S54210 (id 1), noted as `ERP order
  S54210`, and the saga linked it (`odoo-erp`, `1`) to the Shopify order.
- **The cancellation:** after `cancel 1`, one run started 65 seconds later, once the record had
  settled for its minute. It set the note to `ERP order S54210 cancelled in Odoo on 2026-11-11`.

The JSON-2 calls follow Odoo 19's documentation and are tested against the fake, not yet against
a real database. `onchange` is the method the web client uses, called with the order's values.

### SAP S/4HANA: sales orders through SAP's released APIs

The `sap-odata` connector reaches SAP S/4HANA (Cloud, and on-premise 1909 or later) only through
its released OData v2 APIs, the interfaces SAP sanctions for integration; the manifest prohibits
direct database access and ODP-RFC. Like `rest`, each Connection declares what it uses
(`examples/connections/s4-prod.yaml`):

- **Creates** send one deep insert, with the header and its items (`to_Item`). Values are converted
  to OData v2 types: ISO dates become `/Date(ms)/`, numbers become decimal strings.
- **Dry runs** go through the API's simulation service (`API_SALES_ORDER_SIMULATION_SRV`), which
  prices and checks the order without saving it. The approver sees SAP's own totals, not
  Turgon's guess.
- **No duplicates after a lost response.** The write's idempotency key goes into a reference
  property (`PurchaseOrderByCustomer`), and a create first looks for an order carrying it. A retry
  after a gateway timeout finds the order the first attempt made instead of creating a second.
- **Deletes** undo a create in a saga, with the order's ETag. SAP refuses once the order has
  follow-on documents, and the run then stops for a person.
- **Events** are entities polled on `LastChangeDateTime` with `$filter` and `$orderby`. As with
  Salesforce, a batch never ends inside a group of equal timestamps.
- **Reads** fetch one entity by key and return business names; they become agent tools.
- **Sessions:** modifying requests fetch and send SAP's CSRF token, and fetch a new one when the
  session expires. Authentication is a communication user (basic) or OAuth 2.0 client credentials.
- **Errors:** SAP's messages ("Sold-to party C-999 not maintained for sales area...") fail the
  step at once; throttling, locks and server errors are retried.

`turgon check` reads each service's `$metadata` and names every entity set or property that does
not exist. It also explains the fix for a service that is not activated or not in the
communication arrangement.

`shopify-store-orders-to-s4` is the Shopify saga with S/4HANA as the ERP. Without a system, run
the test fake of the three APIs:

```sh
go build -o bin/fakesap ./internal/tools/fakesap
touch sap.cmds && (tail -f sap.cmds | bin/fakesap -client 100 &)   # http://127.0.0.1:9600, TURGON_COMM / demo
sed -i 's|    baseURL: https://my300000-api.s4hana.cloud.sap|    baseURL: http://127.0.0.1:9600\n    client: "100"|' \
  my-catalog/connections/s4-prod.yaml                          # with the Shopify fake set up as above
bin/turgon compile -c my-catalog shopify-store-orders-to-s4 -o s4.json
export TURGON_SECRET_S4_PROD_COMM_USER=TURGON_COMM:demo
bin/turgon check -s s4.json                                     # services, entity sets, properties
bin/turgon xref set --entity Customer --system shopify-store --source lin@example.com --master 17100001
bin/turgon run -s s4.json &
echo "lin@example.com 420.00" >> shop.cmds
```

The approval shows SAP's simulated order. Once approved, the fake prints the new sales order, and
the Shopify order's note gets its number. The master ID of a customer is its ERP number, so a
shop customer already linked for another ERP (`ada@example.com` to ECC's 1001 above) is refused
by S/4HANA with `Sold-to party 1001 not maintained for sales area 1710 10 00`. The fake knows
C-100, C-200 and 17100001.

Measured against a Temporal 1.28 dev server and the fake: a Shopify order passed SAP's
simulation, was approved, and became sales order 35466650 for sold-to party 17100001; the
Shopify order's note was set to `ERP order 35466650`. As with NetSuite, SAP priced the order
from its own conditions (10.00 EUR), not the shop's 420.00. The run started without the Event
Mesh secret: secrets that only connector configuration uses (webhook signing secrets, an event
broker) may be unset. A missing one is recorded as absent, and if it is set later, secret
rotation notices it and reconnects.

**The shop's price, sent to SAP.** An item list can set each item's price with a manual pricing
element in the deep insert. It is configured as
`price: { navigation: to_PricingElement, conditionType: PPR0, rate: price, currency: currency }`,
which the S/4HANA connection now has.
- **Which condition type:** PPR0 is the manual price condition of S/4HANA Cloud's standard
  pricing procedure. Name the one your procedure lets users enter.
- **Which lines:** lines without a price are priced by SAP.
- **Where the price comes from:** the Shopify mapping (`shopify-rest-order-to-order` 1.1)
  carries each line's unit price.
- **Measured live:** a 420.00 shop order became sales order 37311640 at 420.00, with a `PPR0`
  element on its item. The amount check below found the totals in agreement.

**The ERP's price against the shop's.** A write step can compare its amount with the one the
target's dry run shows. It does so with
`checkAmount: { preview: record.TotalNetAmount, tolerance: 0.01 }`, as
`shopify-store-orders-to-s4` now does (and `salesforce-won-deals-to-ecc`, with
`preview: netValue` from ECC's pricing simulation).
- **When they differ by more than the tolerance** (a fraction of the amount; half a cent always
  agrees), the write waits for a person even if policy alone would let it through. The reason
  names both amounts, and the commit insists on the approval. The same holds when the dry run
  shows no amount at that path.
- **What is recorded:** the audit log gets `writeback.amount-mismatch`.
- **What `turgon verify` checks:** that the step simulates, on an interface that can.
- **Agents get the same check.** The agent write tool compiled from the step (`create_sales_order`)
  carries its `amount` and `checkAmount`, so an agent's request is weighed and checked as the
  recipe's write would be. When several recipes write through one tool, the strictest check
  applies. Live, an agent asking for a 420.00 order through `turgon mcp` was told
  `a person must approve this write ... (high-risk tool, the target's dry run shows 10.00 at
  record.TotalNetAmount, the source 420.00)`. Once approved, the order became sales order 37156280.
- **Measured live:** a 420.00 shop order that SAP priced at 10.00 asked for approval with
  `high-risk tool; the target's dry run shows 10.00 at record.TotalNetAmount, the source
  420.00`, as the notification's "Why approval". Once approved, it became sales order 36965750.

#### Orders rejected or deleted in S/4HANA: back to the Shopify order

Two recipes note on the Shopify order when the S/4HANA order the saga made ends:
`ERP order 69007540 rejected in SAP S/4HANA on 2026-12-10`, or `… deleted …`. They write with
the same idempotency key, `S4-ENDED-<order>`, so an order gets one note, the first.

- **Rejected:** `s4-prod-rejected-orders-to-shopify-note` polls `SalesOrder.Rejected`, the orders
  whose every item was rejected (`OverallSDDocumentRejectionSts eq 'C'`). That is how a person
  cancels an order in S/4HANA. With `start: now`, it reads from the recipe's first poll, not
  every order ever rejected.
- **Deleted:** `s4-prod-deleted-orders-to-shopify-note` takes the `SalesOrder.Deleted` business
  event from a queue of its own (`acme/s4/turgon/salesorders-deleted`).
  - The order is gone, so the event's data is the payload.
  - The subscription's new `id: SalesOrder` names the event by the order's number, not the
    message. The run is the order's, and the sweep starts no second one.
- **A sweep behind the queue:** a message is lost if the queue was not subscribed yet, was
  deleted, or set the message aside after its redelivery limit.
  - The `sap-odata` connector's new `sweeps` look up the linked orders every 6 hours, 50 at a
    time (`SalesOrder eq '…' or …`).
  - An order gone two rounds running starts the event, with `deletedAt`.
  - An answer with a `__next` page fails the pass.
  - Only a subscription with an `id` can be swept.
- **The saga's own undo** deletes its order, and removes the order's link first, so that run ends
  without writing.
- **The mapping:** `s4-ended-order-to-sales-order` reads all three shapes, and
  `ended-sales-order-to-shopify-note` writes the note.
- **The fake:** `saptest` has `Reject` and `Remove`, and answers `or` filters. `fakesap -mesh`
  publishes deletions to their own queue. On its standard input, `reject <order>`,
  `delete <order>` and `lose <order>` (deleted, its event lost) do what a person would.

Measured against a Temporal dev server, Postgres, `fakeshop` and `fakesap -mesh`, with the saga,
both recipes and `every: 1m`. Four Shopify orders became sales orders 69007540 to 69007543:
- **Rejected:** 69007540 was rejected, and its note said so.
- **Rejected, then deleted:** 69007543 was rejected and then deleted. It kept its one `rejected`
  note.
- **Deleted:** 69007541 was deleted, and its note came 11 seconds later, from the business event.
- **Deleted, event lost:** 69007542 was deleted with its event lost. The sweep found it at its
  second round, 121 seconds later.
- **Sweep status:** `turgon sweeps` showed 0 pending and 3 started.
- **Metrics:** the worker's `/metrics` had `turgon_sweep_passes_total{result="ok"} 4`, 8 records
  asked about and 1 found.

### SAP ECC: BAPIs from a Camel/Java connector

Connectors with `runtime: camel-java` run outside the Go worker, in a sidecar container next to it,
and the worker drives them over the **connector protocol** (`proto/turgon/connector/v1`, gRPC on a
Unix socket in a volume only the pod mounts). The worker keeps everything that governs a write:
policy, approval, idempotency records, the rate governor and circuit breaker, audit, sagas. The
connector only talks to its system. So a connector can be written in the language its system needs,
and SAP ECC's RFC needs SAP JCo, which exists only for Java.

The protocol mirrors the worker's connector interfaces:

| Call | What it does |
|---|---|
| `Describe` | Names the connector, its version and capabilities |
| `Configure` | Binds an endpoint's compiled configuration and resolved secrets to an instance. A rotated secret configures a new one. |
| `Simulate`, `Commit`, `Confirm` | The write's dry run, the write, and reading it back |
| `Read`, `Poll`, `Export`, `Check` | Reads, polled events, exports and connection checks |
| `Stream` | Events the system pushes. The worker acknowledges each batch once its inbox holds it, and only then does the connector confirm the batch to the system |
| `Discover` | What the system holds, for the metadata graph (`turgon discover`) |
| `Receive` | Verifies one webhook delivery and returns its events. `Configure` lists the events an instance takes by webhook, and why any configured one cannot be (a signing secret that is not set) |

Errors are status codes:

| Status | Meaning |
|---|---|
| `INVALID_ARGUMENT` | The payload is invalid |
| `FAILED_PRECONDITION` | The system refused the write |
| `NOT_FOUND` | The record is not there |
| `UNIMPLEMENTED` | The connector does not do this |
| `PERMISSION_DENIED` | A webhook delivery's signature is missing, wrong or expired: the provider gets 401 |
| `ABORTED` | The sidecar restarted: the worker configures the instance again and repeats the call |
| Anything else | Transient: the call is retried |

`connectors/` holds the Java side (Gradle, Java 21):

- `sdk` serves the protocol. A connector implements `Connector` and `Endpoint`, or extends
  `CamelEndpoint`, whose operations are Camel routes (`direct:<operation>`). The sidecar finds it
  with `ServiceLoader`.
- `sap-ecc` is SAP ECC 6.0 through BAPIs (`examples/connectors/sap-ecc.yaml`):
  - **create-sales-order** calls `BAPI_SALESORDER_CREATEFROMDAT2`, with `TESTRUN` for the preview.
    The idempotency key is the purchase order number, so a retried create finds the order with
    `BAPI_SALESORDER_GETLIST` instead of making a second. The create and `BAPI_TRANSACTION_COMMIT`
    run in one SAP session. The order is confirmed with `BAPI_SALESORDER_GETSTATUS`. With
    `priceCondition: PR00`, each line that carries a `price` adds a row to
    `ORDER_CONDITIONS_IN`: that manual condition, its value, the item and the order's currency.
    SAP then keeps the source's price. Lines without one are priced by SAP's pricing procedure.
    The condition must be one users may enter by hand; the fake ECC takes `PR00` and refuses
    others, as SAP does.
  - **Pricing in the dry run:** with `simulatePricing: true` (as in `ecc-prod`), the preview also
    calls `BAPI_SALESORDER_SIMULATE` and shows SAP's `netValue` (the items' `NET_VALUE1`) and
    `currency`. `salesforce-won-deals-to-ecc` checks it against the deal's amount
    (`checkAmount: { preview: netValue, tolerance: 0.01 }`), so a deal priced off SAP's price
    list waits for a person. The simulation takes no manual conditions, so it cannot be combined
    with `priceCondition` itself, but both can be set (as in `ecc-prod`): the order keeps the
    source's prices, and the preview shows SAP's own price as `netValue` and what the order will
    be worth as `manualValue` (each manual price times its quantity, plus SAP's net value for
    the lines without one). `shopify-store-orders-to-ecc` (version 1.1) sends the shop's prices
    and checks its subtotal against SAP's (`checkAmount: { preview: netValue, tolerance: 0.01 }`),
    so an order discounted in the shop, or priced off an outdated price list, waits for a person.
  - **Currency and quantities in the dry run:** the order's `currency` goes into the simulation's
    header. If SAP still prices in another currency (the customer's), the preview shows that
    `currency` and a `pricingNote` instead of a `netValue`, so the check asks a person rather
    than compare amounts in two currencies. Items priced in different currencies are refused.
    `ORDER_ITEMS_IN`'s `REQ_QTY` is sent with its three implied decimals (`2000` for two units),
    and a quantity with more than three decimals is refused instead of rounded. The field names
    follow SAP's interface documentation; they are tested against the fake ECC, not yet a real
    system. Discovery then also reads the simulation's interface and structures
    (`BAPISDHEAD`, `BAPIITEMIN`, `BAPIPARTNR`, `BAPIITEMEX`) and records the fields
    create-sales-order fills and reads back, so drift in them is reported with that user. With
    `priceCondition`, it reads `BAPICOND` too, for the conditions the create fills.
  - **Measured live:** against a Temporal 1.28 dev server, the fake Salesforce and the demo
    sidecar. A 100.00 deal for one M-1 (100.00 in SAP) waited only as a high-risk write, and once
    approved became order 0000012000. A 7800.00 deal for the same line also gave the reason
    `the target's dry run shows 100.00 at netValue, the source 7800.00`.
  - **cancel-sales-order** is its compensation. It deletes the order through
    `BAPI_SALESORDER_CHANGE`, which SAP refuses once there is a delivery.
  - **get-customer** calls `BAPI_CUSTOMER_GETDETAIL2`.
  - **update-sales-order** sets an order's credit status as SAP lets an integration set one: as
    its delivery block. `review` sets `creditBlock` (`01` by default); `approved` clears that
    block and leaves any other. It goes through `BAPI_SALESORDER_CHANGE`, with `SIMULATION` for
    the preview. The block it replaced, read with `BAPISDORDER_GETDETAILEDLIST`, is kept in the
    result. Its compensation **restore-sales-order** puts that block back, unless the order's
    block changed since. This is what `credit-check`'s proposals do in `eu-distributor-core`.
  - **Events** are the IDocs ECC sends, or change pointers the connector polls (see below).
  - **Messages:** SAP's `RETURN` messages become the rejection's reason, such as
    `V1 462: Sold-to party 0000001002 is blocked for sales`.
- `sap-ecc-fake` is an in-memory ECC for tests and demos. It follows SAP's rules where they matter:
  an order is kept only if committed in the same session, and a test run saves nothing. A saved
  order is confirmed with an ORDRSP IDoc, which is sent again until accepted, as SM58 does. Saved
  and deleted orders and changed customers write change pointers. It is never part of the
  production image.

JCo is SAP's to license, so the connector calls it by reflection and the image does not carry it.
Download SAP Java Connector 3.1 from the SAP Support Portal and mount `sapjco3.jar` and
`libsapjco3.so` at `/opt/turgon/lib`. Without them, configuring the endpoint fails with that
instruction. The connection (`examples/connections/ecc-prod.yaml`) holds the RFC destination
(`ashost`, `sysnr`, `client`), the sales area and the order type. The secret is the RFC user,
`user:password`. The recipe is `salesforce-won-deals-to-ecc`: a won deal becomes an ECC order,
whose number is written back to the opportunity; if that fails, the order is deleted again.

```sh
make connectors                                                 # Java tests, then Go drives the sidecar
connectors/sap-ecc-fake/build/install/turgon-connector-sap-ecc-demo/bin/turgon-connector-sap-ecc-demo &
#   listens on unix:///var/run/turgon/connectors/sap-ecc.sock (TURGON_CONNECTOR_LISTEN to change)
export TURGON_CONNECTORS=sap-ecc=unix:///var/run/turgon/connectors/sap-ecc.sock
export TURGON_SECRET_SAP_ECC_PROD=TURGON:demo TURGON_SECRET_SALESFORCE_PROD_JWT="$(cat sf.creds)"
bin/turgon compile -c examples salesforce-won-deals-to-ecc -o ecc.json
bin/turgon check -s ecc.json                    # the sidecar, RFC_PING, each BAPI, the sales area
bin/turgon xref set --entity Customer --system salesforce-prod --source 001000000000001AAA --master 1000
bin/turgon run -s ecc.json &
echo "001000000000001AAA 7800" >> sf.cmds       # approve: an ECC order, its number on the opportunity
echo "reject 006000000000002AAA" >> sf.cmds     # the next deal's write-back fails...
echo "001000000000001AAA 900" >> sf.cmds        # ...and the saga deletes its ECC order
```

#### ECC events: IDocs over tRFC

ECC pushes events the standard way, as outbound IDocs. For example, output BA00 sends an order
confirmation (ORDRSP, basic type ORDERS05) when an order is saved. The connector receives them
as a server program registered at the SAP gateway.

On the ECC side:
1. In SM59, create an RFC destination of type T with *Registered Server Program* set to the
   connection's `progid`.
2. In WE21, create a tRFC port on that destination.
3. In WE20, create a partner profile for the receiving logical system, with outbound parameters for
   the message types.
4. Allow the program in the gateway's `reginfo`.

On the Turgon side, the connection maps message types to events:

```yaml
config:
  idoc:
    server: { gwhost: ecc.acme.internal, gwserv: sapgw00, progid: TURGON_IDOC, connectionCount: 2 }
    events:
      SalesOrder.Created: { messageTypes: [ORDRSP], idocTypes: [ORDERS05] }
```

The program is registered only while a worker holds the event's subscription; one worker holds it
at a time. Each IDoc travels like this:

1. SAP sends it over tRFC.
2. The sidecar passes it to the worker over `Stream`.
3. The worker stores it in its Postgres inbox and acknowledges.
4. Only then does the sidecar confirm the transaction to SAP.

The sidecar keeps nothing. If the worker is away, or cannot store the IDoc, the transaction fails
and SAP sends it again (SM58: set the destination's tRFC options to retry). The inbox drops an
IDoc it already has, by sender and IDoc number. IDocs of message types no event takes are accepted
and dropped.

Fields come from SAP's own segment definitions (`IDOCTYPE_READ_COMPLETE`, read once per IDoc type).
The event is the control record and the segments as a tree, which a mapping reads with JSONata:

```json
{"idoc": {"docnum": "0000000000004711", "mestyp": "ORDRSP", "idoctyp": "ORDERS05", "sndprn": "ECCCLNT100"},
 "segments": [{"segment": "E1EDK01", "fields": {"CURCY": "EUR", "BELNR": "0000012000"}, "segments": []},
              {"segment": "E1EDP01", "fields": {"POSEX": "000010", "MENGE": "2"},
               "segments": [{"segment": "E1EDP19", "fields": {"QUALF": "002", "IDTNR": "M-7"}}]}]}
```

The example recipe is `ecc-orders-to-erp`, with mapping `ecc-order-confirmation-to-sales-order`:
an order saved in ECC becomes an order in the warehouse ERP database. Run it next to
`salesforce-won-deals-to-ecc`, with both workers on the same sidecar. A won deal becomes an ECC
order, and the fake ECC confirms it with an ORDRSP IDoc, which then reaches the ERP. Stop the
second worker and the IDoc waits in the fake's SM58 queue until the worker is back.

#### ECC events: change pointers, polled

Where SAP cannot send IDocs to Turgon (no RFC destination, no partner profile), changes are polled
from change pointers. SAP writes one per changed field of an object whose message type is active.
Give Turgon its own message type, such as `ZTURGON_DEBMAS` as a copy of `DEBMAS`:
- **BD50** activates it;
- **BD52** names the fields of object class `DEBI` it tracks;
- **BD61** switches change pointers on.

Turgon never marks pointers processed, so distribution with BD21 is not disturbed. Clean old pointers
up with BD22 as usual.

```yaml
config:
  changePointers:
    settleSeconds: 60       # how old a pointer must be before it is read
    events:
      Customer.Changed: { messageType: ZTURGON_DEBMAS, record: get-customer }
```

- **Reading:** pointers are read from `BDCP2` with `RFC_READ_TABLE`, and the cursor is the
  pointer's number (`CPIDENT`). `RFC_READ_TABLE` does not sort and cuts at its row count. So a
  read that comes back full is narrowed until a whole range fits, and only a range read in full
  moves the cursor.
- **Settling:** a pointer younger than `settleSeconds` waits, and so does every pointer after it.
  A number drawn by a slower transaction that commits later is then not passed over.
- **Events:** an event is one change document's pointers. `record` adds the object as
  `get-customer` reads it, or `null` once it is deleted:

```json
{"messageType": "ZTURGON_DEBMAS", "objectClass": "DEBI", "objectId": "0000001000",
 "changeNumber": "0000000042", "changedAt": "2026-10-29T12:00:00Z", "user": "JDOE",
 "changes": [{"table": "KNA1", "key": "1000000001000", "field": "NAME1", "kind": "U"}],
 "record": {"id": "0000001000", "name": "Ada Lovelace AG", "city": "Berlin", "country": "DE"}}
```

`turgon check` reads `BDCP2` once, which proves the RFC user's table authorization
(`S_TABU_NAM`), and names any of its fields the release lacks.

#### Orders deleted or rejected in ECC: back to the Shopify order

`shopify-store-orders-to-ecc` is the Shopify saga with SAP ECC as the ERP.
- Each Shopify order becomes an ECC order through BAPIs: test run first, then approved.
- The order's key is the purchase order number, so a retried create finds its order.
- The order is linked to its Shopify order (write link), and its number is noted on it.
- If the note fails, the order is deleted again.

`ecc-prod-ended-orders-to-shopify-note` notes on the Shopify order when that order is deleted, or
has every item rejected, in ECC: `ERP order 0000012000 rejected in SAP ECC on 2026-12-10`.

- **The event:** `SalesOrder.Ended: { messageType: ZTURGON_ORDERS, ended: true }`.
  - It reads the change pointers of a copy of the order message type (object class
    `VERKBELEG`).
  - For each change document, it reads the order's status from `VBUK` (`RFC_READ_TABLE`): no row
    means `deleted`, `ABSTK = C` (every item rejected) means `rejected`.
  - Other changes, such as saving or blocking an order, are read past.
- **Read past, not read again:** the connector protocol's `Event` has a new `skip`. A poll whose
  last changes end nothing returns one skip at their position, and the worker moves its cursor
  there. Without it, a long run of ordinary changes would be read again on every poll.
- **One event per order and outcome:** the event's ID is `VERKBELEG:<order>:<outcome>`, so later
  changes to an order already rejected start no second run. Earlier changes of an order read in
  the same poll make one event.
- **Authorizations:** the RFC user also reads `VBUK` (`S_TABU_NAM`). `turgon check` reads it
  once.
- **The connector:** `sap-ecc` 0.5.5.
- **The fake:** `sap-ecc-fake` answers `VBUK`, and has `rejectOrder` and `deleteOrder`. For demos,
  with `TURGON_FAKE_ECC_COMMANDS` naming a file, the sidecar follows its lines `reject <order>`
  and `delete <order>`, as a person would in VA02.

Measured against a Temporal dev server, Postgres, `fakeshop` and the demo sidecar
(`TURGON_FAKE_ECC_COMMANDS`), with `settleSeconds: 0`:
- **The orders:** three Shopify orders became ECC orders 0000012000 to 0000012002. The changes that
  saved them were read past, with no run started.
- **Rejected and deleted:** 0000012000 was rejected and 0000012001 deleted. Three seconds later
  the Shopify notes read `ERP order 0000012000 rejected in SAP ECC on 2026-12-10` and `… 0000012001
  deleted …`.
- **The runs:** `VERKBELEG:0000012000:rejected` and `VERKBELEG:0000012001:deleted`.

In the Helm chart, `connectors.sidecars` adds a connector's container to every worker and agent pod,
with the socket volume and `TURGON_CONNECTORS`. With the operator, its Integrations get it too.

```yaml
connectors:
  sidecars:
    - name: sap-ecc
      image: { repository: ghcr.io/<owner>/turgon-connector-sap-ecc }
      volumes: [{ name: sapjco, persistentVolumeClaim: { claimName: sapjco } }]
      volumeMounts: [{ name: sapjco, mountPath: /opt/turgon/lib, readOnly: true }]
```

#### Business events through SAP Event Mesh

S/4HANA publishes business events, such as `sap.s4.beh.salesorder.v1.SalesOrder.Created.v1`, to
SAP Event Mesh: in S/4HANA Cloud through communication scenario SAP_COM_0092, on premise through
an event channel (`/IWXBE/CONFIG`). A connection can take them from an Event Mesh queue instead of
polling. The events arrive in seconds, and no port is opened: Turgon only calls out, to the
instance's REST messaging API.

```yaml
events:
  - { name: SalesOrder.Created, entity: SalesOrder, interface: event-mesh }
config:
  eventMesh:                                  # from the instance's service key
    url: https://enterprise-messaging-pubsub.cfapps.eu10.hana.ondemand.com   # messaging, protocol httprest: uri
    tokenURL: https://acme.authentication.eu10.hana.ondemand.com/oauth/token # oa2.tokenendpoint
    secretRef: openbao://s4-prod/event-mesh   # the oa2 section as it stands: {"clientid", "clientsecret", ...}
  subscriptions:
    SalesOrder.Created:
      queue: acme/s4/turgon/salesorders       # subscribed to .../ce/sap/s4/beh/salesorder/v1/SalesOrder/Created/v1
      types: [sap.s4.beh.salesorder.v1.SalesOrder.Created.v1]   # or a prefix: sap.s4.beh.salesorder.v1.*
      match: { SalesOrderType: OR }
      read: { service: API_SALES_ORDER_SRV, entitySet: A_SalesOrder, key: SalesOrder, expand: [to_Item] }
```

- **Nothing is lost.**
  - Each message is taken with QoS 1 and acknowledged only after its event is stored in
    Turgon's inbox.
  - If a worker stops between the two, Event Mesh delivers the message again, and the inbox
    recognizes its CloudEvent ID.
  - While no worker runs, events wait on the queue.
  - A message that cannot be read (not a CloudEvent) is left unacknowledged. Give the queue a
    dead message queue and a redelivery limit, so such a message is set aside.
- **The payload.**
  - An S/4HANA event carries only the object's key and a few fields. With `read`, the payload
    is the object as the OData API reads it now, with the items. An object that was deleted
    keeps the event's data.
  - The event's `id`, `type`, `source` and `time` are under `cloudEvent`.
  - Other types on the queue are acknowledged and dropped.
- **One consumer per queue.** Workers take the same lock as for Salesforce subscriptions: one
  consumes and the others stand by.
- **Throughput.** Messages are taken one at a time. Against the local fakes, 50 orders were
  stored in 0.8 s; with real network round trips, expect roughly 5 to 20 events a second per
  queue.
- **Credentials.** The instance's OAuth client is sent in the token request's form, because
  XSUAA takes Basic credentials as they stand and its client IDs contain `!` and `|`. Only a
  deployment whose flows take events from Event Mesh needs it: one that only writes to SAP
  (`shopify-store-orders-to-s4`) runs without it.
- **`turgon check`** signs in to the instance. Queues cannot be inspected without taking their
  messages, so a missing queue shows when the subscription opens (`404 ... is there a queue
  acme/s4/turgon/salesorders on the instance?`).

`s4-sales-orders-to-dynamics` uses it: an order created in SAP (by inside sales, EDI, or another
flow) becomes a Dynamics 365 sales order for the customer's account. The SAP customer number is
linked to the account once, by a data steward (resolve `exact`). With `-mesh`, the SAP fake also
runs a fake Event Mesh instance and publishes its sales order events to the queue:

```sh
touch sap.cmds && (tail -f sap.cmds | bin/fakesap -client 100 -mesh 127.0.0.1:9601 &)
sed -i 's|https://enterprise-messaging-pubsub.cfapps.eu10.hana.ondemand.com|http://127.0.0.1:9601|;
        s|https://acme.authentication.eu10.hana.ondemand.com/oauth/token|http://127.0.0.1:9601/oauth/token|' \
  my-catalog/connections/s4-prod.yaml                          # with S/4HANA and Dynamics set up as above
bin/turgon compile -c my-catalog s4-sales-orders-to-dynamics -o s4dv.json
export TURGON_SECRET_S4_PROD_EVENT_MESH='{"clientid":"sb-turgon!b1|xbem-service-broker!b2","clientsecret":"demo"}'
bin/turgon xref set --entity Customer --system s4-prod --source C-100 --master 6a1c0e2f-8b3d-4f5a-9c7e-1d2b3a4c5e6f
bin/turgon run -s s4dv.json & bin/turgon run -s s4dv.json &   # one consumes, one stands by
echo "order C-100 M-2 4" >> sap.cmds                           # an order entered in SAP: the run starts at once
```

### Power BI: rows in a push dataset, from the Camel/Java sidecar

`powerbi-export` is the second Camel/Java connector (`connectors/powerbi-export`), built like
`sap-ecc` and run in the same kind of sidecar. It adds rows to Power BI push datasets through the
REST API, signed in as a Microsoft Entra service principal (client credentials). The connection
(`examples/connections/powerbi-sales.yaml`) holds the tenant, the app's client ID, the workspace
and the dataset. The secret is the client secret. The tenant must allow service principals to use
Power BI APIs, and the app must be a Member or Contributor of the workspace.

Power BI does not list a push dataset's columns, so the connection declares each table's columns
and types (`Int64`, `Double`, `Decimal`, `Boolean`, `DateTime`, `String`). Rows are checked and
converted against them before anything is sent; the same check is the dry run. A row with an
unknown column or a value of the wrong type is invalid and is not retried. Pushes go in batches of
10,000 rows, Power BI's limit per request. Throttling (429) and Power BI's own failures are
retried by the worker. So are refused credentials and access, which recover once the secret is
rotated or the access granted.

| Operation | What it does |
|---|---|
| `push-rows` | Adds a row (the payload), or `{"table": ..., "rows": [...]}` |
| `reverse-rows` | `push-rows`' compensation: adds each pushed row again with the table's `reverse.negate` columns negated and `reverse.set` applied |
| `delete-rows` | Empties a table; it cannot be undone, so no recipe step may use it |

Power BI deletes all of a table's rows or none, so a failed run cannot take back the rows it
pushed. It reverses them instead, the way a ledger reverses a booking, so the table's sums are
what they were. Power BI also cannot tell a retried push from a new one. The worker never repeats
a write that succeeded, but one that failed in flight may still have added its rows. So the
table's `key` column carries each row's idempotency key (`SHOP-2001`, `SHOP-2001#reversed`), and
reports can count each row once.

```yaml
config:
  tenant: 7f3c2a1e-0b6d-4e2f-9c1a-5d8e4b3f2a10
  clientId: 2b9e6d4c-8a1f-4c3e-b5d7-0e9f1a2c3b4d
  workspace: 5c1d9e8f-3a2b-4c6d-8e0f-1a2b3c4d5e6f
  dataset: 9a8b7c6d-5e4f-4a3b-2c1d-0e9f8a7b6c5d
  tables:
    SalesOrders:
      columns: { OrderId: String, OrderDate: DateTime, NetValue: Double, Lines: Int64, Reversal: Boolean, TurgonKey: String }
      key: TurgonKey
      reverse: { negate: [NetValue, Lines], set: { Reversal: true } }
```

The dataset can also be named instead (`datasetName: Turgon Sales`), and found by its name in
the workspace. With `create: true`, the connector creates the push dataset if it is not there,
and adds any configured tables it lacks:
- **When:** only on the first write. `turgon check` and dry runs create nothing; the check says
  what the first write will create.
- **Schema:** the configured tables and column types, with `retention: none` (default) or
  `basicFIFO`, under which Power BI keeps the newest 200,000 rows.
- **Several workers:** two workers creating the same name at once each make one, but both then
  write to the same dataset, the one with the lowest ID.
- **Existing tables:** a table that already exists is left as it is, since Power BI does not list
  a push dataset's columns to compare.

Columns are added or removed with `updateTables: true` (connector 1.3), with or without
`create`:
- **What it does:** the first write sets each configured table that exists to the configured
  columns, through Push Datasets - PutTable. A column added to the config is added to the table,
  and one taken out is removed.
- **What `turgon check` shows:** each such table, saying the first write will set its columns.
  The check itself changes nothing.
- **Existing rows:** Microsoft's reference does not say what happens to the rows already in the
  table. Try it on a copy of the dataset first. In the fake, the rows stay.
- **Turning it off:** take the option out again once the change is made, so a later edit to the
  config does not change the table by accident.

Measured end to end against a Temporal 1.28 dev server, with the sidecar and the fake: the
connection named `datasetName: Turgon Sales Live` with `create: true`. `turgon check` said the
first write would create the dataset. A web-shop order put in the outbox then started its run,
whose push created the dataset (`basicFIFO`) and added the row keyed `SHOP-2001`.

The recipe `shop-orders-to-powerbi` adds each new web-shop order to the sales dataset, with the
mapping `sales-order-to-sales-row`. Without Power BI, run the fake (`connectors/powerbi-fake`).
It signs in like Entra, answers like the push dataset API, and shows the rows it holds at
`/fake/tables/<table>/rows`:

```sh
make connectors                                                  # also builds the connector and the fake
connectors/powerbi-fake/build/install/turgon-fake-powerbi/bin/turgon-fake-powerbi --port 9400 \
  --tenant 7f3c2a1e-0b6d-4e2f-9c1a-5d8e4b3f2a10 --client-id 2b9e6d4c-8a1f-4c3e-b5d7-0e9f1a2c3b4d \
  --client-secret s3cret --workspace 5c1d9e8f-3a2b-4c6d-8e0f-1a2b3c4d5e6f --dataset 9a8b7c6d-5e4f-4a3b-2c1d-0e9f8a7b6c5d \
  --table SalesOrders=OrderId,Customer,OrderDate,NetValue,Currency,Lines,Source,Reversal,TurgonKey &
TURGON_CONNECTOR_LISTEN=unix:///tmp/powerbi-export.sock \
  connectors/powerbi-export/build/install/turgon-connector-powerbi-export/bin/turgon-connector-powerbi-export &
cp -r examples my-catalog && sed -i 's|^  config:$|  config:\n    authority: http://127.0.0.1:9400\n    api: http://127.0.0.1:9400|' \
  my-catalog/connections/powerbi-sales.yaml
export TURGON_CONNECTORS=powerbi-export=unix:///tmp/powerbi-export.sock TURGON_SECRET_POWERBI_SALES_CLIENT_SECRET=s3cret
bin/turgon compile -c my-catalog shop-orders-to-powerbi -o powerbi.json
bin/turgon check -s powerbi.json        # the sidecar, the sign-in, the push dataset, each table and its reversal
bin/turgon run -s powerbi.json &        # then add an order to shop.outbox as in the prototype flow
curl -s localhost:9400/fake/tables/SalesOrders/rows
```

In the Helm chart, add it to `connectors.sidecars` with the image
`ghcr.io/<owner>/turgon-connector-powerbi-export`, and allow egress to `login.microsoftonline.com`
and `api.powerbi.com`.

### Shopify through the GraphQL Admin API, from the Camel/Java sidecar

Shopify treats its REST Admin API as legacy and requires the GraphQL Admin API of new apps. The
`shopify` connector (`connectors/shopify`) is the third Camel/Java connector, and uses GraphQL
only. It gives orders and customers in the shape of Shopify's webhooks and REST resources
(`admin_graphql_api_id`, `created_at`, `subtotal_price`, `line_items`). So a mapping written for an
`orders/create` webhook, or for the `rest` connection `shopify-store`, reads them unchanged.

| | What it does |
|---|---|
| `Order.Created` | New orders, polled in ID order (`orders(sortKey: ID, query: "id:>N")`); the cursor is the order's numeric ID |
| `get-order`, `get-customer` | Read by number or GID |
| `update-order` | Sets an order's `note` and `tags` (`orderUpdate`), previewed as current and proposed values; its result keeps what it replaced |
| `restore-order` | `update-order`'s compensation: puts the replaced values back |

The connection (`examples/connections/shopify-admin.yaml`) names the store's `myshopify.com`
domain and the API version. The secret is the app's Admin API access token, with the scopes
`read_orders`, `write_orders` and `read_customers`. `turgon check` reports:
- the store the token belongs to;
- the granted scopes, naming any that are missing;
- the API version. Shopify supports each version for a year, then answers with the oldest one it
  still supports, and the check says so.

Shopify answers most failures with HTTP 200 and a list of errors:
- **Throttled queries** (the API's cost limit) are retried by the worker.
- **A missing scope** is not, because retrying cannot grant it.
- **A user error on an update**, such as an archived order, rejects the write, and the saga
  compensates.

Discovery reads `Order` and `Customer` from the store's schema by GraphQL introspection.

`Order.Created` also arrives by Shopify's `orders/create` webhook, verified by
`X-Shopify-Hmac-Sha256` with the app's client secret (`webhook.secretRef` in the connection) and
keyed by the order's GID, as polled. Point the store's webhook subscription at
`/webhooks/shopify-admin/Order.Created` on a worker run with `--webhook-listen`.

The recipe `shopify-admin-orders-to-erp` is the Shopify saga through GraphQL. Each new order becomes
an ERP sales order once a person approves it, and the ERP number is written into the order's note.
If Shopify refuses the note, the ERP order is cancelled. Without a store, run the fake
(`connectors/shopify-fake`). It holds one store's orders, checks the token and the scopes like
Shopify, and adds orders at `/fake/orders`:

```sh
make connectors                                              # also builds the connector and the fake
connectors/shopify-fake/build/install/turgon-fake-shopify/bin/turgon-fake-shopify --port 9500 --token shpat_demo &
TURGON_CONNECTOR_LISTEN=unix:///tmp/shopify.sock connectors/shopify/build/install/turgon-connector-shopify/bin/turgon-connector-shopify &
cp -r examples my-catalog && sed -i 's|^  config:$|  config:\n    url: http://127.0.0.1:9500|' my-catalog/connections/shopify-admin.yaml
export TURGON_CONNECTORS=shopify=unix:///tmp/shopify.sock TURGON_SECRET_SHOPIFY_ADMIN_TOKEN=shpat_demo
export TURGON_SECRET_ERP_DB_DSN=$TURGON_DATABASE_URL         # the ERP schema from the prototype flow
bin/turgon compile -c my-catalog shopify-admin-orders-to-erp -o shopify-admin.json
bin/turgon check -s shopify-admin.json                       # the sidecar, the store, the API version, the scopes
bin/turgon xref set --entity Customer --system shopify-admin --source ada@example.com --master C-100
bin/turgon run -s shopify-admin.json &
curl -s -XPOST localhost:9500/fake/orders -d '{"email": "ada@example.com", "currency": "EUR", "subtotal": "349.90",
  "line_items": [{"sku": "M-7", "quantity": 2, "price": "174.95"}]}'
bin/turgon pending 'shopify-admin-orders-to-erp/gid://shopify/Order/5600000000001'
bin/turgon approve 'shopify-admin-orders-to-erp/gid://shopify/Order/5600000000001' --by you@example.com
curl -s localhost:9500/fake/orders/5600000000001             # "note": "ERP order <number>"
```

`POST /fake/reject-update?order=<id>` makes the next update of an order fail, and the saga then
cancels its ERP order. In the Helm chart, add the connector to `connectors.sidecars` with the image
`ghcr.io/<owner>/turgon-connector-shopify`, and allow egress to the store.

Measured end to end the same way (Temporal 1.28 dev server, sidecar and fake, a worker with
`--webhook-listen`):
- **Approved order:** an `orders/create` delivery signed with the app's client secret started its
  run, which waited for approval. After `turgon approve`, the ERP order was created, and the
  Shopify order's note became `ERP order 2`.
- **Forged delivery:** a delivery with a wrong signature got 401.
- **Compensation:** with `/fake/reject-update` set for a second order, Shopify refused the note,
  and the saga cancelled that ERP order (`status = cancelled`). Temporal shows that run as failed.

### Magento and Salesforce Commerce Cloud: more shops, the same sagas

Orders from Magento 2 (Adobe Commerce) and Salesforce Commerce Cloud run the same sagas as
Shopify's: mapped to a sales order, the customer matched, written to the ERP with a dry run and
approval, and a note written back on the shop's order with the ERP's number.

- **Magento** (`examples/connections/magento-store.yaml`): the REST API with an integration's
  bearer token. Orders are polled with `searchCriteria` after the last `entity_id`; the note is
  an order comment, withdrawn if a later write fails.
- **Commerce Cloud** (`examples/connections/commerce-cloud-store.yaml`): the OCAPI Data API,
  signed in through Account Manager (client credentials). Orders are searched by creation date;
  the note is an order note, deleted by its ID if a later write fails.

Recipes: each shop's orders go to NetSuite, SAP S/4HANA, Business Central, Odoo and Dynamics
AX (`magento-store-orders-to-<erp>`, `commerce-cloud-orders-to-<erp>`, with `netsuite`, `s4`,
`business-central`, `odoo`, `dynamics-ax`), and Magento's to IBM i (`magento-store-orders-to-ibmi`). The rest connector's operations take `withParams`: a write
whose system answers with a bare value (Magento's `true`) hands its undo the request's
parameters as well, so the undo knows which order it was. Both are tested against fakes
(`go run ./internal/tools/fakemagento`, `./internal/tools/fakesfcc`), not yet real stores.

### Dynamics NAV and AX 2012: on-premise Dynamics

- **NAV** (2017 and later, `examples/connections/dynamics-nav.yaml`): the OData V4 web
  services a NAV server publishes, with the service user's basic credentials. A sales order is
  created with its lines in one deep insert, found again by `External_Document_No` on a retry,
  and deleted by its key (with `If-Match`) to undo it. Recipe: `shopify-store-orders-to-dynamics-nav`.
- **AX 2012** (`examples/connections/dynamics-ax-prod.yaml`): the AIF `SalesOrderService`
  over SOAP, from the Camel/Java `dynamics-ax` connector (`connectors/dynamics-ax`). A create
  first looks for an order with the same `PurchOrderFormNum` (the idempotency key; a longer key,
  or one with characters AX's query ranges read as operators, becomes a safe prefix and a hash). An
  AIF fault with validation messages comes back as a refusal with AX's infolog; one without (AOS
  busy, a deadlock) is retried. Deleting an order already gone succeeds, so a retried undo does too. Recipe:
  `shopify-store-orders-to-dynamics-ax`.

Both are tested against fakes (`connectors/dynamics-ax-fake` for AIF), not yet real servers.

### Mainframes: z/OS CICS and IBM i programs, called with their copybooks

The Camel/Java `mainframe` connector (`connectors/mainframe`, `examples/connectors/mainframe.yaml`)
calls COBOL and RPG programs with the records their copybooks describe. Each connection names
its programs and pastes their copybooks as they sit in the PDS or source file: the connector
encodes each record in EBCDIC (the connection's code page: IBM037, IBM280 Italian...), with
zoned and packed (COMP-3) decimals, binary (COMP), `OCCURS` and `REDEFINES`.

- **z/OS** (`examples/connections/zos-cics.yaml`): CICS programs through IBM MQ's DPL bridge
  (the program name, then its COMMAREA), the reply correlated by message ID. IMS transactions go
  through the OTMA bridge the same way.
- **IBM i** (`examples/connections/ibmi-erp.yaml`): a data queue pair. Turgon puts a 16-byte
  correlation key, the 10-character program name, a deadline and the record on the request
  queue; the dispatcher job `TURGONDSP` (RPG, in `connectors/mainframe/ibmi`, with `TURGONSET`
  to create the queues and submit it) calls the program and answers on the keyed reply queue,
  drops requests past their deadline, and answers `TURGONERR` when a program fails, which Turgon
  retries. The program answers in its parameter, so its reply cannot be longer than its request.

A write's idempotency key goes into the program's `keyField` (the program must find an order it
already made with it), a read's ID into its `idField`, and the program's return code maps to
success, refusal (with its message field) or not found. The connector checks these fields exist
where it puts or reads them: `keyField` must be text of at least 12 characters, and a longer key
is cut with a hash of the whole key, so a retry still finds its order. Copybooks may be fixed
format (sequence numbers) or free format, indented as they like; `OCCURS ... DEPENDING ON`,
`SIGN SEPARATE` and `SYNCHRONIZED` are refused rather than laid out wrong, and so are text the
code page cannot hold and a list or object given for a single field. MQ requests expire with the
call's timeout, so a CICS program does not run after Turgon gave up on it; a failed connection is
opened again on the next call. On IBM i, the dispatcher drops requests past their deadline. IBM MQ's Jakarta Messaging classes and
JTOpen (jt400) are IBM's to license and are mounted into the sidecar. For tests and demos,
`TURGON_MAINFRAME_TRANSPORT=fake` swaps the transport for a fake mainframe
(`connectors/mainframe-fake`). Recipes: `shopify-store-orders-to-zos-cics` and
`magento-store-orders-to-ibmi`. Changes to Db2 tables are read by change capture (Debezium).

### Company systems: databases, file exchanges, TeamSystem and Zucchetti

Large companies' own systems are usually reached through their database or through files they
exchange, rather than a public API. Two generic connectors cover both, and the console's
Connect a system offers them in its *Databases and files* and *HR and payroll* groups.

**The `sql` connector** (`pkg/connector/sqldb`) reads and writes SQL Server, Oracle,
MySQL/MariaDB and PostgreSQL databases; the secret is the driver's connection string.
- **Writes**: insert, update or a stored procedure call on configured tables. An insert is
  idempotent by its key column: a retried insert returns the row its first try wrote. A dry run
  writes in a transaction and rolls it back, so the database's own constraints and triggers
  judge every write. Data and constraint errors (by SQLSTATE or the vendor's error number) are
  invalid writes, not retried.
- **Events**: new rows of a table or view, read past an increasing integer column (an identity,
  a sequence, SQL Server's `rowversion` cast to `bigint`, or a view exposing one).
- **Safety**: table, view, procedure and column names must be plain identifiers, checked when
  the connector starts; every value is a bound parameter; amounts travel as exact decimal text.
- **Tested** against PostgreSQL and MariaDB (CI runs both); SQL Server and Oracle are covered by
  the SQL each is sent, not yet by a run against the databases themselves.

**The `files` connector** (`pkg/connector/files`) exchanges CSV files through a folder, local
or over SFTP.
- **Reading**: each new file is one event with all its rows, read once it has stopped changing
  (`settle`, default 10 s) and never moved or deleted. Delimiter, header and UTF-8 or
  Windows-1252 encoding are set per event. A file up to 32 MiB as an event (`maxEventBytes`, at
  most 64 MiB) is one run; a larger one is refused by name with what to do, rather than retried
  forever and blocking the files after it. With `split: N`, a file becomes one event per N rows
  (`part`, `parts`, `totalRows` in each), up to 999 parts, each its own run. A poll reads every
file of the same millisecond together, even past its limit, so a part is never left behind
between two polls; a file that shows up later with the same modification time as files already
read is not read (give files distinct times, or put them in place with a rename). If a run of
a millisecond could not start, the next poll reads that millisecond's parts again (same IDs, so
none starts twice), and a part is not lost if a file of it was rewritten meanwhile.
- **Writing**: one file per record, named after its key, written under a temporary name and
  then put in place, so a receiving system never reads half a file; a retry that finds the same
  file returns it, and other content under that name is refused.
- **SFTP**: the server's host key is required and checked on every connection; the secret is
  the user's password or private key.

**TeamSystem Enterprise** (`examples/connections/teamsystem-enterprise.yaml`) goes through its
Web API with the REST connector: the environment in the mandatory `Authorization-Scope` header
and the company as a query parameter on every call (the connection's new `query` setting). The
API needs licence module 4520, enabled by a certified TeamSystem partner. TeamSystem's API
reference is not public: the journal entry paths and fields are written to its conventions and
must be checked against your installation (the fake, `rest/tsetest`, implements them as
written). A posted entry is reversed, never deleted, as a saga's undo.

TeamSystem's **customers** are polled by their last change (`Customer.Changed`, one event per
change). `teamsystem-customers-to-dynamics` keeps each customer's account in Dynamics 365 up to
date: the account is upserted by its account number (an alternate key to define in Dataverse),
so a customer sent twice is still one account. Its undo deactivates the account, never deletes
it.

**ERP customers to the CRM.** `s4-customers-to-salesforce` does the same from SAP S/4HANA:
customers created or changed arrive as business partner events through Event Mesh, the customer
master is read with the event, and the Salesforce account is upserted by the External ID field
`ERP_Customer_Number__c`. The Salesforce connector's new `upsert` action keeps what it replaced:
undoing it puts the old values back, or deletes the account if it created it. Both flows were
run end to end with the worker, Temporal and Postgres against the fakes: a new customer became
one account, and a later change updated that same account.

**Infor M3** (`examples/connections/infor-m3.yaml`) is reached through the ION API with a backend
service account (the REST connector's new `oauth2-password` auth; the `.ionapi` file's ci, cs,
saak and sask are the secret) and M3's MI transactions. Customers are added with `CRS610MI/Add`,
fields sent as query parameters (`bodyFormat: query`); M3 answers a refused transaction with 200
and an `errorMessage`, which `errorField` turns into a refusal. Every query is for company 100
(`OACONO`, `UHCONO`): change it to yours. A retried add finds the customer
with `GetBasicData`; the undo blocks it (status 90), but never a customer it found already
there. Customer orders take several transactions, which the REST connector's `steps` run in
order, each able to use what the earlier ones returned (`{{steps.head.ORNO}}`), one call per
line with `forEach`: `OIS100MI/AddBatchHead` with the write's key as the order's reference,
`AddBatchLine` for each line, then `Confirm`. A retry finds a confirmed order by its reference
(`EXPORTMI`, which M3 limits to the reference's 20 characters: the connection keeps the key's
last 18 and a `~2` suffix on a second attempt); a step that fails leaves an unconfirmed batch
order, listed in OIS275. The undo
deletes the order. `salesforce-won-deals-to-m3` is the won-deal saga with M3. **Sage X3** (`examples/connections/sage-x3.yaml`)
goes through the SData REST API of a folder: sales orders carry the write's key in their customer
reference, which a retry finds them by, and are deleted as the undo. `salesforce-won-deals-to-sage-x3`
is the won-deal saga with X3 as the ERP. Both are written to the systems' public conventions and
tested against fakes (`rest/m3test`, `rest/x3test`, and `bin/fakem3` for demos): the URLs,
transactions and field names are to be checked against your tenant or folder. Measured live with
the worker, Temporal and Postgres: a won deal became M3 customer order 1000000002 after approval,
and its number was written back to the opportunity.

**ERP invoices to the CRM.** `teamsystem-invoices-to-salesforce` polls TeamSystem's posted sales
invoices by their last change (`Invoice.Changed`) and upserts each as a Salesforce `Invoice__c`
record by its number (`ERP_Invoice_Number__c`), linked to the customer's account through the
account's ERP number (`Account__r.ERP_Customer_Number__c`: Salesforce finds the account; an
unknown number is refused). Salesforce cannot address an external ID containing "/", so
`FV2026/0042` is matched as `FV2026-0042` and kept as printed in `Name`. Live: the invoice was
created on the account, and paying it in TeamSystem updated the same record to Paid. The undo
of such an upsert puts back the fields it changed, the account link included.

Two more ERPs send their invoices to Salesforce the same way: `sage-x3-invoices-to-salesforce`
reads X3's `SINVOICE` by its last update (`UPDDATTIM`), and `m3-invoices-to-salesforce` reads M3's
invoice header (`OINVOH`) with `EXPORTMI`. EXPORTMI returns each row as one padded string in no
order: the REST connector's `columns` option names its fields (`field`, `separator`, `names`),
trims them, and the rows are then sorted by position. An invoicing batch stamps many invoices
with the same change time (in milliseconds): a poll cut short by its limit stops before that
time rather than inside it, as it does for timestamps (this holds for any number position that
is not the item's own ID). The X3 recipe is held for review on
purpose: its paid/open rule (`STA = 3`) depends on how the folder is set up. And
`teamsystem-invoices-to-dynamics` upserts TeamSystem's invoices into Dynamics 365 as an
`acme_erpinvoice` row by its number, bound to the account by its account number
(`acme_Account@odata.bind`); an unknown account is refused, and the undo deactivates the row.
Because that upsert cannot tell a new row from an updated one, undoing an update deactivates
the invoice too.

**SAP S/4HANA and Business Central invoices** go to both CRMs:
- `s4-invoices-to-salesforce` and `s4-invoices-to-dynamics` read S/4HANA's billing documents
  (`API_BILLING_DOCUMENT_SRV`, type F2, communication scenario SAP_COM_0120) by their last
  change. The total is net plus tax, and a cancelled invoice (VF11) is marked Cancelled. A
  billing document has no due date (that is in accounting), so the CRM keeps its own.
- `business-central-invoices-to-salesforce` and `business-central-invoices-to-dynamics` read
  Business Central's posted sales invoices (`salesInvoices`) by `lastModifiedDateTime`. Paying
  or cancelling one is a change; their statuses map to Open, Paid and Cancelled.

The CRM's status field needs a Cancelled value. All four are tested against fakes (`saptest`,
`bctest`).

**Fields a mapping leaves out are left alone.** A Salesforce write sets only the fields the
mapped record has: a source without due dates no longer clears the one Salesforce keeps. A field
mapped to null still clears it.

**Zucchetti** publishes no public REST API for HR or payroll, so Turgon reads what HR Infinity
installations allow: a read-only view over its database for hires (`zucchetti-hr`, through
`sql`), and the accounting export each payroll run writes to an SFTP folder
(`zucchetti-payroll`, through `files`). Two recipes use them:
- `zucchetti-payroll-to-teamsystem-journal`: each payroll run's export becomes one journal
  entry in TeamSystem Enterprise, amounts converted from the Italian format (`1.125.000,50`) to
  exact decimals, posted once by the export's name, each posting approved by a person.
- `zucchetti-hires-to-company-db`: each hire is added to the employee register in the company's
  own database.

Both were run end to end with the worker, Temporal and Postgres: the payroll export (Windows-1252,
three accounts) was posted as a balanced entry after approval, and the hires view on MariaDB
filled the register on Postgres, a later hire alone on the next poll.

### C++ connectors: the protocol's server in `connectors-cpp`

Teams whose integration code is C or C++ (a vendor's C API, a mainframe gateway, the SAP NetWeaver
RFC SDK) write a connector against `connectors-cpp/sdk` instead of Java. The SDK serves the same
gRPC protocol as the Java one (`proto/turgon/connector/v1/connector.proto`): a connector
implements `turgon::Connector` and `turgon::Endpoint` (`Commit` is required; `Simulate`, `Confirm`,
`Read`, `Poll`, `Stream`, `Receive`, `Export`, `Discover` and `Check` are optional) and calls
`turgon::Serve(connector, turgon::OptionsFromEnv())`.

- **Transport:** a Unix socket by default (`TURGON_CONNECTOR_LISTEN`, mode 0660); TCP only with
  `TURGON_CONNECTOR_TOKEN`, compared in constant time. SIGTERM drains and stops.
- **Errors:** connector code throws `Invalid`, `Rejected`, `NotFound`, `Unsupported` or
  `Unauthenticated`; JSON errors, `std::invalid_argument` and `std::out_of_range` are invalid
  input too, so the worker does not retry them. Any other exception is transient. Only the SDK
  answers "not configured", so the worker reconfigures a restarted sidecar and repeats the call.
- **Numbers:** a JSON number with more than 15 significant digits is refused rather than
  rounded through a `double`; send such amounts as strings.
- **Streams:** an event counts as delivered only once the worker acknowledged it.

`connectors-cpp/file-ledger` is the reference connector (`examples/connectors/file-ledger.yaml`,
runtime `cpp`): `append` writes a JSON line to a ledger file, idempotent by its key; `get` reads
one; `Appended` events are positioned by line number. Build with CMake (gRPC, protobuf,
nlohmann-json, OpenSSL and GoogleTest from the distribution):

```sh
cmake -S connectors-cpp -B connectors-cpp/build -G Ninja && cmake --build connectors-cpp/build
ctest --test-dir connectors-cpp/build
TURGON_TEST_CONNECTOR_FILE_LEDGER=$PWD/connectors-cpp/build/turgon-connector-file-ledger \
  go test ./pkg/connector/remote -run TestCppSidecar
```

The engine stays Go: its work is waiting on ERPs, Temporal and Postgres, where C++ would add
risk and no speed. C++ is for connectors, where it reaches code Java and Go cannot.

### Legacy code: from source to a draft connection, or to a connector

`turgon legacy` reads legacy source and drafts how Turgon connects to it. Everything it writes
is a draft for a person.

```sh
# Programs and copybooks in, a mainframe connection, mappings and a report out.
turgon legacy analyze ./src --system zos-orders --transport mq --out drafts
# With Claude naming the operations and drafting mappings (origin ai: they wait for review).
turgon legacy analyze ./src --system zos-orders --out drafts --ai
# Or another agent: here a model served by Ollama in your own network.
turgon legacy analyze ./src --system zos-orders --out drafts --agents deploy/legacy/agents.yaml --agent local-qwen
# A program no transport can call: its logic as a Java connector module, with tests.
turgon legacy translate ./src --program PRICECALC --out connectors/legacy-pricecalc --ai
# The same tools for other AI agents (Copilot, Cursor, Claude Code...): MCP on stdio.
turgon legacy serve
```

- **analyze** reads COBOL programs (`.cbl`), copy members (`.cpy`), SQL DDL and RPG. For each
  program it finds its interface record (the LINKAGE SECTION, `COPY` members resolved), whether
  it is called by CICS or by `CALL`, whether it writes, the tables it uses, and the fields that
  look like its key, ID and return code. It drafts a `mainframe` connection for the programs a
  transport can call, with their own copybooks, and `REPORT.md`: batch programs, programs whose
  names are too long for CICS (8 characters) or IBM i (10), writes with no field to find a retry
  by, and tables with their keys for change capture.
- **translate** writes a connector module: the program's record (its copybook, checked by the
  mainframe connector's codec), its logic in `Program.run`, JUnit cases and `REVIEW.md`, a
  checklist for the reviewer. Without `--ai` the logic stays as a comment to translate by hand.
  Nothing is deployed: a person reviews it, adds it to `connectors/settings.gradle.kts` and
  builds it. `connectors/legacy-pricecalc` is what it writes for the sample program in
  `pkg/legacy/testdata`, built and tested in CI.
- **In the console**, the **Legacy code** page does the same: an operator uploads the sources
  and gets the programs found, the connection and the report. With `turgon console --legacy-ai`
  (Claude) or `--legacy-agents FILE` (any of the agents below) the operator picks an agent from
  a menu, which says where the sources go: to which provider and host, or that they stay in your
  network. The agent proposes mappings, and a data steward approves or rejects each proposed field and
  downloads the mapping with the approved fields marked: only a mapping the console drafted,
  unchanged (it signs its drafts; replicas sharing `TURGON_CONSOLE_SESSION_KEY` accept each
  other's). **Translate** on a program shows the module `turgon legacy translate` writes, its
  tests and review checklist, and downloads it as a zip. Uploads, translations and reviews go to
  the audit log, which records the sources being sent (`legacy.sent-to-agent`: the agent, its
  provider, model and host) before they leave.
- **`--ai`** sends the programs' source to the Claude API (Claude Opus 5.5) with the
  environment's credentials (`ant auth login`, or `ANTHROPIC_API_KEY`). **`--agents FILE`**
  (or `TURGON_LEGACY_AGENTS`) lists other agents, and `--agent NAME` picks one
  (`deploy/legacy/agents.yaml` shows each kind):

  | provider | what | credentials |
  |---|---|---|
  | `anthropic` | Claude on the Claude API | `ANTHROPIC_API_KEY` or `ant auth login` |
  | `openai` | any OpenAI-compatible server with structured outputs: OpenAI, Mistral, and models in your own network with vLLM or Ollama (`private: true`) | `apiKeyEnv`, or none |
  | `azure-openai` | Azure OpenAI (`baseURL` is the resource's endpoint) | `apiKeyEnv` (sent as `api-key`) |
  | `gemini` | Gemini with a Google AI Studio key | `apiKeyEnv` |
  | `vertex` | Gemini on Vertex AI (`project`, `location`) | Google Cloud application default credentials |
  | `bedrock` | Amazon Bedrock's Converse API (`region`); the model must support tool use | the environment's AWS credentials |

  Keys are never in the file: `apiKeyEnv` names the variable holding one. A plain-`http`
  `baseURL` is accepted only for an agent marked `private`. Every agent answers through a
  strict JSON schema (a strict tool, `response_format` `json_schema`, Gemini's response schema,
  or a Bedrock tool); mappings it proposes carry origin `ai`, so the verifier queues them for
  review; translations list what they could not follow.
- **Output tokens**: `maxTokens` caps an agent's answers. Unset, Claude (on the Claude API or
  Bedrock) gets 16000 and the other providers their own default, since models' caps differ and
  Bedrock refuses a request asking for more than a model allows; raise it if translations come
  back cut short.
- **Before go-live**, `turgon legacy check-agents --agents FILE` (and `--ai` for Claude) asks
  each agent what Turgon would: to propose the sample program ORDCRT's mappings and to translate
  the sample PRICECALC. Only Turgon's own samples are sent, with the agents' real credentials.
  It checks the answers are usable (the program asked about, mappings that compile, a module that
  can be written) and exits non-zero if an agent fails or cannot be opened.
- **The AI agents page** in the console lists the agents it was started with: where each sends
  sources, where its credentials come from, and its last test. An agent whose key is not set is
  listed as unavailable instead of stopping the console. Operators test an agent (the same check)
  and turn one off with a reason, kept in Postgres; an agent turned off is neither offered on the
  Legacy code page nor accepted from the API. Tests and changes are audited
  (`legacy.agent-checked`, `legacy.agent-state`).
- **Deploying them**: the Helm chart takes `console.legacyAgents` (`claude`, `agents` as in an
  agents file, and `existingSecret` with their keys; a key in values is refused), rendered to a
  ConfigMap the console reads at start. On the appliance, copy
  `/etc/turgon/legacy-agents.yaml.example`, set `TURGON_LEGACY_AGENTS` and the keys in
  `turgon.env`.
- **`turgon legacy serve`** offers `legacy_analyze` and `legacy_translate` to other AI agents,
  which are then the ones reading the programs. Without `--listen` it speaks MCP on stdin and
  stdout, for an agent that starts it as a local tool (calls are audited as the local user, to
  `--audit-log`); with `--listen` it serves MCP over HTTP and A2A at `/a2a` (agent card at
  `/a2a/.well-known/agent-card.json`) to agents authenticated as `turgon mcp`'s are. The agent
  calls `legacy_analyze` to get the programs, their records and logic and the drafted connection,
  then again with its `suggestions` (operations and field mappings, checked against the programs
  and compiled as JSONata) to get the mappings drafted; `legacy_translate` gives the scaffold and
  then, with its `translation`, the module with its test cases. Nothing is saved or deployed.

### Webhooks: events in seconds, polling as the safety net

Turgon runs next to the customer's systems, often where nothing may connect in, so events are
polled by default. Where the provider can reach a worker, an event can also arrive by webhook:
the connection's event gets a `webhook` block (`examples/connections/stripe-billing.yaml`,
`shopify-store.yaml`) and workers run with `--webhook-listen`. The Camel/Java connectors `shopify`
and `stripe` take a `webhook` block in their config too (`shopify-admin.yaml`,
`stripe-invoicing.yaml`) and verify the signatures in the sidecar. Then:

- **Deliveries are verified** before anything is stored: Stripe's `Stripe-Signature`
  (timestamped, so old deliveries cannot be replayed), Shopify's `X-Shopify-Hmac-Sha256`, or
  any HMAC-SHA256 of the body in a header (hex or base64, with a prefix such as `sha256=`).
  The signing secret is its own secret reference (`turgon secrets` lists it). Forged or
  expired deliveries get 401; bodies are capped at 4 MiB.
- **A delivery is stored before it is acknowledged**, in an inbox table in Turgon's database,
  so an acknowledged event is never lost; if storing fails the provider is told to retry. The
  dispatcher is woken and the run starts at once (6 ms after the delivery, in the demo below).
- **Polling reconciles.** Every `--reconcile` (5 minutes by default) the event is also polled,
  into the same inbox, to catch deliveries the provider gave up on. The inbox keeps each
  event ID once, so an event that arrives both ways, or is redelivered, starts one run, and a
  run that ended (an approval that was rejected) is never started again.
- **A change is its own event.** Feeds of changed records (Odoo, Salesforce and SAP OData
  polling, and REST events whose `position` is another field than their `id`) name each event
  by the record and its change, as `42@1762369200`. A record changed again after its first run
  starts a new run, even when that run succeeded or its approval was rejected; the same change
  read twice still starts one. REST takes `versioned: false` to keep the ID alone, and a
  versioned event's webhook items must carry the position field.
  - **Writes stay idempotent by their own keys.** A run for a later change that writes under
    the same `idempotencyKey` (`{{ source.Id }}`) finds the earlier write and does not write
    again, nor ask anyone to approve it.
  - **Writes that should follow every change** need a key that names the change, such as
    `{{ source.Id }}-{{ source.SystemModstamp }}`.
  - **One request per write.** While a write waits for approval, a later change's run for
    the same write (same target, operation and `idempotencyKey`) does not ask again:
    - It waits on the open request, which lists it as a newer change (`waiting` in
      `turgon pending`, "Newer changes" in the console). Its approvers are told
      (`approval.newer-change`), with the fields that differ and the amount before and after.
      Measured live with the signed JSON webhook: a deal won at 7800 sent `approval.pending`. Its
      correction sent `approval.newer-change` with `Amount: 7800.00 → 7500.00` and
      `Changed: netValue`, linking the waiting request. Rejecting that request sent a new
      `approval.pending` at 7500.
    - Approving makes the waiting run's write a duplicate.
    - Rejecting wakes it to ask with its own data, so a corrected deal is what the approver sees
      next.
    - The ledger of open requests is `turgon_approvals`, in Turgon's database. A request whose run
      ended without closing it expires an hour after that run's approval timeout.
    - **Orphaned requests:** `turgon approvals` lists the open requests with the run holding each,
      its status and the runs waiting on it. A request whose run ended without closing it
      (terminated from Temporal, say) is marked orphaned.
      - `turgon approvals release WRITE --holder RUN --note WHY` releases one and wakes its
        waiters, newest first. The console's Approvals page lists the orphaned ones and does the
        same for operators.
      - A release is recorded in the audit log (`approval.released`) before it happens. If it
        then fails (another run took the request over meanwhile), `approval.release-failed`
        follows, so the log never shows a release that did not happen.
      - It is refused while the holding run still runs, since its approver decides it, and when
        Temporal cannot say whether it runs. Such a request is listed as `unknown`, not
        orphaned.
      - Measured live: a deal's request was held by a run terminated from Temporal, with its
        correction waiting on it. Releasing it woke the correction, which asked at 7500; once
        approved there was one order of 7500 and no request left.
    - Measured live with `fakesf`:
      - A deal won at 7800 asked. Its correction to 7500 waited, listed on the request. Rejecting
        it made the 7500 run ask, and approving that made one order of 7500.
      - A deal won at 1200 and changed to 1250 asked once. After the approval, the 1250 run found
        both writes done, and there was one order.
  - **A filter keeps a recipe's own write-back from coming back.**
    `salesforce-prod` polls won deals with `ERP_Order_Number__c = null`, so the ERP number the
    recipe writes back is not read as one more change.
  - **Measured live** against a Temporal 1.28 dev server and `fakesf`, whose
    `amount <OpportunityId> <Amount>` changes a deal:
    - A won deal's approval was rejected. Its corrected amount started a new run, which was
      approved and made one ERP order.
    - With the filter, later changes started nothing.
    - Without it, two later changes each started a run. Each run recorded two
      `writeback.duplicate` and ended without asking anyone, and there was still one order.
- A worker without `--webhook-listen` polls as before and needs no signing secret. A worker with
  it refuses to start while a configured signing secret is not set, and names it.

```sh
bin/turgon compile -c my-catalog stripe-payments-to-erp -o stripe.json   # as above
export TURGON_SECRET_STRIPE_BILLING_WEBHOOK_SECRET=whsec_demo
bin/turgon run -s stripe.json --webhook-listen 127.0.0.1:8082 --reconcile 30s &
touch stripe.cmds && (tail -f stripe.cmds | bin/fakestripe -webhook-url \
  http://127.0.0.1:8082/webhooks/stripe-billing/Invoice.Paid -webhook-secret whsec_demo &)
echo "cus_ada 49.90" >> stripe.cmds            # delivered: the run starts at once
echo "cus_ada 12.00 nohook" >> stripe.cmds     # never delivered: the next reconcile finds it
```

In Kubernetes, `workers.webhooks.enabled` opens the port on each worker behind a Service, and
`workers.webhooks.ingress` routes exactly the webhook paths of each spec's webhook events.

Each spec runs on its own Temporal task queue (`turgon-<spec name>`), so workers for different
specs can share a cluster.

### Postgres change capture: events without an outbox

An event can also be read from the database's write-ahead log, so the application needs no
outbox: every committed insert, update or delete of a table is an event. The connection names
the table under `changes` and gives the event the `logical-replication` interface
(`examples/connections/shop-db.yaml`, recipe `shop-order-rows-to-erp`):

```yaml
events:
  - { name: Order.Placed, entity: Order, interface: logical-replication }
config:
  changes:
    Order.Placed: { table: shop.orders, operations: [insert] }   # also update, delete
```

- **Built into Postgres.** The worker reads the log with the `pgoutput` plugin that ships with
  Postgres 10+, over an ordinary connection. It needs no Debezium, no Kafka and no extension.
  The database needs `wal_level = logical` and a user with the `REPLICATION` attribute;
  `turgon check` tests both and says how to fix them.
- **One publication and one slot per event.** They are named `turgon_<event>` and created on
  the first poll. The publication holds only the table and the event's operations. Turgon
  refuses to publish updates or deletes of a table without a primary key or replica
  identity, because Postgres would then reject the application's own updates.
- **Commit order, no loss, no duplicates.** Events come in commit order: a transaction that
  wrote first but committed last comes last, and is not skipped. The slot is only peeked.
  It advances to what the dispatcher has confirmed, so a worker killed mid-transaction reads
  the rest of it again, and the run IDs start each run once.
  Several workers can poll the same slot: while one reads it, the others wait their turn.
- **Payload.** The payload is the row as JSON: numbers, booleans and `jsonb` keep their
  types, and timestamps are RFC 3339. A delete carries the replica identity, which by default
  is the primary key.
- **The log it holds.** A slot keeps write-ahead log until it advances. Turgon also releases it
  when the table is quiet but the database is busy.
  `turgon_cdc_retained_wal_bytes` shows what each slot holds, and the chart alerts above
  `monitoring.rules.cdcRetainedWALMiB` (4 GiB). Set `max_slot_wal_keep_size` so that a stopped
  worker cannot fill the disk. Drop the slot of an event you no longer use.

```sh
psql "$DB" -c "ALTER SYSTEM SET wal_level = logical"      # then restart Postgres
bin/turgon compile -c examples shop-order-rows-to-erp -o cdc.json
bin/turgon check -s cdc.json                               # wal_level, REPLICATION, the table
bin/turgon run -s cdc.json &
psql "$DB" -c "insert into shop.orders (order_number, total, currency, customer, items)
  values (3001, 349.90, 'eur', '{\"email\": \"ada@example.com\"}', '[{\"sku\": \"M-7\", \"qty\": 1}]')"
bin/turgon pending shop-order-rows-to-erp/000000002DCB2480.1   # run ID: commit LSN.change
```

### Metadata graph: what each system holds, and what changed

`turgon discover` asks each endpoint's connector what the system holds, and keeps it in Turgon's
database as a snapshot. The connectors read it from the system's own catalog:

| Connector | Objects | From |
|---|---|---|
| `postgres` | tables and views, with columns, types, lengths, NOT NULL, primary and foreign keys, comments | `pg_catalog`, resolved like the connector's queries (`search_path`) |
| `salesforce` | sObjects, with fields, types, lengths, required, field-level security, lookups | the REST API's `describe` |
| `sap-odata` | entity sets, with properties, keys, `MaxLength`, `sap:label`, `sap:creatable`/`updatable`, navigation targets | each service's `$metadata` |
| `sap-ecc` | BAPI interfaces, the dictionary structures the BAPIs take, IDoc segments | `RFC_GET_FUNCTION_INTERFACE`, `DDIF_FIELDINFO_GET`, `IDOCTYPE_READ_COMPLETE` |
| `debezium` | each captured table, with its columns' Connect types (`decimal(12,2)`, `Date`, `Json`), optional or not, defaults, the key, and, with Debezium's `column.propagate.source.type`, the database's own type and length | the newest change on each topic: its Kafka Connect schema, or its values when schemas are off |
| `rest` with `openapi` | each event's list items, each read's record, each write's request body, with types and formats, maximum lengths, required and read-only properties | the API's OpenAPI 3 description (JSON or YAML) |
| `rest` without one | each event's list items, and the records each read and write targets, sampled | one page of the event's list request; a GET of a resource no event lists; one whole record, by a sampled ID |
| `postgres` outbox | each outbox event's payload, sampled | the latest 500 outbox rows |
| `powerbi-export` | each table of the push dataset, with the columns and types its connection declares (Power BI does not list them) | the dataset's tables in the REST API |
| `shopify` | `Order` and `Customer`, with each field's type and whether it is non-null | the GraphQL Admin API's introspection |

A REST connection's `openapi` names the API's OpenAPI 3 description, such as Stripe's
`https://raw.githubusercontent.com/stripe/openapi/master/openapi/spec3.json`. Each event, read and
write is matched to its operation by method and path, `{{orderId}}` to `{order_id}`, with or without
the server's base path. A schema the description names becomes an object of that name (`invoice`,
`event`); an inline one is named after its request. A write counts as a user of every property of
its request body, so a property the API makes required breaks it, marked **(writes)**. Against
Stripe's published description, with a version served locally that removed `invoice.amount_paid`
and required `description` on an invoice update:

```
BREAKING became-required POST /v1/invoices/{invoice} request.description; used by operation link-invoice (writes)
BREAKING field-removed invoice.amount_paid (was integer); used by operation get-invoice
```

Without a description, the resource of a read or a write is its path without its templated
segments and format extension (`/orders/{{orderId}}.json` is `/orders`).
- **Sampling:** the resource is sampled from the event that lists it, or else from a GET of the
  collection (`/tickets`, whose first array is the records), when the API answers one.
- **Whole records:** a read, or an update's `capture`, also reads one whole record by a sampled
  item's ID, since lists often abbreviate records.
- **Uses:** each field a write sends counts as used by it. So when the records stop having one, it
  is reported as not seen, with the operation, marked **(writes)**. That is a warning, not a
  break: a sample cannot tell a removed field from one that happened to be empty.
- **Not seen:** a field something uses that no sampled record has is listed as `NOT SEEN`, not
  `MISSING`, and does not fail `--fail-on-breaking`. Against the fake store, `get-order`'s
  `financial_status` and `total_price` were listed this way, since the fake's orders lack them.
- **Required fields:** records cannot show which fields a write must send. The API's refusal of a
  write can show it, so `turgon discover` reads the failed writes of the last 30 days from the
  audit log (`writeback.failed`). Answers of 400 or 422 that name a missing field mark that field
  required in the object the operation writes.
  - **Shapes understood:** problem details' `invalid-params` (RFC 9457), Stripe's `error.param`,
    a field-to-messages map (`{"errors": {"email": ["can't be blank"]}}`, as Rails APIs such as
    Shopify's answer), JSON:API error pointers, lists of errors naming their field, and messages
    such as `Missing required param: email`.
  - **What you see:** the next discovery reports the field as `became-required`, or as a required
    `field-added`, with the refused operation and its date. The change is breaking for every
    operation that creates those records, not only the refused one, so the other flows are warned
    before they fail too.
  - **How long it lasts:** the field stays required in later snapshots, because a sample can never
    show that it stopped being required.

Measured against a Temporal 1.28 dev server with `shopify-store-orders-to-s4`, the S/4HANA fake
and the Shopify fake:
- A first order went through, and `turgon discover --endpoint shopify-store` stored a snapshot.
- `echo "require tags" >> shop.cmds` made the fake refuse order updates without `tags`, answering
  `422 {"errors":{"tags":["can't be blank"]}}`.
- The next order's run created the S/4HANA order, had its note update refused, and compensated by
  deleting the S/4HANA order.
- The next discovery reported
  `BREAKING field-added Order.Created.tags (required: operation update-order was refused without it on 2026-11-01); used by operation update-order (writes)`,
  and `--fail-on-breaking` exited non-zero. The discovery after that found the snapshot unchanged.

`turgon discover --catalog` (`-c`) also counts the mappings of every recipe in a catalog, compiled
or not, and so does the console. A recipe waiting for mapping review does not compile yet, but its
mappings read fields all the same.

An API without a schema, or a JSON payload, is **sampled**: its fields are those seen in recent
records, with their JSON types (`string`, `number`, `datetime`, `array`...). A field missing from a
later sample is reported as `field-not-seen`, not as removed. The API may have dropped it, or the
latest records simply lacked it. When something reads that field, `turgon discover` marks it
**CHECK** and the console marks it **check**. A Debezium topic with no change yet is left out until
one arrives. A topic that no longer exists is **MISSING**, because the table is no longer captured.

A connector reports the objects its configuration uses, and what uses each field: an
operation, an event, an export. Turgon adds the spec's mappings that read the object, so a field
links to everything that relies on it. A mapping reads an object when it maps from
`<connector>.<object>` (`salesforce.Opportunity`), or from the event that starts its flow: the
connector says which object each event's records come from: a change capture's table, a Debezium
topic's table, an outbox event's payload, a REST event's list items, a polled sObject or entity set,
or the sObject a change event channel follows. So
`shop-order-to-sales-order`, mapping from `shop-db.Order` in a flow started by change capture on
`shop.orders`, reads that table's `total`, `currency` and the other columns its expressions name.
A field a change removed is matched against the previous snapshot, so its removal still names what
read it. `--object` adds objects nothing uses yet: `erp-db=public.*`, `salesforce-prod=Contract`,
`ecc-prod=IDOC:DEBMAS07`.

The console's **Metadata** page shows the same graph (with `--database-url`): each system's
latest snapshot and how many of its changes break something in use, then per system the
changes between any two snapshots, what is used but missing, and every object's fields with what
uses each. A filter and "only fields in use" narrow long objects. What uses a field includes the
mappings of every recipe in `--catalog` that compiles.

A snapshot is stored only when the system changed (its digest covers objects and fields).
Each later discovery lists the changes since the previous one. A removed field, a type change, a
shorter field, a field that became required or read-only is flagged **BREAKING** when something
uses it. A new required field breaks the operations that create records of that object, even if
they never set it. An object the configuration uses but the system lacks is **MISSING**. Changes
nothing uses are listed without the flag.

```sh
bin/turgon discover -s shop.json --database-url "$TURGON_DATABASE_URL"
# erp-db (postgres 1.0.0): 3 objects, 20 fields; first snapshot 1
# shop-db (postgres 1.0.0): 2 objects, 9 fields; first snapshot 2

psql "$ERP_DSN" -c "ALTER TABLE erp.sales_orders ALTER COLUMN currency TYPE char(2) USING left(currency, 2);
  ALTER TABLE erp.customers ADD COLUMN vat_id text NOT NULL DEFAULT '';
  ALTER TABLE erp.sales_orders ADD COLUMN channel text NOT NULL"
bin/turgon discover -s shop.json --database-url "$TURGON_DATABASE_URL" --fail-on-breaking   # exits 1
# erp-db (postgres 1.0.0): 3 objects, 22 fields; changed: snapshot 3, previous 1 (2026-10-04T17:05:21Z)
#   BREAKING field-added erp.sales_orders.channel (text); used by operation create-sales-order (writes)
#   BREAKING length-shrunk erp.sales_orders.currency (3 -> 2); used by operation create-sales-order, operation get-sales-order
#            field-added erp.customers.vat_id (text)
# shop-db (postgres 1.0.0): 2 objects, 9 fields; unchanged since snapshot 2 (2026-10-04T17:05:21Z)
```

Run it on a schedule (a Kubernetes CronJob, a pipeline stage before deploying a spec) with
`--fail-on-breaking`, and a change made in a system is seen before the next run fails on it.
`--json` prints the catalogs' summaries and changes for other tools. Without `--database-url` it
only reads and summarizes. Sidecar connectors discover over the protocol's `Discover` call; the
fake ECC's dictionary and the fake Salesforce's field-level security (`readonly
Opportunity.ERP_Order_Number__c` on `fakesf`'s input) can be changed to see drift.

### Performance

`scripts/loadtest.sh [payments]` measures Stripe-to-ERP cash application end to end: signed
webhooks from the fake Stripe, the worker, the write guard with previews and read-back
confirmation, the ERP in Postgres and the write-back to Stripe. On a 4-core machine with the
Temporal dev server in memory, 1,000 payments arriving at once:

| | Throughput | Run latency p50 / p95 / p99 |
|---|---|---|
| `--pollers auto` (default) | 36.5 payments/s | 0.86 s / 1.54 s / 1.66 s |
| `--pollers 2` (the Temporal SDK's default) | 31.6 payments/s | 9.9 s / 15.5 s / 16.5 s |

At that rate the Temporal server uses three of the four cores and the worker less than one:
Temporal is the limit, and it scales on its own cluster. Map and resolve steps run as local
activities, in the worker and within the workflow's own task, so a run costs Temporal 5
workflow tasks and 4 activity tasks. A connection's declared rate limit applies before any of
this: each payment makes several Stripe requests (the preview, the update and its read-back),
so the example connection's 20 requests a second, not Turgon, sets the pace against real
Stripe; the load test lifts that limit to measure Turgon. The dev server's on-disk SQLite, by contrast, allows only a few
runs a second, so load tests run it in memory.

`scripts/loadtest-enterprise.sh [hires]` measures an enterprise flow on the SQL connector:
hires appear at once in a Zucchetti HR view (MariaDB standing in for its database) and each is
written to the company's employee register (Postgres) with a dry run and a read-back. On the
same 4-core machine, 2,000 hires arriving at once were written in 39 s: 51 hires/s (about
180,000 an hour), run latency p50 0.49 s, p95 0.67 s, p99 0.94 s, every run completed.

### Notifications

Workers tell people when a run needs them, so nobody has to watch the console:

| Event | Who acts | Link |
|---|---|---|
| A write waits for approval (a recipe's, or one an agent asked for: the message names the agent and the user it acts for) | an approver, before the deadline shown | the run |
| The record changed while its write waits for approval: the newer change waits on the decision (the message names the fields that differ, and the amount before and after) | the approver, who approves the version waiting or rejects it so the newer change asks | the run |
| Nobody decided in time (the write was rejected) | an operator, who retries the run to ask again | the run |
| A record matches no master record | a data steward | the steward queue |
| A system refused a write as invalid (the message names the fields the refusal says were missing, and says whether the earlier writes were undone) | an operator, who fixes the mapping or the record and retries the run | the run |
| A step failed and its earlier writes could not be undone | an operator, to reconcile | the run |

Channels are set with environment variables, because webhook URLs are credentials:
`TURGON_NOTIFY_SLACK_WEBHOOK_URL` (a Slack incoming webhook, Block Kit message with an "Open
in Turgon" button), `TURGON_NOTIFY_TEAMS_WEBHOOK_URL` (a Teams workflow webhook, Adaptive
Card) and `TURGON_NOTIFY_WEBHOOK_URL` with `TURGON_NOTIFY_WEBHOOK_SECRET` (the notification
as JSON, signed `Turgon-Signature: t=…,v1=<HMAC-SHA256 of "t.body">`). `--console-url` (or
`TURGON_CONSOLE_URL`, `workers.consoleURL` in the chart) makes the links.

- Messages say what waits and where to act, never payload values: customer data stays in the
  console, behind its sign-in. Values that do appear are escaped, so a source record cannot
  inject Slack mentions or links.
- Notifying is best effort: a channel that keeps failing is retried a few times and then
  skipped, and the run goes on. A chat outage never holds up a write.
- Runs that were already waiting when workers were upgraded carry on without notifying
  (a workflow version gate); `pkg/engine/testdata/histories` holds histories recorded from
  real runs before and after the change, which the tests replay against the current code.

### Console

`turgon console` serves the web console: a sidebar groups its pages by task (operate, build,
govern), and becomes a bar across the top on a phone. Its home, **Overview**, says what needs a
person:

- counts of approvals waiting, failed runs, alerts firing and records to link;
- **Up next**: each of those, with the action beside it (review, open, runbook, link);
- every recipe with its health (needs attention, healthy, not run yet), filterable.

Each recipe has a page (`/recipes/<name>`): its alerts first, with their runbooks and, for an
operator, a silence; its last 24 hours; what it does, a plain sentence per step; its steps in
detail (the event and how it arrives, the customer match, each write with its risk, dry run,
approval and undo); and its recent runs.

**Undone writes.** When a run fails after some of its writes, Turgon undoes them in reverse
order. The run's page lists each undo: which write, how (delete, cancel, block, restore), and
whether it was undone, left as it was (the record was there before Turgon), still running, or
not undone, with the system's error. The Runs page lists the recent failed runs that undid
writes, with the reason they failed and a mark on those with a write that could not be undone:
those need a person, in the target system.

For each write not undone, an operator either:
- presses **Undo again** once the cause is gone. Turgon runs the same undo, with the run's own
  idempotency key, on the recipe's workers (workflow `turgon.undo-write`), removes the write's
  cross-reference link once it is undone, and shows how it went. A target that had undone it
  already answers as done. If it fails again, the write stays open with the new error.
- presses **Mark fixed** after fixing it by hand in the system, saying what they did (kept in
  `turgon_undo_fixes`).

Both need a note, and are recorded in the audit log (`undo.retried`, `undo.undone`, `undo.fixed`)
before they take effect. The console counts the writes still open per recipe in
`turgon_undos_open`, every 5 minutes over the last 100 failed runs, and the chart's
`TurgonUndosOpen` alert fires while any stays open for 30 minutes. `TurgonCompensationFailed`
fires once, when it happens; its notification now names the writes not undone.

**Recipes and systems** maps what is connected to what, drawn from `--catalog`: the systems that
send events, linked through Turgon to those it writes to, every recipe's steps and live runs,
and with `--prometheus-url` its alerts (see "Alerts in the console" under monitoring).
`turgon integrations -c <catalog>` prints the same map in a terminal.

The other pages are:

- **Connect a system**: connecting a system without YAML, in six steps.
  1. **Choose** the system from a gallery (ERP, stores, CRM, legacy).
  2. **Sign in**: a form asks only for its address and its secret's parts, with a hint for each.
  3. **Check**: the connection is tested and each result is said in words.
  4. **What to sync**: pick the ready-made flows (recipes) it can run with the systems already
     connected. By default each of their writes waits in Approvals.
  5. **Fields**: see, for each flow, the fields it fills in and where each value comes from:
     matched, suggested, or waiting for a data steward.
  6. **Turn on**: proposes the connection, its mappings and recipes to the catalog repository as a
     pull request. It goes live once merged and deployed, compiled and signed like any change.
     Without `--catalog-repo`, the files are downloaded as a zip.

  The systems offered are the catalog's connections that have a `spec.form`: the system's
  name, its gallery group, the settings to ask for (dotted paths into `spec.config`) and the
  secret's parts (a JSON object by key, or joined with `secretJoin`, e.g. `user:password`). A
  setting that is an address carries along the settings derived from it, such as a login
  address. The new connection's secret reference is `<scheme>://<name>/<key>`. With
  `turgon console --store-secrets`, the secret a person types is written to OpenBao or Vault
  there (`TURGON_OPENBAO_*`; check-and-set, audited first, never logged); without it, the page
  says where an administrator must put it. Testing needs `--onboarding-check`, as below. The
  YAML path stays at **Connect a system › Import a connection** (`/connect/yaml`) for
  technical teams: pick a connection the catalog has as a
  template, name and configure yours (its settings as YAML, its secret), test it against the
  system, and draft a first recipe from one the template is used in: the new connection takes the
  template's place, the mappings that read from it are copied, and the verifier checks the draft
  with the new connection in the catalog. You download the connection, mappings and recipe and
  add them to the catalog, or, with `--catalog-repo owner/name` (and a token with contents and
  pull requests write on that repository only, in `TURGON_CATALOG_GITHUB_TOKEN`), open a pull
  request with them: a new branch, the files under `--catalog-repo-dir`, never one the base
  branch already has, drafted again by the console so the pull request holds what the verifier
  passed. Nothing is merged or deployed from the console. Testing makes the console call the system's host
  itself, from inside your network, so it runs only with `turgon console --onboarding-check`
  (sidecar connectors also need `TURGON_CONNECTORS`); operators only, audited, the secret never
  stored;
- **Legacy code**: COBOL, copybooks, SQL and RPG in, a draft connection, mappings and a report out
  (see "Legacy code" above);

- the approval queue, beside the request chosen: why it waits for a person first, its dry-run
  preview, and approve or reject with a note that goes into the audit log;
```sh
make console build                  # builds the React app and embeds it in bin/turgon
bin/turgon console -c examples --audit-log turgon-audit.jsonl --dev-user you@example.com
# open http://127.0.0.1:8080
```

`--auth dev` treats every request as `--dev-user` and only listens on loopback. In production
the console signs people in with the customer's identity provider, in one of two ways:

- **`--auth oidc`**: the console is an OpenID Connect client itself (Microsoft Entra ID, Okta,
  Keycloak, Google...). It uses the authorization code flow with PKCE, checks the ID token's
  signature, issuer, audience, expiry and nonce, and keeps the user in an HttpOnly,
  SameSite=Lax session cookie signed with `TURGON_CONSOLE_SESSION_KEY` (the same on every
  replica); the client secret is read from `TURGON_OIDC_CLIENT_SECRET`. Roles come from the
  groups claim (`--oidc-groups-claim`) at sign-in and last for `--session-ttl` (8 hours).
  With `--database-url`, sessions can be revoked on every replica: signing out (a POST, so a
  link on another site cannot do it) revokes the session, so a copied cookie stops working, and
  `turgon console revoke-sessions --user U --by ME` signs a user out everywhere, recorded in the
  audit log. `--user` is the ID the console shows (the ID token's email, else
  `preferred_username`, else its subject); the command warns when the audit log has never seen
  it. A user's revocation is kept for good and dated by the database's clock. Do that after
  removing someone from a group: roles are read at sign-in. Sessions started before this
  version carry no ID, so after the upgrade everyone signs in once more.
  Register `<--url>/auth/callback` as the app's redirect URI. A page opened without a session,
  such as a link from a notification, goes through sign-in and comes back to that page.
- **`--auth proxy`**: behind an authenticating reverse proxy such as oauth2-proxy, trusting
  `X-Auth-Request-Email` and `X-Auth-Request-Groups` only from `--trusted-proxy` addresses.

Either way, only members of `--approver-group` may decide.
A decision always refers to the exact request shown (by its SHA-256 digest), nobody can
approve a write made on their own behalf, and cross-site requests are refused.
For UI development, `cd console && npm run dev` proxies `/api` to a running console.

**Retrying failed runs.** A failed run's page offers **Retry run** to operators
(`--operator-group`): after an approval nobody answered in time, or once the cause of a failure
is fixed. The reason is required and recorded as `run.retried` in the audit log before the run
starts again from its event; writes it already made are not repeated, because it reuses their
idempotency keys. Only failed, timed-out, terminated or cancelled runs can be retried.

**Data-steward queue.** A run stops when a source record has no master record (a new customer's
email, a Stripe customer ID), rather than guess. The console's Steward page lists each missing
link once, with the runs waiting on it and the source record. A steward (`--steward-group`)
enters the master record's ID: the console stores the cross-reference, records `xref.linked`
under the steward's name in the audit log, and starts every waiting run again (`run.retried`).
Only links the queue is waiting for can be made, so the page cannot rewrite other references.
The queue needs Turgon's state database (`--database-url` or `TURGON_DATABASE_URL`);
`turgon xref set` does the same from the command line.

**Identity matching** (§7.3). A resolve step names the fields that identify a record and how to
compare them: `email` (the same address), `domain` (the same company email domain; free mail
providers say nothing), `name` (similar names, Jaro-Winkler) or `exact` (e.g. a VAT ID). Every
cross-reference keeps its record's attributes, and a new record is scored against the records
already linked with a Fellegi-Sunter model, as record-linkage tools such as Splink do:

```yaml
- resolve:
    entity: model.Customer
    strategy: probabilistic      # or splink (below), or exact: never links on its own, but stewards get suggestions
    autoMatchAbove: 0.95
    match:
      - { field: customerRef, kind: email }
      - { field: customerRef, kind: domain }
    # ref: customerRef           # the field with the source record's reference (default <entity>Ref)
    # into: customerId           # the field that receives the master ID (default <entity>Id)
```

With `probabilistic`, a match at or above `autoMatchAbove` whose runner-up is below 0.5 is linked
and audited as `xref.matched` (score and reasons); anything else goes to the steward queue with
the best suggestions, such as "C-100, 88%, same company email domain", one click to use. Each
link a steward confirms keeps the record's attributes, so the next order from that buyer links
at once. `turgon xref set --email --name` seeds known contacts. The model's weights are
conservative defaults for customer data until `turgon identity train` estimates them from the
deployment's links (below).

**The Splink service.** With `strategy: splink`, records are scored by
[Splink](https://moj-analytical-services.github.io/splink/) instead, run as a service next to the
workers (`deploy/splink`, image `ghcr.io/<owner>/turgon-splink`). It reads the confirmed links
from `turgon_xref`, trains a model per entity on them (m from the links, u from pairs of different
master records, both drawn towards the built-in model's values while links are few), and retrains
when the links change, so each steward decision improves the next match. Comparisons are the
built-in ones: the email address, else the company domain, the name by Jaro-Winkler, exact fields.
Turgon still decides: a certain match is linked and audited (`xref.matched` with the model, say
`splink (240 records of 180 masters)`), anything else goes to the steward queue with Splink's
suggestions. An entity without links yet, or workers without `TURGON_SPLINK_URL`, send records to
the steward with the built-in suggestions; while the service is unreachable the step is retried.

```sh
docker run -d -p 8095:8080 -e TURGON_SPLINK_DATABASE_URL=postgres://splink_ro@db/turgon \
  -e TURGON_SPLINK_TOKEN=s3cret ghcr.io/<owner>/turgon-splink:<version>
export TURGON_SPLINK_URL=http://127.0.0.1:8095 TURGON_SPLINK_TOKEN=s3cret
bin/turgon check -s hubspot.json          # ok  splink Customer: 8 records of 5 masters, trained: m, u
bin/turgon run -s hubspot.json
```

| Setting | |
|---|---|
| `TURGON_SPLINK_DATABASE_URL` | Turgon's database; read access to `turgon_xref` is enough |
| `TURGON_SPLINK_TOKEN` | bearer token workers must send (`TURGON_SPLINK_TOKEN` on the workers too) |
| `TURGON_SPLINK_RETRAIN` | seconds between checks for changed links (300) |
| `TURGON_SPLINK_PRIOR` | prior that a record and a blocked candidate are the same entity (0.05) |

The API is `POST /v1/match` (`{"entity", "attributes", "limit"}` → candidates with probability,
match weight and reasons), `POST /v1/train` and `GET /healthz` (models per entity, no record data).
Attributes are personal data: the service logs counts only. In the Helm chart, `splink.enabled`
deploys it with a NetworkPolicy that admits only Turgon's pods, and points the workers at it.

### Tools for AI agents (MCP)

`turgon mcp` serves a spec's read-only tools to AI agents over MCP (streamable HTTP). Tools are
generated from the connections' read operations and named in business terms, such as
`get_customer` or `get_sales_order`; when two systems offer the same operation, both are
qualified (`erp_db_get_customer`, `salesforce_prod_get_customer`). A Salesforce read returns
business field names (`name`, `city`) rather than `BillingCity`.

```sh
bin/turgon mcp -s runtime-spec.json --dev-agent claude --dev-user you@example.com   # loopback only
bin/turgon mcp -s runtime-spec.json --auth gateway --trusted-gateway 10.42.0.0/16    # behind agentgateway
```

Every call is authorized for the agent and the person it acts for (the built-in policy lets
`integration-reader` and `integration-operator` read), passes the system's rate limit and circuit
breaker, and is audited as "agent for user", without the data returned. Agents never see system
credentials. Behind the gateway, identity comes from `X-Agent-Id`, `X-On-Behalf-Of` and
`X-Agent-Roles`, trusted only from `--trusted-gateway` addresses.

With `--writes`, the recipe's write operations are served too (`create_sales_order`), taking a
record whose fields come from the mapping that feeds the write. A call starts a governed write
on Temporal (architecture §8, figure 4), run by the `turgon run` workers of the same spec:
policy, validation and the target's dry-run first; then, for high-risk tools or large amounts, a
person approves the previewed write in the console; then the commit, audited as the agent for
its user. Agents need the `integration-operator` role to ask for a write at all.

```sh
bin/turgon run -s runtime-spec.json                                   # workers commit the writes
bin/turgon mcp -s runtime-spec.json --writes --dev-agent claude --dev-user you@example.com --dev-roles integration-operator
```

Each write carries the agent's own `requestId`. A call waits up to `--wait` (15s) and answers
`committed`, `pending_approval` (with the preview), or why nothing was written; calling again
with the same arguments reports how the write stands and never writes twice, and reusing a
`requestId` for a different record is refused. Unanswered approvals are rejected after
`--approval-timeout` (72h).

#### Turgon as an A2A agent

The same server is an [A2A](https://a2a-protocol.org) agent (protocol 0.3, JSON-RPC), so other
agents can delegate integration tasks to Turgon (§7.7). Its agent card is at
`/a2a/.well-known/agent-card.json` and lists the tools as skills. Requests are structured, not
prose, because Turgon runs no language model at run time: a message carries a data part
`{"skill": "create_sales_order", "arguments": {...}}` with the MCP tool's arguments.

- A read answers at once with a message holding the record.
- A write becomes a task whose ID is its durable agent-write workflow, so it can wait days for
  approval and survive restarts: `working` while it waits, then `completed` with the result as
  an artifact, or `rejected` / `failed` with the reason. Only the agent that asked can see it,
  and a person, not the agent, decides it (`tasks/cancel` is refused).
- A write's `requestId` defaults to the message ID, so resending a message never writes twice.

An agent follows a write in one of three ways:

- **Polling** with `tasks/get`.
- **Streaming.** With `message/stream` (or `tasks/resubscribe` later), the stream sends the task,
  then a status update for each change.
  - The outcome arrives the moment it happens: Temporal answers the wait as soon as the write
    ends.
  - On completion the result comes as an artifact before the final status.
  - Keepalives every 15 seconds hold the stream open through proxies.
  - A stream ends after `--a2a-stream-limit` (an hour) without a final event. The agent then
    resubscribes.
  - A read streams its reply as a single message.
- **Push notifications.** The agent gives a URL in the message's `pushNotificationConfig`, or
  later with `tasks/pushNotificationConfig/set`. Turgon then POSTs the task when the write waits
  for approval and when it ends.
  - Each POST carries the agent's `token` (`X-A2A-Notification-Token`), and its credentials as
    `Authorization: Bearer` or `Basic` if it gave some.
  - The write's workflow keeps the URLs (at most five), so they survive restarts and any MCP
    replica sees them.
  - `turgon run` workers send the notifications, and retry them for a few minutes.
  - The outcome is sent from a separate workflow, so a receiver that is down never delays it
    for agents that poll or stream.
  - `get` and `list` never return the credentials. They are kept in the write's Temporal
    history, encrypted when payload encryption is on (`TURGON_PAYLOAD_KEYS`).
  - Writes started before this release still complete. They send no notifications: recorded
    histories replay in the tests.

**Where notifications may go.** Push URLs come from agents, but the requests leave from inside
the customer's network.
- Turgon only calls `https` URLs whose addresses are all public. It refuses loopback, private,
  link-local (cloud metadata), CGNAT, NAT64/6to4 and reserved ranges. It checks when the URL is
  set, and again on every connection, so a name that later resolves to an internal address is
  still refused.
- Redirects are not followed, and no egress proxy is used.
- Agent platforms inside the network can be allowed by CIDR with `TURGON_A2A_PUSH_ALLOW` (Helm
  `agents.pushAllow`). Plain `http` is accepted only for those ranges.

Behind agentgateway each spec's agent is at `/<spec>/a2a`, with the same token authentication
and identity headers; the gateway rewrites the card's URL to its own.

### Logic plugins: sandboxed WebAssembly

A logic plugin (§18.4) is customer- or partner-written code that reacts to what Turgon writes.
It runs as WebAssembly in the worker, isolated from everything but the calls an administrator
granted it. `credit-check` is the example. It is installed next to a recipe
(`shop-orders-with-credit-check`) or in a stack blueprint (`eu-distributor-core`).

When a sales order is committed, `credit-check`:
- reads the customer's credit limit (a customer the system keeps no limit for goes to `review`);
- asks the risk service at `api.acme-risk.example` for the customer's score, with an API key
  Turgon puts in for it;
- proposes the order's credit status: `approved` within the limit and with a score of 50 or
  more, `review` otherwise (if the risk service does not answer, the limit decides alone);
- publishes `credit.checked` for other plugins.

The whole `eu-distributor-core` stack ran end to end against a Temporal 1.28 dev server. It used
the fake Salesforce org, the fake ECC (the `sap-ecc` demo sidecar), and the Shopify, Stripe and
Power BI sidecars with their fakes:
- **Won deal:** a won Salesforce deal became an SAP order after approval. The test run's preview
  came from `BAPI_SALESORDER_CREATEFROMDAT2` with `TESTRUN`.
- **Shopify order:** an order delivered by a signed webhook to `/webhooks/commerce/Order.Created`
  became an SAP order too.
- **credit-check:** it read each order's customer from the ERP slot and decided `review`, since
  ECC's `get-customer` gives no credit limit. Its proposal went through the write guard as
  `update-sales-order`, allowed without approval at low risk. It set the order's delivery block
  to `01`, and the block it replaced (none) was kept for the compensation. `credit.checked` was
  published.

```yaml
# examples/plugins/credit-check.yaml          # examples/recipes/shop-orders-with-credit-check.yaml
spec:                                         spec:
  type: logic                                   ...
  runtime: wasm                                 extensions: [credit-check@1.3]
  world: turgon:stack/logic-plugin@0.2.0
  module: credit-check/credit-check.wasm
  subscribes: [model.SalesOrder.created]
  permissions:
    entities: { read: [Customer], propose: [SalesOrder.creditStatus] }
    network:  { allow: ["api.acme-risk.example"] }
    secrets:  [acme-api-key]        # a handle, never the value
    events:   { publish: [credit.checked] }
  limits: { memoryMB: 64, timeoutMs: 5000 }
```

- **The interface** is the WIT world in `wit/turgon-stack.wit`, version 0.2.0. Plugins built
  for 0.1.0 (`wit/0.1.0/`, no network or secrets) still run unchanged.
  - The plugin exports `handle(event)`. It receives the event as JSON: its `type`, the
    `entity`, its `id`, and the written `record` (or the `payload` of an event another plugin
    published).
  - It may import:
    - `entities.get` and `entities.propose-change`;
    - `events.publish`;
    - (0.2.0) `http.send`.
  - Errors are `denied`, `not-found`, `invalid(reason)` and (0.2.0) `unavailable(reason)`
    for a service that did not answer. A 0.1.0 plugin sees `unavailable` as `invalid`.
  - Build it with wit-bindgen for `wasm32-unknown-unknown`: the example is Rust
    (`examples/plugins/credit-check/`). A component made with `wasm-tools component new` works
    too.
- **The sandbox.** Turgon runs plugins with wazero, in-process.
  - A plugin gets no WASI: no files, clock, randomness or environment. A module that imports
    anything outside the world is refused.
  - Each event runs in a fresh instance, within `memoryMB` and `timeoutMs`; HTTP requests
    count against the same time.
  - Invocations are capped at 64 host calls, 16 HTTP requests, 16 published events and 1 MiB
    per argument or response.
  - A plugin that traps, loops or runs out of memory fails its invocation only. The run's
    write stands, and the next event starts clean.
- **Grants, enforced on every call.**
  - `get` reads an entity the plugin may read. Reads go through the write guard with the
    plugin's identity (`plugin:credit-check@1.3.0`), so policy, the rate governor, the
    circuit breaker and the audit log apply.
  - `propose-change` takes a JSON patch of fields the plugin may change
    (`SalesOrder.creditStatus` allows only `creditStatus`). It becomes a governed write:
    policy decides, and a high-risk or large change waits for a person in the console like an
    agent's write. A proposal is idempotent per run, entity and change.
  - `http.send` reaches only the hosts in `network.allow` (port 443 unless a grant names
    another), over https.
    - Turgon checks every address the host resolves to and refuses private, loopback and
      link-local ones (cloud metadata included), at every connection.
    - There are no redirects and no proxy. `TURGON_PLUGIN_NETWORK_ALLOW` (CIDRs) lets
      plugins reach internal ranges; plain `http` is accepted only there.
    - A plugin cannot set `Host`, `Content-Length` or hop-by-hop headers.
    - Error responses come back as responses; the plugin decides.
  - **Secrets.** A header value may name a granted secret as `{{secret:acme-api-key}}`, and
    Turgon puts the value in on the way out.
    - The plugin never holds the secret, and the audit log records only the hosts called,
      never paths, headers or bodies.
    - The value is read with the deployment's secret backend from
      `openbao://plugins/<plugin>/<handle>`, for example
      `TURGON_SECRET_PLUGINS_CREDIT_CHECK_ACME_API_KEY` with environment variables, or the
      field `acme-api-key` of the secret `plugins/credit-check` in OpenBao or a cloud secret
      manager. It rotates like connection secrets.
    - Grant network access only to hosts you trust with the secret: a host that echoed
      request headers back would hand it to the plugin.
  - `events.publish` sends only granted topics. Plugins subscribe to them as
    `plugin.<publisher>.<topic>` (`plugin.credit-check.credit.checked`).
    - Published events are delivered after the publishing invocation succeeds, to every
      subscribed plugin in the spec, up to three plugins deep.
    - A plugin never handles an event its own chain started. A subscriber's failure is
      audited and does not fail the publisher.
  - Anything else answers `denied`.
- **Which operations serve them.** By convention, `get-<entity>` reads and
  `update-<entity>` applies proposals, on a connection that declares the entity: `erp-db`
  gains `update-sales-order`, which sets `credit_status`. The verifier warns when an entity
  has no such operation. When several connections declare it (a stack whose CRM, ERP and
  billing all hold customers), the plugin uses the one that writes the entities whose events it
  subscribes to: in `eu-distributor-core`, `credit-check` reads customers from the ERP slot.
- **When plugins run.** After a write step commits, every plugin subscribed to the model event
  the write causes (`model.SalesOrder.created`, `.updated`, `.deleted`, by operation name)
  runs once with the written record: the model document the run wrote (`customerId`,
  `netValue`), with the system's answer on top (its order number, or a database's row). So a
  plugin reads the same fields whichever system the stack writes to. A redelivered event that finds the write already done runs
  nothing again. Runs started by older workers are unaffected (a recorded history replays in
  the tests).
- **The code is part of the spec.** The compiler embeds the module and its SHA-256 in the
  runtime spec, so the spec's digest and signature cover the plugin's code. Workers check the
  digest before loading.
  - `turgon verify` loads each module within its limits, reports its world and imports, and
    refuses a module built for another world than its manifest says.
  - `turgon check` loads each plugin, reads its secrets and checks its hosts resolve to
    addresses it may reach.
  - `turgon secrets` lists the plugins' secrets with the connections'.
- **Reproducible modules.** `scripts/build-plugins.sh` rebuilds the committed modules with a
  pinned Rust toolchain and remapped paths. CI checks that they match their sources.
- **Verified live**, with the real binary, Temporal, Postgres and a stand-in risk service at
  `https://api.acme-risk.example` (a local DNS entry and its own CA). The credit limit was
  1000.
  - 500 with a score of 80: `approved`.
  - 500 with a score of 30: `review`.
  - 500 with the risk service down: `approved`, on the limit alone.
  - 1500: `review`.
  - Each invocation took about 40–70 ms, published `credit.checked`, and recorded only the
    host it called. The API key reached the risk service and appeared nowhere in the logs or
    the audit log.
  - `turgon check` read the plugin's secret and checked its host.

### Install on Kubernetes

The chart in `deploy/helm/turgon` installs one worker per compiled spec and the console into
a single namespace: no cluster roles, no API server tokens, the "restricted" pod security
profile, read-only root filesystems and deny-by-default network policies. Turgon's state and
the shared, hash-chained audit log live in Postgres: an existing database, or a CloudNativePG
cluster the chart creates. Temporal is expected to be reachable at `temporal.address`.

```sh
kubectl preflight deploy/preflight.yaml                 # Troubleshoot: version, sizing, storage
bin/turgon compile -c examples shop-orders-to-erp -o shop.json
kubectl -n integrations create secret generic turgon-connection-secrets \
  --from-literal=TURGON_SECRET_SHOP_DB_DSN=... --from-literal=TURGON_SECRET_ERP_DB_DSN=...
helm install turgon deploy/helm/turgon -n integrations \
  --set database.cloudNativePG.enabled=true \
  --set console.auth.trustedProxies={10.42.0.0/16} --set console.auth.approverGroup=turgon-approvers \
  --set 'workers.secretEnvFrom={turgon-connection-secrets}' \
  -f egress.yaml \
  --set-file specs.shop-orders-to-erp=shop.json
helm test turgon -n integrations                        # runs `turgon check` for every spec
```

Egress is closed by default: Turgon's pods reach DNS, the chart's own database and Splink (the
operator also the Kubernetes API, narrowed by `networkPolicy.apiServer`), and
what `networkPolicy.egressRules` lists, and the chart refuses to render until it lists
something. List Temporal and every connected system (`egress.yaml` above), or set
`networkPolicy.allowAllEgress=true`:

```yaml
networkPolicy:
  egressRules:
    - to: [{ namespaceSelector: { matchLabels: { kubernetes.io/metadata.name: temporal } } }]
      ports: [{ protocol: TCP, port: 7233 }]
    - to: [{ ipBlock: { cidr: 10.20.0.0/16 } }]          # the ERP's and the shop's networks
      ports: [{ protocol: TCP, port: 443 }, { protocol: TCP, port: 5432 }]
```

To have the console sign people in itself instead of running oauth2-proxy, create a Secret
with `TURGON_OIDC_CLIENT_SECRET` and `TURGON_CONSOLE_SESSION_KEY` and set
`console.auth.mode=oidc` with `console.auth.oidc.{issuer,clientID,url,existingSecret}`.

To receive webhooks, add the signing secrets to the connection secrets and
`--set workers.webhooks.enabled=true --set workers.webhooks.ingress.enabled=true
--set workers.webhooks.ingress.host=hooks.example.com`; the ingress routes only
`/webhooks/<endpoint>/<event>` for the events configured for webhooks.

#### Connection secrets from OpenBao or Vault

Every `secretRef` in a spec (`openbao://shop-db/dsn`) can be read from OpenBao or HashiCorp
Vault instead of environment variables. The reference is the key `dsn` of the KV v2 secret at
path `shop-db`, read from `secret/data/shop-db`; `vault://` works too. A value may be a string
or a JSON object; Salesforce's credentials are then kept as fields.

```sh
bao kv put -mount=secret shop-db dsn='postgres://...'
bao policy write turgon-read - <<'EOF_POLICY'
path "secret/data/shop-db" { capabilities = ["read"] }
path "secret/data/erp-db"  { capabilities = ["read"] }
EOF_POLICY
bao write auth/kubernetes/role/turgon bound_service_account_names=turgon \
  bound_service_account_namespaces=integrations audience=openbao token_policies=turgon-read token_ttl=1h
helm upgrade turgon deploy/helm/turgon -n integrations --reuse-values \
  --set secrets.backend=openbao --set secrets.openbao.address=https://openbao.openbao.svc:8200 \
  --set secrets.openbao.caSecret=openbao-ca     # a Secret with ca.crt, if the server's CA is private
```

- **How pods sign in.**
  - With `kubernetes` auth, the default, each pod mounts a service account token for OpenBao
    alone. It is projected, bound to the audience `openbao`, valid for an hour and rotated by
    the kubelet.
  - The pods still mount no API server token.
  - The role must name the release's service account (the release's full name, `turgon`
    here), its namespace, and the audience.
  - `approle` (`secrets.openbao.existingSecret` with key `secret-id`) and `token` (key
    `token`) are the alternatives. On the appliance, set the `TURGON_OPENBAO_*` variables in
    `/etc/turgon/turgon.env`.
- **Least privilege.** Turgon only reads `<mount>/data/<path>`. The policy can name each path
  a spec uses, and `turgon secrets <spec>` lists them.
- **`turgon check`** (and `helm test`) signs in and reads every reference. Each failure says
  what to fix:
  - a role that does not bind the pod;
  - a policy without read on the path;
  - a secret that was never written, or whose latest version was deleted (restore it with
    `kv undelete`).

  Values never appear in checks, logs or the audit log.
- **Caching.** Values are cached for five minutes (`TURGON_OPENBAO_TTL`). Login tokens are
  replaced at two thirds of their lease, or at once if revoked.
- **Rotation without a restart.** Workers read their secrets again every
  `--secrets-refresh` (5 minutes by default). When one changed, they reconnect the
  connectors that use it:
  - The new connections are built next to the current ones and checked first.
  - If the new connections fail a check the current ones pass (a wrong password was
    written), the worker keeps working with what it has. It reports the refusal once, as
    `connections.reload-refused` in the audit log, and tries again at the next check.
  - Otherwise the worker lets its running activities finish (up to a minute; Temporal
    retries the rest, and writes are idempotent) and switches over. Runs waiting for an
    approval, subscriptions and the webhook listener carry on. The switch is audited as
    `connections.reloaded`.
  - `kill -HUP` reconnects at once.
  - `turgon mcp` does the same for the connectors of its read tools, with the same checks,
    audit entries and flag. New requests go to the new connections at once. Requests in
    flight finish on the old ones, which are closed afterwards. Agents see no error. MCP
    runs stateless, and A2A tasks are Temporal workflows, so no session is lost. Rate
    limits and circuit breakers start afresh with the new connections.
- **Settings.** `TURGON_SECRETS=openbao` and `TURGON_OPENBAO_{ADDR, MOUNT, NAMESPACE, CACERT,
  AUTH, ROLE, AUTH_MOUNT, JWT_FILE, SECRET_ID_FILE, TOKEN, TTL}`. `BAO_*` and `VAULT_*`
  (`BAO_ADDR`, `VAULT_TOKEN`, ...) are read as fallbacks. HTTPS is required unless the server
  is on the same host.

Verified live against Vault 2.1.1 and OpenBao 2.7.0 dev servers (`go test -tags live`, see
`pkg/secrets/live_test.go`):
- **Kubernetes auth**, with a real kube-apiserver that issues the projected token and answers
  OpenBao's TokenReview. A token for another audience, or from an unbound namespace, is
  refused.
- **AppRole**, and **`shop-orders-to-erp` run end to end** with both DSNs read from Vault.
  After approval the order reached the ERP, with no DSN or token in the logs or the audit log.
- **Rotation**, with Postgres checking passwords (SCRAM) for the connection's role:
  - A run waited for approval while the password was changed in Postgres, existing
    sessions were cut, and the new password was written to Vault. Within one refresh the
    worker reconnected, and the approved write went through with the new password.
  - A wrong password written to Vault was refused once and retried. Orders kept flowing with
    the current connections meanwhile.
  - A rotation written to the two secrets six seconds apart reconnected each connector as
    its secret arrived.
- **`turgon mcp` rotation**, with Secrets Manager on moto and the same Postgres setup:
  - An agent read `get_sales_order` every 100 ms while the password was changed in
    Postgres and in the secret manager. All 150 reads succeeded across the switch.
  - Afterwards only the new connections were open, and reads still worked once all of
    them were cut.
  - A wrong password was refused once, and reads kept working. `SIGHUP` reconnected.
    No password appeared in the log or the audit log.

#### Connection secrets from AWS, Azure or Google Cloud

On a cloud, the same references can be read from the cloud's own secret manager:
`secrets.backend` is `aws` (Secrets Manager), `azure` (Key Vault) or `gcp` (Secret Manager).

**Where each reference is read.** A connection's secret is one secret holding a JSON object.
`openbao://shop-db/dsn` is the field `dsn` of the secret named `<prefix>shop-db`. Key Vault and
Secret Manager do not allow `/` in names, so `team/erp-db` becomes `team--erp-db`. `turgon
secrets <spec>` prints each secret's name. The scheme of a reference is only a label, so
catalogs keep their references whichever manager a deployment uses.

```sh
aws secretsmanager create-secret --name turgon/shop-db --secret-string '{"dsn": "postgres://..."}'
helm upgrade turgon deploy/helm/turgon -n integrations --reuse-values \
  --set secrets.backend=aws --set secrets.aws.region=eu-central-1 --set secrets.prefix=turgon/ \
  --set serviceAccount.annotations.eks\\.amazonaws\\.com/role-arn=arn:aws:iam::123456789012:role/turgon
```

**Identity.** Pods sign in with the platform's workload identity, bound through
`serviceAccount.annotations`:

| Backend | Identity | Service account annotation | Access the identity needs |
|---|---|---|---|
| `aws` | IRSA or EKS Pod Identity | `eks.amazonaws.com/role-arn` | `secretsmanager:GetSecretValue` on the secrets, `kms:Decrypt` on their key if it has its own |
| `azure` | AKS workload identity (the chart labels the pods `azure.workload.identity/use`) | `azure.workload.identity/client-id` | the Key Vault Secrets User role |
| `gcp` | GKE Workload Identity | `iam.gke.io/gcp-service-account` | `roles/secretmanager.secretAccessor` |

Outside Kubernetes (the appliance, a VM), the SDKs' default chains apply: an instance role or
managed identity, or `AWS_*`, `AZURE_*` and `GOOGLE_APPLICATION_CREDENTIALS`.

**Checks and rotation.**
- `turgon check` reads every reference. It says how to create a missing secret, and which
  permission is missing if access is denied.
- A secret holding a plain value instead of a JSON object is refused, with the reason.
- Values are cached for five minutes (`TURGON_SECRETS_TTL`).
- Rotations reach running workers and `turgon mcp` as they do with OpenBao
  (`--secrets-refresh`, `SIGHUP`).

**Settings.**

| Variable | Used by |
|---|---|
| `TURGON_SECRETS` = `aws`, `azure` or `gcp`; `TURGON_SECRETS_PREFIX` | all three |
| `TURGON_AWS_REGION`, `TURGON_AWS_SECRETS_ENDPOINT` (a VPC endpoint) | AWS |
| `TURGON_AZURE_VAULT_URL`, `TURGON_AZURE_API_VERSION` (for clouds that lag behind, such as Azure Stack Hub) | Azure |
| `TURGON_GCP_PROJECT`, `TURGON_GCP_SECRETS_ENDPOINT` | Google Cloud |

**Verification.** Verified locally against emulators, with the real `turgon` binary:
- **AWS**, with moto: the SDK's SigV4 client read the DSNs, `turgon check` passed,
  `shop-orders-to-erp` ran, and a password rotation in Postgres and Secrets Manager reconnected
  the worker. The run waiting for approval then wrote with the new password.
- **Azure**, with Lowkey Vault: `DefaultAzureCredential` got a managed identity token and
  followed Key Vault's authentication challenge. The same run and rotation passed.
- **Google Secret Manager** is covered by unit tests against a fake of its REST API only.
- None of the three has been tested against a real cloud account yet.

#### Temporal: TLS and encrypted payloads

Everything Turgon passes through Temporal (events, mapped records, write requests and results,
failures) is stored in Temporal's database and shown in its UI. Set `TURGON_PAYLOAD_KEYS` to
encrypt it with AES-256-GCM before it leaves Turgon: a comma-separated list of `id:key`, each key
32 random bytes in base64 (`head -c 32 /dev/urandom | base64`). The first key encrypts; every key
listed decrypts, so to rotate put a new key first and drop an old one once no run you still need
used it. Turgon's workers, console and MCP servers must share the keys. Temporal's own UI then
shows ciphertext; the console decrypts. Failure messages are encrypted too, and the messages of
map and resolve steps never quote a record (what they would quote is in the encrypted details).

**Large payloads stay out of Temporal.** Temporal refuses payloads over a few MiB, and a large
event (a payroll export, a big webhook) would otherwise fail its run. Any payload over 256 KiB
is stored in Turgon's database (`turgon_payloads`, encrypted when payload encryption is on) under
a name derived from its content, so the same payload encoded again is stored once; only that
reference, itself encrypted, goes through Temporal, and reading it back checks the content. With
payload encryption on, the name is an HMAC keyed per payload key (`hmac:<key id>:...`), so it
does not reveal a payload someone could guess; after a key rotation, payloads are named with the
new key, and those named with an old one are read as long as that key is listed. Without
encryption the name is the plain SHA-256. These
database calls run in workflow code, so Temporal's deadlock detector is paused around them.
Workers, the console and the MCP servers need `--database-url` to read them. The worker prunes
payloads no run has read for `--payload-retention` (60 days; keep it longer than Temporal's
history retention). Measured live with encryption on: a 40,000-line payroll export (4 MB as an
event) ran as one run, approved and posted as a 40,001-line journal entry.

Connect to Temporal over TLS with `--temporal-tls`, a CA with `--temporal-ca`, mutual TLS with
`--temporal-cert` and `--temporal-key`, and to Temporal Cloud with `TURGON_TEMPORAL_API_KEY`
(each flag also reads `TURGON_TEMPORAL_*`). In the chart:

```sh
kubectl -n integrations create secret generic turgon-temporal \
  --from-literal=payloadKeys="2026-09:$(head -c 32 /dev/urandom | base64)"   # and apiKey=... for Temporal Cloud
helm upgrade turgon deploy/helm/turgon -n integrations --reuse-values \
  --set temporal.existingSecret=turgon-temporal \
  --set temporal.tls.enabled=true --set temporal.tls.existingSecret=temporal-mtls \
  --set temporal.tls.caKey=ca.crt --set temporal.tls.certKey=tls.crt --set temporal.tls.keyKey=tls.key
```

#### Metrics and alerts

Every process serves Prometheus metrics at `/metrics`. Workers serve them on their health port,
and the console and MCP servers use `--metrics-listen`.

| Metric | What it counts |
|---|---|
| `turgon_runs_finished_total{workflow,outcome,reason}` | Finished runs; `reason` is why a run failed (`TurgonInvalid`, `TurgonUnresolved`, `TurgonCompensationFailed`, …). |
| `turgon_run_active_seconds{workflow}` | A run's duration **without** the time it waited for people. Recipe latency SLOs use this, so they measure Turgon and the target systems, not approvers. |
| `turgon_approvals_total{workflow,decision}`, `turgon_approval_wait_seconds` | Decisions (approved, rejected, timed_out) and how long people took. |
| `turgon_writes_total{target,operation,status}`, `turgon_write_duration_seconds` | Governed writes by outcome (committed, duplicate, denied, rejected, failed, compensated), and target latency. |
| `turgon_breaker_open{target}` | 1 while a target's circuit breaker refuses writes. |
| `turgon_events_total{workflow,via}`, `turgon_poll_errors_total`, `turgon_last_poll_success_timestamp_seconds` | Events read by polling or from the webhook inbox, and whether polling works. |
| `turgon_webhooks_total{endpoint,event,result}` | Deliveries: accepted, ignored, unauthenticated, invalid. Only configured endpoints become labels. |
| `turgon_sweep_passes_total{workflow,result}`, `turgon_sweep_records_total{workflow,kind}` | Sweep passes (ok, error), and the linked records they asked about, found gone, started or skipped. |
| `turgon_sweep_pending{workflow}`, `turgon_sweep_last_round_timestamp_seconds`, `turgon_sweep_every_seconds` | Records found gone once and waiting for the next round; when a sweep last finished a round, and how often it is due. |
| `turgon_undos_open{workflow}` | From the console: writes recent runs could not undo that no one has undone again or marked fixed. |

The Temporal SDK's own metrics (`temporal_*`: task latencies, pollers, workflow outcomes by task
queue) go to the same endpoint.

With `--set monitoring.podMonitor.enabled=true --set monitoring.rules.enabled=true`, the chart
adds a PodMonitor and a PrometheusRule. The rule includes **one latency alert per recipe**, from
the `slo.p95Latency` compiled into its spec, plus these alerts:

- Runs failing above a ratio.
- A saga that could not undo its writes (critical).
- Writes not undone still waiting for a person, after 30 minutes.
- Records waiting for a data steward.
- Approvals timing out.
- Stalled polling.
- An open circuit breaker.
- Bursts of forged webhooks.
- A sweep failing every pass for `sweepFailingMinutes` (60).
- A sweep overdue: no round finished in `sweepOverdueRounds` (3) of its periods.
- A sweep with more than `sweepPending` (50) records found gone at once. That may mean the
  source stopped answering them, a permission or filter change, rather than real deletions:
  check before the next round starts their deletion recipe.

**Runbooks:** each alert carries a `runbook_url`, `<runbookBaseURL>/<alert>.md`. The pages are in
[`docs/runbooks`](docs/runbooks/README.md), one per alert, each with what it means, its impact, how
to investigate and what to do. `monitoring.rules.runbookBaseURL` defaults to this repository's
copy; point it at your own to add your team's steps. The operator's per-Integration SLO rules
carry the same link: the chart passes the value to the operator as `--runbook-base-url`.

**Alerts in the console:** with `--prometheus-url` (chart value `console.prometheusURL`), the
console reads Turgon's alerts pending or firing from Prometheus (`/api/v1/alerts`, alert names
starting with `Turgon`). The Integrations page shows them on each recipe's card, with their
summary, how long they have been active and a link to their runbook:
- an alert with a `workflow` label (most of them), on that recipe;
- an open circuit breaker (`target`), on the recipes that write to that system;
- webhook rejections (`endpoint`), on the recipes that system triggers.
Others, such as change capture holding write-ahead log, are listed under "Other alerts". A tile
counts the alerts firing. Only `http(s)` runbook links are kept. If Prometheus cannot be read,
the page says so and shows the rest. `GET /api/alerts` returns them. With `allowAllEgress: false`,
add Prometheus to `networkPolicy.egressRules`.

**One Prometheus, several installations:** every rule keeps the `namespace` label the
PodMonitor's scrape adds (`sum by (namespace, workflow)`, and so on), so each installation's
alerts stay apart. The console shows only its own namespace's (`--alerts-namespace`, by default
its pod's, which the chart passes as `POD_NAMESPACE`); alerts without the label are kept.

**Silencing an alert:** with `--alertmanager-url` too (chart value `console.alertmanagerURL`),
the page shows which alerts a silence mutes (until when, by whom), and an operator can silence
one from its card:
- for 1 hour, 4 hours, a day or a week, with a reason;
- the silence matches all the alert's labels, so it mutes that alert only;
- only an alert of Turgon's that Prometheus shows pending or firing can be silenced;
- the reason goes into the audit log (`alert.silenced`) before the silence is made, and into the
  silence's comment, created by the operator.
A silenced alert no longer counts as firing on the page. It needs `--database-url` for the audit
log. `POST /api/alerts/silence` takes `{labels, for, note}`.

CI checks the rules with `promtool` and tests the alerts against synthetic series
(`deploy/helm/turgon/ci/alerts-test.yaml`).

#### Backup and restore

Turgon's state lives in its Postgres database: idempotency records, cursors, the webhook inbox,
cross-references and the audit log. Temporal keeps runs in its own database, which you back up
with Temporal.

With the chart's CloudNativePG cluster, enable continuous backup to S3-compatible storage. It
uses the Barman Cloud plugin, installed next to the operator. WAL is archived continuously and a
base backup is taken daily:

```sh
kubectl -n integrations create secret generic turgon-backup-s3 \
  --from-literal=ACCESS_KEY_ID=... --from-literal=ACCESS_SECRET_KEY=...
helm upgrade turgon deploy/helm/turgon -n integrations --reuse-values \
  --set database.cloudNativePG.backup.enabled=true \
  --set database.cloudNativePG.backup.destinationPath=s3://turgon-backups/prod \
  --set database.cloudNativePG.backup.credentialsSecret=turgon-backup-s3
```

To restore, install a release whose cluster is created from the backup. Omit `targetTime` to
restore the latest state, or give one to restore to that point:

```sh
helm install turgon-restored deploy/helm/turgon -n integrations -f my-values.yaml \
  --set database.cloudNativePG.recovery.enabled=true \
  --set database.cloudNativePG.recovery.serverName=turgon-turgon-db \
  --set 'database.cloudNativePG.recovery.targetTime=2026-09-28 10:00:00+00' \
  --set database.cloudNativePG.backup.serverName=turgon-turgon-db-2   # archive under a new name
```

The chart refuses a restored cluster that would archive over the backup it came from.

After any restore, check the audit log's hash chain and compare its head with one recorded
elsewhere:

```sh
bin/turgon audit verify --database-url "$RESTORED_DATABASE_URL"
```

Someone who can write to the database could rebuild a consistent chain, so anchor it outside the
database: `turgon audit anchor --key anchor.key --out anchors.jsonl` signs the log's head with an
Ed25519 key (`turgon keygen`) and appends it to the file. Run it on a schedule from a place the
database's administrators cannot write, and keep the file there (a WORM bucket, another system,
the SIEM). Then `turgon audit verify --anchors anchors.jsonl --public-key anchor.pub` also fails
when the log was cut short or rewritten after any anchor.

`--out` and `--anchors` also take `s3://bucket/prefix`: each anchor is then its own object in an
S3-compatible bucket (AWS S3; MinIO or Google Cloud Storage through `AWS_ENDPOINT_URL_S3`). With
the bucket's Object Lock in compliance mode, no one can remove an anchor during its retention,
not even with the key or the cluster. In the chart, `audit.anchor` runs it as a CronJob (every
30 minutes by default), with the key from a Secret and the bucket's credentials from `envFrom`
or a service account bound to a cloud identity; it refuses an `out` that is not a bucket. With
`monitoring.rules`, `TurgonAuditAnchorStale` fires when no anchor job succeeded for two hours,
including when one never did since the CronJob was created (from kube-state-metrics). The job's
pod takes the chart's pod settings (security context, node selection, tolerations), and
`audit.anchor.serviceAccountName` gives it its own service account, for a cloud identity that
can write to the bucket while the workers cannot. Giving `turgon_audit` another owner
than the role Turgon connects as stops that role from switching off the append-only triggers;
the SQL is in `docs/security/threat-model.md`.

For a Postgres you run yourself, `scripts/restore-drill.sh SOURCE_URL SCRATCH_URL` rehearses a
logical backup and restore. It checks that the restored audit chain has the same head, that
every table has the same row count, and that an entry edited in the copy is caught. CI runs it.

#### Agents behind agentgateway

With `agents.enabled`, the chart runs [agentgateway](https://agentgateway.dev) (v1.5.0) in front
of one `turgon mcp` per spec, as the architecture's agent gateway (§7.7). The MCP servers run in
the gateway's pod and listen on loopback only, so the gateway is the only way in and the only
party that can set the identity headers they trust.

```sh
helm upgrade turgon deploy/helm/turgon -n integrations --reuse-values \
  --set agents.enabled=true --set 'agents.writes={shop-orders-to-erp}' \
  --set agents.gateway.issuer=https://login.example.com \
  --set agents.gateway.jwksURL=https://login.example.com/.well-known/jwks.json \
  --set 'agents.gateway.audiences={turgon}' --set agents.gateway.rateLimit=100/1m
```

Agents connect to `/<spec>/mcp` with a bearer token from your identity provider. The gateway
requires a valid token and drops it before forwarding; it passes the agent (`azp` claim), the
user it acts for (`sub`) and the roles (`roles`, a list) as headers, and when a claim is missing
it removes the header rather than forwarding one a caller sent. It lists and allows tools by
risk tier: read tools for `integration-reader` or `integration-operator`, write tools for
`integration-operator`, so agents never see tools they cannot use. Turgon's own policy still
decides, and audits, every call. The claims, audiences and a per-spec rate limit are
configurable. The configuration is generated from the specs at start by
`turgon gateway-config`, which you can also run yourself; `helm test` has agentgateway
validate it.

`turgon check -s spec.json` is the pipeline's Connect stage: it tests each connection (reachability,
tables, columns, unique keys, privileges; Salesforce login, objects and field access) and prints a
plain-language fix for each failure. `deploy/flux/turgon.yaml` shows pull-based delivery with Flux,
cosign verification and automatic rollback. The image is built by the `Dockerfile` (distroless,
non-root, static binary).

### The Turgon operator

With `operator.enabled`, the chart installs `turgon-operator` and the `Integration` CRD
(`turgon.dev/v1alpha1`, short name `tint`). Each spec in `specs` becomes an Integration. More
can be applied with kubectl, e.g. from a CI pipeline that compiles and signs them:

```sh
bin/turgon compile -c catalog shop-orders-to-erp -o shop.json --sign-key signing.key
bin/turgon integration -s shop.json --replicas 3 | kubectl apply -n turgon -f -
kubectl get tint -n turgon
# NAME                 SPEC                 LEVEL   READY   VALID   AVAILABLE
# shop-orders-to-erp   shop-orders-to-erp   L1      3       True    True
```

- **A spec is checked before it is rolled out.**
  - The operator parses the spec strictly: a field the schema doesn't know is refused.
  - It checks the digest and, with `specSigning.trustedKeys`, the signature.
  - A spec that fails any of these is not rolled out. The Integration reports
    `SpecValid=False` with the reason, and a warning event is recorded.
  - The workers keep running the last valid spec, so a tampered or unsigned spec never
    replaces a working one.
- **Versions are immutable.** Each spec version is its own immutable ConfigMap
  (`<name>-spec-<digest>`). Pods of the old version keep their spec until the rolling update
  replaces them. Old versions are deleted once every worker of the new one is ready.
- **Derived from the spec.**
  - The webhook Service and Ingress route exactly the paths of the spec's webhook events.
    They are removed when a new spec has none.
  - A PrometheusRule per Integration carries its latency SLO alerts
    (`monitoring.rules.enabled`).
- **Workers** come from a pod template the chart renders (image, database, Temporal,
  secrets, security settings). The operator adds the spec, arguments, ports and probes.
  `spec.replicas`, `spec.paused` (scale to zero; events wait at their sources),
  `spec.resources` and `spec.webhooks` are set per Integration. A large spec can be read from
  a ConfigMap with `spec.specFrom`; editing that ConfigMap rolls it out.
- **Status** records the running spec's name, digest, level and signing key, its workflows,
  ready workers, webhook paths, and the `SpecValid` and `Available` conditions.
- **Permissions and availability.** The operator acts only in its namespace, with a Role
  limited to what it manages. Several replicas elect a leader.

`make envtest` fetches a kube-apiserver and etcd. With `KUBEBUILDER_ASSETS` pointing at them,
`go test ./pkg/operator` runs the operator against a real API server.

### Appliance: one host, no Kubernetes

For sites without Kubernetes, and for sites with no internet access at all, releases include
an offline bundle, `turgon-appliance-<version>-linux-<arch>.tar.gz`. It contains:

- `turgon`;
- a single-node Temporal server: the Temporal CLI 1.4.1, built from source, persisted in SQLite;
- sandboxed systemd units;
- an installer that checks every file against `SHA256SUMS` before installing.

`make appliance` builds the bundle locally; see [`deploy/appliance/README.md`](deploy/appliance/README.md).

```sh
sudo ./install.sh --with-postgres          # PostgreSQL from the distribution, or your own
sudo install -o turgon -m 0640 shop.json /var/lib/turgon/specs/shop.json
/opt/turgon/bin/turgon appliance status
# NAME  STATE    DIGEST        LEVEL  PID    RESTARTS  NOTE
# shop  running  d4a93c4cfa21  L1     27553  0         b52bfeed2109 never became ready: ... set TURGON_SECRET_SALESFORCE_PROD_JWT
```

`turgon appliance run` supervises one worker per spec in `/var/lib/turgon/specs`, much as the
operator does for Integrations:

- **Checks before anything runs.** Each spec is parsed strictly and its digest is checked;
  with `TURGON_TRUSTED_KEYS` set, its signature too. A spec that fails is refused and the last
  valid version keeps running.
- **Safe version switches.** A new version starts next to the old one, which stops only when
  the new one is ready. A version that doesn't become ready is given up, with its reason
  shown by `status`, and the old one keeps serving.
- **Workers are restarted** with backoff when they exit.
- **Specs are immutable while they run.** Each version runs from an immutable copy of its
  spec.
- **`turgon appliance status` exits non-zero** while anything needs attention, so a
  monitoring check can call it.

### Governance: signed specs, mapping review, trained matching

**Signed runtime specs.** A compiled spec carries everything a worker enforces, including the
recipe's OPA policy packs. Its digest only catches accidental changes: anyone who can edit the
ConfigMap can loosen a policy and recompute the digest.
- The pipeline that compiles specs signs them with an Ed25519 key. The signature covers the
  name, the certification level and the digest.
- Workers, MCP servers and the gateway config load only specs signed by a trusted key. Changing a
  policy, or relabelling a spec's level, therefore has to go through that pipeline.
- A spec may carry several signatures, for key rotation.

```sh
bin/turgon keygen --out pipeline                        # pipeline.key (secret store), pipeline.pub
bin/turgon compile -c examples shop-orders-to-erp -o shop.json --sign-key pipeline.key
bin/turgon --trusted-keys pipeline.pub run -s shop.json  # or TURGON_TRUSTED_KEYS; unsigned specs are refused
helm upgrade turgon deploy/helm/turgon --reuse-values --set-file specSigning.trustedKeys=pipeline.pub
```

**Mapping review in the console.** Mapped fields below the confidence threshold wait in the
catalog's review queue.
- A data steward approves or rejects each one on the Catalog page. A rejection needs a reason, so
  the mapping's author can fix it.
- A decision holds for one expression of one mapping version: changing the expression puts the
  field back in the queue.
- Decisions are stored in Turgon's database and audited under the steward's name. Only fields
  actually in the queue can be reviewed.
- The console's reports apply the decisions. So does the compile pipeline, with
  `turgon compile --reviews-db "$TURGON_DATABASE_URL"`: an approved field no longer blocks its
  recipe, and a rejected one fails it with the steward's reason. The `approved: true` flag in
  mapping files remains the GitOps alternative.

**Identity matching trained per deployment.** Matching uses a Fellegi-Sunter model. How much
"same company email domain" or "same name" says about two records depends on the data. For
example, a marketplace that masks buyers behind one relay domain makes a shared domain nearly
meaningless.

`turgon identity train` estimates each comparison's weights from the deployment's own links:
- records linked to one master record are matches, and records of different ones are not;
- where data is thin, the estimates lean on the defaults;
- both models are evaluated on held-out master records, and the trained one is stored only if it
  is at least as precise.

Resolve steps then use it, and the training is audited.

```sh
bin/turgon identity train --entity Customer --threshold 0.95 --dry-run   # report only
bin/turgon identity train --entity Customer --threshold 0.95             # store for workers
```

### Releases and verifying them

Pushing a tag such as `v0.2.0` runs `.github/workflows/release.yml`. It tests, builds a multi-arch
image with build provenance, blocks on critical vulnerabilities (Trivy), and publishes:

- `ghcr.io/fduser123-coding/turgon:<version>`, signed with cosign and carrying a signed SPDX SBOM;
- the Helm chart at `oci://ghcr.io/fduser123-coding/charts/turgon`, signed;
- a GitHub release with static binaries, `SHA256SUMS` and its Sigstore bundle, and a source SBOM.

Signing is keyless (Sigstore with GitHub's OIDC token), so there is no signing key to protect;
the signature names the workflow that made it. To verify:

```sh
ID='^https://github\.com/FDuser123-coding/Turgon/\.github/workflows/release\.yml@refs/tags/v'
ISSUER=https://token.actions.githubusercontent.com
cosign verify ghcr.io/fduser123-coding/turgon:0.2.0 --certificate-identity-regexp "$ID" --certificate-oidc-issuer $ISSUER
cosign verify-attestation --type spdxjson ghcr.io/fduser123-coding/turgon:0.2.0 --certificate-identity-regexp "$ID" --certificate-oidc-issuer $ISSUER
cosign verify-blob --bundle SHA256SUMS.sigstore.json --certificate-identity-regexp "$ID" --certificate-oidc-issuer $ISSUER SHA256SUMS
```

In the cluster, `deploy/kyverno/verify-turgon-images.yaml` admits Turgon pods only with an image
signed by that workflow and a signed SBOM, and pins the verified digest; the Flux example
checks the chart's signature against the same identity. CI checks every shipped Go and npm
dependency against the license policy (`scripts/check-licenses.sh`: Apache-2.0, MIT, BSD, ISC
and MPL-2.0 pass; anything else needs a recorded review).

### Console demo on Vercel

Vercel builds only the console, in demo mode with sample data (`vercel.json`, `.vercelignore`):
the real API runs inside the customer's environment and is never exposed publicly. The demo
build is labelled as such, keeps decisions in the browser tab, and its sample data is not part
of the console embedded in `turgon`.

Run IDs are `<workflow>/<event id>`, so an event starts at most one successful run. A failed
run can be retried; writes it already committed are recognized by their idempotency keys.
Integration tests use a real Postgres when `TURGON_TEST_DATABASE_URL` is set
(`make test-integration`); workflow tests use Temporal's in-process test server.

## Continuous integration

`ci` runs on every pull request and on main. Its jobs are `test`, `console`, `chart`,
`connectors`, `connectors-cpp`, `splink`, `appliance`, `licenses` and `plugins`. The `test` job runs Go tests with
Postgres, envtest and the race detector, `govulncheck`, and a restore drill.

- **`ci-ok`** passes only when every other job passed. Make it the one required check on main,
  so a pull request cannot be merged while a job fails or still runs. A new job is covered once
  it is added to `ci-ok`'s `needs`, with no settings change. On GitHub: Settings → Rules →
  Rulesets → New branch ruleset, target the default branch, enable *Require status checks to
  pass*, add `ci-ok`, and enable *Require branches to be up to date before merging*. The classic
  branch protection under Settings → Branches does the same.
- **`vulncheck`** runs `govulncheck` on main every night (03:17 UTC) and on demand. When it finds
  a vulnerability, it opens an issue titled `govulncheck: known vulnerabilities in reachable code`,
  or comments on the one already open, with the advisory, where it was found and the fixed
  version. A new Go advisory (GO-2026-6859, fixed in Go 1.26.11) otherwise first showed as a
  failing pull request that had not caused it.
- **Dependabot** (`.github/dependabot.yml`) keeps Go modules, the console's npm packages, the
  connectors' Gradle dependencies, the Splink image's Python packages, the example plugin's
  crates, the Dockerfiles' base images and the workflows' actions current: once a month, every
  update of an ecosystem (majors included) in one PR, so at most seven a month; a red group gets
  its fixes before it merges (the plugin's always needs `scripts/build-plugins.sh`). Turn on *Dependabot security
  updates* (Settings → Code security) and an advisory in any of them becomes a PR that fixes it
  as soon as it is published, instead of a red check on an unrelated change. The Go toolchain
  itself (the `go` line of `go.mod`) is the nightly `vulncheck`'s.

## Layout

| Path | Architecture | What it is |
|---|---|---|
| `apis/v1alpha1` | §3, §7, §18, App. A–B | Object model: `ConnectorManifest`, `Recipe`, `Mapping`, `SlotContract`, `Plugin`, `StackBlueprint`, `PolicyPack`, with schema validation |
| `pkg/spec` | §2 "declarative everything" | Strict YAML/JSON loader (unknown fields are errors) |
| `pkg/catalog` | §7.1 versioning | Index with semver resolution of refs like `sf-opportunity-to-order@3` |
| `pkg/verifier` | §7.5, §18.1 | Verifier stages: schema, resolve, permitted interfaces, slot contracts, mappings/review queue, policy, capacity; computes L0–L3 |
| `pkg/compiler` | §7.5, AD-04 | Recipe/blueprint → `RuntimeSpec` (connectors, topics, workflows, plugins with grants, MCP tool descriptors, policies, monitors) |
| `pkg/writeguard` | §8 | Idempotency, policy, validation, simulation-first, approval gates, rate governor, circuit breaker, read-your-writes, metering, sagas with compensation |
| `pkg/policy` | §9, App. C | Policy decision interface and the built-in write-back default; `opa/` evaluates and tests Rego packs with Open Policy Agent |
| `pkg/audit` | §9 | Append-only, hash-chained audit log with tamper detection |
| `pkg/mapping` | §7.4 | JSONata evaluation of mapping sets. jsonata-go 1.5.4 rewrites a compiled `~>` application in place (the second document got an argument too many) and names built-in functions on one shared object (a data race between concurrent activities): expressions with `~>` are compiled again for each document, and evaluations are serialized |
| `pkg/engine` | §7.6, §8, AD-04/06 | One generic Temporal workflow that interprets any compiled workflow, and one for agent writes; activities for map, resolve, two-phase governed writes and compensation; durable approval signal; event dispatcher; webhook receiver with a durable inbox, reconciled by polling |
| `pkg/operator`, `cmd/turgon-operator`, `apis/operator` | §11 | The Kubernetes operator: the Integration CRD and its reconciler |
| `pkg/appliance`, `deploy/appliance` | §11 | The single-host appliance: `turgon appliance`, systemd units, the offline bundle's installer |
| `pkg/connector` | §7.1 | Runtime connector interfaces, registry, secret resolution; `postgres/` is the native Postgres connector (outbox and change capture events, rollback dry-runs, idempotent writes); `salesforce/` reads by SOQL and the Bulk API 2.0, and subscribes over the Pub/Sub API (`pubsub/`: the gRPC wire protocol); `debezium/` consumes Debezium change events from Kafka |
| `pkg/secrets` | §9 | Secret references resolved from OpenBao or HashiCorp Vault (KV v2), signing in with Kubernetes service accounts, AppRoles or tokens; or from AWS Secrets Manager, Azure Key Vault and Google Secret Manager with the platform's workload identity |
| `pkg/connector/sqldb` | §7.1 | The generic SQL connector (`sql`): SQL Server, Oracle, MySQL/MariaDB and PostgreSQL through `database/sql`; idempotent inserts by key, updates, stored procedure calls, rollback dry runs, events past an integer position column; names checked as plain identifiers, values bound |
| `pkg/connector/files` | §7.1 | File exchange (`files`): CSV files in a local folder or over SFTP (host key pinned), one event per settled file, one file per written record (temporary name, then in place) |
| `pkg/connector/odoo` | §7.1 | Odoo 19+ through the JSON-2 API: creates with one2many lines, found again by a reference field on retry, dry-run with `onchange`, cancelled or unlinked as a saga's undo; `search_read` polling on `write_date`; values converted by `fields_get` types; check and discovery from `fields_get`; `odootest/` fakes the API |
| `pkg/connector/rest` | §7.1 | Generic HTTP JSON API connector configured per connection: cursor-polled list or search events (ascending, or newest-first paged back to the cursor), also received as signed webhooks (Stripe, Shopify, generic HMAC), reads, templated JSON or form-encoded writes, captured updates with preview, confirmation and restore; bearer, API-key header, basic and OAuth 2.0 client-credentials auth; `shoptest/`, `stripetest/`, `hubspottest/`, `magentotest/`, `sfcctest/`, `navtest/` and `tsetest/` fake the Shopify Admin, Stripe, HubSpot CRM, Magento, Commerce Cloud, Dynamics NAV and TeamSystem Enterprise APIs |
| `pkg/connector/remote`, `proto/` | §7.1 | The connector protocol (gRPC) and its Go client: connectors running in a sidecar, configured per endpoint with resolved secrets, reconfigured after a sidecar restart |
| `connectors/` | §7.1 | Camel/Java connectors: `sdk` (the protocol's server, Camel routes per operation), `sap-ecc` (BAPIs over RFC through SAP JCo), `sap-ecc-fake` (an in-memory ECC), `powerbi-export` (Power BI push datasets as an Entra service principal), `powerbi-fake` (a fake Entra and Power BI), `shopify` (the GraphQL Admin API), `shopify-fake` (a fake store), `stripe` (invoices and paid-invoice events), `stripe-fake` (a fake account), `dynamics-ax` (AX 2012 through AIF SOAP), `dynamics-ax-fake`, `mainframe` (CICS, IMS and IBM i programs with copybook records, over MQ or data queues), `mainframe-fake`, `legacy-pricecalc` (a module `turgon legacy translate` writes) |
| `connectors-cpp/` | §7.1 | C++ connectors: `sdk` (the protocol's server for C++), `file-ledger` (the reference connector) |
| `pkg/legacy` | §7.1, §7.4 | `turgon legacy`: reads COBOL, copybooks, SQL DDL and RPG; drafts mainframe connections, mappings (origin `ai`, from an AI agent: Claude, OpenAI-compatible, Gemini, Vertex AI, Bedrock) and a report; translates programs into Java connector modules for review |
| `pkg/legacytools` | §7.4 | `turgon legacy serve`: the legacy tools for other AI agents, over MCP (stdio or HTTP) and A2A |
| `pkg/connector/salesforce` | §7.1, §13 | Native Salesforce connector: OAuth JWT bearer or client credentials, SOQL polling on `SystemModstamp`, updates that record previous values, restore for compensation; `sftest/` is a fake org for tests |
| `pkg/store/pgstore` | §7.2, §7.3, §8 | Turgon's state in Postgres: idempotency records with leases, source cursors, identity cross-references, the webhook inbox, metadata snapshots |
| `pkg/meta` | §7.2 | The metadata graph: catalogs of what each system holds, their digests, drift between snapshots, and what uses each field |
| `pkg/semver` | | Version constraints (`^`, `~`, partial, `>=`) |
| `pkg/agent` | §7.7, §8 | MCP server and A2A agent: business read tools, and write tools that start approval-gated writes; gateway identity, per-call policy and audit; agentgateway configuration |
| `pkg/notify` | §7.3, §8 | Notifications when a run needs a person: Slack, Microsoft Teams, or a signed JSON webhook, with console links |
| `pkg/identity` | §7.3 | Record matching: normalized identifying attributes, Fellegi-Sunter scoring with Jaro-Winkler names, suggestions and the automatic-match decision |
| `pkg/console` | §7.2, §7.3, §12 | Console API (runs and retries, approvals, the data-steward queue, audit, catalog, the metadata graph), OpenID Connect sign-in or proxy authentication, embedded web app |
| `console/` | §12 | The web console: React + TypeScript, built with Vite |
| `deploy/` | §9, §11 | Helm chart, Flux example, Kyverno signature policy, Troubleshoot preflight spec |
| `cmd/turgon` | §12 CLI | `validate`, `verify`, `compile`, `audit verify`, `run`, `pending`, `approve`, `retry`, `xref set`, `secrets`, `console`, `check`, `discover`, `mcp`, `gateway-config`, `legacy analyze`, `legacy translate` |
| `pkg/plugin` | §18.4 | Logic plugin host: wazero sandbox speaking the Canonical ABI of `turgon:stack/logic-plugin` 0.1.0 and 0.2.0; `runner/` enforces grants, reads through the write guard, proposes governed writes, makes HTTP requests with host-inserted secrets, delivers events between plugins and audits each invocation |
| `pkg/netguard` | §9 | Keeps requests Turgon makes for others (A2A push notifications, plugins' HTTP) on public addresses |
| `wit/turgon-stack.wit` | §18.4 | Host interface for Wasm plugins (0.2.0; `wit/0.1.0/` keeps the first version) |
| `examples/` | App. A–C, §18.5 | SAP ECC, Salesforce, Shopify, Stripe, HubSpot, Power BI connectors and connections; slot contracts; the `eu-distributor-core` blueprint |

## Design notes

- **Sanctioned interfaces only.** A manifest declares permitted and prohibited interfaces; a
  recipe that reaches a prohibited path (e.g. SAP ODP-RFC) is blocked at L3 with the reason.
- **Operations, entities and events on manifests.** Appendix A doesn't list them, but the
  verifier needs them to check recipes and slot contracts, so manifests declare named
  operations with a direction, interface, risk tier and compensation.
- **Slots over tools.** Recipes may name a slot (`erp`) instead of a tool (`sap-ecc`). In a
  blueprint, agent tools are generated from slot contracts, so `create_sales_order` keeps its
  name and meaning when the ERP behind it is swapped; the swap is re-verified against the contract.
- **A slot names its connection.** In a blueprint, `slots.erp: { plugin: sap-ecc, connection:
  ecc-prod }` binds the slot to the Connection that configures the plugin's connector in this
  stack: the system's address, secret reference, limits and connector configuration. The
  connection's connector must be the plugin's, in the plugin's version range, and the contract
  is checked against the connection's view of the connector. A slot without a connection is a
  warning: its connector would run with no configuration and the manifest's default secret.
- **Every write has an undo.** Write steps without a compensation are rejected; high-risk writes
  cannot disable approval.
- **Connections.** A `Connection` binds a connector to one system (pipeline stage 1). Generic
  connectors like Postgres get their entities, events and operations from it, but only
  through interfaces the connector's manifest permits.
- **Policy is Rego, evaluated by OPA.** Each recipe's writes are decided by its own policy
  packs (compiled into the runtime spec, so the digest covers them), combined in the package
  `turgon.writeback` through `allow`, `require_approval`, `reasons` and `deny`. A `deny` stops a
  write before anyone is asked to approve it. `turgon verify` compiles the packs and runs their
  `test_` rules; a failing test blocks deployment. Recipes without a `turgon.writeback` pack
  use the built-in default, which a test keeps identical to `examples/policies/writeback-default.yaml`.
- **Approvals bind to content.** A pending approval carries the SHA-256 of the write request;
  a decision must echo it and name the waiting step, so an early, stale or misdirected
  decision can never approve a write nobody looked at.
- **The target's dry run is checked, not only shown.** A write's `checkAmount` compares the
  amount with the one the target's simulation computes, and a difference asks a person.
- **Two-phase writes.** The write guard's `Prepare` (policy, validation, dry-run) and
  `Commit` phases let a workflow wait durably for a person between them.
- **Write outputs.** A write step's `output` puts its result into the document, so later steps
  can use it (the ERP order number linked back to Salesforce).
- **Write links.** A write step's `link: {entity, id, master}` records the record it made as a
  cross-reference to a document field. A later event from the target about that record then
  resolves back to it (an order deleted in Exact Online, back to its Shopify order).
  - **Every Shopify saga links its ERP order** (version 1.1) to the Shopify order's ID
    (`shopifyId`), by the ERP's own ID:

    | Saga to | ID in the result |
    |---|---|
    | `erp-db` | `id` |
    | SAP S/4HANA | `id` (the sales order number) |
    | NetSuite | `id` (from `Location`) |
    | Business Central | `id` |
    | SAP Business One | `DocEntry` |
    | Odoo | `id` |
    | QuickBooks Online | `Id` |
    | Xero | `InvoiceID` |
    | Exact Online | `OrderID` |

  - **A link that cannot be made fails the run, and its writes are undone,** so a wrong `id` path
    shows in the first test rather than as missing links later. That happens when the result
    lacks the ID or the document lacks the master, or either is not a string or a number (an
    object at the path is a wrong path). Each saga's engine test checks its link.
  - **An undone write loses its link.** When a saga compensates a linked write, it also removes
    the link, if it still leads to the same record. That includes a link the store took even
    though its activity then failed.
    - The link goes before the undo, so nothing (a sweep finding the record gone) sees the
      record gone while its link still leads back.
    - If the undo then fails, the write stands, and its link is made again. The target's event about the undo (the order
    deleted or cancelled) then finds no link, and its run ends without writing.
  - **Links are kept by connection name.** In a stack, a write through the `erp` slot links
    its order under the slot's Connection (`quickbooks`), not under `erp`. A recipe that names
    the connection itself, such as the deletion recipe on its own, then resolves it, and so do
    links that `turgon xref load` made by connection.
    - The compiled spec says which: a trigger's and a write's `system` is the Connection when
      the endpoint is a slot bound to one. On its own, a recipe's endpoint is the connection,
      and `system` is left out.
    - Links that earlier releases kept under a slot's name are still found. A resolve that
      misses under the connection's name reads the slot's, and moves the link, with the
      attributes kept for matching, to the connection's name. If the connection already has a
      link for that record, that link is kept, and it gains the attributes it lacked.
    - Runs started before the upgrade finish on the names they started with, because their
      spec travels with them.
    - **Upgrade workers first.** A worker reads specs strictly, so one from before this release
      refuses a blueprint spec that names a `system`. Upgrade the workers, then recompile and
      roll out the blueprints.
- **Unknown references can end a run.** A resolve step with `ifUnknown: skip` (exact strategy)
  ends the run without writing when the reference has no cross-reference, instead of asking a
  data steward. Use it for events about records Turgon never linked.
  - **Where the reason goes:** into the run's result (`skipped`) and its Temporal memo
    (`turgon.skipped`). The console's list of runs and `turgon runs` read the memo, so they need
    no request per run.
  - **Measured live:** an order made in Odoo by hand, then cancelled, was listed by
    `turgon runs --skipped` as `skipped … 02-resolve: a SalesOrder from odoo-erp without a
    cross-reference` (`1 of the last 1 run(s) were skipped`).
- **Document fields, by convention or by name.**
  - **Resolve steps:** by default they read `<entity>Ref` and set `<entity>Id` (`customerRef` →
    `customerId`). `ref` and `into` name other fields (`ref: buyerEmail`, `into: soldTo`).
  - **Amount for approval thresholds:** by default it is the first of `netValue`, `amount` and
    `totalAmount`. A write step's `amount` names another field, as a dotted path for a nested
    one (`totals.gross`). Numbers sent as strings (`"310.00"`) count.
  - **`turgon verify` checks both against the preceding mapping.** A resolve step whose reference
    the mapping does not set would fail every run. An amount the mapping does not set would show
    the thresholds 0 and let every write past them. Either is an error.
  - **Measured live:** against a Temporal 1.28 dev server and the fakes, with
    `shopify-store-orders-to-s4` resolving `into: soldTo` and the S/4HANA connection mapping
    `SoldToParty: soldTo`. The approval's payload had `soldTo: 17100001` and no `customerId`,
    and the order became sales order 36296140 for that sold-to party.
- **Deterministic output.** The compiler sorts everything and hashes canonical JSON, so runtime
  specs can live in Git and be diffed, signed and rolled back.

## Security

`docs/security/threat-model.md` describes what Turgon protects, its trust boundaries, what
defends each one in the code, what is still open, and the scope for an external penetration
test.

## Not built yet

In rough roadmap order (§16, §19): a REST API without an OpenAPI description has its records
sampled, so a field becoming required is seen only once a write has been refused without it; the
next discovery then warns every flow that creates those records. Debezium topics in JSON Schema and Protobuf are
tested with records built as Confluent's converters build them, not yet against Kafka Connect itself
(Avro was). Managed subscriptions are tested against the fake org's Pub/Sub
and Tooling APIs, not yet against a real org. The Camel/Java connectors are SAP ECC, Power BI, Shopify, Stripe, Dynamics AX and mainframe.
Magento, Commerce Cloud, Dynamics NAV, Dynamics AX and the mainframe transports (MQ's DPL bridge,
IBM i data queues) are tested against fakes, not yet real systems. `turgon legacy`'s agents are tested
against stand-ins of the Messages API, the OpenAI chat completions API, the Gemini API and Bedrock's
Converse API, not yet against the services themselves; its analysis reads COBOL and copybooks
in depth, RPG and PL/I only on the surface. SAP ECC is
tested against a fake ECC and a JCo stand-in, not yet against a real SAP system or gateway. It reads
IDocs as SAP pushes them and polls change pointers through `RFC_READ_TABLE`. Power BI is tested against a fake Entra and push
dataset API, not yet against a real tenant; it creates push datasets and missing tables, and with
`updateTables` sets an existing table's columns, without knowing what Power BI does to the rows already there. Shopify is tested against a fake GraphQL Admin API, not yet against a real store, and its
webhooks only with deliveries signed in the tests. The `stripe` connector is tested against a
fake Stripe, not yet against a real account; its webhooks likewise. The `odoo` connector is tested
against a fake JSON-2 API, not yet against a real Odoo database. TeamSystem Enterprise is tested against a fake
written to its Web API's conventions, whose journal entry paths are to be checked against a real
installation; Zucchetti is reached through a view and an export file whose names and columns
each installation sets. The `sql` connector has not run against SQL Server or Oracle, only
MariaDB and PostgreSQL. Infor M3 and Sage X3 are tested against fakes written to their public
conventions, not yet against a tenant or a folder; M3's order deletion (`DltHead`) in particular
is to be checked. A Salesforce upsert whose response is lost and is retried records the record
as updated rather than created, so its undo puts values back instead of deleting it.
