import { firing } from "./alerts";
import type { Alert, Flow, FlowStep, RunSummary } from "./types";

export type Health = "attention" | "healthy" | "idle";

// health is how a recipe stands: something waits on a person (an approval,
// a failed run, an alert firing), it runs, or it has not run.
export function health(runs: RunSummary[], alerts: Alert[]): Health {
  if (firing(alerts).length > 0 || runs.some((r) => r.pending || r.status === "failed")) return "attention";
  return runs.length > 0 ? "healthy" : "idle";
}

const how: Record<string, string> = {
  webhook: "pushes it by webhook",
  polling: "is checked for it regularly",
  outbox: "writes it to an outbox table",
  "change capture": "records it in its database log",
  subscription: "pushes it over a subscription",
};

// plain says what a recipe does, a sentence per step.
export function plain(flow: Flow): string[] {
  const out = [`When ${flow.trigger.system} reports ${flow.trigger.event} (it ${how[flow.trigger.delivery] ?? flow.trigger.delivery}).`];
  let mapped: FlowStep | undefined;
  for (const s of flow.steps) {
    if (s.kind === "map") {
      mapped = s;
      continue;
    }
    if (s.kind === "resolve") {
      out.push(`Match the ${(s.entity ?? "record").replace(/^model\./, "")} to its master record (${s.strategy ?? "rule"} match).`);
    } else {
      const guards = [
        s.simulation ? "tries it as a dry run first" : "",
        s.approval && s.approval !== "none" ? (s.approval === "policy" ? "asks a person to approve when the policy says so" : `asks ${s.approval} to approve`) : "",
        s.compensation ? `can undo it with ${s.compensation}` : "",
      ].filter(Boolean);
      const what = `${s.system === flow.trigger.system ? "Write back to" : "Write to"} ${s.system} (${s.operation})`;
      const shaped = mapped?.mapping ? `, shaped by ${mapped.mapping.replace(/@.*/, "")}` : "";
      out.push(`${what}${shaped}${guards.length ? `: Turgon ${joinAnd(guards)}` : ""}.`);
    }
    mapped = undefined;
  }
  return out;
}

function joinAnd(xs: string[]): string {
  return xs.length <= 1 ? xs.join("") : `${xs.slice(0, -1).join(", ")} and ${xs[xs.length - 1]}`;
}
