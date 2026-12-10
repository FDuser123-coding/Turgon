import { api } from "../api";
import { Empty, ErrorBanner, Pill } from "../components";
import { display, humanize } from "../format";
import { usePoll } from "../hooks";

export function Audit() {
  const { data, error } = usePoll(api.audit, 10000);
  return (
    <section>
      <header className="page-head">
        <h1>Audit log</h1>
        <p className="muted">
          Every write, approval and policy decision, in hash-chained logs. The chain is verified each time this page
          loads; any edited or deleted entry breaks it.
        </p>
      </header>
      <ErrorBanner error={error} />
      {data && data.length === 0 && <Empty>No audit logs configured. Start the console with --audit-log.</Empty>}
      {data?.map((log) => (
        <article key={log.file} className="card">
          <div className="card-head">
            <div className="title mono">{log.file}</div>
            {log.ok ? (
              <Pill tone="ok">chain verified · {log.count} entries</Pill>
            ) : (
              <Pill tone="bad">chain broken</Pill>
            )}
          </div>
          {log.error && <div className="banner banner-bad">{log.error}</div>}
          <ol className="timeline">
            {log.entries.map((e) => (
              <li key={e.seq}>
                <span className="tl-when muted small nowrap" title={e.time}>
                  {when(e.time)}
                </span>
                <span className="tl-what">
                  <span>
                    <strong>{who(e.actor)}</strong> <span className="tl-action">{e.action.replace(/[._]/g, " ")}</span>
                  </span>
                  <span className="mono muted small tl-detail" title={display(e.data)}>
                    {summary(e.data)}
                  </span>
                </span>
                <span className="mono muted small tl-seq">#{e.seq}</span>
              </li>
            ))}
          </ol>
        </article>
      ))}
    </section>
  );
}

// who names an actor: a recipe by its title, a person by their ID.
function who(actor: string): string {
  return actor.startsWith("turgon/recipe/") ? humanize(actor.slice("turgon/recipe/".length)) : actor;
}

function when(iso: string): string {
  const d = new Date(iso);
  const today = new Date().toDateString() === d.toDateString();
  return today ? d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" }) : d.toLocaleString([], { dateStyle: "medium", timeStyle: "short" });
}

function summary(d: Record<string, unknown> | undefined): string {
  if (!d) return "";
  const parts = [d.target && d.operation ? `${d.operation} on ${d.target}` : "", d.status ? `${d.status}` : "", d.key ? `key ${d.key}` : ""];
  const decision = d.decision as { allow?: boolean; requireApproval?: boolean } | undefined;
  if (decision) parts.push(`allow=${decision.allow} approval=${decision.requireApproval}`);
  if (d.note) parts.push(`“${String(d.note)}”`);
  if (d.error) parts.push(String(d.error));
  const s = parts.filter(Boolean).join(" · ");
  return s || display(d);
}
