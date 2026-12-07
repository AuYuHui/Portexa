import type { Position } from "../types";

export type LiveStreamMode = "realtime" | "market_rest" | "paused" | "degraded";

export type LiveConnectionState =
  | "idle"
  | "connecting"
  | "live"
  | "market_rest"
  | "paused"
  | "reconnecting"
  | "degraded"
  | "background"
  | "error";

export type LiveTransport = "idle" | "sse" | "polling";

export interface LivePositions {
  account_id: string;
  protocol: "mt4" | "mt5";
  currency: string;
  observed_to_ms: number | null;
  sync_enabled: boolean;
  sync_state: string;
  stale: boolean;
  market_rest: boolean;
  total_count: number | null;
  floating_net_profit: string | null;
  filtered_net_profit: string | null;
  symbols: string[];
  items: Position[];
  balance?: string | null;
  credit?: string | null;
  equity?: string | null;
  margin?: string | null;
  stream_mode?: LiveStreamMode;
  cadence_ms?: number;
  persisted?: boolean;
}

export interface LiveStreamStatusEvent {
  account_id: string;
  stream_mode: LiveStreamMode;
  sync_enabled: boolean;
  sync_state: string;
  market_rest: boolean;
  stale: boolean;
  cadence_ms: number;
  server_time_ms: number;
}

export interface LiveStreamHeartbeatEvent {
  ts: number;
  stream_mode?: LiveStreamMode;
}

export interface LiveStreamErrorEvent {
  code: "account_removed" | "unauthorized" | "unavailable" | string;
  message?: string;
}

export interface LivePositionsFilter {
  symbol: string;
  side: "" | "buy" | "sell";
  lossOnly: boolean;
}
