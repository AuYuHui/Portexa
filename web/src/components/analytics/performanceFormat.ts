import { t } from "../../i18n";
import { fundCategoryLabel } from "../../format";
import type { PerformanceMetric, PerformanceResult } from "../../types/analytics";

export function profitTone(value: string | null | undefined) {
  if (value == null) return "is-missing";
  if (/^-?0(?:\.0+)?$/.test(value)) return "is-flat";
  return value.startsWith("-") ? "is-negative" : "is-positive";
}

export function performanceReason(reason: string): string {
  const keys: Record<string, string> = {
    history_incomplete: t("analytics.reasonHistory"),
    time_unresolved: t("analytics.reasonTime"),
    unit_unconfirmed: t("analytics.reasonUnit"),
    unit_changed: t("analytics.reasonUnitChanged"),
    unclassified_funds: t("analytics.reasonFunds"),
    reconciliation_mismatch: t("analytics.reasonReconcile"),
    missing_start: t("analytics.reasonStart"),
    missing_end: t("analytics.reasonEnd"),
    missing_endpoints: t("analytics.reasonEndpoints"),
    insufficient_samples: t("analytics.reasonSamples"),
    missing_samples: t("analytics.reasonSamples"),
    sampling_gap: t("analytics.reasonGap"),
    boundary_event: t("analytics.reasonBoundary"),
    structural_mismatch: t("analytics.reasonStructure"),
    nonpositive_capital: t("analytics.reasonCapital"),
    return_chain_broken: t("analytics.reasonChain"),
    transfer_unresolved: t("analytics.reasonTransfer"),
    membership_unresolved: t("analytics.reasonMember"),
    no_members: t("analytics.reasonNoMembers"),
    sampling_skew: t("analytics.reasonSkew"),
    unknown_cadence: t("analytics.reasonCadence"),
  };
  return keys[reason] || t("analytics.unavailable");
}
export function performanceReasons(reasons: string[]): string {
  return [...new Set(reasons.map(performanceReason))].join(" · ");
}
export function performancePrimaryReason(reasons: string[]): string {
  return reasons.length ? performanceReason(reasons[0]!) : "";
}
export function hasVerifiedPerformanceSegments(result: PerformanceResult): boolean {
  return Boolean(
    result.verified_summary ||
      result.points.some((point) => point.net_profit !== null || point.return_pct !== null),
  );
}
export type PerformanceKpiKey = "net" | "return" | "realized" | "drawdown";
export type PerformanceKpiSource = "strict" | "verified-segments" | "unavailable";
export interface ResolvedPerformanceKpi {
  value: string | null;
  source: PerformanceKpiSource;
  metric: PerformanceMetric;
}
export function resolvePerformanceKpi(
  result: PerformanceResult,
  key: PerformanceKpiKey,
): ResolvedPerformanceKpi {
  const metric =
    key === "net"
      ? result.metrics.net_profit
      : key === "return"
        ? result.metrics.return_pct
        : key === "realized"
          ? result.metrics.realized
          : result.metrics.max_drawdown_pct;
  if (metric.value !== null) {
    return { value: metric.value, source: "strict", metric };
  }
  const verifiedValue =
    key === "net"
      ? result.verified_summary?.net_profit ?? null
      : key === "return"
        ? result.verified_summary?.return_pct ?? null
        : key === "realized"
          ? result.verified_summary?.realized ?? null
          : result.verified_summary?.max_drawdown_pct ?? null;
  if (verifiedValue !== null) {
    return { value: verifiedValue, source: "verified-segments", metric };
  }
  return { value: null, source: "unavailable", metric };
}
export function performanceEvent(kind: string): string {
  if (kind === "trade") return t("analytics.trade");
  if (kind === "trade_booking") return t("mt5.tradeBooking");
  if (kind === "credit") return t("trend.credit");
  if (kind === "membership_in") return t("trend.accountIncluded");
  if (kind === "membership_out") return t("trend.accountRemoved");
  return fundCategoryLabel(kind);
}
