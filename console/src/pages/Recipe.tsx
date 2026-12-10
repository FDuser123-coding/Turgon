import { alertsFor, firing } from "../alerts";
import { api } from "../api";
import { Empty, ErrorBanner, Link, Pill, Status } from "../components";
import { ago, humanize, within } from "../format";
import { usePoll } from "../hooks";
import { health, plain } from "../recipes";
import { AlertList, Pipeline } from "./Integrations";

const DAY = 24 * 60 * 60 * 1000;

// Recipe is one recipe: its alerts first, how it did today, what it does
// in plain words, and its latest runs.
export function Recipe({ name }: { name: string }) {
  const map = usePoll(api.integrations, 30000);
  const runs = usePoll(api.runs);
  const alerts = usePoll(api.alerts, 30000);
  const flow = map.data?.flows.find((f) => f.name === name);
  if (map.data && !flow) {
    return (
      <section>
        <p>
          <Link to="/">← Overview</Link>
        </p>
        <Empty>No recipe {name} in the catalog.</Empty>
      </section>
    );
  }
  const mine = (runs.data ?? []).filter((r) => r.workflow === name).sort((a, b) => b.started.localeCompare(a.started));
  const mineAlerts = flow ? alertsFor(flow, alerts.data?.alerts ?? []) : [];
  const today = mine.filter((r) => within(r.started, DAY));
  const done = today.filter((r) => r.status === "completed").length;
  const h = health(mine, mineAlerts);
  const src = map.data?.systems.find((s) => s.name === flow?.trigger.system);

  return (
    <section className="recipe">
      <p className="crumb">
        <Link to="/">Overview</Link> <span className="muted">/</span> <span className="muted">Recipe</span>
      </p>
      <header className="page-head recipe-head">
        <div>
          <h1>{humanize(name)}</h1>
          <p className="mono muted small">
            {name}
            {flow?.version ? `@${flow.version}` : ""}
          </p>
          {flow?.description && <p className="lede">{flow.description}</p>}
        </div>
        <span>
          {h === "attention" && <Pill tone="bad">Needs attention</Pill>}
          {h === "healthy" && <Pill tone="ok">Healthy</Pill>}
          {h === "idle" && <Pill tone="neutral">Not run yet</Pill>}
        </span>
      </header>
      <ErrorBanner error={map.error ?? runs.error ?? null} />

      {mineAlerts.length > 0 && (
        <div className={`callout ${firing(mineAlerts).length > 0 ? "callout-bad" : ""}`}>
          <strong>
            {firing(mineAlerts).length > 0
              ? `${firing(mineAlerts).length} alert${firing(mineAlerts).length > 1 ? "s" : ""} firing`
              : "Alerts pending or silenced"}
          </strong>
          <AlertList alerts={mineAlerts} canSilence={alerts.data?.canSilence ?? false} />
        </div>
      )}

      <div className="stats">
        <div className="stat card">
          <span className="stat-value">{today.length}</span>
          <span className="stat-label">Runs in the last 24 hours</span>
        </div>
        <div className="stat card">
          <span className={`stat-value${done ? " tone-ok" : ""}`}>{done}</span>
          <span className="stat-label">Completed</span>
        </div>
        <Link to="/approvals" className="stat card">
          <span className={`stat-value${mine.some((r) => r.pending) ? " tone-info" : ""}`}>{mine.filter((r) => r.pending).length}</span>
          <span className="stat-label">Waiting for approval</span>
        </Link>
        <Link to={`/runs?flow=${encodeURIComponent(name)}`} className="stat card">
          <span className={`stat-value${mine.some((r) => r.status === "failed") ? " tone-bad" : ""}`}>
            {mine.filter((r) => r.status === "failed").length}
          </span>
          <span className="stat-label">Failed runs</span>
        </Link>
      </div>

      {flow && (
        <>
          <h2>How it works</h2>
          <ol className="howto card">
            {plain(flow).map((s, i) => (
              <li key={i}>
                <span className="howto-n">{i + 1}</span>
                <span>{s}</span>
              </li>
            ))}
          </ol>
          <details className="card details-card">
            <summary>Steps in detail</summary>
            <Pipeline flow={flow} product={src?.product} />
          </details>
        </>
      )}

      <div className="section-head">
        <h2>Recent runs</h2>
        {mine.length > 0 && (
          <Link to={`/runs?flow=${encodeURIComponent(name)}`} className="small">
            All {mine.length} runs
          </Link>
        )}
      </div>
      {runs.data && mine.length === 0 ? (
        <Empty>No runs yet: the recipe runs when its event arrives.</Empty>
      ) : (
        <div className="card list-card">
          <table>
            <thead>
              <tr>
                <th>Run</th>
                <th>Status</th>
                <th className="hide-sm">Started</th>
              </tr>
            </thead>
            <tbody>
              {mine.slice(0, 10).map((r) => (
                <tr key={r.id + r.runId}>
                  <td>
                    <Link to={`/runs/${r.id}`} className="mono">
                      {r.id.slice(r.id.indexOf("/") + 1)}
                    </Link>
                  </td>
                  <td>
                    <Status status={r.status} /> {r.pending && <Pill tone="info">to approve</Pill>}
                    {r.skipped && <Pill tone="neutral">skipped</Pill>}
                  </td>
                  <td className="hide-sm muted small" title={r.started}>
                    {ago(r.started)}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </section>
  );
}

