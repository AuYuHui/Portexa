import type {
  Account,
  Endpoint,
  EndpointHealthStatus,
  Server,
} from "../../types";

export type SettingsTab = "access" | "collection" | "security";

export const SETTINGS_TABS: readonly SettingsTab[] = [
  "access",
  "collection",
  "security",
];

export function resolveSettingsTab(value: unknown): SettingsTab {
  const raw = Array.isArray(value) ? value[0] : value;
  if (raw === "access" || raw === "collection" || raw === "security") {
    return raw;
  }
  return "access";
}

export interface SetupStepperState {
  hasServer: boolean;
  hasVerifiedEndpoint: boolean;
  hasHealthySample: boolean;
  serverCount: number;
  verifiedEndpointCount: number;
  accountCount: number;
  healthyAccountCount: number;
  completedSteps: number;
  allDone: boolean;
}

export function isAccountSamplingHealthy(account: Account): boolean {
  return Boolean(
    account.sync_enabled &&
      account.snapshot !== null &&
      account.sync_state === "succeeded" &&
      !account.stale,
  );
}

export function isEndpointVerifiedActive(endpoint: Endpoint): boolean {
  return endpoint.state === "reviewed" && endpoint.risk_accepted_at_ms !== null;
}

export function evaluateSetupStepper(
  servers: readonly Server[] | undefined,
  accounts: readonly Account[] | undefined,
): SetupStepperState {
  const serverList = servers ?? [];
  const accountList = accounts ?? [];

  let verifiedEndpointCount = 0;
  for (const server of serverList) {
    for (const endpoint of server.endpoints) {
      if (isEndpointVerifiedActive(endpoint)) {
        verifiedEndpointCount += 1;
      }
    }
  }

  const healthyAccountCount = accountList.filter(
    isAccountSamplingHealthy,
  ).length;

  const hasServer = serverList.length > 0;
  const hasVerifiedEndpoint = verifiedEndpointCount > 0;
  const hasHealthySample = healthyAccountCount > 0;
  const completedSteps =
    Number(hasServer) + Number(hasVerifiedEndpoint) + Number(hasHealthySample);

  return {
    hasServer,
    hasVerifiedEndpoint,
    hasHealthySample,
    serverCount: serverList.length,
    verifiedEndpointCount,
    accountCount: accountList.length,
    healthyAccountCount,
    completedSteps,
    allDone: hasServer && hasVerifiedEndpoint && hasHealthySample,
  };
}

export function isStepperCollapsed(
  allDone: boolean,
  manualExpanded: boolean | null,
): boolean {
  if (manualExpanded !== null) {
    return !manualExpanded;
  }
  return allDone;
}

const VALID_HEALTH_STATUSES = new Set<EndpointHealthStatus>([
  "healthy",
  "degraded",
  "circuit_open",
  "retired",
  "untested",
]);

export function resolveEndpointHealthStatus(
  endpoint: Endpoint,
  nowMs = Date.now(),
): EndpointHealthStatus {
  if (endpoint.state === "retired") {
    return "retired";
  }
  if (
    endpoint.health_status &&
    VALID_HEALTH_STATUSES.has(endpoint.health_status)
  ) {
    return endpoint.health_status;
  }
  if (
    typeof endpoint.circuit_open_until_ms === "number" &&
    endpoint.circuit_open_until_ms > nowMs
  ) {
    return "circuit_open";
  }
  if ((endpoint.consecutive_failures ?? 0) > 0) {
    return "degraded";
  }
  if (
    endpoint.last_success_at_ms != null ||
    endpoint.last_latency_ms != null
  ) {
    return "healthy";
  }
  return "untested";
}

export type BadgeTone = "good" | "warning" | "danger" | "neutral" | "info";

export function endpointHealthTone(status: EndpointHealthStatus): BadgeTone {
  switch (status) {
    case "healthy":
      return "good";
    case "degraded":
      return "warning";
    case "circuit_open":
      return "danger";
    case "retired":
    case "untested":
    default:
      return "neutral";
  }
}

export function isEndpointHealthyUsable(
  endpoint: Endpoint,
  nowMs = Date.now(),
): boolean {
  if (!isEndpointVerifiedActive(endpoint)) {
    return false;
  }
  const status = resolveEndpointHealthStatus(endpoint, nowMs);
  return status === "healthy";
}

export interface ServerRedundancyStatus {
  healthyCount: number;
  activeCount: number;
  totalCount: number;
  singlePointRisk: boolean;
  noHealthyEndpoint: boolean;
  singlePointAccounts: string[];
}

export function evaluateServerRedundancy(
  server: Server,
  accounts: readonly Account[] | undefined,
  nowMs = Date.now(),
): ServerRedundancyStatus {
  const totalCount = server.endpoints.length;
  const computedActiveCount = server.endpoints.filter(
    isEndpointVerifiedActive,
  ).length;
  const computedHealthyCount = server.endpoints.filter((endpoint) =>
    isEndpointHealthyUsable(endpoint, nowMs),
  ).length;

  const activeCount =
    typeof server.active_endpoints_count === "number"
      ? server.active_endpoints_count
      : computedActiveCount;
  const healthyCount =
    typeof server.healthy_endpoints_count === "number"
      ? server.healthy_endpoints_count
      : computedHealthyCount;

  const endpointById = new Map<string, Endpoint>();
  for (const endpoint of server.endpoints) {
    endpointById.set(endpoint.id, endpoint);
  }

  const singlePointAccounts: string[] = [];
  for (const account of accounts ?? []) {
    if (account.server_id !== server.id || !account.sync_enabled) continue;
    const boundIds = Array.from(
      new Set([account.endpoint_id, ...(account.backup_endpoint_ids ?? [])]),
    ).filter(Boolean);
    const healthyBoundCount = boundIds.filter((id) => {
      const ep = endpointById.get(id);
      return ep ? isEndpointHealthyUsable(ep, nowMs) : false;
    }).length;
    if (healthyBoundCount <= 1) {
      singlePointAccounts.push(account.label || String(account.login));
    }
  }

  return {
    healthyCount,
    activeCount,
    totalCount,
    singlePointRisk: totalCount > 0 && healthyCount <= 1,
    noHealthyEndpoint: totalCount > 0 && healthyCount === 0,
    singlePointAccounts,
  };
}

export function endpointBoundCount(
  endpoint: Endpoint,
  accounts: readonly Account[] | undefined,
): number {
  if (typeof endpoint.bound_accounts_count === "number") {
    return endpoint.bound_accounts_count;
  }
  let count = 0;
  for (const account of accounts ?? []) {
    if (
      account.endpoint_id === endpoint.id ||
      account.backup_endpoint_ids?.includes(endpoint.id)
    ) {
      count += 1;
    }
  }
  return count;
}

export interface RetireImpact {
  boundAccounts: number;
  causesSinglePoint: boolean;
}

export function assessRetireImpact(
  server: Server,
  endpoint: Endpoint,
  accounts: readonly Account[] | undefined,
  nowMs = Date.now(),
): RetireImpact {
  const boundAccounts = endpointBoundCount(endpoint, accounts);
  const remainingHealthy = server.endpoints.filter(
    (item) => item.id !== endpoint.id && isEndpointHealthyUsable(item, nowMs),
  ).length;
  const remainingActive = server.endpoints.filter(
    (item) => item.id !== endpoint.id && isEndpointVerifiedActive(item),
  ).length;

  return {
    boundAccounts,
    causesSinglePoint: remainingHealthy <= 1 || remainingActive <= 1,
  };
}

export function normalizeEndpointErrorCode(
  errorCode: string | null | undefined,
): string {
  switch (errorCode) {
    case "dial_timeout":
    case "read_timeout":
      return "timeout";
    case "conn_refused":
      return "connection";
    default:
      return errorCode ?? "";
  }
}
