import { describe, expect, it } from "vitest";
import { dayTotal, fillDays } from "./sweepHistory";

describe("fillDays", () => {
  it("lays the history over the last days, ending today (UTC)", () => {
    const now = new Date("2026-12-09T00:30:00+02:00"); // 2026-12-08 in UTC
    const days = fillDays(
      [
        {
          day: "2026-12-07",
          passes: 2,
          asked: 40,
          found: 1,
          started: 0,
          skipped: 1,
          errors: 0,
        },
      ],
      now,
      3,
    );
    expect(days.map((d) => d.day)).toEqual([
      "2026-12-06",
      "2026-12-07",
      "2026-12-08",
    ]);
    expect(days[0]!.passes).toBe(0);
    expect(dayTotal(days[1]!)).toBe(2);
  });
  it("leaves out days before the window", () => {
    const days = fillDays(
      [
        {
          day: "2026-11-01",
          passes: 1,
          asked: 1,
          found: 1,
          started: 0,
          skipped: 0,
          errors: 0,
        },
      ],
      new Date("2026-12-09T12:00:00Z"),
    );
    expect(days).toHaveLength(14);
    expect(days.every((d) => d.passes === 0)).toBe(true);
  });
});
