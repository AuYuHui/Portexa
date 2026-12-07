package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"time"
	"unicode/utf16"
)

const (
	SyncLimit       = 16 << 20
	AccountBaseSize = 0x3600
	TradeRecordSize = 224
	SymbolStride    = 1936
	GroupStride     = 80
)

type TableResult struct {
	Status       byte
	Count        int
	CacheHit     bool
	PayloadBytes int
	Records      []TradeInfo
	Data         []byte
}

type PhaseTiming struct {
	Operation    string
	Duration     time.Duration
	CacheHit     bool
	PayloadBytes int
	Err          error
}

type SessionOptions struct {
	HistoryStart       uint32
	HistoryEnd         uint32
	HistoryWindow      uint32
	SymbolsDigest      [16]byte
	CachedSymbols      []byte
	CachedSymbolsIndex *SymbolIndex
	GroupsDigest       [16]byte
	CachedGroups       []byte
	OnPhase            func(PhaseTiming)
}

type AccountInfo struct {
	Leverage          uint32
	Balance, Credit   float64
	InvestorIndicator uint32
	DemoIndicator     uint32
	TradeRecords      int
	TrailingBytes     int
	Raw               []byte
	Orders            []TradeInfo
	Currency          string
	Equity            float64
	Margin            float64
	MarginAvailable   bool
}

type SessionResult struct {
	Configuration   ServerConfiguration
	Symbols, Groups TableResult
	Auxiliary       TableResult
	Account         AccountInfo
	History         TableResult
	HistoryRead     bool
	AccountRead     bool
	HistoryCovered  []HistoryInterval
}

func WriteCommand(writer io.Writer, state *StreamState, command []byte) error {
	if err := validateReadOnlyCommand(command); err != nil {
		return err
	}
	value := bytes.Clone(command)
	state.Encode(value)
	if _, err := io.Copy(writer, bytes.NewReader(value)); err != nil {
		return fmt.Errorf("session command write failed: %w", err)
	}
	return nil
}

func ReadTable(reader io.Reader, state *StreamState, stride int) (TableResult, error) {
	return ReadRecordBlock(reader, state, stride, false)
}

func ReadRecordBlock(reader io.Reader, state *StreamState, stride int, allowEmpty bool) (TableResult, error) {
	var result TableResult
	status, err := state.Read(reader, 1)
	if err != nil {
		return result, err
	}
	result.Status = status[0]
	if result.Status == 1 {
		return result, nil // No body: unchanged for config tables, empty for history.
	}
	if result.Status != 0 {
		return result, &StatusError{Status: result.Status}
	}
	data, err := ReadCompressed(reader, state, SyncLimit)
	if err != nil {
		return result, err
	}
	if (!allowEmpty && len(data) == 0) || len(data)%stride != 0 {
		return result, errors.New("synchronized table has an invalid Record boundary")
	}
	result.Count = len(data) / stride
	result.PayloadBytes = len(data)
	if stride == SymbolStride || stride == GroupStride {
		result.Data = data
	}
	if stride == TradeRecordSize {
		result.Records, err = ParseTradeRecords(data)
		if err != nil {
			return result, err
		}
	}
	return result, nil
}

func ReadAuxiliary(reader io.Reader, state *StreamState) (TableResult, error) {
	var result TableResult
	status, err := state.Read(reader, 1)
	if err != nil {
		return result, err
	}
	result.Status = status[0]
	if result.Status != 0 {
		return result, nil // The reference caller also proceeds without this optional table.
	}
	value, err := state.Read(reader, 4)
	if err != nil {
		return result, err
	}
	count := int(binary.LittleEndian.Uint32(value))
	if count < 1 || count > 1024 {
		return result, errors.New("optional table count is outside the verified range")
	}
	if _, err := state.Read(reader, count*68); err != nil {
		return result, err
	}
	result.Count = count
	result.PayloadBytes = count * 68
	return result, nil
}

func AccountRequest(serverBuild uint16) []byte {
	value := binary.LittleEndian.AppendUint32([]byte{0x1e}, 2) // Single connection, with news disabled.
	prefix := make([]byte, 72)
	binary.LittleEndian.PutUint32(prefix[8:], 2)
	value = append(value, prefix...)
	if serverBuild < 1362 {
		return value
	}
	// Public application identifiers of the analyzed mobile protocol profile.
	// These are compatibility fields, not a signature or a hardware identity.
	// No user's computer name or private installation metadata is included.
	metadata := "package=4LK8F7J843.net.metaquotes.MetaTrader4Terminal\tdevid=4LK8F7J843\tfile=MetaTrader4Terminal\tversion=1478\tos_ver=iOS 18.0\t"
	var body []byte
	for _, word := range utf16.Encode([]rune(metadata)) {
		body = binary.LittleEndian.AppendUint16(body, word)
	}
	body = append(body, 0, 0)
	outer := make([]byte, 8)
	binary.LittleEndian.PutUint16(outer, uint16(len(body)+8))
	binary.LittleEndian.PutUint16(outer[2:], 2)
	inner := make([]byte, 8)
	binary.LittleEndian.PutUint16(inner, uint16(len(body)))
	binary.LittleEndian.PutUint16(inner[2:], 13)
	value = append(value, outer...)
	value = append(value, inner...)
	return append(value, body...)
}

func ParseAccount(data []byte) (AccountInfo, error) {
	var result AccountInfo
	if len(data) < AccountBaseSize {
		return result, errors.New("account response is shorter than the verified base structure")
	}
	result.DemoIndicator = binary.LittleEndian.Uint32(data)
	result.Leverage = binary.LittleEndian.Uint32(data[0x44:])
	result.Balance = math.Float64frombits(binary.LittleEndian.Uint64(data[0x48:]))
	result.Credit = math.Float64frombits(binary.LittleEndian.Uint64(data[0x50:]))
	result.InvestorIndicator = binary.LittleEndian.Uint32(data[0x35d8:])
	if math.IsNaN(result.Balance) || math.IsInf(result.Balance, 0) || math.IsNaN(result.Credit) || math.IsInf(result.Credit, 0) {
		return result, errors.New("account money fields are not finite")
	}
	result.TradeRecords = (len(data) - AccountBaseSize) / TradeRecordSize
	result.TrailingBytes = (len(data) - AccountBaseSize) % TradeRecordSize
	if result.TrailingBytes != 0 {
		return result, errors.New("account response contains a partial trade record")
	}
	var err error
	result.Orders, err = ParseTradeRecords(data[AccountBaseSize : len(data)-result.TrailingBytes])
	if err != nil {
		return result, err
	}
	seen := make(map[int32]bool, len(result.Orders))
	for _, order := range result.Orders {
		if order.Ticket <= 0 || seen[order.Ticket] {
			return result, errors.New("account has an invalid or repeated order ticket")
		}
		seen[order.Ticket] = true
	}
	result.Raw = data
	// Group config is copied from wire+0x58 to AccountInfoBase+0x278.
	// The official trade UI's currency pointer is AccountInfoBase+0x3714.
	currency := data[0x34f4:0x3500]
	if end := bytes.IndexByte(currency, 0); end >= 0 {
		currency = currency[:end]
	} else {
		return result, errors.New("account currency is not terminated")
	}
	for _, ch := range currency {
		if ch < 0x21 || ch > 0x7e {
			return result, errors.New("account currency has an invalid character")
		}
	}
	result.Currency = string(currency)
	if result.Currency == "" {
		return result, errors.New("account currency is empty")
	}
	result.Equity = result.Balance + result.Credit
	for _, order := range result.Orders {
		if order.Command == 0 || order.Command == 1 {
			result.Equity += order.Profit + order.Commission + order.Swap + order.Taxes
		}
	}
	if math.IsInf(result.Equity, 0) || math.IsNaN(result.Equity) {
		return result, errors.New("calculated equity is not finite")
	}
	return result, nil
}

func ReadAccount(reader io.Reader, state *StreamState) (AccountInfo, error) {
	status, err := state.Read(reader, 1)
	if err != nil {
		return AccountInfo{}, fmt.Errorf("account status read: %w", err)
	}
	if status[0] != 0 {
		return AccountInfo{}, &StatusError{Status: status[0]}
	}
	data, err := ReadCompressed(reader, state, SyncLimit)
	if err != nil {
		return AccountInfo{}, fmt.Errorf("account block read: %w", err)
	}
	return ParseAccount(data)
}

func HistoryRequest(start, end uint32) ([]byte, error) {
	if start >= end || end > math.MaxInt32 {
		return nil, errors.New("history interval must be a valid increasing Unix time range")
	}
	request := binary.LittleEndian.AppendUint32([]byte{0x22}, start)
	return binary.LittleEndian.AppendUint32(request, end), nil
}

func ReadHistory(reader io.Reader, state *StreamState) (TableResult, error) {
	// Unlike digest-based config queries, 0x22 carries only a time interval.
	// The reference caller assigns a newly created empty array on status 1.
	return ReadRecordBlock(reader, state, TradeRecordSize, true)
}

func ReadLiveAccount(conn io.ReadWriter, response *InitialResponse, historyStart, historyEnd, historyWindow uint32) (SessionResult, error) {
	return ReadLiveAccountWithOptions(conn, response, SessionOptions{
		HistoryStart:  historyStart,
		HistoryEnd:    historyEnd,
		HistoryWindow: historyWindow,
	})
}

func ReadLiveAccountWithOptions(conn io.ReadWriter, response *InitialResponse, options SessionOptions) (SessionResult, error) {
	var result SessionResult
	var err error
	report := func(operation string, started time.Time, cacheHit bool, payloadBytes int, phaseErr error) {
		if options.OnPhase != nil {
			options.OnPhase(PhaseTiming{
				Operation:    operation,
				Duration:     time.Since(started),
				CacheHit:     cacheHit,
				PayloadBytes: payloadBytes,
				Err:          phaseErr,
			})
		}
	}

	tablesStarted := time.Now()
	tablesPayloadBytes := 0
	for _, spec := range []struct {
		command byte
		stride  int
		digest  [16]byte
		cached  []byte
	}{
		{command: 0x08, stride: SymbolStride, digest: options.SymbolsDigest, cached: options.CachedSymbols},
		{command: 0x0a, stride: GroupStride, digest: options.GroupsDigest, cached: options.CachedGroups},
	} {
		request := make([]byte, 17)
		request[0] = spec.command
		if len(spec.cached) > 0 && len(spec.cached)%spec.stride == 0 {
			copy(request[1:], spec.digest[:])
		}
		if err := WriteCommand(conn, &response.Tx, request); err != nil {
			opErr := operationError("tables", err)
			report("tables", tablesStarted, false, tablesPayloadBytes, opErr)
			return result, opErr
		}
		table, err := ReadTable(conn, &response.Rx, spec.stride)
		if err != nil {
			opErr := operationError("tables", err)
			report("tables", tablesStarted, false, tablesPayloadBytes, opErr)
			return result, opErr
		}
		if table.Status == 1 && len(spec.cached) > 0 && len(spec.cached)%spec.stride == 0 {
			table.CacheHit = true
			table.Data = spec.cached
			table.Count = len(spec.cached) / spec.stride
		}
		tablesPayloadBytes += table.PayloadBytes
		if spec.command == 0x08 {
			result.Symbols = table
		} else {
			result.Groups = table
		}
	}
	tablesCacheHit := (result.Symbols.CacheHit || result.Groups.CacheHit) && tablesPayloadBytes == 0
	report("tables", tablesStarted, tablesCacheHit, tablesPayloadBytes, nil)

	auxStarted := time.Now()
	if err := WriteCommand(conn, &response.Tx, []byte{0x21}); err != nil {
		opErr := operationError("auxiliary", err)
		report("auxiliary", auxStarted, false, 0, opErr)
		return result, opErr
	}
	result.Auxiliary, err = ReadAuxiliary(conn, &response.Rx)
	if err != nil {
		opErr := operationError("auxiliary", err)
		report("auxiliary", auxStarted, false, result.Auxiliary.PayloadBytes, opErr)
		return result, opErr
	}
	report("auxiliary", auxStarted, false, result.Auxiliary.PayloadBytes, nil)

	if options.HistoryStart < options.HistoryEnd {
		histStarted := time.Now()
		result.History, result.HistoryCovered, err = synchronizeHistory(conn, response, options.HistoryStart, options.HistoryEnd, options.HistoryWindow)
		histBytes := len(result.History.Records) * TradeRecordSize
		if err != nil {
			opErr := operationError("history", err)
			report("history", histStarted, false, histBytes, opErr)
			return result, opErr
		}
		result.HistoryRead = true
		report("history", histStarted, false, histBytes, nil)
	}

	acctStarted := time.Now()
	if err := WriteCommand(conn, &response.Tx, AccountRequest(response.ServerBuild)); err != nil {
		opErr := operationError("account", err)
		report("account", acctStarted, false, 0, opErr)
		return result, opErr
	}
	result.Account, err = ReadAccount(conn, &response.Rx)
	if err != nil {
		opErr := operationError("account", err)
		report("account", acctStarted, false, len(result.Account.Raw), opErr)
		return result, opErr
	}
	result.AccountRead = true
	report("account", acctStarted, false, len(result.Account.Raw), nil)

	marginStarted := time.Now()
	var marginErr error
	if result.Symbols.CacheHit && options.CachedSymbolsIndex != nil {
		marginErr = CalculateMarginWithIndex(&result.Account, options.CachedSymbolsIndex)
	} else {
		marginErr = CalculateMargin(&result.Account, result.Symbols.Data)
	}
	if marginErr != nil {
		opErr := operationError("margin", marginErr)
		report("margin", marginStarted, result.Symbols.CacheHit, 0, opErr)
		return result, opErr
	}
	report("margin", marginStarted, result.Symbols.CacheHit, 0, nil)
	return result, nil
}
