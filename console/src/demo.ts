import demoLegacy from "./demo-legacy.json";
import demoOnboarding from "./demo-onboarding.json";
import demoConnect from "./demo-connect.json";
import { slugOf } from "./connect";
import type { CheckResult, ConnectPlan, ConnectRequest, ConnectSystem, ConnectSystems, ConnectTurnedOn, OnboardingDraft, OnboardingTemplate } from "./types";
import type { AgentCheck, AgentList, AgentView, LegacyAgent, LegacyAnalyzeRequest, LegacyDrafts, LegacyModule, LegacyTranslateRequest } from "./types";

// The agents the demo console offers: Claude, a model in the customer's
// own network (Ollama), and Gemini.
const demoAgents: LegacyAgent[] = [
  { name: "claude", provider: "anthropic", model: "claude-opus-5-5", host: "api.anthropic.com", private: false },
  { name: "local-qwen", provider: "openai", model: "qwen2.5-coder:32b", host: "ollama.internal:11434", private: true },
  { name: "gemini", provider: "gemini", model: "gemini-2.5-pro", host: "generativelanguage.googleapis.com", private: false },
];

const demoCredentials: Record<string, string> = {
  claude: "$ANTHROPIC_API_KEY or ant auth login",
  "local-qwen": "none",
  gemini: "$GEMINI_API_KEY",
};
import demoIntegrations from "./demo-integrations.json";
import demoMeta from "./demo-meta.json";

// Sample data for the demo build (Vercel). It mirrors what the real API
// returns for the example recipes, and keeps decisions in memory only.
import type { Alerts, Integrations, MetaDetail, MetaOverview, AuditEntry, AuditLog, CatalogReport, HeldRequest, Link, LinkResult, PendingApproval, RunDetail, RunSummary, StewardItem, Sweep, SweepDay, Undo, User } from "./types";

// createDemoApi builds the sample state. Only the demo build calls it, so
// production bundles drop it entirely.
export function createDemoApi() {
  const now = Date.now();
  const at = (minutesAgo: number) => new Date(now - minutesAgo * 60_000).toISOString();

  // The AI agents page: the three agents, plus one whose AWS credentials are
  // missing; claude tested an hour ago.
  const sec = 1_000_000_000;
  const agents: AgentView[] = [
    ...demoAgents.map((a) => ({ ...a, credentials: demoCredentials[a.name]!, enabled: true, usable: true })),
    { name: "bedrock-llama", provider: "bedrock", model: "meta.llama3-3-70b-instruct-v1:0", host: "bedrock-runtime.eu-central-1.amazonaws.com", private: false,
      credentials: "the environment's AWS credentials", unavailable: "agent bedrock-llama: AWS credentials: no EC2 IMDS role found", enabled: true, usable: false },
  ];
  agents[0]!.lastCheck = { agent: "claude", at: at(62), suggest: { ok: true, took: 8.4 * sec, detail: "ORDCRT: create-order, 4 fields mapped" },
    translate: { ok: true, took: 21.7 * sec, detail: "legacy-pricecalc: 14 lines of Java, 3 test cases" } };
  const agentList = (): AgentList => ({ agents: structuredClone(agents), canChange: true });
  const demoAgent = (ai: boolean, name?: string): LegacyAgent | null => {
    if (!ai && !name) return null;
    const a = name ? agents.find((x) => x.name === name) : agents.find((x) => x.usable);
    if (!a) throw new Error(name ? `no AI agent ${name} on this console` : "no AI agent is enabled on this console");
    if (!a.usable) throw new Error(a.unavailable ? `AI agent ${a.name} cannot be used: ${a.unavailable}` : `AI agent ${a.name} is turned off: ${a.reason}`);
    return a;
  };

  const recipe = (name: string) => ({ id: `turgon/recipe/${name}`, roles: ["integration-operator"] });

  const erpOrder: PendingApproval = {
    step: "03-write",
    digest: "2c5dbdc3480711a3a9f0c1d2e3f40516273849a0b1c2d3e4f5061728394a5b6c",
    since: at(4),
    reasons: ["high-risk tool", "amount above approval threshold"],
    request: {
      target: "erp-db",
      operation: "create-sales-order",
      tool: "create_sales_order",
      risk: "high",
      subject: recipe("shop-orders-to-erp"),
      idempotencyKey: "SHOP-3002",
      entity: "SalesOrder",
      amount: 64000,
      simulate: true,
      compensation: "cancel-sales-order",
      payload: {
        externalId: "SHOP-3002", customerRef: "ada@example.com", customerId: "C-100", orderDate: "2026-09-24",
        netValue: 64000, currency: "EUR", lines: [{ material: "M-3", quantity: 40 }],
      },
    },
    preview: {
      mode: "rollback",
      row: {
        id: 8, external_id: "SHOP-3002", customer_id: "C-100", order_date: "2026-09-24", net_value: 64000.0,
        currency: "EUR", lines: [{ material: "M-3", quantity: 40 }], status: "open",
      },
    },
  };

  const sfLink: PendingApproval = {
    step: "05-write",
    digest: "9e1f7a3b5c7d9e1f2a4b6c8d0e2f4a6b8c0d2e4f6a8b0c2d4e6f8a0b2c4d6e8f",
    since: at(11),
    reasons: ["required by the recipe"],
    request: {
      target: "salesforce-prod",
      operation: "update-opportunity",
      tool: "update_opportunity",
      risk: "low",
      subject: recipe("salesforce-won-deals-to-erp"),
      idempotencyKey: "006000000000002AAA",
      entity: "Opportunity",
      simulate: true,
      compensation: "restore-opportunity",
      payload: { opportunityId: "006000000000002AAA", erpOrderNumber: "7" },
    },
    preview: {
      mode: "preview", sobject: "Opportunity", id: "006000000000002AAA",
      current: { ERP_Order_Number__c: null },
      proposed: { ERP_Order_Number__c: "7" },
    },
    // The deal was edited after this run started: that change's run waits
    // on this decision instead of asking a second time.
    waiting: ["salesforce-won-deals-to-erp/006000000000002AAA@1790261600000"],
  };

  const agentOrder: PendingApproval = {
    step: "agent-write",
    digest: "5b8e2d4f6a1c3e5b7d9f0a2c4e6b8d0f1a3c5e7b9d1f3a5c7e9b1d3f5a7c9e1b",
    since: at(2),
    reasons: ["high-risk tool"],
    request: {
      target: "erp-db",
      operation: "create-sales-order",
      tool: "create_sales_order",
      risk: "high",
      subject: { id: "claude", roles: ["integration-operator"], agent: true, onBehalfOf: "sam@example.com" },
      idempotencyKey: "agent:claude:quote-4471",
      entity: "SalesOrder",
      amount: 2350,
      simulate: true,
      reason: "Customer accepted quote 4471 by email",
      payload: {
        currency: "EUR", customerId: "C-100", externalId: "QUOTE-4471", lines: [{ material: "M-2", quantity: 10 }],
        netValue: 2350, orderDate: "2026-09-24",
      },
    },
    preview: {
      mode: "rollback",
      row: {
        id: 9, external_id: "QUOTE-4471", customer_id: "C-100", order_date: "2026-09-24", net_value: 2350.0,
        currency: "EUR", lines: [{ material: "M-2", quantity: 10 }], status: "open",
      },
    },
  };

  // An order entered in SAP, pushed through Event Mesh, on its way to
  // Dynamics 365: the approver sees the request Dataverse would get.
  const dvOrder: PendingApproval = {
    step: "04-write",
    digest: "c4a91e7b3d5f2a8c6e0b4d9f1a7c3e5b8d2f6a0c4e9b1d7f3a5c8e2b6d0f4a9c",
    since: at(3),
    reasons: ["high-risk tool"],
    request: {
      target: "dynamics-crm",
      operation: "create-sales-order",
      risk: "high",
      subject: { id: "turgon/recipe/s4-sales-orders-to-dynamics", roles: ["integration-operator"] },
      idempotencyKey: "s4-sales-order-5000124",
      entity: "SalesOrder",
      simulate: true,
      payload: {
        name: "SAP-5000124", description: "From SAP-5000124, EUR", accountBind: "/accounts(6a1c0e2f-8b3d-4f5a-9c7e-1d2b3a4c5e6f)",
        dynamicsLines: [{ isproductoverridden: true, productdescription: "Deal SAP-5000124", quantity: 1, priceperunit: 2350 }],
      },
    },
    preview: {
      mode: "preview", method: "PATCH", path: "/salesorders(turgon_externalref='s4-sales-order-5000124')",
      body: {
        name: "SAP-5000124", description: "From SAP-5000124, EUR", "customerid_account@odata.bind": "/accounts(6a1c0e2f-8b3d-4f5a-9c7e-1d2b3a4c5e6f)",
        order_details: [{ isproductoverridden: true, productdescription: "Deal SAP-5000124", quantity: 1, priceperunit: 2350 }],
      },
    },
  };
  const s4Event = (order: string, soldTo: string, net: string, material: string, qty: string) => ({
    id: `5f0c${order}-2b1e-4c3d-9a8f-7e6d5c4b3a21`, position: 0, name: "SalesOrder.Created",
    payload: {
      SalesOrder: order, SalesOrderType: "OR", SoldToParty: soldTo, TotalNetAmount: net, TransactionCurrency: "EUR",
      to_Item: [{ SalesOrderItem: "10", Material: material, RequestedQuantity: qty, NetAmount: net }],
      cloudEvent: { type: "sap.s4.beh.salesorder.v1.SalesOrder.Created.v1", source: "/default/sap.s4.beh/100" },
    },
  });

  // The record each unresolved run waits for. Like the real engine, the
  // failure message does not quote it: the link lives in the failure's
  // details, which payload encryption covers.
  const links = new Map<string, Link>();
  const unresolved = (id: string, minutesAgo: number, link: Link, payload: unknown): RunDetail => {
    links.set(id, link);
    return {
      id, runId: `u-${id}`, workflow: id.slice(0, id.lastIndexOf("/")), status: "failed", started: at(minutesAgo), closed: at(minutesAgo - 0.1),
      failureType: "TurgonUnresolved", failure: `a ${link.entity} from ${link.system} has no master record; it needs a data steward`,
      event: { id: id.slice(id.lastIndexOf("/") + 1), position: 1, name: link.system === "stripe-billing" ? "Invoice.Paid" : "Order.Created", payload },
    };
  };
  const grace = { entity: "Customer", system: "shopify-store", ref: "grace@lovelace-gmbh.example" };
  const cusNew = { entity: "Customer", system: "stripe-billing", ref: "cus_Q8newCustomer" };

  let runs: RunDetail[] = [
    unresolved("shopify-store-orders-to-erp/450789481", 7, grace, { id: 450789481, name: "#1012", email: "Grace@Lovelace-GmbH.example", subtotal_price: "129.00", currency: "EUR" }),
    unresolved("shopify-store-orders-to-erp/450789477", 19, grace, { id: 450789477, name: "#1008", email: "Grace@Lovelace-GmbH.example", subtotal_price: "54.50", currency: "EUR" }),
    unresolved("stripe-payments-to-erp/evt_0042", 33, cusNew, { id: "evt_0042", type: "invoice.paid", data: { object: { id: "in_0042", customer: "cus_Q8newCustomer", amount_paid: 49000, currency: "eur" } } }),

    { id: "create_sales_order/claude:quote-4471", runId: "r7", workflow: "create_sales_order", status: "running", started: at(2),
      pending: agentOrder, request: agentOrder.request },
    { id: "shop-orders-to-erp/6", runId: "r6", workflow: "shop-orders-to-erp", status: "running", started: at(4), pending: erpOrder,
      event: { id: "6", position: 6, name: "Order.Created", payload: { order_number: 3002, total: "64000.00", currency: "eur", customer: { email: "ada@example.com" } } } },
    { id: "salesforce-won-deals-to-erp/006000000000002AAA@1790261600000", runId: "r10", workflow: "salesforce-won-deals-to-erp", status: "running", started: at(1),
      event: { id: "006000000000002AAA@1790261600000", position: 1790261600000, name: "Opportunity.ClosedWon", payload: { Id: "006000000000002AAA", AccountId: "001000000000001AAA", Amount: 4350 } } },
    { id: "salesforce-won-deals-to-erp/006000000000002AAA@1790261000000", runId: "r5", workflow: "salesforce-won-deals-to-erp", status: "running", started: at(11), pending: sfLink,
      event: { id: "006000000000002AAA@1790261000000", position: 1790261000000, name: "Opportunity.ClosedWon", payload: { Id: "006000000000002AAA", AccountId: "001000000000001AAA", Amount: 4200 } } },
    { id: "s4-sales-orders-to-dynamics/5f0c5000124-2b1e-4c3d-9a8f-7e6d5c4b3a21", runId: "r9", workflow: "s4-sales-orders-to-dynamics", status: "running", started: at(3),
      pending: dvOrder, event: s4Event("5000124", "C-100", "2350.00", "M-2", "10") },
    { id: "s4-sales-orders-to-dynamics/5f0c5000118-2b1e-4c3d-9a8f-7e6d5c4b3a21", runId: "r8", workflow: "s4-sales-orders-to-dynamics", status: "completed", started: at(41), closed: at(40.7),
      result: { writes: [{ step: "04-write", endpoint: "dynamics-crm", operation: "create-sales-order", status: "committed", result: { id: "0d9f3b2a-6c1e-4f8d-a7b5-3e2c1d0f9a8b" } }] },
      event: s4Event("5000118", "C-100", "705.00", "M-2", "3") },
    { id: "shop-orders-to-erp/5", runId: "r4", workflow: "shop-orders-to-erp", status: "completed", started: at(26), closed: at(25.6),
      result: { writes: [{ step: "03-write", endpoint: "erp-db", operation: "create-sales-order", status: "committed", result: { id: 7, external_id: "SHOP-3001", net_value: 1480.0, status: "open" } }] },
      event: { id: "5", position: 5, name: "Order.Created", payload: { order_number: 3001, total: "1480.00", currency: "eur" } } },
    { id: "salesforce-won-deals-to-erp/006000000000001AAA@1790259000000", runId: "r3", workflow: "salesforce-won-deals-to-erp", status: "completed", started: at(58), closed: at(57.8),
      result: { writes: [
        { step: "03-write", endpoint: "erp-db", operation: "create-sales-order", status: "committed", result: { id: 6, external_id: "006000000000001AAA", net_value: 7800.0 } },
        { step: "05-write", endpoint: "salesforce-prod", operation: "update-opportunity", status: "committed", result: { sobject: "Opportunity", id: "006000000000001AAA", previous: { ERP_Order_Number__c: null }, applied: { ERP_Order_Number__c: "6" } } },
      ] },
      event: { id: "006000000000001AAA@1790259000000", position: 1790259000000, name: "Opportunity.ClosedWon", payload: { Id: "006000000000001AAA", Amount: 7800 } } },
    { id: "exact-online-deleted-orders-to-shopify-note/0d9c8b7a-1111-4e3a-8b2c-6f1e0d9c8b7a", runId: "r12", workflow: "exact-online-deleted-orders-to-shopify-note",
      status: "completed", started: at(17), closed: at(16.9), skipped: "02-resolve: a SalesOrder from exact-online without a cross-reference",
      result: { writes: [], skipped: "02-resolve: a SalesOrder from exact-online without a cross-reference" },
      event: { id: "0d9c8b7a-1111-4e3a-8b2c-6f1e0d9c8b7a", position: 1820, name: "SalesOrder.Deleted", payload: { EntityKey: "0d9c8b7a-1111-4e3a-8b2c-6f1e0d9c8b7a", EntityType: 32, DeletedDate: "/Date(1794322945192)/" } } },
    // Sagas that undid their first write because the write-back failed.
    { id: "salesforce-won-deals-to-m3/006000000000003AAA@1790262000000", runId: "r13", workflow: "salesforce-won-deals-to-m3", status: "failed",
      started: at(36), closed: at(35.8), failureType: "TurgonRejected",
      failure: "update-opportunity on salesforce-prod refused: salesforce 400 FIELD_CUSTOM_VALIDATION_EXCEPTION: Closed opportunities cannot be changed",
      undos: [{ target: "infor-m3", operation: "create-sales-order", compensation: "delete-sales-order", key: "006000000000003AAA", status: "undone", at: at(35.8) }],
      event: { id: "006000000000003AAA@1790262000000", position: 1790262000000, name: "Opportunity.ClosedWon", payload: { Id: "006000000000003AAA", AccountId: "001000000000001AAA", Amount: 2900 } } },
    { id: "salesforce-won-deals-to-erp/006000000000004AAA@1790262500000", runId: "r14", workflow: "salesforce-won-deals-to-erp", status: "failed",
      started: at(70), closed: at(69.5), failureType: "TurgonCompensationFailed",
      failure: "step failed and 1 compensation(s) failed: update-opportunity on salesforce-prod: salesforce 503 SERVER_UNAVAILABLE",
      undos: [{ target: "erp-db", operation: "create-sales-order", compensation: "cancel-sales-order", key: "006000000000004AAA", status: "failed",
        error: "order 9 is shipped and can no longer be cancelled", at: at(69.5) }],
      event: { id: "006000000000004AAA@1790262500000", position: 1790262500000, name: "Opportunity.ClosedWon", payload: { Id: "006000000000004AAA", AccountId: "001000000000001AAA", Amount: 5100 } } },
    { id: "shop-orders-to-erp/2", runId: "r2", workflow: "shop-orders-to-erp", status: "failed", started: at(95), closed: at(94.9),
      failure: "writeguard: simulation: write payload invalid: null value in column \"lines\" violates not-null constraint", failureType: "TurgonInvalid",
      result: undefined, event: { id: "2", position: 2, name: "Order.Created", payload: { order_number: 2002, total: "99000", items: [] } } },
  ];

  const entries: AuditEntry[] = [];
  function audit(actor: string, action: string, data: Record<string, unknown>, minutesAgo: number) {
    const seq = entries.length + 1;
    entries.push({ seq, time: at(minutesAgo), actor, action, data, prev: seq === 1 ? "0".repeat(64) : `demo${seq - 1}`, hash: `demo${seq}` });
  }
  audit("turgon/recipe/salesforce-won-deals-to-erp", "writeback.simulated", { target: "erp-db", operation: "create-sales-order" }, 58);
  audit("controller@example.com", "writeback.approval", { target: "erp-db", operation: "create-sales-order", status: "approved", note: "Matches PO 4471", key: "006000000000001AAA" }, 57.9);
  audit("turgon/recipe/salesforce-won-deals-to-erp", "writeback.committed", { target: "erp-db", operation: "create-sales-order", key: "006000000000001AAA" }, 57.9);
  audit("turgon/recipe/salesforce-won-deals-to-erp", "writeback.committed", { target: "salesforce-prod", operation: "update-opportunity", key: "006000000000001AAA" }, 57.8);
  audit("turgon/recipe/shop-orders-to-erp", "writeback.simulated", { target: "erp-db", operation: "create-sales-order" }, 26);
  audit("controller@example.com", "writeback.approval", { target: "erp-db", operation: "create-sales-order", status: "approved", key: "SHOP-3001" }, 25.7);
  audit("turgon/recipe/shop-orders-to-erp", "writeback.committed", { target: "erp-db", operation: "create-sales-order", key: "SHOP-3001" }, 25.6);

  // The metadata graph, captured from the console's API after `turgon
  // discover` ran twice against the demo databases, with a column renamed
  // and others changed in between. Its times are moved to the last hours.
  const meta = shiftTimes(demoMeta as unknown as { overview: MetaOverview; details: Record<string, MetaDetail> }, now);

  // The example catalog's map, generated by `turgon integrations --json`.
  const integrations = demoIntegrations as Integrations;

  const catalog: CatalogReport = {
    reports: [
      { subject: "Recipe/salesforce-won-deals-to-erp@1.0.0", level: "L1", deployable: true },
      { subject: "Recipe/salesforce-won-deals-to-sap-orders@1.0.0", level: "L0", deployable: true },
      { subject: "Recipe/shop-orders-to-erp@1.0.0", level: "L1", deployable: true },
      {
        subject: "Recipe/shopify-orders-to-sap@1.0.0", level: "L1", deployable: false,
        findings: [
          { stage: "resolve", severity: "error", message: "\"commerce\" is a stack slot, not a connector; verify this recipe within a StackBlueprint that fills the slot" },
        ],
        reviewQueue: [
          { mapping: "shopify-order-to-order@1.1.0", target: "incoterms", expression: "shipping_lines[0].code = 'pickup' ? 'EXW' : 'DAP'", origin: "ai", confidence: 0.81,
            rationale: "Pickup orders leave from our warehouse (EXW); everything else is delivered (DAP)." },
        ],
      },
      {
        subject: "StackBlueprint/eu-distributor-core", level: "L1", deployable: true,
        findings: [{ stage: "contract", severity: "warning", message: "recipe salesforce-won-deals-to-sap-orders names tool \"sap-ecc\" directly; naming slot \"erp\" would survive a swap" }],
        children: [
          { subject: "Plugin/sap-ecc@0.4.0", level: "L0", deployable: true },
          { subject: "Plugin/salesforce@3.1.0", level: "L0", deployable: true },
          { subject: "Plugin/credit-check@1.2.0", level: "L0", deployable: true },
        ],
      },
    ],
  };

  const user: User = { id: "you@example.com (demo)", roles: ["viewer", "approver", "steward", "operator"] };
  const undoAction = (q: { id: string; key: string; note: string }, action: "undo.retried" | "undo.fixed") => {
    const r = runs.find((x) => x.id === q.id);
    const u = r?.undos?.find((x) => x.key === q.key && x.status === "failed");
    if (!r || !u) return Promise.reject(new Error("no write with this key is waiting to be undone in this run"));
    audit(user.id, action, { runs: [r.id], key: q.key, target: u.target, operation: u.compensation, reason: q.note }, 0);
    const now = new Date().toISOString();
    const next: Undo =
      action === "undo.fixed"
        ? { ...u, status: "fixed", fixedBy: user.id, note: q.note, at: now }
        : { ...u, retried: true, at: now };
    runs = runs.map((x) => (x.id === r.id ? { ...x, undos: x.undos?.map((y) => (y === u ? next : y)) } : x));
    return delay(next);
  };
  // Approvals a person rejected, so a retry can ask again.
  const rejected = new Map<string, NonNullable<RunDetail["pending"]>>();
  const delay = <T,>(v: T) => new Promise<T>((r) => setTimeout(() => r(structuredClone(v)), 120));
  const summary = ({ id, runId, workflow, status, started, closed, pending, skipped }: RunDetail): RunSummary => ({ id, runId, workflow, status, started, closed, pending, skipped });

  const linkOf = (r: RunDetail): Link | null => (r.failureType === "TurgonUnresolved" ? links.get(r.id) ?? null : null);
  // What the matcher would suggest: the demo store's company domain is known.
  const suggestionsFor = (l: Link) =>
    l.ref.endsWith("@lovelace-gmbh.example") ? [{ master: "C-100", score: 0.877, reasons: ["same company email domain"] }] : [];

  function stewardItems(): StewardItem[] {
    const items = new Map<string, StewardItem>();
    for (const r of runs) {
      const link = linkOf(r);
      if (!link || r.status !== "failed") continue;
      const key = `${link.entity}/${link.system}/${link.ref}`;
      const it: StewardItem = items.get(key) ?? { ...link, suggestions: suggestionsFor(link), since: r.closed ?? r.started, runs: [] };
      it.runs.push({ id: r.id, workflow: r.workflow, started: r.started, failed: r.closed ?? r.started, link, event: r.event });
      if ((r.closed ?? r.started) < it.since) it.since = r.closed ?? r.started;
      items.set(key, it);
    }
    return [...items.values()].sort((a, b) => a.since.localeCompare(b.since));
  }

  // An order whose run an operator terminated in Temporal while it waited:
  // its request stays held, and a later change of the order waits on it.
  const ledger: HeldRequest[] = [
    {
      key: "erp-db/create-sales-order/SHOP-2998",
      holder: "shop-orders-to-erp/3",
      until: at(-60 * 70),
      waiters: ["shop-orders-to-erp/4"],
      holderStatus: "terminated",
      orphaned: true,
    },
  ];

  // A sweep's last 14 days: passes every `every` hours, asking about
  // `asked` records each; `marks` sets what some days found (days ago ->
  // found, started, skipped, failed passes).
  const history = (every: number, asked: number, marks: Record<number, [number, number, number, number]>): SweepDay[] =>
    Array.from({ length: 14 }, (_, i) => 13 - i).map((ago) => {
      const [found, started, skipped, errors] = marks[ago] ?? [0, 0, 0, 0];
      const passes = Math.round(24 / every);
      return { day: at(ago * 24 * 60).slice(0, 10), passes, asked: passes * asked, found, started, skipped, errors };
    });

  // The QuickBooks deletion recipe's sweep, two receipts started (one
  // whose deletion change data capture no longer showed) and one found
  // gone once; Exact Online's last pass failed and will be tried again.
  const sweeps: Sweep[] = [
    {
      sweep: "exact-online-deleted-orders-to-shopify-note@exact-online/SalesOrder.Deleted#sweep",
      workflow: "exact-online-deleted-orders-to-shopify-note",
      endpoint: "exact-online",
      event: "SalesOrder.Deleted",
      due: at(-7),
      inRound: true,
      lastRound: at(60 * 6),
      error: "GET /salesorder/SalesOrders: HTTP 429: Too many requests",
      pending: 0,
      started: 1,
      skipped: 0,
      history: history(6, 40, { 9: [1, 0, 0, 0], 8: [0, 1, 0, 0], 3: [0, 0, 0, 2], 0: [0, 0, 0, 1] }),
    },
    {
      sweep: "quickbooks-deleted-receipts-to-shopify-note@quickbooks/SalesReceipt.Deleted#sweep",
      workflow: "quickbooks-deleted-receipts-to-shopify-note",
      endpoint: "quickbooks",
      event: "SalesReceipt.Deleted",
      due: at(-60 * 4),
      inRound: false,
      lastRound: at(60 * 2),
      pending: 1,
      started: 2,
      skipped: 0,
      history: history(6, 120, { 12: [1, 0, 0, 0], 11: [0, 1, 0, 0], 5: [1, 0, 0, 0], 4: [0, 1, 0, 0], 0: [1, 0, 0, 0] }),
    },
    {
      sweep: "business-central-deleted-orders-to-shopify-note@business-central/SalesOrder.Deleted#sweep",
      workflow: "business-central-deleted-orders-to-shopify-note",
      endpoint: "business-central",
      event: "SalesOrder.Deleted",
      due: at(-60 * 5),
      inRound: false,
      lastRound: at(60),
      pending: 0,
      started: 1,
      skipped: 3,
      history: history(6, 20, { 10: [0, 0, 1, 0], 6: [1, 0, 2, 0], 5: [0, 1, 0, 0] }),
    },
  ];

  // Prometheus's alerts: Exact Online's sweep keeps failing, and the
  // breaker on SAP ECC opened after repeated write failures.
  const alerts: Alerts = {
    configured: true,
    canSilence: true,
    alerts: [
      {
        name: "TurgonCircuitOpen",
        state: "firing",
        severity: "critical",
        target: "ecc-prod",
        labels: { alertname: "TurgonCircuitOpen", severity: "critical", namespace: "turgon", target: "ecc-prod" },
        summary: "ecc-prod: writes are refused after repeated failures",
        runbookUrl: "https://github.com/FDuser123-coding/Turgon/blob/main/docs/runbooks/TurgonCircuitOpen.md",
        activeAt: at(12),
      },
      {
        name: "TurgonSweepFailing",
        state: "pending",
        severity: "warning",
        workflow: "exact-online-deleted-orders-to-shopify-note",
        labels: { alertname: "TurgonSweepFailing", severity: "warning", namespace: "turgon", workflow: "exact-online-deleted-orders-to-shopify-note" },
        summary: "exact-online-deleted-orders-to-shopify-note: its sweep has failed every pass for over 60 minutes",
        runbookUrl: "https://github.com/FDuser123-coding/Turgon/blob/main/docs/runbooks/TurgonSweepFailing.md",
        activeAt: at(4),
      },
    ],
  };

  // Connect a system: the systems and plans are what the real console
  // answers for the example catalog (TestConnectDemoData), drafted for a
  // system called "Zzdemo"; the name a person types takes its place.
  const connect = demoConnect as unknown as { systems: ConnectSystem[]; plans: Record<string, Record<string, ConnectPlan>> };
  const taken = new Set((demoOnboarding.templates as { name: string }[]).map((t) => t.name));
  const connected = new Set<string>();
  function demoBuild(r: ConnectRequest): { sys: ConnectSystem; name: string; ref: string } {
    const sys = connect.systems.find((x) => x.template === r.template);
    if (!sys) throw new Error(`"${r.template}" is not a system the console can connect`);
    const title = (r.title ?? "").trim();
    if (!title || title.length > 80) throw new Error("give the system a name of up to 80 characters");
    const name = slugOf(title);
    if (!name) throw new Error("give the system a name with letters or digits");
    if (taken.has(name) || connected.has(name)) throw new Error(`a system called ${name} is already connected: choose another name`);
    for (const f of sys.fields) {
      const v = (r.values?.[f.key] ?? "").trim();
      if (!v) throw new Error(`fill in ${f.label}`);
      if (f.example?.startsWith("http") && !/^https?:\/\/[^/@\s]+/.test(v)) throw new Error(`${f.label} must be an address such as ${f.example}`);
    }
    for (const f of sys.secret) if (!r.secret?.[f.key]) throw new Error(`fill in ${f.label}`);
    return { sys, name, ref: `openbao://turgon-console/${name}/secret` };
  }
  const fail = (e: unknown) => Promise.reject(e instanceof Error ? e : new Error(String(e)));

  return {
    // The demo checks every system (it calls none).
    connectSystems: (): Promise<ConnectSystems> =>
      delay({ systems: connect.systems.map((x) => ({ ...x, checkable: true })), checks: true, storeSecrets: true, catalogRepo: true }),
    // The demo calls no system: a filled-in form passes, except a password
    // of "wrong", which shows what a failed sign-in looks like.
    connectCheck: (r: ConnectRequest) => {
      try {
        const { sys, name } = demoBuild(r);
        audit(user.id, "connect.checked", { connection: name, connector: sys.template }, 0);
        const wrong = Object.values(r.secret ?? {}).includes("wrong");
        const host = (() => {
          try {
            return new URL(Object.values(r.values ?? {})[0] ?? "").host;
          } catch {
            return sys.title;
          }
        })();
        const results: CheckResult[] = [
          { name: `reach ${host}`, ok: true, detail: "answered in 140 ms, with a valid certificate (demo: no system is called)" },
          wrong
            ? { name: "credentials", ok: false, detail: "the system refused the sign-in (401)", fix: "check the user and password; the user must be allowed to use the API" }
            : { name: "credentials", ok: true, detail: "signed in" },
        ];
        return delay({ connection: name, ok: !wrong, results });
      } catch (e) {
        return fail(e);
      }
    },
    connectSecret: (r: ConnectRequest) => {
      try {
        const { name, ref } = demoBuild(r);
        audit(user.id, "connect.secret.stored", { connection: name, ref }, 0);
        return delay({ connection: name, ref });
      } catch (e) {
        return fail(e);
      }
    },
    connectPlan: (r: ConnectRequest) => {
      try {
        const { sys, name, ref } = demoBuild(r);
        if (!r.recipes?.length) throw new Error("pick between one and ten flows");
        const plans = r.recipes.map((rc) => {
          const p = connect.plans[sys.template]?.[rc];
          if (!p) throw new Error(`no recipe ${rc} in the catalog`);
          const out = JSON.parse(JSON.stringify(p).replaceAll("zzdemo", name)) as ConnectPlan;
          if (r.approve === false) out.writes = out.writes.map((w) => ({ ...w, approval: "policy" }));
          return out;
        });
        return delay({ connection: name, secretRef: ref, plans });
      } catch (e) {
        return fail(e);
      }
    },
    // The demo opens no pull request: it says which branch it would push.
    connectTurnOn: (r: ConnectRequest): Promise<ConnectTurnedOn> => {
      try {
        const { name } = demoBuild(r);
        const recipes = (r.recipes ?? []).map((x) => x.replace(r.template, name));
        connected.add(name);
        audit(user.id, "connect.proposed", { connection: name, recipes, repo: "acme/turgon-catalog" }, 0);
        return delay({ connection: name, branch: `turgon/connect-${name}-${Math.floor(Date.now() / 1000)}`, files: 1 + 2 * recipes.length });
      } catch (e) {
        return fail(e);
      }
    },
    onboardingTemplates: () =>
      delay({ ...(demoOnboarding as unknown as { templates: OnboardingTemplate[]; checks: boolean }), catalogRepo: "acme/turgon-catalog" }),
    // The demo opens no pull request: it says which branch it would push.
    onboardingPropose: (r: { yaml: string; template: string; recipe: string; note?: string }) => {
      const name = /\bname:\s*(\S+)/.exec(r.yaml)?.[1] ?? "new";
      audit(user.id, "onboarding.proposed", { connection: name, recipe: r.recipe, repo: "acme/turgon-catalog" }, 0);
      return delay({ url: "", branch: `turgon/connect-${name}-${Math.floor(Date.now() / 1000)}` });
    },
    // The demo calls no system: a test passes once the settings parse.
    onboardingCheck: (r: { yaml: string; secret: string }): Promise<{ results: CheckResult[] }> => {
      const name = /\bname:\s*(\S+)/.exec(r.yaml)?.[1];
      if (!name) return Promise.reject(new Error("not a connection: it has no metadata.name"));
      if ((demoOnboarding.templates as { name: string }[]).some((t) => t.name === name))
        return Promise.reject(new Error(`the catalog already has a connection ${name}: choose another name`));
      audit(user.id, "onboarding.checked", { connection: name }, 0);
      return delay({
        results: r.secret
          ? [{ name: "reach", ok: true, detail: "the API answered (demo: no system is called)" }, { name: "credentials", ok: true, detail: "accepted" }]
          : [{ name: "credentials", ok: false, detail: "no secret given", fix: "enter the API token or password the connection signs in with" }],
      });
    },
    onboardingDraft: (r: { yaml: string; template: string; recipe: string }): Promise<OnboardingDraft> => {
      const drafts = demoOnboarding.drafts as unknown as Record<string, OnboardingDraft>;
      if (r.template !== "magento-store" || !drafts[r.recipe])
        return Promise.reject(new Error("the demo drafts recipes for a second Magento store only: choose Magento store"));
      return delay(drafts[r.recipe]!);
    },
    legacyInfo: () => {
      const usable = agents.filter((a) => a.usable).map(({ name, provider, model, host, private: p }) => ({ name, provider, model, host, private: p }));
      return delay({ aiAvailable: usable.length > 0, agents: usable });
    },
    agents: () => delay(agentList()),
    checkAgent: (name: string): Promise<AgentCheck> => {
      const a = agents.find((x) => x.name === name);
      if (!a) return Promise.reject(new Error(`no AI agent ${name} on this console`));
      if (a.unavailable) return Promise.reject(new Error(`${a.name} cannot be opened: ${a.unavailable}`));
      audit(user.id, "legacy.sent-to-agent", { agent: a.name, provider: a.provider, model: a.model, host: a.host, private: a.private, files: ["ORDCOMM.cpy", "ORDCRT.cbl", "PRICECALC.cbl"], for: "check" }, 0);
      const r: AgentCheck = a.name === "gemini"
        ? { agent: a.name, at: new Date().toISOString(), suggest: { ok: true, took: 6.2 * sec, detail: "ORDCRT: create-order, 3 fields mapped" },
            translate: { ok: false, took: 30 * sec, error: "gemini-2.5-pro ran out of output tokens before finishing translation" } }
        : { agent: a.name, at: new Date().toISOString(), suggest: { ok: true, took: 5.1 * sec, detail: "ORDCRT: create-order, 4 fields mapped" },
            translate: { ok: true, took: 17.9 * sec, detail: "legacy-pricecalc: 14 lines of Java, 3 test cases" } };
      a.lastCheck = r;
      audit(user.id, "legacy.agent-checked", { agent: a.name, ok: r.suggest.ok && r.translate.ok }, 0);
      return delay(r);
    },
    setAgentState: (r: { agent: string; enabled: boolean; reason: string }): Promise<AgentList> => {
      const a = agents.find((x) => x.name === r.agent);
      if (!a) return Promise.reject(new Error(`no AI agent ${r.agent} on this console`));
      if (!r.enabled && !r.reason.trim()) return Promise.reject(new Error("say why the agent is turned off: operators see it on the AI agents page"));
      audit(user.id, "legacy.agent-state", { agent: a.name, enabled: r.enabled, reason: r.reason.trim() }, 0);
      Object.assign(a, { enabled: r.enabled, reason: r.reason.trim(), changedBy: user.id, changedAt: new Date().toISOString(), usable: r.enabled && !a.unavailable });
      return delay(agentList());
    },
    // The demo analyzes only its sample sources (pkg/legacy/testdata), with
    // the answer the real console gave for them.
    legacyAnalyze: (r: LegacyAnalyzeRequest): Promise<LegacyDrafts> => {
      const a = demoAgent(r.ai, r.agent);
      const files = r.files.map((f) => f.name);
      if (a) audit(user.id, "legacy.sent-to-agent", { agent: a.name, provider: a.provider, model: a.model, host: a.host, private: a.private, system: r.system, files, for: "suggest" }, 0);
      audit(user.id, "legacy.analyzed", { system: r.system, files, sentTo: a?.name ?? "" }, 0);
      const d = structuredClone(demoLegacy.drafts) as LegacyDrafts;
      if (!a) d.mappings = [];
      d.ai = !!a;
      d.agent = a?.name;
      return delay(d);
    },
    legacyTranslate: (r: LegacyTranslateRequest): Promise<LegacyModule> => {
      if (r.program.toUpperCase() !== "PRICECALC") return Promise.reject(new Error("the demo translates the sample PRICECALC only"));
      const a = demoAgent(r.ai, r.agent);
      if (a) audit(user.id, "legacy.sent-to-agent", { agent: a.name, provider: a.provider, model: a.model, host: a.host, private: a.private, program: r.program, for: "translate" }, 0);
      audit(user.id, "legacy.translated", { program: r.program, sentTo: a?.name ?? "" }, 0);
      return delay({ ...(demoLegacy.module as LegacyModule), agent: a?.name });
    },
    legacyMapping: (r: { yaml: string; signature?: string; decisions: Record<string, "approved" | "rejected">; note?: string }) => {
      const m = demoLegacy.drafts.mappings.find((x) => x.yaml === r.yaml);
      if (!m) return Promise.reject(new Error("not a drafted mapping"));
      const rejected = m.fields.filter((f) => r.decisions[f.target] === "rejected").map((f) => f.target);
      if (m.fields.some((f) => !r.decisions[f.target])) return Promise.reject(new Error("approve or reject every field"));
      if (rejected.length > 0 && !r.note?.trim()) return Promise.reject(new Error("say why the rejected fields are wrong, so they can be mapped by hand"));
      audit(user.id, "legacy.mapping.reviewed", { mapping: m.name, rejected, note: r.note ?? "" }, 0);
      const kept = m.fields.filter((f) => r.decisions[f.target] === "approved");
      const yaml = [`# Reviewed by ${user.id} in the console (demo).`, "apiVersion: turgon.dev/v1alpha1", "kind: Mapping", "metadata:", `  name: ${m.name}`, "  version: 0.1.0", "spec:", "  from: model.SalesOrder", "  to: model.SalesOrder", "  fields:",
        ...kept.map((f) => `  - target: ${f.target}\n    expression: ${JSON.stringify(f.expression)}\n    origin: ai\n    confidence: ${f.confidence}\n    approved: true`)].join("\n");
      return delay({ name: m.name, yaml });
    },
    me: () => delay(user),
    alerts: () => delay(alerts),
    silence: (s: { labels: Record<string, string>; for: string; note: string }) => {
      const a = alerts.alerts.find((x) => JSON.stringify(x.labels) === JSON.stringify(s.labels));
      if (!a) return Promise.reject(new Error("no such alert is pending or firing; reload"));
      const until = new Date(Date.now() + parseInt(s.for, 10) * 3600_000).toISOString();
      a.silenced = { id: `demo-${Date.now()}`, until, by: user.id, comment: s.note };
      audit(user.id, "alert.silenced", { alert: a.name, labels: a.labels, until, reason: s.note }, 0);
      return delay({ silenceID: a.silenced.id, until });
    },
    ledger: () => delay(ledger.slice()),
    sweeps: () => delay(sweeps.slice()),
    release: (q: { key: string; holder: string; note: string }) => {
      const i = ledger.findIndex((h) => h.key === q.key && h.holder === q.holder);
      if (i < 0) return Promise.reject(new Error("that run no longer holds this request"));
      if (!user.roles.includes("operator")) return Promise.reject(new Error("you are not an operator"));
      const h = ledger.splice(i, 1)[0]!;
      audit(user.id, "approval.released", { key: h.key, holder: h.holder, holderStatus: h.holderStatus, reason: q.note }, 0);
      return delay({ waiters: (h.waiters ?? []).length, woken: (h.waiters ?? []).length });
    },
    steward: () => delay(stewardItems()),
    link: (l: { entity: string; system: string; ref: string; master: string; note?: string }): Promise<LinkResult> => {
      const waiting = runs.filter((r) => {
        const k = linkOf(r);
        return r.status === "failed" && k && k.entity === l.entity && k.system === l.system && k.ref === l.ref;
      });
      if (waiting.length === 0) return Promise.reject(new Error("no run is waiting on this record any more; reload"));
      audit(user.id, "xref.linked", { ...l, runs: waiting.map((r) => r.id) }, 0);
      audit(user.id, "run.retried", { runs: waiting.map((r) => r.id), reason: `linked ${l.ref} to ${l.master}` }, 0);
      runs = runs.map((r) =>
        waiting.includes(r)
          ? { ...r, status: "completed", closed: new Date().toISOString(), failure: undefined, failureType: undefined,
              result: { writes: [{ step: "03-write", endpoint: "erp-db", operation: r.workflow.startsWith("stripe") ? "record-payment" : "create-sales-order", status: "committed", result: { customer_id: l.master } }] } }
          : r,
      );
      return delay({ retried: waiting.map((r) => r.id) });
    },
    retry: (q: { id: string; note: string }) => {
      const r = runs.find((x) => x.id === q.id);
      if (!r) return Promise.reject(new Error("run not found"));
      if (!["failed", "timed_out", "terminated", "canceled"].includes(r.status)) {
        return Promise.reject(new Error(`only failed runs can be retried; this one is ${r.status}`));
      }
      audit(user.id, "run.retried", { runs: [r.id], reason: q.note, status: r.status, failure: r.failureType }, 0);
      const again = rejected.get(r.id);
      rejected.delete(r.id);
      const now = new Date().toISOString();
      // A rejected write is asked again; other failures recur until their cause is fixed.
      const next: RunDetail = again
        ? { ...r, status: "running", started: now, closed: undefined, failure: undefined, failureType: undefined, pending: { ...again, since: now } }
        : { ...r, started: now, closed: now };
      runs = runs.map((x) => (x.id === r.id ? next : x));
      return delay({ retried: r.id });
    },
    // In the demo the shipped order's cancel still fails when undone again,
    // as it would until a person acts; marking it fixed records the note.
    retryUndo: (q: { id: string; key: string; note: string }) => undoAction(q, "undo.retried"),
    fixUndo: (q: { id: string; key: string; note: string }) => undoAction(q, "undo.fixed"),
    runs: () => delay(runs.map(summary)),
    undos: () =>
      delay(
        runs
          .filter((r) => r.undos?.length)
          .map((r) => ({ ...summary(r), failure: r.failure, failureType: r.failureType, undos: r.undos ?? [] })),
      ),
    run: (id: string) => {
      const r = runs.find((x) => x.id === id);
      return r ? delay(r) : Promise.reject(new Error("run not found"));
    },
    audit: (): Promise<AuditLog[]> =>
      delay([{ file: "Postgres audit log (demo)", ok: true, count: entries.length, head: `demo${entries.length}`, entries: [...entries].reverse() }]),
    catalog: () => delay(catalog),
    integrations: () => delay(integrations),
    meta: () => delay(meta.overview),
    metaDetail: (endpoint: string) => {
      const d = meta.details[endpoint];
      return d ? delay(d) : Promise.reject(new Error(`no snapshot of ${endpoint}; run turgon discover`));
    },
    review: (r: { mapping: string; target: string; expression: string; decision: "approved" | "rejected"; note?: string }) => {
      for (const rep of catalog.reports) {
        const i = (rep.reviewQueue ?? []).findIndex((q) => q.mapping === r.mapping && q.target === r.target && q.expression === r.expression);
        if (i < 0) continue;
        rep.reviewQueue?.splice(i, 1);
        rep.findings = [...(rep.findings ?? []), r.decision === "approved"
          ? { stage: "mapping", severity: "info", message: `${r.mapping}.${r.target} approved by ${user.id}` }
          : { stage: "mapping", severity: "error", message: `${r.mapping}.${r.target} was rejected by ${user.id}: ${r.note ?? ""}; change the mapping` }];
        audit(user.id, "mapping.reviewed", { mapping: r.mapping, target: r.target, decision: r.decision, note: r.note ?? "" }, 0);
        return delay({ decision: r.decision, reviewer: user.id });
      }
      return Promise.reject(new Error("this field is no longer waiting for review with this expression; reload"));
    },
    decide: (d: { runId: string; step: string; digest: string; decision: "approve" | "reject"; note?: string }) => {
      const r = runs.find((x) => x.id === d.runId);
      if (!r?.pending || r.pending.digest !== d.digest) return Promise.reject(new Error("this run is no longer waiting for that decision; reload"));
      const p = r.pending;
      const approved = d.decision === "approve";
      audit(user.id, "writeback.approval", { target: p.request.target, operation: p.request.operation, status: approved ? "approved" : "rejected", note: d.note, key: p.request.idempotencyKey }, 0);
      const done: RunDetail = { ...r, pending: undefined, closed: new Date().toISOString() };
      if (approved) {
        const who = p.request.subject;
        const actor = who.agent && who.onBehalfOf ? `${who.id} for ${who.onBehalfOf}` : who.id;
        audit(actor, "writeback.committed", { target: p.request.target, operation: p.request.operation, key: p.request.idempotencyKey }, 0);
        done.status = "completed";
        done.result = { writes: [{ step: p.step, endpoint: p.request.target, operation: p.request.operation, status: "committed", result: p.preview }] };
      } else {
        done.status = "failed";
        done.failureType = "TurgonRejected";
        done.failure = `write rejected by ${user.id}${d.note ? `: ${d.note}` : ""}`;
        rejected.set(r.id, p);
      }
      runs = runs.map((x) => (x.id === r.id ? done : x));
      return delay({ status: approved ? "approved" : "rejected" });
    },
  };
}

// shiftTimes moves the sample's discovery times so the latest is two hours
// ago, keeping the gaps between them.
function shiftTimes<T>(data: T, now: number): T {
  const keys = new Set(["discoveredAt", "checkedAt"]);
  let latest = 0;
  JSON.stringify(data, (k, v) => {
    if (keys.has(k)) latest = Math.max(latest, Date.parse(v as string));
    return v;
  });
  const offset = now - 2 * 3600_000 - latest;
  return JSON.parse(JSON.stringify(data), (k, v) => (keys.has(k) ? new Date(Date.parse(v as string) + offset).toISOString() : v)) as T;
}
