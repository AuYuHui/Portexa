package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
)

type marginSymbol struct {
	mode                                  uint32
	contract, tickValue, tickSize         float64
	initial, maintenance, hedged, divider float64
}

type marginSide struct{ volume, price, rate float64 }
type marginPosition struct {
	buy, sell marginSide
	config    marginSymbol
	found     bool
}

// SymbolIndex caches parsed per-symbol margin configurations indexed by symbol
// name. It is immutable after construction and safe for concurrent reads.
type SymbolIndex struct {
	byName map[string]marginSymbol
}

// BuildSymbolIndex parses a validated Symbols (0x08) table into an immutable
// lookup index so repeated margin calculations avoid rescanning the full table.
func BuildSymbolIndex(symbols []byte) (*SymbolIndex, error) {
	if len(symbols)%SymbolStride != 0 {
		return nil, errors.New("margin configuration has an invalid boundary")
	}
	byName := make(map[string]marginSymbol, len(symbols)/SymbolStride)
	for off := 0; off < len(symbols); off += SymbolStride {
		rec := symbols[off : off+SymbolStride]
		name := rec[:12]
		if end := bytes.IndexByte(name, 0); end >= 0 {
			name = name[:end]
		}
		byName[string(name)] = parseMarginSymbol(rec)
	}
	return &SymbolIndex{byName: byName}, nil
}

func parseMarginSymbol(data []byte) marginSymbol {
	return marginSymbol{
		mode:        binary.LittleEndian.Uint32(data[0x6c8:]),
		contract:    moneyAt(data, 0x6a8),
		tickValue:   moneyAt(data, 0x6b0),
		tickSize:    moneyAt(data, 0x6b8),
		initial:     moneyAt(data, 0x6d0),
		maintenance: moneyAt(data, 0x6d8),
		hedged:      moneyAt(data, 0x6e0),
		divider:     moneyAt(data, 0x6e8),
	}
}

func moneyAt(data []byte, offset int) float64 {
	return math.Float64frombits(binary.LittleEndian.Uint64(data[offset:]))
}

// CalculateMargin follows the analyzed client's group overrides and per-symbol
// margin modes. Prices and conversion rates come from the same account block;
// it does not mix in a later quote or infer margin from balance/equity.
func CalculateMargin(account *AccountInfo, symbols []byte) error {
	positions, err := collectMarginPositions(account)
	if err != nil {
		return err
	}
	if len(positions) == 0 {
		account.MarginAvailable = true
		return nil
	}
	if len(account.Raw) < AccountBaseSize || len(symbols)%SymbolStride != 0 {
		return errors.New("margin configuration has an invalid boundary")
	}
	// Scan backward so duplicate symbol names retain the last entry's config
	// while stopping early once all open position symbols are resolved,
	// without allocating a full-table map or per-symbol strings.
	remaining := len(positions)
	for off := len(symbols) - SymbolStride; off >= 0 && remaining > 0; off -= SymbolStride {
		rec := symbols[off : off+SymbolStride]
		name := rec[:12]
		if end := bytes.IndexByte(name, 0); end >= 0 {
			name = name[:end]
		}
		if p, needed := positions[string(name)]; needed && !p.found {
			p.config = parseMarginSymbol(rec)
			p.found = true
			remaining--
		}
	}
	return finalizeMargin(account, positions)
}

// CalculateMarginWithIndex computes account margin using a prebuilt SymbolIndex
// instead of scanning the raw Symbols (0x08) byte slice.
func CalculateMarginWithIndex(account *AccountInfo, index *SymbolIndex) error {
	positions, err := collectMarginPositions(account)
	if err != nil {
		return err
	}
	if len(positions) == 0 {
		account.MarginAvailable = true
		return nil
	}
	if len(account.Raw) < AccountBaseSize {
		return errors.New("margin configuration has an invalid boundary")
	}
	if index != nil {
		for name, p := range positions {
			if cfg, found := index.byName[name]; found {
				p.config = cfg
				p.found = true
			}
		}
	}
	return finalizeMargin(account, positions)
}

func collectMarginPositions(account *AccountInfo) (map[string]*marginPosition, error) {
	var positions map[string]*marginPosition
	for _, order := range account.Orders {
		if order.Command != 0 && order.Command != 1 {
			continue
		}
		if order.Symbol == "" || order.VolumeHundredths <= 0 || order.MarginRate <= 0 {
			return nil, errors.New("position has no usable margin conversion rate or volume")
		}
		if positions == nil {
			positions = make(map[string]*marginPosition, 4)
		}
		p := positions[order.Symbol]
		if p == nil {
			p = &marginPosition{}
			positions[order.Symbol] = p
		}
		side := &p.buy
		if order.Command == 1 {
			side = &p.sell
		}
		volume := float64(order.VolumeHundredths)
		side.volume += volume
		side.price += volume * order.OpenPrice
		side.rate += volume * order.MarginRate
	}
	return positions, nil
}

func finalizeMargin(account *AccountInfo, positions map[string]*marginPosition) error {
	// The symbol manager stores the copied group at +0x10; its overrides at
	// +0x10a8 and count at +0x34a8 map to these account wire offsets.
	overrides := binary.LittleEndian.Uint32(account.Raw[0x34f0:])
	if overrides > 128 {
		return errors.New("margin override count exceeds group layout")
	}
	largestSide := binary.LittleEndian.Uint32(account.Raw[0x3540:]) != 0
	names := make([]string, 0, len(positions))
	for name := range positions {
		names = append(names, name)
	}
	sort.Strings(names)
	total := 0.0
	for _, name := range names {
		p := positions[name]
		if !p.found {
			return fmt.Errorf("%w: missing position symbol configuration", ErrUnsupportedProtocol)
		}
		config := p.config
		for index := uint32(0); index < overrides; index++ {
			row := account.Raw[0x10f0+int(index)*72:][:72]
			label := row[:12]
			if end := bytes.IndexByte(label, 0); end >= 0 {
				label = label[:end]
			}
			if string(label) == name {
				if divider := moneyAt(row, 0x20); divider != math.MaxFloat64 {
					config.divider = divider
				}
				break
			}
		}
		value, err := symbolMargin(config, *p, float64(account.Leverage), largestSide)
		if err != nil {
			return err
		}
		total += value
	}
	account.Margin = total / 100
	if math.IsNaN(account.Margin) || math.IsInf(account.Margin, 0) || account.Margin < 0 {
		return errors.New("calculated margin is not finite or nonnegative")
	}
	account.MarginAvailable = true
	return nil
}

func symbolMargin(config marginSymbol, position marginPosition, leverage float64, largestSide bool) (float64, error) {
	if config.mode > 4 {
		return 0, fmt.Errorf("%w: margin mode", ErrUnsupportedProtocol)
	}
	values := [7]float64{config.contract, config.tickValue, config.tickSize, config.initial, config.maintenance, config.hedged, config.divider}
	for _, value := range values {
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return 0, errors.New("invalid margin configuration value")
		}
	}
	if config.divider <= 0 || ((config.mode == 0 || config.mode == 4) && leverage <= 0) || (config.mode == 3 && (config.tickSize <= 0 || config.tickValue <= 0)) {
		return 0, errors.New("invalid margin divisor")
	}
	unit := func(price float64, hedged bool) float64 {
		base := config.initial
		if config.mode == 2 {
			base = config.maintenance
		} else if base <= 0 {
			base = config.contract
			if config.mode != 0 {
				base *= price
			}
			if config.mode == 3 {
				base = base / config.tickSize * config.tickValue
			}
		}
		if hedged {
			base = config.hedged
			if config.initial <= 0 && (config.mode == 1 || config.mode == 3 || config.mode == 4) {
				base *= price
			}
			if config.initial <= 0 && config.mode == 3 {
				base = base / config.tickSize * config.tickValue
			}
		}
		if config.mode == 0 || config.mode == 4 {
			base /= leverage
		}
		return base / config.divider
	}
	sideMargin := func(side marginSide) float64 {
		if side.volume == 0 {
			return 0
		}
		return side.volume * unit(side.price/side.volume, false) * (side.rate / side.volume)
	}
	if largestSide && position.buy.volume > 0 && position.sell.volume > 0 {
		return math.Max(sideMargin(position.buy), sideMargin(position.sell)), nil
	}
	volume := position.buy.volume + position.sell.volume
	price := (position.buy.price + position.sell.price) / volume
	rate := (position.buy.rate + position.sell.rate) / volume
	unhedged := math.Abs(position.buy.volume - position.sell.volume)
	return (unhedged*unit(price, false) + (volume-unhedged)*unit(price, true)) * rate, nil
}
