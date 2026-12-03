import type { Database } from "../../../infra/db/database";
import { sql } from "../../../infra/db/sql";
import type { Batch } from "../../../models/batch";
import type { Claim } from "../../../models/retention";
import { claimToSQL } from "./common";

/** How many windows a day is sampled in, one in each equal part. */
const windows = 24;
/** The longest a window runs. */
const windowMs = 60000;

/**
 * Where to count rows of `(from, to]`: one window at a random place in each
 * of `windows` equal parts, and how many times the windows' rows to take.
 *
 * A window in every part keeps hours of little and much traffic in the
 * estimate alike, and each window is a short range of the time indexes, so
 * reading it costs the same however many days the table holds.
 */
export function sampleWindows(
  from: Date,
  to: Date,
  random: () => number = Math.random,
): { windows: { from: Date; to: Date }[]; scale: number } {
  const span = to.getTime() - from.getTime();
  if (span <= 0) return { windows: [], scale: 0 };
  const part = span / windows;
  const length = Math.min(windowMs, part);
  return {
    windows: Array.from({ length: windows }, (_, i) => {
      const start = from.getTime() + i * part + random() * (part - length);
      return { from: new Date(start), to: new Date(start + length) };
    }),
    scale: span / (windows * length),
  };
}

/**
 * About how many rows of `(from, to]` the claim decides, from every row of
 * a minute in each hour.
 *
 * Each window is its own count with fixed bounds, so the planner reads it
 * as the short index range it is; one query over a list of windows is
 * planned for rows of the whole table, and compiling for that alone took a
 * second.
 */
export async function estimate(
  db: Database,
  claim: Claim,
  from: Date,
  to: Date,
): Promise<number> {
  const { windows, scale } = sampleWindows(from, to);
  if (!windows.length) return 0;
  const counts = sql.join(
    windows.map(
      (w) =>
        sql`SELECT count(*) AS n FROM telemetry_events WHERE at > ${w.from} AND at <= ${w.to} AND ${claimToSQL(claim)}`,
    ),
    " UNION ALL ",
  );
  const [row] = await db.queryAll<{ n: number }>(
    sql`SELECT coalesce(sum(n),0)::float8 AS n FROM (${counts}) AS w`,
  );
  return Math.round((row?.n ?? 0) * scale);
}

/** Deletes rows of `(from, to]` the claim decides; returns their batches. */
export async function sweep(
  db: Database,
  claim: Claim,
  from: Date,
  to: Date,
): Promise<{ deleted: number; batches: Batch.Key[] }> {
  const rows = await db.queryAll<{ source: string; id: string; n: number }>(
    sql`WITH gone AS (
  DELETE FROM telemetry_events WHERE at > ${from} AND at <= ${to} AND ${claimToSQL(claim)}
  RETURNING source,batch_id)
SELECT source,batch_id AS id,count(*)::int AS n FROM gone GROUP BY 1,2`,
  );
  return {
    deleted: rows.reduce((n, r) => n + r.n, 0),
    batches: rows.map(({ source, id }) => ({ source, id })),
  };
}

/**
 * The time of the oldest stored row, from each source's oldest by the
 * (source, at) index, instead of reading the table.
 */
export async function earliest(db: Database): Promise<Date | null> {
  const [row] = await db.queryAll<{ at: Date | null }>(
    sql`SELECT min((SELECT min(at) FROM telemetry_events WHERE source=s.id)) AS at FROM sources s`,
  );
  return row?.at ?? null;
}
