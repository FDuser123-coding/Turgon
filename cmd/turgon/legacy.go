package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/fduser123-coding/turgon/pkg/agent"
	"github.com/fduser123-coding/turgon/pkg/audit"
	"github.com/fduser123-coding/turgon/pkg/legacy"
	"github.com/fduser123-coding/turgon/pkg/legacytools"
)

// openAgent opens the agent --ai and --agents name: Claude, or the named
// one of an agents file (its first when unnamed). Tests replace it.
var openAgent = func(ctx context.Context, file, name string) (legacy.Agent, error) {
	if file == "" {
		if name != "" && name != "claude" {
			return legacy.Agent{}, fmt.Errorf("--agent %s needs --agents, the file that configures it", name)
		}
		return legacy.ClaudeAgent().Open(ctx)
	}
	cfgs, err := legacy.LoadAgents(file)
	if err != nil {
		return legacy.Agent{}, err
	}
	for _, c := range cfgs {
		if name == "" || c.Name == name {
			return c.Open(ctx)
		}
	}
	return legacy.Agent{}, fmt.Errorf("no agent %s in %s", name, file)
}

// agentFlags are --ai, --agents and --agent.
type agentFlags struct {
	ai          bool
	file, agent string
}

func (f *agentFlags) register(cmd *cobra.Command, what string) {
	cmd.Flags().BoolVar(&f.ai, "ai", false, "ask an AI agent "+what+" (sends the source to it): Claude, or the agent --agents and --agent name")
	cmd.Flags().StringVar(&f.file, "agents", os.Getenv("TURGON_LEGACY_AGENTS"), "agents file: the AI agents that may be asked (Claude, OpenAI-compatible servers, Gemini, Vertex AI, Bedrock)")
	cmd.Flags().StringVar(&f.agent, "agent", "", "which agent of --agents to ask (default its first); implies --ai")
}

// open is the agent to ask, or none.
func (f *agentFlags) open(cmd *cobra.Command) (*legacy.Agent, error) {
	if !f.ai && f.agent == "" {
		return nil, nil
	}
	a, err := openAgent(cmd.Context(), f.file, f.agent)
	if err != nil {
		return nil, err
	}
	where := a.Host
	if a.Private {
		where += ", in your network"
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "sending the source to %s (%s %s at %s)\n", a.Name, a.Provider, a.Model, where)
	return &a, nil
}

// legacyCmd reads legacy source and drafts how Turgon connects to it.
func legacyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "legacy",
		Short: "Read legacy source (COBOL, copybooks, SQL DDL, RPG) and draft connections, mappings and connectors",
		Long: "legacy analyze reads a source tree and drafts a mainframe connection for the\n" +
			"programs a transport can call, with their own copybooks, and a report of what\n" +
			"it found. legacy translate turns a program's logic into a Java connector\n" +
			"module, for programs no transport can call. With --ai, an AI agent names the\n" +
			"operations, maps the canonical model to the programs' fields and translates the\n" +
			"logic: Claude (ANTHROPIC_API_KEY, or ant auth login), or one of an agents file\n" +
			"(--agents, --agent): OpenAI-compatible servers (OpenAI, Azure OpenAI, Mistral,\n" +
			"vLLM, Ollama), Gemini, Vertex AI or Amazon Bedrock. Everything written is\n" +
			"a draft for a person: mappings carry origin ai and wait in the review queue,\n" +
			"and nothing is deployed. legacy serve offers the same tools to other AI agents\n" +
			"over MCP and A2A.",
	}
	cmd.AddCommand(legacyAnalyzeCmd(), legacyTranslateCmd(), legacyServeCmd(), legacyCheckAgentsCmd())
	return cmd
}

func legacyAnalyzeCmd() *cobra.Command {
	var out, system, transport, encoding string
	var asJSON bool
	var af agentFlags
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
			agent, err := af.open(cmd)
			if err != nil {
				return err
			}
			if agent != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "asking", agent.Name, "about", len(f.Programs), "programs...")
				if s, err = agent.Advisor.Suggest(cmd.Context(), f); err != nil {
					return fmt.Errorf("%s: %w", agent.Name, err)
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
	af.register(cmd, "for operation names and mappings")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the findings as JSON instead of writing drafts")
	return cmd
}

func legacyTranslateCmd() *cobra.Command {
	var out, name, copybook string
	var af agentFlags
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
				p.SetInterface(string(data))
			}
			var t *legacy.Translation
			agent, err := af.open(cmd)
			if err != nil {
				return err
			}
			if agent != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "asking", agent.Name, "to translate", p.Name+"...")
				if t, err = agent.Advisor.Translate(cmd.Context(), *p); err != nil {
					return fmt.Errorf("%s: %w", agent.Name, err)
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
				state = "translated by " + agent.Name
			}
			fmt.Fprintf(cmd.OutOrStdout(), "wrote %s to %s: %s. Review %s before building it.\n", m.Name, out, state, filepath.Join(out, "REVIEW.md"))
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "program", "", "the program to translate (its PROGRAM-ID, or the RPG source's name)")
	cmd.Flags().StringVar(&out, "out", "", "the module's directory, e.g. connectors/legacy-pricecalc (must not hold its files)")
	cmd.Flags().StringVar(&copybook, "copybook", "", "the copybook of the record it works on, for a program without a LINKAGE SECTION")
	af.register(cmd, "to translate the logic")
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

func legacyServeCmd() *cobra.Command {
	var listen, authMode, devAgent, devUser, a2aURL, auditPath string
	var trusted []string
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve the legacy code tools to other AI agents over MCP (stdio or HTTP) and A2A",
		Long: "Serve legacy_analyze and legacy_translate to other AI agents. The calling agent\n" +
			"reads the programs; Turgon finds them and their records and drafts the\n" +
			"connection, the mappings (from the agent's suggestions) and the connector\n" +
			"module (with the agent's translation). Nothing is saved or deployed.\n\n" +
			"Without --listen, it speaks MCP on stdin and stdout, for an agent that starts\n" +
			"it as a local tool (GitHub Copilot, Cursor, Claude Code): the calls are audited\n" +
			"as the local user. With --listen, it serves MCP over HTTP and A2A at /a2a (agent\n" +
			"card at /a2a/.well-known/agent-card.json) to agents authenticated as turgon mcp's\n" +
			"are (--auth dev on loopback, or gateway).",
		RunE: func(cmd *cobra.Command, _ []string) error {
			l, f, err := audit.OpenFile(auditPath)
			if err != nil {
				return err
			}
			defer f.Close()
			opts := legacytools.Options{Audit: l}
			if listen == "" {
				return legacytools.NewMCPServer(version, opts).Run(cmd.Context(), &mcp.StdioTransport{})
			}
			var auth agent.Authenticator
			switch authMode {
			case "dev":
				if devAgent == "" {
					return errors.New("--dev-agent is required with --auth dev")
				}
				auth = agent.DevAuth{Identity: agent.Identity{Agent: devAgent, OnBehalfOf: devUser}}
			case "gateway":
				if len(trusted) == 0 {
					return errors.New("--auth gateway needs --trusted-gateway")
				}
				g := agent.GatewayAuth{}
				for _, t := range trusted {
					p, err := netip.ParsePrefix(t)
					if err != nil {
						return fmt.Errorf("--trusted-gateway %q: %w", t, err)
					}
					g.Trusted = append(g.Trusted, p)
				}
				auth = g
			default:
				return fmt.Errorf("--auth must be dev or gateway, got %q", authMode)
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "turgon legacy serve on http://%s (auth: %s): MCP, and A2A at /a2a\n", listen, authMode)
			return agent.ListenAndServe(listen, auth, legacytools.Handler(auth, version, a2aURL, opts))
		},
	}
	cmd.Flags().StringVar(&listen, "listen", "", "serve MCP over HTTP and A2A on this address (default: MCP on stdin and stdout)")
	cmd.Flags().StringVar(&authMode, "auth", "dev", "with --listen, authentication: dev (loopback only) or gateway")
	cmd.Flags().StringSliceVar(&trusted, "trusted-gateway", nil, "CIDRs the agent gateway connects from")
	cmd.Flags().StringVar(&devAgent, "dev-agent", "", "agent identity for --auth dev")
	cmd.Flags().StringVar(&devUser, "dev-user", os.Getenv("USER"), "user the dev agent acts for")
	cmd.Flags().StringVar(&a2aURL, "a2a-url", "", "public URL of the A2A endpoint, for the agent card (default: from the request)")
	cmd.Flags().StringVar(&auditPath, "audit-log", "turgon-legacy-audit.jsonl", "file the calls are audited to (JSON lines)")
	return cmd
}

func legacyCheckAgentsCmd() *cobra.Command {
	var file, only string
	var withClaude bool
	cmd := &cobra.Command{
		Use:   "check-agents",
		Short: "Ask each configured AI agent about Turgon's sample programs, to check it works before go-live",
		Long: "Ask each agent of --agents (and Claude with --ai) what turgon legacy would ask\n" +
			"it: to propose the sample program ORDCRT's operation and mappings, and to\n" +
			"translate the sample PRICECALC. The sources sent are Turgon's own samples,\n" +
			"never yours; the calls use the agents' real credentials and cost a few cents\n" +
			"each. It checks the answers are usable (the program asked about, mappings\n" +
			"that compile, a module that can be written), not that they are right.\n" +
			"Exits non-zero if an agent fails.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			var cfgs []legacy.AgentConfig
			if withClaude {
				cfgs = append(cfgs, legacy.ClaudeAgent())
			}
			if file != "" {
				more, err := legacy.LoadAgents(file)
				if err != nil {
					return err
				}
				cfgs = append(cfgs, more...)
			}
			if only != "" {
				var picked []legacy.AgentConfig
				for _, c := range cfgs {
					if c.Name == only {
						picked = append(picked, c)
					}
				}
				if len(picked) == 0 {
					return fmt.Errorf("no agent %s to check", only)
				}
				cfgs = picked
			}
			if len(cfgs) == 0 {
				return errors.New("nothing to check: give --agents FILE, or --ai for Claude")
			}
			agents, err := legacy.OpenAgentsListed(cmd.Context(), cfgs)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			failed := 0
			for _, a := range agents {
				fmt.Fprintf(out, "%s (%s %s at %s)\n", a.Name, a.Provider, a.Model, a.Host)
				if a.Advisor == nil {
					fmt.Fprintf(out, "  FAIL cannot open: %s\n", a.Unavailable)
					failed++
					continue
				}
				r := legacy.Check(cmd.Context(), a)
				for _, s := range []struct {
					name string
					step legacy.Step
				}{{"mappings ", r.Suggest}, {"translate", r.Translate}} {
					if s.step.OK {
						fmt.Fprintf(out, "  ok   %s %6s  %s\n", s.name, s.step.Took.Round(100*time.Millisecond), s.step.Detail)
					} else {
						fmt.Fprintf(out, "  FAIL %s %6s  %s\n", s.name, s.step.Took.Round(100*time.Millisecond), s.step.Error)
					}
				}
				if !r.OK() {
					failed++
				}
			}
			if failed > 0 {
				return fmt.Errorf("%d of %d agents failed", failed, len(agents))
			}
			fmt.Fprintf(out, "all %d agents answered usably\n", len(agents))
			return nil
		},
	}
	cmd.Flags().StringVar(&file, "agents", os.Getenv("TURGON_LEGACY_AGENTS"), "agents file to check")
	cmd.Flags().StringVar(&only, "agent", "", "check only this agent")
	cmd.Flags().BoolVar(&withClaude, "ai", false, "check Claude (ANTHROPIC_API_KEY or ant auth login) too")
	return cmd
}
