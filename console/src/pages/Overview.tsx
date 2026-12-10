import { useState } from "react";
import { alertsFor, firing } from "../alerts";
import { api } from "../api";
import { Empty, ErrorBanner, Link, Pill } from "../components";
import { ago, firstName, greeting, humanize, within } from "../format";
import { usePoll } from "../hooks";
import { health, type Health } from "../recipes";
import type { Alert, Flow, RunSummary, User } from "../types";

const DAY = 24 * 60 * 60 * 1000;

// Overview is the console's home: what needs a person now, then how every
// recipe stands.
export function Overview({ user }: { user: User }) {
  const map = usePoll(api.integrations, 30000);
  const runs = usePoll(api.runs);
  const alerts = usePoll(api.alerts, 30000);
  const steward = usePoll(api.steward);
  const [filter, setFilter] = useState<"all" | Health>("all");

  const all = runs.data ?? [];
  const active = alerts.data?.alerts ?? [];
  const flows = (map.data?.flows ?? []).filter((f) => f.deployable);
  const waiting = all.filter((r) => r.pending);
  const failed = all.filter((r) => r.status === "failed");
  const hot = firing(active);
  const unlinked = steward.data ?? [];

  const rows = flows
    .map((f) => {
      const mine = all.filter((r) => r.workflow === f.name);
      return { flow: f, runs: mine, alerts: alertsFor(f, active), health: health(mine, alertsFor(f, active)) };
    })
    .sort((a, b) => rank(a.health) - rank(b.health) || b.runs.length - a.runs.length || a.flow.name.localeCompare(b.flow.name));
  const shown = rows.filter((r) => filter === "all" || r.health === filter);
  const count = (h: Health) => rows.filter((r) => r.health === h).length;

  const next: Next[] = [
    ...waiting.map((r): Next => ({
      key: "a" + r.id,
      tone: "info",
      icon: "✓",
      title: (
        <>
          Approve <span className="mono">{r.pending!.request.operation}</span> on <span className="mono">{r.pending!.request.target}</span>
        </>
      ),
      sub: `${humanize(r.workflow)} · waiting ${ago(r.pending!.since)}`,
      action: { to: `/approvals?run=${encodeURIComponent(r.id)}`, label: "Review" },
    })),
    ...hot.map((a, i): Next => ({
      key: "l" + a.name + i,
      tone: "bad",
      icon: "!",
      title: a.summary ?? a.name,
      sub: `${a.workflow ? humanize(a.workflow) : (a.target ?? a.endpoint ?? "Turgon")} · firing since ${ago(a.activeAt)}`,
      action: a.workflow ? { to: `/recipes/${encodeURIComponent(a.workflow)}`, label: "Open" } : a.runbookUrl ? { href: a.runbookUrl, label: "Runbook" } : undefined,
    })),
    ...failed.map((r): Next => ({
      key: "f" + r.id,
      tone: "bad",
      icon: "×",
      title: <>Run failed: {humanize(r.workflow)}</>,
      sub: `${r.id} · started ${ago(r.started)}`,
      action: { to: `/runs/${r.id}`, label: "Open" },
    })),
    ...(unlinked.length > 0
      ? [
          {
            key: "steward",
            tone: "warn" as const,
            icon: "⇄",
            title: `${unlinked.length} record${unlinked.length > 1 ? "s" : ""} to link to a master record`,
            sub: "Their runs wait until a data steward matches them",
            action: { to: "/steward", label: "Link" },
          },
        ]
      : []),
  ];
  const needs = waiting.length + hot.length + failed.length + (unlinked.length > 0 ? 1 : 0);
  const name = firstName(user.id);

  return (
    <section className="overview">
      <header className="hello">
        <h1>
          {greeting(new Date())}
          {name ? `, ${name}` : ""}.
        </h1>
        <p className="muted">
          {map.data
            ? needs === 0
              ? `All ${flows.length} recipes are running smoothly. Nothing needs you right now.`
              : `${needs} thing${needs > 1 ? "s" : ""} need${needs > 1 ? "" : "s"} you. ${count("healthy")} of ${flows.length} recipes are running smoothly.`
            : "Loading…"}
        </p>
      </header>
      <ErrorBanner error={map.error ?? map.data?.error ?? runs.error ?? null} />

      <div className="stats">
        <Stat value={waiting.length} label="Waiting for approval" tone="info" to="/approvals" />
        <Stat value={failed.length} label="Failed runs" tone="bad" to="/runs" />
        <Stat value={alerts.data?.configured ? hot.length : null} label="Alerts firing" tone="bad" to="/integrations" />
        <Stat value={steward.data ? unlinked.length : null} label="Records to link" tone="warn" to="/steward" />
      </div>
      {alerts.data?.error && <p className="muted small">Alerts could not be read from Prometheus: {alerts.data.error}</p>}

      <h2>Up next</h2>
      {runs.data && next.length === 0 ? (
        <Empty>You're all caught up.</Empty>
      ) : (
        <ul className="next card">
          {next.slice(0, 8).map((n) => (
            <li key={n.key}>
              <span className={`next-icon tone-${n.tone}`} aria-hidden>
                {n.icon}
              </span>
              <span className="next-text">
                <span className="next-title">{n.title}</span>
                <span className="muted small">{n.sub}</span>
              </span>
              {n.action &&
                ("to" in n.action ? (
                  <Link to={n.action.to} className="btn btn-soft">
                    {n.action.label}
                  </Link>
                ) : (
                  <a href={n.action.href} className="btn btn-soft" target="_blank" rel="noreferrer noopener">
                    {n.action.label}
                  </a>
                ))}
            </li>
          ))}
          {next.length > 8 && <li className="muted small next-more">and {next.length - 8} more</li>}
        </ul>
      )}

      <div className="section-head">
        <h2>Recipes</h2>
        <div className="segmented" role="tablist" aria-label="Show recipes">
          {(
            [
              ["all", `All ${rows.length}`],
              ["attention", `Needs attention ${count("attention")}`],
              ["healthy", `Healthy ${count("healthy")}`],
              ["idle", `Not run yet ${count("idle")}`],
            ] as const
          ).map(([k, label]) => (
            <button key={k} role="tab" aria-selected={filter === k} className={filter === k ? "on" : ""} onClick={() => setFilter(k)}>
              {label}
            </button>
          ))}
        </div>
      </div>
      {map.data && rows.length === 0 && <Empty>No recipes. Start the console with --catalog pointing at the catalog your specs are compiled from.</Empty>}
      {shown.length > 0 && (
        <div className="card list-card">
          <table className="recipes">
            <thead>
              <tr>
                <th>Recipe</th>
                <th className="hide-sm">Connects</th>
                <th className="num hide-sm">Runs today</th>
                <th>Status</th>
              </tr>
            </thead>
            <tbody>
              {shown.map((r) => (
                <RecipeRow key={r.flow.name} flow={r.flow} runs={r.runs} alerts={r.alerts} health={r.health} />
              ))}
            </tbody>
          </table>
        </div>
      )}
      {map.data && rows.length > 0 && shown.length === 0 && <Empty>No recipe here.</Empty>}
    </section>
  );
}

function rank(h: Health) {
  return h === "attention" ? 0 : h === "healthy" ? 1 : 2;
}

interface Next {
  key: string;
  tone: "info" | "bad" | "warn";
  icon: string;
  title: React.ReactNode;
  sub: string;
  action?: { to: string; label: string } | { href: string; label: string };
}

function Stat({ value, label, tone, to }: { value: number | null; label: string; tone: "info" | "bad" | "warn"; to: string }) {
  return (
    <Link to={to} className="stat card">
      <span className={`stat-value${value ? ` tone-${tone}` : ""}`}>{value ?? "–"}</span>
      <span className="stat-label">{label}</span>
    </Link>
  );
}

function RecipeRow({ flow, runs, alerts, health }: { flow: Flow; runs: RunSummary[]; alerts: Alert[]; health: Health }) {
  const today = runs.filter((r) => within(r.started, DAY)).length;
  const waiting = runs.filter((r) => r.pending).length;
  const failed = runs.filter((r) => r.status === "failed").length;
  const hot = firing(alerts).length;
  const to = `/recipes/${encodeURIComponent(flow.name)}`;
  const targets = flow.targets.filter((t) => t !== flow.trigger.system);
  return (
    <tr>
      <td>
        <Link to={to} className="recipe-name">
          {humanize(flow.name)}
        </Link>
        <span className="mono muted small recipe-id">{flow.name}</span>
      </td>
      <td className="hide-sm small">
        <span className="mono">{flow.trigger.system}</span> → <span className="mono">{targets.join(", ") || flow.trigger.system}</span>
      </td>
      <td className="num hide-sm">{today}</td>
      <td>
        {health === "idle" && <Pill tone="neutral">Not run yet</Pill>}
        {health === "healthy" && <Pill tone="ok">Healthy</Pill>}
        {health === "attention" && (
          <span className="pills">
            {hot > 0 && <Pill tone="bad">{hot} alert{hot > 1 ? "s" : ""}</Pill>}
            {failed > 0 && <Pill tone="bad">{failed} failed</Pill>}
            {waiting > 0 && <Pill tone="info">{waiting} to approve</Pill>}
          </span>
        )}
      </td>
    </tr>
  );
}
