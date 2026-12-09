package main

import (
	"errors"
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"

	"github.com/fduser123-coding/turgon/pkg/console"
	"github.com/fduser123-coding/turgon/pkg/store/pgstore"
)

// sweepsCmd lists how the sweeps stand, as the console's Runs page does:
// what each found gone, when it is next due, and its last error.
func sweepsCmd() *cobra.Command {
	var dbURL string
	cmd := &cobra.Command{
		Use:   "sweeps",
		Short: "List the sweeps: records found gone, when each is next due, and its last error",
		Long: "A sweep looks up now and then the records Turgon linked, for a deletion event its\n" +
			"source cannot always report, and starts the event for those gone two rounds\n" +
			"running. Sweeps lists each one: its workflow, endpoint and event, the records\n" +
			"pending (found gone once), started and skipped (gone another way), when its last round ended, when it is next\n" +
			"due, and the error of its last pass, if it failed.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if dbURL == "" {
				return errors.New("--database-url (or TURGON_DATABASE_URL) is required: sweeps are kept in Turgon's state")
			}
			pool, err := pgxpool.New(cmd.Context(), dbURL)
			if err != nil {
				return err
			}
			defer pool.Close()
			sts, err := pgstore.New(pool).SweepStatuses(cmd.Context())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(sts) == 0 {
				fmt.Fprintln(out, "no sweep has run yet")
				return nil
			}
			w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "WORKFLOW\tEVENT\tPENDING\tSTARTED\tSKIPPED\tLAST ROUND\tNEXT\tERROR")
			for _, st := range sts {
				sw := console.SplitSweep(st)
				last := "-"
				if sw.LastRound != nil {
					last = sw.LastRound.UTC().Format(time.RFC3339)
				}
				next := sw.Due.UTC().Format(time.RFC3339)
				if sw.InRound && sw.Error == "" {
					next = "in a round"
				}
				fmt.Fprintf(w, "%s\t%s/%s\t%d\t%d\t%d\t%s\t%s\t%s\n", sw.Workflow, sw.Endpoint, sw.Event, sw.Pending, sw.Started, sw.Skipped, last, next, sw.Error)
			}
			return w.Flush()
		},
	}
	cmd.Flags().StringVar(&dbURL, "database-url", os.Getenv("TURGON_DATABASE_URL"), "Postgres URL for Turgon's state")
	return cmd
}
