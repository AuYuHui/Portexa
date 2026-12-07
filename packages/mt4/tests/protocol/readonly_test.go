package protocol_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	. "portexa/mt4/internal/protocol"
)

func TestReadOnlyCommandGuardRejectsEverythingOutsideQueryShapes(t *testing.T) {
	for command := 0; command < 256; command++ {
		if command == 0x02 || command == 0x0d || command == 0x10 || command == 0x21 {
			continue
		}
		state := StreamState{Counter: 9, Previous: 7}
		before := state
		var output bytes.Buffer
		err := WriteCommand(&output, &state, []byte{byte(command)})
		if !errors.Is(err, ErrReadOnlyCommand) || output.Len() != 0 || state != before {
			t.Fatalf("unapproved command %02x changed the stream or reached the writer", command)
		}
	}

	// Build malformed 0x96 shapes (truncated, length mismatch, count exceeding limit).
	overLimit := make([]byte, 3+2*(MaxSubscribeSymbols+1))
	overLimit[0] = 0x96
	binary.LittleEndian.PutUint16(overLimit[1:3], uint16(MaxSubscribeSymbols+1))

	maxCount := make([]byte, 3+2*MaxSubscribeSymbols)
	maxCount[0] = 0x96
	binary.LittleEndian.PutUint16(maxCount[1:3], uint16(MaxSubscribeSymbols))

	for _, command := range [][]byte{
		nil,
		{0x02, 0},
		{0x0d, 0},
		{0x10, 0},
		{0x21, 0},
		{0x08}, append([]byte{0x08}, make([]byte, 15)...), append([]byte{0x08}, make([]byte, 17)...),
		append([]byte{0x0a}, make([]byte, 15)...), append([]byte{0x0a}, make([]byte, 17)...),
		{0x22, 0}, {0x1e, 0}, append(AccountRequest(1470), 0),
		{0x96}, {0x96, 0}, {0x96, 1, 0}, {0x96, 1, 0, 1}, {0x96, 1, 0, 1, 0, 0},
		{0x96, 0, 0, 0, 0},
		overLimit,
	} {
		state := StreamState{Counter: 3, Previous: 11}
		before := state
		var output bytes.Buffer
		if err := WriteCommand(&output, &state, command); !errors.Is(err, ErrReadOnlyCommand) || output.Len() != 0 || state != before {
			t.Fatalf("malformed query (len=%d) escaped the read-only guard", len(command))
		}
	}

	nonZeroDigest := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	subTwo, err := SubscribeQuotesCommand([]uint16{65, 43, 65})
	if err != nil {
		t.Fatalf("SubscribeQuotesCommand failed: %v", err)
	}
	wantSubTwo := []byte{0x96, 2, 0, 43, 0, 65, 0}
	if !bytes.Equal(subTwo, wantSubTwo) {
		t.Fatalf("SubscribeQuotesCommand = %x, want %x", subTwo, wantSubTwo)
	}
	for _, command := range [][]byte{
		PingCommand(),
		DisconnectCommand(),
		{0x10}, {0x21},
		append([]byte{0x08}, make([]byte, 16)...),
		append([]byte{0x0a}, make([]byte, 16)...),
		append([]byte{0x08}, nonZeroDigest...),
		append([]byte{0x0a}, nonZeroDigest...),
		AccountRequest(1492),
		{0x96, 0, 0},
		subTwo,
		maxCount,
	} {
		var output bytes.Buffer
		if err := WriteCommand(&output, &StreamState{}, command); err != nil || output.Len() != len(command) {
			t.Fatalf("read-only query (op=0x%02x, len=%d) rejected: %v", command[0], len(command), err)
		}
	}

	tooMany := make([]uint16, MaxSubscribeSymbols+1)
	for i := range tooMany {
		tooMany[i] = uint16(i)
	}
	if _, err := SubscribeQuotesCommand(tooMany); !errors.Is(err, ErrResourceLimit) {
		t.Fatalf("expected ErrResourceLimit for oversized subscription, got %v", err)
	}
}
