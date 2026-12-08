<script setup lang="ts">
import { localizeMessage } from "../i18n";
import { useI18n } from "vue-i18n";
import { computed, ref, shallowRef, watch } from "vue";
import {
  Search,
  LoaderCircle,
  Check,
  ShieldCheck,
  ChevronLeft,
  Server as ServerIcon,
  Radar,
} from "@lucide/vue";
import { api } from "../api";
import { refreshAccounts } from "../state";
import { date } from "../format";
import type {
  DirectoryCandidate,
  DirectoryEndpointProbeResult,
  DirectoryProbeResult,
  DirectoryServerName,
  Server,
} from "../types";

const { t } = useI18n();

const props = defineProps<{ server?: Server; initialPlatform?: Server["protocol"] }>();
const emit = defineEmits<{ cancel: []; saved: []; selectMt5: [server: DirectoryServerName] }>();
const platform = ref<Server["protocol"]>(props.server?.protocol ?? props.initialPlatform ?? "mt4");
const query = ref(props.server?.server_name || "");
const results = shallowRef<(DirectoryCandidate | DirectoryServerName)[]>([]);
const selected = shallowRef<DirectoryCandidate>();
const endpointIndices = ref<number[]>([]);
const risk = ref(false);
const loading = ref(false);
const searched = ref(false);
const saving = ref(false);
const probing = ref(false);
const probeResults = ref<Record<number, DirectoryEndpointProbeResult>>({});
const probeSummary = ref<{
  total: number;
  reachable: number;
  unreachable: number;
  autoSelected: number;
} | null>(null);
const error = ref("");
const selectableReachableIndices = computed(() => {
  if (!selected.value) return [];
  return selected.value.endpoints
    .map((access, index) => ({ access, index, probe: probeResults.value[index] }))
    .filter((item) => item.probe?.ok && !registered(item.access))
    .sort((a, b) => (a.probe?.latency_ms ?? 0) - (b.probe?.latency_ms ?? 0))
    .map((item) => item.index);
});
const shown = computed(() =>
  props.server
    ? results.value.filter(
        (s) =>
          s.server_name.toLowerCase() ===
          props.server?.server_name.toLowerCase() &&
          s.broker_name.toLowerCase() === props.server?.broker_name.toLowerCase(),
      )
    : results.value,
);

watch(
  [query, platform],
  ([value, protocol], _old, cleanup) => {
    selected.value = undefined;
    results.value = [];
    probeResults.value = {};
    probeSummary.value = null;
    probing.value = false;
    searched.value = false;
    risk.value = false;
    error.value = "";
    loading.value = false;
    if (Array.from(value.trim()).length < 2) return;
    const controller = new AbortController();
    loading.value = true;
    const timer = window.setTimeout(async () => {
      try {
        const list = await api<(DirectoryCandidate | DirectoryServerName)[]>(
          `/server-directory?q=${encodeURIComponent(value.trim())}${protocol === "mt5" ? "&platform=mt5" : ""}`,
          "GET",
          undefined,
          controller.signal,
        );
        if (!controller.signal.aborted) {
          results.value = list;
          searched.value = true;
        }
      } catch (e) {
        if (!controller.signal.aborted) {
          error.value = (e as Error).message;
          searched.value = true;
        }
      } finally {
        if (!controller.signal.aborted) loading.value = false;
      }
    }, 350);
    cleanup(() => {
      window.clearTimeout(timer);
      controller.abort();
    });
  },
  { immediate: true },
);

function registered(access: DirectoryCandidate["endpoints"][number]) {
  return props.server?.endpoints.some(
    (e) => e.state !== "retired" && e.ip_address === access.ip_address && e.port === access.port,
  ) ?? false;
}

function choose(candidate: DirectoryCandidate | DirectoryServerName) {
  if (!("endpoints" in candidate) || !candidate.endpoints.length) {
    emit("selectMt5", candidate);
    return;
  }
  selected.value = candidate;
  probeResults.value = {};
  probeSummary.value = null;
  probing.value = false;
  const first = candidate.endpoints.findIndex((access) => !registered(access));
  endpointIndices.value = first < 0 ? [] : [first];
  risk.value = false;
  error.value = "";
}

function selectReachableEndpoints() {
  endpointIndices.value = [...selectableReachableIndices.value];
}

async function probeCandidates() {
  if (!selected.value || probing.value || saving.value) return;
  const candidate = selected.value;
  probing.value = true;
  error.value = "";
  try {
    const res = await api<DirectoryProbeResult>("/server-directory/probe", "POST", {
      candidate_id: candidate.id,
    });
    if (selected.value?.id !== candidate.id) return;
    const map: Record<number, DirectoryEndpointProbeResult> = {};
    let reachable = 0;
    for (const item of res.results) {
      map[item.index] = item;
      if (item.ok) reachable++;
    }
    probeResults.value = map;
    const autoIndices = candidate.endpoints
      .map((access, index) => ({ access, index, probe: map[index] }))
      .filter((item) => item.probe?.ok && !registered(item.access))
      .sort((a, b) => (a.probe?.latency_ms ?? 0) - (b.probe?.latency_ms ?? 0))
      .map((item) => item.index);
    endpointIndices.value = autoIndices;
    probeSummary.value = {
      total: res.results.length,
      reachable,
      unreachable: Math.max(0, res.results.length - reachable),
      autoSelected: autoIndices.length,
    };
  } catch (e) {
    if (selected.value?.id === candidate.id) {
      error.value = (e as Error).message;
    }
  } finally {
    if (selected.value?.id === candidate.id) {
      probing.value = false;
    }
  }
}

async function submit() {
  if (!selected.value || !endpointIndices.value.length || !risk.value || saving.value) return;
  saving.value = true;
  error.value = "";
  try {
    const path = props.server
      ? `/servers/${props.server.id}/discovered-endpoints`
      : "/servers/discovered";
    await api(path, "POST", {
      candidate_id: selected.value.id,
      endpoint_indices: [...endpointIndices.value].sort((a, b) => a - b),
      accept_risk: risk.value,
    });
    await refreshAccounts();
    emit("saved");
  } catch (e) {
    error.value = (e as Error).message;
  } finally {
    saving.value = false;
  }
}
</script>

<template>
  <form class="form-stack directory-form" @submit.prevent="submit">
    <p v-if="server" class="muted small">
      {{ t('directoryPicker.addEndpointsHelp', { server: server.server_name }) }}
    </p>
    <div v-else class="field">
      <label for="directory-platform">{{ t('mt5.platform') }}</label>
      <select id="directory-platform" v-model="platform" :disabled="saving">
        <option value="mt4">MT4</option>
        <option value="mt5">MT5</option>
      </select>
    </div>
    <div class="field">
      <label for="server-directory-search-input">{{ t('directoryPicker.searchBrokerOrServer') }}</label>
      <div class="directory-search">
        <Search :size="16" class="search-icon" />
        <input
          id="server-directory-search-input"
          v-model="query"
          type="search"
          :aria-label="t('directoryPicker.searchBrokerOrServer')"
          autocomplete="off"
          maxlength="80"
          :placeholder="t('directoryPicker.exampleDprimeIcMarketsOrAServerName')"
          :disabled="saving"
        />
        <LoaderCircle
          v-if="loading"
          :size="16"
          class="spin loading-icon"
        />
      </div>
      <small>{{ platform === 'mt5' ? t('directoryPicker.mt5SearchHelp') : t('directoryPicker.enterAtLeastCharactersToSearchMtServers') }}</small>
    </div>

    <template v-if="!selected">
      <div v-if="loading" class="directory-status" role="status">
        <LoaderCircle :size="18" class="spin" />{{ t('directoryPicker.searchingServerDirectory') }}
      </div>
      <div
        v-else-if="shown.length"
        class="directory-results"
        :aria-label="t('directoryPicker.serverSearchResults')"
      >
        <button
          v-for="candidate in shown"
          :key="'id' in candidate ? candidate.id : JSON.stringify([candidate.broker_name, candidate.server_name])"
          type="button"
          class="directory-result"
          :disabled="'endpoints' in candidate && !candidate.endpoints.length"
          :aria-label="t('directoryPicker.selectServer', { value1: candidate.server_name })"
          @click="choose(candidate)"
        >
          <span class="icon-box subtle"><ServerIcon :size="18" /></span
          ><span class="directory-result-name"
            ><strong>{{ candidate.server_name }}</strong
            ><small>{{ candidate.broker_name }}</small
            ><span v-if="'endpoints' in candidate" class="directory-result-meta">{{
              candidate.endpoints.length
                ? t('directoryPicker.candidateEndpoints', { value1: candidate.endpoints.length })
                : t('directoryPicker.noAvailableEndpointsReturnedByTheDirectory')
            }}</span></span
          ><span v-if="'demo' in candidate"
            class="badge"
            :class="candidate.demo ? 'badge-info' : 'badge-neutral'"
            >{{ candidate.demo ? t('directoryPicker.demo') : t('directoryPicker.live') }}</span
          >
        </button>
      </div>
      <div v-else-if="searched && !error" class="directory-empty">
        <Search :size="24" /><strong>{{ t('directoryPicker.noMatchingMtServers', { platform: platform.toUpperCase() }) }}</strong>
        <p>{{ t('directoryPicker.tryABrokerAbbreviationFormerNameOrFull') }}</p>
      </div>
      <div v-else-if="!error" class="directory-empty">
        <ServerIcon :size="26" /><strong>{{ t('directoryPicker.chooseABrokerAndServerToBegin') }}</strong>
        <p>{{ t('directoryPicker.candidateEndpointsAreRetrievedAndTheirSourceRecorded') }}</p>
      </div>
    </template>

    <template v-else>
      <div class="directory-selected">
        <button
          type="button"
          class="text-button"
          :disabled="saving"
          @click="
            selected = undefined;
            risk = false;
          "
        >
          <ChevronLeft :size="14" />{{ t('directoryPicker.chooseAgain') }}
        </button>
        <h3>{{ selected.server_name }}</h3>
        <p>{{ selected.broker_name }}</p>
        <span class="badge badge-good"
          ><Check :size="13" />{{ t('directoryPicker.retrievedEndpoints', { count: selected.endpoints.length }) }}</span
        >
      </div>
      <div class="directory-provenance">
        <ShieldCheck :size="18" />
        <div>
          <strong>{{ localizeMessage(selected.source_name) }}</strong>
          <p>
            {{ t('directoryPicker.sourceTimestamp', { time: date(selected.fetched_at_ms) }) }}
          </p>
        </div>
      </div>
      <div class="field">
        <div class="directory-endpoints-head">
          <strong>{{ t('directoryPicker.selectEndpoints') }}</strong>
          <div class="directory-probe-actions">
            <button
              type="button"
              class="btn directory-probe-btn"
              data-directory-probe-all
              :disabled="probing || saving"
              @click="probeCandidates"
            >
              <LoaderCircle v-if="probing" :size="14" class="spin" />
              <Radar v-else :size="14" />
              {{
                probing
                  ? t('settingsOverhaul.directoryProbing')
                  : t('settingsOverhaul.directoryProbeAll')
              }}
            </button>
            <button
              v-if="probeSummary && selectableReachableIndices.length > 0"
              type="button"
              class="btn directory-probe-btn"
              data-directory-select-reachable
              :disabled="probing || saving"
              @click="selectReachableEndpoints"
            >
              {{
                t('settingsOverhaul.directorySelectReachable', {
                  count: selectableReachableIndices.length,
                })
              }}
            </button>
          </div>
        </div>
        <p
          v-if="probeSummary"
          class="directory-probe-summary"
          :class="{ 'is-warn': probeSummary.reachable === 0 }"
          data-directory-probe-summary
          role="status"
        >
          {{
            t('settingsOverhaul.directoryProbeSummary', {
              total: probeSummary.total,
              reachable: probeSummary.reachable,
              unreachable: probeSummary.unreachable,
            })
          }}
          <template v-if="probeSummary.autoSelected > 0">
            {{
              t('settingsOverhaul.directoryProbeAutoSelected', {
                selected: probeSummary.autoSelected,
              })
            }}
          </template>
          <template v-else-if="probeSummary.reachable > 0">
            {{ t('settingsOverhaul.directoryProbeAllReachableRegistered') }}
          </template>
          <template v-else>
            {{ t('settingsOverhaul.directoryProbeNoneReachable') }}
          </template>
        </p>
        <label v-for="(access, index) in selected.endpoints" :key="index" class="checkbox-row">
          <input v-model="endpointIndices" type="checkbox" :value="index" :disabled="saving || probing || registered(access)" />
          <span class="directory-endpoint-row">
            <span>
              {{ t('directoryPicker.endpointOption', { number: index + 1, address: access.ip_address, port: access.port }) }}
            </span>
            <span class="directory-endpoint-meta">
              <small v-if="registered(access)">{{ t('directoryPicker.alreadyRegistered') }}</small>
              <span
                v-if="probeResults[index]"
                class="directory-probe-pill"
                :class="probeResults[index].ok ? 'is-ok' : 'is-fail'"
                :data-directory-probe-status="probeResults[index].ok ? 'ok' : 'fail'"
              >
                {{
                  probeResults[index].ok
                    ? t('settingsOverhaul.directoryProbeReachable', {
                        ms: probeResults[index].latency_ms,
                      })
                    : probeResults[index].error
                      ? t('settingsOverhaul.directoryProbeUnreachable', {
                          reason: localizeMessage(probeResults[index].error),
                        })
                      : t('settingsOverhaul.directoryProbeUnreachableShort')
                }}
              </span>
            </span>
          </span>
        </label>
      </div>
      <details class="directory-details">
        <summary>{{ t('directoryPicker.viewEndpointAndSource') }}</summary>
        <p class="small muted">{{ selected.source_url }}</p>
      </details>
      <label class="checkbox-row"
        ><input
          v-model="risk"
          type="checkbox"
          required
          :disabled="saving"
        /><span
          >{{ t('directoryPicker.iHaveCheckedTheBrokerAndServerAnd') }}<small
            >{{ t('directoryPicker.officialDirectoryAddressesDoNotProvideCryptographicServer') }}</small
          ></span
        ></label
      >
      <div class="dialog-actions">
        <button
          type="button"
          class="btn"
          :disabled="saving"
          @click="emit('cancel')"
        >
          {{ t('accountForm.cancel') }}
        </button>
        <button
          type="submit"
          class="btn btn-primary"
          :disabled="!risk || !endpointIndices.length || saving"
        >
          <LoaderCircle v-if="saving" class="spin" :size="16" />
          {{
            saving
              ? t('accountForm.saving')
              : server
                ? t('directoryPicker.confirmAddEndpoints')
                : t('directoryPicker.registerAndConfirmConnection')
          }}
        </button>
      </div>
      <p class="small muted directory-footer">
        {{ t('directoryPicker.registrationDoesNotLogInToATrading') }}
      </p>
    </template>
    <p v-if="error" class="error-message" role="alert">{{ localizeMessage(error) }}</p>
  </form>
</template>
