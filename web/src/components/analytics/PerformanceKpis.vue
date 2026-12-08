<script setup lang="ts">
import { computed } from "vue";
import { useI18n } from "vue-i18n";
import { Wallet, TrendingUp, CircleCheck, Activity, Info } from "@lucide/vue";
import { signedMoney, percent, signedPercent, positive } from "../../format";
import type { PerformanceResult } from "../../types/analytics";
import {
  performancePrimaryReason,
  performanceReasons,
  resolvePerformanceKpi,
  type PerformanceKpiKey,
} from "./performanceFormat";
import { trendDate } from "../charts/trendFormat";

const props = defineProps<{ result: PerformanceResult }>();
const { t } = useI18n();
const verifiedSummary = computed(() => props.result.verified_summary);
const alignedStart = computed(() => Boolean(props.result.quality.aligned_start));

function statusLabel(key: PerformanceKpiKey, source: "strict" | "verified-segments" | "unavailable"): string {
  if (source === "unavailable") return t("analytics.insufficient");
  if (source === "verified-segments") return t("analyticsStatus.verifiedSegmentsEstimate");
  const isEstimate = key === "return" || key === "drawdown";
  if (alignedStart.value) {
    return isEstimate
      ? t("analyticsStatus.sampleEstimateFromFirst")
      : t("analyticsStatus.confirmedFromFirst");
  }
  return isEstimate ? t("analytics.sampleEstimate") : t("analytics.confirmedRange");
}

function cardNote(
  source: "strict" | "verified-segments" | "unavailable",
  reasons: string[],
): string {
  if (source === "verified-segments" && verifiedSummary.value) {
    const coverage = t("analyticsStatus.verifiedCoverageBrief", {
      covered: verifiedSummary.value.intervals,
      total: verifiedSummary.value.expected_intervals,
      segments: verifiedSummary.value.segments,
    });
    const primary = performancePrimaryReason(reasons);
    return primary ? `${coverage} · ${primary}` : coverage;
  }
  if (source === "unavailable" && reasons.length) {
    return performancePrimaryReason(reasons);
  }
  return "";
}

const cards = computed(() => {
  const definitions: {
    key: PerformanceKpiKey;
    label: string;
    icon: typeof Wallet;
    description: string;
    percentage: boolean;
  }[] = [
    {
      key: "net",
      label: t("analytics.netProfit"),
      icon: Wallet,
      description: t("analytics.netFormula"),
      percentage: false,
    },
    {
      key: "return",
      label: t("analytics.return"),
      icon: TrendingUp,
      description: t("analytics.returnFormula"),
      percentage: true,
    },
    {
      key: "realized",
      label: t("analytics.realized"),
      icon: CircleCheck,
      description: t("analytics.realizedFormula"),
      percentage: false,
    },
    {
      key: "drawdown",
      label: t("analytics.maxDrawdown"),
      icon: Activity,
      description: t("analytics.drawdownFormula"),
      percentage: true,
    },
  ];
  return definitions.map((def) => {
    const resolved = resolvePerformanceKpi(props.result, def.key);
    return {
      ...def,
      ...resolved,
      status: statusLabel(def.key, resolved.source),
      note: cardNote(resolved.source, resolved.metric.reasons),
      noteTitle: resolved.metric.reasons.length
        ? performanceReasons(resolved.metric.reasons)
        : undefined,
    };
  });
});
</script>

<template>
  <section class="performance-kpis" :aria-label="t('analytics.kpis')">
    <article
      v-for="card in cards"
      :key="card.key"
      class="performance-kpi"
      :class="{ 'performance-kpi-primary': card.key === 'net' }"
    >
      <div class="performance-kpi-label">
        <span>{{ card.label }}</span
        ><component :is="card.icon" :size="18" />
      </div>
      <div
        class="performance-kpi-value num"
        :class="{
          'is-loss': card.key === 'net' && card.value?.startsWith('-'),
          positive:
            card.key !== 'net' &&
            card.key !== 'drawdown' &&
            card.value &&
            positive(card.value),
          negative: card.key !== 'net' && card.value?.startsWith('-'),
        }"
        :data-kpi="card.key"
        :data-kpi-source="card.source"
      >
        {{
          card.key === "return"
            ? signedPercent(card.value)
            : card.percentage
              ? percent(card.value)
              : signedMoney(card.value)
        }}
        <small v-if="!card.percentage">{{ result.currency }}</small>
      </div>
      <div class="performance-kpi-status">
        <span
          class="performance-dot"
          :class="{ 'is-unavailable': card.source !== 'strict' }"
        />
        <span>{{ card.status }}</span>
      </div>
      <p v-if="card.note" class="performance-kpi-note" :title="card.noteTitle">
        {{ card.note }}
      </p>
      <details class="performance-kpi-explanation">
        <summary><Info :size="13" />{{ t("analytics.calculation") }}</summary>
        <p>{{ card.description }}</p>
        <p v-if="card.source === 'verified-segments' && verifiedSummary">
          {{
            verifiedSummary.from_ms && verifiedSummary.to_ms
              ? t("analyticsStatus.verifiedSegmentWindow", {
                  from: trendDate(verifiedSummary.from_ms),
                  to: trendDate(verifiedSummary.to_ms),
                  covered: verifiedSummary.intervals,
                  total: verifiedSummary.expected_intervals,
                  segments: verifiedSummary.segments,
                })
              : t("analyticsStatus.verifiedSummaryNotice", {
                  covered: verifiedSummary.intervals,
                  total: verifiedSummary.expected_intervals,
                  segments: verifiedSummary.segments,
                })
          }}
        </p>
        <p v-if="card.key === 'drawdown'">
          {{ t("analytics.currentDrawdown") }}
          {{ percent(result.metrics.current_drawdown_pct.value) }}<br />
          <template v-if="result.drawdown.peak_ms"
            >{{ t("analytics.peak") }} {{ trendDate(result.drawdown.peak_ms)
            }}<br />{{ t("analytics.trough") }}
            {{ trendDate(result.drawdown.trough_ms) }}<br />{{
              result.drawdown.recovered_ms
                ? `${t("analytics.recovered")} ${trendDate(result.drawdown.recovered_ms)}`
                : t("analytics.notRecovered")
            }}</template
          >
        </p>
        <p v-if="card.metric.reasons.length" class="warning-text">
          {{ performanceReasons(card.metric.reasons) }}
        </p>
      </details>
    </article>
  </section>
</template>
