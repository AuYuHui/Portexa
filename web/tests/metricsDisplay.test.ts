import test from "node:test";
import assert from "node:assert/strict";
import { setLocale } from "../src/i18n";
import { isFullyHedged, isZeroDecimal, marginLevel } from "../src/format";
import {
  hasVerifiedPerformanceSegments,
  resolvePerformanceKpi,
} from "../src/components/analytics/performanceFormat";
import type { Snapshot } from "../src/types";
import type { PerformanceResult } from "../src/types/analytics";

function makeSnapshot(overrides: Partial<Snapshot> = {}): Snapshot {
  return {
    id: "snap-1",
    account_id: "acc-1",
    sync_run_id: "run-1",
    observed_from_ms: 1_700_000_000_000,
    observed_to_ms: 1_700_000_001_000,
    native_currency: "USC",
    usd_scale: "0.01",
    unit_revision: 1,
    balance: "10000.00",
    credit: "0.00",
    equity: "9850.00",
    floating_net_profit: "-150.00",
    margin: "0.00",
    margin_available: true,
    margin_level: null,
    leverage: 500,
    ...overrides,
  };
}

function makePerformanceResult(
  overrides: Partial<PerformanceResult> = {},
): PerformanceResult {
  return {
    account_id: "acc-1",
    label: "Demo",
    currency: "USD",
    from_ms: 1_700_000_000_000,
    to_ms: 1_700_003_600_000,
    metrics: {
      net_profit: { value: null, reasons: ["history_incomplete"] },
      return_pct: { value: null, reasons: ["history_incomplete"] },
      realized: { value: null, reasons: ["history_incomplete"] },
      max_drawdown_pct: { value: null, reasons: ["history_incomplete"] },
      current_drawdown_pct: { value: null, reasons: ["history_incomplete"] },
      floating_change: { value: null, reasons: ["history_incomplete"] },
      other_income: { value: "0.00", reasons: [] },
      costs: { value: "0.00", reasons: [] },
      capital_net: { value: "0.00", reasons: [] },
      deposits: { value: "0.00", reasons: [] },
      withdrawals: { value: "0.00", reasons: [] },
    },
    quality: {
      reasons: ["history_incomplete"],
      history_complete: false,
      expected_points: 61,
      valid_points: 55,
      valid_intervals: 50,
      raw_samples: 55,
      unclassified: 0,
      unresolved_times: 0,
      unknown_cadence: 0,
      balance_residual: null,
      credit_residual: null,
      reconciliation_tolerance: null,
      reconciliation: "unavailable",
      observed_from_ms: 1_700_000_000_000,
      observed_to_ms: 1_700_003_600_000,
      first_sample_id: "s1",
      last_sample_id: "s2",
      boundary_offset_ms: 0,
      later_boundary: false,
      rest_carried_points: 0,
    },
    drawdown: { peak_ms: 0, trough_ms: 0, recovered_ms: null },
    points: [],
    days: [],
    months: [],
    evidence_id: "ev-1",
    downsampled: false,
    ...overrides,
  };
}

test("marginLevel distinguishes fully hedged zero margin from flat no-margin state", () => {
  const zeroMarginSnap = makeSnapshot({ margin: "0.00", margin_available: true });

  setLocale("zh-CN");
  assert.equal(isZeroDecimal("0.00"), true);
  assert.equal(isZeroDecimal("-0.00"), true);
  assert.equal(isZeroDecimal("12.50"), false);
  assert.equal(isFullyHedged(zeroMarginSnap, true), true);
  assert.equal(isFullyHedged(zeroMarginSnap, false), false);
  assert.equal(marginLevel(zeroMarginSnap, true), "完全锁仓");
  assert.equal(marginLevel(zeroMarginSnap, false), "无占用");
  assert.equal(marginLevel(zeroMarginSnap), "无占用");

  setLocale("en");
  assert.equal(marginLevel(zeroMarginSnap, true), "Fully hedged");
  assert.equal(marginLevel(zeroMarginSnap, false), "No margin used");

  const activeMarginSnap = makeSnapshot({
    margin: "200.00",
    margin_level: "4925.00",
  });
  assert.equal(isFullyHedged(activeMarginSnap, true), false);
  assert.equal(marginLevel(activeMarginSnap, true), "4,925.00%");
  assert.equal(marginLevel(makeSnapshot({ margin_available: false }), true), "—");
});

test("resolvePerformanceKpi prioritizes strict values and falls back cleanly to verified_summary", () => {
  const unavailableResult = makePerformanceResult();
  assert.equal(hasVerifiedPerformanceSegments(unavailableResult), false);
  assert.deepEqual(resolvePerformanceKpi(unavailableResult, "net"), {
    value: null,
    source: "unavailable",
    metric: unavailableResult.metrics.net_profit,
  });

  const partialResult = makePerformanceResult({
    verified_summary: {
      intervals: 50,
      expected_intervals: 60,
      segments: 2,
      from_ms: 1_700_000_000_000,
      to_ms: 1_700_003_600_000,
      net_profit: "125.40",
      realized: "140.00",
      return_pct: "1.25",
      max_drawdown_pct: "0.80",
      floating_change: "-14.60",
    },
  });
  assert.equal(hasVerifiedPerformanceSegments(partialResult), true);
  assert.equal(resolvePerformanceKpi(partialResult, "net").source, "verified-segments");
  assert.equal(resolvePerformanceKpi(partialResult, "net").value, "125.40");
  assert.equal(resolvePerformanceKpi(partialResult, "return").value, "1.25");
  assert.equal(resolvePerformanceKpi(partialResult, "realized").value, "140.00");
  assert.equal(resolvePerformanceKpi(partialResult, "drawdown").value, "0.80");

  const strictResult = makePerformanceResult({
    metrics: {
      ...unavailableResult.metrics,
      net_profit: { value: "200.00", reasons: [] },
    },
    verified_summary: {
      intervals: 50,
      expected_intervals: 60,
      segments: 1,
      net_profit: "125.40",
      realized: null,
      return_pct: null,
      max_drawdown_pct: null,
      floating_change: null,
    },
  });
  assert.equal(resolvePerformanceKpi(strictResult, "net").source, "strict");
  assert.equal(resolvePerformanceKpi(strictResult, "net").value, "200.00");
});
