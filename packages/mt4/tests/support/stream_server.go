package support

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"sync"
	"testing"
	"time"

	"portexa/mt4/internal/protocol"
)

// StreamServerOptions configures a synthetic loopback MT4 server that stays
// open after initial 0x1e synchronization and delegates streaming to Handler.
type StreamServerOptions struct {
	SymbolsPayload        []byte
	GroupsPayload         []byte
	SymbolsUnchanged      bool
	GroupsUnchanged       bool
	ExpectedSymbolsDigest *[16]byte
	ExpectedGroupsDigest  *[16]byte
	AccountBase           []byte
	InitialTrades         []byte
	Handler               func(peer *StreamPeer) error
}

// StreamPeer wraps the server side of an authenticated MT4 continuous stream.
// Server reads decrypt client Tx; server writes encrypt into client Rx.
type StreamPeer struct {
	Conn net.Conn
	mu   sync.Mutex
	tx   protocol.StreamState // decodes client -> server
	rx   protocol.StreamState // encodes server -> client
}

func (p *StreamPeer) ReadClient(count int) ([]byte, error) {
	return p.tx.Read(p.Conn, count)
}

func (p *StreamPeer) WritePush(plain []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	buf := bytes.Clone(plain)
	p.rx.Encode(buf)
	_, err := io.Copy(p.Conn, bytes.NewReader(buf))
	return err
}

func (p *StreamPeer) WriteKeepalive() error {
	return p.WritePush([]byte{protocol.OpcodeKeepalive})
}

func (p *StreamPeer) WriteDisconnect() error {
	return p.WritePush([]byte{protocol.OpcodeDisconnect})
}

// ReadClientCommand reads one client streaming command (0x02, 0x0d, or 0x96).
func (p *StreamPeer) ReadClientCommand() (byte, []uint16, error) {
	op, err := p.ReadClient(1)
	if err != nil {
		return 0, nil, err
	}
	switch op[0] {
	case protocol.OpcodeKeepalive, protocol.OpcodeDisconnect:
		return op[0], nil, nil
	case protocol.OpcodeSubscribe:
		hdr, err := p.ReadClient(2)
		if err != nil {
			return 0, nil, err
		}
		count := int(binary.LittleEndian.Uint16(hdr))
		body, err := p.ReadClient(count * 2)
		if err != nil {
			return 0, nil, err
		}
		indices := make([]uint16, count)
		for i := range count {
			indices[i] = binary.LittleEndian.Uint16(body[2*i : 2*i+2])
		}
		return op[0], indices, nil
	default:
		return op[0], nil, fmt.Errorf("unexpected client command 0x%02x", op[0])
	}
}

// NewStreamServer starts a loopback synthetic MT4 streaming peer.
func NewStreamServer(t testing.TB, options StreamServerOptions) (string, <-chan error) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	completed := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			completed <- err
			return
		}
		defer conn.Close()
		defer listener.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		completed <- serveStream(conn, options)
	}()
	return listener.Addr().String(), completed
}

func serveStream(conn net.Conn, options StreamServerOptions) error {
	initial := make([]byte, 28)
	if _, err := io.ReadFull(conn, initial); err != nil {
		return err
	}
	response := mustDecodeHex(initialHex)
	if _, err := conn.Write(response); err != nil {
		return err
	}
	state, err := protocol.ReadInitial(bytes.NewReader(response), Login, Password)
	if err != nil {
		return err
	}
	var authHeader [9]byte
	if _, err := io.ReadFull(conn, authHeader[:]); err != nil {
		return err
	}
	length := int(binary.LittleEndian.Uint16(authHeader[1:]))
	if _, err := io.CopyN(io.Discard, conn, int64(length)); err != nil {
		return err
	}
	peer := &StreamPeer{Conn: conn, tx: state.Tx, rx: state.Rx}

	if req, err := peer.ReadClient(1); err != nil || req[0] != 0x10 {
		return fmt.Errorf("expected 0x10 configuration request: %w", err)
	}
	configuration := make([]byte, 196)
	copy(configuration[4:], Server)
	if err := peer.WritePush(append([]byte{0, 0}, compressed(configuration)...)); err != nil {
		return err
	}

	for _, command := range []byte{0x08, 0x0a} {
		req, err := peer.ReadClient(17)
		if err != nil || req[0] != command {
			return fmt.Errorf("invalid table request 0x%02x: %w", command, err)
		}
		var expectedDigest [16]byte
		if command == 0x08 && options.ExpectedSymbolsDigest != nil {
			expectedDigest = *options.ExpectedSymbolsDigest
		} else if command == 0x0a && options.ExpectedGroupsDigest != nil {
			expectedDigest = *options.ExpectedGroupsDigest
		}
		if !bytes.Equal(req[1:], expectedDigest[:]) {
			return fmt.Errorf("unexpected table digest for 0x%02x", command)
		}
		reply := []byte{1}
		if command == 0x08 && !options.SymbolsUnchanged {
			payload := options.SymbolsPayload
			if len(payload) == 0 {
				payload = BuildSymbolRecord(SymbolFixture{
					Name: "TEST.USD", Currency: "TES", Digits: 5, SymbolIndex: 11, CountOriginal: 3,
					ProfitMode: protocol.ProfitModeForex, ContractSize: 100000, MarginDivider: 1, Point: 0.00001,
				})
			}
			reply = append([]byte{0}, compressed(payload)...)
		} else if command == 0x0a && !options.GroupsUnchanged && len(options.GroupsPayload) > 0 {
			reply = append([]byte{0}, compressed(options.GroupsPayload)...)
		}
		if err := peer.WritePush(reply); err != nil {
			return err
		}
	}

	if req, err := peer.ReadClient(1); err != nil || req[0] != 0x21 {
		return fmt.Errorf("expected 0x21 request: %w", err)
	}
	if err := peer.WritePush([]byte{1}); err != nil {
		return err
	}

	req, err := peer.ReadClient(77)
	if err != nil || req[0] != 0x1e {
		return fmt.Errorf("expected 0x1e request: %w", err)
	}
	headers, err := peer.ReadClient(16)
	if err != nil {
		return err
	}
	size := int(binary.LittleEndian.Uint16(headers[8:]))
	if _, err := peer.ReadClient(size); err != nil {
		return err
	}

	account := bytes.Clone(options.AccountBase)
	if len(account) == 0 {
		account = BuildAccountBase(AccountFixture{
			Leverage: 100, Balance: 1000.0, Credit: 0, Currency: "USD", GroupName: "SYNTH-STD",
		})
	}
	if len(account) != protocol.AccountBaseSize {
		return errors.New("synthetic AccountBase must be 0x3600 bytes")
	}
	account = append(account, options.InitialTrades...)
	if err := peer.WritePush(append([]byte{0}, compressed(account)...)); err != nil {
		return err
	}
	if options.Handler != nil {
		return options.Handler(peer)
	}
	return nil
}

type SymbolFixture struct {
	Name          string
	Currency      string
	GroupType     uint32
	Digits        int32
	SymbolIndex   uint32 // +0x74
	CountOriginal uint32 // +0x78 (distinct from +0x74 to catch wrong offset!)
	ProfitMode    uint32
	ContractSize  float64
	TickValue     float64
	TickSize      float64
	MarginMode    uint32
	MarginDivider float64
	Point         float64
}

func BuildSymbolRecord(f SymbolFixture) []byte {
	rec := make([]byte, protocol.SymbolStride)
	copy(rec[protocol.SymbolNameOffset:], f.Name)
	copy(rec[protocol.SymbolCurrencyOffset:], f.Currency)
	binary.LittleEndian.PutUint32(rec[protocol.SymbolGroupTypeOffset:], f.GroupType)
	binary.LittleEndian.PutUint32(rec[protocol.SymbolDigitsOffset:], uint32(f.Digits))
	binary.LittleEndian.PutUint32(rec[protocol.SymbolIndexOffset:], f.SymbolIndex)
	binary.LittleEndian.PutUint32(rec[0x78:], f.CountOriginal)
	binary.LittleEndian.PutUint32(rec[protocol.SymbolProfitModeOffset:], f.ProfitMode)
	binary.LittleEndian.PutUint64(rec[protocol.SymbolContractSizeOffset:], math.Float64bits(f.ContractSize))
	binary.LittleEndian.PutUint64(rec[protocol.SymbolTickValueOffset:], math.Float64bits(f.TickValue))
	binary.LittleEndian.PutUint64(rec[protocol.SymbolTickSizeOffset:], math.Float64bits(f.TickSize))
	binary.LittleEndian.PutUint32(rec[protocol.SymbolMarginModeOffset:], f.MarginMode)
	divider := f.MarginDivider
	if divider == 0 {
		divider = 1
	}
	binary.LittleEndian.PutUint64(rec[0x6e8:], math.Float64bits(divider))
	binary.LittleEndian.PutUint64(rec[protocol.SymbolPointOffset:], math.Float64bits(f.Point))
	return rec
}

type AccountFixture struct {
	Leverage    uint32
	Balance     float64
	Credit      float64
	Currency    string
	GroupName   string
	SpreadDiffs map[uint32]int32
}

func BuildAccountBase(f AccountFixture) []byte {
	account := make([]byte, protocol.AccountBaseSize)
	binary.LittleEndian.PutUint32(account[0x44:], f.Leverage)
	binary.LittleEndian.PutUint64(account[0x48:], math.Float64bits(f.Balance))
	binary.LittleEndian.PutUint64(account[0x50:], math.Float64bits(f.Credit))
	copy(account[protocol.ConGroupOffset:], f.GroupName)
	for secType, diff := range f.SpreadDiffs {
		if secType < protocol.ConGroupSecCount {
			off := protocol.ConGroupSecOffset + int(secType)*protocol.ConGroupSecStride + protocol.ConGroupSecSpreadDiffOffset
			binary.LittleEndian.PutUint32(account[off:], uint32(diff))
		}
	}
	copy(account[0x34f4:], f.Currency)
	binary.LittleEndian.PutUint32(account[0x35d8:], 1)
	return account
}

type TradeFixture struct {
	Ticket           int32
	Symbol           string
	Digits           int32
	Command          int32
	VolumeHundredths int32
	OpenTime         uint32
	CloseTime        uint32
	OpenPrice        float64
	ClosePrice       float64
	SL, TP           float64
	ConvRate         float64
	Commission       float64
	Swap             float64
	Profit           float64
	Taxes            float64
	MarginRate       float64
}

func BuildTradeRecord(f TradeFixture) []byte {
	rec := make([]byte, protocol.TradeRecordSize)
	binary.LittleEndian.PutUint32(rec[0x00:], uint32(f.Ticket))
	copy(rec[0x08:], f.Symbol)
	binary.LittleEndian.PutUint32(rec[0x14:], uint32(f.Digits))
	binary.LittleEndian.PutUint32(rec[0x18:], uint32(f.Command))
	binary.LittleEndian.PutUint32(rec[0x1c:], uint32(f.VolumeHundredths))
	binary.LittleEndian.PutUint32(rec[0x20:], f.OpenTime)
	binary.LittleEndian.PutUint32(rec[0x40:], f.CloseTime)
	marginRate := f.MarginRate
	if marginRate == 0 {
		marginRate = 1
	}
	for off, v := range map[int]float64{
		0x28: f.OpenPrice, 0x30: f.SL, 0x38: f.TP, 0x50: f.ConvRate,
		0x60: f.Commission, 0x70: f.Swap, 0x78: f.ClosePrice,
		0x80: f.Profit, 0x88: f.Taxes, 0xc0: marginRate,
	} {
		binary.LittleEndian.PutUint64(rec[off:], math.Float64bits(v))
	}
	return rec
}

type TickWire struct {
	SymbolIndex  uint16
	Time         uint32 // 0 -> DailyHighRaw/DailyLowRaw
	Bid, Ask     float32
	DailyHighRaw uint32
	DailyLowRaw  uint32
}

func EncodeTickBatch(ticks []TickWire) []byte {
	out := make([]byte, 2+len(ticks)*protocol.TickRecordSize)
	out[0] = protocol.OpcodeTicks
	out[1] = byte(len(ticks))
	for i, tk := range ticks {
		rec := out[2+i*protocol.TickRecordSize:]
		binary.LittleEndian.PutUint16(rec[0:2], tk.SymbolIndex)
		binary.LittleEndian.PutUint32(rec[2:6], tk.Time)
		if tk.Time == 0 {
			binary.LittleEndian.PutUint32(rec[6:10], tk.DailyHighRaw)
			binary.LittleEndian.PutUint32(rec[10:14], tk.DailyLowRaw)
		} else {
			binary.LittleEndian.PutUint32(rec[6:10], math.Float32bits(tk.Bid))
			binary.LittleEndian.PutUint32(rec[10:14], math.Float32bits(tk.Ask))
		}
	}
	return out
}

type TradeUpdateWire struct {
	HeaderID uint32
	Action   uint32
	Balance  float64
	Credit   float64
	Trade    []byte // 224B
}

func EncodeTradeUpdates(updates []TradeUpdateWire) []byte {
	plain := make([]byte, len(updates)*protocol.TradeUpdateRecordSize)
	for i, u := range updates {
		row := plain[i*protocol.TradeUpdateRecordSize:]
		binary.LittleEndian.PutUint32(row[0x00:], u.HeaderID)
		binary.LittleEndian.PutUint32(row[0x04:], u.Action)
		binary.LittleEndian.PutUint64(row[0x18:], math.Float64bits(u.Balance))
		binary.LittleEndian.PutUint64(row[0x20:], math.Float64bits(u.Credit))
		copy(row[0x30:0x30+protocol.TradeRecordSize], u.Trade)
	}
	return append([]byte{protocol.OpcodeTradeUpdates}, compressed(plain)...)
}

func EncodeSymbolsUpdate(symbolRecords []byte) []byte {
	return append([]byte{protocol.OpcodeSymbolsUpdate}, compressed(symbolRecords)...)
}

func EncodeGroupsUpdate(groupBody0x3580 []byte) []byte {
	rec := make([]byte, protocol.GroupUpdateRecordSize)
	copy(rec[protocol.GroupUpdateBodyOffset:], groupBody0x3580)
	return append([]byte{protocol.OpcodeGroupsUpdate}, compressed(rec)...)
}

func EncodeRatesUpdate(count uint32) []byte {
	out := make([]byte, 1+protocol.RateInfoHeaderSize+int(count)*protocol.RateInfoRecordSize)
	out[0] = protocol.OpcodeRatesUpdate
	binary.LittleEndian.PutUint32(out[1+0x14:], count)
	return out
}

func EncodeMailUpdate(bodyLen uint32) []byte {
	plain := make([]byte, 224+int(bodyLen))
	binary.LittleEndian.PutUint32(plain[0xd4:], bodyLen)
	return append([]byte{protocol.OpcodeMail}, compressed(plain)...)
}

func EncodeNewsUpdate(bodyLen uint32) []byte {
	out := make([]byte, 1+6+int(bodyLen))
	out[0] = protocol.OpcodeNews
	binary.LittleEndian.PutUint32(out[1:5], bodyLen)
	return out
}

func EncodeNewsBodyUpdate(status byte, body []byte) []byte {
	if status == 0 {
		out := make([]byte, 2+6+len(body))
		out[0] = protocol.OpcodeNewsBody
		out[1] = 0
		binary.LittleEndian.PutUint32(out[2:6], uint32(len(body)))
		copy(out[8:], body)
		return out
	}
	out := []byte{protocol.OpcodeNewsBody, status, 0, 0, 0, 0}
	return append(out, compressed(body)...)
}

func mustDecodeHex(s string) []byte {
	out := make([]byte, len(s)/2)
	for i := range out {
		var b byte
		for j := range 2 {
			ch := s[2*i+j]
			b <<= 4
			switch {
			case ch >= '0' && ch <= '9':
				b |= ch - '0'
			case ch >= 'a' && ch <= 'f':
				b |= ch - 'a' + 10
			case ch >= 'A' && ch <= 'F':
				b |= ch - 'A' + 10
			}
		}
		out[i] = b
	}
	return out
}
