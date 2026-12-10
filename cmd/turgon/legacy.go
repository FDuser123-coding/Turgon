package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fduser123-coding/turgon/pkg/legacy"
)

// newAdvisor is the advisor --ai uses; tests replace it.
var newAdvisor = func() legacy.Advisor { return legacy.NewClaude() }

// legacyCmd reads legacy source and drafts how Turgon connects to it.
func legacyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "legacy",
		Short: "Read legacy source (COBOL, copybooks, SQL DDL, RPG) and draft connections, mappings and connectors",
		Long: "legacy analyze reads a source tree and drafts a mainframe connection for the\n" +
			"programs a transport can call, with their own copybooks, and a report of what\n" +
			"it found. legacy translate turns a program's logic into a Java connector\n" +
			"module, for programs no transport can call. With --ai, Claude (the Claude API:\n" +
			"ANTHROPIC_API_KEY, or ant auth login) names the operations, maps the canonical\n" +
			"model to the programs' fields and translates the logic. Everything written is\n" +
			"a draft for a person: mappings carry origin ai and wait in the review queue,\n" +
			"and nothing is deployed.",
	}
	cmd.AddCommand(legacyAnalyzeCmd(), legacyTranslateCmd())
	return cmd
}

func legacyAnalyzeCmd() *cobra.Command {
	var out, system, transport, encoding string
	var ai, asJSON bool
	cmd := &cobra.Command{
		Use:   "analyze DIR",
		Short: "Analyze a source tree and draft a connection, mappings and a report",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			f, err := legacy.Analyze(args[0])
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(f)
			}
			if out == "" {
				return errors.New("--out is required: the directory the drafts are written to")
			}
			var s *legacy.Suggestions
			if ai {
				fmt.Fprintln(cmd.ErrOrStderr(), "asking Claude about", len(f.Programs), "programs...")
				if s, err = newAdvisor().Suggest(cmd.Context(), f); err != nil {
					return err
				}
			}
			d, err := legacy.MakeDraft(f, s, legacy.DraftOptions{System: system, Transport: transport, Encoding: encoding})
			if err != nil {
				return err
			}
			files := map[string][]byte{
				filepath.Join("connections", system+".yaml"): d.Connection,
				"REPORT.md": d.Report,
			}
			for name, m := range d.Mappings {
				files[filepath.Join("mappings", name+".yaml")] = m
			}
			return writeNew(cmd, out, files)
		},
	}
	cmd.Flags().StringVar(&out, "out", "", "directory to write the drafts to (connections/, mappings/, REPORT.md)")
	cmd.Flags().StringVar(&system, "system", "legacy", "the connection's name")
	cmd.Flags().StringVar(&transport, "transport", "mq", "mq (z/OS CICS through the DPL bridge) or dtaq (IBM i data queues)")
	cmd.Flags().StringVar(&encoding, "encoding", "IBM037", "the EBCDIC code page (IBM280 Italian, IBM273 German...)")
	cmd.Flags().BoolVar(&ai, "ai", false, "ask Claude for operation names and mappings (sends the programs' source to the Claude API)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the findings as JSON instead of writing drafts")
	return cmd
}

func legacyTranslateCmd() *cobra.Command {
	var out, name, copybook string
	var ai bool
	cmd := &cobra.Command{
		Use:   "translate DIR",
		Short: "Translate a program's logic into a Java connector module, for a person to review",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if name == "" || out == "" {
				return errors.New("--program and --out are required")
			}
			f, err := legacy.Analyze(args[0])
			if err != nil {
				return err
			}
			var p *legacy.Program
			var names []string
			for i := range f.Programs {
				names = append(names, f.Programs[i].Name)
				if strings.EqualFold(f.Programs[i].Name, name) {
					p = &f.Programs[i]
				}
			}
			if p == nil {
				sort.Strings(names)
				return fmt.Errorf("no program %s in %s (found: %s)", name, args[0], strings.Join(names, ", "))
			}
			if copybook != "" {
				data, err := os.ReadFile(copybook)
				if err != nil {
					return err
				}
				p.Interface = legacy.Source(string(data))
			}
			var t *legacy.Translation
			if ai {
				fmt.Fprintln(cmd.ErrOrStderr(), "asking Claude to translate", p.Name+"...")
				if t, err = newAdvisor().Translate(cmd.Context(), *p); err != nil {
					return err
				}
			}
			m, err := legacy.Translate(*p, t)
			if err != nil {
				return err
			}
			if err := m.Write(out); err != nil {
				return err
			}
			state := "scaffolded (not translated: run with --ai, or translate by hand)"
			if m.Translated {
				state = "translated by Claude"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "wrote %s to %s: %s. Review %s before building it.\n", m.Name, out, state, filepath.Join(out, "REVIEW.md"))
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "program", "", "the program to translate (its PROGRAM-ID, or the RPG source's name)")
	cmd.Flags().StringVar(&out, "out", "", "the module's directory, e.g. connectors/legacy-pricecalc (must not hold its files)")
	cmd.Flags().StringVar(&copybook, "copybook", "", "the copybook of the record it works on, for a program without a LINKAGE SECTION")
	cmd.Flags().BoolVar(&ai, "ai", false, "ask Claude to translate the logic (sends the program's source to the Claude API)")
	return cmd
}

// writeNew writes files under dir, refusing to overwrite any.
func writeNew(cmd *cobra.Command, dir string, files map[string][]byte) error {
	var paths []string
	for p := range files {
		full := filepath.Join(dir, p)
		if _, err := os.Stat(full); err == nil {
			return fmt.Errorf("%s already exists: write the drafts to a new directory", full)
		}
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(full, files[p], 0o644); err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), "wrote", full)
	}
	return nil
}
