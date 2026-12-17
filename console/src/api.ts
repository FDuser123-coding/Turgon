import { createDemoApi } from "./demo";
import type { CheckResult, ConnectPlan, ConnectRequest, ConnectSystems, ConnectTurnedOn, OnboardingDraft, OnboardingTemplate, LegacyAnalyzeRequest, LegacyDrafts, LegacyModule, Alerts, AuditLog, CatalogReport, HeldRequest, LinkResult, MetaDetail, MetaOverview, RunDetail, RunSummary, Undo, UndoneRun, StewardItem, Sweep, User, Integrations, LegacyInfo, LegacyTranslateRequest, AgentList, AgentCheck } from "./types";

export class ApiError extends Error {
  constructor(
    public status: number,
    message: string,
  ) {
    super(message);
  }
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const res = await fetch(path, { credentials: "same-origin", ...init });
  const text = await res.text();
  let body: unknown = null;
  try {
    body = text ? JSON.parse(text) : null;
  } catch {
    body = null;
  }
  if (!res.ok) {
    const msg = (body as { error?: string } | null)?.error ?? `${res.status} ${res.statusText}`;
    // The session ended: sign in again and come back to this page.
    const login = (body as { login?: string } | null)?.login;
    if (res.status === 401 && login?.startsWith("/auth/login")) {
      window.location.assign(`/auth/login?next=${encodeURIComponent(window.location.pathname + window.location.search)}`);
    }
    throw new ApiError(res.status, msg);
  }
  return body as T;
}

const liveApi = {
  me: () => request<User>("/api/me"),
  runs: () => request<RunSummary[]>("/api/runs"),
  undos: () => request<UndoneRun[]>("/api/undos"),
  run: (id: string) => request<RunDetail>(`/api/runs/${id.split("/").map(encodeURIComponent).join("/")}`),
  audit: () => request<AuditLog[]>("/api/audit"),
  catalog: () => request<CatalogReport>("/api/catalog"),
  integrations: () => request<Integrations>("/api/integrations"),
  meta: () => request<MetaOverview>("/api/meta"),
  metaDetail: (endpoint: string, from?: string | null, to?: string | null) => {
    const q = new URLSearchParams();
    if (from) q.set("from", from);
    if (to) q.set("to", to);
    const qs = q.toString();
    return request<MetaDetail>(`/api/meta/${encodeURIComponent(endpoint)}${qs ? `?${qs}` : ""}`);
  },
  decide: (d: { runId: string; step: string; digest: string; decision: "approve" | "reject"; note?: string }) =>
    request<{ status: string }>("/api/decisions", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(d),
    }),
  retryUndo: (r: { id: string; key: string; note: string }) =>
    request<Undo>("/api/undos/retry", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(r),
    }),
  fixUndo: (r: { id: string; key: string; note: string }) =>
    request<Undo>("/api/undos/fixed", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(r),
    }),
  retry: (r: { id: string; note: string }) =>
    request<{ retried: string }>("/api/runs/retry", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(r),
    }),
  review: (r: { mapping: string; target: string; expression: string; decision: "approved" | "rejected"; note?: string }) =>
    request<{ decision: string; reviewer: string }>("/api/reviews", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(r),
    }),
  ledger: () => request<HeldRequest[]>("/api/ledger"),
  sweeps: () => request<Sweep[]>("/api/sweeps"),
  alerts: () => request<Alerts>("/api/alerts"),
  silence: (s: { labels: Record<string, string>; for: string; note: string }) =>
    request<{ silenceID: string; until: string }>("/api/alerts/silence", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(s),
    }),
  release: (r: { key: string; holder: string; note: string }) =>
    request<{ waiters: number; woken: number }>("/api/ledger/release", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(r),
    }),
  steward: () => request<StewardItem[]>("/api/steward"),
  connectSystems: () => request<ConnectSystems>("/api/connect/systems"),
  connectCheck: (r: ConnectRequest) =>
    request<{ connection: string; ok: boolean; results: CheckResult[] }>("/api/connect/check", {
      method: "POST",
      body: JSON.stringify(r),
    }),
  connectSecret: (r: ConnectRequest) =>
    request<{ connection: string; ref: string }>("/api/connect/secret", { method: "POST", body: JSON.stringify(r) }),
  connectPlan: (r: ConnectRequest) =>
    request<{ connection: string; secretRef: string; plans: ConnectPlan[] }>("/api/connect/plan", {
      method: "POST",
      body: JSON.stringify(r),
    }),
  connectTurnOn: (r: ConnectRequest) =>
    request<ConnectTurnedOn>("/api/connect/turn-on", { method: "POST", body: JSON.stringify(r) }),
  onboardingTemplates: () => request<{ templates: OnboardingTemplate[]; checks: boolean; catalogRepo?: string }>("/api/onboarding/templates"),
  onboardingPropose: (r: { yaml: string; template: string; recipe: string; note?: string }) =>
    request<{ url: string; branch: string }>("/api/onboarding/propose", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(r),
    }),
  onboardingCheck: (r: { yaml: string; secret: string }) =>
    request<{ results: CheckResult[] }>("/api/onboarding/check", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(r),
    }),
  onboardingDraft: (r: { yaml: string; template: string; recipe: string }) =>
    request<OnboardingDraft>("/api/onboarding/draft", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(r),
    }),
  legacyInfo: () => request<LegacyInfo>("/api/legacy"),
  legacyAnalyze: (r: LegacyAnalyzeRequest) =>
    request<LegacyDrafts>("/api/legacy/analyze", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(r),
    }),
  legacyTranslate: (r: LegacyTranslateRequest) =>
    request<LegacyModule>("/api/legacy/translate", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(r),
    }),
  agents: () => request<AgentList>("/api/legacy/agents"),
  checkAgent: (agent: string) =>
    request<AgentCheck>("/api/legacy/agents/check", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ agent }),
    }),
  setAgentState: (r: { agent: string; enabled: boolean; reason: string }) =>
    request<AgentList>("/api/legacy/agents/state", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(r),
    }),
  legacyMapping: (r: { yaml: string; signature?: string; decisions: Record<string, "approved" | "rejected">; note?: string }) =>
    request<{ name: string; yaml: string }>("/api/legacy/mapping", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(r),
    }),
  link: (l: { entity: string; system: string; ref: string; master: string; note?: string }) =>
    request<LinkResult>("/api/steward/links", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(l),
    }),
};

// The demo build (Vercel) uses sample data: the real API runs inside the
// customer's environment and is never exposed publicly.
export const demo = __TURGON_DEMO__;
export const api: typeof liveApi = demo ? createDemoApi() : liveApi;
