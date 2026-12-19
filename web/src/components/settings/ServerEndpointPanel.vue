<script setup lang="ts">
import { computed, reactive, ref } from "vue";
import { useI18n } from "vue-i18n";
import {
  Plus,
  Server as ServerIcon,
  ShieldCheck,
  ArrowUpRight,
  Clock,
  Activity,
  AlertTriangle,
  Power,
  RotateCcw,
  LoaderCircle,
  CheckCircle2,
  XCircle,
  Users,
  UserPlus,
} from "@lucide/vue";
import { api } from "../../api";
import { date, failureLabel } from "../../format";
import { localizeMessage } from "../../i18n";
import { queryClient, refreshAccounts } from "../../state";
import type {
  Account,
  Endpoint,
  EndpointHealthStatus,
  EndpointProbeResult,
  Server,
} from "../../types";
import Modal from "../Modal.vue";
import {
  assessRetireImpact,
  endpointBoundCount,
  endpointHealthTone,
  evaluateServerRedundancy,
  normalizeEndpointErrorCode,
  resolveEndpointHealthStatus,
} from "./settingsHelpers";

const { t } = useI18n();

const props = defineProps<{
  servers?: Server[];
  accounts?: Account[];
  isPending: boolean;
}>();

const emit = defineEmits<{
  newServer: [];
  newAccount: [];
  connectAccount: [server: Server];
  addEndpoint: [server: Server];
  editTime: [server: Server];
  reviewEndpoint: [endpoint: Endpoint];
}>();

const probingIds = reactive<Record<string, boolean>>({});
const testingServers = reactive<Record<string, boolean>>({});
const testSummaries = reactive<Record<string, { total: number; reachable: number; failed: number } | undefined>>({});
const togglingIds = reactive<Record<string, boolean>>({});
const probeResults = reactive<Record<string, EndpointProbeResult | undefined>>(
  {},
);
const probeErrors = reactive<Record<string, string | undefined>>({});
const actionNotice = ref("");
const actionError = ref("");

const retireDialogOpen = ref(false);
const retireTarget = ref<{ server: Server; endpoint: Endpoint } | null>(null);

const serverCards = computed(() =>
  (props.servers ?? []).map((server) => ({
    server,
    testable: server.endpoints.filter((ep) => ep.state !== "retired"),
    redundancy: evaluateServerRedundancy(server, props.accounts),
    endpoints: server.endpoints.map((endpoint) => ({
      endpoint,
      health: resolveEndpointHealthStatus(endpoint),
      boundCount: endpointBoundCount(endpoint, props.accounts),
    })),
  })),
);

const retireImpact = computed(() => {
  if (!retireTarget.value) return null;
  return assessRetireImpact(
    retireTarget.value.server,
    retireTarget.value.endpoint,
    props.accounts,
  );
});

function healthLabel(status: EndpointHealthStatus): string {
  switch (status) {
    case "healthy":
      return t("settingsOverhaul.endpointHealthHealthy");
    case "degraded":
      return t("settingsOverhaul.endpointHealthDegraded");
    case "circuit_open":
      return t("settingsOverhaul.endpointHealthCircuitOpen");
    case "retired":
      return t("settings.retired");
    case "untested":
    default:
      return t("settingsOverhaul.endpointHealthUntested");
  }
}

function formatEndpointError(
  errorText: string | null | undefined,
  errorCode: string | null | undefined,
): string {
  if (errorText) return localizeMessage(errorText);
  if (errorCode) {
    return failureLabel(normalizeEndpointErrorCode(errorCode)) || errorCode;
  }
  return "";
}

function applyUpdatedEndpoint(updated: Endpoint | undefined) {
  if (!updated) return;
  testSummaries[updated.server_id] = undefined;
  const current = queryClient.getQueryData<Server[]>(["servers"]);
  if (!current) return;
  queryClient.setQueryData<Server[]>(
    ["servers"],
    current.map((server) => {
      if (!server.endpoints.some((ep) => ep.id === updated.id)) return server;
      return {
        ...server,
        endpoints: server.endpoints.map((ep) =>
          ep.id === updated.id ? { ...ep, ...updated } : ep,
        ),
        active_endpoints_count: undefined,
        healthy_endpoints_count: undefined,
      };
    }),
  );
}

async function probeEndpoint(endpoint: Endpoint, batch = false) {
  if (!batch) testSummaries[endpoint.server_id] = undefined;
  if (probingIds[endpoint.id]) return;
  probingIds[endpoint.id] = true;
  probeErrors[endpoint.id] = undefined;
  actionError.value = "";
  try {
    const result = await api<EndpointProbeResult>(
      `/endpoints/${endpoint.id}/probe`,
      "POST",
      {},
    );
    probeResults[endpoint.id] = result;
    applyUpdatedEndpoint(result.endpoint);
    if (!batch) await refreshAccounts();
    return result.ok;
  } catch (e) {
    probeResults[endpoint.id] = undefined;
    probeErrors[endpoint.id] = (e as Error).message;
  } finally {
    probingIds[endpoint.id] = false;
  }
}

async function testServer(server: Server, points: Endpoint[]) {
  if (testingServers[server.id] || !points.length) return;
  testingServers[server.id] = true;
  testSummaries[server.id] = undefined;
  const queue = [...points];
  let reachable = 0;
  const worker = async () => {
    while (queue.length) {
      const point = queue.shift();
      if (point && await probeEndpoint(point, true)) reachable++;
    }
  };
  try {
    await Promise.all(Array.from({ length: Math.min(4, points.length) }, worker));
    testSummaries[server.id] = {
      total: points.length,
      reachable,
      failed: points.length - reachable,
    };
    await refreshAccounts();
  } catch (e) {
    actionError.value = (e as Error).message;
  } finally {
    testingServers[server.id] = false;
  }
}

function requestRetire(server: Server, endpoint: Endpoint) {
  actionError.value = "";
  actionNotice.value = "";
  retireTarget.value = { server, endpoint };
  retireDialogOpen.value = true;
}

async function confirmRetire() {
  const target = retireTarget.value;
  if (!target || togglingIds[target.endpoint.id]) return;
  togglingIds[target.endpoint.id] = true;
  actionError.value = "";
  actionNotice.value = "";
  try {
    const updated = await api<Endpoint>(
      `/endpoints/${target.endpoint.id}/retire`,
      "POST",
      {},
    );
    applyUpdatedEndpoint(updated);
    retireDialogOpen.value = false;
    retireTarget.value = null;
    actionNotice.value = t("settingsOverhaul.retireDone", {
      revision: target.endpoint.revision,
    });
    await refreshAccounts();
  } catch (e) {
    actionError.value = (e as Error).message;
    retireDialogOpen.value = false;
  } finally {
    togglingIds[target.endpoint.id] = false;
  }
}

async function restoreEndpoint(endpoint: Endpoint) {
  if (togglingIds[endpoint.id]) return;
  togglingIds[endpoint.id] = true;
  actionError.value = "";
  actionNotice.value = "";
  try {
    const updated = await api<Endpoint>(
      `/endpoints/${endpoint.id}/restore`,
      "POST",
      {},
    );
    applyUpdatedEndpoint(updated);
    actionNotice.value = t("settingsOverhaul.restoreDone", {
      revision: endpoint.revision,
    });
    await refreshAccounts();
  } catch (e) {
    actionError.value = (e as Error).message;
  } finally {
    togglingIds[endpoint.id] = false;
  }
}
</script>

<template>
  <section class="panel">
    <div class="panel-heading">
      <div>
        <h2>
          {{ t("settings.trustedServers") }}
          <span class="count-pill">{{ servers?.length || 0 }}</span>
        </h2>
        <p class="muted small">
          {{ t("settings.credentialsAreSentOnlyToTheVerifiedEndpoint") }}
          {{ t("settingsOverhaul.quickActionsHint") }}
        </p>
      </div>
      <div class="server-card-actions">
        <button class="btn" type="button" @click="emit('newServer')">
          <Plus :size="16" />{{ t("settings.registerServer") }}
        </button>
        <button class="btn btn-primary" type="button" @click="emit('newAccount')">
          <Plus :size="16" />{{ t("overview.connectAccount") }}
        </button>
      </div>
    </div>

    <p v-if="actionNotice" role="status" class="notice notice-subtle" style="margin: 0 23px 16px">
      <CheckCircle2 :size="16" />{{ actionNotice }}
    </p>
    <p v-if="actionError" role="alert" class="notice notice-error" style="margin: 0 23px 16px">
      {{ localizeMessage(actionError) }}
    </p>

    <p v-if="isPending" class="empty-inline">{{ t("settings.loadingServers") }}</p>
    <div v-else-if="!serverCards.length" class="empty-server-box">
      <ServerIcon :size="32" class="empty-icon" />
      <p class="empty-title">{{ t("settings.noServerEndpointsRegisteredYet") }}</p>
      <p class="muted small">
        {{ t("settings.searchForABrokerOrServerToRetrieve") }}
      </p>
      <button class="btn btn-primary btn-inline" type="button" @click="emit('newServer')">
        <Plus :size="15" />{{ t("settings.registerYourFirstServer") }}
      </button>
    </div>

    <article
      v-for="{ server, redundancy, endpoints, testable } in serverCards"
      :key="server.id"
      class="server-card"
    >
      <div class="server-card-title">
        <span class="icon-box subtle"><ServerIcon :size="21" /></span>
        <div>
          <h3>{{ server.server_name }}</h3>
          <p class="muted small">
            {{ server.broker_name }} · {{ server.protocol.toUpperCase() }}
            <template v-if="server.protocol === 'mt4'">
              <span class="divider-dot">·</span>
              {{
                t("settings.serverTimeMode", {
                  zone: server.time_zone_verified
                    ? server.time_zone
                    : t("settings.calibratingTime"),
                  mode:
                    server.time_mode === "automatic"
                      ? t("settings.automaticDetection")
                      : server.time_mode === "calibrated"
                        ? t("settings.tradeTimeCalibration")
                        : server.time_zone_verified
                          ? t("settings.manualCorrection")
                          : t("settings.automatic"),
                })
              }}
            </template>
            <template v-else>
              ·
              {{
                server.time_zone_verified
                  ? server.time_zone
                  : t("mt5.timeZoneNeeded")
              }}
            </template>
          </p>
          <div class="server-card-meta-badges">
            <span
              class="badge"
              :class="
                redundancy.noHealthyEndpoint
                  ? 'badge-danger'
                  : redundancy.singlePointRisk
                    ? 'badge-warning'
                    : 'badge-good'
              "
            >
              <Activity :size="12" />
              {{
                t("settingsOverhaul.serverEndpointsSummary", {
                  healthy: redundancy.healthyCount,
                  active: redundancy.activeCount,
                  total: redundancy.totalCount,
                })
              }}
            </span>
            <span v-if="testSummaries[server.id]" role="status" class="small muted" data-test-summary>
              {{ t("settingsOverhaul.testSummary", testSummaries[server.id]!) }}
            </span>
          </div>
        </div>
        <div class="server-card-actions">
          <button
            type="button"
            class="btn btn-small"
            data-test-server
            :disabled="!testable.length || testingServers[server.id] || endpoints.some(({ endpoint }) => probingIds[endpoint.id] || togglingIds[endpoint.id])"
            :title="t('settingsOverhaul.testServerHelp')"
            @click="testServer(server, testable)"
          >
            <LoaderCircle v-if="testingServers[server.id]" :size="14" class="spin" />
            <Activity v-else :size="14" />
            {{ testingServers[server.id] ? t("settingsOverhaul.probingEndpoint") : t("settingsOverhaul.testServer") }}
          </button>
          <button
            v-if="typeof server.time_ruleset_id === 'string'"
            type="button"
            class="btn btn-small"
            :class="{ 'btn-highlight': !server.time_zone_verified }"
            @click="emit('editTime', server)"
          >
            <Clock :size="14" />
            {{ t("settings.serverTime") }}
            <span
              v-if="!server.time_zone_verified"
              class="badge-dot-warning"
              :title="t('account.timeZoneUnverified')"
            />
          </button>
          <button
            type="button"
            class="btn btn-small"
            @click="emit('addEndpoint', server)"
          >
            {{ t("settings.addEndpoint") }}
            <ArrowUpRight :size="14" />
          </button>
          <button
            type="button"
            class="btn btn-small btn-primary"
            :disabled="redundancy.activeCount === 0"
            :title="
              redundancy.activeCount === 0
                ? t('settingsOverhaul.serverCardConnectDisabledHint')
                : undefined
            "
            data-server-connect-account
            @click="emit('connectAccount', server)"
          >
            <UserPlus :size="14" />
            {{ t("settingsOverhaul.serverCardConnectAccount") }}
          </button>
        </div>
      </div>

      <div
        v-if="redundancy.singlePointRisk || redundancy.singlePointAccounts.length"
        class="spof-alert"
        :class="{ 'spof-alert-danger': redundancy.noHealthyEndpoint }"
        role="status"
        data-spof-warning
      >
        <AlertTriangle :size="16" />
        <div class="spof-alert-list">
          <span v-if="redundancy.noHealthyEndpoint">
            {{ t("settingsOverhaul.singlePointServerNone") }}
          </span>
          <span v-else-if="redundancy.singlePointRisk">
            {{
              t("settingsOverhaul.singlePointServerWarning", {
                count: redundancy.healthyCount,
              })
            }}
          </span>
          <span v-if="redundancy.singlePointAccounts.length">
            {{
              t("settingsOverhaul.singlePointAccountsWarning", {
                count: redundancy.singlePointAccounts.length,
                accounts: redundancy.singlePointAccounts.join(t("trendGap.listSeparator")),
              })
            }}
          </span>
        </div>
      </div>

      <details v-if="endpoints.length" class="server-endpoints" open>
        <summary>
          {{ t("settings.collectionPoints") }}
          <span class="count-pill">{{ endpoints.length }}</span>
        </summary>

        <div
          v-for="{ endpoint, health, boundCount } in endpoints"
          :key="endpoint.id"
          class="endpoint-row-rich"
          :class="{ 'endpoint-row-retired': endpoint.state === 'retired' }"
        >
          <div class="endpoint-row-main">
            <span class="revision">v{{ endpoint.revision }}</span>
            <div class="endpoint-row-info">
              <div class="endpoint-row-top">
                <div class="endpoint-address">
                  <strong class="mono">{{ endpoint.ip_address }}:{{ endpoint.port }}</strong>
                </div>
                <span class="badge" :class="`badge-${endpointHealthTone(health)}`">
                  {{ healthLabel(health) }}
                </span>
                <span
                  v-if="endpoint.state === 'reviewed' && endpoint.risk_accepted_at_ms"
                  class="badge badge-good"
                >
                  <ShieldCheck :size="12" />{{ t("settings.verified") }}
                </span>
              </div>

              <div class="endpoint-metrics num">
                <span class="endpoint-metric-item">
                  <Activity :size="12" />
                  {{
                    endpoint.last_latency_ms != null
                      ? t("settingsOverhaul.endpointLatency", { ms: endpoint.last_latency_ms })
                      : t("settingsOverhaul.endpointLatencyUnknown")
                  }}
                </span>
                <span class="endpoint-metric-item">
                  <Users :size="12" />
                  {{
                    t("settingsOverhaul.endpointBoundAccounts", {
                      count: boundCount,
                    })
                  }}
                </span>
                <span
                  v-if="(endpoint.consecutive_failures ?? 0) > 0"
                  class="endpoint-metric-item warning-text"
                >
                  {{
                    t("settingsOverhaul.endpointFailures", {
                      count: endpoint.consecutive_failures,
                    })
                  }}
                </span>
                <span
                  v-if="health === 'circuit_open' && endpoint.circuit_open_until_ms"
                  class="endpoint-metric-item negative"
                >
                  {{
                    t("settingsOverhaul.endpointCircuitUntil", {
                      time: date(endpoint.circuit_open_until_ms),
                    })
                  }}
                </span>
                <span v-if="endpoint.last_success_at_ms" class="endpoint-metric-item">
                  {{
                    t("settingsOverhaul.endpointLastSuccess", {
                      time: date(endpoint.last_success_at_ms),
                    })
                  }}
                </span>
                <span v-if="endpoint.last_failure_at_ms" class="endpoint-metric-item">
                  {{
                    t("settingsOverhaul.endpointLastFailure", {
                      time: date(endpoint.last_failure_at_ms),
                    })
                  }}
                </span>
              </div>

              <small class="muted">
                {{
                  endpoint.state === "retired"
                    ? t("settings.retiredCredentialsCanNoLongerBeSent")
                    : endpoint.risk_accepted_at_ms
                      ? t("settings.riskAccepted", {
                          value1: date(endpoint.risk_accepted_at_ms),
                        })
                      : t("settings.independentVerificationAndAcceptanceOfRemainingRiskAre")
                }}
              </small>
            </div>

            <div class="endpoint-row-actions">
              <button
                v-if="endpoint.state !== 'retired'"
                type="button"
                class="btn btn-small"
                :disabled="testingServers[server.id] || probingIds[endpoint.id] || togglingIds[endpoint.id]"
                @click="probeEndpoint(endpoint)"
              >
                <LoaderCircle
                  v-if="probingIds[endpoint.id]"
                  :size="13"
                  class="spin"
                />
                <Activity v-else :size="13" />
                {{
                  probingIds[endpoint.id]
                    ? t("settingsOverhaul.probingEndpoint")
                    : t("settingsOverhaul.probeEndpoint")
                }}
              </button>

              <button
                v-if="endpoint.state !== 'retired' && !(endpoint.state === 'reviewed' && endpoint.risk_accepted_at_ms)"
                type="button"
                class="btn btn-small btn-primary"
                @click="emit('reviewEndpoint', endpoint)"
              >
                {{ t("settings.verifyEndpoint") }}
              </button>

              <button
                v-if="endpoint.state !== 'retired'"
                type="button"
                class="btn btn-small"
                :disabled="testingServers[server.id] || probingIds[endpoint.id] || togglingIds[endpoint.id]"
                @click="requestRetire(server, endpoint)"
              >
                <LoaderCircle
                  v-if="togglingIds[endpoint.id]"
                  :size="13"
                  class="spin"
                />
                <Power v-else :size="13" />
                {{
                  togglingIds[endpoint.id]
                    ? t("settingsOverhaul.retiringEndpoint")
                    : t("settingsOverhaul.retireEndpoint")
                }}
              </button>

              <button
                v-else
                type="button"
                class="btn btn-small"
                :disabled="testingServers[server.id] || probingIds[endpoint.id] || togglingIds[endpoint.id]"
                @click="restoreEndpoint(endpoint)"
              >
                <LoaderCircle
                  v-if="togglingIds[endpoint.id]"
                  :size="13"
                  class="spin"
                />
                <RotateCcw v-else :size="13" />
                {{
                  togglingIds[endpoint.id]
                    ? t("settingsOverhaul.restoringEndpoint")
                    : t("settingsOverhaul.restoreEndpoint")
                }}
              </button>
            </div>
          </div>

          <div
            v-if="endpoint.last_error || endpoint.last_error_code"
            class="endpoint-error-line"
          >
            {{
              t("settingsOverhaul.endpointLastError", {
                message: formatEndpointError(
                  endpoint.last_error,
                  endpoint.last_error_code,
                ),
              })
            }}
          </div>

          <div
            v-if="probeResults[endpoint.id]"
            class="endpoint-probe-feedback"
            :class="probeResults[endpoint.id]?.ok ? 'is-ok' : 'is-fail'"
            role="status"
          >
            <CheckCircle2 v-if="probeResults[endpoint.id]?.ok" :size="14" />
            <XCircle v-else :size="14" />
            <span v-if="probeResults[endpoint.id]?.ok">
              {{
                t("settingsOverhaul.probeSuccess", {
                  ms: probeResults[endpoint.id]?.latency_ms,
                })
              }}
            </span>
            <span v-else>
              {{
                t("settingsOverhaul.probeFailed", {
                  message: formatEndpointError(
                    probeResults[endpoint.id]?.error,
                    probeResults[endpoint.id]?.error_code,
                  ),
                })
              }}
            </span>
          </div>

          <div
            v-else-if="probeErrors[endpoint.id]"
            class="endpoint-probe-feedback is-fail"
            role="alert"
          >
            <XCircle :size="14" />
            <span>
              {{
                t("settingsOverhaul.probeFailed", {
                  message: localizeMessage(probeErrors[endpoint.id]),
                })
              }}
            </span>
          </div>
        </div>
      </details>
    </article>

    <Modal
      v-model:open="retireDialogOpen"
      :title="t('settingsOverhaul.retireModalTitle')"
      :description="t('settingsOverhaul.retireModalDescription')"
    >
      <div v-if="retireTarget" class="form-stack">
        <div class="endpoint-summary num">
          {{ retireTarget.server.server_name }} · v{{ retireTarget.endpoint.revision }}
          <strong class="mono">{{ retireTarget.endpoint.ip_address }}:{{ retireTarget.endpoint.port }}</strong>
        </div>

        <div
          v-if="retireImpact && retireImpact.boundAccounts > 0"
          class="notice notice-warning"
        >
          <AlertTriangle :size="18" />
          <span>
            {{
              t("settingsOverhaul.retireWarningBound", {
                count: retireImpact.boundAccounts,
              })
            }}
          </span>
        </div>

        <div
          v-if="retireImpact && retireImpact.causesSinglePoint"
          class="notice notice-error"
        >
          <AlertTriangle :size="18" />
          <span>
            {{
              t("settingsOverhaul.retireWarningSinglePoint", {
                server: retireTarget.server.server_name,
              })
            }}
          </span>
        </div>

        <div class="dialog-actions">
          <button
            type="button"
            class="btn"
            :disabled="Boolean(togglingIds[retireTarget.endpoint.id])"
            @click="retireDialogOpen = false"
          >
            {{ t("accountForm.cancel") }}
          </button>
          <button
            type="button"
            class="btn btn-danger"
            :disabled="Boolean(togglingIds[retireTarget.endpoint.id])"
            @click="confirmRetire"
          >
            <LoaderCircle
              v-if="togglingIds[retireTarget.endpoint.id]"
              :size="14"
              class="spin"
            />
            <Power v-else :size="14" />
            {{
              togglingIds[retireTarget.endpoint.id]
                ? t("settingsOverhaul.retiringEndpoint")
                : t("settingsOverhaul.retireConfirmButton")
            }}
          </button>
        </div>
      </div>
    </Modal>
  </section>
</template>
