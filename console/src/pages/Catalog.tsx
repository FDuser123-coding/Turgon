import { useState } from "react";
import { api } from "../api";
import { Empty, ErrorBanner, Pill } from "../components";
import { humanize } from "../format";
import { usePoll } from "../hooks";
import type { Report, ReviewItem, User } from "../types";

export function Catalog({ user }: { user: User }) {
  const { data, error, refresh } = usePoll(api.catalog, 30000);
  const canReview = user.roles.includes("steward");
  const reviews = (data?.reports ?? []).flatMap(collectReviews);
  return (
    <section>
      <header className="page-head">
        <h1>Mappings and verification</h1>
        <p className="muted">
          What the verifier says about each recipe and stack: its one-click level (L0 certified to L3 engineered),
          whether it can deploy, and mapped fields waiting for a person. A data steward approves or rejects each
          field; the decision holds for that expression only and is recorded in the audit log under their name.
        </p>
      </header>
      <ErrorBanner error={error ?? data?.error ?? null} />
      <h2>Mapping review queue</h2>
      {reviews.length === 0 ? (
        <Empty>No mapped fields are waiting for review.</Empty>
      ) : (
        <div className="card">
          <ul className="fields">
            {reviews.map((r) => (
              <li key={r.mapping + r.target}>
                <div className="field-main">
                  <span className="mono">{r.target}</span>
                  <span className="muted">←</span>
                  <code>{r.expression}</code>
                  <Pill tone={r.confidence >= 0.95 ? "ok" : r.confidence >= 0.8 ? "warn" : "bad"}>{(r.confidence * 100).toFixed(0)}%</Pill>
                  <Pill tone="neutral">origin {r.origin}</Pill>
                </div>
                <div className="muted small">
                  in <span className="mono">{r.mapping}</span>
                  {r.rationale ? ` · ${r.rationale}` : ""}
                </div>
                {canReview ? <ReviewForm item={r} onDone={refresh} /> : <span className="muted small">A data steward reviews it.</span>}
              </li>
            ))}
          </ul>
        </div>
      )}
      <h2>Recipes and stacks</h2>
      {data?.reports.length === 0 && <Empty>No catalog configured. Start the console with --catalog.</Empty>}
      {(data?.reports ?? []).filter(noisy).map((r) => (
        <ReportCard key={r.subject} report={r} />
      ))}
      {(data?.reports ?? []).some((r) => !noisy(r)) && (
        <div className="card list-card">
          <table>
            <thead>
              <tr>
                <th>Verified with nothing to report</th>
                <th>Level</th>
                <th>Status</th>
              </tr>
            </thead>
            <tbody>
              {(data?.reports ?? [])
                .filter((r) => !noisy(r))
                .map((r) => (
                  <tr key={r.subject}>
                    <td>
                      <span className="recipe-name">{title(r.subject)}</span>
                      <span className="mono muted small recipe-id">{r.subject}</span>
                    </td>
                    <td>
                      <Level level={r.level} />
                    </td>
                    <td>
                      <Pill tone="ok">deployable</Pill>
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

function ReviewForm({ item, onDone }: { item: ReviewItem; onDone: () => void }) {
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  async function decide(decision: "approved" | "rejected") {
    setBusy(true);
    setError(null);
    try {
      await api.review({ mapping: item.mapping, target: item.target, expression: item.expression, decision, note: note.trim() || undefined });
      onDone();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
    setBusy(false);
  }

  return (
    <div className="review">
      <input aria-label={`Note on ${item.target}`} placeholder="Note (needed to reject)" value={note}
        onChange={(e) => setNote(e.target.value)} maxLength={1000} />
      <button className="btn btn-ok" type="button" disabled={busy} onClick={() => void decide("approved")}>
        Approve
      </button>
      <button className="btn btn-bad" type="button" disabled={busy || note.trim() === ""} onClick={() => void decide("rejected")}
        title={note.trim() === "" ? "Say why, so the mapping's author can fix it" : undefined}>
        Reject
      </button>
      <ErrorBanner error={error} />
    </div>
  );
}

// noisy is a report a person should read: blocked, with findings, or a stack.
function noisy(r: Report): boolean {
  return !r.deployable || (r.findings ?? []).some((f) => f.severity !== "info") || (r.children ?? []).length > 0;
}

// title reads "Recipe/shop-orders-to-erp@1.0.0" as "Shop orders to ERP".
function title(subject: string): string {
  return humanize(subject.replace(/^[A-Za-z]+\//, "").replace(/@.*$/, ""));
}

function Level({ level }: { level: string }) {
  const what: Record<string, string> = { L0: "certified", L1: "configured", L2: "extended", L3: "engineered" };
  return (
    <Pill tone={level === "L0" ? "ok" : level === "L3" ? "bad" : "info"}>
      {level}
      {what[level] ? ` ${what[level]}` : ""}
    </Pill>
  );
}

function collectReviews(r: Report): NonNullable<Report["reviewQueue"]> {
  return [...(r.reviewQueue ?? []), ...(r.children ?? []).flatMap(collectReviews)];
}

function ReportCard({ report, nested }: { report: Report; nested?: boolean }) {
  const findings = (report.findings ?? []).filter((f) => f.severity !== "info");
  return (
    <article className={nested ? "nested" : "card"}>
      <div className="card-head">
        <div>
          <div className="title">{title(report.subject)}</div>
          <div className="mono muted small">{report.subject}</div>
        </div>
        <div className="pills">
          <Level level={report.level} />
          <Pill tone={report.deployable ? "ok" : "bad"}>{report.deployable ? "deployable" : "blocked"}</Pill>
        </div>
      </div>
      {findings.length > 0 && (
        <ul className="findings">
          {findings.map((f, i) => (
            <li key={i} className={`sev-${f.severity}`}>
              <span className="mono small">
                {f.severity} · {f.stage}
                {f.path ? ` · ${f.path}` : ""}
              </span>
              <div>{f.message}</div>
            </li>
          ))}
        </ul>
      )}
      {report.children?.map((c) => <ReportCard key={c.subject} report={c} nested />)}
    </article>
  );
}
