<script setup lang="ts">
import { localizeMessage } from "../i18n";
import { useI18n } from "vue-i18n";
import { computed, ref, watch } from "vue";
import { LoaderCircle } from "@lucide/vue";
import { api } from "../api";
import { refreshAccounts } from "../state";
import type { DirectoryServerName, Endpoint, Server } from "../types";
import {
  buildServerRegistrationResult,
  type ServerRegistrationResult,
} from "./settings/opsWizardHelpers";

const { t } = useI18n();
const props = defineProps<{ server?: Server; mt5Selection?: DirectoryServerName }>();
const emit = defineEmits<{ cancel: []; saved: [result: ServerRegistrationResult] }>();
const broker = ref(props.mt5Selection?.broker_name ?? "");
const name = ref(props.mt5Selection?.server_name ?? "");
const address = ref("");
const protocol = ref<Server["protocol"]>(props.mt5Selection ? "mt5" : "mt4");
const port = ref(protocol.value === "mt5" ? 2085 : 443);
const isMT5 = computed(() => (props.server?.protocol ?? protocol.value) === "mt5");
const busy = ref(false);
const replaceAll = ref(false);
const error = ref("");

watch(protocol, (p) => {
  if (p === "mt5" && port.value === 443) {
    port.value = 2085;
  } else if (p === "mt4" && port.value === 2085) {
    port.value = 443;
  }
});

async function submit() {
  busy.value = true;
  error.value = "";
  try {
    let result: ServerRegistrationResult;
    if (props.server) {
      const endpoint = await api<Endpoint>(
        `/servers/${props.server.id}/endpoints`,
        "POST",
        {
          ip_address: address.value,
          port: port.value,
          keep_existing: !replaceAll.value,
        },
      );
      result = buildServerRegistrationResult(
        props.server,
        "endpoint_added",
        endpoint,
      );
    } else {
      const created = await api<{
        server: {
          id: string;
          protocol: Server["protocol"];
          broker_name: string;
          server_name: string;
        };
        endpoint: Endpoint;
      }>("/servers", "POST", {
        protocol: protocol.value,
        broker_name: broker.value,
        server_name: name.value,
        ip_address: address.value,
        port: port.value,
      });
      result = buildServerRegistrationResult(
        { ...created.server, endpoints: [created.endpoint] },
        "created",
        created.endpoint,
      );
    }
    await refreshAccounts();
    emit("saved", result);
  } catch (e) {
    error.value = (e as Error).message;
  } finally {
    busy.value = false;
  }
}
</script>
<template>
  <form class="form-stack" @submit.prevent="submit">
    <div v-if="!server" class="field">
      <label for="manual-server-platform">{{ t('mt5.platform') }}</label>
      <select id="manual-server-platform" v-model="protocol">
        <option value="mt4">MT4</option>
        <option value="mt5">MT5</option>
      </select>
    </div>
    <template v-if="!server"
      ><label class="field"
        >{{ t('manualServerForm.broker') }}<input
          v-model="broker"
          required
          maxlength="128"
          :placeholder="t('manualServerForm.brokerName')" /></label
      ><label class="field"
        >{{ isMT5 ? t('mt5.exactServerName') : t('manualServerForm.exactMtServerName') }}<input
          v-model="name"
          required
          maxlength="128"
          :placeholder="t('manualServerForm.exampleSyntheticLive')"
        /><small>{{ isMT5 ? t('mt5.exactServerNameHelp') : t('manualServerForm.theServerNameIsUsedForProtocolConfiguration') }}</small></label
      ></template
    >
    <p v-if="isMT5 && mt5Selection" class="muted small">{{ t('directoryPicker.mt5SelectionHelp') }}</p>
    <div class="form-grid">
      <label class="field"
        >{{ t('manualServerForm.fixedIpAddress') }}<input
          v-model="address"
          required
          :placeholder="t('manualServerForm.independentlyVerifiedPublicIp')" /></label
      ><label class="field"
        >{{ t('manualServerForm.port') }}<input
          v-model.number="port"
          required
          type="number"
          min="1"
          max="65535"
      /></label>
    </div>
    <p class="muted small">
      {{ t('manualServerForm.savingRegistersConfigurationWithoutSendingCredentialsNextRecord') }}
    </p>
    <label v-if="server" class="checkbox-row">
      <input v-model="replaceAll" type="checkbox" :disabled="busy" />
      <span>{{ t('manualServerForm.replaceAllEndpoints') }}<small>{{ t('manualServerForm.aNewRevisionRetiresThePreviousAddressAnd') }}</small></span>
    </label>
    <p v-if="error" role="alert" class="error-message">{{ localizeMessage(error) }}</p>
    <div class="dialog-actions">
      <button
        type="button"
        class="btn"
        :disabled="busy"
        @click="emit('cancel')"
      >
        {{ t('accountForm.cancel') }}
      </button>
      <button type="submit" class="btn btn-primary" :disabled="busy">
        <LoaderCircle v-if="busy" class="spin" :size="16" />
        {{
          busy
            ? t('manualServerForm.registering')
            : server
              ? replaceAll ? t('manualServerForm.createRevisionAndPauseAccounts') : t('settings.addEndpoint')
              : t('manualServerForm.registerServerAndContinueVerification')
        }}
      </button>
    </div>
  </form>
</template>
