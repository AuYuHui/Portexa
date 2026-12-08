// Package mt5 provides a read-only native TCP client for MetaTrader 5.
package mt5

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"portexa/mt5/internal/protocol"
)

// Config binds a verified endpoint to a specific IP and port.
type Config struct {
	IPAddress          string
	Port               int
	Server             string
	Login              uint64
	Password           string
	InstallationNumber uint64 // Optional: client installation ID (randomly generated if 0)
	DeviceID           string // Optional: 10-char alphanumeric device ID (randomly generated if empty)
	MarketCache        []byte // Optional: override the market catalog cache descriptor.
}

var (
	ErrConfig         = errors.New("invalid MT5 connection configuration")
	ErrReadOnly       = errors.New("MT5 investor password required")
	ErrProtocol       = errors.New("unexpected MT5 protocol response")
	ErrConnection     = errors.New("MT5 connection lost")
	ErrRejected       = errors.New("MT5 server rejected the request")
	ErrResourceLimit  = errors.New("MT5 response exceeded the message limit")
	ErrSymbolNotFound = errors.New("MT5 symbol not found in market catalog")
)

func ValidPassword(password string) bool {
	return utf8.ValidString(password) && password != "" && !strings.ContainsRune(password, 0) &&
		len(utf16.Encode([]rune(password))) <= 32
}

func validConfig(cfg Config) bool {
	ip, err := netip.ParseAddr(cfg.IPAddress)
	if err != nil || ip.Zone() != "" || cfg.Port < 1 || cfg.Port > 65535 ||
		strings.TrimSpace(cfg.Server) == "" || cfg.Login == 0 || !ValidPassword(cfg.Password) {
		return false
	}
	return true
}

// Probe connects to the native endpoint, verifies handshake and double-sided proof.
func Probe(ctx context.Context, cfg Config) (Result, error) {
	if !validConfig(cfg) {
		return Result{}, ErrConfig
	}
	target := net.JoinHostPort(cfg.IPAddress, strconv.Itoa(cfg.Port))
	d := net.Dialer{Timeout: 10 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", target)
	if err != nil {
		return Result{}, classifyDialError(ctx, err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return Result{}, sessionProtocolErrorForPhase(ctx, string(SnapshotHandshake), err)
		}
	}

	session, err := protocol.HandshakeAndAuthenticate(conn, conn, cfg.Login, cfg.Password)
	if err != nil {
		return Result{}, sessionProtocolErrorForPhase(ctx, string(SnapshotHandshake), err)
	}

	return Result{
		Account: Account{
			Server: cfg.Server,
		},
	}, sessionError(session)
}

func sessionError(session *protocol.AuthSession) error {
	if session == nil {
		return ErrProtocol
	}
	return nil
}

// Fetch authenticates and synchronizes the account funds, open positions and pending orders.
func Fetch(ctx context.Context, cfg Config) (Result, error) {
	return FetchWithOptions(ctx, cfg, SnapshotOptions{})
}

// FetchWithOptions authenticates and synchronizes the account snapshot with
// optional catalog caching and structured per-phase diagnostics.
func FetchWithOptions(ctx context.Context, cfg Config, options SnapshotOptions) (Result, error) {
	if !validConfig(cfg) {
		return Result{}, ErrConfig
	}
	descriptor, fullCatalog, mode, cachedSpecs, cachedSymbols := resolveCatalogPlan(cfg, options)
	res, err := fetchSnapshotOnce(ctx, cfg, options, descriptor, fullCatalog, mode, cachedSpecs, cachedSymbols)
	if err == nil {
		return res, nil
	}
	var shouldFallback bool
	if fullCatalog && !options.DisableFallback && ctx.Err() == nil {
		class := NetErrorClass(err)
		shouldFallback = class == NetErrEOF || class == NetErrUnexpectedEOF || class == NetErrFrameLimit
	}
	if !shouldFallback {
		return Result{}, err
	}
	return fetchSnapshotOnce(ctx, cfg, options, protocol.DefaultMarketCache, false, CatalogModeFallbackCompact, cachedSpecs, cachedSymbols)
}

func resolveCatalogPlan(cfg Config, options SnapshotOptions) (descriptor []byte, fullCatalog bool, mode CatalogMode, cachedSpecs map[string]protocol.MarginSymbol, cachedSymbols map[string]SymbolSpec) {
	cacheDesc, preferCompact, specs, symbols := options.Cache.snapshot()
	cachedSpecs = specs
	cachedSymbols = symbols

	explicitDesc := options.MarketCache
	if len(explicitDesc) == 0 {
		explicitDesc = cfg.MarketCache
	}
	if len(explicitDesc) == 0 {
		explicitDesc = cacheDesc
	}

	if options.FullCatalog != nil {
		if *options.FullCatalog {
			return nil, true, CatalogModeFull, cachedSpecs, cachedSymbols
		}
		if len(explicitDesc) == 0 {
			explicitDesc = protocol.DefaultMarketCache
		}
		return explicitDesc, false, CatalogModeCached, cachedSpecs, cachedSymbols
	}
	if len(explicitDesc) > 0 {
		return explicitDesc, false, CatalogModeCached, cachedSpecs, cachedSymbols
	}
	if preferCompact {
		return protocol.DefaultMarketCache, false, CatalogModeCached, cachedSpecs, cachedSymbols
	}
	return nil, true, CatalogModeFull, cachedSpecs, cachedSymbols
}

func fetchSnapshotOnce(
	ctx context.Context,
	cfg Config,
	options SnapshotOptions,
	marketCache []byte,
	fullCatalog bool,
	mode CatalogMode,
	cachedSpecs map[string]protocol.MarginSymbol,
	cachedSymbols map[string]SymbolSpec,
) (Result, error) {
	conn, _, syncRes, effectiveCache, err := connectAndSync(ctx, cfg, options, marketCache, fullCatalog, mode, cachedSpecs)
	if err != nil {
		return Result{}, err
	}
	_ = conn.Close()

	if options.Cache != nil {
		options.Cache.update(effectiveCache, mode == CatalogModeFallbackCompact, syncRes.MarginSpecs, syncRes.SymbolSpecs)
	}
	symbolSpecs := mergeSymbolSpecs(cachedSymbols, syncRes.SymbolSpecs)
	return buildResultFromSync(cfg.Server, syncRes, mode, effectiveCache, symbolSpecs), nil
}

func connectAndSync(
	ctx context.Context,
	cfg Config,
	options SnapshotOptions,
	marketCache []byte,
	fullCatalog bool,
	mode CatalogMode,
	cachedSpecs map[string]protocol.MarginSymbol,
) (net.Conn, *protocol.AuthSession, *protocol.SyncResult, []byte, error) {
	emit := func(event SnapshotPhaseEvent) {
		if options.OnPhase != nil {
			options.OnPhase(event)
		}
	}

	target := net.JoinHostPort(cfg.IPAddress, strconv.Itoa(cfg.Port))
	dialTimeout := options.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 15 * time.Second
	}
	d := net.Dialer{Timeout: dialTimeout}
	started := time.Now()
	conn, err := d.DialContext(ctx, "tcp", target)
	if err != nil {
		classified := classifyDialError(ctx, err)
		emit(SnapshotPhaseEvent{
			Phase:       SnapshotConnect,
			Duration:    time.Since(started),
			CatalogMode: mode,
			NetErrClass: NetErrorClass(classified),
			Detail:      ErrorDetail(classified),
			Err:         classified,
		})
		return nil, nil, nil, nil, classified
	}
	emit(SnapshotPhaseEvent{
		Phase:       SnapshotConnect,
		Duration:    time.Since(started),
		CatalogMode: mode,
	})
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	keepConn := false
	defer func() {
		stop()
		if !keepConn {
			_ = conn.Close()
		}
	}()

	started = time.Now()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			classified := sessionProtocolErrorForPhase(ctx, string(SnapshotHandshake), err)
			emit(SnapshotPhaseEvent{
				Phase:       SnapshotHandshake,
				Duration:    time.Since(started),
				CatalogMode: mode,
				NetErrClass: NetErrorClass(classified),
				Detail:      ErrorDetail(classified),
				Err:         classified,
			})
			return nil, nil, nil, nil, classified
		}
	}
	session, err := protocol.HandshakeAndAuthenticate(conn, conn, cfg.Login, cfg.Password)
	if err != nil {
		classified := sessionProtocolErrorForPhase(ctx, string(SnapshotHandshake), err)
		emit(SnapshotPhaseEvent{
			Phase:       SnapshotHandshake,
			Duration:    time.Since(started),
			CatalogMode: mode,
			NetErrClass: NetErrorClass(classified),
			Detail:      ErrorDetail(classified),
			Err:         classified,
		})
		return nil, nil, nil, nil, classified
	}
	emit(SnapshotPhaseEvent{
		Phase:        SnapshotHandshake,
		Duration:     time.Since(started),
		CatalogMode:  mode,
		PayloadBytes: session.HandshakeBytes,
	})

	syncOpts := protocol.SyncOptions{
		InstallationNumber: cfg.InstallationNumber,
		DeviceID:           cfg.DeviceID,
		MarketCache:        marketCache,
		FullMarketCatalog:  fullCatalog,
		CachedMarginSpecs:  cachedSpecs,
	}
	started = time.Now()
	syncRes, err := protocol.PerformSync(conn, conn, session, cfg.Login, syncOpts)
	payloadBytes := 0
	if syncRes != nil {
		payloadBytes = syncRes.PayloadBytes
	}
	if err != nil {
		classified := sessionProtocolErrorForPhase(ctx, string(SnapshotAccountSync), err)
		emit(SnapshotPhaseEvent{
			Phase:        SnapshotAccountSync,
			Duration:     time.Since(started),
			CatalogMode:  mode,
			PayloadBytes: payloadBytes,
			NetErrClass:  NetErrorClass(classified),
			Detail:       ErrorDetail(classified),
			Err:          classified,
		})
		return nil, nil, nil, nil, classified
	}
	emit(SnapshotPhaseEvent{
		Phase:          SnapshotAccountSync,
		Duration:       time.Since(started),
		CatalogMode:    mode,
		PayloadBytes:   payloadBytes,
		PositionsCount: len(syncRes.Positions),
	})

	effectiveCache := marketCache
	if len(effectiveCache) == 0 {
		effectiveCache = protocol.DefaultMarketCache
	}
	keepConn = true
	return conn, session, syncRes, effectiveCache, nil
}

func mergeSymbolSpecs(cached map[string]SymbolSpec, fresh map[string]protocol.SymbolSpec) map[string]SymbolSpec {
	if len(cached) == 0 && len(fresh) == 0 {
		return nil
	}
	out := make(map[string]SymbolSpec, len(cached)+len(fresh))
	for k, v := range cached {
		out[k] = v
	}
	for k, v := range symbolSpecsFromProtocol(fresh) {
		out[k] = v
	}
	return out
}

func positionFromProtocol(p protocol.PositionSnapshot, symbolSpecs map[string]SymbolSpec) Position {
	digits := p.PriceDigits
	if digits == 0 {
		if spec, ok := symbolSpecs[p.Symbol]; ok && spec.Digits > 0 {
			digits = spec.Digits
		} else {
			digits = 2
		}
	}
	volUnits := p.VolumeUnits
	if volUnits == 0 && p.Lots > 0 {
		volUnits = uint64(p.Lots*100_000_000 + 0.5)
	}
	contractSize := p.ContractSize
	if contractSize <= 0 {
		if spec, ok := symbolSpecs[p.Symbol]; ok && spec.ContractSize > 0 {
			contractSize = spec.ContractSize
		}
	}
	return Position{
		ID:             p.Ticket,
		Identifier:     p.Identifier,
		NativeTicket:   p.NativeTicket,
		Symbol:         p.Symbol,
		Side:           uint32(p.Type),
		Digits:         digits,
		OpenTime:       p.OpenTime,
		VolumeUnits:    volUnits,
		OpenPrice:      p.OpenPrice,
		CurrentPrice:   p.CurrentPrice,
		SL:             p.SL,
		TP:             p.TP,
		Profit:         p.Profit,
		Swap:           p.Swap,
		RateProfit:     p.RateProfit,
		ContractSize:   contractSize,
		CurrencyDigits: p.CurrencyDigits,
	}
}

func orderFromProtocol(o protocol.OrderSnapshot, symbolSpecs map[string]SymbolSpec) PendingOrder {
	digits := o.Digits
	if digits == 0 {
		if spec, ok := symbolSpecs[o.Symbol]; ok && spec.Digits > 0 {
			digits = spec.Digits
		} else {
			digits = 2
		}
	}
	volUnits := o.VolumeUnits
	if volUnits == 0 && o.Lots > 0 {
		volUnits = uint64(o.Lots*100_000_000 + 0.5)
	}
	return PendingOrder{
		Ticket:               o.Ticket,
		Symbol:               o.Symbol,
		Type:                 uint32(o.Type),
		Digits:               digits,
		SetupTime:            o.OpenTime,
		RemainingVolumeUnits: volUnits,
		Price:                o.Price,
		CurrentPrice:         o.CurrentPrice,
		SL:                   o.SL,
		TP:                   o.TP,
	}
}

func buildResultFromSync(server string, syncRes *protocol.SyncResult, mode CatalogMode, effectiveCache []byte, symbolSpecs map[string]SymbolSpec) Result {
	res := Result{
		Account: Account{
			Server:          server,
			Currency:        syncRes.Account.Currency,
			Balance:         syncRes.Account.Balance,
			Credit:          syncRes.Account.Credit,
			Leverage:        syncRes.Account.Leverage,
			Investor:        syncRes.Account.IsInvestor,
			Margin:          syncRes.Account.Margin,
			MarginAvailable: syncRes.Account.MarginAvailable,
		},
		CatalogMode:  mode,
		MarketCache:  bytes.Clone(effectiveCache),
		PayloadBytes: syncRes.PayloadBytes,
	}
	for _, p := range syncRes.Positions {
		res.Positions = append(res.Positions, positionFromProtocol(p, symbolSpecs))
	}
	for _, o := range syncRes.Orders {
		res.Orders = append(res.Orders, orderFromProtocol(o, symbolSpecs))
	}
	return res
}

func mapProtocolError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, protocol.ErrAuthFailed) {
		return ErrRejected
	}
	if errors.Is(err, protocol.ErrFrameTooLarge) {
		return ErrResourceLimit
	}
	var socket *net.OpError
	if errors.Is(err, protocol.ErrPeerClosed) || errors.Is(err, net.ErrClosed) || errors.As(err, &socket) {
		return errors.Join(ErrConnection, ErrProtocol)
	}
	return ErrProtocol
}
