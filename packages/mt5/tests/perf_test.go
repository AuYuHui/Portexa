package mt5_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"portexa/mt5/internal/protocol"
)

const (
	mockWorkerModeEnv  = "PORTEXA_TEST_MT5_MOCK_WORKER_MODE"
	mockWorkerStateEnv = "PORTEXA_TEST_MT5_MOCK_WORKER_STATE"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(mockWorkerModeEnv); mode != "" {
		runMockChallengeWorker(mode, os.Getenv(mockWorkerStateEnv))
		return
	}
	code := m.Run()
	protocol.ResetChallengeWorkerPool()
	os.Exit(code)
}

// runMockChallengeWorker implements the exact binary stdio protocol of
// scripts/mt5-worker/compute.c: one 4-byte little-endian ready signal (0x01)
// on startup, followed by up to 32 (4-byte word count + count*8 input -> 8-byte result) jobs.
func runMockChallengeWorker(mode, statePath string) {
	if mode == "hang_on_ready" {
		time.Sleep(10 * time.Second)
		os.Exit(0)
	}

	var ready [4]byte
	binary.LittleEndian.PutUint32(ready[:], 1)
	if _, err := os.Stdout.Write(ready[:]); err != nil {
		os.Exit(8)
	}

	pid := uint64(os.Getpid()) & 0xFFFFFFFF
	const maxJobs = 32
	for job := uint64(0); job < maxJobs; job++ {
		if mode == "crash_after_1" && job == 1 {
			// Crash only the first worker instance once, using a sentinel file.
			if statePath != "" {
				if f, err := os.OpenFile(statePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err == nil {
					_ = f.Close()
					os.Exit(42)
				}
			}
		}

		var countBuf [4]byte
		if _, err := io.ReadFull(os.Stdin, countBuf[:]); err != nil {
			if errors.Is(err, io.EOF) {
				os.Exit(0)
			}
			os.Exit(9)
		}
		count := binary.LittleEndian.Uint32(countBuf[:])
		if count < 3 || count > 512 {
			os.Exit(9)
		}
		input := make([]byte, int(count)*8)
		if _, err := io.ReadFull(os.Stdin, input); err != nil {
			os.Exit(10)
		}
		if mode == "hang_on_job" {
			time.Sleep(10 * time.Second)
			os.Exit(0)
		}

		firstWord := binary.LittleEndian.Uint64(input[:8])
		var result uint64
		if mode == "bench" {
			result = firstWord ^ uint64(count)
		} else {
			result = (pid << 32) | ((firstWord ^ (job + 1)) & 0xFFFFFFFF)
		}
		var out [8]byte
		binary.LittleEndian.PutUint64(out[:], result)
		if _, err := os.Stdout.Write(out[:]); err != nil {
			os.Exit(11)
		}
	}
	os.Exit(0)
}

func setupMockChallengeEnv(t testing.TB, mode string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable failed: %v", err)
	}
	dir := t.TempDir()
	img := filepath.Join(dir, "synthetic-terminal-image")
	if err := os.WriteFile(img, []byte("synthetic-image"), 0o600); err != nil {
		t.Fatalf("write synthetic image failed: %v", err)
	}
	statePath := filepath.Join(dir, "worker-state")

	protocol.SetChallengeOverride(nil)
	protocol.ResetChallengeWorkerPool()
	t.Setenv("MT5_COMPUTE_WORKER", exe)
	t.Setenv("MT5_TERMINAL_IMAGE", img)
	t.Setenv(mockWorkerModeEnv, mode)
	t.Setenv(mockWorkerStateEnv, statePath)
	t.Cleanup(func() {
		protocol.SetChallengeWorkerTimeout(0)
		protocol.ResetChallengeWorkerPool()
	})
	return statePath
}

func syntheticChallenge(seed uint64) []byte {
	buf := make([]byte, 48)
	binary.LittleEndian.PutUint64(buf[0:8], seed)
	binary.LittleEndian.PutUint64(buf[8:16], seed^0x55AA55AA)
	return buf
}

func TestChallengeWorkerPoolReusesAndRotatesAtMaxJobs(t *testing.T) {
	setupMockChallengeEnv(t, "normal")

	var firstPID uint64
	for i := range 32 {
		val, err := protocol.ComputeChallenge(syntheticChallenge(uint64(100 + i)))
		if err != nil {
			t.Fatalf("job %d failed: %v", i, err)
		}
		pid := val >> 32
		low := val & 0xFFFFFFFF
		wantLow := (uint64(100+i) ^ uint64(i+1)) & 0xFFFFFFFF
		if low != wantLow {
			t.Fatalf("job %d low mismatch: got %#x, want %#x", i, low, wantLow)
		}
		if i == 0 {
			firstPID = pid
		} else if pid != firstPID {
			t.Fatalf("job %d spawned unexpected worker pid %d (want reused pid %d)", i, pid, firstPID)
		}
	}

	// The 33rd job must seamlessly rotate to a fresh worker process (job index resets to 1).
	val, err := protocol.ComputeChallenge(syntheticChallenge(999))
	if err != nil {
		t.Fatalf("job 33 after rotation failed: %v", err)
	}
	nextPID := val >> 32
	if nextPID == firstPID {
		t.Fatalf("expected worker rotation after 32 jobs, still got pid %d", nextPID)
	}
	if low := val & 0xFFFFFFFF; low != ((uint64(999) ^ 1) & 0xFFFFFFFF) {
		t.Fatalf("rotated worker job counter did not reset: got %#x", low)
	}
}

func TestChallengeWorkerPoolAutoRecoversAfterCrash(t *testing.T) {
	setupMockChallengeEnv(t, "crash_after_1")

	val1, err := protocol.ComputeChallenge(syntheticChallenge(10))
	if err != nil {
		t.Fatalf("first job failed: %v", err)
	}
	pid1 := val1 >> 32

	// The reused worker exits on job 2; the pool must transparently respawn and retry.
	val2, err := protocol.ComputeChallenge(syntheticChallenge(20))
	if err != nil {
		t.Fatalf("second job did not recover after worker crash: %v", err)
	}
	pid2 := val2 >> 32
	if pid2 == pid1 {
		t.Fatalf("expected new worker pid after crash recovery, still got %d", pid2)
	}
	if low := val2 & 0xFFFFFFFF; low != ((uint64(20) ^ 1) & 0xFFFFFFFF) {
		t.Fatalf("recovered worker result mismatch: got %#x", low)
	}
}

func TestChallengeWorkerPoolTimeoutsDoNotHang(t *testing.T) {
	for _, mode := range []string{"hang_on_ready", "hang_on_job"} {
		t.Run(mode, func(t *testing.T) {
			setupMockChallengeEnv(t, mode)
			protocol.SetChallengeWorkerTimeout(150 * time.Millisecond)

			start := time.Now()
			_, err := protocol.ComputeChallenge(syntheticChallenge(77))
			elapsed := time.Since(start)
			if err == nil {
				t.Fatalf("%s: expected timeout error, got nil", mode)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s: expected context.DeadlineExceeded, got %v", mode, err)
			}
			if elapsed > 2*time.Second {
				t.Fatalf("%s: timeout took too long: %v", mode, elapsed)
			}
		})
	}
}

func TestChallengeWorkerPoolConcurrentSafety(t *testing.T) {
	setupMockChallengeEnv(t, "bench")

	const goroutines = 6
	const iters = 12
	var wg sync.WaitGroup
	errs := make(chan error, goroutines*iters)
	for g := range goroutines {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iters {
				seed := uint64(id*1000 + i + 1)
				got, err := protocol.ComputeChallenge(syntheticChallenge(seed))
				if err != nil {
					errs <- err
					return
				}
				want := seed ^ 6 // 48 bytes / 8 = 6 words
				if got != want {
					errs <- errors.New("concurrent challenge result mismatch")
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestParseEmbeddedRecordsSkipsCatalogAndHandles793Fallback(t *testing.T) {
	const login = uint64(20002002)

	t.Run("672B records after large catalog", func(t *testing.T) {
		const catalogBytes = 2 << 20
		accountOff := catalogBytes
		tradesOff := accountOff + 1 + protocol.AccountRecordSize
		payload := make([]byte, tradesOff+2*(72+672)+64)

		// Put a decoy login match inside the catalog section before the account record.
		binary.LittleEndian.PutUint64(payload[1024:1032], login)
		copy(payload[1024+48:1024+112], protocol.EncodeUTF16LE("DECOY"))
		binary.LittleEndian.PutUint64(payload[1024+216:1024+224], 999999)

		payload[accountOff] = protocol.AccountRecordTag
		acct := payload[accountOff+1 : tradesOff]
		binary.LittleEndian.PutUint64(acct[0:8], login)
		binary.LittleEndian.PutUint64(acct[1836:1844], math.Float64bits(12000))
		copy(acct[336:368], protocol.EncodeUTF16LE("USD"))

		// One open position (side=0) and one pending order (side=2) in post-account section.
		posBase := tradesOff
		binary.LittleEndian.PutUint64(payload[posBase:posBase+8], 70001)
		pos := payload[posBase+72 : posBase+72+672]
		binary.LittleEndian.PutUint64(pos[0:8], login)
		copy(pos[48:112], protocol.EncodeUTF16LE("EURUSD"))
		binary.LittleEndian.PutUint32(pos[112:116], 0)
		binary.LittleEndian.PutUint64(pos[152:160], 100_000_000)
		binary.LittleEndian.PutUint64(pos[216:224], 50001)

		ordBase := posBase + 72 + 672
		ord := payload[ordBase+72 : ordBase+72+672]
		binary.LittleEndian.PutUint64(ord[0:8], login)
		copy(ord[48:112], protocol.EncodeUTF16LE("XAUUSD"))
		binary.LittleEndian.PutUint32(ord[112:116], 2)
		binary.LittleEndian.PutUint64(ord[152:160], 50_000_000)
		binary.LittleEndian.PutUint64(ord[216:224], 50002)

		res, err := protocol.ParseSyncPayload(payload, login)
		if err != nil {
			t.Fatalf("ParseSyncPayload failed: %v", err)
		}
		if len(res.Positions) != 1 || res.Positions[0].Symbol != "EURUSD" || res.Positions[0].Ticket != 50001 || res.Positions[0].NativeTicket != 70001 {
			t.Fatalf("unexpected positions: %+v", res.Positions)
		}
		if len(res.Orders) != 1 || res.Orders[0].Symbol != "XAUUSD" || res.Orders[0].Ticket != 50002 {
			t.Fatalf("unexpected orders: %+v", res.Orders)
		}
	})

	t.Run("793B fallback tagged records", func(t *testing.T) {
		accountOff := 1024
		tradesOff := accountOff + 1 + protocol.AccountRecordSize
		payload := make([]byte, tradesOff+2*793+128)
		payload[accountOff] = protocol.AccountRecordTag
		binary.LittleEndian.PutUint64(payload[accountOff+1:accountOff+9], login)

		// Order tag 0x1F first, then Position tag 0x20.
		// Note: rec[1:5] is count==1 (rec[4]==0) while rec[4:12] is ticket,
		// so valid tickets have low byte 0 (e.g. multiples of 256).
		ord := payload[tradesOff+16 : tradesOff+16+793]
		ord[0] = 0x1F
		binary.LittleEndian.PutUint64(ord[4:12], 0x2000)
		binary.LittleEndian.PutUint32(ord[1:5], 1)
		copy(ord[240:272], protocol.EncodeUTF16LE("GBPUSD"))

		pos := payload[tradesOff+16+793 : tradesOff+16+2*793]
		pos[0] = 0x20
		binary.LittleEndian.PutUint64(pos[4:12], 0x2100)
		binary.LittleEndian.PutUint32(pos[1:5], 1)
		copy(pos[240:272], protocol.EncodeUTF16LE("USDJPY"))

		res, err := protocol.ParseSyncPayload(payload, login)
		if err != nil {
			t.Fatalf("ParseSyncPayload 793B fallback failed: %v", err)
		}
		if len(res.Orders) != 1 || res.Orders[0].Symbol != "GBPUSD" || res.Orders[0].Ticket != 0x2000 {
			t.Fatalf("unexpected fallback orders: %+v", res.Orders)
		}
		if len(res.Positions) != 1 || res.Positions[0].Symbol != "USDJPY" || res.Positions[0].Ticket != 0x2100 {
			t.Fatalf("unexpected fallback positions: %+v", res.Positions)
		}
	})
}

func BenchmarkParseSyncPayload8MB(b *testing.B) {
	const login = uint64(10001001)
	const catalogSize = 8 << 20
	tradesStart := catalogSize + 1 + protocol.AccountRecordSize
	payload := make([]byte, tradesStart+18+2*672+80)
	// Fill catalog area with non-zero pattern to exercise real byte scanning.
	copy(payload[:catalogSize], bytes.Repeat([]byte{0x1F, 0x20, 0x00, 0x55, 0xAA, 0x77, 0x33, 0x99}, catalogSize/8))

	payload[catalogSize] = protocol.AccountRecordTag
	acct := payload[catalogSize+1 : tradesStart]
	binary.LittleEndian.PutUint64(acct[0:8], login)
	binary.LittleEndian.PutUint32(acct[456:460], protocol.InvestorFlag)
	binary.LittleEndian.PutUint64(acct[1836:1844], math.Float64bits(50000))
	binary.LittleEndian.PutUint32(acct[2020:2024], 100)
	copy(acct[336:368], protocol.EncodeUTF16LE("USD"))

	trades := payload[tradesStart:]
	for side := range 2 {
		row := trades[18+side*672:]
		binary.LittleEndian.PutUint64(row[72:80], login)
		copy(row[120:184], protocol.EncodeUTF16LE("TESTUSD"))
		binary.LittleEndian.PutUint32(row[184:188], uint32(side))
		binary.LittleEndian.PutUint64(row[224:232], 100_000_000)
		binary.LittleEndian.PutUint64(row[288:296], uint64(10+side))
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for range b.N {
		res, err := protocol.ParseSyncPayloadWithCache(payload, login, nil)
		if err != nil || len(res.Positions) != 2 {
			b.Fatalf("unexpected parse result: err=%v positions=%d", err, len(res.Positions))
		}
	}
}

func BenchmarkComputeChallengeResidentWorker(b *testing.B) {
	setupMockChallengeEnv(b, "bench")
	chal := syntheticChallenge(0x12345678)
	// Warm up one resident worker.
	if _, err := protocol.ComputeChallenge(chal); err != nil {
		b.Fatalf("warmup failed: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := protocol.ComputeChallenge(chal); err != nil {
			b.Fatalf("ComputeChallenge failed: %v", err)
		}
	}
}
