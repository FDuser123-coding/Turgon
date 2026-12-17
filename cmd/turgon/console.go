package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"

	"github.com/fduser123-coding/turgon/pkg/console"
	"github.com/fduser123-coding/turgon/pkg/legacy"
	"github.com/fduser123-coding/turgon/pkg/secrets"
	"github.com/fduser123-coding/turgon/pkg/store/pgstore"
)

func consoleCmd() *cobra.Command {
	var tf temporalFlags
	var listen, metricsAddr, authMode, devUser, approverGroup, stewardGroup, operatorGroup, viewerGroup, dbURL string
	var legacyAI, onboardingCheck, storeSecrets bool
	var catalogRepo, catalogBase, catalogDir, githubAPI, legacyAgents string
	var oidcIssuer, oidcClientID, oidcGroupsClaim, publicURL, prometheusURL, alertsNamespace, alertmanagerURL string
	var oidcScopes []string
	var sessionTTL time.Duration
	var catalogs, auditLogs, trusted []string
	cmd := &cobra.Command{
		Use:   "console",
		Short: "Serve the web console: runs, approvals, the data-steward queue, audit and catalog",
		Long: "Serve the console. With --auth oidc, it signs people in with your OpenID Connect\n" +
			"provider itself (authorization code flow with PKCE) and keeps them in a signed session\n" +
			"cookie; roles come from the groups claim. With --auth proxy, run it behind an authenticating reverse proxy\n" +
			"(for example oauth2-proxy with your identity provider) that sets X-Auth-Request-Email\n" +
			"and X-Auth-Request-Groups; the headers are only trusted from --trusted-proxy addresses.\n" +
			"With --auth dev, every request is --dev-user and the console only listens on loopback.\n\n" +
			"With --database-url, data stewards (--steward-group) link records the queue is waiting\n" +
			"for to their master records; each link is audited and the waiting runs are retried.\n" +
			"Operators (--operator-group) retry failed runs, each retry audited with its reason.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			var auth console.Authenticator
			var oidcAuth *console.OIDCAuth
			switch authMode {
			case "dev":
				if devUser == "" {
					return errors.New("--dev-user is required with --auth dev")
				}
				auth = console.DevAuth{User: devUser}
			case "proxy":
				if len(trusted) == 0 || approverGroup == "" {
					return errors.New("--auth proxy needs --trusted-proxy and --approver-group")
				}
				p := console.ProxyAuth{ApproverGroup: approverGroup, StewardGroup: stewardGroup, OperatorGroup: operatorGroup, ViewerGroup: viewerGroup}
				for _, t := range trusted {
					pfx, err := netip.ParsePrefix(t)
					if err != nil {
						return fmt.Errorf("--trusted-proxy %q: %w", t, err)
					}
					p.Trusted = append(p.Trusted, pfx)
				}
				auth = p
			case "oidc":
				if oidcIssuer == "" || oidcClientID == "" || publicURL == "" || approverGroup == "" {
					return errors.New("--auth oidc needs --oidc-issuer, --oidc-client-id, --url and --approver-group")
				}
				key := os.Getenv("TURGON_CONSOLE_SESSION_KEY")
				if len(key) < 32 {
					return errors.New("--auth oidc signs sessions with TURGON_CONSOLE_SESSION_KEY: set it to at least 32 random characters, the same on every replica (e.g. openssl rand -base64 48)")
				}
				o, err := console.NewOIDCAuth(cmd.Context(), console.OIDCConfig{
					Issuer: oidcIssuer, ClientID: oidcClientID, ClientSecret: os.Getenv("TURGON_OIDC_CLIENT_SECRET"),
					URL: publicURL, Scopes: oidcScopes, GroupsClaim: oidcGroupsClaim,
					ApproverGroup: approverGroup, StewardGroup: stewardGroup, OperatorGroup: operatorGroup, ViewerGroup: viewerGroup,
					SessionKey: []byte(key), SessionTTL: sessionTTL,
				})
				if err != nil {
					return err
				}
				auth, oidcAuth = o, o
			default:
				return fmt.Errorf("--auth must be dev, proxy or oidc, got %q", authMode)
			}
			tf.database = dbURL
			c, err := tf.dial()
			if err != nil {
				return fmt.Errorf("temporal: %w", err)
			}
			defer c.Close()
			runs := console.TemporalRuns{Client: c, Namespace: tf.namespace}
			cfg := console.Config{Runs: runs, Auth: auth, Catalogs: catalogs, Steward: runs}
			var pool *pgxpool.Pool
			if dbURL != "" {
				if pool, err = pgxpool.New(cmd.Context(), dbURL); err != nil {
					return err
				}
				defer pool.Close()
				if err := pgstore.Migrate(cmd.Context(), pool); err != nil {
					return err
				}
				// Stewards write cross-references, audited in the shared log.
				cfg.Xref, cfg.Recorder = pgstore.New(pool), pgstore.NewAuditLog(pool)
				cfg.Reviews = pgstore.New(pool).Reviews()
				cfg.Meta = pgstore.New(pool)
				cfg.Retry = runs
				cfg.Ledger, cfg.Waker = pgstore.New(pool), runs
				cfg.Sweeps = pgstore.New(pool)
				cfg.AgentStates = pgstore.New(pool).Agents()
				// Writes a run could not undo: undone again, or marked
				// fixed by hand, from the console (audited).
				cfg.UndoRetry, cfg.UndoFixes = runs, undoFixes{pgstore.New(pool)}
				if oidcAuth != nil {
					// Sign-out and 'turgon console revoke-sessions' revoke
					// sessions server-side, on every replica.
					oidcAuth.SetRevocations(pgstore.New(pool))
				}
			} else if oidcAuth != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "turgon console: without --database-url, signing out only clears the browser's cookie: a copied session cookie keeps working until it expires")
			}
			for _, a := range auditLogs {
				if a != "postgres" {
					cfg.Audit = append(cfg.Audit, console.AuditFile(a))
					continue
				}
				if pool == nil {
					return errors.New(`--audit-log postgres needs --database-url (or TURGON_DATABASE_URL)`)
				}
				cfg.Audit = append(cfg.Audit, console.AuditTable{Name: "Postgres audit log", Log: pgstore.NewAuditLog(pool)})
			}
			if prometheusURL != "" {
				if u, err := url.Parse(prometheusURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					return fmt.Errorf("--prometheus-url %q: want an http(s) URL", prometheusURL)
				}
				cfg.Alerts = console.PrometheusAlerts{URL: prometheusURL, Namespace: alertsNamespace}
			}
			if alertmanagerURL != "" {
				if u, err := url.Parse(alertmanagerURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					return fmt.Errorf("--alertmanager-url %q: want an http(s) URL", alertmanagerURL)
				}
				if prometheusURL == "" {
					return errors.New("--alertmanager-url needs --prometheus-url: the alerts silenced are those Prometheus shows")
				}
				cfg.Silences = console.Alertmanager{URL: alertmanagerURL}
			}
			if onboardingCheck {
				// Onboarding tests call the systems an operator names, from here.
				reg, err := connectorRegistry()
				if err != nil {
					return err
				}
				cfg.Connectors, cfg.OnboardingChecks = reg, true
			}
			if storeSecrets {
				// Connect a system puts the secret a person types in OpenBao,
				// where the worker reads it: this console's OpenBao role needs
				// write on those paths.
				bao, err := secrets.NewOpenBao(secrets.ConfigFromEnv())
				if err != nil {
					return fmt.Errorf("--store-secrets: %w", err)
				}
				cfg.SecretStore = bao
			}
			if catalogRepo != "" {
				token := os.Getenv("TURGON_CATALOG_GITHUB_TOKEN")
				if token == "" || !strings.Contains(catalogRepo, "/") {
					return errors.New("--catalog-repo owner/name needs TURGON_CATALOG_GITHUB_TOKEN: a token with contents and pull requests write on that repository only")
				}
				cfg.CatalogRepo = &console.CatalogRepo{Repo: catalogRepo, Base: catalogBase, Dir: catalogDir, Token: token, API: githubAPI}
			}
			// The Legacy code page sends uploaded sources to the agent an
			// operator picks among these.
			var agentCfgs []legacy.AgentConfig
			if legacyAI {
				agentCfgs = append(agentCfgs, legacy.ClaudeAgent())
			}
			if legacyAgents != "" {
				more, err := legacy.LoadAgents(legacyAgents)
				if err != nil {
					return err
				}
				for _, c := range more {
					if legacyAI && c.Name == "claude" {
						return fmt.Errorf("%s: agent claude is also --legacy-ai's: rename it, or leave --legacy-ai out", legacyAgents)
					}
				}
				agentCfgs = append(agentCfgs, more...)
			}
			// An agent whose key is not set is listed as unavailable on the AI
			// agents page rather than stopping the console.
			if cfg.LegacyAgents, err = legacy.OpenAgentsListed(cmd.Context(), agentCfgs); err != nil {
				return err
			}
			for _, a := range cfg.LegacyAgents {
				if a.Unavailable != "" {
					fmt.Fprintf(cmd.ErrOrStderr(), "legacy code agent %s: unavailable: %s\n", a.Name, a.Unavailable)
					continue
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "legacy code agent %s: %s %s at %s\n", a.Name, a.Provider, a.Model, a.Host)
			}
			s := console.New(cfg)
			fmt.Fprintf(cmd.ErrOrStderr(), "turgon console on http://%s (auth: %s)\n", listen, authMode)
			if metricsAddr != "" {
				go serveMetrics(cmd.Context(), metricsAddr, cmd.ErrOrStderr())
				// turgon_undos_open, for the TurgonUndosOpen alert.
				go s.WatchUndos(cmd.Context(), 5*time.Minute)
			}
			return s.Serve(listen)
		},
	}
	tf.register(cmd)
	cmd.Flags().StringVar(&metricsAddr, "metrics-listen", "", "serve Prometheus /metrics on this address, e.g. :9090")
	cmd.Flags().StringVar(&listen, "listen", "127.0.0.1:8080", "address to listen on")
	cmd.Flags().StringVar(&catalogRepo, "catalog-repo", os.Getenv("TURGON_CATALOG_REPO"), "GitHub repository (owner/name) the Connect a system page opens pull requests on with what it drafts; the token is TURGON_CATALOG_GITHUB_TOKEN")
	cmd.Flags().StringVar(&catalogBase, "catalog-repo-base", "main", "the branch those pull requests target")
	cmd.Flags().StringVar(&catalogDir, "catalog-repo-dir", "", "the catalog's directory in that repository (its connections/, mappings/ and recipes/ are under it), e.g. examples")
	cmd.Flags().StringVar(&githubAPI, "github-api", "https://api.github.com", "GitHub's REST API; a GitHub Enterprise Server's is https://HOST/api/v3")
	cmd.Flags().BoolVar(&storeSecrets, "store-secrets", false, "let Connect a system store the secret an operator types in OpenBao or Vault (TURGON_OPENBAO_* settings; audited, never logged); without it the page says where an administrator must put it")
	cmd.Flags().BoolVar(&onboardingCheck, "onboarding-check", false, "let operators test a new connection from the Connect a system page: the console then calls the system's host itself, from inside your network (sidecar connectors need TURGON_CONNECTORS)")
	cmd.Flags().BoolVar(&legacyAI, "legacy-ai", false, "let the Legacy code page ask Claude to name operations, draft mappings and translate programs (uploaded sources are sent to the Claude API; credentials from ANTHROPIC_API_KEY or ant auth login)")
	cmd.Flags().StringVar(&legacyAgents, "legacy-agents", os.Getenv("TURGON_LEGACY_AGENTS"), "agents file: the AI agents the Legacy code page lets operators pick (OpenAI-compatible servers, Gemini, Vertex AI, Bedrock, Claude); the sources go to the one picked, audited first")
	cmd.Flags().StringVar(&prometheusURL, "prometheus-url", os.Getenv("TURGON_PROMETHEUS_URL"), "Prometheus to read Turgon's alerts from, shown with the recipes they concern, e.g. http://prometheus-operated.monitoring:9090")
	cmd.Flags().StringVar(&alertmanagerURL, "alertmanager-url", os.Getenv("TURGON_ALERTMANAGER_URL"), "Alertmanager to show silences from and let operators silence an alert in (audited; needs --prometheus-url and --database-url), e.g. http://alertmanager-operated.monitoring:9093")
	cmd.Flags().StringVar(&alertsNamespace, "alerts-namespace", os.Getenv("POD_NAMESPACE"), "with --prometheus-url, show only the alerts of this Kubernetes namespace (their namespace label); default the console's own")
	cmd.Flags().StringSliceVarP(&catalogs, "catalog", "c", nil, "catalog directories to show verifier reports for")
	cmd.Flags().StringSliceVar(&auditLogs, "audit-log", nil, `audit logs to show and verify: "postgres" or file paths`)
	cmd.Flags().StringVar(&dbURL, "database-url", os.Getenv("TURGON_DATABASE_URL"), "Postgres URL for Turgon's state (audit log and the data-steward queue)")
	cmd.Flags().StringVar(&authMode, "auth", "dev", "authentication: dev, proxy or oidc")
	cmd.Flags().StringVar(&oidcIssuer, "oidc-issuer", "", "OpenID Connect issuer URL, e.g. https://login.microsoftonline.com/<tenant>/v2.0 (--auth oidc; the client secret is read from TURGON_OIDC_CLIENT_SECRET)")
	cmd.Flags().StringVar(&oidcClientID, "oidc-client-id", "", "OpenID Connect client ID of the console's app registration")
	cmd.Flags().StringSliceVar(&oidcScopes, "oidc-scopes", nil, "scopes beyond openid, email and profile, e.g. groups")
	cmd.Flags().StringVar(&oidcGroupsClaim, "oidc-groups-claim", "groups", "ID token claim holding the user's groups")
	cmd.Flags().StringVar(&publicURL, "url", os.Getenv("TURGON_CONSOLE_URL"), "the console's public URL; the provider redirects to <url>/auth/callback")
	cmd.Flags().DurationVar(&sessionTTL, "session-ttl", 8*time.Hour, "how long a sign-in lasts (--auth oidc)")
	cmd.Flags().StringVar(&devUser, "dev-user", os.Getenv("USER"), "identity for --auth dev")
	cmd.Flags().StringSliceVar(&trusted, "trusted-proxy", nil, "CIDRs the authenticating proxy connects from")
	cmd.Flags().StringVar(&approverGroup, "approver-group", "", "group whose members may approve writes")
	cmd.Flags().StringVar(&stewardGroup, "steward-group", "", "group whose members resolve records in the data-steward queue")
	cmd.Flags().StringVar(&operatorGroup, "operator-group", "", "group whose members retry failed runs")
	cmd.Flags().StringVar(&viewerGroup, "viewer-group", "", "group required to view the console (default: any authenticated user)")
	cmd.AddCommand(revokeSessionsCmd())
	return cmd
}

func revokeSessionsCmd() *cobra.Command {
	var dbURL, user, by string
	c := &cobra.Command{
		Use:   "revoke-sessions",
		Short: "Sign a user out of the console everywhere, now (--auth oidc)",
		Long: `Revokes every console session of --user signed in until now, on every
replica: for someone who left, or whose laptop was lost. They can sign in
again unless the identity provider stops them too, so disable the account
there as well. Recorded in the shared audit log.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if dbURL == "" || user == "" || by == "" {
				return errors.New("--database-url, --user and --by are all required")
			}
			pool, err := pgxpool.New(cmd.Context(), dbURL)
			if err != nil {
				return err
			}
			defer pool.Close()
			if err := pgstore.Migrate(cmd.Context(), pool); err != nil {
				return err
			}
			// Audited first: a revocation nobody can trace is not allowed.
			if _, err := pgstore.NewAuditLog(pool).Record(by, "console.sessions.revoked", map[string]any{"user": user}); err != nil {
				return err
			}
			at, err := pgstore.New(pool).RevokeUserSessions(cmd.Context(), user)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "revoked the console sessions of %s signed in before %s\n", user, at.UTC().Format(time.RFC3339))
			// The revocation matches the ID the console knows the user by:
			// a name it has never recorded is likely the wrong one.
			var seen bool
			if err := pool.QueryRow(cmd.Context(), `SELECT EXISTS (SELECT 1 FROM turgon_audit WHERE lower(actor) = lower($1))`, user).Scan(&seen); err == nil && !seen {
				fmt.Fprintf(cmd.ErrOrStderr(), "note: the audit log has no action by %q. The revocation matches the ID the console shows for a user (the ID token's email, else preferred_username, else its subject); check it is that.\n", user)
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbURL, "database-url", os.Getenv("TURGON_DATABASE_URL"), "Postgres URL of Turgon's state")
	c.Flags().StringVar(&user, "user", "", "the user's ID as the console shows it: the ID token's email, else preferred_username, else its subject")
	c.Flags().StringVar(&by, "by", "", "who is revoking, for the audit log")
	return c
}

// undoFixes adapts the state database to the console.
type undoFixes struct{ s *pgstore.Store }

func (u undoFixes) FixUndo(ctx context.Context, f console.UndoFix) (console.UndoFix, error) {
	got, err := u.s.FixUndo(ctx, pgstore.UndoFix{WorkflowID: f.WorkflowID, RunID: f.RunID, Key: f.Key, By: f.By, Note: f.Note})
	return console.UndoFix{WorkflowID: got.WorkflowID, RunID: got.RunID, Key: got.Key, By: got.By, Note: got.Note, At: got.At}, err
}

func (u undoFixes) UndoFixes(ctx context.Context, workflowID, runID string) ([]console.UndoFix, error) {
	got, err := u.s.UndoFixes(ctx, workflowID, runID)
	out := make([]console.UndoFix, len(got))
	for i, f := range got {
		out[i] = console.UndoFix{WorkflowID: f.WorkflowID, RunID: f.RunID, Key: f.Key, By: f.By, Note: f.Note, At: f.At}
	}
	return out, err
}
