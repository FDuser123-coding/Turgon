// Pure helpers, unit-tested in format.test.ts.
import type { MetaChange, MetaField } from "./types";

export function ago(iso: string | undefined, now: Date = new Date()): string {
  if (!iso) return "";
  const s = Math.round((now.getTime() - new Date(iso).getTime()) / 1000);
  if (s < 5) return "just now";
  if (s < 60) return `${s}s ago`;
  const m = Math.round(s / 60);
  if (m < 60) return `${m} min ago`;
  const h = Math.round(m / 60);
  if (h < 48) return `${h} h ago`;
  return `${Math.round(h / 24)} days ago`;
}

// until says how far ahead a time is ("in 5 min"), or "now" once it passed.
export function until(iso: string | undefined, now: Date = new Date()): string {
  if (!iso) return "";
  const s = Math.round((new Date(iso).getTime() - now.getTime()) / 1000);
  if (s <= 0) return "now";
  if (s < 60) return `in ${s}s`;
  const m = Math.round(s / 60);
  if (m < 60) return `in ${m} min`;
  const h = Math.round(m / 60);
  if (h < 48) return `in ${h} h`;
  return `in ${Math.round(h / 24)} days`;
}

export function duration(start: string, end?: string, now: Date = new Date()): string {
  const ms = (end ? new Date(end) : now).getTime() - new Date(start).getTime();
  if (ms < 1000) return `${Math.max(ms, 0)} ms`;
  const s = ms / 1000;
  if (s < 60) return `${s.toFixed(1)} s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m} min ${Math.round(s % 60)} s`;
  return `${Math.floor(m / 60)} h ${m % 60} min`;
}

export function display(v: unknown): string {
  if (v === null || v === undefined) return "—";
  if (typeof v === "string") return v;
  if (typeof v === "number" || typeof v === "boolean") return String(v);
  return JSON.stringify(v);
}

export interface PreviewRow {
  field: string;
  current?: unknown;
  proposed: unknown;
  changed: boolean;
}

export interface Preview {
  kind: "rollback" | "diff" | "raw";
  title: string;
  rows: PreviewRow[];
}

// toPreview turns a connector's dry-run preview into rows an approver can
// scan: the row a rolled-back insert produced, or current vs proposed values.
export function toPreview(p: unknown): Preview | null {
  if (!p || typeof p !== "object") return null;
  const o = p as Record<string, unknown>;
  if (o.mode === "rollback" && o.row && typeof o.row === "object") {
    const row = o.row as Record<string, unknown>;
    return {
      kind: "rollback",
      title: "Row the write produced in a rolled-back transaction",
      rows: Object.keys(row)
        .sort()
        .map((field) => ({ field, proposed: row[field], changed: true })),
    };
  }
  if (o.mode === "preview" && o.proposed && typeof o.proposed === "object") {
    const proposed = o.proposed as Record<string, unknown>;
    const current = (o.current ?? {}) as Record<string, unknown>;
    return {
      kind: "diff",
      title: `${display(o.sobject)} ${display(o.id)}: current and proposed values`,
      rows: Object.keys(proposed)
        .sort()
        .map((field) => ({
          field,
          current: current[field],
          proposed: proposed[field],
          changed: JSON.stringify(current[field] ?? null) !== JSON.stringify(proposed[field] ?? null),
        })),
    };
  }
  return { kind: "raw", title: "Preview", rows: [{ field: "preview", proposed: p, changed: true }] };
}

export function statusTone(status: string): "ok" | "bad" | "warn" | "neutral" {
  switch (status) {
    case "completed":
    case "committed":
      return "ok";
    case "failed":
    case "terminated":
    case "timed_out":
    case "rejected":
    case "denied":
      return "bad";
    case "running":
    case "duplicate":
      return "warn";
    default:
      return "neutral";
  }
}

// breaks: the change can fail a run, because something uses what changed.
export function breaks(c: MetaChange): boolean {
  return c.breaking && (c.usedBy?.length ?? 0) > 0;
}

export function where(c: { object: string; field?: string }): string {
  return c.field ? `${c.object}.${c.field}` : c.object;
}

export function values(c: MetaChange): string {
  if (c.old && c.new) return `${c.old} → ${c.new}`;
  if (c.old) return `was ${c.old}`;
  return c.new ?? "";
}

// flags lists what a field's schema says about it.
export function flags(f: MetaField): string[] {
  const out: string[] = [];
  if (f.key) out.push("key");
  if (f.required) out.push(f.requiredBy ? "required (learned from a refused write)" : "required");
  if (f.readOnly) out.push("read-only");
  return out;
}

// Words a recipe or system name spells in lower case that read better as
// their products write them.
const proper: Record<string, string> = {
  erp: "ERP", sap: "SAP", s4: "S/4", s4hana: "S/4HANA", ecc: "ECC", netsuite: "NetSuite", odoo: "Odoo", xero: "Xero",
  quickbooks: "QuickBooks", shopify: "Shopify", salesforce: "Salesforce", stripe: "Stripe", magento: "Magento",
  dynamics: "Dynamics", nav: "NAV", ax: "AX", bc: "BC", crm: "CRM", ibmi: "IBM i", zos: "z/OS", cics: "CICS",
  b1: "Business One", business: "Business", central: "Central", one: "One", exact: "Exact", online: "Online", commerce: "Commerce", cloud: "Cloud", hubspot: "HubSpot", powerbi: "Power BI", api: "API", id: "ID",
};

// humanize turns a recipe's name into a title: "shopify-store-orders-to-netsuite"
// becomes "Shopify store orders to NetSuite".
export function humanize(name: string): string {
  const words = name.split(/[-_]+/).filter(Boolean);
  return words
    .map((w, i) => {
      const p = proper[w.toLowerCase()];
      if (p) return p;
      return i === 0 ? w.charAt(0).toUpperCase() + w.slice(1) : w;
    })
    .join(" ");
}

// greeting says hello for the hour of the day.
export function greeting(now: Date): string {
  const h = now.getHours();
  return h < 5 ? "Good evening" : h < 12 ? "Good morning" : h < 18 ? "Good afternoon" : "Good evening";
}

// firstName is a person's name from their sign-in ID: "ada.lovelace@example.com"
// is "Ada"; a workload's ID ("turgon/recipe/x") has none.
export function firstName(id: string): string | null {
  if (id.includes("/")) return null;
  const local = id.split("@")[0]?.split(/[._-]/)[0] ?? "";
  if (!/^[a-z]+$/i.test(local) || ["you", "admin", "user", "test"].includes(local.toLowerCase())) return null;
  return local.charAt(0).toUpperCase() + local.slice(1).toLowerCase();
}

// within is whether an ISO time is in the last ms milliseconds.
export function within(iso: string, ms: number, now = Date.now()): boolean {
  const t = Date.parse(iso);
  return !Number.isNaN(t) && now - t <= ms;
}
