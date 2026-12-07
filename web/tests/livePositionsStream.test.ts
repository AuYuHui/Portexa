import test from "node:test";
import assert from "node:assert/strict";
import { effectScope, nextTick, ref } from "vue";
import { APIError } from "../src/api";
import {
  buildLiveStreamUrl,
  computeBackoffDelay,
  useLivePositionsStream,
  type EventSourceLike,
} from "../src/composables/useLivePositionsStream";
import type { LivePositions } from "../src/types/livePositions";

class FakeEventSource implements EventSourceLike {
  readyState = 0;
  onopen: ((event: Event) => unknown) | null = null;
  onerror: ((event: Event) => unknown) | null = null;
  closed = false;
  readonly url: string;
  private listeners = new Map<string, Set<(event: MessageEvent<string>) => void>>();

  constructor(url: string) {
    this.url = url;
  }

  addEventListener(type: string, listener: (event: MessageEvent<string>) => void): void {
    let set = this.listeners.get(type);
    if (!set) {
      set = new Set();
      this.listeners.set(type, set);
    }
    set.add(listener);
  }

  emitOpen(): void {
    this.readyState = 1;
    this.onopen?.(new Event("open"));
  }

  emitEvent(type: string, payload: unknown): void {
    const data = typeof payload === "string" ? payload : JSON.stringify(payload);
    const event = { data } as MessageEvent<string>;
    for (const listener of this.listeners.get(type) ?? []) {
      listener(event);
    }
  }

  emitError(): void {
    this.onerror?.(new Event("error"));
  }

  close(): void {
    this.closed = true;
    this.readyState = 2;
  }
}

function makeSnapshot(accountId: string, overrides: Partial<LivePositions> = {}): LivePositions {
  return {
    account_id: accountId,
    protocol: "mt4",
    currency: "USD",
    observed_to_ms: 1_733_536_800_123,
    sync_enabled: true,
    sync_state: "succeeded",
    stale: false,
    market_rest: false,
    total_count: 1,
    floating_net_profit: "12.34",
    filtered_net_profit: "12.34",
    symbols: ["EURUSD"],
    items: [
      {
        ticket: 1001,
        symbol: "EURUSD",
        command: 0,
        digits: 5,
        lots: "0.10",
        open_time_wall: 1_733_530_000,
        open_price: "1.08000",
        current_price: "1.08123",
        profit: "12.34",
        commission: "0.00",
        swap: "0.00",
        taxes: "0.00",
        net_profit: "12.34",
        sl: "0",
        tp: "0",
      },
    ],
    balance: "1000.00",
    credit: "0",
    equity: "1012.34",
    margin: "50.00",
    stream_mode: "realtime",
    cadence_ms: 2500,
    persisted: false,
    ...overrides,
  };
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

test("buildLiveStreamUrl and computeBackoffDelay match SSE contract", () => {
  assert.equal(buildLiveStreamUrl("acc/1"), "/api/accounts/acc%2F1/stream");
  assert.equal(computeBackoffDelay(1, 1000, 15000, false), 1000);
  assert.equal(computeBackoffDelay(2, 1000, 15000, false), 2000);
  assert.equal(computeBackoffDelay(3, 1000, 15000, false), 4000);
  assert.equal(computeBackoffDelay(4, 1000, 15000, false), 8000);
  assert.equal(computeBackoffDelay(5, 1000, 15000, false), 15000);
});

test("connects only when visible, handles positions/status/heartbeat, and disconnects on background", async () => {
  const sources: FakeEventSource[] = [];
  const accountId = ref("acc-1");
  const visibility = ref(false);
  const scope = effectScope();

  const stream = scope.run(() =>
    useLivePositionsStream({
      accountId,
      visibility,
      heartbeatTimeoutMs: 500,
      createEventSource: (url) => {
        const es = new FakeEventSource(url);
        sources.push(es);
        return es;
      },
      fetchSnapshot: async (id) => makeSnapshot(id),
    }),
  )!;

  // Hidden on startup -> no connection
  assert.equal(sources.length, 0);
  assert.equal(stream.connectionState.value, "background");

  // Become visible -> opens SSE
  visibility.value = true;
  await nextTick();
  assert.equal(sources.length, 1);
  assert.equal(sources[0]!.url, "/api/accounts/acc-1/stream");
  assert.equal(stream.connectionState.value, "connecting");

  // Receive positions event
  sources[0]!.emitOpen();
  sources[0]!.emitEvent("positions", makeSnapshot("acc-1"));
  assert.equal(stream.connectionState.value, "live");
  assert.equal(stream.transport.value, "sse");
  assert.equal(stream.data.value?.floating_net_profit, "12.34");
  assert.equal(stream.cadenceMs.value, 2500);

  // Ignore mismatched account payload
  sources[0]!.emitEvent("positions", makeSnapshot("acc-other", { floating_net_profit: "-999.00" }));
  assert.equal(stream.data.value?.floating_net_profit, "12.34");

  // Status transition to market_rest
  sources[0]!.emitEvent("status", {
    account_id: "acc-1",
    stream_mode: "market_rest",
    sync_enabled: true,
    sync_state: "succeeded",
    market_rest: true,
    stale: false,
    cadence_ms: 0,
    server_time_ms: 1_733_536_810_000,
  });
  assert.equal(stream.connectionState.value, "market_rest");
  assert.equal(stream.data.value?.market_rest, true);

  // Heartbeat updates timestamp and mode
  sources[0]!.emitEvent("heartbeat", { ts: 1_733_536_825_000, stream_mode: "realtime" });
  assert.equal(stream.lastEventAtMs.value, 1_733_536_825_000);
  assert.equal(stream.connectionState.value, "live");

  // Hide page -> immediately closes EventSource
  visibility.value = false;
  await nextTick();
  assert.equal(sources[0]!.closed, true);
  assert.equal(stream.connectionState.value, "background");

  // Return to foreground -> reconnects
  visibility.value = true;
  await nextTick();
  assert.equal(sources.length, 2);
  assert.equal(sources[1]!.closed, false);

  scope.stop();
  assert.equal(sources[1]!.closed, true);
});

test("reconnects with backoff, degrades to polling on repeated failures, and recovers SSE", async () => {
  const sources: FakeEventSource[] = [];
  const fetchCalls: Array<{ id: string; method: "GET" | "POST" }> = [];
  const accountId = ref("acc-2");
  const visibility = ref(true);
  const scope = effectScope();

  const stream = scope.run(() =>
    useLivePositionsStream({
      accountId,
      visibility,
      heartbeatTimeoutMs: 2_000,
      baseBackoffMs: 20,
      maxBackoffMs: 40,
      jitter: false,
      maxFailuresBeforeFallback: 2,
      fallbackPollMs: 25,
      sseRecoveryMs: 60,
      createEventSource: (url) => {
        const es = new FakeEventSource(url);
        sources.push(es);
        return es;
      },
      fetchSnapshot: async (id, method) => {
        fetchCalls.push({ id, method });
        return makeSnapshot(id, { observed_to_ms: 1_733_536_900_000 + fetchCalls.length });
      },
    }),
  )!;

  assert.equal(sources.length, 1);

  // Failure #1 -> reconnecting with backoff + immediate GET probe
  sources[0]!.emitError();
  await sleep(10);
  assert.equal(sources[0]!.closed, true);
  assert.equal(stream.connectionState.value, "reconnecting");
  assert.equal(stream.reconnectAttempt.value, 1);
  assert.equal(fetchCalls.length, 1);
  assert.equal(fetchCalls[0]!.method, "GET");

  // Wait for backoff reconnect (source #2)
  await sleep(30);
  assert.equal(sources.length, 2);

  // Failure #2 -> reaches maxFailuresBeforeFallback -> degrades to polling
  sources[1]!.emitError();
  await sleep(10);
  assert.equal(stream.transport.value, "polling");
  assert.equal(stream.connectionState.value, "degraded");

  // Polling runs while visible
  await sleep(35);
  assert.ok(fetchCalls.some((c) => c.method === "POST"));

  // Recovery probe opens source #3
  await sleep(45);
  assert.equal(sources.length, 3);
  sources[2]!.emitOpen();
  sources[2]!.emitEvent("positions", makeSnapshot("acc-2", { floating_net_profit: "88.00" }));
  assert.equal(stream.transport.value, "sse");
  assert.equal(stream.connectionState.value, "live");
  assert.equal(stream.reconnectAttempt.value, 0);
  assert.equal(stream.data.value?.floating_net_profit, "88.00");

  scope.stop();
});

test("triggers reconnect on heartbeat timeout", async () => {
  const sources: FakeEventSource[] = [];
  const accountId = ref("acc-hb");
  const visibility = ref(true);
  const scope = effectScope();

  const stream = scope.run(() =>
    useLivePositionsStream({
      accountId,
      visibility,
      heartbeatTimeoutMs: 35,
      baseBackoffMs: 20,
      jitter: false,
      maxFailuresBeforeFallback: 3,
      createEventSource: (url) => {
        const es = new FakeEventSource(url);
        sources.push(es);
        return es;
      },
      fetchSnapshot: async (id) => makeSnapshot(id),
    }),
  )!;

  sources[0]!.emitOpen();
  sources[0]!.emitEvent("positions", makeSnapshot("acc-hb"));
  assert.equal(stream.connectionState.value, "live");

  // Wait beyond heartbeatTimeoutMs without heartbeat
  await sleep(50);
  assert.equal(sources[0]!.closed, true);
  assert.equal(stream.connectionState.value, "reconnecting");

  await sleep(35);
  assert.equal(sources.length, 2);
  scope.stop();
});

test("handles terminal stream_error (unauthorized & account_removed) without retry loops", async () => {
  const sources: FakeEventSource[] = [];
  let unauthorizedCount = 0;
  const accountId = ref("acc-term");
  const visibility = ref(true);
  const scope = effectScope();

  const stream = scope.run(() =>
    useLivePositionsStream({
      accountId,
      visibility,
      baseBackoffMs: 15,
      jitter: false,
      createEventSource: (url) => {
        const es = new FakeEventSource(url);
        sources.push(es);
        return es;
      },
      fetchSnapshot: async (id) => makeSnapshot(id),
      onUnauthorized: () => {
        unauthorizedCount += 1;
      },
    }),
  )!;

  sources[0]!.emitEvent("stream_error", { code: "unauthorized", message: "请登录后继续" });
  await sleep(30);
  assert.equal(unauthorizedCount, 1);
  assert.equal(stream.connectionState.value, "error");
  assert.equal(stream.errorCode.value, "unauthorized");
  assert.equal(sources.length, 1);

  // Switch account -> fresh stream, then account_removed
  accountId.value = "acc-removed";
  await nextTick();
  assert.equal(sources.length, 2);
  sources[1]!.emitEvent("stream_error", { code: "account_removed", message: "gone" });
  await sleep(30);
  assert.equal(stream.connectionState.value, "error");
  assert.equal(stream.errorCode.value, "account_removed");
  assert.equal(sources.length, 2);

  // Also check 404 from fallback probe halts retries
  accountId.value = "acc-404";
  await nextTick();
  scope.stop();

  const scope2 = effectScope();
  const sources2: FakeEventSource[] = [];
  const stream2 = scope2.run(() =>
    useLivePositionsStream({
      accountId: ref("acc-404"),
      visibility: ref(true),
      baseBackoffMs: 15,
      jitter: false,
      createEventSource: (url) => {
        const es = new FakeEventSource(url);
        sources2.push(es);
        return es;
      },
      fetchSnapshot: async () => {
        throw new APIError(404, "记录不存在");
      },
    }),
  )!;
  sources2[0]!.emitError();
  await sleep(30);
  assert.equal(stream2.connectionState.value, "error");
  assert.equal(stream2.errorCode.value, "account_removed");
  assert.equal(sources2.length, 1);
  scope2.stop();
});

test("falls back immediately to polling when EventSource is unavailable and pauses in background", async () => {
  const visibility = ref(true);
  let calls = 0;
  const scope = effectScope();

  const stream = scope.run(() =>
    useLivePositionsStream({
      accountId: ref("acc-no-es"),
      visibility,
      fallbackPollMs: 25,
      createEventSource: null,
      fetchSnapshot: async (id) => {
        calls += 1;
        return makeSnapshot(id, { observed_to_ms: 1_733_537_000_000 + calls });
      },
    }),
  )!;

  await sleep(45);
  assert.equal(stream.transport.value, "polling");
  assert.equal(stream.connectionState.value, "degraded");
  assert.ok(calls >= 2);

  visibility.value = false;
  await nextTick();
  const countWhenHidden = calls;
  await sleep(60);
  assert.equal(calls, countWhenHidden);
  assert.equal(stream.connectionState.value, "background");

  scope.stop();
});
