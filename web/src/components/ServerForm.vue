<script setup lang="ts">
import { useI18n } from "vue-i18n";
import { ref, shallowRef } from "vue";
import {
  Search,
  Settings2,
  CheckCircle2,
  ShieldCheck,
  ArrowRight,
} from "@lucide/vue";
import { api } from "../api";
import { queryClient } from "../state";
import type { DirectoryServerName, Endpoint, Server } from "../types";
import DirectoryPicker from "./DirectoryPicker.vue";
import ManualServerForm from "./ManualServerForm.vue";
import {
  buildServerRegistrationResult,
  findNewlyRegisteredServer,
  type ServerRegistrationResult,
} from "./settings/opsWizardHelpers";

const { t } = useI18n();
const props = defineProps<{ server?: Server; existingServerIds?: string[] }>();
const emit = defineEmits<{
  cancel: [];
  saved: [result?: ServerRegistrationResult];
  connectAccount: [result: ServerRegistrationResult];
  reviewEndpoint: [endpoint: Endpoint, result: ServerRegistrationResult];
}>();

const manual = ref(false);
const mt5Selection = shallowRef<DirectoryServerName>();
const completed = ref<ServerRegistrationResult | null>(null);

const initialServerIds = new Set<string>(
  props.existingServerIds ??
    queryClient.getQueryData<Server[]>(["servers"])?.map((item) => item.id) ??
    [],
);

function selectMT5(server: DirectoryServerName) {
  mt5Selection.value = server;
  manual.value = true;
}

function onManualSaved(result: ServerRegistrationResult) {
  completed.value = result;
}

async function onDirectorySaved() {
  try {
    const latest = await queryClient.fetchQuery({
      queryKey: ["servers"],
      queryFn: () => api<Server[]>("/servers"),
      staleTime: 0,
    });
    const target = props.server
      ? latest.find((item) => item.id === props.server?.id) ?? props.server
      : findNewlyRegisteredServer(initialServerIds, latest);
    if (target) {
      completed.value = buildServerRegistrationResult(
        target,
        props.server ? "endpoint_added" : "created",
      );
      return;
    }
  } catch {
    // Fall back to closing cleanly if refreshing server details fails.
  }
  if (props.server) {
    completed.value = buildServerRegistrationResult(
      props.server,
      "endpoint_added",
    );
    return;
  }
  emit("saved");
}
</script>

<template>
  <div class="server-entry">
    <div v-if="completed" class="wizard-complete-card" data-server-wizard-complete>
      <div class="wizard-complete-header">
        <span
          class="icon-box"
          :class="completed.hasVerifiedEndpoint ? 'wizard-icon-ok' : 'wizard-icon-pending'"
        >
          <CheckCircle2 v-if="completed.hasVerifiedEndpoint" :size="20" />
          <ShieldCheck v-else :size="20" />
        </span>
        <div>
          <h3>
            {{
              completed.mode === "endpoint_added"
                ? t("settingsOverhaul.wizardEndpointAddedTitle", {
                    server: completed.serverName,
                  })
                : completed.hasVerifiedEndpoint
                  ? t("settingsOverhaul.wizardServerCreatedTitle", {
                      server: completed.serverName,
                    })
                  : t("settingsOverhaul.wizardServerPendingTitle", {
                      server: completed.serverName,
                    })
            }}
          </h3>
          <p class="muted small">
            {{ completed.brokerName }} · {{ completed.protocol.toUpperCase() }}
          </p>
        </div>
      </div>

      <p class="wizard-complete-desc">
        {{
          completed.mode === "endpoint_added"
            ? t("settingsOverhaul.wizardEndpointAddedDesc")
            : completed.hasVerifiedEndpoint
              ? t("settingsOverhaul.wizardServerCreatedDesc")
              : t("settingsOverhaul.wizardServerPendingDesc")
        }}
      </p>

      <div class="dialog-actions">
        <button
          type="button"
          class="btn"
          @click="emit('saved', completed)"
        >
          {{ t("settingsOverhaul.wizardFinishLater") }}
        </button>
        <button
          v-if="completed.pendingEndpoint"
          type="button"
          class="btn"
          :class="{ 'btn-primary': !completed.hasVerifiedEndpoint }"
          data-wizard-review-endpoint
          @click="emit('reviewEndpoint', completed.pendingEndpoint, completed)"
        >
          <ShieldCheck :size="15" />
          {{ t("settingsOverhaul.wizardNextReviewEndpoint") }}
        </button>
        <button
          v-if="completed.hasVerifiedEndpoint"
          type="button"
          class="btn btn-primary"
          data-wizard-connect-account
          @click="emit('connectAccount', completed)"
        >
          {{ t("settingsOverhaul.wizardNextConnectAccount") }}
          <ArrowRight :size="15" />
        </button>
      </div>
    </div>

    <template v-else>
      <div class="entry-modes" :aria-label="t('serverForm.serverConnectionMethod')">
        <button
          type="button"
          :class="{ active: !manual }"
          @click="manual = false"
        >
          <Search :size="15" />{{ t('settings.findServer') }}
        </button>
        <button type="button" :class="{ active: manual }" @click="manual = true">
          <Settings2 :size="15" />{{ t('serverForm.manualEntryAdvanced') }}
        </button>
      </div>
      <ManualServerForm
        v-if="manual"
        :server="server"
        :mt5-selection="mt5Selection"
        @saved="onManualSaved"
        @cancel="emit('cancel')"
      />
      <DirectoryPicker
        v-else
        :server="server"
        :initial-platform="server?.protocol ?? (mt5Selection ? 'mt5' : undefined)"
        @select-mt5="selectMT5"
        @saved="onDirectorySaved"
        @cancel="emit('cancel')"
      />
    </template>
  </div>
</template>

<style src="../styles/server-discovery.css"></style>
