<script setup lang="ts">
import { computed } from "vue";
import { useI18n } from "vue-i18n";
import type { LiveConnectionState, LiveTransport } from "../types/livePositions";

const props = defineProps<{
  state: LiveConnectionState;
  transport: LiveTransport;
}>();

const { t } = useI18n();

const tone = computed(() => {
  switch (props.state) {
    case "live":
      return "good";
    case "connecting":
      return "info";
    case "reconnecting":
    case "degraded":
      return "warning";
    case "error":
      return "danger";
    default:
      return "neutral";
  }
});

const label = computed(() => {
  switch (props.state) {
    case "live":
      return t("livePositions.streamLive");
    case "connecting":
      return t("livePositions.streamConnecting");
    case "reconnecting":
      return t("livePositions.streamReconnecting");
    case "market_rest":
      return t("livePositions.streamMarketRest");
    case "paused":
      return t("livePositions.streamPaused");
    case "degraded":
      return props.transport === "polling"
        ? t("livePositions.streamDegradedPolling")
        : t("livePositions.streamDegraded");
    case "error":
      return t("livePositions.streamError");
    default:
      return "";
  }
});
</script>

<template>
  <span
    v-if="label"
    class="badge live-stream-badge"
    :class="`badge-${tone}`"
    :data-live-stream-state="state"
  >
    <span class="status-dot" :class="{ 'is-live-pulse': state === 'live' }" />
    {{ label }}
  </span>
</template>

<style scoped>
.live-stream-badge .status-dot.is-live-pulse {
  animation: live-dot-pulse 2s ease-in-out infinite;
}
@keyframes live-dot-pulse {
  0%, 100% {
    opacity: 1;
    transform: scale(1);
  }
  50% {
    opacity: 0.45;
    transform: scale(0.85);
  }
}
@media (prefers-reduced-motion: reduce) {
  .live-stream-badge .status-dot.is-live-pulse {
    animation: none;
  }
}
</style>
