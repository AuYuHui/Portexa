package protocol

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

const (
	// workerMaxJobs matches MaxJobs in scripts/mt5-worker/compute.c.
	workerMaxJobs           = 32
	maxChallengePoolWorkers = 4
	defaultChallengeTimeout = 10 * time.Second
	workerIdleTTL           = 5 * time.Minute
	workerCloseGrace        = 200 * time.Millisecond
)

var (
	challengeComputeMu    sync.Mutex
	challengeOverrideFunc func(challenge []byte) (uint64, error)
	defaultChallengePool  = &challengeWorkerPool{}
)

// SetChallengeOverride allows tests or mock environments to inject expected results.
func SetChallengeOverride(fn func(challenge []byte) (uint64, error)) {
	challengeComputeMu.Lock()
	defer challengeComputeMu.Unlock()
	challengeOverrideFunc = fn
}

// ResetChallengeWorkerPool closes all idle challenge workers and clears cached paths.
func ResetChallengeWorkerPool() {
	defaultChallengePool.reset()
}

// SetChallengeWorkerTimeout overrides the per-job timeout for the worker pool.
// Passing a non-positive duration restores the default timeout.
func SetChallengeWorkerTimeout(d time.Duration) {
	defaultChallengePool.setTimeout(d)
}

// ComputeChallenge executes the arithmetic worker for Extension 28.
func ComputeChallenge(challenge []byte) (uint64, error) {
	return ComputeChallengeContext(context.Background(), challenge)
}

// ComputeChallengeContext executes the arithmetic worker for Extension 28 with
// context cancellation and timeout protection, reusing resident worker processes.
func ComputeChallengeContext(ctx context.Context, challenge []byte) (uint64, error) {
	challengeComputeMu.Lock()
	override := challengeOverrideFunc
	challengeComputeMu.Unlock()
	if override != nil {
		return override(challenge)
	}

	if len(challenge) < 24 || len(challenge) > 4096 || len(challenge)%8 != 0 {
		return 0, errors.New("unsupported server challenge size")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	binaryPath, imagePath, err := defaultChallengePool.resolvePaths()
	if err != nil {
		return 0, err
	}

	timeout := defaultChallengePool.getTimeout()
	jobCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	input := prepareWorkerInput(challenge)

	if w := defaultChallengePool.acquire(binaryPath, imagePath); w != nil {
		val, err := w.compute(jobCtx, input)
		if err == nil {
			defaultChallengePool.release(w)
			return val, nil
		}
		if jobCtx.Err() != nil {
			return 0, err
		}
		w.abort()
		// Reused worker exited unexpectedly (e.g. RLIMIT_CPU or crash); retry once on a fresh worker.
	}

	w, err := startChallengeWorker(jobCtx, binaryPath, imagePath)
	if err != nil {
		return 0, err
	}
	val, err := w.compute(jobCtx, input)
	if err != nil {
		if jobCtx.Err() == nil {
			w.abort()
		}
		return 0, fmt.Errorf("mt5: challenge worker failed: %w", err)
	}
	defaultChallengePool.release(w)
	return val, nil
}

type challengeWorker struct {
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdout     io.ReadCloser
	binaryPath string
	imagePath  string
	jobs       int
	lastUsed   time.Time
}

type challengeWorkerPool struct {
	mu            sync.Mutex
	idle          []*challengeWorker
	envWorker     string
	envImage      string
	cachedBinary  string
	cachedImage   string
	pathsResolved bool
	timeout       time.Duration
}

func (p *challengeWorkerPool) getTimeout() time.Duration {
	p.mu.Lock()
	t := p.timeout
	p.mu.Unlock()
	if t <= 0 {
		return defaultChallengeTimeout
	}
	return t
}

func (p *challengeWorkerPool) setTimeout(d time.Duration) {
	p.mu.Lock()
	p.timeout = d
	p.mu.Unlock()
}

func (p *challengeWorkerPool) reset() {
	p.mu.Lock()
	idle := p.idle
	p.idle = nil
	p.envWorker = ""
	p.envImage = ""
	p.cachedBinary = ""
	p.cachedImage = ""
	p.pathsResolved = false
	p.mu.Unlock()

	for _, w := range idle {
		w.gracefulClose()
	}
}

func (p *challengeWorkerPool) resolvePaths() (string, string, error) {
	envWorker := os.Getenv("MT5_COMPUTE_WORKER")
	envImage := os.Getenv("MT5_TERMINAL_IMAGE")

	p.mu.Lock()
	if p.pathsResolved && p.envWorker == envWorker && p.envImage == envImage {
		bin, img := p.cachedBinary, p.cachedImage
		p.mu.Unlock()
		return bin, img, nil
	}
	p.mu.Unlock()

	binaryPath := findComputeWorkerWithEnv(envWorker)
	if binaryPath == "" {
		return "", "", errors.New("mt5: challenge computation worker not found")
	}

	imagePath := envImage
	if imagePath == "" {
		imagePath = "/Applications/MetaTrader5Terminal.app/Wrapper/MetaTrader5Terminal.app/MetaTrader5Terminal"
	}
	if _, err := os.Stat(imagePath); err != nil {
		return "", "", fmt.Errorf("mt5: terminal image missing for challenge: %w", err)
	}

	var stale []*challengeWorker
	p.mu.Lock()
	if p.cachedBinary != binaryPath || p.cachedImage != imagePath {
		stale = p.idle
		p.idle = nil
	}
	p.envWorker = envWorker
	p.envImage = envImage
	p.cachedBinary = binaryPath
	p.cachedImage = imagePath
	p.pathsResolved = true
	p.mu.Unlock()

	for _, w := range stale {
		w.gracefulClose()
	}
	return binaryPath, imagePath, nil
}

func (p *challengeWorkerPool) acquire(binaryPath, imagePath string) *challengeWorker {
	now := time.Now()
	var stale []*challengeWorker
	var selected *challengeWorker

	p.mu.Lock()
	for len(p.idle) > 0 {
		last := len(p.idle) - 1
		w := p.idle[last]
		p.idle[last] = nil
		p.idle = p.idle[:last]
		if w.binaryPath != binaryPath || w.imagePath != imagePath || w.jobs >= workerMaxJobs || now.Sub(w.lastUsed) > workerIdleTTL {
			stale = append(stale, w)
			continue
		}
		selected = w
		break
	}
	p.mu.Unlock()

	for _, w := range stale {
		w.gracefulClose()
	}
	return selected
}

func (p *challengeWorkerPool) release(w *challengeWorker) {
	if w == nil {
		return
	}
	if w.jobs >= workerMaxJobs {
		w.gracefulClose()
		return
	}

	w.lastUsed = time.Now()
	var discard bool
	p.mu.Lock()
	if !p.pathsResolved || p.cachedBinary != w.binaryPath || p.cachedImage != w.imagePath || len(p.idle) >= maxChallengePoolWorkers {
		discard = true
	} else {
		p.idle = append(p.idle, w)
	}
	p.mu.Unlock()

	if discard {
		w.gracefulClose()
	}
}

func startChallengeWorker(ctx context.Context, binaryPath, imagePath string) (*challengeWorker, error) {
	cmd := exec.Command(binaryPath, imagePath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("mt5: challenge worker stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("mt5: challenge worker stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("mt5: challenge worker start failed: %w", err)
	}

	w := &challengeWorker{
		cmd:        cmd,
		stdin:      stdin,
		stdout:     stdout,
		binaryPath: binaryPath,
		imagePath:  imagePath,
	}

	// compute.c emits a 4-byte little-endian ready signal (0x01) exactly once on startup.
	type readyResult struct {
		sig uint32
		err error
	}
	ch := make(chan readyResult, 1)
	go func() {
		var buf [4]byte
		if _, err := io.ReadFull(stdout, buf[:]); err != nil {
			ch <- readyResult{err: err}
			return
		}
		ch <- readyResult{sig: binary.LittleEndian.Uint32(buf[:])}
	}()

	select {
	case r := <-ch:
		if r.err != nil {
			w.abort()
			return nil, fmt.Errorf("mt5: challenge worker ready failed: %w", r.err)
		}
		if r.sig != 1 {
			w.abort()
			return nil, fmt.Errorf("mt5: unexpected worker ready signal: %d", r.sig)
		}
		return w, nil
	case <-ctx.Done():
		w.kill()
		<-ch
		w.wait()
		return nil, fmt.Errorf("mt5: challenge worker startup timed out: %w", ctx.Err())
	}
}

func (w *challengeWorker) compute(ctx context.Context, input []byte) (uint64, error) {
	type jobResult struct {
		val uint64
		err error
	}
	ch := make(chan jobResult, 1)
	go func() {
		if err := writeAll(w.stdin, input); err != nil {
			ch <- jobResult{err: err}
			return
		}
		var out [8]byte
		if _, err := io.ReadFull(w.stdout, out[:]); err != nil {
			ch <- jobResult{err: err}
			return
		}
		ch <- jobResult{val: binary.LittleEndian.Uint64(out[:])}
	}()

	select {
	case r := <-ch:
		if r.err != nil {
			return 0, r.err
		}
		w.jobs++
		return r.val, nil
	case <-ctx.Done():
		w.kill()
		<-ch
		w.wait()
		return 0, fmt.Errorf("mt5: challenge worker timed out: %w", ctx.Err())
	}
}

func (w *challengeWorker) kill() {
	if w != nil && w.cmd != nil && w.cmd.Process != nil {
		_ = w.cmd.Process.Kill()
	}
}

func (w *challengeWorker) wait() {
	if w == nil {
		return
	}
	if w.stdin != nil {
		_ = w.stdin.Close()
	}
	if w.cmd != nil {
		_ = w.cmd.Wait()
	}
}

func (w *challengeWorker) abort() {
	w.kill()
	w.wait()
}

func (w *challengeWorker) gracefulClose() {
	if w == nil {
		return
	}
	if w.stdin != nil {
		_ = w.stdin.Close()
	}
	if w.cmd == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		_ = w.cmd.Wait()
		close(done)
	}()
	timer := time.NewTimer(workerCloseGrace)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		w.kill()
		<-done
	}
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

func prepareWorkerInput(challenge []byte) []byte {
	buf := make([]byte, 4+len(challenge))
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(challenge)/8))
	copy(buf[4:], challenge)
	return buf
}

func findComputeWorker() string {
	return findComputeWorkerWithEnv(os.Getenv("MT5_COMPUTE_WORKER"))
}

func findComputeWorkerWithEnv(env string) string {
	if env != "" {
		if _, err := os.Stat(env); err == nil {
			return env
		}
	}
	cwd, err := os.Getwd()
	if err == nil {
		p := filepath.Join(cwd, ".local", "mt5-sync-timing", "compute")
		if _, err := os.Stat(p); err == nil {
			return p
		}
		p = filepath.Join(cwd, "..", "..", ".local", "mt5-sync-timing", "compute")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	candidate := "/Users/dabu/Desktop/work/Portexa/.local/mt5-sync-timing/compute"
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	return ""
}
