# Turgon threat model

What Turgon protects, where its trust boundaries are, what defends each one in the code, and
what is still open. Written from an internal review (December 2026); an external penetration
test should start from the scope at the end.

## Assets

- **Write access to ERPs and SaaS systems**: connector credentials (secret references such as
  `openbao://<path>/<key>`), the workers and connector sidecars that hold them.
- **Secrets**: OpenBao or a cloud secret manager, read by the workers; with
  `turgon console --store-secrets`, the console also creates secrets, under
  `turgon-console/` only. Also: the OIDC client secret, `TURGON_CONSOLE_SESSION_KEY`,
  `TURGON_CATALOG_GITHUB_TOKEN`, AI provider keys, `TURGON_CONNECTOR_TOKEN`, webhook signing
  secrets.
- **The audit log**: a hash chain in `turgon_audit` (pkg/store/pgstore/audit.go,
  pkg/audit/audit.go).
- **The catalog repository**: specs decide what is written where; a merged pull request is
  effectively code.
- **Customer data** in Postgres (inbox, cross-references, ledger) and Temporal (run inputs and
  outputs).

## Trust boundaries

| Boundary | Main threats | Mitigations in code | Open |
|---|---|---|---|
| Browser → console (viewer, approver, steward, operator) | Forged identity, role escalation, CSRF | Auth on every request, viewer at least (pkg/console/server.go); a role check in each state-changing handler; JSON only and Origin checked; SameSite=Lax HttpOnly cookie, PKCE, state and nonce (oidc.go); no approving a write made on one's own behalf, case-insensitive (server.go); CSP | In proxy mode identity rests on the proxy's source address (auth.go); roles stay in the session cookie for its TTL (8 h), though a session can be revoked; the operator role is broad (vault writes, connection tests, catalog PRs) |
| Worker ↔ connector sidecars | Another process calls Commit; token sniffing | Unix socket in a pod-only in-memory `emptyDir`, mode 0660; TCP refused without a token; constant-time comparison (Java, C++) | TCP mode is plaintext gRPC; all sidecars share one socket directory |
| External systems → webhooks | Forged events, replay | HMAC verification with constant-time comparison; Stripe timestamp window; 4 MiB cap; inbox deduplication on (source, event ID) | Shopify and generic HMAC webhooks carry no timestamp: replay protection is the 30-day deduplication only |
| Console → hosts an operator names (connection tests) | SSRF into the cluster or cloud metadata | Off unless `--onboarding-check`; operators only; audited before the call | No netguard on connection tests; egress rules decide which hosts tests reach |
| AI agents → gateway → MCP servers | Forged agent headers, unapproved writes | MCP servers on loopback behind agentgateway; identity header stripped; policy and approvals; push URLs through netguard | `agentsFrom: []` lets any pod in the namespace reach the gateway |
| Console → AI providers | Source code and data sent to a third party | Audited before sending; per-agent off switch; private agents marked | Keys live in the console's environment |
| Console → catalog repository | A malicious spec reaching production | Names checked; one YAML document per connection; pull requests only, never a direct push, no overwrites | Reviewers must catch a secret reference paired with a new host |
| Pods → Postgres and Temporal | Rewriting the audit log | Append-only triggers (UPDATE, DELETE, TRUNCATE); hash chain; signed anchors kept outside the database (`turgon audit anchor`) | One database role for every component unless the table is given another owner (below) |
| Kubernetes | Container escape, token theft | runAsNonRoot, read-only root, all capabilities dropped, seccomp; no service account token; default-deny ingress policies; egress closed by default (DNS, the chart's database, and listed rules) | `webhooksFrom` defaults to the namespace |
| SQL databases (sql connector) | SQL injection through configuration or data | Table, view, procedure and column names must be plain identifiers, checked at start (pkg/connector/sqldb); every value is a bound parameter | SQL Server and Oracle are tested for the SQL they are sent, not against the databases themselves |
| SFTP and folders (files connector) | A spoofed server, path traversal, half-read uploads | Host key required and pinned; folders relative, without `..`; file names from data limited to letters, digits, `.`, `_`, `-`; temporary name then rename; files read only once settled | — |

## Fixed in this review

- **An operator could overwrite a production credential** through Connect a system: the new
  secret's path came from the name typed, and the vault write replaced what was there. The
  console now creates secrets only under `turgon-console/<name>/`, and never replaces one
  (`OpenBao.Create`). Give its vault role create on `<mount>/data/turgon-console/*` only.
- **Proxy mode trusted any pod in the namespace**: with an empty `networkPolicy.consoleFrom`,
  only pods labelled `turgon.dev/console-proxy: "true"` now reach the console, and the chart
  refuses a console ingress in proxy mode unless `console.ingress.authenticated` says the
  ingress authenticates people.
- **Self-approval compared identities by exact spelling**: `Alice@Example.com` could approve
  `alice@example.com`'s write. Identities now compare without case or surrounding space.

## Closed after the review

- **Audit log anchored outside the database**: `turgon audit anchor --key KEY --out FILE`
  signs the shared log's head with an Ed25519 key and appends it to an anchors file. Run it on
  a schedule from somewhere the database's administrators cannot write, and keep the file there
  (a WORM bucket, another system, the SIEM). `turgon audit verify --anchors FILE --public-key
  PUB` then fails if the log was rewritten or cut short after any anchor, even by someone who
  could switch off the append-only triggers and rebuild the chain. Anchors can go to an
  S3-compatible bucket (`--out s3://bucket/prefix`, one object each); with Object Lock in
  compliance mode they cannot be removed even by someone holding the key. The chart's
  `audit.anchor` runs it as a CronJob and alerts (`TurgonAuditAnchorStale`) when it stops.
- **Audit log owner**: Turgon's migration now leaves `turgon_audit` alone when another role
  owns it, so the table can belong to a separate role:

  ```sql
  CREATE ROLE turgon_audit_owner NOLOGIN;
  ALTER TABLE turgon_audit OWNER TO turgon_audit_owner;
  ALTER FUNCTION turgon_audit_append_only() OWNER TO turgon_audit_owner;
  GRANT SELECT, INSERT ON turgon_audit TO turgon;   -- the role Turgon connects as
  ```

  Turgon's role then cannot switch off the triggers or drop the table. Create the table first
  by starting Turgon once, then run the statements as a superuser or the database owner.
- **Egress**: the chart now closes egress by default and refuses to render until
  `networkPolicy.egressRules` lists what Turgon may reach (or `allowAllEgress` is set). Keep
  `--onboarding-check` off where connection tests are not needed.
- **Operator egress**: with egress closed, the operator still reaches the Kubernetes API (443 and
  6443), narrowed by `networkPolicy.apiServer`.
- **Session revocation** (`--auth oidc` with `--database-url`): signing out revokes the session
  on every replica, so a copied cookie stops working; `turgon console revoke-sessions --user U
  --by ME` signs a user out everywhere, audited. Sign-out is a POST, so a link on another site
  cannot trigger it. In proxy mode, sessions belong to the proxy: revoke them there.

## Open, with the recommended remedy

- **Role changes**: a user's roles are read at sign-in. After removing someone from a group,
  revoke their sessions with `turgon console revoke-sessions`.
- **Webhook replay** for sources without a timestamp: keep the inbox longer than any replay
  window you care about.
- **Sidecar transport**: one socket volume per sidecar, and TLS for TCP sidecars off the pod.

## Scope for an external penetration test, in priority order

1. Console authentication and authorization: the role matrix on every `/api` route,
   proxy-header spoofing from in-cluster pods and through the ingress, the OIDC flow, sessions,
   CSRF.
2. Connect a system and onboarding: vault writes, SSRF from `/api/onboarding/check` and
   `/api/connect/check`, catalog pull request injection (YAML, secret reference redirection).
3. Webhook endpoints: signature bypass, replay, oversized and malformed bodies, inbox
   exhaustion.
4. The MCP/A2A gateway: JWT validation, header spoofing, policy and approval bypass on write
   tools, push-notification SSRF (DNS rebinding).
5. Pod to pod: reaching sidecar sockets or ports, tampering with the audit log with the
   application's role, escalation through the operator's service account.
6. Sidecars: protobuf fuzzing; XML parsing (AIF/SOAP).

**Environment**: a staging cluster from this Helm chart with production values: OpenBao,
CloudNativePG, Temporal, a sandbox ERP, a real OIDC identity provider, and `--store-secrets`,
`--onboarding-check` and `--catalog-repo` enabled against a scratch repository. **Accounts**:
one identity-provider user per role (viewer, approver, steward, operator) plus one with no
groups; an agent JWT with read and write roles; a namespace-scoped kubeconfig for the
"unprivileged pod" scenario; test signing secrets for Stripe and Shopify.
