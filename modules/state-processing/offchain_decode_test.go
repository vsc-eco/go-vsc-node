package state_engine_test

import (
	"testing"

	stateEngine "vsc-node/modules/state-processing"
)

// NIL-DECODE-PANIC-1 (row 97): malformed input is an error, never a panic.
func TestOffchainTransactionDecodeMalformed(t *testing.T) {
	for _, in := range [][]byte{{0xff}, {}, {0xa1}, []byte("not cbor")} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("Decode(%x) panicked: %v", in, r)
				}
			}()
			var tx stateEngine.OffchainTransaction
			if err := tx.Decode(in); err == nil {
				t.Fatalf("Decode(%x) accepted malformed input", in)
			}
		}()
	}
}
