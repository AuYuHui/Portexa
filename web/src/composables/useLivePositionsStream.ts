import {
  computed,
  onScopeDispose,
  ref,
  shallowRef,
  toValue,
  watch,
  type ComputedRef,
  type MaybeRefOrGetter,
  type Ref,
  type ShallowRef,
} from "vue";
import { api, APIError, notifySessionExpired } from "../api";
import type { Position } from "../types";
import type {
  LiveConnectionState,
  LivePositions,
  LiveStreamErrorEvent,
  LiveStreamHeartbeatEvent,
  LiveStreamMode,
  LiveStreamStatusEvent,
  LiveTransport,
} from "../types/livePositions";

export interface EventSourceLike {
  readonly readyState: number;
  onopen: ((event: Event) => unknown) | null;
  onerror: ((event: Event) => unknown) | null;
  addEventListener(type: string, listener: (event: MessageEvent<string>) => void): void;
  close(): void;
}

export interface UseLivePositionsStreamOptions {
  accountId: MaybeRefOrGetter<string>;
  enabled?: MaybeRefOrGetter<boolean>;
  heartbeatTimeoutMs?: number;
  baseBackoffMs?: number;
  maxBackoffMs?: number;
  jitter?: boolean;
  maxFailuresBeforeFallback?: number;
  fallbackPollMs?: number;
  sseRecoveryMs?: number;
  visibility?: Ref<boolean>;
  createEventSource?: ((url: string) => EventSourceLike) | null;
  fetchSnapshot?: (accountId: string, method: "GET" | "POST", signal?: AbortSignal) => Promise<LivePositions>;
  onUnauthorized?: () => void;
  now?: () => number;
}

export interface UseLivePositionsStreamReturn {
  data: ShallowRef<LivePositions | null>;
  items: ShallowRef<Position[]>;
  error: ShallowRef<Error | null>;
  errorCode: Ref<string | null>;
  isPending: ComputedRef<boolean>;
  connectionState: ComputedRef<LiveConnectionState>;
  transport: Ref<LiveTransport>;
  streamMode: Ref<LiveStreamMode | null>;
  reconnectAttempt: Ref<number>;
  lastEventAtMs: Ref<number | null>;
  cadenceMs: Ref<number | null>;
  isVisible: Ref<boolean>;
  refreshNow: () => Promise<void>;
  reconnect: () => void;
}

const DEFAULT_HEARTBEAT_TIMEOUT_MS = 45_000;
const DEFAULT_BASE_BACKOFF_MS = 1_000;
const DEFAULT_MAX_BACKOFF_MS = 15_000;
const DEFAULT_MAX_FAILURES_BEFORE_FALLBACK = 3;
const DEFAULT_FALLBACK_POLL_MS = 3_000;
const DEFAULT_SSE_RECOVERY_MS = 30_000;

export function buildLiveStreamUrl(accountId: string): string {
  return `/api/accounts/${encodeURIComponent(accountId)}/stream`;
}

export function computeBackoffDelay(
  attempt: number,
  baseMs = DEFAULT_BASE_BACKOFF_MS,
  maxMs = DEFAULT_MAX_BACKOFF_MS,
  jitter = true,
  randomFn: () => number = Math.random,
): number {
  const step = Math.max(0, attempt - 1);
  const raw = Math.min(maxMs, baseMs * Math.pow(2, step));
  if (!jitter) return Math.round(raw);
  const factor = 0.85 + randomFn() * 0.3;
  return Math.max(100, Math.round(raw * factor));
}

function inferStreamMode(payload: LivePositions | null): LiveStreamMode | null {
  if (!payload) return null;
  if (payload.stream_mode) return payload.stream_mode;
  if (!payload.sync_enabled) return "paused";
  if (payload.market_rest) return "market_rest";
  return "realtime";
}

function parseJsonEvent<T>(raw: string): T | null {
  try {
    return JSON.parse(raw) as T;
  } catch {
    return null;
  }
}

function isAbortError(err: unknown): boolean {
  return err instanceof DOMException && err.name === "AbortError"
    || (err instanceof Error && err.name === "AbortError");
}

function defaultFetchSnapshot(
  accountId: string,
  method: "GET" | "POST",
  signal?: AbortSignal,
): Promise<LivePositions> {
  return api<LivePositions>(`/accounts/${encodeURIComponent(accountId)}/positions`, method, undefined, signal);
}

export function useLivePositionsStream(
  options: UseLivePositionsStreamOptions,
): UseLivePositionsStreamReturn {
  const heartbeatTimeoutMs = options.heartbeatTimeoutMs ?? DEFAULT_HEARTBEAT_TIMEOUT_MS;
  const baseBackoffMs = options.baseBackoffMs ?? DEFAULT_BASE_BACKOFF_MS;
  const maxBackoffMs = options.maxBackoffMs ?? DEFAULT_MAX_BACKOFF_MS;
  const jitter = options.jitter ?? true;
  const maxFailuresBeforeFallback = options.maxFailuresBeforeFallback ?? DEFAULT_MAX_FAILURES_BEFORE_FALLBACK;
  const fallbackPollMs = options.fallbackPollMs ?? DEFAULT_FALLBACK_POLL_MS;
  const sseRecoveryMs = options.sseRecoveryMs ?? DEFAULT_SSE_RECOVERY_MS;
  const fetchSnapshot = options.fetchSnapshot ?? defaultFetchSnapshot;
  const onUnauthorized = options.onUnauthorized ?? notifySessionExpired;
  const now = options.now ?? (() => Date.now());

  const supportsEventSource = (): boolean => {
    if (options.createEventSource === null) return false;
    if (typeof options.createEventSource === "function") return true;
    return typeof EventSource !== "undefined";
  };

  const openSource = (url: string): EventSourceLike => {
    if (typeof options.createEventSource === "function") {
      return options.createEventSource(url);
    }
    return new EventSource(url, { withCredentials: true });
  };

  const internalVisible = ref(
    typeof document === "undefined" ? true : document.visibilityState === "visible",
  );
  const isVisible = options.visibility ?? internalVisible;

  const data = shallowRef<LivePositions | null>(null);
  const items = shallowRef<Position[]>([]);
  const error = shallowRef<Error | null>(null);
  const errorCode = ref<string | null>(null);
  const transport = ref<LiveTransport>("idle");
  const streamMode = ref<LiveStreamMode | null>(null);
  const reconnectAttempt = ref(0);
  const lastEventAtMs = ref<number | null>(null);
  const cadenceMs = ref<number | null>(null);

  const sseConnected = ref(false);
  const reconnecting = ref(false);
  const terminalError = ref<string | null>(null);

  let activeSource: EventSourceLike | null = null;
  let heartbeatTimer: ReturnType<typeof setTimeout> | null = null;
  let reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  let pollTimer: ReturnType<typeof setTimeout> | null = null;
  let recoveryTimer: ReturnType<typeof setTimeout> | null = null;
  let activeFetchController: AbortController | null = null;
  let failureCount = 0;
  let generation = 0;
  let disposed = false;

  const currentAccountId = computed(() => toValue(options.accountId) || "");
  const isEnabled = computed(() => (options.enabled === undefined ? true : Boolean(toValue(options.enabled))));
  const shouldRun = computed(() => !disposed && isEnabled.value && Boolean(currentAccountId.value) && isVisible.value);

  const connectionState = computed<LiveConnectionState>(() => {
    if (!currentAccountId.value || !isEnabled.value) return "idle";
    if (!isVisible.value) return "background";
    if (terminalError.value) return "error";
    if (transport.value === "polling") return "degraded";
    if (reconnecting.value) return "reconnecting";
    if (sseConnected.value) {
      const mode = streamMode.value ?? inferStreamMode(data.value);
      if (mode === "market_rest") return "market_rest";
      if (mode === "paused") return "paused";
      if (mode === "degraded") return "degraded";
      return "live";
    }
    return "connecting";
  });

  const isPending = computed(() =>
    Boolean(currentAccountId.value) && isEnabled.value && data.value === null && !error.value && !terminalError.value,
  );

  function clearTimers() {
    if (heartbeatTimer !== null) {
      clearTimeout(heartbeatTimer);
      heartbeatTimer = null;
    }
    if (reconnectTimer !== null) {
      clearTimeout(reconnectTimer);
      reconnectTimer = null;
    }
    if (pollTimer !== null) {
      clearTimeout(pollTimer);
      pollTimer = null;
    }
    if (recoveryTimer !== null) {
      clearTimeout(recoveryTimer);
      recoveryTimer = null;
    }
  }

  function closeSource() {
    if (activeSource) {
      activeSource.onopen = null;
      activeSource.onerror = null;
      try {
        activeSource.close();
      } catch {
        // Ignore close errors from detached streams.
      }
      activeSource = null;
    }
    sseConnected.value = false;
  }

  function abortFetch() {
    if (activeFetchController) {
      activeFetchController.abort();
      activeFetchController = null;
    }
  }

  function stopAll(resetTransport = true) {
    generation += 1;
    clearTimers();
    closeSource();
    abortFetch();
    reconnecting.value = false;
    if (resetTransport) {
      transport.value = "idle";
    }
  }

  function resetHeartbeatWatchdog(gen: number) {
    if (heartbeatTimer !== null) clearTimeout(heartbeatTimer);
    if (gen !== generation || !shouldRun.value) return;
    heartbeatTimer = setTimeout(() => {
      if (gen !== generation || !shouldRun.value) return;
      handleDisconnect(gen, true);
    }, heartbeatTimeoutMs);
  }

  function applySnapshot(payload: LivePositions) {
    if (payload.account_id !== currentAccountId.value) return;
    data.value = payload;
    if (items.value !== payload.items && (items.value.length > 0 || payload.items.length > 0)) {
      items.value = payload.items;
    }
    streamMode.value = inferStreamMode(payload);
    if (payload.cadence_ms !== undefined) {
      cadenceMs.value = payload.cadence_ms;
    }
    error.value = null;
    errorCode.value = null;
    terminalError.value = null;
  }

  async function pullFallbackSnapshot(
    gen: number,
    accountId: string,
    method: "GET" | "POST",
  ): Promise<"ok" | "terminal" | "failed"> {
    abortFetch();
    const controller = new AbortController();
    activeFetchController = controller;
    try {
      const snapshot = await fetchSnapshot(accountId, method, controller.signal);
      if (gen !== generation || accountId !== currentAccountId.value) return "ok";
      applySnapshot(snapshot);
      lastEventAtMs.value = now();
      return "ok";
    } catch (err) {
      if (gen !== generation || isAbortError(err)) return "ok";
      if (err instanceof APIError && err.status === 401) {
        enterTerminalError("unauthorized", err);
        onUnauthorized();
        return "terminal";
      }
      if (err instanceof APIError && err.status === 404) {
        enterTerminalError("account_removed", err);
        return "terminal";
      }
      if (data.value === null) {
        error.value = err instanceof Error ? err : new Error(String(err));
      }
      return "failed";
    } finally {
      if (activeFetchController === controller) {
        activeFetchController = null;
      }
    }
  }

  function enterTerminalError(code: string, err?: Error) {
    stopAll(true);
    terminalError.value = code;
    errorCode.value = code;
    if (err) {
      error.value = err;
    }
  }

  function startFallbackPolling(gen: number, accountId: string) {
    if (gen !== generation || !shouldRun.value) return;
    closeSource();
    clearTimers();
    reconnecting.value = false;
    transport.value = "polling";

    const scheduleNextPoll = () => {
      if (gen !== generation || !shouldRun.value || transport.value !== "polling") return;
      pollTimer = setTimeout(async () => {
        if (gen !== generation || !shouldRun.value || transport.value !== "polling") return;
        const passive = Boolean(data.value?.market_rest || data.value?.sync_enabled === false);
        const result = await pullFallbackSnapshot(gen, accountId, passive ? "GET" : "POST");
        if (result === "terminal") return;
        scheduleNextPoll();
      }, fallbackPollMs);
    };

    const scheduleRecovery = () => {
      if (!supportsEventSource() || gen !== generation || !shouldRun.value) return;
      if (recoveryTimer !== null) clearTimeout(recoveryTimer);
      recoveryTimer = setTimeout(() => {
        if (gen !== generation || !shouldRun.value || transport.value !== "polling") return;
        connectSSE(gen, accountId, true);
      }, sseRecoveryMs);
    };

    scheduleNextPoll();
    scheduleRecovery();
  }

  function handleDisconnect(gen: number, fromHeartbeatTimeout = false) {
    if (gen !== generation || !shouldRun.value || terminalError.value) return;
    const accountId = currentAccountId.value;
    closeSource();
    if (heartbeatTimer !== null) {
      clearTimeout(heartbeatTimer);
      heartbeatTimer = null;
    }

    failureCount += 1;
    reconnectAttempt.value = failureCount;

    if (fromHeartbeatTimeout) {
      reconnecting.value = true;
    }

    void (async () => {
      const probeResult = await pullFallbackSnapshot(gen, accountId, "GET");
      if (gen !== generation || !shouldRun.value || probeResult === "terminal") return;

      if (failureCount >= maxFailuresBeforeFallback) {
        startFallbackPolling(gen, accountId);
        return;
      }

      reconnecting.value = true;
      transport.value = "sse";
      const delay = computeBackoffDelay(failureCount, baseBackoffMs, maxBackoffMs, jitter);
      reconnectTimer = setTimeout(() => {
        if (gen !== generation || !shouldRun.value) return;
        connectSSE(gen, accountId, false);
      }, delay);
    })();
  }

  function connectSSE(gen: number, accountId: string, isRecoveryProbe: boolean) {
    if (gen !== generation || !shouldRun.value) return;
    if (!supportsEventSource()) {
      void (async () => {
        const result = await pullFallbackSnapshot(gen, accountId, "GET");
        if (result !== "terminal" && gen === generation && shouldRun.value) {
          startFallbackPolling(gen, accountId);
        }
      })();
      return;
    }

    closeSource();
    if (!isRecoveryProbe) {
      transport.value = "sse";
    }

    let source: EventSourceLike;
    try {
      source = openSource(buildLiveStreamUrl(accountId));
    } catch {
      handleDisconnect(gen);
      return;
    }

    activeSource = source;
    resetHeartbeatWatchdog(gen);

    const markStreamHealthy = () => {
      sseConnected.value = true;
      reconnecting.value = false;
      failureCount = 0;
      reconnectAttempt.value = 0;
      transport.value = "sse";
      if (pollTimer !== null) {
        clearTimeout(pollTimer);
        pollTimer = null;
      }
      if (recoveryTimer !== null) {
        clearTimeout(recoveryTimer);
        recoveryTimer = null;
      }
      resetHeartbeatWatchdog(gen);
    };

    source.onopen = () => {
      if (gen !== generation || activeSource !== source) return;
      markStreamHealthy();
    };

    source.addEventListener("positions", (event) => {
      if (gen !== generation || activeSource !== source) return;
      const payload = parseJsonEvent<LivePositions>(event.data);
      if (!payload || payload.account_id !== accountId) return;
      markStreamHealthy();
      lastEventAtMs.value = now();
      applySnapshot(payload);
    });

    source.addEventListener("status", (event) => {
      if (gen !== generation || activeSource !== source) return;
      const payload = parseJsonEvent<LiveStreamStatusEvent>(event.data);
      if (!payload || payload.account_id !== accountId) return;
      markStreamHealthy();
      streamMode.value = payload.stream_mode;
      cadenceMs.value = payload.cadence_ms ?? null;
      lastEventAtMs.value = payload.server_time_ms || now();
      if (data.value && data.value.account_id === accountId) {
        const current = data.value;
        const statusChanged =
          current.sync_enabled !== payload.sync_enabled
          || current.sync_state !== payload.sync_state
          || current.market_rest !== payload.market_rest
          || current.stale !== payload.stale
          || current.stream_mode !== payload.stream_mode
          || current.cadence_ms !== payload.cadence_ms;
        if (statusChanged) {
          data.value = {
            ...current,
            sync_enabled: payload.sync_enabled,
            sync_state: payload.sync_state,
            market_rest: payload.market_rest,
            stale: payload.stale,
            stream_mode: payload.stream_mode,
            cadence_ms: payload.cadence_ms,
          };
        }
      }
      error.value = null;
      errorCode.value = null;
    });

    source.addEventListener("heartbeat", (event) => {
      if (gen !== generation || activeSource !== source) return;
      const payload = parseJsonEvent<LiveStreamHeartbeatEvent>(event.data);
      markStreamHealthy();
      lastEventAtMs.value = payload?.ts || now();
      if (payload?.stream_mode) {
        streamMode.value = payload.stream_mode;
      }
    });

    source.addEventListener("stream_error", (event) => {
      if (gen !== generation || activeSource !== source) return;
      const payload = parseJsonEvent<LiveStreamErrorEvent>(event.data);
      const code = payload?.code || "unavailable";
      const message = payload?.message || code;
      if (code === "unauthorized") {
        enterTerminalError("unauthorized", new APIError(401, message));
        onUnauthorized();
        return;
      }
      if (code === "account_removed") {
        enterTerminalError("account_removed", new APIError(404, message));
        return;
      }
      handleDisconnect(gen);
    });

    source.onerror = () => {
      if (gen !== generation || activeSource !== source) return;
      handleDisconnect(gen);
    };
  }

  function startStream() {
    stopAll(true);
    if (!shouldRun.value) return;
    const accountId = currentAccountId.value;
    const gen = generation;
    failureCount = 0;
    reconnectAttempt.value = 0;
    terminalError.value = null;
    errorCode.value = null;
    connectSSE(gen, accountId, false);
  }

  function reconnect() {
    if (!shouldRun.value) return;
    error.value = null;
    errorCode.value = null;
    terminalError.value = null;
    startStream();
  }

  async function refreshNow() {
    const accountId = currentAccountId.value;
    if (!accountId || disposed) return;
    if (terminalError.value || (shouldRun.value && !sseConnected.value && transport.value !== "polling")) {
      reconnect();
    }
    const gen = generation;
    await pullFallbackSnapshot(gen, accountId, "GET");
  }

  watch(
    currentAccountId,
    (next, prev) => {
      if (next !== prev) {
        data.value = null;
        if (items.value.length > 0) items.value = [];
        error.value = null;
        errorCode.value = null;
        terminalError.value = null;
        streamMode.value = null;
        cadenceMs.value = null;
        lastEventAtMs.value = null;
      }
      if (shouldRun.value) {
        startStream();
      } else {
        stopAll(true);
      }
    },
    { immediate: true, flush: "sync" },
  );

  watch(
    [isVisible, isEnabled],
    ([visible, enabled]) => {
      if (visible && enabled && currentAccountId.value) {
        if (!activeSource && transport.value !== "polling" && !terminalError.value) {
          startStream();
        }
      } else {
        stopAll(true);
      }
    },
  );

  if (!options.visibility && typeof document !== "undefined") {
    const onVisibilityChange = () => {
      internalVisible.value = document.visibilityState === "visible";
    };
    const onPageHide = () => {
      internalVisible.value = false;
    };
    const onPageShow = () => {
      internalVisible.value = document.visibilityState === "visible";
    };
    document.addEventListener("visibilitychange", onVisibilityChange);
    if (typeof window !== "undefined") {
      window.addEventListener("pagehide", onPageHide);
      window.addEventListener("pageshow", onPageShow);
    }
    onScopeDispose(() => {
      document.removeEventListener("visibilitychange", onVisibilityChange);
      if (typeof window !== "undefined") {
        window.removeEventListener("pagehide", onPageHide);
        window.removeEventListener("pageshow", onPageShow);
      }
    });
  }

  onScopeDispose(() => {
    disposed = true;
    stopAll(true);
  });

  return {
    data,
    items,
    error,
    errorCode,
    isPending,
    connectionState,
    transport,
    streamMode,
    reconnectAttempt,
    lastEventAtMs,
    cadenceMs,
    isVisible,
    refreshNow,
    reconnect,
  };
}
