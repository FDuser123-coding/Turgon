import { useState } from "react";
import { dayTotal, fillDays } from "./sweepHistory";
import type { SweepDay } from "./types";

// The stacked segments, bottom up. Colors are the chart's categorical
// slots 1-3 (styles.css, validated for colorblind separation in light and
// dark); text stays in the text inks.
const series = [
  { key: "started", label: "started", color: "var(--series-1)" },
  { key: "skipped", label: "skipped", color: "var(--series-2)" },
  { key: "found", label: "found gone (pending)", color: "var(--series-3)" },
] as const;

const col = 20;
const barW = 12;
const plotTop = 6;
const baseline = 50;
const height = 80;
const gap = 2;

// shortDay reads a UTC date as "Nov 26".
function shortDay(day: string): string {
  return new Date(day + "T00:00:00Z").toLocaleDateString("en", { month: "short", day: "numeric", timeZone: "UTC" });
}

// topRounded is a bar segment whose top corners are rounded.
function topRounded(
  x: number,
  y: number,
  w: number,
  h: number,
  r: number,
): string {
  r = Math.min(r, h, w / 2);
  return `M${x},${y + h} V${y + r} Q${x},${y} ${x + r},${y} H${x + w - r} Q${x + w},${y} ${x + w},${y + r} V${y + h} Z`;
}

export function SweepLegend() {
  return (
    <div className="viz-legend small muted">
      {series.map((s) => (
        <span key={s.key}>
          <i className="viz-swatch" style={{ background: s.color }} /> {s.label}
        </span>
      ))}
      <span>
        <span className="viz-fail" aria-hidden>
          ✕
        </span>{" "}
        a pass failed
      </span>
    </div>
  );
}

// SweepChart shows what a sweep's passes did over the last 14 days: per UTC
// day, the records it started, skipped and found gone; a day whose passes
// all found nothing shows a baseline tick, and a day with a failed pass a
// cross under it.
export function SweepChart({
  history,
  now = new Date(),
}: {
  history: SweepDay[];
  now?: Date;
}) {
  const days = fillDays(history, now);
  const [hover, setHover] = useState<number | null>(null);
  const max = Math.max(1, ...days.map(dayTotal));
  const scale = (baseline - plotTop) / max;
  const width = days.length * col;
  const h = hover === null ? null : days[hover];
  const found = days.reduce((n, d) => n + d.found, 0);
  const started = days.reduce((n, d) => n + d.started, 0);
  const failed = days.reduce((n, d) => n + d.errors, 0);
  return (
    <div className="viz" onMouseLeave={() => setHover(null)}>
      <svg
        width={width}
        height={height}
        viewBox={`0 0 ${width} ${height}`}
        role="img"
        aria-label={`Last ${days.length} days: ${started} started, ${found} found gone, ${failed} failed passes`}
      >
        <line
          x1={0}
          x2={width}
          y1={baseline + 0.5}
          y2={baseline + 0.5}
          className="viz-axis"
        />
        <text x={-4} y={plotTop} className="viz-tick" textAnchor="end" dominantBaseline="middle">
          {max}
        </text>
        <text x={-4} y={baseline} className="viz-tick" textAnchor="end" dominantBaseline="middle">
          0
        </text>
        <text x={0} y={height} className="viz-tick">
          {shortDay(days[0]!.day)}
        </text>
        <text x={width} y={height} className="viz-tick" textAnchor="end">
          today
        </text>
        {days.map((d, i) => {
          const x = i * col + (col - barW) / 2;
          let y = baseline;
          const segs = series
            .map((s) => ({ ...s, v: d[s.key] }))
            .filter((s) => s.v > 0);
          return (
            <g key={d.day}>
              {segs.map((s, j) => {
                const hgt = Math.max(2, s.v * scale - (j > 0 ? gap : 0));
                y -= hgt + (j > 0 ? gap : 0);
                const top = j === segs.length - 1;
                return top ? (
                  <path
                    key={s.key}
                    d={topRounded(x, y, barW, hgt, 4)}
                    fill={s.color}
                  />
                ) : (
                  <rect
                    key={s.key}
                    x={x}
                    y={y}
                    width={barW}
                    height={hgt}
                    fill={s.color}
                  />
                );
              })}
              {d.passes > 0 && segs.length === 0 && (
                <rect
                  x={x}
                  y={baseline - 2}
                  width={barW}
                  height={2}
                  className="viz-none"
                />
              )}
              {d.errors > 0 && (
                <text
                  x={i * col + col / 2}
                  y={baseline + 13}
                  textAnchor="middle"
                  className="viz-fail"
                >
                  ✕
                </text>
              )}
              {hover === i && (
                <rect
                  x={i * col}
                  y={0}
                  width={col}
                  height={height}
                  className="viz-hover"
                />
              )}
              <rect
                x={i * col}
                y={0}
                width={col}
                height={height}
                fill="transparent"
                onMouseEnter={() => setHover(i)}
                onClick={() => setHover(i)}
              />
            </g>
          );
        })}
      </svg>
      {h && (
        <div
          className="viz-tip small"
          style={{ left: width + 12 }}
          role="status"
        >
          <div className="title">{h.day}</div>
          {h.passes === 0 ? (
            <div className="muted">no pass</div>
          ) : (
            <>
              <div>
                {h.passes} pass{h.passes === 1 ? "" : "es"}, {h.asked} asked
                about
              </div>
              {series.map((s) => (
                <div key={s.key}>
                  <i className="viz-swatch" style={{ background: s.color }} />{" "}
                  {h[s.key]} {s.label}
                </div>
              ))}
              {h.errors > 0 && (
                <div>
                  <span className="viz-fail">✕</span> {h.errors} failed
                </div>
              )}
            </>
          )}
        </div>
      )}
      <details className="small">
        <summary className="muted">Table</summary>
        <table className="list viz-table">
          <thead>
            <tr>
              <th>Day (UTC)</th>
              <th>Passes</th>
              <th>Asked</th>
              <th>Started</th>
              <th>Skipped</th>
              <th>Found</th>
              <th>Failed</th>
            </tr>
          </thead>
          <tbody>
            {days
              .filter((d) => d.passes > 0)
              .map((d) => (
                <tr key={d.day}>
                  <td className="mono">{d.day}</td>
                  <td>{d.passes}</td>
                  <td>{d.asked}</td>
                  <td>{d.started}</td>
                  <td>{d.skipped}</td>
                  <td>{d.found}</td>
                  <td>{d.errors}</td>
                </tr>
              ))}
          </tbody>
        </table>
      </details>
    </div>
  );
}
