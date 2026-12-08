<script setup lang="ts">
import { computed } from "vue";
import { useI18n } from "vue-i18n";
import { useQuery } from "@tanstack/vue-query";
import {
  HardDrive,
  Radio,
  ShieldAlert,
  RefreshCw,
  ArrowRight,
  CheckCircle2,
  AlertTriangle,
  LoaderCircle,
} from "@lucide/vue";
import { fetchSystemStatus } from "../../api";
import { date, failureLabel } from "../../format";
import { localizeMessage } from "../../i18n";
import { normalizeEndpointErrorCode } from "./settingsHelpers";
import {
  evaluateSystemOpsAlert,
  formatBytes,
} from "./opsWizardHelpers";

const { t } = useI18n();

const emit = defineEmits<{
  navigateAccess: [];
}>();

const {
  data: status,
  error,
  isPending,
  isFetching,
  refetch,
} = useQuery({
  queryKey: ["system-status"],
  queryFn: ({ signal }) => fetchSystemStatus(signal),
  refetchInterval: 15_000,
});

const alert = computed(() => evaluateSystemOpsAlert(status.value));

const severityBadgeClass = computed(() => {
  if (alert.value.severity === "danger") return "badge-danger";
  if (alert.value.severity === "warning") return "badge-warning";
  return "badge-good";
});

const severityLabel = computed(() => {
  if (alert.value.severity === "danger") {
    return t("settingsOverhaul.opsStatusDanger");
  }
  if (alert.value.severity === "warning") {
    return t("settingsOverhaul.opsStatusWarning");
  }
  return t("settingsOverhaul.opsStatusHealthy");
});

function formatCircuitError(code: string | null): string {
  if (!code) return "";
  return failureLabel(normalizeEndpointErrorCode(code)) || code;
}

function shortEndpointRef(endpointId: string): string {
  return endpointId.length > 8 ? endpointId.slice(0, 8) : endpointId;
}

function refreshStatus() {
  void refetch();
}
</script>

<template>
  <div class="ops-summary-card" data-ops-summary-card>
    <div class="ops-summary-header">
      <div class="ops-summary-title-group">
        <span class="icon-box subtle"><HardDrive :size="18" /></span>
        <div>
          <div class="ops-summary-title-row">
            <h3>{{ t("settingsOverhaul.opsCardTitle") }}</h3>
            <span v-if="status" class="badge" :class="severityBadgeClass">
              <CheckCircle2 v-if="alert.severity === 'healthy'" :size="12" />
              <AlertTriangle v-else :size="12" />
              {{ severityLabel }}
            </span>
          </div>
          <p class="muted small">{{ t("settingsOverhaul.opsCardSubtitle") }}</p>
        </div>
      </div>

      <div class="ops-summary-controls">
        <span v-if="status" class="muted small num">
          {{
            t("settingsOverhaul.opsCollectedAt", {
              time: date(status.collected_at_ms),
            })
          }}
        </span>
        <button
          type="button"
          class="btn btn-small"
          :disabled="isFetching"
          data-ops-refresh-btn
          @click="refreshStatus"
        >
          <RefreshCw :size="13" :class="{ spin: isFetching }" />
          {{
            isFetching
              ? t("settingsOverhaul.opsRefreshing")
              : t("settingsOverhaul.opsRefresh")
          }}
        </button>
      </div>
    </div>

    <div v-if="isPending && !status" class="ops-summary-loading" role="status">
      <LoaderCircle :size="16" class="spin" />
      <span>{{ t("settingsOverhaul.opsLoading") }}</span>
    </div>

    <p v-else-if="error" role="alert" class="notice notice-error ops-summary-error">
      {{ localizeMessage(error.message) }}
    </p>

    <template v-else-if="status">
      <div
        v-if="alert.hasEndpointIssue"
        class="ops-issue-banner"
        :class="{ 'is-danger': alert.openCircuitsCount > 0 }"
        role="status"
        data-ops-issue-banner
      >
        <div class="ops-issue-banner-main">
          <AlertTriangle :size="16" />
          <span>
            {{
              t("settingsOverhaul.opsAlertBanner", {
                open: alert.openCircuitsCount,
                degraded: alert.degradedEndpointsCount,
              })
            }}
          </span>
        </div>
        <button
          type="button"
          class="btn btn-small btn-primary"
          data-ops-jump-access
          @click="emit('navigateAccess')"
        >
          {{ t("settingsOverhaul.opsJumpToAccess") }}
          <ArrowRight :size="14" />
        </button>
      </div>

      <div class="ops-metrics-grid">
        <!-- Storage & Backups -->
        <div class="ops-metric-group">
          <div class="ops-metric-group-title">
            <HardDrive :size="15" />
            <span>{{ t("settingsOverhaul.opsStorageTitle") }}</span>
          </div>
          <dl class="ops-kv-list">
            <div class="ops-kv-row">
              <dt>{{ t("settingsOverhaul.opsSqliteSize") }}</dt>
              <dd class="num">{{ formatBytes(status.storage.sqlite_size_bytes) }}</dd>
            </div>
            <div class="ops-kv-row">
              <dt>{{ t("settingsOverhaul.opsWalSize") }}</dt>
              <dd class="num" :class="{ 'warning-text': alert.hasWalWarning }">
                {{ formatBytes(status.storage.wal_size_bytes) }}
              </dd>
            </div>
            <div class="ops-kv-row">
              <dt>{{ t("settingsOverhaul.opsJournalMode") }}</dt>
              <dd class="mono">{{ status.storage.journal_mode.toUpperCase() }}</dd>
            </div>
            <div class="ops-kv-row">
              <dt>{{ t("settingsOverhaul.opsBackupCount") }}</dt>
              <dd class="num">
                {{
                  t("settingsOverhaul.opsBackupCountValue", {
                    count: status.storage.backup_count,
                  })
                }}
              </dd>
            </div>
            <div class="ops-kv-row">
              <dt>{{ t("settingsOverhaul.opsLatestBackup") }}</dt>
              <dd class="num">
                {{
                  status.storage.latest_backup_at_ms
                    ? date(status.storage.latest_backup_at_ms)
                    : t("settingsOverhaul.opsLatestBackupNone")
                }}
              </dd>
            </div>
          </dl>
        </div>

        <!-- Persistent Streams -->
        <div class="ops-metric-group">
          <div class="ops-metric-group-title">
            <Radio :size="15" />
            <span>{{ t("settingsOverhaul.opsStreamsTitle") }}</span>
          </div>
          <dl class="ops-kv-list">
            <div class="ops-kv-row">
              <dt>{{ t("settingsOverhaul.opsActiveSessions") }}</dt>
              <dd class="num">{{ status.streams.active_sessions_count }}</dd>
            </div>
            <div class="ops-kv-row">
              <dt>{{ t("settingsOverhaul.opsConnectedAccounts") }}</dt>
              <dd class="num">{{ status.streams.connected_accounts_count }}</dd>
            </div>
            <div class="ops-kv-row">
              <dt>{{ t("settingsOverhaul.opsEnabledAccounts") }}</dt>
              <dd class="num">{{ status.streams.enabled_accounts_count }}</dd>
            </div>
          </dl>
        </div>

        <!-- Endpoints & Circuits -->
        <div class="ops-metric-group">
          <div class="ops-metric-group-title">
            <ShieldAlert :size="15" />
            <span>{{ t("settingsOverhaul.opsEndpointsTitle") }}</span>
          </div>
          <dl class="ops-kv-list">
            <div class="ops-kv-row">
              <dt>{{ t("settingsOverhaul.opsOpenCircuitsCount") }}</dt>
              <dd
                class="num"
                :class="status.endpoints.open_circuits_count > 0 ? 'negative' : 'positive'"
              >
                {{ status.endpoints.open_circuits_count }}
              </dd>
            </div>
            <div class="ops-kv-row">
              <dt>{{ t("settingsOverhaul.opsDegradedEndpointsCount") }}</dt>
              <dd
                class="num"
                :class="status.endpoints.degraded_endpoints_count > 0 ? 'warning-text' : 'positive'"
              >
                {{ status.endpoints.degraded_endpoints_count }}
              </dd>
            </div>
          </dl>
        </div>
      </div>

      <div
        v-if="status.endpoints.open_circuits.length"
        class="ops-circuits-box"
        data-ops-circuits-list
      >
        <div class="ops-circuits-heading">
          <strong>{{ t("settingsOverhaul.opsOpenCircuitsHeading") }}</strong>
          <span class="count-pill">{{ status.endpoints.open_circuits.length }}</span>
        </div>
        <div
          v-for="item in status.endpoints.open_circuits"
          :key="item.endpoint_id"
          class="ops-circuit-row"
        >
          <div class="ops-circuit-main">
            <strong>{{ item.server_name }}</strong>
            <span class="badge badge-neutral">{{ item.protocol.toUpperCase() }}</span>
            <span class="mono muted small">
              {{ t("settingsOverhaul.opsEndpointRef", { id: shortEndpointRef(item.endpoint_id) }) }}
            </span>
          </div>
          <div class="ops-circuit-meta num">
            <span class="negative">
              {{
                t("settingsOverhaul.endpointFailures", {
                  count: item.consecutive_failures,
                })
              }}
            </span>
            <span v-if="item.circuit_open_until_ms" class="muted">
              {{
                t("settingsOverhaul.endpointCircuitUntil", {
                  time: date(item.circuit_open_until_ms),
                })
              }}
            </span>
            <span v-if="item.last_error_code" class="badge badge-danger">
              {{ formatCircuitError(item.last_error_code) }}
            </span>
          </div>
        </div>
      </div>

      <div v-else-if="!alert.hasEndpointIssue" class="ops-circuits-ok">
        <CheckCircle2 :size="15" class="positive" />
        <span>{{ t("settingsOverhaul.opsAllEndpointsNormal") }}</span>
      </div>
    </template>
  </div>
</template>
