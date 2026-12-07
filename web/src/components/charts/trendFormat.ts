import { t, locale } from "../../i18n";
import type { TrendEvent, TrendPoint } from "../../types/trends";

// Asia/Shanghai has been fixed UTC+8 without DST since 1992-01-01T00:00:00Z.
const SHANGHAI_OFFSET_MS = 8 * 60 * 60 * 1000;
const SHANGHAI_FIXED_UTC8_FROM_MS = 694_224_000_000;
const MAX_SAFE_DATE_MS = 8_640_000_000_000_000 - SHANGHAI_OFFSET_MS;
const trendDateFormatters: (Intl.DateTimeFormat | undefined)[] = [
  undefined,
  undefined,
  undefined,
  undefined,
];

function pad2(value: number): string {
  return value < 10 ? `0${value}` : `${value}`;
}

export function trendDate(stamp: number, compact = false): string {
  if (!stamp) return "—";
  const isEn = locale.value === "en";
  if (Number.isFinite(stamp) && stamp >= SHANGHAI_FIXED_UTC8_FROM_MS && stamp <= MAX_SAFE_DATE_MS) {
    const d = new Date(stamp + SHANGHAI_OFFSET_MS);
    const month = pad2(d.getUTCMonth() + 1);
    const day = pad2(d.getUTCDate());
    const hour = pad2(d.getUTCHours());
    const minute = pad2(d.getUTCMinutes());
    if (compact) {
      return isEn ? `${day}/${month}, ${hour}:${minute}` : `${month}/${day} ${hour}:${minute}`;
    }
    const year = d.getUTCFullYear();
    const second = pad2(d.getUTCSeconds());
    return isEn ? `${day}/${month}/${year}, ${hour}:${minute}:${second}` : `${year}/${month}/${day} ${hour}:${minute}:${second}`;
  }
  const idx = (isEn ? 2 : 0) | (compact ? 1 : 0);
  let formatter = trendDateFormatters[idx];
  if (!formatter) {
    formatter = new Intl.DateTimeFormat(isEn ? "en-GB" : "zh-CN", {
      timeZone: "Asia/Shanghai", month: "2-digit", day: "2-digit",
      hour: "2-digit", minute: "2-digit", hour12: false,
      ...(compact ? {} : { year: "numeric", second: "2-digit" }),
    });
    trendDateFormatters[idx] = formatter;
  }
  return formatter.format(stamp);
}

export function findNearestPointByTime<T extends { time_ms: number }>(
  points: readonly T[],
  stamp: number,
): T | undefined {
  const len = points.length;
  if (len === 0) return undefined;
  if (len === 1 || stamp <= points[0]!.time_ms) return points[0];

  let lo = 0;
  let hi = len - 1;
  while (lo < hi) {
    const mid = (lo + hi) >>> 1;
    if (points[mid]!.time_ms < stamp) {
      lo = mid + 1;
    } else {
      hi = mid;
    }
  }

  if (lo === 0) return points[0];
  const after = points[lo]!;
  const before = points[lo - 1]!;
  let bestIdx = Math.abs(before.time_ms - stamp) <= Math.abs(after.time_ms - stamp) ? lo - 1 : lo;
  const bestTime = points[bestIdx]!.time_ms;
  while (bestIdx > 0 && points[bestIdx - 1]!.time_ms === bestTime) {
    bestIdx -= 1;
  }
  return points[bestIdx];
}

export function pointQuality(point: TrendPoint): string {
  const reasons: Record<string, string> = {
    missing_samples: t("trend.missingSamples"),
    sampling_skew: t("trend.samplingSkew"),
    no_members: t("trend.noMembers"),
    unit_unconfirmed: t("trend.unitUnconfirmed"),
    unit_changed: t("trend.unitChanged"),
  };
  return point.reason ? reasons[point.reason] || t("trend.unavailable")
    : point.rest_carried ? t("collectionSettings.restPoint") : !point.cadence_known ? t("trend.cadenceUnknownPoint") : t("trend.completePoint");
}

export function eventName(event: TrendEvent): string {
  const names = {
    deposit: t("trend.deposit"), withdrawal: t("trend.withdrawal"),
    account_included: t("trend.accountIncluded"), account_removed: t("trend.accountRemoved"),
  };
  return names[event.kind];
}

// Conversion is confined to chart coordinates. Tooltips and tables retain the
// exact decimal strings, and no financial calculation uses these numbers.
export function chartAmount(value: string | null): number | null {
  if (value === null) return null;
  const number = Number(value);
  return Number.isFinite(number) && Math.abs(number) <= Number.MAX_SAFE_INTEGER ? number : null;
}
