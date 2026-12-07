package protocol

import (
	"bytes"
	"encoding/binary"
)

// MaxSubscribeSymbols bounds the number of symbol indices permitted in a single
// read-only 0x96 quote subscription request.
const MaxSubscribeSymbols = 1024

// Only these exact query shapes may reach the authenticated stream. This guard
// runs before encryption or writing, so a rejected command cannot advance it.
func validateReadOnlyCommand(command []byte) error {
	if len(command) == 0 {
		return ErrReadOnlyCommand
	}
	switch command[0] {
	case 0x02, 0x0d, 0x10, 0x21:
		// 0x02: keepalive ping; 0x0d: graceful disconnect;
		// 0x10: server configuration; 0x21: optional auxiliary table.
		if len(command) == 1 {
			return nil
		}
	case 0x08, 0x0a:
		// Read-only configuration table sync: 1-byte opcode + 16-byte MD5 cache digest.
		if len(command) == 17 {
			return nil
		}
	case 0x22:
		if len(command) == 9 {
			_, err := HistoryRequest(binary.LittleEndian.Uint32(command[1:]), binary.LittleEndian.Uint32(command[5:]))
			if err == nil {
				return nil
			}
		}
	case 0x1e:
		// Account requests are generated locally from the fixed read-only profile.
		if bytes.Equal(command, AccountRequest(ClientBuild)) {
			return nil
		}
	case 0x96:
		// Read-only quote subscription: 1-byte opcode + u16 count + count * u16 symbol_index.
		if len(command) >= 3 {
			count := int(binary.LittleEndian.Uint16(command[1:3]))
			if count <= MaxSubscribeSymbols && len(command) == 3+2*count {
				return nil
			}
		}
	}
	return ErrReadOnlyCommand
}
