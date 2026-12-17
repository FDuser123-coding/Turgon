// Mirrors the JSON of pkg/console, pkg/engine and pkg/verifier.

export interface User {
  id: string;
  roles: string[];
  // Where to sign out, when the console signs people in itself (OIDC).
  logout?: string;
}

export interface Subject {
  id: string;
  roles: string[] | null;
  agent?: boolean;
  onBehalfOf?: string;
}

export interface WriteRequest {
  target: string;
  operation: string;
  tool?: string;
  risk: "read" | "low" | "high";
  subject: Subject;
  idempotencyKey: string;
  payload: unknown;
  entity?: string;
  amount?: number;
  simulate?: boolean;
  compensation?: string;
  reason?: string;
}

export interface PendingApproval {
  step: string;
  digest: string;
  request: WriteRequest;
  preview?: unknown;
  reasons?: string[];
  since: string;
  // Runs for later changes of the same record that wait on this decision.
  waiting?: string[];
}

// An open request for approval in the ledger. Orphaned: the run holding it
// ended without closing it, so the runs waiting on it wait for it to expire
// unless an operator releases it.
export interface HeldRequest {
  key: string;
  holder: string;
  until: string;
  waiters?: string[];
  holderStatus: string;
  orphaned: boolean;
}

// How a sweep stands (console.Sweep): it looks up now and then the records
// Turgon linked, and starts the deletion event for those gone two rounds
// running.
export interface Sweep {
  sweep: string;
  workflow: string;
  endpoint: string;
  event: string;
  due: string;
  inRound: boolean;
  lastRound?: string;
  error?: string;
  pending: number;
  started: number;
  /** Gone another way than the event reports (an order posted as an
   * invoice): handled, with no run. */
  skipped: number;
  /** What the sweep's passes did, by UTC day, oldest first, over the last
   * 14 days; days without a pass are left out. */
  history: SweepDay[];
}

export interface SweepDay {
  day: string;
  passes: number;
  asked: number;
  /** Found gone for the first time (pending until the next round). */
  found: number;
  started: number;
  skipped: number;
  /** Passes that failed. */
  errors: number;
}

export interface RunSummary {
  id: string;
  runId: string;
  workflow: string;
  status: string;
  started: string;
  closed?: string;
  pending?: PendingApproval;
  /** Why a completed run wrote nothing: its record has no cross-reference
   * (a resolve step with ifUnknown: skip, as for an order made by hand). */
  skipped?: string;
}

export interface WriteRecord {
  step: string;
  endpoint: string;
  operation: string;
  status: string;
  result?: unknown;
}

export interface RunDetail extends RunSummary {
  specDigest?: string;
  event?: { id: string; position: number; name: string; payload: unknown };
  request?: WriteRequest;
  result?: { writes: WriteRecord[] | null; skipped?: string };
  failure?: string;
  failureType?: string;
  /** Fields a refused write's system said were missing. */
  missingFields?: string[];
  /** Writes the run undid, or tried to, after a step failed. */
  undos?: Undo[];
}

/** A write a failed run undid (its compensation). */
export interface Undo {
  target: string;
  operation: string;
  compensation: string;
  key?: string;
  /**
   * undone; skipped (the record was there before); failed (the write stands);
   * running; retrying (an operator asked to undo it again); fixed (an
   * operator fixed it by hand).
   */
  status: "undone" | "skipped" | "failed" | "running" | "retrying" | "fixed";
  error?: string;
  at: string;
  /** Undone again from the console; status is how that went. */
  retried?: boolean;
  fixedBy?: string;
  note?: string;
}

export interface UndoneRun extends RunSummary {
  failure?: string;
  failureType?: string;
  undos: Undo[];
}

export interface AuditEntry {
  seq: number;
  time: string;
  actor: string;
  action: string;
  data?: Record<string, unknown>;
  prev: string;
  hash: string;
}

export interface AuditLog {
  file: string;
  ok: boolean;
  error?: string;
  count: number;
  head?: string;
  entries: AuditEntry[];
}

export interface Finding {
  stage: string;
  severity: "error" | "review" | "warning" | "info";
  path?: string;
  message: string;
}

export interface ReviewItem {
  mapping: string;
  target: string;
  expression: string;
  origin: string;
  confidence: number;
  rationale?: string;
}

export interface Report {
  subject: string;
  level: string;
  deployable: boolean;
  findings?: Finding[];
  reviewQueue?: ReviewItem[];
  children?: Report[];
}

export interface CatalogReport {
  error?: string;
  reports: Report[];
}

export interface Link {
  entity: string;
  system: string;
  ref: string;
}

export interface Suggestion {
  master: string;
  score: number;
  reasons: string[];
}

export interface UnresolvedRun {
  id: string;
  workflow: string;
  started: string;
  failed: string;
  link: Link & { attributes?: Record<string, string>; suggestions?: Suggestion[] };
  event?: { id: string; position: number; name: string; payload: unknown };
}

export interface StewardItem extends Link {
  attributes?: Record<string, string>;
  suggestions?: Suggestion[];
  since: string;
  runs: UnresolvedRun[];
}

export interface LinkResult {
  retried: string[];
  failed?: Record<string, string>;
}

// Turgon's alerts pending or firing in Prometheus (/api/alerts).
export interface Alerts {
  configured: boolean;
  error?: string;
  alerts: Alert[];
  canSilence?: boolean;
}

// An Alertmanager silence that mutes an alert.
export interface Silence {
  id: string;
  until: string;
  by: string;
  comment: string;
}

export interface Alert {
  name: string;
  state: "pending" | "firing";
  severity?: string;
  workflow?: string;
  target?: string;
  endpoint?: string;
  summary?: string;
  description?: string;
  runbookUrl?: string;
  activeAt: string;
  labels: Record<string, string>;
  silenced?: Silence;
}

// The map of connected systems and the flows between them (/api/integrations).
export interface Integrations {
  error?: string;
  systems: IntegrationSystem[];
  flows: Flow[];
}

export interface IntegrationSystem {
  name: string;
  description?: string;
  connector: string;
  product?: string;
  role: "source" | "target" | "both" | "unused";
  events: { name: string; entity?: string; delivery: string }[];
  operations: string[];
  flows: string[];
}

export interface Flow {
  name: string;
  version: string;
  description?: string;
  level?: string;
  deployable: boolean;
  trigger: { system: string; event: string; delivery: string };
  steps: FlowStep[];
  targets: string[];
  slo?: string;
  problem?: string;
}

export interface FlowStep {
  kind: "map" | "resolve" | "write";
  mapping?: string;
  from?: string;
  to?: string;
  fields?: number;
  entity?: string;
  strategy?: string;
  system?: string;
  operation?: string;
  risk?: string;
  approval?: string;
  simulation?: string;
  compensation?: string;
  plugins?: string[];
}

// The metadata graph: what each system holds, as `turgon discover` found it.
export interface MetaSnapshot {
  id: number;
  endpoint: string;
  connector: string;
  digest: string;
  discoveredAt: string;
  checkedAt: string;
  objects: number;
}

export interface MetaSystem {
  endpoint: string;
  connector: string;
  version?: string;
  latest: MetaSnapshot;
  snapshots: number;
  fields: number;
  changes: number;
  breaking: number;
  missing: number;
}

export interface MetaOverview {
  error?: string;
  systems: MetaSystem[];
}

export interface MetaChange {
  kind: string;
  object: string;
  field?: string;
  old?: string;
  new?: string;
  breaking: boolean;
  usedBy?: string[];
}

export interface MetaMissing {
  object: string;
  field?: string;
  usedBy: string[];
  /** Not in the sampled records: a sample may have left it out. */
  sampled?: boolean;
}

export interface MetaField {
  name: string;
  type: string;
  label?: string;
  length?: number;
  required?: boolean;
  /** How a sampled field is known to be required: the write the system refused without it. */
  requiredBy?: string;
  key?: boolean;
  readOnly?: boolean;
  usedBy?: string[];
}

export interface MetaObject {
  name: string;
  kind: string;
  label?: string;
  fields: MetaField[];
  links?: { name: string; to: string; toField?: string }[];
  usedBy?: string[];
  sampled?: boolean;
}

export interface MetaDetail {
  error?: string;
  endpoint: string;
  connector: string;
  version?: string;
  snapshots: MetaSnapshot[];
  to: MetaSnapshot;
  from?: MetaSnapshot;
  changes: MetaChange[];
  missing: MetaMissing[];
  objects: MetaObject[];
  events?: Record<string, string>;
}

// Legacy code (/api/legacy): drafts from uploaded COBOL, copybooks, SQL and RPG.
export interface LegacyField {
  name: string;
  picture: string;
  usage?: string;
  occurs?: number;
}

export interface LegacyProgram {
  name: string;
  file: string;
  language: string;
  online: boolean;
  cics: boolean;
  direction: string;
  interface?: string;
  fields?: LegacyField[];
  statusField?: string;
  messageField?: string;
  keyField?: string;
  idField?: string;
  tables?: string[];
  notes?: string[];
}

export interface LegacyTable {
  name: string;
  file: string;
  columns: string[];
  key?: string[];
}

export interface LegacyMappingField {
  target: string;
  expression: string;
  origin: string;
  confidence: number;
  rationale?: string;
}

export interface LegacyDrafts {
  findings: { programs: LegacyProgram[]; tables: LegacyTable[]; unsupported?: string[] };
  connection?: string;
  mappings: { name: string; yaml: string; fields: LegacyMappingField[]; signature?: string }[];
  report: string;
  error?: string;
  ai: boolean;
  // agent is the AI agent that proposed the mappings.
  agent?: string;
}

// LegacyAgent is an AI agent the console may send sources to.
export interface LegacyAgent {
  name: string;
  provider: string;
  model: string;
  host: string;
  // private: the model runs inside the customer's network.
  private: boolean;
}

// AgentStep is one part of an agent test; took is in nanoseconds (Go's Duration).
export interface AgentStep {
  ok: boolean;
  took: number;
  error?: string;
  detail?: string;
}

export interface AgentCheck {
  agent: string;
  at: string;
  suggest: AgentStep;
  translate: AgentStep;
}

// AgentView is an agent on the AI agents page.
export interface AgentView extends LegacyAgent {
  credentials: string;
  unavailable?: string;
  enabled: boolean;
  changedBy?: string;
  changedAt?: string;
  reason?: string;
  lastCheck?: AgentCheck;
  usable: boolean;
}

export interface AgentList {
  agents: AgentView[];
  canChange: boolean;
}

export interface LegacyInfo {
  aiAvailable: boolean;
  agents: LegacyAgent[];
}

export interface LegacyAnalyzeRequest {
  system: string;
  transport: "mq" | "dtaq";
  encoding: string;
  ai: boolean;
  agent?: string;
  files: { name: string; content: string }[];
}

export interface LegacyTranslateRequest {
  program: string;
  ai: boolean;
  agent?: string;
  files: { name: string; content: string }[];
  copybook?: string;
}

export interface LegacyModule {
  name: string;
  translated: boolean;
  agent?: string;
  files: Record<string, string>;
  review: string;
  zip: string;
}

// Onboarding ("Connect a system", /api/onboarding).
export interface OnboardingTemplate {
  name: string;
  connector: string;
  system?: string;
  description?: string;
  entities?: string[];
  events?: string[];
  operations?: string[];
  secretRef?: string;
  yaml: string;
  recipes?: string[];
  checkable: boolean;
}

export interface CheckResult {
  name: string;
  ok: boolean;
  detail?: string;
  fix?: string;
}

export interface OnboardingDraft {
  recipe: string;
  mappings: Record<string, string>;
  report: Report;
}

// Connect a system without YAML (/api/connect/*).
export interface ConnectField {
  key: string;
  label: string;
  hint?: string;
  example?: string;
  hidden?: boolean;
}

export interface ConnectRecipe {
  name: string;
  description?: string;
  trigger: string;
  writes?: string[];
  others?: string[];
}

export interface ConnectSystem {
  template: string;
  title: string;
  group: "erp" | "crm" | "hr" | "data" | "legacy" | "store" | "other";
  description?: string;
  help?: string;
  grants?: string[];
  fields: ConnectField[];
  secret: ConnectField[];
  checkable: boolean;
  recipes: ConnectRecipe[];
}

export interface ConnectSystems {
  systems: ConnectSystem[];
  checks: boolean;
  storeSecrets: boolean;
  catalogRepo: boolean;
}

export interface ConnectRequest {
  template: string;
  title: string;
  values?: Record<string, string>;
  secret?: Record<string, string>;
  recipes?: string[];
  approve?: boolean;
  note?: string;
}

export interface ConnectMatch {
  mapping: string;
  target: string;
  expression: string;
  status: "matched" | "suggested" | "review";
  rationale?: string;
}

export interface ConnectPlan {
  recipe: string;
  from: string;
  description?: string;
  deployable: boolean;
  level: string;
  fields: ConnectMatch[];
  findings: { severity: string; message: string }[];
  writes: { target: string; operation: string; approval: string }[];
}

export interface ConnectTurnedOn {
  connection: string;
  url?: string;
  branch?: string;
  zip?: string;
  files: number;
}
