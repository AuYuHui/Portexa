package protocol

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"unicode/utf16"
)

const (
	TypeInitialSync = 12 // 0x0C

	AccountRecordTag  = 0x25
	AccountRecordSize = 2996
	InvestorFlag      = 0x08

	DefaultDeviceID = "4LK8F7J843"
)

// SyncOptions specifies optional parameters for account synchronization.
// Unspecified or zero values default to secure random values or verified baselines.
type SyncOptions struct {
	Context            context.Context         // Optional context for challenge worker timeout/cancellation
	InstallationNumber uint64                  // Client installation ID (randomly generated if 0)
	DeviceID           string                  // 10-char alphanumeric device ID (randomly generated if empty)
	ClientDeclaration  []byte                  // Raw UTF-16LE client declaration (built from DeviceID if nil)
	MarketCache        []byte                  // Explicit market catalog descriptor.
	FullMarketCatalog  bool                    // Request full symbol configuration when no descriptor is supplied.
	CachedMarginSpecs  map[string]MarginSymbol // Optional cached CFD margin specs for compact syncs.
}

// EncodeUTF16LE converts a string to little-endian UTF-16 byte slice.
func EncodeUTF16LE(s string) []byte {
	u16 := utf16.Encode([]rune(s))
	buf := make([]byte, len(u16)*2)
	for i, v := range u16 {
		binary.LittleEndian.PutUint16(buf[i*2:(i+1)*2], v)
	}
	return buf
}

// GenerateRandomInstallationNumber generates a non-zero 64-bit random installation ID.
func GenerateRandomInstallationNumber() uint64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0x4664982c15aaab4d
	}
	v := binary.LittleEndian.Uint64(b[:])
	if v == 0 {
		return 0x4664982c15aaab4d
	}
	return v
}

// GenerateRandomDeviceID generates a 10-character alphanumeric hardware identifier.
func GenerateRandomDeviceID() string {
	const charset = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	var b [10]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "4LK8F7J843"
	}
	for i := range b {
		b[i] = charset[int(b[i])%len(charset)]
	}
	return string(b[:])
}

// BuildClientDeclaration formats standard MT5 client declaration with dynamic devid in UTF-16LE.
func BuildClientDeclaration(devID string) []byte {
	if devID == "" {
		devID = DefaultDeviceID
	}
	s := fmt.Sprintf("package=9PN8D6Q4E6.net.metaquotes.MetaTrader5Terminal\tos_ver=iPadOS 27.2\tdevid=%s\tfile=MetaTrader5Terminal\tversion=6300\t\x00", devID)
	return EncodeUTF16LE(s)
}

var (
	// DefaultMarketCache represents the verified 44-byte baseline market catalog cache descriptor.
	// It signals to the MT5 server that basic symbol dictionaries are cached locally,
	// avoiding multi-megabyte full catalog downloads during read-only synchronization.
	DefaultMarketCache = []byte{
		0xe6, 0xa3, 0x45, 0x67, 0xae, 0x74, 0xdd, 0x01, 0x30, 0x00, 0x00, 0x00, 0x08, 0xf8, 0x37, 0x42,
		0x0d, 0xce, 0xc7, 0x1b, 0x01, 0x64, 0xcb, 0x4e, 0x2a, 0x57, 0x0d, 0x04, 0x25, 0x9d, 0xdc, 0x84,
		0x90, 0xa5, 0x45, 0xed, 0xf0, 0xbb, 0xd2, 0xfd, 0x2e, 0x95, 0x99, 0x94,
	}

	// Backward compatibility aliases
	OfficialMarketCache               = DefaultMarketCache
	OfficialInstallationNumber uint64 = 0x4664982c15aaab4d
	OfficialClientDeclaration         = BuildClientDeclaration("4LK8F7J843")
)

type AccountSnapshot struct {
	Login           uint64
	Balance         float64
	Credit          float64
	Leverage        uint32
	Currency        string
	Margin          float64
	MarginAvailable bool
	IsInvestor      bool
	Name            string
}

type PositionSnapshot struct {
	Identifier     uint64
	NativeTicket   uint64
	Ticket         uint64
	Symbol         string
	Type           int // 0 buy, 1 sell
	Lots           float64
	VolumeUnits    uint64
	OpenPrice      float64
	CurrentPrice   float64
	SL             float64
	TP             float64
	Profit         float64
	Swap           float64
	RateProfit     float64
	ContractSize   float64
	PriceDigits    uint32
	CurrencyDigits uint32
	OpenTime       uint32
	Comment        string
}

type OrderSnapshot struct {
	Ticket       uint64
	Symbol       string
	Type         int
	Lots         float64
	VolumeUnits  uint64
	Digits       uint32
	Price        float64
	CurrentPrice float64
	SL           float64
	TP           float64
	OpenTime     uint32
	Comment      string
}

type SyncResult struct {
	Account      AccountSnapshot
	Positions    []PositionSnapshot
	Orders       []OrderSnapshot
	RawData      []byte
	PayloadBytes int
	MarginSpecs  map[string]MarginSymbol
	SymbolSpecs  map[string]SymbolSpec
}

func BuildSyncRequest(session *AuthSession, login uint64, opts ...SyncOptions) ([]byte, error) {
	if len(session.Extension28) == 0 {
		return nil, errors.New("missing extension 28 in session")
	}

	var opt SyncOptions
	if len(opts) > 0 {
		opt = opts[0]
	}

	extRes, err := ComputeChallengeContext(opt.Context, session.Extension28)
	if err != nil {
		return nil, fmt.Errorf("failed computing extension 28 confirmation: %w", err)
	}

	chalPrefix := binary.LittleEndian.Uint64(session.Challenge[:8])
	confirmation := extRes ^ chalPrefix ^ login ^ uint64(ClientBuild)

	emptyMD5 := md5.Sum(nil)
	var tag28 [28]byte
	copy(tag28[12:], emptyMD5[:])

	installNum := opt.InstallationNumber
	if installNum == 0 {
		installNum = GenerateRandomInstallationNumber()
	}

	clientDecl := opt.ClientDeclaration
	if len(clientDecl) == 0 {
		clientDecl = BuildClientDeclaration(opt.DeviceID)
	}

	marketCache := opt.MarketCache
	if len(marketCache) == 0 {
		marketCache = DefaultMarketCache
		if opt.FullMarketCatalog {
			marketCache = make([]byte, 44)
			copy(marketCache[12:28], emptyMD5[:])
			copy(marketCache[28:44], emptyMD5[:])
		}
	}

	fields := []struct {
		tag uint8
		val []byte
	}{
		{0x22, packUint64(0x3FC)},
		{0x6C, packUint64(installNum)},
		{0x16, []byte{0x01, 0, 0, 0, 0, 0, 0, 0, 0}},
		{0x18, make([]byte, 8)},
		{0x84, nil},
		{0x7F, clientDecl},
		{0x07, marketCache},
		{0x28, tag28[:]},
		{0x11, make([]byte, 16)},
		{0x58, packUint64(confirmation)},
	}

	var buf bytes.Buffer
	for _, f := range fields {
		var hdr [5]byte
		hdr[0] = f.tag
		binary.LittleEndian.PutUint32(hdr[1:5], uint32(len(f.val)))
		buf.Write(hdr[:])
		if len(f.val) > 0 {
			buf.Write(f.val)
		}
	}
	return buf.Bytes(), nil
}

func PerformSync(r io.Reader, w io.Writer, session *AuthSession, login uint64, opts ...SyncOptions) (*SyncResult, error) {
	reqBody, err := BuildSyncRequest(session, login, opts...)
	if err != nil {
		return nil, err
	}

	outState := session.OutState
	if outState == nil {
		outState = NewRollingPayload(session.Table)
	}
	inState := session.InState
	if inState == nil {
		inState = NewRollingPayload(session.Table)
	}

	encBody := outState.Encode(reqBody)
	if err := WriteFrame(w, FrameHeader{Type: TypeInitialSync, Length: uint32(len(encBody)), Sequence: 3, Flags: FlagFinal}, encBody); err != nil {
		return nil, err
	}

	var cachedSpecs map[string]MarginSymbol
	if len(opts) > 0 {
		cachedSpecs = opts[0].CachedMarginSpecs
	}
	var chunks [][]byte
	var totalBytes int

	for {
		hdr, err := ReadHeader(r)
		if err != nil {
			return &SyncResult{PayloadBytes: totalBytes}, err
		}
		rawPayload, err := ReadFramePayload(r, hdr.Length)
		if err != nil {
			return &SyncResult{PayloadBytes: totalBytes}, err
		}

		compressed := (hdr.Flags & FlagCompressed) != 0
		decPayload := inState.Decode(rawPayload, compressed)

		if hdr.Type != TypeInitialSync {
			continue
		}

		piece := decPayload
		if compressed {
			piece, err = DecompressLZO(decPayload)
			if err != nil {
				return &SyncResult{PayloadBytes: totalBytes}, err
			}
		}

		chunks = append(chunks, piece)
		totalBytes += len(piece)
		if totalBytes > MaxFrameSize {
			return &SyncResult{PayloadBytes: totalBytes}, ErrFrameTooLarge
		}

		if (hdr.Flags & FlagFinal) != 0 {
			break
		}
	}

	full := bytes.Join(chunks, nil)
	res, err := ParseSyncPayloadWithCache(full, login, cachedSpecs)
	if err != nil {
		return &SyncResult{PayloadBytes: len(full)}, err
	}
	res.PayloadBytes = len(full)
	return res, nil
}

func ParseSyncPayload(payload []byte, login uint64) (*SyncResult, error) {
	return ParseSyncPayloadWithCache(payload, login, nil)
}

func ParseSyncPayloadWithCache(payload []byte, login uint64, cachedSpecs map[string]MarginSymbol) (*SyncResult, error) {
	var marker [9]byte
	marker[0] = AccountRecordTag
	binary.LittleEndian.PutUint64(marker[1:], login)

	off := bytes.Index(payload, marker[:])
	if off < 0 || off+1+AccountRecordSize > len(payload) {
		return nil, &ParseDetailError{Reason: "account_record_missing", Err: ErrProtocolMismatch}
	}
	end := off + 1 + AccountRecordSize
	record := payload[off+1 : end]

	flags := binary.LittleEndian.Uint32(record[456:460])

	balance := math.Float64frombits(binary.LittleEndian.Uint64(record[1836:1844]))
	credit := math.Float64frombits(binary.LittleEndian.Uint64(record[1844:1852]))
	var leverage uint32
	if value := int32(binary.LittleEndian.Uint32(record[2020:2024])); value > 0 {
		leverage = uint32(value)
	}

	name := decodeUTF16String(record[24:152])
	currency := decodeUTF16String(record[336:368])
	if currency == "" {
		currency = "USD"
	}

	res := &SyncResult{
		Account: AccountSnapshot{
			Login:      login,
			Balance:    balance,
			Credit:     credit,
			Leverage:   leverage,
			Currency:   currency,
			IsInvestor: flags&InvestorFlag != 0,
			Name:       name,
		},
		RawData:      payload,
		PayloadBytes: len(payload),
	}

	// Parse positions (Tag 0x24 / 0x20) and orders (Tag 0x1F) from the post-account trades section.
	parseEmbeddedRecords(payload, end, res)
	res.Account.Margin, res.Account.MarginAvailable, res.MarginSpecs, res.SymbolSpecs = calculateNativeMargin(payload[:off], payload[end:], res, cachedSpecs)
	return res, nil
}

func parseEmbeddedRecords(payload []byte, start int, res *SyncResult) {
	if start < 0 || start >= len(payload) {
		return
	}
	var loginBuf [8]byte
	binary.LittleEndian.PutUint64(loginBuf[:], res.Account.Login)
	loginBytes := loginBuf[:]

	var seenTickets map[uint64]bool
	markSeen := func(ticket uint64) bool {
		if seenTickets == nil {
			seenTickets = make(map[uint64]bool, 4)
		}
		if seenTickets[ticket] {
			return false
		}
		seenTickets[ticket] = true
		return true
	}

	// 1. Scan for standard MT5 native 672-byte position/order records using SIMD bytes.Index.
	// Login sits at record offset +72, so the record spans [i-72 : i+600].
	const rec672 = 672
	const tailFromLogin = rec672 - posLoginOffset // 600
	if start+tailFromLogin <= len(payload) {
		scanEnd := len(payload) - tailFromLogin + 8
		for pos := start; pos+8 <= scanEnd; {
			rel := bytes.Index(payload[pos:scanEnd], loginBytes)
			if rel < 0 {
				break
			}
			i := pos + rel
			rec := payload[i : i+tailFromLogin]
			symbol := decodeUTF16String(rec[posSymbolOffset-posLoginOffset : posSymbolEnd-posLoginOffset])
			var nativeTicket uint64
			if i >= posLoginOffset {
				nativeTicket = binary.LittleEndian.Uint64(payload[i-posLoginOffset : i-posLoginOffset+8])
			}
			identifier := binary.LittleEndian.Uint64(rec[posIdentifierOffset-posLoginOffset : posIdentifierOffset-posLoginOffset+8])
			ticket := identifier
			if ticket == 0 {
				ticket = nativeTicket
			}
			if ticket == 0 {
				ticket = binary.LittleEndian.Uint64(rec[posFallbackTicketOffset-posLoginOffset : posFallbackTicketOffset-posLoginOffset+8])
			}
			if len(symbol) >= 2 && ticket > 0 && markSeen(ticket) {
				openTime := binary.LittleEndian.Uint32(rec[posOpenTimeOffset-posLoginOffset : posOpenTimeOffset-posLoginOffset+4])
				side := int(binary.LittleEndian.Uint32(rec[posSideOffset-posLoginOffset : posSideOffset-posLoginOffset+4]))
				openPrice := finiteOrZero(floatAt(rec, posOpenPriceOffset-posLoginOffset))
				currPrice := finiteOrZero(floatAt(rec, posCurrentPriceOffset-posLoginOffset))
				sl := finiteOrZero(floatAt(rec, posSLOffset-posLoginOffset))
				tp := finiteOrZero(floatAt(rec, posTPOffset-posLoginOffset))
				volumeUnits := binary.LittleEndian.Uint64(rec[posVolumeUnitsOffset-posLoginOffset : posVolumeUnitsOffset-posLoginOffset+8])
				lots := float64(volumeUnits) / 100_000_000.0
				contractSize := finiteOrZero(floatAt(rec, posContractSizeOffset-posLoginOffset))
				if lots <= 0 && contractSize > 0 {
					lots = contractSize
				}
				profit := finiteOrZero(floatAt(rec, posProfitOffset-posLoginOffset))
				swap := finiteOrZero(floatAt(rec, posSwapOffset-posLoginOffset))
				rateProfit := finiteOrZero(floatAt(rec, posRateProfitOffset-posLoginOffset))
				priceDigits := binary.LittleEndian.Uint32(rec[posPriceDigitsOffset-posLoginOffset : posPriceDigitsOffset-posLoginOffset+4])
				currencyDigits := binary.LittleEndian.Uint32(rec[posCurrencyDigitsOffset-posLoginOffset : posCurrencyDigitsOffset-posLoginOffset+4])
				comment := decodeUTF16String(rec[posCommentOffset-posLoginOffset : posCommentEnd-posLoginOffset])

				if side <= 1 {
					position := PositionSnapshot{
						Ticket:         ticket,
						Symbol:         symbol,
						Type:           side,
						Lots:           lots,
						VolumeUnits:    volumeUnits,
						OpenPrice:      openPrice,
						CurrentPrice:   currPrice,
						SL:             sl,
						TP:             tp,
						Profit:         profit,
						Swap:           swap,
						RateProfit:     rateProfit,
						ContractSize:   contractSize,
						PriceDigits:    priceDigits,
						CurrencyDigits: currencyDigits,
						OpenTime:       openTime,
						Comment:        comment,
					}
					if i >= posLoginOffset {
						// The record starts 72 bytes before login. idn can change on
						// a netting reversal while expert_position_id stays stable.
						position.NativeTicket = binary.LittleEndian.Uint64(payload[i-posLoginOffset : i-posLoginOffset+8])
						position.Identifier = identifier
					}
					res.Positions = append(res.Positions, position)
				} else if side <= 7 {
					res.Orders = append(res.Orders, OrderSnapshot{
						Ticket:       ticket,
						Symbol:       symbol,
						Type:         side,
						Lots:         lots,
						VolumeUnits:  volumeUnits,
						Digits:       priceDigits,
						Price:        openPrice,
						CurrentPrice: currPrice,
						SL:           sl,
						TP:           tp,
						OpenTime:     openTime,
						Comment:      comment,
					})
				}
				pos = i + tailFromLogin
			} else {
				pos = i + 1
			}
		}
	}

	// 2. Fallback to 793-byte tagged records if no 672-byte records found.
	const recSize = 793
	if len(res.Positions) == 0 && len(res.Orders) == 0 && start+recSize <= len(payload) {
		tag1F := [5]byte{0x1F, 1, 0, 0, 0}
		tag20 := [5]byte{0x20, 1, 0, 0, 0}
		scanEnd := len(payload) - recSize + 5
		for pos := start; pos+5 <= scanEnd; {
			seg := payload[pos:scanEnd]
			idx1 := bytes.Index(seg, tag1F[:])
			idx2 := bytes.Index(seg, tag20[:])
			if idx1 < 0 && idx2 < 0 {
				break
			}
			rel := idx1
			if rel < 0 || (idx2 >= 0 && idx2 < rel) {
				rel = idx2
			}
			i := pos + rel
			tag := payload[i]
			rec := payload[i : i+recSize]
			symbol := decodeUTF16String(rec[240:272])
			if len(symbol) >= 2 {
				ticket := binary.LittleEndian.Uint64(rec[4:12])
				if markSeen(ticket) {
					if tag == 0x20 {
						res.Positions = append(res.Positions, PositionSnapshot{
							Ticket: ticket,
							Symbol: symbol,
						})
					} else {
						res.Orders = append(res.Orders, OrderSnapshot{
							Ticket: ticket,
							Symbol: symbol,
						})
					}
					pos = i + recSize
					continue
				}
			}
			pos = i + 1
		}
	}
}

func packUint64(v uint64) []byte {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], v)
	return buf[:]
}

func decodeUTF16String(b []byte) string {
	n := len(b) / 2
	if n == 0 {
		return ""
	}
	var asciiBuf [64]byte
	if n <= len(asciiBuf) {
		asciiLen := 0
		allASCII := true
		for i := 0; i+2 <= len(b); i += 2 {
			w := binary.LittleEndian.Uint16(b[i : i+2])
			if w == 0 {
				break
			}
			if w > 0x7F {
				allASCII = false
				break
			}
			asciiBuf[asciiLen] = byte(w)
			asciiLen++
		}
		if allASCII {
			if asciiLen == 0 {
				return ""
			}
			return string(asciiBuf[:asciiLen])
		}
	}
	var stackWords [64]uint16
	words := stackWords[:0]
	if n > len(stackWords) {
		words = make([]uint16, 0, n)
	}
	for i := 0; i+2 <= len(b); i += 2 {
		w := binary.LittleEndian.Uint16(b[i : i+2])
		if w == 0 {
			break
		}
		words = append(words, w)
	}
	if len(words) == 0 {
		return ""
	}
	return string(utf16.Decode(words))
}
