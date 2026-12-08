import test from "node:test";
import assert from "node:assert/strict";
import type { Account, Endpoint, Server, Snapshot } from "../src/types";
import {
  assessRetireImpact,
  endpointBoundCount,
  endpointHealthTone,
  evaluateServerRedundancy,
  evaluateSetupStepper,
  isAccountSamplingHealthy,
  isStepperCollapsed,
  normalizeEndpointErrorCode,
  resolveEndpointHealthStatus,
  resolveSettingsTab,
} from "../src/components/settings/settingsHelpers";

function makeSnapshot(overrides: Partial<Snapshot> = {}): Snapshot {
  return {
    id: "snap-1",
    account_id: "acc-1",
    sync_run_id: "run-1",
    observed_from_ms: 1_700_000_000_000,
    observed_to_ms: 1_700_000_001_000,
    native_currency: "USD",
    usd_scale: "1",
    unit_revision: 1,
    balance: "1000.00",
    credit: "0.00",
    equity: "1000.00",
    floating_net_profit: "0.00",
    margin: "0.00",
    margin_available: true,
    margin_level: null,
    leverage: 100,
    ...overrides,
  };
}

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
    last_latency_ms: 42,
    consecutive_failures: 0,
    last_error_code: null,
    last_error: null,
    last_success_at_ms: 1_700_000_100_000,
    last_failure_at_ms: null,
    circuit_open_until_ms: null,
    bound_accounts_count: 1,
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

function makeAccount(overrides: Partial<Account> = {}): Account {
  return {
    id: "acc-1",
    protocol: "mt4",
    server_id: "srv-1",
    server_name: "Synthetic-Live01",
    broker_name: "Synthetic Broker",
    endpoint_id: "ep-1",
    backup_endpoint_ids: [],
    last_collection_revision: 1,
    endpoint_approved: true,
    login: 100001,
    label: "Main USD",
    confirmed_currency: "USD",
    unit_confirmed: true,
    configured_unit_confirmed: true,
    config_version: 1,
    sync_enabled: true,
    next_sync_at_ms: 1_700_000_060_000,
    sync_state: "succeeded",
    snapshot: makeSnapshot(),
    last_run: null,
    stale: false,
    daily: {
      date: "2026-12-08",
      time_zone: "UTC",
      state: "succeeded",
      error_code: null,
      raw_status: null,
      stale: false,
      report: null,
    },
    ...overrides,
  };
}

test("resolveSettingsTab supports deep-linked query tabs and falls back to access", () => {
  assert.equal(resolveSettingsTab("access"), "access");
  assert.equal(resolveSettingsTab("collection"), "collection");
  assert.equal(resolveSettingsTab("security"), "security");
  assert.equal(resolveSettingsTab(["collection", "security"]), "collection");
  assert.equal(resolveSettingsTab("unknown"), "access");
  assert.equal(resolveSettingsTab(undefined), "access");
  assert.equal(resolveSettingsTab(null), "access");
});

test("evaluateSetupStepper requires real healthy sampling for step 3 and auto-collapses when complete", () => {
  const server = makeServer();

  // No accounts yet -> 2/3 complete, expanded
  const noAccounts = evaluateSetupStepper([server], []);
  assert.equal(noAccounts.hasServer, true);
  assert.equal(noAccounts.hasVerifiedEndpoint, true);
  assert.equal(noAccounts.hasHealthySample, false);
  assert.equal(noAccounts.completedSteps, 2);
  assert.equal(noAccounts.allDone, false);
  assert.equal(isStepperCollapsed(noAccounts.allDone, null), false);

  // Connected accounts that are not sampling healthily must NOT complete step 3
  const unhealthyAccounts = [
    makeAccount({ id: "a1", snapshot: null, sync_state: "queued" }),
    makeAccount({ id: "a2", sync_state: "failed" }),
    makeAccount({ id: "a3", stale: true }),
    makeAccount({ id: "a4", sync_enabled: false, sync_state: "paused" }),
  ];
  for (const account of unhealthyAccounts) {
    assert.equal(isAccountSamplingHealthy(account), false);
  }
  const waitingStepper = evaluateSetupStepper([server], unhealthyAccounts);
  assert.equal(waitingStepper.hasHealthySample, false);
  assert.equal(waitingStepper.allDone, false);
  assert.equal(waitingStepper.accountCount, 4);
  assert.equal(waitingStepper.healthyAccountCount, 0);
  assert.equal(isStepperCollapsed(waitingStepper.allDone, null), false);

  // One healthy account completes step 3 and triggers default collapse
  const healthyAccount = makeAccount({ id: "a5" });
  assert.equal(isAccountSamplingHealthy(healthyAccount), true);
  const doneStepper = evaluateSetupStepper(
    [server],
    [...unhealthyAccounts, healthyAccount],
  );
  assert.equal(doneStepper.hasHealthySample, true);
  assert.equal(doneStepper.healthyAccountCount, 1);
  assert.equal(doneStepper.completedSteps, 3);
  assert.equal(doneStepper.allDone, true);
  assert.equal(isStepperCollapsed(doneStepper.allDone, null), true);

  // Manual expand/collapse override
  assert.equal(isStepperCollapsed(true, true), false);
  assert.equal(isStepperCollapsed(true, false), true);
  assert.equal(isStepperCollapsed(false, false), true);
});

test("resolveEndpointHealthStatus handles explicit backend statuses, retired precedence, and fallback derivation", () => {
  const now = 1_700_000_500_000;

  assert.equal(
    resolveEndpointHealthStatus(makeEndpoint({ health_status: "healthy" }), now),
    "healthy",
  );
  assert.equal(endpointHealthTone("healthy"), "good");

  assert.equal(
    resolveEndpointHealthStatus(makeEndpoint({ health_status: "degraded" }), now),
    "degraded",
  );
  assert.equal(endpointHealthTone("degraded"), "warning");

  assert.equal(
    resolveEndpointHealthStatus(
      makeEndpoint({ health_status: "circuit_open" }),
      now,
    ),
    "circuit_open",
  );
  assert.equal(endpointHealthTone("circuit_open"), "danger");

  assert.equal(
    resolveEndpointHealthStatus(
      makeEndpoint({ state: "retired", health_status: "healthy" }),
      now,
    ),
    "retired",
  );
  assert.equal(endpointHealthTone("retired"), "neutral");

  // Fallback without explicit health_status
  assert.equal(
    resolveEndpointHealthStatus(
      makeEndpoint({
        health_status: undefined,
        circuit_open_until_ms: now + 60_000,
      }),
      now,
    ),
    "circuit_open",
  );
  assert.equal(
    resolveEndpointHealthStatus(
      makeEndpoint({
        health_status: undefined,
        circuit_open_until_ms: null,
        consecutive_failures: 2,
      }),
      now,
    ),
    "degraded",
  );
  assert.equal(
    resolveEndpointHealthStatus(
      makeEndpoint({
        health_status: undefined,
        consecutive_failures: 0,
        last_success_at_ms: null,
        last_latency_ms: null,
      }),
      now,
    ),
    "untested",
  );
  assert.equal(endpointHealthTone("untested"), "neutral");
});

test("evaluateServerRedundancy detects single-point risk for servers and active accounts", () => {
  const ep1 = makeEndpoint({ id: "ep-1", revision: 1, health_status: "healthy" });
  const ep2 = makeEndpoint({
    id: "ep-2",
    revision: 2,
    ip_address: "203.0.113.11",
    health_status: "healthy",
  });
  const ep3 = makeEndpoint({
    id: "ep-3",
    revision: 3,
    ip_address: "203.0.113.12",
    health_status: "circuit_open",
    consecutive_failures: 4,
    circuit_open_until_ms: 1_700_000_900_000,
  });

  const dualHealthyServer = makeServer({
    endpoints: [ep1, ep2],
    active_endpoints_count: 2,
    healthy_endpoints_count: 2,
  });
  const redundantAccount = makeAccount({
    id: "acc-redundant",
    label: "Dual Bound",
    endpoint_id: "ep-1",
    backup_endpoint_ids: ["ep-2"],
  });
  const singleBoundAccount = makeAccount({
    id: "acc-single",
    label: "Single Bound",
    endpoint_id: "ep-1",
    backup_endpoint_ids: [],
  });
  const pausedAccount = makeAccount({
    id: "acc-paused",
    label: "Paused Account",
    endpoint_id: "ep-1",
    backup_endpoint_ids: [],
    sync_enabled: false,
  });

  const okStatus = evaluateServerRedundancy(dualHealthyServer, [
    redundantAccount,
    pausedAccount,
  ]);
  assert.equal(okStatus.healthyCount, 2);
  assert.equal(okStatus.activeCount, 2);
  assert.equal(okStatus.singlePointRisk, false);
  assert.equal(okStatus.noHealthyEndpoint, false);
  assert.deepEqual(okStatus.singlePointAccounts, []);

  // Even when the server has 2 healthy endpoints, an active account bound to only 1 is flagged
  const accountSpof = evaluateServerRedundancy(dualHealthyServer, [
    redundantAccount,
    singleBoundAccount,
    pausedAccount,
  ]);
  assert.equal(accountSpof.singlePointRisk, false);
  assert.deepEqual(accountSpof.singlePointAccounts, ["Single Bound"]);

  // Server with 1 healthy + 1 circuit_open endpoint triggers server-level single-point warning
  const degradedServer = makeServer({
    endpoints: [ep1, ep3],
    active_endpoints_count: 2,
    healthy_endpoints_count: 1,
  });
  const degradedStatus = evaluateServerRedundancy(degradedServer, [
    makeAccount({
      label: "Failover Target",
      endpoint_id: "ep-1",
      backup_endpoint_ids: ["ep-3"],
    }),
  ]);
  assert.equal(degradedStatus.singlePointRisk, true);
  assert.equal(degradedStatus.noHealthyEndpoint, false);
  assert.deepEqual(degradedStatus.singlePointAccounts, ["Failover Target"]);

  // Server with 0 healthy endpoints triggers high-risk noHealthyEndpoint
  const downServer = makeServer({
    endpoints: [ep3],
    active_endpoints_count: 1,
    healthy_endpoints_count: 0,
  });
  const downStatus = evaluateServerRedundancy(downServer, []);
  assert.equal(downStatus.singlePointRisk, true);
  assert.equal(downStatus.noHealthyEndpoint, true);
});

test("assessRetireImpact and endpointBoundCount identify retirement risk and error code mapping", () => {
  const ep1 = makeEndpoint({
    id: "ep-1",
    bound_accounts_count: undefined,
    health_status: "healthy",
  });
  const ep2 = makeEndpoint({
    id: "ep-2",
    revision: 2,
    bound_accounts_count: 2,
    health_status: "healthy",
  });
  const server = makeServer({ endpoints: [ep1, ep2] });
  const accounts = [
    makeAccount({ id: "a1", endpoint_id: "ep-1", backup_endpoint_ids: ["ep-2"] }),
    makeAccount({ id: "a2", endpoint_id: "ep-2", backup_endpoint_ids: [] }),
  ];

  assert.equal(endpointBoundCount(ep1, accounts), 1);
  assert.equal(endpointBoundCount(ep2, accounts), 2);

  const impact = assessRetireImpact(server, ep1, accounts);
  assert.equal(impact.boundAccounts, 1);
  assert.equal(impact.causesSinglePoint, true);

  assert.equal(normalizeEndpointErrorCode("dial_timeout"), "timeout");
  assert.equal(normalizeEndpointErrorCode("read_timeout"), "timeout");
  assert.equal(normalizeEndpointErrorCode("conn_refused"), "connection");
  assert.equal(normalizeEndpointErrorCode("server_rejected"), "server_rejected");
});
