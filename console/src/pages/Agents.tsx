import { useEffect, useState } from "react";
import { api } from "../api";
import { Empty, ErrorBanner, Pill } from "../components";
import { ago } from "../format";
import type { AgentCheck, AgentList, AgentStep, AgentView, User } from "../types";

const providers: Record<string, string> = {
  anthropic: "Claude API",
  openai: "OpenAI-compatible",
  "azure-openai": "Azure OpenAI",
  gemini: "Gemini API",
  vertex: "Vertex AI",
  bedrock: "Amazon Bedrock",
};

// Agents is the AI agents page: the agents the console was started with
// (--legacy-ai, --legacy-agents), where each one's credentials come from,
// and whether it can be picked on the Legacy code page. Operators test an
// agent with Turgon's own sample programs, and turn one off with a reason;
// both are audited.
export function Agents({ user }: { user: User }) {
  const [list, setList] = useState<AgentList | null>(null);
  const [error, setError] = useState<string | null>(null);
  const canAct = user.roles.includes("operator");

  useEffect(() => {
    api.agents().then(setList, (e) => setError(e instanceof Error ? e.message : String(e)));
  }, []);

  const replace = (a: AgentView) => setList((l) => (l ? { ...l, agents: l.agents.map((x) => (x.name === a.name ? a : x)) } : l));

  return (
    <section>
      <header className="page-head">
        <h1>AI agents</h1>
        <p className="muted">
          The AI agents the Legacy code page may send sources to. Test one before relying on it: the test sends Turgon's own sample
          programs, never yours, with the agent's real credentials. An agent turned off is not offered to operators.
        </p>
      </header>
      <ErrorBanner error={error} />
      {list && list.agents.length === 0 && (
        <Empty>
          No AI agent on this console. Start it with --legacy-agents FILE (Claude, OpenAI-compatible models, Gemini, Vertex AI, Bedrock) or
          --legacy-ai for Claude.
        </Empty>
      )}
      <div className="agents">
        {list?.agents.map((a) => (
          <AgentCard key={a.name} agent={a} canAct={canAct} canChange={list.canChange} onChange={replace} onList={setList} />
        ))}
      </div>
    </section>
  );
}

function seconds(ns: number): string {
  return `${(ns / 1e9).toFixed(1)} s`;
}

function AgentCard({ agent: a, canAct, canChange, onChange, onList }: {
  agent: AgentView; canAct: boolean; canChange: boolean; onChange: (a: AgentView) => void; onList: (l: AgentList) => void;
}) {
  const [busy, setBusy] = useState<"test" | "state" | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [turningOff, setTurningOff] = useState(false);
  const [reason, setReason] = useState("");

  async function test() {
    setBusy("test");
    setError(null);
    try {
      const r: AgentCheck = await api.checkAgent(a.name);
      onChange({ ...a, lastCheck: r });
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
    setBusy(null);
  }

  async function setState(enabled: boolean) {
    setBusy("state");
    setError(null);
    try {
      onList(await api.setAgentState({ agent: a.name, enabled, reason: enabled ? "" : reason }));
      setTurningOff(false);
      setReason("");
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
    setBusy(null);
  }

  const status = a.unavailable ? (
    <Pill tone="bad">unavailable</Pill>
  ) : a.enabled ? (
    <Pill tone="ok">on</Pill>
  ) : (
    <Pill tone="neutral">off</Pill>
  );
  return (
    <article className="card agent">
      <div className="card-head">
        <div>
          <div className="title">
            <span className="mono">{a.name}</span> {status}
          </div>
          <div className="muted small">
            {providers[a.provider] ?? a.provider} · {a.model}
          </div>
        </div>
        <Pill tone={a.private ? "ok" : "warn"}>{a.private ? "in your network" : "leaves your network"}</Pill>
      </div>
      <dl className="agent-facts">
        <dt>Sends to</dt>
        <dd className="mono">{a.host}</dd>
        <dt>Credentials</dt>
        <dd className="mono">{a.credentials}</dd>
        {!a.enabled && (
          <>
            <dt>Turned off</dt>
            <dd>
              {a.reason} <span className="muted small">· {a.changedBy}, {ago(a.changedAt)}</span>
            </dd>
          </>
        )}
        <dt>Last test</dt>
        <dd>
          {a.lastCheck ? (
            <span className="agent-check">
              <span className="muted small">{ago(a.lastCheck.at)}</span>
              <CheckStep label="Mappings" step={a.lastCheck.suggest} />
              <CheckStep label="Translation" step={a.lastCheck.translate} />
            </span>
          ) : (
            <span className="muted">never</span>
          )}
        </dd>
      </dl>
      {a.unavailable && <div className="banner banner-bad small">{a.unavailable}</div>}
      <ErrorBanner error={error} />
      {canAct && (
        <div className="agent-actions">
          {turningOff ? (
            <form
              className="agent-off"
              onSubmit={(e) => {
                e.preventDefault();
                void setState(false);
              }}
            >
              <input aria-label={`Why turn ${a.name} off`} placeholder="Why turn it off? Operators will see it." value={reason} onChange={(e) => setReason(e.target.value)} />
              <button className="btn btn-bad" type="submit" disabled={busy !== null || !reason.trim()}>
                Turn off
              </button>
              <button className="link-btn small" type="button" onClick={() => setTurningOff(false)}>
                Cancel
              </button>
            </form>
          ) : (
            <>
              <button className="btn btn-soft" type="button" disabled={busy !== null || !!a.unavailable} onClick={() => void test()}>
                {busy === "test" ? "Testing…" : "Test"}
              </button>
              {canChange &&
                (a.enabled ? (
                  <button className="btn btn-soft" type="button" disabled={busy !== null} onClick={() => setTurningOff(true)}>
                    Turn off
                  </button>
                ) : (
                  <button className="btn btn-ok" type="button" disabled={busy !== null} onClick={() => void setState(true)}>
                    Turn on
                  </button>
                ))}
            </>
          )}
        </div>
      )}
    </article>
  );
}

function CheckStep({ label, step }: { label: string; step: AgentStep }) {
  return (
    <span className={`check-step ${step.ok ? "ok" : "bad"}`}>
      <Pill tone={step.ok ? "ok" : "bad"}>
        {label} {step.ok ? "ok" : "failed"}
      </Pill>{" "}
      <span className="small">{step.ok ? step.detail : step.error}</span> <span className="muted small">{seconds(step.took)}</span>
    </span>
  );
}
