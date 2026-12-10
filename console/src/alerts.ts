import type { Alert, Flow } from "./types";

// alertsFor is the alerts that concern a recipe: its own (workflow), an
// open circuit breaker on a system it writes to (target), or webhook
// rejections on the system that triggers it (endpoint).
export function alertsFor(flow: Flow, alerts: Alert[]): Alert[] {
  return alerts.filter(
    (a) =>
      a.workflow === flow.name ||
      (!a.workflow && a.target !== undefined && flow.targets.includes(a.target)) ||
      (!a.workflow && a.endpoint !== undefined && a.endpoint === flow.trigger.system),
  );
}

// firing is the alerts firing that no silence mutes.
export function firing(alerts: Alert[]): Alert[] {
  return alerts.filter((a) => a.state === "firing" && !a.silenced);
}

// unattached is the alerts no recipe shown claims: the platform's own
// (change capture) or a recipe the catalog does not have.
export function unattached(flows: Flow[], alerts: Alert[]): Alert[] {
  return alerts.filter((a) => !flows.some((f) => alertsFor(f, [a]).length > 0));
}
