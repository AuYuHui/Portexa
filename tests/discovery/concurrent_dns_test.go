package discovery_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"portexa/internal/discovery"
)

func buildMT4MultiHostBody(hostCount int, extraDuplicatePorts bool) []byte {
	access := make([]string, 0, hostCount+2)
	for i := range hostCount {
		access = append(access, fmt.Sprintf("node-%02d.synthetic.example:443", i))
		if extraDuplicatePorts && i == 0 {
			access = append(access, fmt.Sprintf("node-%02d.synthetic.example:8443", i))
		}
	}
	payload := map[string]any{
		"result": []map[string]any{
			{
				"company": "Synthetic Concurrent Markets",
				"results": []map[string]any{
					{
						"name":    "Synthetic-Concurrent-Live",
						"access":  access,
						"is_demo": 0,
					},
				},
			},
		},
	}
	raw, _ := json.Marshal(payload)
	return raw
}

func buildMT5MultiHostBody(hostCount int) []byte {
	access := make([]string, 0, hostCount)
	for i := range hostCount {
		access = append(access, fmt.Sprintf("mt5-node-%02d.synthetic.example:2085", i))
	}
	payload := []map[string]any{
		{
			"companyName": "Synthetic MT5 Broker",
			"results": []map[string]any{
				{
					"name":   "Synthetic-MT5-Live",
					"access": access,
				},
			},
		},
	}
	raw, _ := json.Marshal(payload)
	return raw
}

func TestSearchConcurrentDNSResolutionOrderCapAndSpeed(t *testing.T) {
	// 20 distinct hosts (cap is 16), plus an extra port on host 0 to verify host deduplication.
	body := buildMT4MultiHostBody(20, true)
	var dnsCalls atomic.Int32
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	catalog := discovery.New(discovery.Options{
		AllowTarget: func(ip string) bool { return strings.HasPrefix(ip, "203.0.113.") },
		Fetch:       func(context.Context, string) ([]byte, error) { return body, nil },
		Resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
			dnsCalls.Add(1)
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)

			var idx int
			if _, err := fmt.Sscanf(host, "node-%d.synthetic.example", &idx); err != nil {
				return nil, err
			}
			// Reverse sleep delays so later hosts finish earlier than earlier hosts,
			// verifying output endpoint ordering stays deterministic.
			delay := time.Duration(16-idx) * 6 * time.Millisecond
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return []netip.Addr{netip.MustParseAddr(fmt.Sprintf("203.0.113.%d", idx+1))}, nil
		},
	})

	start := time.Now()
	list, err := catalog.Search(context.Background(), "Synthetic-Concurrent-Live")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 candidate, got %d", len(list))
	}
	if got := dnsCalls.Load(); got != 16 {
		t.Fatalf("expected exactly 16 DNS lookups (cap 16 + host dedup), got %d", got)
	}
	if maxInFlight.Load() < 4 {
		t.Fatalf("expected concurrent DNS execution, max in-flight was only %d", maxInFlight.Load())
	}
	// Serial time for 6*(1+...+16) = 816ms; concurrent should complete close to max(delay) = 96ms.
	if elapsed > 450*time.Millisecond {
		t.Fatalf("DNS lookups appeared serial: elapsed %v", elapsed)
	}

	eps := list[0].Endpoints
	// 16 distinct hosts on port 443 + node-00 reused on port 8443 = 17 endpoints in deterministic order.
	if len(eps) != 17 {
		t.Fatalf("expected 17 endpoints, got %d: %+v", len(eps), eps)
	}
	if eps[0] != (discovery.Access{IPAddress: "203.0.113.1", Port: 443}) ||
		eps[1] != (discovery.Access{IPAddress: "203.0.113.1", Port: 8443}) {
		t.Fatalf("unexpected first two endpoints: %+v", eps[:2])
	}
	for i := 1; i < 16; i++ {
		want := discovery.Access{IPAddress: fmt.Sprintf("203.0.113.%d", i+1), Port: 443}
		if eps[i+1] != want {
			t.Fatalf("endpoint[%d] = %+v, want %+v (deterministic order broken)", i+1, eps[i+1], want)
		}
	}
}

func TestSearchMT5ConcurrentDNSResolutionAndCancellation(t *testing.T) {
	body := buildMT5MultiHostBody(16)
	var dnsCalls atomic.Int32
	catalog := discovery.New(discovery.Options{
		AllowTarget: func(ip string) bool { return strings.HasPrefix(ip, "203.0.113.") },
		FetchMT5:    func(context.Context, string) ([]byte, error) { return body, nil },
		Resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
			dnsCalls.Add(1)
			var idx int
			_, _ = fmt.Sscanf(host, "mt5-node-%d.synthetic.example", &idx)
			time.Sleep(time.Duration(16-idx) * 3 * time.Millisecond)
			return []netip.Addr{netip.MustParseAddr(fmt.Sprintf("203.0.113.%d", idx+10))}, nil
		},
	})

	list, err := catalog.SearchMT5(context.Background(), "Synthetic-MT5-Live")
	if err != nil || len(list) != 1 || len(list[0].Endpoints) != 16 {
		t.Fatalf("SearchMT5 concurrent DNS failed: err=%v list=%+v", err, list)
	}
	if dnsCalls.Load() != 16 {
		t.Fatalf("expected 16 MT5 DNS lookups, got %d", dnsCalls.Load())
	}
	for i := range 16 {
		want := discovery.Access{IPAddress: fmt.Sprintf("203.0.113.%d", i+10), Port: 2085}
		if list[0].Endpoints[i] != want {
			t.Fatalf("MT5 endpoint[%d] = %+v, want %+v", i, list[0].Endpoints[i], want)
		}
	}

	// Verify outer context cancellation aborts in-flight concurrent DNS promptly.
	started := make(chan struct{}, 16)
	cancelCatalog := discovery.New(discovery.Options{
		AllowTarget: func(string) bool { return true },
		FetchMT5:    func(context.Context, string) ([]byte, error) { return body, nil },
		Resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
			started <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := cancelCatalog.SearchMT5(ctx, "Synthetic-MT5-Cancel")
		done <- err
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("SearchMT5 did not abort promptly on context cancellation")
	}
}

func BenchmarkCatalogSearchConcurrentDNS16(b *testing.B) {
	body := buildMT4MultiHostBody(16, false)
	b.ReportAllocs()
	for i := range b.N {
		catalog := discovery.New(discovery.Options{
			AllowTarget: func(ip string) bool { return strings.HasPrefix(ip, "203.0.113.") },
			Fetch:       func(context.Context, string) ([]byte, error) { return body, nil },
			Resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
				time.Sleep(10 * time.Millisecond)
				return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
			},
		})
		if _, err := catalog.Search(context.Background(), fmt.Sprintf("Query-%d", i)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCatalogParsePreludeBody(b *testing.B) {
	body := append([]byte(strings.Repeat("P", 44)), buildMT4MultiHostBody(0, false)...)
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for i := range b.N {
		catalog := discovery.New(discovery.Options{
			AllowTarget: func(string) bool { return true },
			Fetch:       func(context.Context, string) ([]byte, error) { return body, nil },
		})
		if _, err := catalog.Search(context.Background(), fmt.Sprintf("Prelude-%d", i)); err != nil {
			b.Fatal(err)
		}
	}
}
