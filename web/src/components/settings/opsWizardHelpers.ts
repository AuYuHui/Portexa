import type { Endpoint, Server, SystemStatus } from "../../types";
import {
  isEndpointVerifiedActive,
  resolveEndpointHealthStatus,
} from "./settingsHelpers";

export const OPS_WAL_WARNING_BYTES = 64 * 1024 * 1024;

function trimTrailingZeros(value: string): string {
  return value.replace(/\.0+$/, "").replace(/(\.\d*[1-9])0+$/, "$1");
}

export function formatBytes(bytes: number | null | undefined): string {
  if (typeof bytes !== "number" || !Number.isFinite(bytes) || bytes <= 0) {
    return "0 B";
  }
  const KB = 1024;
  const MB = 1024 * 1024;
  const GB = 1024 * 1024 * 1024;
  if (bytes < KB) {
    return `${Math.floor(bytes)} B`;
  }
  if (bytes < MB) {
    return `${trimTrailingZeros((bytes / KB).toFixed(1))} KB`;
  }
  if (bytes < GB) {
    return `${trimTrailingZeros((bytes / MB).toFixed(2))} MB`;
  }
  return `${trimTrailingZeros((bytes / GB).toFixed(2))} GB`;
}

export type SystemOpsSeverity = "healthy" | "warning" | "danger";

export interface SystemOpsAlertSummary {
  severity: SystemOpsSeverity;
  hasEndpointIssue: boolean;
  hasWalWarning: boolean;
  hasBackupWarning: boolean;
  openCircuitsCount: number;
  degradedEndpointsCount: number;
}

export function evaluateSystemOpsAlert(
  status: SystemStatus | null | undefined,
): SystemOpsAlertSummary {
  if (!status) {
    return {
      severity: "healthy",
      hasEndpointIssue: false,
      hasWalWarning: false,
      hasBackupWarning: false,
      openCircuitsCount: 0,
      degradedEndpointsCount: 0,
    };
  }
  const openCircuitsCount = Math.max(0, status.endpoints.open_circuits_count);
  const degradedEndpointsCount = Math.max(
    0,
    status.endpoints.degraded_endpoints_count,
  );
  const hasEndpointIssue = openCircuitsCount > 0 || degradedEndpointsCount > 0;
  const hasWalWarning = status.storage.wal_size_bytes > OPS_WAL_WARNING_BYTES;
  const hasBackupWarning = status.storage.backup_count === 0;

  let severity: SystemOpsSeverity = "healthy";
  if (openCircuitsCount > 0) {
    severity = "danger";
  } else if (degradedEndpointsCount > 0 || hasWalWarning) {
    severity = "warning";
  }

  return {
    severity,
    hasEndpointIssue,
    hasWalWarning,
    hasBackupWarning,
    openCircuitsCount,
    degradedEndpointsCount,
  };
}

export type ServerRegistrationMode =
  | "created"
  | "endpoint_added"
  | "endpoint_verified";

export interface ServerRegistrationResult {
  serverId: string;
  serverName: string;
  brokerName: string;
  protocol: "mt4" | "mt5";
  mode: ServerRegistrationMode;
  hasVerifiedEndpoint: boolean;
  pendingEndpoint?: Endpoint;
}

export interface OpsWizardState {
  banner: ServerRegistrationResult | null;
  preselectedServerId?: string;
  preselectedEndpointId?: string;
}

export function createInitialWizardState(): OpsWizardState {
  return {
    banner: null,
    preselectedServerId: undefined,
    preselectedEndpointId: undefined,
  };
}

export function findNewlyRegisteredServer(
  beforeIds: ReadonlySet<string>,
  afterServers: readonly Server[] | undefined,
): Server | undefined {
  if (!afterServers?.length) return undefined;
  let newest: Server | undefined;
  for (const server of afterServers) {
    if (!beforeIds.has(server.id)) {
      newest = server;
    }
  }
  return newest;
}

export function buildServerRegistrationResult(
  server: Pick<Server, "id" | "server_name" | "broker_name" | "protocol"> & {
    endpoints?: Endpoint[];
  },
  mode: ServerRegistrationMode,
  createdEndpoint?: Endpoint,
): ServerRegistrationResult {
  const endpoints = server.endpoints ?? [];
  const hasVerifiedEndpoint =
    (createdEndpoint ? isEndpointVerifiedActive(createdEndpoint) : false) ||
    endpoints.some(isEndpointVerifiedActive);
  const pendingEndpoint =
    createdEndpoint && !isEndpointVerifiedActive(createdEndpoint)
      ? createdEndpoint
      : endpoints.find((ep) => ep.state !== "retired" && !isEndpointVerifiedActive(ep));

  return {
    serverId: server.id,
    serverName: server.server_name,
    brokerName: server.broker_name,
    protocol: server.protocol,
    mode,
    hasVerifiedEndpoint,
    pendingEndpoint,
  };
}

export function pickPreferredEndpointId(
  server: Server | undefined,
  preferredEndpointId?: string,
  nowMs = Date.now(),
): string {
  if (!server) return "";
  const verified = server.endpoints.filter(isEndpointVerifiedActive);
  if (!verified.length) return "";
  if (
    preferredEndpointId &&
    verified.some((endpoint) => endpoint.id === preferredEndpointId)
  ) {
    return preferredEndpointId;
  }
  const rank = (endpoint: Endpoint): number => {
    switch (resolveEndpointHealthStatus(endpoint, nowMs)) {
      case "healthy":
        return 0;
      case "untested":
        return 1;
      case "degraded":
        return 2;
      case "circuit_open":
        return 3;
      default:
        return 4;
    }
  };
  let best = verified[0];
  let bestRank = rank(best);
  for (let i = 1; i < verified.length; i += 1) {
    const candidateRank = rank(verified[i]);
    if (candidateRank < bestRank) {
      best = verified[i];
      bestRank = candidateRank;
    }
  }
  return best.id;
}

export function applyServerRegistered(
  _state: OpsWizardState,
  result: ServerRegistrationResult,
): OpsWizardState {
  return {
    banner: result,
    preselectedServerId: result.hasVerifiedEndpoint ? result.serverId : undefined,
    preselectedEndpointId: undefined,
  };
}

export function applyEndpointVerified(
  _state: OpsWizardState,
  server: Server,
  endpointId?: string,
): OpsWizardState {
  return {
    banner: {
      serverId: server.id,
      serverName: server.server_name,
      brokerName: server.broker_name,
      protocol: server.protocol,
      mode: "endpoint_verified",
      hasVerifiedEndpoint: true,
    },
    preselectedServerId: server.id,
    preselectedEndpointId: endpointId,
  };
}

export function applyPreselectServerForAccount(
  state: OpsWizardState,
  serverId: string | undefined,
  endpointId?: string,
): OpsWizardState {
  return {
    ...state,
    preselectedServerId: serverId,
    preselectedEndpointId: endpointId,
  };
}

export function applyAccountConnected(
  state: OpsWizardState,
  connectedServerId?: string,
): OpsWizardState {
  const clearBanner =
    !connectedServerId || state.banner?.serverId === connectedServerId;
  return {
    banner: clearBanner ? null : state.banner,
    preselectedServerId: undefined,
    preselectedEndpointId: undefined,
  };
}

export function dismissWizardBanner(state: OpsWizardState): OpsWizardState {
  return {
    ...state,
    banner: null,
  };
}
