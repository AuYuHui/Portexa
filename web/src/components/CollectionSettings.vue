<script setup lang="ts">
import { localizeMessage } from "../i18n";
import { useI18n } from "vue-i18n";
import { computed, ref } from "vue";
import { useQuery } from "@tanstack/vue-query";
import {
  Clock,
  Radio,
  CheckCircle2,
  AlertCircle,
  RotateCcw,
} from "@lucide/vue";
import { api } from "../api";
import { queryClient, refreshAccounts } from "../state";
import type { CollectionSettings } from "../types";
import MarketRestSettings from "./MarketRestSettings.vue";

const { t } = useI18n();

const intervals = [30, 60, 120, 300];
const { data, error, isPending, refetch } = useQuery({
  queryKey: ["collection-settings"],
  queryFn: ({ signal }) =>
    api<CollectionSettings>("/settings/collection", "GET", undefined, signal),
  refetchInterval: 10_000,
});
const draft = ref<number>();
const busy = ref(false);
const saved = ref(false);
const saveError = ref("");
const restDraft = ref<string>();
const learningDraft = ref<boolean>();
const excludedDraft = ref<string[]>();

function editing() {
  saved.value = false;
  saveError.value = "";
}

const restLearning = computed({
  get: () =>
    learningDraft.value ?? data.value?.market_rest_learning_enabled ?? false,
  set: (value: boolean) => {
    learningDraft.value = value;
    editing();
  },
});

const restTemplate = computed({
  get: () => restDraft.value ?? data.value?.market_rest_template ?? "off",
  set: (value: string) => {
    restDraft.value = value;
    editing();
  },
});

const restExcluded = computed({
  get: () =>
    excludedDraft.value ?? data.value?.market_rest_excluded_account_ids ?? [],
  set: (value: string[]) => {
    excludedDraft.value = value;
    editing();
  },
});

function sameIDs(a: string[], b: string[]) {
  return JSON.stringify([...a].sort()) === JSON.stringify([...b].sort());
}

const interval = computed({
  get: () => draft.value ?? data.value?.snapshot_interval_seconds ?? 60,
  set: (value: number) => {
    draft.value = value;
    editing();
  },
});

const pendingChangeItems = computed(() => {
  if (!data.value) return [] as string[];
  const items: string[] = [];
  if (interval.value !== data.value.snapshot_interval_seconds) {
    items.push(
      t("settingsOverhaul.changeSummaryInterval", { seconds: interval.value }),
    );
  }
  if (
    data.value.market_rest_template !== undefined &&
    restTemplate.value !== (data.value.market_rest_template ?? "off")
  ) {
    items.push(t("settingsOverhaul.changeSummaryTemplate"));
  }
  if (
    data.value.market_rest_template !== undefined &&
    restLearning.value !== (data.value.market_rest_learning_enabled ?? false)
  ) {
    items.push(t("settingsOverhaul.changeSummaryLearning"));
  }
  if (
    data.value.market_rest_template !== undefined &&
    !sameIDs(restExcluded.value, data.value.market_rest_excluded_account_ids ?? [])
  ) {
    items.push(
      t("settingsOverhaul.changeSummaryExceptions", {
        count: restExcluded.value.length,
      }),
    );
  }
  return items;
});

const changed = computed(() => pendingChangeItems.value.length > 0);

function discardChanges() {
  draft.value = undefined;
  restDraft.value = undefined;
  learningDraft.value = undefined;
  excludedDraft.value = undefined;
  saveError.value = "";
}

async function save() {
  if (!changed.value || busy.value) return;
  busy.value = true;
  saved.value = false;
  saveError.value = "";
  try {
    await queryClient.cancelQueries({ queryKey: ["collection-settings"] });
    const result = await api<CollectionSettings>("/settings/collection", "PUT", {
      snapshot_interval_seconds: interval.value,
      ...(data.value?.market_rest_template !== undefined
        ? {
            market_rest_learning_enabled: restLearning.value,
            market_rest_template: restTemplate.value,
            market_rest_excluded_account_ids: restExcluded.value,
          }
        : {}),
    });
    queryClient.setQueryData(["collection-settings"], result);
    draft.value = undefined;
    restDraft.value = undefined;
    excludedDraft.value = undefined;
    learningDraft.value = undefined;
    await queryClient.invalidateQueries({ queryKey: ["rest-learning"] });
    saved.value = true;
    await refreshAccounts();
  } catch (e) {
    saveError.value = (e as Error).message;
  } finally {
    busy.value = false;
  }
}
</script>

<template>
  <section class="panel collection-settings" aria-labelledby="collection-heading">
    <div class="panel-heading">
      <div>
        <h2 id="collection-heading">{{ t('collectionSettings.collectionSettings') }}</h2>
        <p class="muted small">{{ t('collectionSettings.setASharedFundsAndPositionsCollectionInterval') }}</p>
      </div>
      <span class="icon-box subtle"><Clock :size="20" /></span>
    </div>
    <p v-if="isPending" class="empty-inline">{{ t('collectionSettings.loadingCollectionSettings') }}</p>
    <form v-else-if="data" class="collection-form" @submit.prevent="save">
      <div class="collection-realtime-card">
        <Radio :size="18" />
        <div>
          <strong>{{ t('settingsOverhaul.collectionRealtimeTitle') }} · {{ t('settingsOverhaul.collectionRealtimeSummary') }}</strong>
          <p>{{ t('settingsOverhaul.collectionRealtimeDetail') }}</p>
        </div>
      </div>

      <div class="collection-controls">
        <label class="field">
          {{ t('collectionSettings.backgroundCollectionInterval') }}
          <select v-model.number="interval" :disabled="busy" aria-describedby="collection-description">
            <option v-for="seconds in intervals" :key="seconds" :value="seconds">
              {{ seconds === 60 ? t('collectionSettings.defaultInterval', { seconds }) : t('collectionSettings.intervalSeconds', { seconds }) }}
            </option>
          </select>
        </label>
        <div class="collection-actions-row">
          <button
            v-if="changed"
            class="btn"
            type="button"
            :disabled="busy"
            @click="discardChanges"
          >
            <RotateCcw :size="14" />{{ t('settingsOverhaul.discardChanges') }}
          </button>
          <button class="btn btn-primary" type="submit" :disabled="busy || !changed">
            {{ busy ? t('accountForm.saving') : t('collectionSettings.saveCollectionSettings') }}
          </button>
        </div>
      </div>

      <p id="collection-description" class="muted small collection-description">
        {{ t('collectionSettings.dailyStatisticsAndHistoryBackfillRunOnSeparate') }}
      </p>
      <p v-if="interval === 300" class="muted small collection-description">
        {{ t('collectionSettings.longIntervalClockHint') }}
      </p>

      <MarketRestSettings
        v-if="data.market_rest_template !== undefined"
        v-model:learning="restLearning"
        v-model:template="restTemplate"
        v-model:excluded="restExcluded"
        :disabled="busy"
      />

      <div v-if="changed" role="status" class="collection-unsaved-bar">
        <div class="collection-unsaved-main">
          <AlertCircle :size="16" />
          <span>{{ t('settingsOverhaul.unsavedChangesBanner', { summary: pendingChangeItems.join(' · ') }) }}</span>
        </div>
        <div class="collection-actions-row">
          <button class="btn btn-small" type="button" :disabled="busy" @click="discardChanges">
            <RotateCcw :size="13" />{{ t('settingsOverhaul.discardChanges') }}
          </button>
          <button class="btn btn-primary btn-small" type="submit" :disabled="busy">
            {{ busy ? t('accountForm.saving') : t('collectionSettings.saveCollectionSettings') }}
          </button>
        </div>
      </div>

      <p v-if="saved && !changed" role="status" class="collection-saved">
        <CheckCircle2 :size="15" />{{ t('collectionSettings.savedEnabledAccountsWillUseTheNewInterval') }}
      </p>
    </form>
    <p v-if="saveError || error" role="alert" class="error-message collection-error">
      {{ localizeMessage(saveError || error?.message) }}
      <button v-if="!data" class="text-button" type="button" @click="refetch()">{{ t('overview.retry') }}</button>
    </p>
  </section>
</template>

<style scoped>
.collection-settings .panel-heading > div {
  flex: 1;
  min-width: 0;
}
.collection-form {
  padding: 4px 26px 24px;
}
.collection-controls {
  display: flex;
  align-items: flex-end;
  gap: 24px;
  flex-wrap: wrap;
}
.collection-controls .field {
  width: 260px;
  max-width: 100%;
}
.collection-description {
  margin: 14px 0 0;
  line-height: 1.7;
}
.collection-saved {
  display: flex;
  align-items: flex-start;
  gap: 7px;
  color: var(--color-brand-600);
  font-size: 12px;
  margin: 14px 0 0;
}
.collection-saved svg {
  flex-shrink: 0;
}
.collection-error {
  padding: 0 26px 20px;
}
@media (max-width: 640px) {
  .collection-settings .panel-heading {
    flex-direction: row;
    align-items: flex-start;
  }
  .collection-settings .icon-box {
    flex-shrink: 0;
  }
  .collection-form {
    padding: 0 18px 20px;
  }
  .collection-controls {
    gap: 16px;
  }
  .collection-controls .field {
    flex: 1;
    min-width: 160px;
  }
  .collection-actions-row {
    width: 100%;
    margin-left: 0;
  }
  .collection-actions-row .btn {
    flex: 1;
  }
  .collection-error {
    padding: 0 18px 20px;
  }
}
</style>
