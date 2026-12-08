<script setup lang="ts">
import { localizeMessage } from "../i18n";
import { useI18n } from "vue-i18n";
import { computed, onMounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useQuery } from "@tanstack/vue-query";
import {
  Plus,
  Server as ServerIcon,
  ShieldCheck,
  KeyRound,
  Clock,
  CheckCircle2,
  ArrowRight,
  X,
} from "@lucide/vue";
import { api } from "../api";
import type { Server, Endpoint, Overview } from "../types";
import Modal from "../components/Modal.vue";
import AccountForm from "../components/AccountForm.vue";
import ServerForm from "../components/ServerForm.vue";
import ReviewForm from "../components/ReviewForm.vue";
import PasswordForm from "../components/PasswordForm.vue";
import ServerTimeForm from "../components/ServerTimeForm.vue";
import CollectionSettings from "../components/CollectionSettings.vue";
import SetupStepper from "../components/settings/SetupStepper.vue";
import ServerEndpointPanel from "../components/settings/ServerEndpointPanel.vue";
import SecurityStatusPanel from "../components/settings/SecurityStatusPanel.vue";
import {
  resolveSettingsTab,
  type SettingsTab,
} from "../components/settings/settingsHelpers";
import {
  applyAccountConnected,
  applyEndpointVerified,
  applyPreselectServerForAccount,
  applyServerRegistered,
  createInitialWizardState,
  dismissWizardBanner,
  type OpsWizardState,
  type ServerRegistrationResult,
} from "../components/settings/opsWizardHelpers";

const { t } = useI18n();

const route = useRoute();
const router = useRouter();

const activeTab = ref<SettingsTab>(resolveSettingsTab(route.query.tab));

watch(
  () => route.query.tab,
  (tabQuery) => {
    activeTab.value = resolveSettingsTab(tabQuery);
  },
);

function selectTab(tab: SettingsTab) {
  activeTab.value = tab;
  if (route.query.tab !== tab) {
    void router.replace({
      query: { ...route.query, tab },
    });
  }
}

const {
  data: servers,
  error: serversError,
  isPending,
} = useQuery({
  queryKey: ["servers"],
  queryFn: () => api<Server[]>("/servers"),
  refetchInterval: 10_000,
});

const {
  data: overview,
  error: overviewError,
} = useQuery({
  queryKey: ["overview"],
  queryFn: () => api<Overview>("/overview"),
  refetchInterval: 10_000,
});

const error = computed(() => serversError.value || overviewError.value);
const accounts = computed(() => overview.value?.accounts ?? []);

const serverOpen = ref(false);
const accountOpen = ref(false);
const reviewOpen = ref(false);
const passwordOpen = ref(false);
const timeOpen = ref(false);
const timeServer = ref<Server>();
const currentTimeServer = computed(
  () =>
    servers.value?.find((server) => server.id === timeServer.value?.id) ||
    timeServer.value,
);
const editServer = ref<Server>();
const reviewEndpoint = ref<Endpoint>();
const wizard = ref<OpsWizardState>(createInitialWizardState());
const existingServerIds = computed(() => (servers.value ?? []).map((s) => s.id));

watch(accountOpen, (open) => {
  if (!open) {
    wizard.value = applyPreselectServerForAccount(
      wizard.value,
      undefined,
      undefined,
    );
  }
});

function review(endpoint: Endpoint) {
  reviewEndpoint.value = endpoint;
  reviewOpen.value = true;
}

function newRevision(server: Server) {
  editServer.value = server;
  serverOpen.value = true;
}

function newServer() {
  editServer.value = undefined;
  serverOpen.value = true;
}

function openNewAccount() {
  wizard.value = applyPreselectServerForAccount(
    wizard.value,
    undefined,
    undefined,
  );
  accountOpen.value = true;
}

function connectAccountForServer(serverId: string, endpointId?: string) {
  wizard.value = applyPreselectServerForAccount(
    wizard.value,
    serverId,
    endpointId,
  );
  accountOpen.value = true;
}

function onServerSaved(result?: ServerRegistrationResult) {
  serverOpen.value = false;
  if (result) {
    wizard.value = applyServerRegistered(wizard.value, result);
  }
}

function onServerConnectAccount(result: ServerRegistrationResult) {
  serverOpen.value = false;
  wizard.value = applyPreselectServerForAccount(
    applyServerRegistered(wizard.value, result),
    result.serverId,
  );
  accountOpen.value = true;
}

function onServerReviewEndpoint(
  endpoint: Endpoint,
  result: ServerRegistrationResult,
) {
  serverOpen.value = false;
  wizard.value = applyServerRegistered(wizard.value, result);
  review(endpoint);
}

function onEndpointReviewed() {
  const reviewed = reviewEndpoint.value;
  reviewOpen.value = false;
  if (!reviewed) return;
  const owner = servers.value?.find((srv) =>
    srv.endpoints.some((ep) => ep.id === reviewed.id),
  );
  if (owner) {
    wizard.value = applyEndpointVerified(wizard.value, owner, reviewed.id);
    return;
  }
  const banner = wizard.value.banner;
  if (banner && banner.pendingEndpoint?.id === reviewed.id) {
    wizard.value = applyEndpointVerified(
      wizard.value,
      {
        id: banner.serverId,
        protocol: banner.protocol,
        broker_name: banner.brokerName,
        server_name: banner.serverName,
        endpoints: [reviewed],
        time_zone: "",
        time_zone_verified: false,
        time_ruleset_id: "",
      },
      reviewed.id,
    );
  }
}

function onAccountSaved() {
  const connectedServerId = wizard.value.preselectedServerId;
  accountOpen.value = false;
  wizard.value = applyAccountConnected(wizard.value, connectedServerId);
}

function editTime(server: Server) {
  timeServer.value = server;
  timeOpen.value = true;
}

onMounted(() => {
  if (route.query.add === "account") {
    openNewAccount();
  }
});
</script>

<template>
  <div class="page-content">
    <div class="page-title">
      <div>
        <span class="eyebrow">CONNECTIONS &amp; SECURITY</span>
        <h1>{{ t("settings.connectionsSettings") }}<span class="title-dot">.</span></h1>
        <p class="muted">{{ t("settings.findYourTradingServerConfirmTheConnectionAnd") }}</p>
      </div>
      <div class="page-actions">
        <button type="button" class="btn" @click="passwordOpen = true">
          <KeyRound :size="16" />{{ t("settings.changePassword") }}
        </button>
        <button type="button" class="btn btn-primary" @click="openNewAccount">
          <Plus :size="17" />{{ t("overview.connectAccount") }}
        </button>
      </div>
    </div>

    <p v-if="error" role="alert" class="notice notice-error">
      {{ localizeMessage(error.message) }}
    </p>

    <nav
      class="settings-tabs"
      role="tablist"
      :aria-label="t('settingsOverhaul.tabsLabel')"
    >
      <button
        type="button"
        role="tab"
        class="settings-tab-btn"
        :class="{ active: activeTab === 'access' }"
        :aria-selected="activeTab === 'access'"
        data-settings-tab="access"
        @click="selectTab('access')"
      >
        <ServerIcon :size="15" />
        <span>{{ t("settingsOverhaul.tabAccess") }}</span>
        <span class="settings-tab-count">{{ servers?.length ?? 0 }}</span>
      </button>
      <button
        type="button"
        role="tab"
        class="settings-tab-btn"
        :class="{ active: activeTab === 'collection' }"
        :aria-selected="activeTab === 'collection'"
        data-settings-tab="collection"
        @click="selectTab('collection')"
      >
        <Clock :size="15" />
        <span>{{ t("settingsOverhaul.tabCollection") }}</span>
      </button>
      <button
        type="button"
        role="tab"
        class="settings-tab-btn"
        :class="{ active: activeTab === 'security' }"
        :aria-selected="activeTab === 'security'"
        data-settings-tab="security"
        @click="selectTab('security')"
      >
        <ShieldCheck :size="15" />
        <span>{{ t("settingsOverhaul.tabSecurity") }}</span>
      </button>
    </nav>

    <!-- Tab 1: 服务器与账户接入 -->
    <div v-if="activeTab === 'access'" role="tabpanel">
      <SetupStepper :servers="servers" :accounts="accounts" />

      <div
        v-if="wizard.banner"
        class="wizard-next-banner"
        :class="{ 'is-pending': !wizard.banner.hasVerifiedEndpoint }"
        role="status"
        data-wizard-next-banner
      >
        <div class="wizard-next-banner-main">
          <CheckCircle2 v-if="wizard.banner.hasVerifiedEndpoint" :size="18" class="positive" />
          <ShieldCheck v-else :size="18" class="warning-text" />
          <div>
            <strong>
              {{
                wizard.banner.hasVerifiedEndpoint
                  ? t("settingsOverhaul.wizardBannerReadyTitle", {
                      server: wizard.banner.serverName,
                    })
                  : t("settingsOverhaul.wizardBannerPendingTitle", {
                      server: wizard.banner.serverName,
                    })
              }}
            </strong>
            <p>
              {{
                wizard.banner.hasVerifiedEndpoint
                  ? t("settingsOverhaul.wizardBannerReadyDesc")
                  : t("settingsOverhaul.wizardBannerPendingDesc")
              }}
            </p>
          </div>
        </div>
        <div class="wizard-next-banner-actions">
          <button
            v-if="wizard.banner.hasVerifiedEndpoint"
            type="button"
            class="btn btn-small btn-primary"
            data-wizard-banner-connect
            @click="
              connectAccountForServer(
                wizard.banner.serverId,
                wizard.preselectedEndpointId,
              )
            "
          >
            {{ t("settingsOverhaul.wizardNextConnectAccount") }}
            <ArrowRight :size="14" />
          </button>
          <button
            v-else-if="wizard.banner.pendingEndpoint"
            type="button"
            class="btn btn-small btn-primary"
            data-wizard-banner-review
            @click="review(wizard.banner.pendingEndpoint)"
          >
            <ShieldCheck :size="14" />
            {{ t("settingsOverhaul.wizardNextReviewEndpoint") }}
          </button>
          <button
            type="button"
            class="icon-button"
            :aria-label="t('settingsOverhaul.wizardDismiss')"
            @click="wizard = dismissWizardBanner(wizard)"
          >
            <X :size="16" />
          </button>
        </div>
      </div>

      <ServerEndpointPanel
        :servers="servers"
        :accounts="accounts"
        :is-pending="isPending"
        @new-server="newServer"
        @new-account="openNewAccount"
        @connect-account="(srv) => connectAccountForServer(srv.id)"
        @add-endpoint="newRevision"
        @edit-time="editTime"
        @review-endpoint="review"
      />
    </div>

    <!-- Tab 2: 采集与休市策略 -->
    <div v-else-if="activeTab === 'collection'" role="tabpanel">
      <CollectionSettings />
    </div>

    <!-- Tab 3: 安全与系统状态 -->
    <div v-else role="tabpanel">
      <SecurityStatusPanel
        :overview="overview"
        :servers="servers"
        @change-password="passwordOpen = true"
        @navigate-access="selectTab('access')"
      />
    </div>

    <Modal
      v-model:open="timeOpen"
      :title="t('settings.serverTime')"
      :description="t('settings.automaticDetectionIsPreferredForDailyProfitAnd')"
    >
      <ServerTimeForm
        v-if="currentTimeServer"
        :server="currentTimeServer"
        @saved="timeOpen = false"
        @cancel="timeOpen = false"
      />
    </Modal>

    <Modal
      v-model:open="passwordOpen"
      :title="t('settings.changeSystemLoginPassword')"
      :description="t('settings.useAStrongPasswordOfAtLeastCharacters')"
    >
      <PasswordForm
        @cancel="passwordOpen = false"
        @saved="passwordOpen = false"
      />
    </Modal>

    <Modal
      v-model:open="serverOpen"
      :title="editServer ? t('settings.addEndpoint') : t('settings.registerMtServer')"
      :description="t('settings.registeringConfigurationDoesNotSendAccountCredentials')"
    >
      <ServerForm
        :server="editServer"
        :existing-server-ids="existingServerIds"
        @saved="onServerSaved"
        @connect-account="onServerConnectAccount"
        @review-endpoint="onServerReviewEndpoint"
        @cancel="serverOpen = false"
      />
    </Modal>

    <Modal
      v-model:open="reviewOpen"
      :title="t('settings.verifyFixedEndpoint')"
      :description="t('settings.independentVerificationAndAcceptanceOfRemainingRiskAre161')"
    >
      <ReviewForm
        v-if="reviewEndpoint"
        :endpoint="reviewEndpoint"
        @saved="onEndpointReviewed"
        @cancel="reviewOpen = false"
      />
    </Modal>

    <Modal
      v-model:open="accountOpen"
      :title="t('settings.connectReadOnlyAccount')"
      :description="t('settings.theSameLoginNumberCanExistOnDifferent')"
    >
      <AccountForm
        :initial-server-id="wizard.preselectedServerId"
        :initial-endpoint-id="wizard.preselectedEndpointId"
        @saved="onAccountSaved"
        @cancel="accountOpen = false"
      />
    </Modal>
  </div>
</template>
