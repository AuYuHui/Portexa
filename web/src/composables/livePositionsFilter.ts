import type { Position } from "../types";
import type { LivePositions, LivePositionsFilter } from "../types/livePositions";

interface ParsedDecimal {
  negative: boolean;
  digits: string;
  scale: number;
}

function parseDecimal(value: string | null | undefined): ParsedDecimal | null {
  if (!value) return null;
  const trimmed = value.trim();
  const match = /^([+-]?)(\d+)(?:\.(\d+))?$/.exec(trimmed);
  if (!match) return null;
  const whole = match[2] || "0";
  const frac = match[3] || "";
  return {
    negative: match[1] === "-",
    digits: whole + frac,
    scale: frac.length,
  };
}

interface KeyedPosition {
  item: Position;
  profit: bigint | null;
}

const NON_ZERO_DIGIT_RE = /[1-9]/;

function toScaledBigInt(parsed: ParsedDecimal, targetScale: number): bigint {
  const shift = targetScale - parsed.scale;
  const raw = shift > 0 ? BigInt(parsed.digits + "0".repeat(shift)) : BigInt(parsed.digits);
  return parsed.negative && raw !== 0n ? -raw : raw;
}

function formatScaledBigInt(sum: bigint, scale: number): string {
  if (sum === 0n) return "0";
  const negative = sum < 0n;
  const abs = (negative ? -sum : sum).toString();
  if (scale === 0) return negative ? `-${abs}` : abs;
  const padded = abs.padStart(scale + 1, "0");
  const whole = padded.slice(0, padded.length - scale);
  const frac = padded.slice(padded.length - scale).replace(/0+$/, "");
  const sign = negative ? "-" : "";
  return frac ? `${sign}${whole}.${frac}` : `${sign}${whole}`;
}

function compareKeyedPosition(a: KeyedPosition, b: KeyedPosition): number {
  if (a.profit === null && b.profit === null) return a.item.ticket - b.item.ticket;
  if (a.profit === null) return -1;
  if (b.profit === null) return 1;
  if (a.profit < b.profit) return -1;
  if (a.profit > b.profit) return 1;
  return a.item.ticket - b.item.ticket;
}

export function isNegativeDecimal(value: string | null | undefined): boolean {
  const parsed = parseDecimal(value);
  if (!parsed || !parsed.negative) return false;
  return NON_ZERO_DIGIT_RE.test(parsed.digits);
}

export function compareDecimalStrings(a: string, b: string): number {
  const left = parseDecimal(a);
  const right = parseDecimal(b);
  if (!left && !right) return 0;
  if (!left) return -1;
  if (!right) return 1;
  const scale = Math.max(left.scale, right.scale);
  const diff = toScaledBigInt(left, scale) - toScaledBigInt(right, scale);
  return diff < 0n ? -1 : diff > 0n ? 1 : 0;
}

export function sumDecimalStrings(values: readonly string[]): string {
  const parsedList: ParsedDecimal[] = [];
  let maxScale = 0;
  for (const value of values) {
    const parsed = parseDecimal(value);
    if (!parsed) continue;
    parsedList.push(parsed);
    if (parsed.scale > maxScale) maxScale = parsed.scale;
  }
  if (!parsedList.length) return "0";
  let sum = 0n;
  for (const parsed of parsedList) {
    sum += toScaledBigInt(parsed, maxScale);
  }
  return formatScaledBigInt(sum, maxScale);
}

export function sortLivePositionItems(items: readonly Position[]): Position[] {
  const len = items.length;
  if (len <= 1) return [...items];

  const parsed: (ParsedDecimal | null)[] = new Array(len);
  let maxScale = 0;
  for (let i = 0; i < len; i++) {
    const p = parseDecimal(items[i]!.net_profit);
    parsed[i] = p;
    if (p && p.scale > maxScale) maxScale = p.scale;
  }

  const keyed: KeyedPosition[] = new Array(len);
  for (let i = 0; i < len; i++) {
    const p = parsed[i];
    keyed[i] = {
      item: items[i]!,
      profit: p ? toScaledBigInt(p, maxScale) : null,
    };
  }

  keyed.sort(compareKeyedPosition);

  const result: Position[] = new Array(len);
  for (let i = 0; i < len; i++) {
    result[i] = keyed[i]!.item;
  }
  return result;
}

export function filterLivePositionItems(
  items: readonly Position[],
  filter: LivePositionsFilter,
): { items: Position[]; filtered_net_profit: string } {
  const matched: Position[] = [];
  const parsedProfits: (ParsedDecimal | null)[] = [];
  let maxScale = 0;

  for (const position of items) {
    if (position.command !== 0 && position.command !== 1) continue;
    if (filter.symbol && position.symbol !== filter.symbol) continue;
    if (filter.side === "buy" && position.command !== 0) continue;
    if (filter.side === "sell" && position.command !== 1) continue;
    const parsed = parseDecimal(position.net_profit);
    if (filter.lossOnly && (!parsed || !parsed.negative || !NON_ZERO_DIGIT_RE.test(parsed.digits))) continue;
    matched.push(position);
    parsedProfits.push(parsed);
    if (parsed && parsed.scale > maxScale) maxScale = parsed.scale;
  }

  const len = matched.length;
  if (len === 0) {
    return { items: [], filtered_net_profit: "0" };
  }

  let sum = 0n;
  const keyed: KeyedPosition[] = new Array(len);
  for (let i = 0; i < len; i++) {
    const p = parsedProfits[i];
    const scaled = p ? toScaledBigInt(p, maxScale) : null;
    if (scaled !== null) sum += scaled;
    keyed[i] = { item: matched[i]!, profit: scaled };
  }

  if (len > 1) {
    keyed.sort(compareKeyedPosition);
  }

  const sortedItems: Position[] = new Array(len);
  for (let i = 0; i < len; i++) {
    sortedItems[i] = keyed[i]!.item;
  }

  return {
    items: sortedItems,
    filtered_net_profit: formatScaledBigInt(sum, maxScale),
  };
}

export function filterLivePositions(
  source: LivePositions,
  filter: LivePositionsFilter,
): LivePositions {
  if (source.observed_to_ms === null) return source;
  const hasFilter = Boolean(filter.symbol || filter.side || filter.lossOnly);
  if (!hasFilter) return source;

  const filtered = filterLivePositionItems(source.items, filter);
  return {
    ...source,
    items: filtered.items,
    filtered_net_profit: filtered.filtered_net_profit,
  };
}

export function computeMarginLevelPercent(
  equity: string | null | undefined,
  margin: string | null | undefined,
): string | null {
  const eq = parseDecimal(equity);
  const mg = parseDecimal(margin);
  if (!eq || !mg) return null;
  const mgInt = BigInt(mg.digits);
  if (mgInt === 0n) return null;
  const scale = Math.max(eq.scale, mg.scale);
  const eqScaled = toScaledBigInt(eq, scale);
  const mgScaled = toScaledBigInt(mg, scale);
  if (mgScaled <= 0n) return null;
  // Compute percentage with 2 decimal places: (eq * 10000) / mg rounded half-up.
  const negative = eqScaled < 0n;
  const absEq = negative ? -eqScaled : eqScaled;
  const numerator = absEq * 10_000n;
  const quotient = (numerator + mgScaled / 2n) / mgScaled;
  if (quotient === 0n) return "0.00";
  const digits = quotient.toString().padStart(3, "0");
  const whole = digits.slice(0, digits.length - 2);
  const frac = digits.slice(digits.length - 2);
  return `${negative ? "-" : ""}${whole}.${frac}`;
}
