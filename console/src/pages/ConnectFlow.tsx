import { useEffect, useMemo, useState } from "react";
import { api } from "../api";
import { ErrorBanner, Link, Pill } from "../components";
import { checkTitle, flowTitle, slugOf } from "../connect";
import { useObjectURL } from "../hooks";
import type { CheckResult, ConnectPlan, ConnectRequest, ConnectSystem, ConnectSystems, ConnectTurnedOn, User } from "../types";

const stepNames = ["Choose", "Sign in", "Check", "What to sync", "Fields", "Turn on"] as const;

// Ordered for a company: its core systems first, stores last.
const groups: { id: ConnectSystem["group"]; name: string }[] = [
  { id: "erp", name: "ERP and accounting" },
  { id: "crm", name: "CRM" },
  { id: "hr", name: "HR and payroll" },
  { id: "data", name: "Databases and files" },
  { id: "legacy", name: "Legacy" },
  { id: "store", name: "Stores" },
  { id: "other", name: "Other" },
];

// Systems customers ask for that the catalog does not have yet.
const comingSoon: { title: string; group: ConnectSystem["group"] }[] = [
  { title: "Sage X3", group: "erp" },
  { title: "Infor M3", group: "erp" },
];

function monogram(title: string): string {
  const words = title.replace(/\(.*\)/, "").split(/[\s/–-]+/).filter((w) => /[A-Za-z0-9]/.test(w));
  const skip = new Set(["sap", "microsoft", "oracle", "salesforce", "dynamics", "365"]);
  const main = words.filter((w) => !skip.has(w.toLowerCase()));
  const use = main.length ? main : words;
  return use.length > 1 ? (use[0]![0]! + use[1]![0]!).toUpperCase() : (use[0] ?? "?").slice(0, 2).toUpperCase();
}

// ConnectFlow connects a system without YAML: pick it, sign in, check it,
// pick the flows, review how fields match, turn it on. Turning it on
// proposes the files to the catalog repository (or downloads them); the
// secret goes to the vault.
export function ConnectFlow({ user }: { user: User }) {
  const [info, setInfo] = useState<ConnectSystems | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [step, setStep] = useState(0);
  const [query, setQuery] = useState("");
  const [sys, setSys] = useState<ConnectSystem | null>(null);
  const [title, setTitle] = useState("");
  const [values, setValues] = useState<Record<string, string>>({});
  const [secret, setSecret] = useState<Record<string, string>>({});
  const [results, setResults] = useState<CheckResult[] | null>(null);
  const [stored, setStored] = useState<string | null>(null);
  const [picked, setPicked] = useState<string[]>([]);
  const [approve, setApprove] = useState(true);
  const [plans, setPlans] = useState<ConnectPlan[] | null>(null);
  const [secretRef, setSecretRef] = useState("");
  const [note, setNote] = useState("");
  const [done, setDone] = useState<ConnectTurnedOn | null>(null);
  const [busy, setBusy] = useState(false);
  const canOperate = user.roles.includes("operator");

  useEffect(() => {
    api.connectSystems().then(setInfo, (e: Error) => setError(e.message));
  }, []);

  const req = (): ConnectRequest => ({ template: sys?.template ?? "", title, values, secret, recipes: picked, approve, note: note || undefined });

  async function run<T>(f: () => Promise<T>, then: (v: T) => void) {
    setBusy(true);
    setError(null);
    try {
      then(await f());
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
    setBusy(false);
  }

  function choose(s: ConnectSystem) {
    setSys(s);
    setTitle(s.title);
    setValues({});
    // Another system's credential must never be sent to this one.
    setSecret({});
    setResults(null);
    setStored(null);
    setPicked(s.recipes.length === 1 ? [s.recipes[0]!.name] : []);
    setPlans(null);
    setDone(null);
    setError(null);
    setStep(1);
  }

  const slug = slugOf(title);
  const formFilled =
    !!sys && slug !== "" && sys.fields.every((f) => (values[f.key] ?? "").trim() !== "") && sys.secret.every((f) => (secret[f.key] ?? "") !== "");
  const checksPassed = !!results && results.length > 0 && results.every((r) => r.ok);

  function toFlows() {
    // Stored once: the vault never replaces a secret the console made.
    if (info?.storeSecrets && !stored) {
      void run(() => api.connectSecret(req()), (r) => {
        setStored(r.ref);
        setStep(3);
      });
    } else setStep(3);
  }

  function toFields() {
    void run(() => api.connectPlan(req()), (r) => {
      setPlans(r.plans);
      setSecretRef(r.secretRef);
      setStep(4);
    });
  }

  if (!canOperate) {
    return (
      <>
        <Head />
        <div className="empty">Connecting a system is for operators. Ask one to connect it, or to give you the operator role.</div>
      </>
    );
  }

  return (
    <>
      <Head />
      <ol className="cx-steps" aria-label="Steps">
        {stepNames.map((n, i) => (
          <li key={n} className={i === step ? "on" : i < step ? "done" : ""} aria-current={i === step ? "step" : undefined}>
            <span className="cx-dot" aria-hidden="true">
              {i < step ? "✓" : i + 1}
            </span>
            {n}
          </li>
        ))}
      </ol>
      <ErrorBanner error={error} />

      {step === 0 && <Gallery info={info} query={query} setQuery={setQuery} choose={choose} />}

      {step === 1 && sys && (
        <section className="cx-split" aria-labelledby="cx-sign">
          <form
            className="card cx-form"
            onSubmit={(e) => {
              e.preventDefault();
              if (!formFilled) return;
              if (info?.checks && sys.checkable) void run(() => api.connectCheck(req()), (r) => (setResults(r.results), setStep(2)));
              else setStep(2);
            }}
          >
            <div className="cx-sys">
              <span className={`cx-mono g-${sys.group}`} aria-hidden="true">
                {monogram(sys.title)}
              </span>
              <div>
                <h2 id="cx-sign">Sign in to {sys.title}</h2>
                <p className="muted small">Use an integration user, not a person’s account.</p>
              </div>
            </div>
            <div className="cx-field">
              <label htmlFor="cx-title">Name in Turgon</label>
              <input id="cx-title" value={title} onChange={(e) => setTitle(e.target.value)} maxLength={80} aria-describedby="cx-title-h" required />
              <span id="cx-title-h" className="muted small">
                {slug ? <>Saved as <code>{slug}</code></> : "Use letters or digits."}
              </span>
            </div>
            {sys.fields.map((f) => (
              <div className="cx-field" key={f.key}>
                <label htmlFor={`cx-f-${f.key}`}>{f.label}</label>
                <input
                  id={`cx-f-${f.key}`}
                  value={values[f.key] ?? ""}
                  placeholder={f.example}
                  inputMode={f.example?.startsWith("http") ? "url" : undefined}
                  autoComplete="off"
                  spellCheck={false}
                  aria-describedby={f.hint ? `cx-h-${f.key}` : undefined}
                  onChange={(e) => setValues({ ...values, [f.key]: e.target.value })}
                  required
                />
                {f.hint && (
                  <span id={`cx-h-${f.key}`} className="muted small">
                    {f.hint}
                  </span>
                )}
              </div>
            ))}
            <div className="cx-secret">
              {sys.secret.map((f) => (
                <div className="cx-field" key={f.key}>
                  <label htmlFor={`cx-s-${f.key}`}>{f.label}</label>
                  <input
                    id={`cx-s-${f.key}`}
                    type={f.hidden ? "password" : "text"}
                    value={secret[f.key] ?? ""}
                    autoComplete="off"
                    spellCheck={false}
                    aria-describedby={f.hint ? `cx-sh-${f.key}` : undefined}
                    onChange={(e) => (setSecret({ ...secret, [f.key]: e.target.value }), setStored(null))}
                    required
                  />
                  {f.hint && (
                    <span id={`cx-sh-${f.key}`} className="muted small">
                      {f.hint}
                    </span>
                  )}
                </div>
              ))}
              <p className="muted small cx-lock">
                <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2.2" aria-hidden="true">
                  <rect x="5" y="11" width="14" height="9" rx="2" />
                  <path d="M8 11V8a4 4 0 0 1 8 0v3" />
                </svg>
                {info?.storeSecrets
                  ? "Stored in your vault when you continue. Nobody sees it again, Turgon’s console included."
                  : "Used only to check the connection. This console does not write to the vault: your administrator stores it."}
              </p>
            </div>
            <div className="actions">
              <button type="button" className="btn" onClick={() => setStep(0)}>
                Back
              </button>
              <button type="submit" className="btn btn-ok" disabled={!formFilled || busy}>
                {info?.checks && sys.checkable ? (busy ? "Checking…" : "Check the connection") : "Continue"}
              </button>
            </div>
          </form>
          <aside className="cx-aside">
            {sys.grants && sys.grants.length > 0 && (
              <div className="cx-note">
                <strong>What Turgon will do</strong>
                <ul>
                  {sys.grants.map((g) => (
                    <li key={g}>{g}.</li>
                  ))}
                  <li>Never delete anything.</li>
                </ul>
              </div>
            )}
            {sys.help && (
              <a href={sys.help} target="_blank" rel="noreferrer">
                How to prepare {sys.title} for Turgon
              </a>
            )}
          </aside>
        </section>
      )}

      {step === 2 && sys && (
        <section className="card cx-card" aria-labelledby="cx-check">
          {results ? (
            <>
              <h2 id="cx-check">{checksPassed ? `${title} is connected` : `${title} is not connected yet`}</h2>
              <p className="muted">{checksPassed ? "Everything Turgon needs answered." : "Fix what is marked below, then check again."}</p>
              <ul className="cx-checks">
                {results.map((r, i) => (
                  <li key={i}>
                    <span className={`cx-badge ${r.ok ? "ok" : "bad"}`} aria-label={r.ok ? "passed" : "failed"}>
                      {r.ok ? "✓" : "!"}
                    </span>
                    <span>
                      <span className="cx-check-title">{checkTitle(r.name, r.ok)}</span>
                      {r.detail && <span className="muted small cx-block">{r.detail}</span>}
                      {r.fix && <span className="small cx-block">What to do: {r.fix}</span>}
                    </span>
                  </li>
                ))}
              </ul>
            </>
          ) : (
            <>
              <h2 id="cx-check">The connection was not checked here</h2>
              <p className="muted">
                {info?.checks
                  ? `${sys.title} runs in a sidecar this console cannot reach: it is checked when the worker starts.`
                  : "Connection checks are off on this console (turgon console --onboarding-check): it is checked when the worker starts."}
              </p>
            </>
          )}
          <div className="actions">
            <button className="btn" onClick={() => setStep(1)}>
              Change details
            </button>
            <button className="btn btn-ok" onClick={toFlows} disabled={busy || (!!results && !checksPassed)}>
              {busy ? "Saving…" : "Choose what to sync"}
            </button>
          </div>
        </section>
      )}

      {step === 3 && sys && (
        <section aria-labelledby="cx-flows">
          <h2 id="cx-flows" className="cx-h2">
            What should Turgon keep in sync?
          </h2>
          {stored && <p className="muted small">The secret is in the vault at <code>{stored}</code>.</p>}
          {sys.recipes.length === 0 ? (
            <div className="empty">The catalog has no ready-made flow for {sys.title} yet. Your team can add one; the connection is still worth turning on.</div>
          ) : (
            <div className="cx-flows">
              {sys.recipes.map((r) => {
                const on = picked.includes(r.name);
                return (
                  <label key={r.name} className={`card cx-flow${on ? " on" : ""}`}>
                    <input
                      type="checkbox"
                      role="switch"
                      className="cx-switch"
                      checked={on}
                      onChange={() => setPicked(on ? picked.filter((x) => x !== r.name) : [...picked, r.name])}
                    />
                    <span className="cx-flow-text">
                      <span className="title">{flowTitle(r)}</span>
                      <span className="muted small">
                        When {r.trigger.replace(sys.template, title)}
                        {r.writes && r.writes.length > 0 && <> · writes {r.writes.map((w) => w.replace(sys.template, title)).join(", ")}</>}
                      </span>
                      {r.others && r.others.length > 0 && <span className="muted small">With {r.others.join(", ")}, already connected</span>}
                    </span>
                  </label>
                );
              })}
            </div>
          )}
          <label className="card cx-flow cx-guard">
            <input type="checkbox" role="switch" className="cx-switch" checked={approve} onChange={() => setApprove(!approve)} />
            <span className="cx-flow-text">
              <span className="title">Approve each write</span>
              <span className="muted small">
                Every write Turgon would make waits in Approvals with its preview, until you switch this off in the recipe. Recommended for the first weeks.
              </span>
            </span>
          </label>
          <div className="actions cx-bar">
            <span className="muted small">
              {picked.length === 0 ? "Pick at least one flow." : `${picked.length} flow${picked.length === 1 ? "" : "s"} selected.`}
            </span>
            <span className="spacer" />
            <button className="btn" onClick={() => setStep(2)}>
              Back
            </button>
            <button className="btn btn-ok" onClick={toFields} disabled={busy || picked.length === 0}>
              {busy ? "Matching fields…" : "Review the fields"}
            </button>
          </div>
        </section>
      )}

      {step === 4 && sys && plans && <Fields plans={plans} title={title} />}
      {step === 4 && sys && plans && (
        <div className="card cx-turnon">
          <div className="cx-flow-text">
            <span className="title">{plans.every((p) => p.deployable) ? "Ready to turn on" : "Not ready yet"}</span>
            <span className="muted small">
              {plans.every((p) => p.deployable)
                ? info?.catalogRepo
                  ? "Turning on sends the change for go-live: it is live once your team merges it and it is deployed."
                  : "This console has no catalog repository: you get the files to give your team."
                : "The verifier blocks a flow: see what it says above."}
            </span>
            {!stored && secretRef && (
              <span className="small">
                Before it can run, your administrator stores the secret at <code>{secretRef}</code>.
              </span>
            )}
          </div>
          <label className="cx-note-field">
            Note for the reviewers (optional)
            <textarea rows={2} value={note} maxLength={2000} onChange={(e) => setNote(e.target.value)} />
          </label>
          <div className="actions">
            <button className="btn" onClick={() => setStep(3)}>
              Back
            </button>
            <button
              className="btn btn-ok"
              disabled={busy || !plans.every((p) => p.deployable)}
              onClick={() => void run(() => api.connectTurnOn(req()), (r) => (setDone(r), setStep(5)))}
            >
              {busy ? "Turning on…" : "Turn on"}
            </button>
          </div>
        </div>
      )}

      {step === 5 && done && <Done done={done} title={title} restart={() => (setSys(null), setStep(0))} />}
    </>
  );
}

function Head() {
  return (
    <div className="page-head cx-head">
      <div>
        <h1>Connect a system</h1>
        <p className="lede">Six short steps. Nothing goes live until you turn it on.</p>
      </div>
      <Link to="/connect/yaml" className="small">
        Prefer YAML? Import a connection
      </Link>
    </div>
  );
}

function Gallery({
  info,
  query,
  setQuery,
  choose,
}: {
  info: ConnectSystems | null;
  query: string;
  setQuery: (q: string) => void;
  choose: (s: ConnectSystem) => void;
}) {
  const q = query.trim().toLowerCase();
  const shown = useMemo(
    () => (info?.systems ?? []).filter((s) => [s.title, s.template, s.description].join(" ").toLowerCase().includes(q)),
    [info, q],
  );
  if (!info) return <div className="empty">Loading systems…</div>;
  // An in-house system with a database is connected like the generic one.
  const db = info.systems.find((s) => s.template === "company-db");
  return (
    <section aria-labelledby="cx-pick">
      <div className="cx-pick-head">
        <h2 id="cx-pick" className="cx-h2">
          Which system?
        </h2>
        <input className="cx-search" type="search" placeholder={`Search ${info.systems.length} systems`} aria-label="Search systems" value={query} onChange={(e) => setQuery(e.target.value)} />
      </div>
      {groups.map((g) => {
        const items = shown.filter((s) => s.group === g.id);
        const soon = q ? [] : comingSoon.filter((c) => c.group === g.id);
        if (items.length === 0 && soon.length === 0) return null;
        return (
          <div key={g.id} className="cx-group">
            <h3>{g.name}</h3>
            <div className="cx-gallery">
              {items.map((s) => (
                <button key={s.template} type="button" className="cx-tile" onClick={() => choose(s)}>
                  <span className={`cx-mono g-${s.group}`} aria-hidden="true">
                    {monogram(s.title)}
                  </span>
                  <span className="cx-tile-text">
                    <span className="title">{s.title}</span>
                    <span className="muted small">
                      {s.recipes.length} ready-made flow{s.recipes.length === 1 ? "" : "s"}
                    </span>
                  </span>
                </button>
              ))}
              {soon.map((c) => (
                <div key={c.title} className="cx-tile soon" aria-disabled="true">
                  <span className="cx-mono g-other" aria-hidden="true">
                    {monogram(c.title)}
                  </span>
                  <span className="cx-tile-text">
                    <span className="title">{c.title}</span>
                    <span className="muted small">Coming soon</span>
                  </span>
                </div>
              ))}
            </div>
          </div>
        );
      })}
      {shown.length === 0 && <div className="empty">No system matches “{query}”.</div>}
      <div className="card cx-other">
        <div className="cx-flow-text">
          <span className="title">Not in the list, or built in-house?</span>
          <span className="muted small">Tell us what it offers, and Turgon picks the way in.</span>
        </div>
        <div className="cx-other-links">
          <Link to="/connect/yaml" className="btn btn-soft">
            It has an API
          </Link>
          {db && (
            <button type="button" className="btn btn-soft" onClick={() => choose(db)}>
              A database
            </button>
          )}
          <Link to="/legacy" className="btn btn-soft">
            Only its code
          </Link>
        </div>
      </div>
    </section>
  );
}

const statusPill: Record<string, { tone: "ok" | "info" | "warn"; text: string }> = {
  matched: { tone: "ok", text: "Matched" },
  suggested: { tone: "info", text: "Suggested" },
  review: { tone: "warn", text: "Needs you" },
};

function Fields({ plans, title }: { plans: ConnectPlan[]; title: string }) {
  return (
    <section aria-labelledby="cx-fields">
      <h2 id="cx-fields" className="cx-h2">
        Check how fields match
      </h2>
      <p className="muted">
        For each flow, the fields Turgon fills in and where each value comes from. “Needs you” fields wait for a data steward in Mappings before the flow can run.
      </p>
      {plans.map((p) => {
        const review = p.fields.filter((f) => f.status === "review").length;
        return (
          <div key={p.recipe} className="card list-card cx-plan">
            <div className="card-head cx-plan-head">
              <div>
                <span className="title">{flowTitle({ name: p.recipe, description: p.description })}</span>
                <span className="muted small cx-block">
                  {p.fields.length} fields · {p.writes.map((w) => `${w.operation.replace(/-/g, " ")} in ${w.target}`).join(", ")}
                </span>
              </div>
              {p.deployable ? <Pill tone="ok">{review ? `Ready · ${review} to review` : "Ready"}</Pill> : <Pill tone="bad">Blocked</Pill>}
            </div>
            <div className="table-wrap">
              <table>
                <thead>
                  <tr>
                    <th>Field written</th>
                    <th>Comes from</th>
                    <th>Status</th>
                  </tr>
                </thead>
                <tbody>
                  {p.fields.map((f) => (
                    <tr key={f.mapping + f.target}>
                      <td>{f.target}</td>
                      <td>
                        <code className="cx-expr">{f.expression.replaceAll(slugOf(title), title)}</code>
                        {f.rationale && <span className="muted small cx-block">{f.rationale}</span>}
                      </td>
                      <td>
                        <Pill tone={statusPill[f.status]!.tone}>{statusPill[f.status]!.text}</Pill>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
            {p.findings.length > 0 && (
              <ul className="findings cx-findings">
                {p.findings.map((f, i) => (
                  <li key={i} className={`sev-${f.severity}`}>
                    {f.message}
                  </li>
                ))}
              </ul>
            )}
            <p className="muted small cx-writes">
              {p.writes.every((w) => w.approval === "required")
                ? "Each write waits for a person in Approvals."
                : "Writes follow your approval policy."}
            </p>
          </div>
        );
      })}
    </section>
  );
}

function Done({ done, title, restart }: { done: ConnectTurnedOn; title: string; restart: () => void }) {
  const zipUrl = useObjectURL(
    () => (done.zip ? new Blob([Uint8Array.from(atob(done.zip), (c) => c.charCodeAt(0))], { type: "application/zip" }) : null),
    [done.zip],
  );
  return (
    <section className="card cx-done" aria-labelledby="cx-done">
      <span className="cx-done-mark" aria-hidden="true">
        ✓
      </span>
      <h2 id="cx-done">{done.zip ? `${title} is ready to add` : `${title} is on its way`}</h2>
      {done.url ? (
        <p className="muted">
          The change is waiting for your team’s review. It goes live once it is merged and deployed; its first writes then wait in Approvals.
        </p>
      ) : done.zip ? (
        <p className="muted">Give these {done.files} files to your team: they add them to the catalog, and it goes live with the next deployment.</p>
      ) : (
        <p className="muted">
          The change would be proposed on the branch <code>{done.branch}</code>. It goes live once it is merged and deployed.
        </p>
      )}
      <div className="actions cx-center">
        {done.url && (
          <a className="btn btn-ok" href={done.url} target="_blank" rel="noreferrer">
            See the change
          </a>
        )}
        {zipUrl && (
          <a className="btn btn-ok" href={zipUrl} download={`${done.connection}.zip`}>
            Download the files
          </a>
        )}
        <Link to="/approvals" className="btn">
          Go to Approvals
        </Link>
        <button className="btn" onClick={restart}>
          Connect another system
        </button>
      </div>
    </section>
  );
}
