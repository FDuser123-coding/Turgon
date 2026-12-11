import { useEffect, useRef, useState } from "react";
import { useObjectURL } from "../hooks";
import { api, demo } from "../api";
import { Empty, ErrorBanner, Pill } from "../components";
import { Markdown } from "../markdown";
import type { LegacyAgent, LegacyDrafts, LegacyMappingField, LegacyModule, User } from "../types";
import demoLegacy from "../demo-legacy.json";

const accept = ".cbl,.cob,.cobol,.cpy,.copy,.cbx,.sql,.ddl,.rpgle,.sqlrpgle,.rpg";

// Legacy is turgon legacy analyze in the console: sources in, drafts out
// (a mainframe connection, mappings an AI agent proposed, a report). A steward
// approves or rejects each proposed field before the mapping is
// downloaded. Nothing is saved to the catalog or deployed from here.
export function Legacy({ user }: { user: User }) {
  const [files, setFiles] = useState<{ name: string; content: string }[]>([]);
  const [system, setSystem] = useState("zos-orders");
  const [transport, setTransport] = useState<"mq" | "dtaq">("mq");
  const [encoding, setEncoding] = useState("IBM037");
  // agent is the AI agent to ask ("" for none), among the console's.
  const [agent, setAgent] = useState("");
  const [agents, setAgents] = useState<LegacyAgent[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [drafts, setDrafts] = useState<LegacyDrafts | null>(null);
  const [tab, setTab] = useState<"programs" | "connection" | "mappings" | "report">("programs");
  const [over, setOver] = useState(false);
  const [translating, setTranslating] = useState<string | null>(null);
  const input = useRef<HTMLInputElement>(null);
  const canAnalyze = user.roles.includes("operator");

  useEffect(() => {
    api.legacyInfo().then((i) => setAgents(i.agents ?? []), () => setAgents([]));
  }, []);

  async function add(list: FileList | null) {
    if (!list) return;
    const read = await Promise.all([...list].map(async (f) => ({ name: f.name, content: await f.text() })));
    setFiles((old) => [...old.filter((o) => !read.some((r) => r.name === o.name)), ...read]);
  }

  async function analyze() {
    setBusy(true);
    setError(null);
    try {
      const d = await api.legacyAnalyze({ system, transport, encoding, ai: agent !== "", agent: agent || undefined, files });
      setDrafts(d);
      setTab(d.mappings.length > 0 ? "mappings" : d.connection ? "connection" : "report");
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
    setBusy(false);
  }

  return (
    <section>
      <header className="page-head">
        <h1>Legacy code</h1>
        <p className="muted">
          Upload a mainframe application's sources: COBOL programs, their copybooks, SQL DDL, RPG. Turgon reads them and
          drafts a connection that calls the programs with their own records, a report of what to check, and, with an AI agent,
          the mappings from Turgon's model to the programs' fields. Everything here is a draft: nothing is deployed.
        </p>
      </header>

      <div className="card">
        <div
          className={`drop${over ? " over" : ""}`}
          onDragOver={(e) => {
            e.preventDefault();
            setOver(true);
          }}
          onDragLeave={() => setOver(false)}
          onDrop={(e) => {
            e.preventDefault();
            setOver(false);
            void add(e.dataTransfer.files);
          }}
        >
          <span className="drop-icon" aria-hidden>
            ⇪
          </span>
          <span>
            Drop sources here, or{" "}
            <button className="link-btn" type="button" onClick={() => input.current?.click()}>
              choose files
            </button>
          </span>
          <span className="muted small">.cbl .cpy .sql .rpgle, up to 200 files</span>
          <input ref={input} type="file" multiple accept={accept} hidden onChange={(e) => void add(e.target.files)} />
          {demo && (
            <button className="btn btn-soft" type="button" onClick={() => setFiles(demoLegacy.files)}>
              Use the sample programs
            </button>
          )}
        </div>
        {files.length > 0 && (
          <ul className="chips">
            {files.map((f) => (
              <li key={f.name}>
                <span className="mono small">{f.name}</span>
                <button type="button" aria-label={`Remove ${f.name}`} onClick={() => setFiles(files.filter((x) => x !== f))}>
                  ×
                </button>
              </li>
            ))}
          </ul>
        )}

        <div className="form-row">
          <label>
            <span className="muted small">Connection name</span>
            <input value={system} onChange={(e) => setSystem(e.target.value)} />
          </label>
          <div>
            <span className="muted small">How Turgon calls them</span>
            <div className="segmented" role="tablist" aria-label="Transport">
              <button role="tab" aria-selected={transport === "mq"} className={transport === "mq" ? "on" : ""} onClick={() => setTransport("mq")}>
                z/OS CICS (MQ)
              </button>
              <button role="tab" aria-selected={transport === "dtaq"} className={transport === "dtaq" ? "on" : ""} onClick={() => setTransport("dtaq")}>
                IBM i (data queues)
              </button>
            </div>
          </div>
          <label>
            <span className="muted small">Code page</span>
            <select value={encoding} onChange={(e) => setEncoding(e.target.value)}>
              <option value="IBM037">IBM037 (US, Canada)</option>
              <option value="IBM280">IBM280 (Italy)</option>
              <option value="IBM273">IBM273 (Germany, Austria)</option>
              <option value="IBM297">IBM297 (France)</option>
              <option value="IBM284">IBM284 (Spain)</option>
              <option value="IBM1047">IBM1047 (Open Systems)</option>
            </select>
          </label>
        </div>
        <AgentPicker agents={agents} value={agent} onChange={setAgent} what="name each program's operation and propose mappings"
          after="Proposed fields wait for a data steward's approval." />
        <ErrorBanner error={error} />
        <div className="actions">
          {canAnalyze ? (
            <button className="btn btn-ok" type="button" disabled={busy || files.length === 0} onClick={() => void analyze()}>
              {busy ? (agent ? `Reading the sources with ${agent}…` : "Reading the sources…") : "Analyze"}
            </button>
          ) : (
            <span className="muted small">An operator can analyze sources.</span>
          )}
        </div>
      </div>

      {drafts && (
        <>
          <div className="section-head">
            <h2>Drafts</h2>
            <div className="segmented" role="tablist" aria-label="Drafts">
              {(
                [
                  ["programs", `Programs ${drafts.findings.programs.length}`],
                  ["connection", "Connection"],
                  ["mappings", `Mappings ${drafts.mappings.length}`],
                  ["report", "Report"],
                ] as const
              ).map(([k, label]) => (
                <button key={k} role="tab" aria-selected={tab === k} className={tab === k ? "on" : ""} onClick={() => setTab(k)}>
                  {label}
                </button>
              ))}
            </div>
          </div>
          {tab === "programs" && (
            <Programs drafts={drafts} canTranslate={canAnalyze} onTranslate={(name) => setTranslating(name)} />
          )}
          {translating && (
            <Translate key={translating} program={translating} files={files} agents={agents} initialAgent={drafts.agent ?? ""}
              needsCopybook={!drafts.findings.programs.find((p) => p.name === translating)?.interface} onClose={() => setTranslating(null)} />
          )}
          {tab === "connection" &&
            (drafts.connection ? (
              <Download name={`${system}.yaml`} text={drafts.connection} />
            ) : (
              <Empty>{drafts.error}</Empty>
            ))}
          {tab === "mappings" &&
            (drafts.mappings.length === 0 ? (
              <Empty>{drafts.ai ? `${drafts.agent ?? "The agent"} proposed no mapping.` : "Ask an AI agent to propose mappings: analyze again with one picked."}</Empty>
            ) : (
              drafts.mappings.map((m) => <MappingReview key={m.name} mapping={m} user={user} agent={drafts.agent} />)
            ))}
          {tab === "report" && (
            <div className="card">
              <Markdown text={drafts.report} />
            </div>
          )}
        </>
      )}
    </section>
  );
}

function Programs({ drafts, canTranslate, onTranslate }: { drafts: LegacyDrafts; canTranslate: boolean; onTranslate: (name: string) => void }) {
  return (
    <div className="card list-card">
      <table>
        <thead>
          <tr>
            <th>Program</th>
            <th>Called by</th>
            <th>Does</th>
            <th className="hide-sm">Key / ID</th>
            <th className="hide-sm">Notes</th>
            {canTranslate && <th />}
          </tr>
        </thead>
        <tbody>
          {drafts.findings.programs.map((p) => (
            <tr key={p.name}>
              <td>
                <span className="recipe-name mono">{p.name}</span>
                <span className="muted small">
                  {p.file} · {p.language}
                </span>
              </td>
              <td>
                {p.online ? <Pill tone="ok">{p.cics ? "CICS" : "CALL"}</Pill> : <Pill tone="neutral">{p.language === "rpg" ? "needs a copybook" : "batch"}</Pill>}
              </td>
              <td>
                <Pill tone={p.direction === "write" ? "warn" : p.direction === "read" ? "info" : "neutral"}>{p.direction}</Pill>
              </td>
              <td className="hide-sm mono small">{[p.keyField, p.idField].filter(Boolean).join(" / ") || "–"}</td>
              <td className="hide-sm small">{(p.notes ?? []).join(" ") || <span className="muted">–</span>}</td>
              {canTranslate && (
                <td>
                  {p.language === "cobol" && (
                    <button className="btn btn-soft" type="button" onClick={() => onTranslate(p.name)} title="Its logic as a Java connector module, for review">
                      Translate
                    </button>
                  )}
                </td>
              )}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function Download({ name, text }: { name: string; text: string }) {
  const url = useObjectURL(() => new Blob([text], { type: "application/yaml" }), [text]);
  return (
    <div className="card">
      <div className="card-head">
        <span className="mono">{name}</span>
        <a className="btn btn-soft" href={url ?? undefined} download={name}>
          Download
        </a>
      </div>
      <pre className="json yaml">{text}</pre>
    </div>
  );
}

function MappingReview({ mapping, user, agent }: { mapping: { name: string; yaml: string; fields: LegacyMappingField[]; signature?: string }; user: User; agent?: string }) {
  const [dec, setDec] = useState<Record<string, "approved" | "rejected">>({});
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [done, setDone] = useState<{ name: string; yaml: string } | null>(null);
  const canReview = user.roles.includes("steward");
  const decided = mapping.fields.every((f) => dec[f.target]);
  const rejected = mapping.fields.some((f) => dec[f.target] === "rejected");

  async function submit() {
    setBusy(true);
    setError(null);
    try {
      setDone(await api.legacyMapping({ yaml: mapping.yaml, signature: mapping.signature, decisions: dec, note: note.trim() || undefined }));
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
    setBusy(false);
  }

  if (done) return <Download name={`${done.name}.yaml`} text={done.yaml} />;
  return (
    <article className="card">
      <div className="card-head">
        <div>
          <div className="title mono">{mapping.name}</div>
          <div className="muted small">Proposed by {agent ?? "an AI agent"} · approve or reject each field</div>
        </div>
        <Pill tone="info">origin ai</Pill>
      </div>
      <ul className="fields">
        {mapping.fields.map((f) => (
          <li key={f.target} className={dec[f.target] ? `field-${dec[f.target]}` : ""}>
            <div className="field-main">
              <span className="mono">{f.target}</span>
              <span className="muted">←</span>
              <code>{f.expression}</code>
              <Pill tone={f.confidence >= 0.95 ? "ok" : f.confidence >= 0.8 ? "warn" : "bad"}>{Math.round(f.confidence * 100)}%</Pill>
            </div>
            {f.rationale && <div className="muted small">{f.rationale}</div>}
            {canReview && (
              <div className="segmented small-seg" role="radiogroup" aria-label={`Decision on ${f.target}`}>
                <button role="radio" aria-checked={dec[f.target] === "approved"} className={dec[f.target] === "approved" ? "on" : ""} onClick={() => setDec({ ...dec, [f.target]: "approved" })}>
                  Approve
                </button>
                <button role="radio" aria-checked={dec[f.target] === "rejected"} className={dec[f.target] === "rejected" ? "on" : ""} onClick={() => setDec({ ...dec, [f.target]: "rejected" })}>
                  Reject
                </button>
              </div>
            )}
          </li>
        ))}
      </ul>
      <ErrorBanner error={error} />
      {canReview ? (
        <div className="decide">
          <input
            aria-label="Note"
            placeholder={rejected ? "Why the rejected fields are wrong (required, kept in the audit log)" : "Note for the audit log (optional)"}
            value={note}
            onChange={(e) => setNote(e.target.value)}
            maxLength={1000}
          />
          <button className="btn btn-ok" type="button" disabled={busy || !decided || (rejected && !note.trim())} onClick={() => void submit()}>
            Review and download
          </button>
        </div>
      ) : (
        <p className="muted small">A data steward can approve these fields.</p>
      )}
    </article>
  );
}

// Translate turns a program's logic into a Java connector module: with an
// AI agent, translated; without, scaffolded around the logic kept as a
// comment. The module is shown with its tests and review checklist, and
// downloaded as a zip; nothing builds or deploys it here.
function Translate({ program, files, agents, initialAgent, needsCopybook, onClose }: {
  program: string; files: { name: string; content: string }[]; agents: LegacyAgent[]; initialAgent: string; needsCopybook: boolean; onClose: () => void;
}) {
  const [agent, setAgent] = useState(initialAgent);
  const [copybook, setCopybook] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [mod, setMod] = useState<LegacyModule | null>(null);
  const [open, setOpen] = useState("REVIEW.md");
  const zipUrl = useObjectURL(
    () => (mod ? new Blob([Uint8Array.from(atob(mod.zip), (c) => c.charCodeAt(0))], { type: "application/zip" }) : null),
    [mod],
  );

  async function run() {
    setBusy(true);
    setError(null);
    try {
      setMod(await api.legacyTranslate({ program, ai: agent !== "", agent: agent || undefined, files, copybook: copybook.trim() || undefined }));
      setOpen("REVIEW.md");
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
    setBusy(false);
  }

  const paths = mod ? Object.keys(mod.files).sort((a, b) => (a === "REVIEW.md" ? -1 : b === "REVIEW.md" ? 1 : a.localeCompare(b))) : [];
  return (
    <article className="card translate">
      <div className="card-head">
        <div>
          <div className="title">
            Translate <span className="mono">{program}</span>
          </div>
          <div className="muted small">Its logic as a Java connector module, with tests and a review checklist. Nothing is built or deployed here.</div>
        </div>
        <button className="link-btn small" type="button" onClick={onClose}>
          Close
        </button>
      </div>
      {!mod && (
        <>
          {needsCopybook && (
            <label className="stack">
              <span className="muted small">{program} has no LINKAGE SECTION: paste the copybook of the record it works on</span>
              <textarea className="mono" rows={5} value={copybook} onChange={(e) => setCopybook(e.target.value)} placeholder={"01  REC.\n    05  ORDER-NO  PIC X(10)."} />
            </label>
          )}
          <AgentPicker agents={agents} value={agent} onChange={setAgent} what="translate the logic"
            none="Without one, the module is scaffolded and its logic left to translate by hand." />
          <ErrorBanner error={error} />
          <div className="actions">
            <button className="btn btn-ok" type="button" disabled={busy || (needsCopybook && !copybook.trim())} onClick={() => void run()}>
              {busy ? (agent ? `${agent} is translating…` : "Writing the module…") : agent ? "Translate" : "Scaffold the module"}
            </button>
          </div>
        </>
      )}
      {mod && (
        <>
          <div className="module-head">
            <span>
              <span className="mono">{mod.name}</span>{" "}
              <Pill tone={mod.translated ? "info" : "neutral"}>{mod.translated ? `translated by ${mod.agent ?? "an AI agent"}` : "scaffolded"}</Pill>
            </span>
            {zipUrl && (
              <a className="btn btn-ok" href={zipUrl} download={`${mod.name}.zip`}>
                Download zip
              </a>
            )}
          </div>
          <div className="module">
            <ul className="tree" aria-label="Files">
              {paths.map((p) => (
                <li key={p}>
                  <button type="button" className={open === p ? "on" : ""} onClick={() => setOpen(p)} title={p}>
                    {p.split("/").pop()}
                  </button>
                </li>
              ))}
            </ul>
            <div className="module-file">
              <div className="mono muted small">{open}</div>
              {open.endsWith(".md") ? <Markdown text={mod.files[open] ?? ""} /> : <pre className="json yaml">{mod.files[open]}</pre>}
            </div>
          </div>
        </>
      )}
    </article>
  );
}

const providers: Record<string, string> = {
  anthropic: "Claude API",
  openai: "OpenAI-compatible",
  "azure-openai": "Azure OpenAI",
  gemini: "Gemini API",
  vertex: "Vertex AI",
  bedrock: "Amazon Bedrock",
};

// AgentPicker picks the AI agent the sources go to, or none, and says
// where they would go: inside the network, or to which provider's host.
function AgentPicker({ agents, value, onChange, what, after, none }: {
  agents: LegacyAgent[]; value: string; onChange: (name: string) => void; what: string; after?: string; none?: string;
}) {
  if (agents.length === 0) {
    return (
      <div className="agent-pick off">
        <strong>No AI agent</strong>
        <span className="muted small">
          Not enabled on this console: start it with --legacy-agents (Claude, OpenAI-compatible models, Gemini, Vertex AI, Bedrock) or --legacy-ai.
          {none ? ` ${none}` : ""}
        </span>
      </div>
    );
  }
  const a = agents.find((x) => x.name === value);
  return (
    <div className={`agent-pick${a ? "" : " none"}`}>
      <label className="agent-pick-row">
        <span>
          <strong>AI agent</strong> <span className="muted">to {what}</span>
        </span>
        <select value={value} onChange={(e) => onChange(e.target.value)} aria-label="AI agent">
          <option value="">None</option>
          {agents.map((x) => (
            <option key={x.name} value={x.name}>
              {x.name} · {x.model}
            </option>
          ))}
        </select>
      </label>
      {a ? (
        <div className="agent-where">
          <Pill tone={a.private ? "ok" : "warn"}>{a.private ? "stays in your network" : "leaves your network"}</Pill>
          <span className="muted small">
            The sources are sent to {providers[a.provider] ?? a.provider} ({a.model}) at <span className="mono">{a.host}</span>, recorded in the audit log first.
            {after ? ` ${after}` : ""}
          </span>
        </div>
      ) : (
        <span className="muted small">Nothing leaves the console.{none ? ` ${none}` : ""}</span>
      )}
    </div>
  );
}
