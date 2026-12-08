<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { useI18n } from "vue-i18n";
import { CheckCircle2, ChevronDown, ChevronUp } from "@lucide/vue";
import type { Account, Server } from "../../types";
import {
  evaluateSetupStepper,
  isStepperCollapsed,
} from "./settingsHelpers";

const { t } = useI18n();

const props = defineProps<{
  servers?: Server[];
  accounts?: Account[];
}>();

const manualExpanded = ref<boolean | null>(null);

const state = computed(() =>
  evaluateSetupStepper(props.servers, props.accounts),
);

watch(
  () => state.value.allDone,
  (done, prevDone) => {
    if (done !== prevDone) {
      manualExpanded.value = null;
    }
  },
);

const collapsed = computed(() =>
  isStepperCollapsed(state.value.allDone, manualExpanded.value),
);

const step3Description = computed(() => {
  if (state.value.hasHealthySample) {
    return t("settingsOverhaul.step3DescReady", {
      healthy: state.value.healthyAccountCount,
    });
  }
  if (state.value.accountCount > 0) {
    return t("settingsOverhaul.step3DescWaiting", {
      accounts: state.value.accountCount,
    });
  }
  return t("settingsOverhaul.step3DescEmpty");
});

function toggleExpanded() {
  manualExpanded.value = collapsed.value;
}
</script>

<template>
  <div class="setup-stepper-wrap" data-setup-stepper>
    <div v-if="collapsed" class="setup-stepper-compact" data-stepper-collapsed>
      <div class="setup-stepper-compact-main">
        <span class="badge badge-good">
          <CheckCircle2 :size="13" />{{ t("settingsOverhaul.stepperReadyBadge") }}
        </span>
        <span class="setup-stepper-compact-text">
          {{
            t("settingsOverhaul.stepperCollapsedSummary", {
              servers: state.serverCount,
              endpoints: state.verifiedEndpointCount,
              healthy: state.healthyAccountCount,
              accounts: state.accountCount,
            })
          }}
        </span>
      </div>
      <button type="button" class="text-button" @click="toggleExpanded">
        <ChevronDown :size="14" />{{ t("settingsOverhaul.stepperExpand") }}
      </button>
    </div>

    <div v-else data-stepper-expanded>
      <div class="setup-stepper-header">
        <span class="setup-stepper-progress">
          {{ t("settingsOverhaul.stepperProgress", { done: state.completedSteps }) }}
        </span>
        <button
          v-if="state.allDone"
          type="button"
          class="text-button"
          @click="toggleExpanded"
        >
          <ChevronUp :size="14" />{{ t("settingsOverhaul.stepperCollapse") }}
        </button>
      </div>
      <div class="setup-stepper">
        <div class="step-node" :class="{ 'step-done': state.hasServer }">
          <span class="step-num">01</span>
          <div class="step-body">
            <strong>{{ t("settings.findServer") }}</strong>
            <small>{{ t("settings.searchByBrokerOrServerName") }}</small>
          </div>
        </div>
        <div class="step-connector" />
        <div class="step-node" :class="{ 'step-done': state.hasVerifiedEndpoint }">
          <span class="step-num">02</span>
          <div class="step-body">
            <strong>{{ t("settings.confirmConnection") }}</strong>
            <small>{{ t("settings.sourceRecordedAutomaticallyConfirmThisConnection") }}</small>
          </div>
        </div>
        <div class="step-connector" />
        <div class="step-node" :class="{ 'step-done': state.hasHealthySample }">
          <span class="step-num">03</span>
          <div class="step-body">
            <strong>{{ t("settingsOverhaul.step3Title") }}</strong>
            <small>{{ step3Description }}</small>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>
