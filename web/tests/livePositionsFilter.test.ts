import test from "node:test";
import assert from "node:assert/strict";
import {
  compareDecimalStrings,
  computeMarginLevelPercent,
  filterLivePositions,
  isNegativeDecimal,
  sumDecimalStrings,
} from "../src/composables/livePositionsFilter";
import type { LivePositions } from "../src/types/livePositions";
import type { Position } from "../src/types";

function makePosition(overrides: Partial<Position> & { ticket: number }): Position {
  return {
    symbol: "EURUSD",
    command: 0,
    digits: 5,
    lots: "0.10",
    open_time_wall: 1_700_000_000,
    open_price: "1.08000",
    current_price: "1.08100",
    profit: "10.00",
    commission: "0.00",
    swap: "0.00",
    taxes: "0.00",
    net_profit: "10.00",
    sl: "0",
    tp: "0",
    ...overrides,
  };
}

function makeView(items: Position[]): LivePositions {
  return {
    account_id: "acc-1",
    protocol: "mt4",
    currency: "USD",
    observed_to_ms: 1_733_536_800_123,
    sync_enabled: true,
    sync_state: "succeeded",
    stale: false,
    market_rest: false,
    total_count: items.length,
    floating_net_profit: sumDecimalStrings(items.map((item) => item.net_profit)),
    filtered_net_profit: sumDecimalStrings(items.map((item) => item.net_profit)),
    symbols: [...new Set(items.map((item) => item.symbol))].sort(),
    items,
  };
}

test("sumDecimalStrings preserves exact decimal precision without floating-point drift", () => {
  assert.equal(sumDecimalStrings([]), "0");
  assert.equal(sumDecimalStrings(["0.1", "0.2"]), "0.3");
  assert.equal(sumDecimalStrings(["-12.345", "12.345"]), "0");
  assert.equal(sumDecimalStrings(["1000000000000.005", "-0.004", "0.009"]), "1000000000000.01");
  assert.equal(sumDecimalStrings(["-1.20", "-0.80"]), "-2");
});

test("isNegativeDecimal and compareDecimalStrings handle zero and signs accurately", () => {
  assert.equal(isNegativeDecimal("-0.01"), true);
  assert.equal(isNegativeDecimal("-0.00"), false);
  assert.equal(isNegativeDecimal("0"), false);
  assert.equal(isNegativeDecimal("0.01"), false);
  assert.equal(compareDecimalStrings("-10.5", "-2.5"), -1);
  assert.equal(compareDecimalStrings("1.20", "1.2"), 0);
  assert.equal(compareDecimalStrings("2.01", "-0.01"), 1);
});

test("filterLivePositions filters locally by symbol, side, and lossOnly with deterministic sorting", () => {
  const view = makeView([
    makePosition({ ticket: 103, symbol: "EURUSD", command: 0, net_profit: "12.30" }),
    makePosition({ ticket: 101, symbol: "EURUSD", command: 1, net_profit: "-5.15" }),
    makePosition({ ticket: 102, symbol: "XAUUSD", command: 1, net_profit: "-5.15" }),
    makePosition({ ticket: 104, symbol: "XAUUSD", command: 0, net_profit: "-0.00" }),
    makePosition({ ticket: 105, symbol: "EURUSD", command: 1, net_profit: "-18.40" }),
  ]);

  // No filters -> identity reference
  const unfiltered = filterLivePositions(view, { symbol: "", side: "", lossOnly: false });
  assert.equal(unfiltered, view);

  // Symbol + side
  const eurSell = filterLivePositions(view, { symbol: "EURUSD", side: "sell", lossOnly: false });
  assert.deepEqual(eurSell.items.map((p) => p.ticket), [105, 101]);
  assert.equal(eurSell.filtered_net_profit, "-23.55");
  assert.equal(eurSell.total_count, 5);
  assert.deepEqual(eurSell.symbols, ["EURUSD", "XAUUSD"]);

  // Loss only excludes -0.00 and sorts ascending by net_profit then ticket
  const losses = filterLivePositions(view, { symbol: "", side: "", lossOnly: true });
  assert.deepEqual(losses.items.map((p) => p.ticket), [105, 101, 102]);
  assert.equal(losses.filtered_net_profit, "-28.7");
});

test("computeMarginLevelPercent calculates percentage accurately and guards zero margin", () => {
  assert.equal(computeMarginLevelPercent("1012.34", "50.00"), "2024.68");
  assert.equal(computeMarginLevelPercent("1000", "0.00"), null);
  assert.equal(computeMarginLevelPercent(null, "50.00"), null);
});
