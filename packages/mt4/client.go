package mt4

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"portexa/mt4/internal/protocol"
)

const sessionTimeout = 20 * time.Second

// Probe opens a fresh connection and decodes the first server response only.
// The initial packet already contains password-derived material.
func Probe(ctx context.Context, config Config) (Result, error) {
	conn, err := open(ctx, config, false, nil)
	if err != nil {
		return Result{}, err
	}
	defer conn.close()
	return initialResult(conn.response), nil
}

// Fetch authenticates, synchronizes read-only data, then closes the connection.
// The deadline is the earlier of the caller's deadline and 20 seconds. No trade
// commands, retries, filesystem access, logging or background sessions are used.
func Fetch(ctx context.Context, config Config, options Options) (Result, error) {
	if options.History != nil {
		if _, err := protocol.HistoryRequest(options.History.Start, options.History.End); err != nil {
			return Result{}, &Error{Code: InvalidConfig, Operation: "history", NetClass: NetErrOther, cause: err}
		}
	}
	if options.HistoryWindowSeconds == 1 || (options.History == nil && options.HistoryWindowSeconds != 0) {
		return Result{}, &Error{Code: InvalidConfig, Operation: "history", NetClass: NetErrOther}
	}
	conn, result, _, err := authenticateAndSync(ctx, config, options, sessionTimeout)
	if conn != nil {
		conn.close()
	}
	return result, err
}

func authenticateAndSync(ctx context.Context, config Config, options Options, timeout time.Duration) (*connection, Result, protocol.SessionResult, error) {
	emit := func(event PhaseEvent) {
		if options.OnPhase != nil {
			options.OnPhase(event)
		}
	}
	conn, err := openWithTimeout(ctx, config, true, timeout, options.DialTimeout, options.OnPhase)
	if err != nil {
		return nil, Result{}, protocol.SessionResult{}, err
	}
	result := initialResult(conn.response)

	authStarted := time.Now()
	device, err := protocol.DefaultDeviceInfo()
	if err != nil {
		classified := classifyError("authentication", result.ServerBuild, err)
		emit(PhaseEvent{Phase: PhaseAuthentication, Duration: time.Since(authStarted), NetErrClass: NetErrorClass(classified), Err: classified})
		return conn, result, protocol.SessionResult{}, classified
	}
	auth, _, err := protocol.AuthenticationPacket(conn.response, config.Login, device)
	if err != nil {
		classified := classifyError("authentication", result.ServerBuild, err)
		emit(PhaseEvent{Phase: PhaseAuthentication, Duration: time.Since(authStarted), NetErrClass: NetErrorClass(classified), Err: classified})
		return conn, result, protocol.SessionResult{}, classified
	}
	if _, err := io.Copy(conn.socket, bytes.NewReader(auth)); err != nil {
		classified := conn.error("authentication", err)
		emit(PhaseEvent{Phase: PhaseAuthentication, Duration: time.Since(authStarted), PayloadBytes: len(auth), NetErrClass: NetErrorClass(classified), Err: classified})
		return conn, result, protocol.SessionResult{}, classified
	}
	emit(PhaseEvent{Phase: PhaseAuthentication, Duration: time.Since(authStarted), PayloadBytes: len(auth)})

	cfgStarted := time.Now()
	if err := protocol.WriteCommand(conn.socket, &conn.response.Tx, []byte{0x10}); err != nil {
		classified := conn.error("configuration", err)
		emit(PhaseEvent{Phase: PhaseConfiguration, Duration: time.Since(cfgStarted), NetErrClass: NetErrorClass(classified), Err: classified})
		return conn, result, protocol.SessionResult{}, classified
	}
	configuration, err := protocol.ReadServerConfiguration(conn.socket, &conn.response.Rx, config.Server)
	if err != nil {
		classified := conn.error("configuration", err)
		emit(PhaseEvent{Phase: PhaseConfiguration, Duration: time.Since(cfgStarted), PayloadBytes: len(configuration.Data), NetErrClass: NetErrorClass(classified), Err: classified})
		return conn, result, protocol.SessionResult{}, classified
	}
	emit(PhaseEvent{Phase: PhaseConfiguration, Duration: time.Since(cfgStarted), PayloadBytes: len(configuration.Data)})
	result.Server = ServerInfo{configuration.Name, len(configuration.Data), configuration.AccessCount}
	result.SessionConfirmed = true

	var start, end uint32
	if options.History != nil {
		start, end = options.History.Start, options.History.End
	}
	cachedSymbols, symbolsDigest, cachedSymbolsIndex, cachedGroups, groupsDigest := options.TableCache.snapshot()
	sessionOpts := protocol.SessionOptions{
		HistoryStart:       start,
		HistoryEnd:         end,
		HistoryWindow:      options.HistoryWindowSeconds,
		SymbolsDigest:      symbolsDigest,
		CachedSymbols:      cachedSymbols,
		CachedSymbolsIndex: cachedSymbolsIndex,
		GroupsDigest:       groupsDigest,
		CachedGroups:       cachedGroups,
	}
	if options.OnPhase != nil {
		sessionOpts.OnPhase = func(timing protocol.PhaseTiming) {
			var classified error
			if timing.Err != nil {
				classified = conn.error(timing.Operation, timing.Err)
			}
			emit(PhaseEvent{
				Phase:        Phase(timing.Operation),
				Duration:     timing.Duration,
				CacheHit:     timing.CacheHit,
				PayloadBytes: timing.PayloadBytes,
				NetErrClass:  NetErrorClass(classified),
				Err:          classified,
			})
		}
	}
	session, err := protocol.ReadLiveAccountWithOptions(conn.socket, &conn.response, sessionOpts)
	if options.TableCache != nil {
		if session.Symbols.Status == 0 && len(session.Symbols.Data) > 0 {
			_ = options.TableCache.SetSymbols(session.Symbols.Data)
		}
		if session.Groups.Status == 0 && len(session.Groups.Data) > 0 {
			_ = options.TableCache.SetGroups(session.Groups.Data)
		}
		var opErr *protocol.OperationError
		if err != nil && errors.As(err, &opErr) && opErr.Operation == string(PhaseMargin) && session.Symbols.CacheHit {
			// Invalidate cached symbols if margin lookup failed against cached data so
			// the next Fetch requests a fresh table.
			options.TableCache.clearSymbols()
		}
	}
	applySession(&result, session)
	return conn, result, session, conn.error("synchronization", err)
}

type connection struct {
	socket   net.Conn
	response protocol.InitialResponse
	ctx      context.Context
	cancel   context.CancelFunc
	stop     func() bool
}

func open(ctx context.Context, config Config, requireServer bool, onPhase func(PhaseEvent)) (*connection, error) {
	return openWithTimeout(ctx, config, requireServer, sessionTimeout, 0, onPhase)
}

func openWithTimeout(ctx context.Context, config Config, requireServer bool, timeout time.Duration, dialTimeout time.Duration, onPhase func(PhaseEvent)) (*connection, error) {
	if config.PasswordType != InvestorPassword {
		return nil, &Error{Code: ReadOnlyRequired, Operation: "config", NetClass: NetErrOther}
	}
	if config.Login == 0 || len(config.Password) < 1 || len(config.Password) > 16 || strings.ContainsRune(config.Password, 0) {
		return nil, &Error{Code: InvalidConfig, Operation: "config", NetClass: NetErrOther, cause: errors.New("login and a password of 1 to 16 bytes are required")}
	}
	if requireServer && config.Server == "" {
		return nil, &Error{Code: InvalidConfig, Operation: "config", NetClass: NetErrOther, cause: errors.New("a verified server display name is required")}
	}
	host, port, splitErr := net.SplitHostPort(config.Address)
	number, portErr := strconv.Atoi(port)
	if splitErr != nil || net.ParseIP(host) == nil || portErr != nil || number < 1 || number > 65535 {
		return nil, &Error{Code: InvalidConfig, Operation: "config", NetClass: NetErrOther, cause: errors.New("target must be an independently observed IP address and TCP port")}
	}
	if timeout <= 0 {
		timeout = sessionTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	connectStarted := time.Now()
	dialer := &net.Dialer{}
	if dialTimeout > 0 {
		dialer.Timeout = dialTimeout
	}
	socket, err := dialer.DialContext(ctx, "tcp", config.Address)
	if err != nil {
		ctxErr := ctx.Err()
		cancel()
		classified := classifyErrorWithRaw("connect", 0, err, err, ctxErr)
		if onPhase != nil {
			onPhase(PhaseEvent{
				Phase:       PhaseConnect,
				Duration:    time.Since(connectStarted),
				NetErrClass: NetErrorClass(classified),
				Err:         classified,
			})
		}
		return nil, classified
	}
	if onPhase != nil {
		onPhase(PhaseEvent{Phase: PhaseConnect, Duration: time.Since(connectStarted)})
	}
	conn := &connection{socket: socket, ctx: ctx, cancel: cancel}
	conn.stop = context.AfterFunc(ctx, func() { _ = socket.Close() })
	deadline, _ := ctx.Deadline()
	initialStarted := time.Now()
	if err = socket.SetDeadline(deadline); err == nil {
		_, err = io.Copy(socket, bytes.NewReader(protocol.InitialPacket(config.Login, config.Password, 0)))
	}
	if err == nil {
		conn.response, err = protocol.ReadInitial(socket, config.Login, config.Password)
	}
	if err != nil {
		classified := conn.error("initial", err)
		if onPhase != nil {
			onPhase(PhaseEvent{
				Phase:        PhaseInitial,
				Duration:     time.Since(initialStarted),
				PayloadBytes: conn.response.ResponseBytes,
				NetErrClass:  NetErrorClass(classified),
				Err:          classified,
			})
		}
		conn.close()
		return nil, classified
	}
	if onPhase != nil {
		onPhase(PhaseEvent{
			Phase:        PhaseInitial,
			Duration:     time.Since(initialStarted),
			PayloadBytes: conn.response.ResponseBytes,
		})
	}
	return conn, nil
}

func (c *connection) error(operation string, err error) error {
	if err == nil {
		return nil
	}
	var phase *protocol.OperationError
	if errors.As(err, &phase) {
		operation = phase.Operation
	}
	rawErr := err
	ctxErr := c.ctx.Err()
	if ctxErr != nil {
		err = ctxErr
	}
	return classifyErrorWithRaw(operation, c.response.ServerBuild, err, rawErr, ctxErr)
}

func (c *connection) close() {
	c.stop()
	c.cancel()
	_ = c.socket.Close()
}

// detachForStreaming releases the connect-phase timeout and context cancellation
// hook while keeping the authenticated TCP socket open for long-lived streaming.
func (c *connection) detachForStreaming() (net.Conn, protocol.InitialResponse, error) {
	if !c.stop() {
		c.cancel()
		_ = c.socket.Close()
		return nil, protocol.InitialResponse{}, c.error("connect", context.Canceled)
	}
	c.cancel()
	if err := c.socket.SetDeadline(time.Time{}); err != nil {
		_ = c.socket.Close()
		return nil, protocol.InitialResponse{}, classifyError("stream", c.response.ServerBuild, err)
	}
	return c.socket, c.response, nil
}

func initialResult(response protocol.InitialResponse) Result {
	result := Result{ServerBuild: response.ServerBuild, InitialBytes: 28, FirstResponseDecoded: true}
	for _, record := range response.Records {
		result.FeatureRecords = append(result.FeatureRecords, RecordInfo{record.Kind, record.Mode, len(record.Data)})
	}
	return result
}

func applySession(result *Result, session protocol.SessionResult) {
	result.AccountRead, result.HistoryRead = session.AccountRead, session.HistoryRead
	result.Account = Account{
		Leverage: session.Account.Leverage, Balance: session.Account.Balance, Credit: session.Account.Credit,
		InvestorIndicator: session.Account.InvestorIndicator, DemoIndicator: session.Account.DemoIndicator,
		Currency: session.Account.Currency, Equity: session.Account.Equity,
		Margin: session.Account.Margin, MarginAvailable: session.Account.MarginAvailable,
	}
	result.AccountBaseBytes = min(protocol.AccountBaseSize, len(session.Account.Raw))
	result.TradeTrailingBytes = session.Account.TrailingBytes
	result.Trades, result.History = trades(session.Account.Orders), trades(session.History.Records)
	result.HistoryStatus = session.History.Status
	result.HistoryComplete = session.HistoryRead
	for _, interval := range session.HistoryCovered {
		result.HistoryCovered = append(result.HistoryCovered, HistoryRange{Start: interval.Start, End: interval.End})
	}
	result.Symbols = Table{Status: session.Symbols.Status, Count: session.Symbols.Count, CacheHit: session.Symbols.CacheHit}
	result.Groups = Table{Status: session.Groups.Status, Count: session.Groups.Count, CacheHit: session.Groups.CacheHit}
	result.Optional = Table{Status: session.Auxiliary.Status, Count: session.Auxiliary.Count}
}

func trades(values []protocol.TradeInfo) []Trade {
	result := make([]Trade, 0, len(values))
	for _, v := range values {
		result = append(result, Trade{
			Ticket: v.Ticket, Symbol: v.Symbol, Comment: v.Comment, Digits: v.Digits, Command: v.Command,
			VolumeHundredths: v.VolumeHundredths, Time20: v.Time20, Time40: v.Time40,
			OpenTime: v.Time20, CloseTime: v.Time40, OpenPrice: v.OpenPrice, ClosePrice: v.ClosePrice,
			SL: v.Sl, TP: v.Tp, Commission: v.Commission, Swap: v.Swap, Profit: v.Profit, Taxes: v.Taxes,
		})
	}
	return result
}
