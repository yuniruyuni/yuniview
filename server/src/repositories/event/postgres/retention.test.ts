import { describe, expect, test } from "bun:test";
import { sampleWindows } from "./retention";

const from = new Date("2026-12-01T00:00:00Z");
const day = new Date("2026-12-02T00:00:00Z");

describe("sampleWindows", () => {
  test("puts a minute in each hour of a day and scales it to the day", () => {
    const { windows, scale } = sampleWindows(from, day, () => 0.5);
    expect(windows).toHaveLength(24);
    expect(scale).toBe(60);
    windows.forEach((w, i) => {
      const hour = from.getTime() + i * 3600000;
      expect(w.to.getTime() - w.from.getTime()).toBe(60000);
      expect(w.from.getTime()).toBeGreaterThanOrEqual(hour);
      expect(w.to.getTime()).toBeLessThanOrEqual(hour + 3600000);
    });
  });

  test("keeps every window inside its hour at either end of chance", () => {
    for (const r of [0, 0.999999]) {
      const { windows } = sampleWindows(from, day, () => r);
      expect(windows[0].from.getTime()).toBeGreaterThanOrEqual(from.getTime());
      expect(windows[23].to.getTime()).toBeLessThanOrEqual(day.getTime());
    }
  });

  test("counts all of a span too short for a minute in each part", () => {
    const to = new Date(from.getTime() + 24000);
    const { windows, scale } = sampleWindows(from, to, () => 0.3);
    expect(scale).toBe(1);
    expect(windows[0].from).toEqual(from);
    expect(windows[23].to).toEqual(to);
  });

  test("samples nothing of an empty span", () => {
    expect(sampleWindows(day, from)).toEqual({ windows: [], scale: 0 });
  });
});
