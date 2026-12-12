import { useEffect, useState } from "react";
import { api, demo } from "./api";
import { ErrorBanner, Link } from "./components";
import { usePath, usePoll } from "./hooks";
import { Approvals } from "./pages/Approvals";
import { Audit } from "./pages/Audit";
import { Catalog } from "./pages/Catalog";
import { firstName } from "./format";
import { Connect } from "./pages/Connect";
import { ConnectFlow } from "./pages/ConnectFlow";
import { Integrations } from "./pages/Integrations";
import { Legacy } from "./pages/Legacy";
import { Agents } from "./pages/Agents";
import { Overview } from "./pages/Overview";
import { Recipe } from "./pages/Recipe";
import { Metadata, MetadataDetail } from "./pages/Metadata";
import { RunDetail, Runs } from "./pages/Runs";
import { Steward } from "./pages/Steward";
import type { User } from "./types";

export function App() {
  const path = usePath();
  const [user, setUser] = useState<User | null>(null);
  const [error, setError] = useState<string | null>(null);
  const runs = usePoll(api.runs);
  const waiting = (runs.data ?? []).filter((r) => r.pending).length;
  const steward = usePoll(api.steward);
  const unlinked = (steward.data ?? []).length;

  useEffect(() => {
    api.me().then(setUser, (e: Error) => setError(e.message));
  }, []);

  useEffect(() => {
    document.title = waiting > 0 ? `(${waiting}) Turgon console` : "Turgon console";
  }, [waiting]);

  let page;
  if (!user) page = <ErrorBanner error={error} />;
  else if (path === "/") page = <Overview user={user} />;
  else if (path === "/integrations") page = <Integrations />;
  else if (path.startsWith("/recipes/")) page = <Recipe name={decodeURIComponent(path.slice("/recipes/".length))} />;
  else if (path === "/approvals") page = <Approvals user={user} />;
  else if (path === "/steward") page = <Steward user={user} />;
  else if (path === "/runs") page = <Runs />;
  else if (path.startsWith("/runs/")) page = <RunDetail id={decodeURIComponent(path.slice("/runs/".length))} user={user} />;
  else if (path === "/audit") page = <Audit />;
  else if (path === "/catalog") page = <Catalog user={user} />;
  else if (path === "/legacy") page = <Legacy user={user} />;
  else if (path === "/agents") page = <Agents user={user} />;
  else if (path === "/connect") page = <ConnectFlow user={user} />;
  else if (path === "/connect/yaml") page = <Connect user={user} />;
  else if (path === "/metadata") page = <Metadata />;
  else if (path.startsWith("/metadata/")) page = <MetadataDetail endpoint={decodeURIComponent(path.slice("/metadata/".length))} />;
  else page = <p>Not found.</p>;

  const item = (to: string, label: string, icon: string, badge?: number) => {
    const active = to === "/" ? path === "/" || path.startsWith("/recipes/") : path.startsWith(to);
    return (
      <Link to={to} className={active ? "nav-item active" : "nav-item"}>
        <span className="nav-icon" aria-hidden>
          {icon}
        </span>
        <span className="nav-label">{label}</span>
        {badge ? <span className="badge">{badge}</span> : null}
      </Link>
    );
  };

  return (
    <div className="shell">
      <aside className="side">
        <div className="brand">
          <span className="brand-mark" aria-hidden />
          Turgon
        </div>
        <nav aria-label="Console">
          <div className="nav-group">Operate</div>
          {item("/", "Overview", "◎")}
          {item("/approvals", "Approvals", "✓", waiting)}
          {item("/runs", "Runs", "▸")}
          {item("/steward", "Data steward", "⇄", unlinked)}
          <div className="nav-group">Build</div>
          {item("/integrations", "Recipes and systems", "⌘")}
          {item("/connect", "Connect a system", "+")}
          {item("/catalog", "Mappings", "≡")}
          {item("/legacy", "Legacy code", "⌗")}
          <div className="nav-group">Govern</div>
          {item("/audit", "Audit log", "◷")}
          {item("/metadata", "Metadata and drift", "◇")}
          {item("/agents", "AI agents", "✦")}
        </nav>
        <div className="side-foot">
          {user && (
            <span className="who" title={user.roles.join(", ")}>
              <span className="avatar" aria-hidden>
                {(firstName(user.id) ?? user.id).charAt(0).toUpperCase()}
              </span>
              <span className="who-id">{user.id}</span>
            </span>
          )}
          {user?.logout &&
            (user.logout.startsWith("/auth/") ? (
              // The console's own sign-out revokes the session: a POST, so a
              // link on another site cannot sign people out.
              <form method="post" action={user.logout} className="signout-form">
                <button type="submit" className="muted small signout">
                  Sign out
                </button>
              </form>
            ) : (
              <a className="muted small signout" href={user.logout}>
                Sign out
              </a>
            ))}
        </div>
      </aside>
      <div className="content">
        {demo && (
          <div className="demo-banner" role="note">
            Demo with sample data: no systems are connected, and decisions stay in this browser tab.
          </div>
        )}
        <main>{page}</main>
      </div>
    </div>
  );
}
