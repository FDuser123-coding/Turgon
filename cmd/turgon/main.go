// Command turgon is the Turgon CLI: validate specs, verify recipes and stack
// blueprints, compile them to runtime specs, and check audit logs.
package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"

	"github.com/fduser123-coding/turgon/apis/v1alpha1"
	"github.com/fduser123-coding/turgon/pkg/audit"
	"github.com/fduser123-coding/turgon/pkg/catalog"
	"github.com/fduser123-coding/turgon/pkg/compiler"
	"github.com/fduser123-coding/turgon/pkg/signing"
	"github.com/fduser123-coding/turgon/pkg/spec"
	"github.com/fduser123-coding/turgon/pkg/store/pgstore"
	"github.com/fduser123-coding/turgon/pkg/verifier"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// errSilent signals a failure that has already been reported to the user.
var errSilent = errors.New("")

func main() {
	if err := newRoot(os.Stdout, os.Stderr).Execute(); err != nil {
		if err != errSilent {
			fmt.Fprintln(os.Stderr, "error:", err)
		}
		os.Exit(1)
	}
}

func newRoot(stdout, stderr io.Writer) *cobra.Command {
	root := &cobra.Command{
		Use:           "turgon",
		Short:         "Turgon: the neutral, customer-side integrator",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetOut(stdout)
	root.SetErr(stderr)
	root.PersistentFlags().StringVar(&trustedKeysPath, "trusted-keys", os.Getenv("TURGON_TRUSTED_KEYS"),
		"PEM file of public keys; when set, commands load only runtime specs one of them signed")
	root.AddCommand(legacyCmd(), validateCmd(), verifyCmd(), compileCmd(), auditCmd(), versionCmd(), keygenCmd(), signCmd(), integrationCmd(), applianceCmd(), integrationsCmd(),
		runCmd(), runsCmd(), sweepsCmd(), approveCmd(), pendingCmd(), retryCmd(), approvalsCmd(), xrefCmd(), identityCmd(), secretsCmd(), consoleCmd(), checkCmd(), discoverCmd(), mcpCmd(), gatewayConfigCmd())
	return root
}

func versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the CLI version",
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Fprintf(cmd.OutOrStdout(), "turgon %s (api %s)\n", version, v1alpha1.APIVersion)
		},
	}
}

func validateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "validate [path...]",
		Short: "Check spec files against the schema",
		Long:  "Decode every spec file under the given paths (default: current directory) and report schema violations.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				args = []string{"."}
			}
			docs, err := spec.LoadPaths(args...)
			if err != nil {
				return err
			}
			out, bad := cmd.OutOrStdout(), 0
			for _, d := range docs {
				m := d.Object.GetMeta()
				id := d.Object.GetTypeMeta().Kind + "/" + m.Name
				if errs := d.Object.Validate(); len(errs) > 0 {
					bad++
					fmt.Fprintf(out, "FAIL  %s (%s)\n", id, d.Source)
					for _, e := range errs {
						fmt.Fprintf(out, "      %s\n", e)
					}
					continue
				}
				fmt.Fprintf(out, "ok    %s\n", id)
			}
			if _, err := catalog.FromDocuments(docs); err != nil {
				return err
			}
			fmt.Fprintf(out, "%d object(s), %d invalid\n", len(docs), bad)
			if bad > 0 {
				return errSilent
			}
			return nil
		},
	}
}

type targetFlags struct {
	catalogs  []string
	asJSON    bool
	opts      verifier.Options
	reviewsDB string
}

func (f *targetFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringSliceVarP(&f.catalogs, "catalog", "c", []string{"."}, "catalog directories or files")
	cmd.Flags().BoolVar(&f.asJSON, "json", false, "print the report as JSON")
	cmd.Flags().Float64Var(&f.opts.ReviewThreshold, "review-threshold", 0, "mapping confidence below which fields need review (default 0.90)")
	cmd.Flags().Float64Var(&f.opts.WriteReviewThreshold, "write-review-threshold", 0, "threshold for mappings that feed writes (default 0.95)")
	cmd.Flags().StringVar(&f.reviewsDB, "reviews-db", "", "Postgres URL of Turgon's state, to apply the mapping reviews stewards made in the console")
}

// resolve loads the catalog and finds the target, which is either an object
// name in the catalog or a spec file (whose first document is used).
func (f *targetFlags) resolve(target string) (*catalog.Catalog, v1alpha1.Object, error) {
	cat, err := catalog.Load(f.catalogs...)
	if err != nil {
		return nil, nil, err
	}
	if f.reviewsDB != "" {
		ctx := context.Background()
		pool, err := pgxpool.New(ctx, f.reviewsDB)
		if err != nil {
			return nil, nil, err
		}
		defer pool.Close()
		if err := pgstore.Migrate(ctx, pool); err != nil {
			return nil, nil, err
		}
		if f.opts.Reviews, err = pgstore.New(pool).Reviews().All(ctx); err != nil {
			return nil, nil, fmt.Errorf("mapping reviews: %w", err)
		}
	}
	if info, err := os.Stat(target); err == nil && !info.IsDir() {
		docs, err := spec.LoadFile(target)
		if err != nil {
			return nil, nil, err
		}
		if len(docs) == 0 {
			return nil, nil, fmt.Errorf("%s contains no objects", target)
		}
		return cat, docs[0].Object, nil
	}
	name, con := v1alpha1.ParseRef(target)
	obj, err := cat.Find(name)
	if err != nil {
		return nil, nil, err
	}
	if con != "" {
		obj, err = cat.Resolve(obj.GetTypeMeta().Kind, name, con)
	}
	return cat, obj, err
}

func verifyCmd() *cobra.Command {
	var f targetFlags
	cmd := &cobra.Command{
		Use:   "verify NAME|FILE",
		Short: "Verify a recipe, plugin or stack blueprint",
		Long: "Run the verifier stages (schema, resolve, permitted interfaces, slot contracts,\n" +
			"mappings, policy, capacity) and report the one-click level reached.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cat, obj, err := f.resolve(args[0])
			if err != nil {
				return err
			}
			rep := verifier.New(cat, f.opts).Verify(obj)
			if f.asJSON {
				if err := writeJSON(cmd.OutOrStdout(), rep); err != nil {
					return err
				}
			} else {
				printReport(cmd.OutOrStdout(), rep, "")
			}
			if !rep.Deployable {
				return errSilent
			}
			return nil
		},
	}
	f.register(cmd)
	return cmd
}

func compileCmd() *cobra.Command {
	var f targetFlags
	var output, signKey string
	cmd := &cobra.Command{
		Use:   "compile NAME|FILE",
		Short: "Verify and compile a recipe or blueprint into a runtime spec",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cat, obj, err := f.resolve(args[0])
			if err != nil {
				return err
			}
			rt, rep, err := compiler.Compile(cat, obj, f.opts)
			if err != nil {
				if rep != nil {
					printReport(cmd.ErrOrStderr(), rep, "")
				}
				return err
			}
			if signKey != "" {
				if err := signWith(rt, signKey); err != nil {
					return err
				}
			}
			w := cmd.OutOrStdout()
			if output != "" && output != "-" {
				file, err := os.Create(output)
				if err != nil {
					return err
				}
				defer file.Close()
				w = file
			}
			if err := writeJSON(w, rt); err != nil {
				return err
			}
			if output != "" && output != "-" {
				fmt.Fprintf(cmd.ErrOrStderr(), "wrote %s (%s, level %s)\n", output, rt.Metadata.Digest, rt.Metadata.Level)
			}
			return nil
		},
	}
	f.register(cmd)
	cmd.Flags().StringVarP(&output, "output", "o", "", "write the runtime spec to a file instead of stdout")
	cmd.Flags().StringVar(&signKey, "sign-key", os.Getenv("TURGON_SIGNING_KEY"), "sign the spec with this Ed25519 private key (PEM file)")
	return cmd
}

func auditCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "audit", Short: "Work with audit logs"}
	var dbURL, anchorsFile, pubKeyFile string
	verify := &cobra.Command{
		Use:   "verify [FILE]",
		Short: "Check an audit log's hash chain: a file, or the shared log in Postgres",
		Long: `Checks every entry's hash and its link to the one before. With FILE, a
file-based log; without, the shared log in Turgon's database, e.g. after
restoring a backup. Compare the printed head with one recorded elsewhere
(a SIEM, an earlier run) to show nothing was cut off the end.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var last *audit.Entry
			switch {
			case len(args) == 1:
				file, err := os.Open(args[0])
				if err != nil {
					return err
				}
				defer file.Close()
				if last, err = audit.Verify(file); err != nil {
					return err
				}
			case dbURL != "":
				pool, err := pgxpool.New(cmd.Context(), dbURL)
				if err != nil {
					return err
				}
				defer pool.Close()
				if last, err = pgstore.NewAuditLog(pool).Verify(cmd.Context()); err != nil {
					return err
				}
			default:
				return fmt.Errorf("give a log FILE, or --database-url for the shared log")
			}
			anchored := ""
			if anchorsFile != "" {
				var head uint64
				if last != nil {
					head = last.Seq
				}
				var hashAt func(uint64) (string, bool, error)
				if len(args) == 1 {
					var err error
					if hashAt, err = fileHashes(args[0]); err != nil {
						return err
					}
				} else {
					pool, err := pgxpool.New(cmd.Context(), dbURL)
					if err != nil {
						return err
					}
					defer pool.Close()
					log := pgstore.NewAuditLog(pool)
					hashAt = func(seq uint64) (string, bool, error) { return log.HashAt(cmd.Context(), seq) }
				}
				n, err := checkAnchorsFile(anchorsFile, pubKeyFile, head, hashAt)
				if err != nil {
					return err
				}
				anchored = fmt.Sprintf(", %d anchors honoured", n)
			}
			if last == nil {
				fmt.Fprintf(cmd.OutOrStdout(), "empty log%s\n", anchored)
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "ok: %d entries, head %s%s\n", last.Seq, last.Hash, anchored)
			return nil
		},
	}
	verify.Flags().StringVar(&dbURL, "database-url", os.Getenv("TURGON_DATABASE_URL"), "Postgres URL of Turgon's state, for the shared log")
	verify.Flags().StringVar(&anchorsFile, "anchors", "", "anchors file written by 'turgon audit anchor': also check the log still holds every anchored entry")
	verify.Flags().StringVar(&pubKeyFile, "public-key", "", "PEM bundle of the anchoring public keys (with --anchors)")
	cmd.AddCommand(verify, auditAnchorCmd())
	return cmd
}

// checkAnchorsFile verifies an anchors file against a verified log.
func checkAnchorsFile(anchorsFile, pubKeyFile string, head uint64, hashAt func(uint64) (string, bool, error)) (int, error) {
	if pubKeyFile == "" {
		return 0, fmt.Errorf("--anchors needs --public-key, the anchoring key's public half")
	}
	pemData, err := os.ReadFile(pubKeyFile)
	if err != nil {
		return 0, err
	}
	pubs, err := signing.ParsePublicKeys(pemData)
	if err != nil {
		return 0, err
	}
	keys := map[string]ed25519.PublicKey{}
	for _, k := range pubs {
		keys[signing.KeyID(k)] = k
	}
	f, err := os.Open(anchorsFile)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	anchors, err := audit.ReadAnchors(f)
	if err != nil {
		return 0, err
	}
	return len(anchors), audit.CheckAnchors(anchors, keys, head, hashAt)
}

// fileHashes indexes a verified log file's hashes by sequence number.
func fileHashes(path string) (func(uint64) (string, bool, error), error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	hashes := map[uint64]string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		var e audit.Entry
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			hashes[e.Seq] = e.Hash
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return func(seq uint64) (string, bool, error) { h, ok := hashes[seq]; return h, ok, nil }, nil
}

func auditAnchorCmd() *cobra.Command {
	var dbURL, keyFile, out string
	c := &cobra.Command{
		Use:   "anchor",
		Short: "Sign the shared audit log's head and append it to an anchors file kept outside the database",
		Long: `Verifies the shared log, signs its head (sequence number and hash) with an
Ed25519 key, and appends the signed anchor to --out. Run it on a schedule
(a CronJob, a timer) from a place the database's administrators cannot
write to, and keep the anchors file there too: a WORM bucket, another
system, a SIEM. Later, 'turgon audit verify --anchors FILE --public-key
KEY' shows the log still holds every anchored entry, so a rewritten or
truncated log is caught even by someone who could rebuild the hash chain.

Create a key with 'turgon keygen'.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if dbURL == "" || keyFile == "" || out == "" {
				return fmt.Errorf("--database-url, --key and --out are all required")
			}
			pemData, err := os.ReadFile(keyFile)
			if err != nil {
				return err
			}
			priv, err := signing.ParsePrivateKey(pemData)
			if err != nil {
				return err
			}
			pool, err := pgxpool.New(cmd.Context(), dbURL)
			if err != nil {
				return err
			}
			defer pool.Close()
			last, err := pgstore.NewAuditLog(pool).Verify(cmd.Context())
			if err != nil {
				return err
			}
			seq, hash := uint64(0), audit.Genesis
			if last != nil {
				seq, hash = last.Seq, last.Hash
			}
			a := audit.SignAnchor(seq, hash, time.Now(), signing.KeyID(priv.Public().(ed25519.PublicKey)), priv)
			line, err := json.Marshal(a)
			if err != nil {
				return err
			}
			f, err := os.OpenFile(out, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
			if err != nil {
				return err
			}
			if _, err := f.Write(append(line, '\n')); err != nil {
				f.Close()
				return err
			}
			if err := f.Sync(); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "anchored entry %d (%s) with key %s\n", a.Seq, a.Hash, a.Key)
			return nil
		},
	}
	c.Flags().StringVar(&dbURL, "database-url", os.Getenv("TURGON_DATABASE_URL"), "Postgres URL of Turgon's state")
	c.Flags().StringVar(&keyFile, "key", "", "PEM Ed25519 private key that signs anchors")
	c.Flags().StringVar(&out, "out", "", "anchors file to append to")
	return c
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func printReport(w io.Writer, r *verifier.Report, indent string) {
	status := "deployable"
	if !r.Deployable {
		status = "BLOCKED"
	}
	fmt.Fprintf(w, "%s%s  level %s  %s\n", indent, r.Subject, r.Level, status)
	for _, f := range r.Findings {
		path := ""
		if f.Path != "" {
			path = " " + f.Path
		}
		fmt.Fprintf(w, "%s  %-7s %-10s%s: %s\n", indent, f.Severity, f.Stage, path, f.Message)
	}
	if len(r.ReviewQueue) > 0 {
		fmt.Fprintf(w, "%s  review queue:\n", indent)
		for _, it := range r.ReviewQueue {
			fmt.Fprintf(w, "%s    %s %s = %s (%s, %.2f)\n", indent, it.Mapping, it.Target, it.Expression, it.Origin, it.Confidence)
		}
	}
	for _, c := range r.Children {
		printReport(w, c, indent+strings.Repeat(" ", 2))
	}
}
