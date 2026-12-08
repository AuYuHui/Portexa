import test from "node:test";
import assert from "node:assert/strict";
import type { Endpoint, Server, SystemStatus } from "../src/types";
import {
  OPS_WAL_WARNING_BYTES,
  applyAccountConnected,
  applyEndpointVerified,
  applyPreselectServerForAccount,
  applyServerRegistered,
  buildServerRegistrationResult,
  createInitialWizardState,
  dismissWizardBanner,
  evaluateSystemOpsAlert,
  findNewlyRegisteredServer,
  formatBytes,
  pickPreferredEndpointId,
} from "../src/components/settings/opsWizardHelpers";

function makeEndpoint(overrides: Partial<Endpoint> = {}): Endpoint {
  return {
    id: "ep-1",
    revision: 1,
    ip_address: "203.0.113.10",
    port: 443,
    state: "reviewed",
    evidence_ref: "directory",
    reviewed_at_ms: 1_700_000_000_000,
    risk_accepted_at_ms: 1_700_000_000_000,
    health_status: "healthy",
    last_latency_ms: 35,
    consecutive_failures: 0,
    last_error_code: null,
    last_error: null,
    last_success_at_ms: 1_700_000_100_000,
    last_failure_at_ms: null,
    circuit_open_until_ms: null,
    bound_accounts_count: 0,
    ...overrides,
  };
}

function makeServer(overrides: Partial<Server> = {}): Server {
  return {
    id: "srv-1",
    protocol: "mt4",
    broker_name: "Synthetic Broker",
    server_name: "Synthetic-Live01",
    endpoints: [makeEndpoint()],
    time_zone: "UTC",
    time_zone_verified: true,
    time_ruleset_id: "automatic",
    ...overrides,
  };
}

function makeSystemStatus(overrides: Partial<SystemStatus> = {}): SystemStatus {
  return {
    storage: {
      sqlite_size_bytes: 2 * 1024 * 1024,
      wal_size_bytes: 128 * 1024,
      journal_mode: "wal",
      backup_count: 3,
      latest_backup_at_ms: 1_700_000_000_000,
    },
    streams: {
      active_sessions_count: 2,
      connected_accounts_count: 2,
      enabled_accounts_count: 3,
    },
    endpoints: {
      open_circuits_count: 0,
      degraded_endpoints_count: 0,
      open_circuits: [],
    },
    collected_at_ms: 1_700_000_500_000,
    ...overrides,
  };
}

test("formatBytes formats B, KB, MB, GB and handles invalid inputs safely", () => {
  assert.equal(formatBytes(0), "0 B");
  assert.equal(formatBytes(-128), "0 B");
  assert.equal(formatBytes(Number.NaN), "0 B");
  assert.equal(formatBytes(null), "0 B");
  assert.equal(formatBytes(undefined), "0 B");
  assert.equal(formatBytes(512), "512 B");
  assert.equal(formatBytes(1024), "1 KB");
  assert.equal(formatBytes(1536), "1.5 KB");
  assert.equal(formatBytes(1024 * 1024), "1 MB");
  assert.equal(formatBytes(1.5 * 1024 * 1024), "1.5 MB");
  assert.equal(formatBytes(2.25 * 1024 * 1024 * 1024), "2.25 GB");
});

test("evaluateSystemOpsAlert classifies healthy, warning, and danger states", () => {
  const emptyAlert = evaluateSystemOpsAlert(undefined);
  assert.equal(emptyAlert.severity, "healthy");
  assert.equal(emptyAlert.hasEndpointIssue, false);

  const healthy = evaluateSystemOpsAlert(makeSystemStatus());
  assert.equal(healthy.severity, "healthy");
  assert.equal(healthy.hasEndpointIssue, false);
  assert.equal(healthy.hasWalWarning, false);
  assert.equal(healthy.hasBackupWarning, false);

  // Degraded endpoint triggers warning + endpoint issue banner
  const degraded = evaluateSystemOpsAlert(
    makeSystemStatus({
      endpoints: {
        open_circuits_count: 0,
        degraded_endpoints_count: 2,
        open_circuits: [],
      },
    }),
  );
  assert.equal(degraded.severity, "warning");
  assert.equal(degraded.hasEndpointIssue, true);
  assert.equal(degraded.degradedEndpointsCount, 2);

  // Large WAL triggers warning even without endpoint issues
  const walHigh = evaluateSystemOpsAlert(
    makeSystemStatus({
      storage: {
        sqlite_size_bytes: 10 * 1024 * 1024,
        wal_size_bytes: OPS_WAL_WARNING_BYTES + 1,
        journal_mode: "wal",
        backup_count: 0,
        latest_backup_at_ms: null,
      },
    }),
  );
  assert.equal(walHigh.severity, "warning");
  assert.equal(walHigh.hasWalWarning, true);
  assert.equal(walHigh.hasBackupWarning, true);
  assert.equal(walHigh.hasEndpointIssue, false);

  // Open circuit escalates to danger
  const circuitOpen = evaluateSystemOpsAlert(
    makeSystemStatus({
      endpoints: {
        open_circuits_count: 1,
        degraded_endpoints_count: 1,
        open_circuits: [
          {
            server_id: "srv-1",
            server_name: "Synthetic-Live01",
            endpoint_id: "ep-9",
            protocol: "mt4",
            consecutive_failures: 3,
            circuit_open_until_ms: 1_700_000_900_000,
            last_error_code: "dial_timeout",
          },
        ],
      },
    }),
  );
  assert.equal(circuitOpen.severity, "danger");
  assert.equal(circuitOpen.hasEndpointIssue, true);
  assert.equal(circuitOpen.openCircuitsCount, 1);
});

test("server registration to account preselection wizard state flow", () => {
  const existing = makeServer({ id: "srv-old", server_name: "Old-Server" });
  const newlyDiscovered = makeServer({
    id: "srv-new",
    server_name: "Discovered-Live",
    endpoints: [makeEndpoint({ id: "ep-disc-1", health_status: "untested" })],
  });

  // Diff finds newly added directory server
  const found = findNewlyRegisteredServer(new Set([existing.id]), [
    existing,
    newlyDiscovered,
  ]);
  assert.equal(found?.id, "srv-new");
  assert.equal(findNewlyRegisteredServer(new Set([existing.id]), [existing]), undefined);

  // Path 1: Directory registration immediately unlocks account connection with preselected server_id
  let state = createInitialWizardState();
  const discoveredResult = buildServerRegistrationResult(
    newlyDiscovered,
    "created",
  );
  assert.equal(discoveredResult.hasVerifiedEndpoint, true);
  assert.equal(discoveredResult.pendingEndpoint, undefined);

  state = applyServerRegistered(state, discoveredResult);
  assert.equal(state.banner?.serverId, "srv-new");
  assert.equal(state.banner?.hasVerifiedEndpoint, true);
  assert.equal(state.preselectedServerId, "srv-new");

  // Completing account connection clears banner and preselection
  state = applyAccountConnected(state, "srv-new");
  assert.equal(state.banner, null);
  assert.equal(state.preselectedServerId, undefined);

  // Path 2: Manual server registration starts pending -> verify endpoint -> preselect server & endpoint
  const pendingEp = makeEndpoint({
    id: "ep-manual-1",
    state: "pending",
    reviewed_at_ms: null,
    risk_accepted_at_ms: null,
    health_status: "untested",
  });
  const manualServer = makeServer({
    id: "srv-manual",
    protocol: "mt5",
    server_name: "Manual-MT5",
    endpoints: [pendingEp],
  });
  const manualResult = buildServerRegistrationResult(
    manualServer,
    "created",
    pendingEp,
  );
  assert.equal(manualResult.hasVerifiedEndpoint, false);
  assert.equal(manualResult.pendingEndpoint?.id, "ep-manual-1");

  state = applyServerRegistered(state, manualResult);
  assert.equal(state.banner?.serverId, "srv-manual");
  assert.equal(state.banner?.hasVerifiedEndpoint, false);
  assert.equal(state.preselectedServerId, undefined);

  // User completes ReviewForm verification
  state = applyEndpointVerified(state, manualServer, "ep-manual-1");
  assert.equal(state.banner?.mode, "endpoint_verified");
  assert.equal(state.banner?.hasVerifiedEndpoint, true);
  assert.equal(state.preselectedServerId, "srv-manual");
  assert.equal(state.preselectedEndpointId, "ep-manual-1");

  // Direct card click preselects another server without dropping unrelated banner until connected/dismissed
  state = applyPreselectServerForAccount(state, "srv-old");
  assert.equal(state.preselectedServerId, "srv-old");
  assert.equal(state.banner?.serverId, "srv-manual");

  state = dismissWizardBanner(state);
  assert.equal(state.banner, null);
});

test("pickPreferredEndpointId prioritizes healthy verified endpoints and respects explicit selection", () => {
  const epRetired = makeEndpoint({ id: "ep-ret", revision: 4, state: "retired" });
  const epOpen = makeEndpoint({
    id: "ep-open",
    revision: 3,
    health_status: "circuit_open",
  });
  const epDegraded = makeEndpoint({
    id: "ep-deg",
    revision: 2,
    health_status: "degraded",
  });
  const epHealthy = makeEndpoint({
    id: "ep-ok",
    revision: 1,
    health_status: "healthy",
  });
  const server = makeServer({
    endpoints: [epRetired, epOpen, epDegraded, epHealthy],
  });

  // Automatically prefers healthy over newer circuit_open/degraded/retired endpoints
  assert.equal(pickPreferredEndpointId(server), "ep-ok");

  // Respects explicit verified preference when provided
  assert.equal(pickPreferredEndpointId(server, "ep-deg"), "ep-deg");

  // Ignores retired explicit preference and falls back to healthiest verified endpoint
  assert.equal(pickPreferredEndpointId(server, "ep-ret"), "ep-ok");

  // Returns empty string when server has no verified endpoints
  const pendingOnly = makeServer({
    endpoints: [
      makeEndpoint({ id: "ep-p", state: "pending", risk_accepted_at_ms: null }),
    ],
  });
  assert.equal(pickPreferredEndpointId(pendingOnly), "");
  assert.equal(pickPreferredEndpointId(undefined), "");
});
