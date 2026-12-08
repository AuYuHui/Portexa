<script setup lang="ts">
import { localizeMessage } from "../i18n";
import { useI18n } from "vue-i18n";
import { computed, ref, watch } from "vue";
import { RouterLink, useRoute, useRouter } from "vue-router";
import { useQuery } from "@tanstack/vue-query";
import {
  ArrowLeft,
  RefreshCw,
  Settings2,
  Pause,
  Play,
  Info,
  AlertTriangle,
  Trash2,
} from "@lucide/vue";
import { api } from "../api";
import { queryClient, refreshAccounts } from "../state";
import {
  money,
  signedMoney,
  date,
  failureLabel,
  positive,
  marginLevel,
  isFullyHedged,
} from "../format";
import type { Detail, Snapshot } from "../types";
import { useLivePositionsStream } from "../composables/useLivePositionsStream";
import { computeMarginLevelPercent } from "../composables/livePositionsFilter";
import LiveStreamBadge from "../components/LiveStreamBadge.vue";
import StatusBadge from "../components/StatusBadge.vue";
import Modal from "../components/Modal.vue";
import AccountForm from "../components/AccountForm.vue";
import PositionTable from "../components/PositionTable.vue";
import DailySummary from "../components/DailySummary.vue";
import FundingSummary from "../components/FundingSummary.vue";
import DealHistory from "../components/DealHistory.vue";
import EquityTrend from "../components/charts/EquityTrend.vue";
import StrategyCard from "../components/StrategyCard.vue";

const { t } = useI18n();
const route = useRoute();
const router = useRouter();
const id = computed(() => String(route.params.id));
const sort = ref("ticket");
const streamEnabled = ref(false);
const {
  data: liveData,
  items: liveItems,
  connectionState: liveState,
  transport: liveTransport,
  reconnect: reconnectLive,
} = useLivePositionsStream({
  accountId: id,
  enabled: streamEnabled,
});
const { data, error, isPending } = useQuery({
  queryKey: ["account", id, sort],
  queryFn: () => api<Detail>(`/accounts/${id.value}?sort=${sort.value}`),
  refetchInterval: () => (liveState.value === "live" ? 30_000 : 10_000),
});
watch(
  () => Boolean(data.value),
  (ready) => {
    streamEnabled.value = ready;
  },
  { immediate: true },
);
watch(
  () => liveData.value?.observed_to_ms ?? null,
  (observed) => {
    if (observed && data.value && !data.value.account.snapshot) {
      void queryClient.invalidateQueries({ queryKey: ["account", id.value] });
      void queryClient.invalidateQueries({ queryKey: ["snapshots", id.value] });
    }
  },
);
const { data: snapshots, error: snapshotsError } = useQuery({
  queryKey: ["snapshots", id],
  queryFn: () => api<Snapshot[]>(`/accounts/${id.value}/snapshots?limit=10`),
  refetchInterval: () => (liveState.value === "live" ? 30_000 : 10_000),
});
const tab = ref("positions");
const open = ref(false);
const busy = ref(false);
const deleteOpen = ref(false);
const deleting = ref(false);
const deleteError = ref("");
const actionError = ref("");
const message = ref<string | (() => string)>("");
watch(id, () => {
  tab.value = "positions";
  deleteOpen.value = false;
  deleteError.value = "";
});
const activeLive = computed(() => {
  const live = liveData.value;
  if (!live || live.account_id !== id.value) return null;
  return live;
});
const liveAccount = computed(() => {
  const base = data.value?.account;
  if (!base) return null;
  const live = activeLive.value;
  if (!live) return base;
  return {
    ...base,
    sync_enabled: live.sync_enabled,
    sync_state: live.sync_state,
    stale: live.stale,
    market_rest: live.market_rest,
  };
});
const showDetailSyncBadge = computed(() => {
  const acct = liveAccount.value;
  if (!acct) return false;
  if (liveState.value === "market_rest" && acct.market_rest && !acct.stale && acct.sync_state === "succeeded") {
    return false;
  }
  if (liveState.value === "paused" && acct.sync_state === "paused" && !acct.stale) {
    return false;
  }
  return true;
});
const current = computed<Snapshot | null>(() => {
  const base = data.value?.account.snapshot ?? null;
  const live = activeLive.value;
  if (!base || !live || live.observed_to_ms === null || live.observed_to_ms < base.observed_to_ms) {
    return base;
  }
  const balance = live.balance ?? base.balance;
  const credit = live.credit ?? base.credit;
  const equity = live.equity ?? base.equity;
  const floatingNetProfit = live.floating_net_profit ?? base.floating_net_profit;
  const margin = live.margin !== undefined ? live.margin : base.margin;
  const marginAvailable = live.margin !== undefined ? live.margin !== null : base.margin_available;
  const nextMarginLevel =
    equity === base.equity && margin === base.margin
      ? base.margin_level
      : marginAvailable
        ? computeMarginLevelPercent(equity, margin)
        : null;
  return {
    ...base,
    observed_to_ms: live.observed_to_ms,
    balance,
    credit,
    equity,
    floating_net_profit: floatingNetProfit,
    margin,
    margin_available: marginAvailable,
    margin_level: nextMarginLevel,
  };
});
const sortedLiveItems = computed(() => {
  const list = liveItems.value;
  if (list.length <= 1) return list;
  return [...list].sort((a, b) =>
    sort.value === "open_time_wall"
      ? a.open_time_wall - b.open_time_wall || a.ticket - b.ticket
      : a.ticket - b.ticket,
  );
});
const openPositions = computed(() => {
  const live = activeLive.value;
  const baseObserved = data.value?.account.snapshot?.observed_to_ms ?? 0;
  if (live && live.observed_to_ms !== null && live.observed_to_ms >= baseObserved) {
    return sortedLiveItems.value;
  }
  return data.value?.positions.filter((p) => p.command <= 1) || [];
});
const hasOpenPositions = computed(() => openPositions.value.length > 0);
const hedgedZeroMargin = computed(() =>
  isFullyHedged(current.value, hasOpenPositions.value),
);
const pendingPositions = computed(
  () => data.value?.positions.filter((p) => p.command >= 2) || [],
);
const positions = computed(() =>
  tab.value === "positions" ? openPositions.value : pendingPositions.value,
);
async function requestSync() {
  busy.value = true;
  actionError.value = "";
  message.value = "";
  try {
    await api(`/accounts/${id.value}/sync`, "POST");
    message.value = () => t('account.snapshotCollectionQueued');
    await refreshAccounts();
  } catch (e) {
    actionError.value = (e as Error).message;
  } finally {
    busy.value = false;
  }
}
async function toggleSync() {
  if (!data.value) return;
  busy.value = true;
  actionError.value = "";
  message.value = "";
  try {
    await api(`/accounts/${id.value}`, "PATCH", {
      config_version: data.value.account.config_version,
      sync_enabled: !data.value.account.sync_enabled,
    });
    await refreshAccounts();
  } catch (e) {
    actionError.value = (e as Error).message;
  } finally {
    busy.value = false;
  }
}
function showDeleteConfirmation() {
  deleteError.value = "";
  deleteOpen.value = true;
}
async function deleteAccount() {
  if (deleting.value) return;
  const accountID = id.value;
  deleting.value = true;
  deleteError.value = "";
  try {
    await api(`/accounts/${accountID}`, "DELETE");
    deleteOpen.value = false;
    if (id.value === accountID) await router.replace("/");
    queryClient.removeQueries({
      predicate: (query) => query.queryKey[1] === accountID &&
        ["account", "snapshots", "funds", "deals", "equity-history", "live-positions", "order-history", "strategy"].includes(String(query.queryKey[0])),
    });
    await Promise.all([
      refreshAccounts(),
      queryClient.invalidateQueries({ queryKey: ["collection-settings"] }),
    ]);
  } catch (e) {
    deleteError.value = (e as Error).message;
  } finally {
    deleting.value = false;
  }
}
</script>
<template>
  <div class="page-content">
    <RouterLink to="/" class="back-link"
      ><ArrowLeft :size="16" />{{ t('account.allAccounts') }}</RouterLink
    >
    <p v-if="error" class="notice notice-error" role="alert">
      {{ localizeMessage(error.message) }}
    </p>
    <p v-if="isPending" class="empty-inline">{{ t('account.loadingAccount') }}</p>
    <template v-if="data">
      <div class="page-title detail-title">
        <div>
          <span class="eyebrow">ACCOUNT DETAIL</span>
          <h1>{{ data.account.label }}<span class="title-dot">.</span></h1>
          <p class="muted num">
            {{ data.account.login }} <span class="divider-dot">/</span>
            {{ data.account.broker_name }} <span class="divider-dot">/</span>
            {{ data.account.server_name }} · {{ data.account.protocol.toUpperCase() }}
          </p>
          <div class="account-order-links">
            <RouterLink :to="{ path: '/positions', query: { account: id } }" class="text-button">{{ t('orders.viewPositions') }}</RouterLink>
            <RouterLink :to="{ path: '/order-history', query: { account: id } }" class="text-button">{{ t('orders.viewHistory') }}</RouterLink>
          </div>
        </div>
        <div class="page-actions">
          <button class="btn" :disabled="busy || deleting" @click="showDeleteConfirmation">
            <Trash2 :size="16" />{{ t('account.deleteAccount') }}
          </button>
          <button class="btn" :disabled="busy" @click="open = true">
            <Settings2 :size="16" />{{ t('account.accountSettings') }}</button
          ><button class="btn" :disabled="busy" @click="toggleSync">
            <Pause v-if="data.account.sync_enabled" :size="16" /><Play
              v-else
              :size="16"
            />{{ data.account.sync_enabled ? t('account.pauseCollection') : t('account.resumeCollection') }}</button
          ><button
            class="btn btn-primary"
            :disabled="busy || !data.account.sync_enabled"
            @click="requestSync"
          >
            <RefreshCw :size="16" :class="{ spin: busy }" />{{ t('account.collectNow') }}
          </button>
        </div>
      </div>
      <p v-if="actionError" role="alert" class="notice notice-error">
        {{ localizeMessage(actionError) }}
      </p>
      <p v-if="message" role="status" class="notice notice-subtle">
        {{ localizeMessage(message) }}
      </p>
      <div class="detail-status">
        <LiveStreamBadge :state="liveState" :transport="liveTransport" />
        <StatusBadge
          v-if="showDetailSyncBadge && liveAccount"
          :state="liveAccount.sync_state"
          :stale="liveAccount.stale"
          :rest="liveAccount.market_rest"
        />
        <button
          v-if="liveState === 'reconnecting' || (liveState === 'degraded' && liveTransport === 'polling')"
          type="button"
          class="text-button"
          @click="reconnectLive"
        >
          {{ t("livePositions.reconnect") }}
        </button><span class="muted small">{{
          current
            ? t('account.latestSample', { value1: date(current.observed_from_ms), value2: date(current.observed_to_ms) })
            : t('account.noCompleteSnapshotYetFundsAndPositionsAre')
        }}</span
        >
        <span v-if="data.account.last_collection_revision" class="muted small">
          {{ t('account.lastCollectionEndpoint', { revision: data.account.last_collection_revision }) }}
        </span>
        <span class="unit-label"
          >{{
            current?.native_currency ||
            data.account.confirmed_currency ||
            t('account.unitUnconfirmed')
          }}
          ·
          {{ data.account.unit_confirmed ? t('account.unitConfirmed') : t('account.conversionUnconfirmed') }}</span
        >
      </div>
      <div
        v-if="
          data.account.last_run?.error_code &&
          data.account.last_run.state !== 'succeeded'
        "
        class="notice notice-warning"
      >
        <AlertTriangle :size="17" />
        <p>
          {{ failureLabel(data.account.last_run.error_code)
          }}{{
            data.account.last_run.raw_status !== null
              ? t('account.serverStatusThisDoesNotEstablishAPassword', { value1: data.account.last_run.raw_status })
              : ""
          }} {{ current ? t('account.showingTheLastCompleteSnapshot') : t('account.waitingForTheFirstCompleteSnapshot') }}
        </p>
      </div>
      <section class="summary-grid detail-metrics">
        <article class="summary-card">
          <div class="card-label">
            {{ data.account.protocol === 'mt5' ? t('mt5.estimatedEquity') : t('account.accountEquity') }}
            <span class="badge badge-neutral">{{
              current?.native_currency || t('account.nativeCurrency')
            }}</span>
          </div>
          <div class="metric-value num">
            {{ money(current?.equity) }}
            <small v-if="current?.native_currency">{{
              current.native_currency
            }}</small>
          </div>
          <p class="metric-note">{{ data.account.protocol === 'mt5' ? t('mt5.estimatedEquityBasis') : t('account.includesCreditFollowingTheSdkDefinition') }}</p>
        </article>
        <article class="summary-card">
          <div class="card-label">{{ t('account.balanceCredit') }}</div>
          <div class="metric-value num">
            {{ money(current?.balance) }}
            <small v-if="current?.native_currency">{{
              current.native_currency
            }}</small>
          </div>
          <p class="metric-note num">
            {{ t('account.credit') }} {{ money(current?.credit) }}
            {{ current?.native_currency || "" }}
          </p>
        </article>
        <article class="summary-card">
          <div class="card-label">{{ t('account.floatingNetPL') }}</div>
          <div
            class="metric-value num"
            :class="{
              positive: current && positive(current.floating_net_profit),
              negative: current && !positive(current.floating_net_profit),
            }"
          >
            {{ signedMoney(current?.floating_net_profit) }}
            <small v-if="current?.native_currency">{{
              current.native_currency
            }}</small>
          </div>
          <p class="metric-note">{{ t('account.openBuySellPositionsIncludingReportedFees') }}</p>
        </article>
        <article class="summary-card">
          <div
            class="card-label"
            :title="
              hedgedZeroMargin
                ? t('marginDisplay.fullyHedgedTooltip')
                : t('account.accountEquityUsedMargin')
            "
          >
            {{ t('account.marginLevel') }}
          </div>
          <div
            class="metric-value num"
            :title="
              hedgedZeroMargin
                ? t('marginDisplay.fullyHedgedTooltip')
                : undefined
            "
          >
            {{ marginLevel(current, hasOpenPositions) }}
          </div>
          <p class="metric-note">
            {{
              current?.margin_available
                ? hedgedZeroMargin
                  ? t('marginDisplay.usedMarginHedged', { value1: money(current.margin), value2: current.native_currency })
                  : t('account.usedMargin', { value1: money(current.margin), value2: current.native_currency })
                : t('account.marginDataUnavailable')
            }}
            <span v-if="current?.leverage"> · {{ t('account.leverage', { value: current.leverage }) }}</span>
          </p>
        </article>
      </section>
      <EquityTrend :account-id="id" />
      <p v-if="data.account.protocol === 'mt5' && data.account.daily.state === 'time_zone_unconfirmed'" class="notice notice-subtle">
        {{ t("mt5.timeRequired") }}
        <RouterLink to="/settings" class="text-button">{{ t("settings.connectionsSettings") }}</RouterLink>
      </p>
      <DailySummary v-if="data.account.daily" :account="data.account" />
      <FundingSummary v-if="data.account.funding" :account="data.account" />
      <StrategyCard :account-id="id" />
      <section class="panel">
        <div class="panel-heading">
          <div class="tabs" :aria-label="t('account.orderType')">
            <button
              :class="{ active: tab === 'positions' }"
              @click="tab = 'positions'"
            >
              {{ t('account.openPositions') }}
              <span>{{ openPositions.length }}</span></button
            ><button
              :class="{ active: tab === 'pending' }"
              @click="tab = 'pending'"
            >
              {{ t('account.pendingOrders') }}
              <span>{{ pendingPositions.length }}</span>
            </button>
          </div>
          <label class="sort-label"
            >{{ t('account.sort') }}<select v-model="sort" :aria-label="t('account.orderSorting')">
              <option value="ticket">{{ t('account.ticket') }}</option>
              <option value="open_time_wall">{{ t('account.serverOpenTime') }}</option>
            </select></label
          >
        </div>
        <PositionTable
          v-if="current"
          :key="`${id}:${tab}`"
          :positions="positions"
        />
        <p v-else class="empty-inline">
          {{ t('account.noCompleteSnapshotYetMissingPositionsDoNot') }}
        </p>
        <div class="panel-footer">
          <span
            ><Info :size="14" />{{ t('account.openTimesUseTheServerWallClock') }} {{
              data.server_time_status === "verified"
                ? `(${data.account.daily.time_zone})`
                : t('account.timeZoneUnverified')
            }}</span
          ><span>{{ t('account.amountsShownInNativeCurrency') }}</span>
        </div>
      </section>
      <div class="account-tables-grid">
        <DealHistory v-if="data.account.protocol === 'mt5'" :account-id="id" :has-snapshot="!!current" />
        <section class="panel snapshot-panel">
          <div class="panel-heading">
            <div>
              <h2>{{ t('account.recentSuccessfulSnapshots') }}</h2>
              <p class="muted small">
                {{ t('account.theLastCompleteCollectionsFailedCollectionsNeverBecome') }}
              </p>
            </div>
            <span class="badge badge-neutral">{{ t('account.snapshotDetails') }}</span>
          </div>
          <p v-if="snapshotsError" class="error-message">
            {{ localizeMessage(snapshotsError.message) }}
          </p>
          <div class="table-scroll">
            <table class="data-table">
              <thead>
                <tr>
                  <th>{{ t('account.sampleStarted') }}</th>
                  <th>{{ t('account.sampleCompleted') }}</th>
                  <th class="text-right">{{ t('account.balance') }}</th>
                  <th class="text-right">{{ data.account.protocol === 'mt5' ? t('mt5.estimatedEquity') : t('account.equity') }}</th>
                  <th class="text-right">{{ t('account.floatingNetPL') }}</th>
                  <th>{{ t('account.unit') }}</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="s in snapshots" :key="s.id">
                  <td class="num muted small">{{ date(s.observed_from_ms) }}</td>
                  <td class="num small">{{ date(s.observed_to_ms) }}</td>
                  <td class="num text-right">{{ money(s.balance) }}</td>
                  <td class="num text-right">{{ money(s.equity) }}</td>
                  <td
                    class="num text-right"
                    :class="
                      positive(s.floating_net_profit) ? 'positive' : 'negative'
                    "
                  >
                    {{ money(s.floating_net_profit) }}
                  </td>
                  <td>{{ s.native_currency }}</td>
                </tr>
              </tbody>
            </table>
            <p v-if="snapshots && !snapshots.length" class="empty-inline">
              {{ t('account.snapshotsAccumulateAfterTheFirstCompleteCollection') }}
            </p>
          </div>
        </section>
      </div>
      <Modal
        v-model:open="open"
        :title="t('account.accountSettings')"
        :description="t('account.changesCancelPreviousJobsTheConfigurationVersionIs')"
      >
        <AccountForm
          :account="data.account"
          @saved="open = false"
          @cancel="open = false"
        />
      </Modal>
      <Modal
        :open="deleteOpen"
        :title="t('account.deleteAccount')"
        :description="t('account.deleteDescription', { label: data.account.label, login: data.account.login })"
        @update:open="value => { if (!deleting) deleteOpen = value; }"
      >
        <p v-if="deleteError" role="alert" class="notice notice-error">
          {{ localizeMessage(deleteError) }}
        </p>
        <div class="dialog-actions">
          <button class="btn" :disabled="deleting" @click="deleteOpen = false">
            {{ t('accountForm.cancel') }}
          </button>
          <button class="btn btn-danger" :disabled="deleting" @click="deleteAccount">
            {{ deleting ? t('account.deleting') : t('account.confirmDelete') }}
          </button>
        </div>
      </Modal>
    </template>
  </div>
</template>
