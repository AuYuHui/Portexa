<script setup lang="ts">
import { computed } from "vue";
import { useI18n } from "vue-i18n";
import { useRouter } from "vue-router";
import {
  KeyRound,
  Lock,
  Radio,
  Clock,
  CheckCircle2,
  ShieldCheck,
  LogOut,
  AlertTriangle,
  Activity,
} from "@lucide/vue";
import { date } from "../../format";
import { useSession } from "../../session";
import type { Overview, Server } from "../../types";
import { evaluateServerRedundancy } from "./settingsHelpers";
import SystemOpsCard from "./SystemOpsCard.vue";

const { t } = useI18n();
const router = useRouter();
const session = useSession();

const props = defineProps<{
  overview?: Overview;
  servers?: Server[];
}>();

const emit = defineEmits<{
  changePassword: [];
  navigateAccess: [];
}>();

const endpointSummary = computed(() => {
  let healthy = 0;
  let total = 0;
  for (const server of props.servers ?? []) {
    const info = evaluateServerRedundancy(server, props.overview?.accounts);
    healthy += info.healthyCount;
    total += info.totalCount;
  }
  return { healthy, total };
});

async function signOut() {
  try {
    await session.logout();
  } finally {
    await router.replace("/");
  }
}
</script>

<template>
  <div class="security-status-stack">
    <!-- Security & session controls -->
    <section class="panel">
      <div class="panel-heading">
        <div>
          <h2>{{ t("settings.systemCredentialSecurity") }}</h2>
          <p class="muted small">
            {{ t("settings.manageTheInstancePasswordAndProtectionOfPrivate") }}
          </p>
        </div>
      </div>

      <div class="security-grid">
        <div class="security-card password-card">
          <div>
            <div class="security-card-header">
              <span class="icon-box subtle"><KeyRound :size="20" /></span>
              <div>
                <h3>{{ t("settings.systemLoginPassword") }}</h3>
                <p class="muted small">
                  {{ t("settings.protectAdministratorAccessAndSessionValidity") }}
                </p>
              </div>
            </div>
            <p class="card-desc">
              {{ t("settings.theSystemPasswordMustContainAtLeastCharacters") }}
            </p>
          </div>
          <div class="security-card-footer">
            <span class="badge badge-good">
              <CheckCircle2 :size="13" />{{ t("settings.protected") }}
            </span>
            <button type="button" class="btn btn-small" @click="emit('changePassword')">
              <KeyRound :size="14" />{{ t("settings.changePassword") }}
            </button>
          </div>
        </div>

        <div class="security-card password-card">
          <div>
            <div class="security-card-header">
              <span class="icon-box subtle"><ShieldCheck :size="20" /></span>
              <div>
                <h3>{{ t("settingsOverhaul.sessionAccessCardTitle") }}</h3>
                <p class="muted small">
                  {{ t("settingsOverhaul.sessionAccessCardSubtitle") }}
                </p>
              </div>
            </div>
            <p class="card-desc">
              {{ t("settingsOverhaul.sessionAccessCardDesc") }}
            </p>
          </div>
          <div class="security-card-footer">
            <span class="badge badge-good">
              <CheckCircle2 :size="13" />{{ t("settingsOverhaul.sessionActiveBadge") }}
            </span>
            <button type="button" class="btn btn-small" @click="signOut">
              <LogOut :size="14" />{{ t("app.signOut") }}
            </button>
          </div>
        </div>
      </div>

      <div class="security-grid" style="grid-template-columns: 1fr; padding-top: 0">
        <div class="security-card features-card">
          <div class="feature-item">
            <div class="feature-icon"><Lock :size="16" /></div>
            <div>
              <strong>{{ t("settings.separatelyEncryptedInvestorCredentials") }}</strong>
              <p>{{ t("settings.credentialsAreEncryptedWithADedicatedKeyDatabase") }}</p>
            </div>
          </div>
          <div class="feature-item">
            <div class="feature-icon"><Radio :size="16" /></div>
            <div>
              <strong>{{ t("settings.endpointFailover") }}</strong>
              <p>{{ t("settings.endpointFailoverHelp") }}</p>
            </div>
          </div>
          <div class="feature-item">
            <div class="feature-icon"><Clock :size="16" /></div>
            <div>
              <strong>{{ t("settings.originalWallClockTimesPreserved") }}</strong>
              <p>{{ t("settings.orderTimesFromServersWithUnknownTimeZones") }}</p>
            </div>
          </div>
        </div>
      </div>
    </section>

    <!-- System status overview + Batch 3 ops summary reserved slot -->
    <section class="panel" data-system-status-section>
      <div class="panel-heading">
        <div>
          <h2>{{ t("settingsOverhaul.systemStatusHeading") }}</h2>
          <p class="muted small">
            {{ t("settingsOverhaul.systemStatusSubtitle") }}
          </p>
        </div>
        <span class="icon-box subtle"><Activity :size="20" /></span>
      </div>

      <div class="system-status-grid">
        <div class="system-status-item">
          <span class="system-status-label">{{ t("settingsOverhaul.statusKeyReady") }}</span>
          <span class="system-status-value">
            <template v-if="overview">
              <CheckCircle2 v-if="overview.key_ready" :size="15" class="positive" />
              <AlertTriangle v-else :size="15" class="negative" />
              {{
                overview.key_ready
                  ? t("settingsOverhaul.statusKeyReadyOk")
                  : t("settingsOverhaul.statusKeyReadyError")
              }}
            </template>
            <template v-else>—</template>
          </span>
        </div>

        <div class="system-status-item">
          <span class="system-status-label">{{ t("settingsOverhaul.statusBackup") }}</span>
          <span class="system-status-value num">
            <template v-if="overview">
              <AlertTriangle
                v-if="overview.maintenance.backup_failed"
                :size="15"
                class="negative"
              />
              {{
                overview.maintenance.backup_failed
                  ? t("settingsOverhaul.statusBackupFailed")
                  : overview.maintenance.last_backup_at_ms
                    ? date(overview.maintenance.last_backup_at_ms)
                    : t("settingsOverhaul.statusBackupPending")
              }}
            </template>
            <template v-else>—</template>
          </span>
        </div>

        <div class="system-status-item">
          <span class="system-status-label">{{ t("settingsOverhaul.statusWal") }}</span>
          <span class="system-status-value">
            <template v-if="overview">
              <AlertTriangle
                v-if="overview.maintenance.wal_warning"
                :size="15"
                class="warning-text"
              />
              <CheckCircle2 v-else :size="15" class="positive" />
              {{
                overview.maintenance.wal_warning
                  ? t("settingsOverhaul.statusWalWarning")
                  : t("settingsOverhaul.statusWalNormal")
              }}
            </template>
            <template v-else>—</template>
          </span>
        </div>

        <div class="system-status-item">
          <span class="system-status-label">{{ t("settingsOverhaul.statusEndpoints") }}</span>
          <span class="system-status-value num">
            {{
              t("settingsOverhaul.statusEndpointsValue", {
                healthy: endpointSummary.healthy,
                total: endpointSummary.total,
              })
            }}
          </span>
        </div>
      </div>

      <!-- Read-only operational diagnostics summary -->
      <div class="ops-slot-container" data-ops-summary-slot>
        <SystemOpsCard @navigate-access="emit('navigateAccess')" />
      </div>
    </section>
  </div>
</template>
