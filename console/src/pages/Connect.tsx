import { useEffect, useMemo, useState } from "react";
import { useObjectURL } from "../hooks";
import { api } from "../api";
import { Empty, ErrorBanner, Link, Pill } from "../components";
import { humanize } from "../format";
import type { CheckResult, OnboardingDraft, OnboardingTemplate, User } from "../types";

const steps = ["Choose a system", "Configure it", "Test the connection", "First recipe"] as const;

// Connect is guided onboarding: start from a connection the catalog has,
// name and configure the new one, test it against the system, and draft a
// first recipe, verified against the catalog. Nothing is saved here: the
// files are downloaded and added to the catalog through its review.
export function Connect({ user }: { user: User }) {
  const [templates, setTemplates] = useState<OnboardingTemplate[] | null>(null);
  const [checks, setChecks] = useState(false);
  const [repo, setRepo] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [step, setStep] = useState(0);
  const [query, setQuery] = useState("");
  const [tpl, setTpl] = useState<OnboardingTemplate | null>(null);
  const [name, setName] = useState("");
  const [yaml, setYaml] = useState("");
  const [secret, setSecret] = useState("");
  const [results, setResults] = useState<CheckResult[] | null>(null);
  const [recipe, setRecipe] = useState("");
  const [draft, setDraft] = useState<OnboardingDraft | null>(null);
  const [busy, setBusy] = useState(false);
  const canOperate = user.roles.includes("operator");

  useEffect(() => {
    api.onboardingTemplates().then(
      (r) => {
        setTemplates(r.templates);
        setChecks(r.checks);
        setRepo(r.catalogRepo ?? "");
      },
      (e: Error) => setError(e.message),
    );
  }, []);

  const shown = (templates ?? []).filter((t) =>
    [t.name, t.system, t.description, t.connector].join(" ").toLowerCase().includes(query.trim().toLowerCase()),
  );

  function choose(t: OnboardingTemplate) {
    const n = `${t.name}-2`;
    // Another system's credential must never be sent to this one.
    setSecret("");
    setTpl(t);
    setName(n);
    setYaml(rename(t.yaml, t.name, n));
    setResults(null);
    setDraft(null);
    setRecipe(t.recipes?.[0] ?? "");
    setStep(1);
  }

  async function test() {
    setBusy(true);
    setError(null);
    try {
      setResults((await api.onboardingCheck({ yaml, secret })).results);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
    setBusy(false);
  }

  async function makeDraft() {
    if (!tpl) return;
    setBusy(true);
    setError(null);
    try {
      setDraft(await api.onboardingDraft({ yaml, template: tpl.name, recipe }));
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
    setBusy(false);
  }

  const passed = results !== null && results.every((r) => r.ok);
  return (
    <section>
      <header className="page-head">
        <h1>Import a connection (YAML)</h1>
        <p className="muted">
          For technical teams: start from a connection the catalog has, edit its YAML, test it, and draft a first recipe
          the verifier checks. Nothing is saved or deployed here. Most systems are simpler to connect from{" "}
          <Link to="/connect">Connect a system</Link>.
        </p>
      </header>

      <ol className="stepper" aria-label="Steps">
        {steps.map((label, i) => (
          <li key={label} className={i === step ? "on" : i < step ? "done" : ""}>
            <button type="button" disabled={i > 0 && !tpl} onClick={() => setStep(i)}>
              <span className="step-n">{i < step ? "✓" : i + 1}</span>
              <span className="step-label">{label}</span>
            </button>
          </li>
        ))}
      </ol>
      <ErrorBanner error={error} />

      {step === 0 && (
        <>
          <input className="search" placeholder="Search: Magento, NetSuite, SAP, mainframe…" value={query} onChange={(e) => setQuery(e.target.value)} />
          {templates && shown.length === 0 && <Empty>No connection in the catalog matches.</Empty>}
          <div className="templates">
            {shown.map((t) => (
              <button key={t.name} type="button" className={`card template${tpl?.name === t.name ? " on" : ""}`} onClick={() => choose(t)}>
                <span className="title">{humanize(t.name)}</span>
                <span className="muted small">{t.system ?? t.connector}</span>
                {t.description && <span className="small template-desc">{t.description}</span>}
                <span className="pills">
                  <Pill tone="neutral">{t.connector}</Pill>
                  {(t.events?.length ?? 0) > 0 && <Pill tone="ok">{t.events!.length} events</Pill>}
                  {(t.operations?.length ?? 0) > 0 && <Pill tone="warn">{t.operations!.length} writes</Pill>}
                  {(t.recipes?.length ?? 0) > 0 && <Pill tone="info">{t.recipes!.length} recipes</Pill>}
                </span>
              </button>
            ))}
          </div>
        </>
      )}

      {step === 1 && tpl && (
        <div className="card">
          <div className="form-row">
            <label>
              <span className="muted small">Connection name</span>
              <input
                value={name}
                onChange={(e) => {
                  setYaml(rename(yaml, name, e.target.value));
                  setName(e.target.value);
                  setResults(null);
                  setDraft(null);
                }}
              />
            </label>
            <label className="grow">
              <span className="muted small">Secret ({tpl.secretRef ?? "the connection's"}), used for the test only, never stored</span>
              <input
                type="password"
                autoComplete="off"
                value={secret}
                onChange={(e) => {
                  setSecret(e.target.value);
                  setResults(null); // a test of other credentials says nothing of these
                }}
                placeholder="API token, or user:password"
              />
            </label>
          </div>
          <label className="stack">
            <span className="muted small">
              Settings, from <span className="mono">{tpl.name}</span>: set the URL or host and anything specific to your system
            </span>
            <textarea
              className="mono yaml-edit"
              rows={18}
              spellCheck={false}
              value={yaml}
              onChange={(e) => {
                setYaml(e.target.value);
                setResults(null);
                setDraft(null);
              }}
            />
          </label>
          <div className="actions">
            <button className="btn btn-ok" type="button" onClick={() => setStep(2)}>
              Next: test it
            </button>
          </div>
        </div>
      )}

      {step === 2 && tpl && (
        <div className="card">
          {!checks || !tpl.checkable ? (
            <p>
              {!checks ? "Connection tests are off on this console (start it with --onboarding-check). " : `This console cannot run the ${tpl.connector} connector. `}
              Test it where the worker runs: compile a recipe that uses it, then <code>turgon check -s runtime-spec.json</code>.
            </p>
          ) : (
            <>
              <p className="muted">
                The console connects to <span className="mono">{name}</span> with these settings and the secret, and checks what its recipes rely on.
              </p>
              {canOperate ? (
                <button className="btn btn-ok" type="button" disabled={busy} onClick={() => void test()}>
                  {busy ? "Testing…" : results ? "Test again" : "Test the connection"}
                </button>
              ) : (
                <p className="muted small">An operator can test it.</p>
              )}
              {results && (
                <ul className="checks">
                  {results.map((r, i) => (
                    <li key={i} className={r.ok ? "ok" : "bad"}>
                      <span className="check-mark" aria-hidden>
                        {r.ok ? "✓" : "!"}
                      </span>
                      <span>
                        <strong>{r.name}</strong> {r.detail && <span className="muted">{r.detail}</span>}
                        {r.fix && <span className="small check-fix">Fix: {r.fix}</span>}
                      </span>
                    </li>
                  ))}
                </ul>
              )}
            </>
          )}
          <div className="actions">
            <button className={`btn ${passed || !checks || !tpl.checkable ? "btn-ok" : ""}`} type="button" onClick={() => setStep(3)}>
              Next: first recipe
            </button>
          </div>
        </div>
      )}

      {step === 3 && tpl && (
        <div className="card">
          {(tpl.recipes?.length ?? 0) === 0 ? (
            <Empty>No recipe in the catalog uses {tpl.name} yet: write the first one by hand.</Empty>
          ) : (
            <>
              <div className="form-row">
                <label className="grow">
                  <span className="muted small">Start from a recipe {tpl.name} is used in</span>
                  <select value={recipe} onChange={(e) => setRecipe(e.target.value)}>
                    {tpl.recipes!.map((r) => (
                      <option key={r} value={r}>
                        {humanize(r)} ({r})
                      </option>
                    ))}
                  </select>
                </label>
                {canOperate && (
                  <button className="btn btn-ok" type="button" disabled={busy || !recipe} onClick={() => void makeDraft()}>
                    {busy ? "Drafting…" : "Draft and verify"}
                  </button>
                )}
              </div>
              {draft && <Draft draft={draft} connection={{ name, yaml }} />}
              {draft && repo && draft.report.deployable && canOperate && tpl && (
                <Propose repo={repo} request={{ yaml, template: tpl.name, recipe }} />
              )}
            </>
          )}
        </div>
      )}
    </section>
  );
}

// rename puts a connection's new name in its YAML's metadata.name.
function rename(yaml: string, from: string, to: string): string {
  return yaml.replace(new RegExp(`^(\\s*name:\\s*)${from.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}\\s*$`, "m"), `$1${to}`);
}

function Draft({ draft, connection }: { draft: OnboardingDraft; connection: { name: string; yaml: string } }) {
  const r = draft.report;
  const findings = (r.findings ?? []).filter((f) => f.severity !== "info");
  const files = useMemo(
    () => [
      { name: `connections/${connection.name}.yaml`, text: connection.yaml },
      ...Object.entries(draft.mappings ?? {}).map(([n, text]) => ({ name: `mappings/${n}.yaml`, text })),
      { name: `recipes/${/name:\s*(\S+)/.exec(draft.recipe.split("metadata:")[1] ?? "")?.[1] ?? "recipe"}.yaml`, text: draft.recipe },
    ],
    [draft, connection],
  );
  return (
    <div className="draft">
      <div className={`callout ${r.deployable ? "callout-ok" : "callout-bad"}`}>
        <strong>{r.deployable ? "The verifier says it can deploy" : "The verifier blocks it"}</strong>{" "}
        <Pill tone="info">{r.level}</Pill>
        {findings.length > 0 && (
          <ul className="findings">
            {findings.map((f, i) => (
              <li key={i} className={`sev-${f.severity}`}>
                <span className="mono small">
                  {f.severity} · {f.stage}
                </span>
                <div>{f.message}</div>
              </li>
            ))}
          </ul>
        )}
        {(r.reviewQueue?.length ?? 0) > 0 && <p className="small">{r.reviewQueue!.length} mapped field(s) will wait for a data steward's review.</p>}
      </div>
      {files.map((f) => (
        <FileCard key={f.name} name={f.name} text={f.text} />
      ))}
    </div>
  );
}

function FileCard({ name, text }: { name: string; text: string }) {
  const url = useObjectURL(() => new Blob([text], { type: "application/yaml" }), [text]);
  return (
    <details className="file">
      <summary>
        <span className="mono">{name}</span>
        <a className="btn btn-soft" href={url ?? undefined} download={name.split("/").pop()} onClick={(e) => e.stopPropagation()}>
          Download
        </a>
      </summary>
      <pre className="json yaml">{text}</pre>
    </details>
  );
}

// Propose opens a pull request on the catalog's repository with what was
// drafted: the console drafts it again server-side, so the pull request
// holds exactly what the verifier passed.
function Propose({ repo, request }: { repo: string; request: { yaml: string; template: string; recipe: string } }) {
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [done, setDone] = useState<{ url: string; branch: string } | null>(null);
  async function propose() {
    setBusy(true);
    setError(null);
    try {
      setDone(await api.onboardingPropose({ ...request, note: note.trim() || undefined }));
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
    setBusy(false);
  }
  if (done) {
    return (
      <div className="callout callout-ok propose">
        <strong>Pull request opened</strong>{" "}
        {done.url ? (
          <a href={done.url} target="_blank" rel="noreferrer noopener">
            {done.url}
          </a>
        ) : (
          <span className="muted">(demo: nothing is pushed)</span>
        )}
        <div className="mono small">branch {done.branch}</div>
      </div>
    );
  }
  return (
    <div className="propose">
      <ErrorBanner error={error} />
      <div className="decide">
        <input aria-label="Note for the pull request" placeholder="Note for the reviewers (optional)" value={note} onChange={(e) => setNote(e.target.value)} maxLength={2000} />
        <button className="btn btn-ok" type="button" disabled={busy} onClick={() => void propose()}>
          {busy ? "Opening…" : `Open a pull request on ${repo}`}
        </button>
      </div>
      <p className="muted small">The connection, mappings and recipe go on a new branch for review; nothing is merged or deployed. The secret is not included.</p>
    </div>
  );
}
