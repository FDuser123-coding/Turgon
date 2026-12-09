import type { SweepDay } from "./types";

export const historyDays = 14;

// fillDays lays a sweep's history out over the last `days` UTC days, ending
// today, with an empty entry for each day without a pass.
export function fillDays(
  history: SweepDay[],
  now: Date = new Date(),
  days = historyDays,
): SweepDay[] {
  const byDay = new Map(history.map((d) => [d.day, d]));
  const out: SweepDay[] = [];
  const today = Date.UTC(
    now.getUTCFullYear(),
    now.getUTCMonth(),
    now.getUTCDate(),
  );
  for (let i = days - 1; i >= 0; i--) {
    const day = new Date(today - i * 86_400_000).toISOString().slice(0, 10);
    out.push(
      byDay.get(day) ?? {
        day,
        passes: 0,
        asked: 0,
        found: 0,
        started: 0,
        skipped: 0,
        errors: 0,
      },
    );
  }
  return out;
}

// dayTotal is a day's bar: the records the sweep found gone, started or
// skipped.
export function dayTotal(d: SweepDay): number {
  return d.found + d.started + d.skipped;
}
