import { Fragment, useCallback, useState } from "react";
import { api } from "../api";
import { Empty, ErrorBanner, Json, Link, Pill, Status } from "../components";
import { ago, display, duration, humanize, until } from "../format";
import { refreshAll, usePoll, useSearch } from "../hooks";
import { SweepChart, SweepLegend } from "../SweepChart";
import type { Undo, User } from "../types";

// Runs in these states can be started again (console.Retryable).
export const retryable = (status: string) => ["failed", "timed_out", "terminated", "canceled"].includes(status);

export function Runs() {
  const { data: all, error } = usePoll(api.runs);
  const flow = useSearch("flow");
  const onlySkipped = useSearch("skipped") === "1";
  const inFlow = flow && all ? all.filter((r) => r.workflow === flow) : all;
  const skippedCount = (inFlow ?? []).filter((r) => r.skipped).length;
  const [show, setShow] = useState<"all" | "attention" | "running" | "completed">("all");
  const needs = (r: { status: string; pending?: unknown }) => !!r.pending || retryable(r.status);
  const counted = onlySkipped && inFlow ? inFlow.filter((r) => r.skipped) : inFlow;
  const data = counted?.filter((r) =>
    show === "all" ? true : show === "attention" ? needs(r) : show === "running" ? r.status === "running" && !r.pending : r.status === "completed",
  );
  const count = (k: typeof show) =>
    (counted ?? []).filter((r) => (k === "all" ? true : k === "attention" ? needs(r) : k === "running" ? r.status === "running" && !r.pending : r.status === "completed")).length;
  const here = flow ? `/runs?flow=${encodeURIComponent(flow)}` : "/runs";
  return (
    <section>
      <header className="page-head">
        <h1>Runs</h1>
        <p className="muted">One run per source event or agent write. A failed recipe run can be retried.</p>
        {flow && (
          <p className="small">
            <Link to={`/recipes/${encodeURIComponent(flow)}`}>{humanize(flow)}</Link> only · <Link to="/runs">all runs</Link>
          </p>
        )}
        {skippedCount > 0 && (
          <p className="small">
            {skippedCount} of the last {inFlow?.length} run(s) were skipped: their record has no cross-reference, as for
            an order made in the ERP by hand.{" "}
            {onlySkipped ? (
              <Link to={here}>Show all</Link>
            ) : (
              <Link to={`${here}${flow ? "&" : "?"}skipped=1`}>Show only those</Link>
            )}
          </p>
        )}
      </header>
      <ErrorBanner error={error} />
      {counted && counted.length > 0 && (
        <div className="section-head">
          <span />
          <div className="segmented" role="tablist" aria-label="Show runs">
            {(
              [
                ["all", "All"],
                ["attention", "Needs attention"],
                ["running", "Running"],
                ["completed", "Completed"],
              ] as const
            ).map(([k, label]) => (
              <button key={k} role="tab" aria-selected={show === k} className={show === k ? "on" : ""} onClick={() => setShow(k)}>
                {label} {count(k)}
              </button>
            ))}
          </div>
        </div>
      )}
      {counted && counted.length === 0 && <Empty>No runs yet. Runs start when a source emits an event.</Empty>}
      {counted && counted.length > 0 && data?.length === 0 && <Empty>No run here.</Empty>}
      {data && data.length > 0 && (
        <div className="card list-card">
          <table>
            <thead>
              <tr>
                <th>Run</th>
                <th>Status</th>
                <th className="nowrap">Started</th>
                <th className="hide-sm nowrap">Took</th>
              </tr>
            </thead>
            <tbody>
              {data.map((r) => (
                <tr key={r.id + r.runId}>
                  <td>
                    <Link to={`/runs/${r.id}`} className="recipe-name">
                      {humanize(r.workflow)}
                    </Link>
                    <span className="mono muted small recipe-id">{r.id.startsWith(r.workflow + "/") ? r.id.slice(r.workflow.length + 1) : r.id}</span>
                    {r.skipped && <div className="muted small">{r.skipped}</div>}
                  </td>
                  <td>
                    <span className="pills">
                      {r.pending ? <Pill tone="info">to approve</Pill> : <Status status={r.status} />}
                      {r.skipped && <Pill tone="neutral">skipped</Pill>}
                    </span>
                  </td>
                  <td className="nowrap muted" title={r.started}>
                    {ago(r.started)}
                  </td>
                  <td className="hide-sm nowrap muted">{duration(r.started, r.closed)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      <Undone flow={flow} />
      <Sweeps />
    </section>
  );
}

const undoTone = { undone: "ok", skipped: "neutral", failed: "bad", running: "info", retrying: "info", fixed: "ok" } as const;
const undoWord = {
  undone: "undone",
  skipped: "left as it was",
  failed: "not undone",
  running: "undoing",
  retrying: "undoing again",
  fixed: "fixed by hand",
} as const;

// What a failed run undid: a saga takes back its earlier writes when a
// later step fails. A write it could not undo stands: a person must act.
function UndoTable({ id, undos, user, onDone }: { id: string; undos: Undo[]; user: User; onDone: () => void }) {
  return (
    <>
      <h2>Undone writes</h2>
      <p className="muted small">A later step failed, so the run took back the writes it had made.</p>
      <div className="table-wrap">
        <table className="list">
          <thead>
            <tr>
              <th>Write</th>
              <th>Undo</th>
              <th>Status</th>
            </tr>
          </thead>
          <tbody>
            {undos.map((u, i) => (
              <tr key={i}>
                <td className="mono">
                  {u.operation} on {u.target}
                  {u.key && <div className="muted small">{u.key}</div>}
                </td>
                <td className="mono">{u.compensation}</td>
                <td>
                  <Pill tone={undoTone[u.status]}>{undoWord[u.status]}</Pill>
                  {u.retried && u.status === "undone" && <span className="muted small"> again, from the console</span>}
                  {u.status === "skipped" && <div className="muted small">The record was there before the run; nothing of the run's to undo.</div>}
                  {u.status === "fixed" && (
                    <div className="muted small">
                      {u.fixedBy}: {u.note}
                    </div>
                  )}
                  {u.error && u.status !== "undone" && u.status !== "fixed" && <div className="small undo-error">{u.error}</div>}
                  {u.status === "failed" && u.key && <UndoActions id={id} undoKey={u.key} user={user} onDone={onDone} />}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </>
  );
}

// Runs that undid writes, newest first: why, and what happened to each.
function Undone({ flow }: { flow: string | null }) {
  const { data, error } = usePoll(api.undos);
  const list = flow && data ? data.filter((r) => r.workflow === flow) : data;
  if (!error && (!list || list.length === 0)) return null;
  const failed = (list ?? []).filter((r) => r.undos.some((u) => u.status === "failed")).length;
  return (
    <>
      <div className="section-head">
        <h2>Undone runs</h2>
        {failed > 0 && <Pill tone="bad">{failed} with a write not undone</Pill>}
      </div>
      <p className="muted small">
        Runs that took back their writes because a later step failed. A write that could not be undone still stands in its
        system: open the run to undo it again, or fix it there and mark it fixed.
      </p>
      <ErrorBanner error={error} />
      {list && list.length > 0 && (
        <div className="card list-card">
          <table>
            <thead>
              <tr>
                <th>Run</th>
                <th>Why</th>
                <th>Undone</th>
                <th className="hide-sm nowrap">When</th>
              </tr>
            </thead>
            <tbody>
              {list.map((r) => (
                <tr key={r.id + r.runId}>
                  <td>
                    <Link to={`/runs/${r.id}`} className="recipe-name">
                      {humanize(r.workflow)}
                    </Link>
                    <span className="mono muted small recipe-id">{r.id.startsWith(r.workflow + "/") ? r.id.slice(r.workflow.length + 1) : r.id}</span>
                  </td>
                  <td className="small undo-why" title={r.failure}>
                    {r.failure ?? r.failureType ?? "a step failed"}
                  </td>
                  <td>
                    <span className="pills">
                      {r.undos.map((u, i) => (
                        <Pill key={i} tone={undoTone[u.status]}>
                          {u.compensation}: {undoWord[u.status]}
                        </Pill>
                      ))}
                    </span>
                  </td>
                  <td className="hide-sm nowrap muted" title={r.closed ?? r.started}>
                    {ago(r.closed ?? r.started)}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}

// Sweeps look up now and then the records Turgon linked, for deletions the
// source cannot always report; a record gone two rounds running starts the
// deletion recipe.
function Sweeps() {
  const { data, error } = usePoll(api.sweeps);
  if (!error && (!data || data.length === 0)) return null;
  return (
    <>
      <h2>Sweeps</h2>
      <p className="muted">
        Each looks up the records Turgon linked, for deletions its source cannot always report. A record found gone is
        pending; if the next round still finds it gone, and its own event has not started a run meanwhile, the sweep
        starts the deletion recipe for it.
      </p>
      <ErrorBanner error={error} />
      {data && data.length > 0 && <SweepLegend />}
      {data && data.length > 0 && (
        <div className="table-wrap">
          <table className="list">
            <thead>
              <tr>
                <th>Workflow</th>
                <th>Found gone</th>
                <th className="hide-sm">Last round</th>
                <th>Next</th>
              </tr>
            </thead>
            <tbody>
              {data.map((s) => (
                <Fragment key={s.sweep}>
                  <tr className="no-rule">
                    <td>
                      <Link to={`/runs?flow=${encodeURIComponent(s.workflow)}`} className="mono">
                        {s.workflow}
                      </Link>
                      <div className="muted small">
                        {s.endpoint} · {s.event}
                      </div>
                      {s.error && <div className="small text-bad">{s.error}</div>}
                    </td>
                    <td>
                      {s.started} started
                      {s.skipped > 0 && (
                        <span className="muted" title="Gone another way than the event reports (an order posted as an invoice): no run">
                          {" "}
                          · {s.skipped} skipped
                        </span>
                      )}
                      {s.pending > 0 && (
                        <>
                          {" "}
                          <Pill tone="info">{s.pending} pending</Pill>
                        </>
                      )}
                    </td>
                    <td className="hide-sm" title={s.lastRound}>
                      {s.lastRound ? ago(s.lastRound) : "—"}
                    </td>
                    <td title={s.due}>
                      {s.error ? <Pill tone="warn">retry {until(s.due)}</Pill> : s.inRound ? "in a round" : until(s.due)}
                    </td>
                  </tr>
                  <tr>
                    <td colSpan={4}>
                      <SweepChart history={s.history ?? []} />
                    </td>
                  </tr>
                </Fragment>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}

export function RunDetail({ id, user }: { id: string; user: User }) {
  const load = useCallback(() => api.run(id), [id]);
  const { data: run, error, refresh } = usePoll(load);
  return (
    <section>
      <header className="page-head">
        <p className="crumb">
          <Link to="/runs">Runs</Link> <span className="muted">/</span> <span className="muted">Run</span>
        </p>
        {run ? (
          <>
            <h1>
              <Link to={`/recipes/${encodeURIComponent(run.workflow)}`} className="plain">
                {humanize(run.workflow)}
              </Link>
            </h1>
            <p className="mono muted small">{id}</p>
          </>
        ) : (
          <h1 className="mono">{id}</h1>
        )}
      </header>
      <ErrorBanner error={error} />
      {run && (
        <>
          <dl className="facts">
            <dt>Status</dt>
            <dd>
              <Status status={run.status} /> {run.pending && <Link to={`/approvals?run=${encodeURIComponent(run.id)}`}>awaiting approval of {run.pending.step}</Link>}
              {run.skipped && <Pill tone="neutral">skipped</Pill>}
            </dd>
            <dt>Started</dt>
            <dd>
              {new Date(run.started).toLocaleString()} ({duration(run.started, run.closed)})
            </dd>
            <dt>Spec</dt>
            <dd className="mono small">{run.specDigest ?? "—"}</dd>
          </dl>
          {run.failure && (
            <div className="banner banner-bad">
              <strong>{run.failureType ?? "Failed"}</strong>: {run.failure}
              {run.failureType === "TurgonUnresolved" && (
                <p>
                  <Link to="/steward">Link the record in Data steward</Link>: the run starts again once it has a master record.
                </p>
              )}
              {run.missingFields?.length ? (
                <p>
                  The system requires {run.missingFields.join(", ")}, which the write did not send. Map{" "}
                  {run.missingFields.length > 1 ? "them" : "it"} in the recipe, then retry the run with the corrected spec.
                </p>
              ) : null}
            </div>
          )}
          {run.undos?.length ? <UndoTable id={id} undos={run.undos} user={user} onDone={refresh} /> : null}
          {retryable(run.status) && <Retry id={id} user={user} onDone={refresh} />}
          <h2>Writes</h2>
          {run.result?.writes?.length ? (
            <div className="table-wrap">
          <table className="list">
              <thead>
                <tr>
                  <th>Step</th>
                  <th>Write</th>
                  <th>Status</th>
                  <th>Result</th>
                </tr>
              </thead>
              <tbody>
                {run.result.writes.map((w) => (
                  <tr key={w.step}>
                    <td className="mono">{w.step}</td>
                    <td className="mono">
                      {w.operation} on {w.endpoint}
                    </td>
                    <td>
                      <Status status={w.status} />
                    </td>
                    <td className="mono small truncate" title={display(w.result)}>
                      {display(w.result)}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          ) : run.skipped ? (
            <p className="muted">
              No writes: the run was skipped ({run.skipped}). The record was not made through Turgon, so there is
              nothing of it to update.
            </p>
          ) : (
            <p className="muted">{run.status === "running" ? "Writes appear when the run completes." : "No writes were committed."}</p>
          )}
          {run.request ? (
            <>
              <h2>Agent request</h2>
              <p className="muted small">
                {run.request.subject.id}
                {run.request.subject.onBehalfOf ? ` on behalf of ${run.request.subject.onBehalfOf}` : ""} ·{" "}
                {run.request.tool} · {run.request.risk} risk
                {run.request.reason ? ` · ${run.request.reason}` : ""}
              </p>
              <Json value={run.request.payload} />
            </>
          ) : (
            <>
              <h2>Source event</h2>
              {run.event ? (
                <>
                  <p className="muted small">
                    {run.event.name} · id {run.event.id} · position {run.event.position}
                  </p>
                  <Json value={run.event.payload} />
                </>
              ) : (
                <p className="muted">Unavailable.</p>
              )}
            </>
          )}
        </>
      )}
    </section>
  );
}

// Retry starts a failed run again from its event. Writes that already
// happened are not repeated: the run reuses their idempotency keys.
// A write the run could not undo: an operator undoes it again (the cause is
// gone) or says how they fixed it by hand. Both are audited.
function UndoActions({ id, undoKey, user, onDone }: { id: string; undoKey: string; user: User; onDone: () => void }) {
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  if (!user.roles.includes("operator")) {
    return <p className="muted small">An operator can undo it again or mark it fixed.</p>;
  }
  async function act(kind: "retry" | "fix") {
    setBusy(true);
    setError(null);
    try {
      const r = { id, key: undoKey, note: note.trim() };
      const out = kind === "retry" ? await api.retryUndo(r) : await api.fixUndo(r);
      if (out.status === "failed") setError(out.error ?? "the undo failed again");
      else setNote("");
      onDone();
      refreshAll();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
    setBusy(false);
  }
  const empty = note.trim() === "";
  return (
    <div className="undo-actions">
      <ErrorBanner error={error} />
      <input
        aria-label="Why, or what you did"
        placeholder="Why undo again, or what you fixed by hand"
        value={note}
        onChange={(e) => setNote(e.target.value)}
        maxLength={500}
      />
      <span className="undo-buttons">
        <button className="btn btn-ok" type="button" disabled={busy || empty} onClick={() => void act("retry")}>
          Undo again
        </button>
        <button className="btn" type="button" disabled={busy || empty} onClick={() => void act("fix")}>
          Mark fixed
        </button>
      </span>
    </div>
  );
}

function Retry({ id, user, onDone }: { id: string; user: User; onDone: () => void }) {
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  if (!user.roles.includes("operator")) {
    return <p className="muted small">Operators can retry this run.</p>;
  }
  async function retry() {
    setBusy(true);
    setError(null);
    try {
      await api.retry({ id, note: note.trim() });
      setNote("");
      onDone();
      refreshAll();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
    setBusy(false);
  }
  return (
    <>
      <ErrorBanner error={error} />
      <form
        className="decide"
        onSubmit={(e) => {
          e.preventDefault();
          void retry();
        }}
      >
        <input
          aria-label="Why retry"
          placeholder="Why retry, e.g. the approver is back (recorded in the audit log)"
          value={note}
          onChange={(e) => setNote(e.target.value)}
          maxLength={500}
          required
        />
        <button className="btn btn-ok" type="submit" disabled={busy || note.trim() === ""}>
          Retry run
        </button>
      </form>
      <p className="muted small">
        The run starts again from its event. Writes it already made are not repeated.
      </p>
    </>
  );
}
