package transactionpool

import (
	"bytes"
	"runtime"
	"strings"
	"testing"

	cbornode "github.com/ipfs/go-ipld-cbor"
	"github.com/multiformats/go-multihash"
	"vsc-node/modules/common"
)

func cborText(n int) []byte {
	return append([]byte{0x79, byte(n >> 8), byte(n)}, strings.Repeat("k", n)...)
}

func TestCborTooCostly(t *testing.T) {
	nest := func(d int) []byte { return append(bytes.Repeat([]byte{0x81}, d), 0x01) }
	list := func(n int) []byte { return append([]byte{0x99, byte(n >> 8), byte(n)}, make([]byte, n)...) }
	for name, c := range map[string]struct {
		b    []byte
		want bool
	}{
		"number": {[]byte{0x01}, false}, "empty": {nil, true},
		"200 levels": {nest(200), false}, "2,000 levels": {nest(2000), true}, "16,000 levels": {nest(16000), true},
		"2,000 items": {list(2000), true}, "900 items": {list(900), false},
		"a long key over 2,000 items":  {append(append([]byte{0xa1}, cborText(14000)...), list(2000)...), true},
		"a long text beside 900 items": {append(append(append([]byte{0xa2, 0x61, 'a'}, cborText(8000)...), 0x61, 'b'), list(900)...), false},
		"cut off":                      {[]byte{0x82, 0x01}, true}, "text past the end": {[]byte{0x65, 'a'}, true},
		"list longer than the bytes": {[]byte{0x9b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, true},
		"map longer than the bytes":  {[]byte{0xbb, 0x80, 0, 0, 0, 0, 0, 0, 1, 1}, true},
		"tags in tags":               {append(bytes.Repeat([]byte{0xc1}, 5000), 1), true},
		"indefinite":                 {[]byte{0x9f, 0x01, 0xff}, true},
	} {
		if got := cborCost(c.b) > maxCborCost; got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// The payloads of one message share a limit; a message full of contract calls is far below it.
func TestCborGuard_OneLimitForAllPayloads(t *testing.T) {
	call, err := common.EncodeDagCbor(map[string]interface{}{"contract_id": "vsc1BdrQ6EtbQ64rq2PkPd21x4MaLnVRcJj85d", "action": "swap", "payload": "{}", "rc_limit": 1000, "caller": "hive:abc",
		"intents": []interface{}{map[string]interface{}{"type": "transfer.allow", "args": map[string]interface{}{"limit": "0.001", "token": "hbd"}}}})
	if err != nil {
		t.Fatal(err)
	}
	sig, _ := common.EncodeDagCbor(SignaturePackage{Type: "vsc-sig"})
	deep := append(append([]byte{0xa1, 0x61, 'a'}, bytes.Repeat([]byte{0x81}, 300)...), 1)
	for name, c := range map[string]struct {
		payload []byte
		n       int
		want    bool
	}{"68 calls": {call, 68, false}, "3 deep payloads": {deep, 3, false}, "30 deep payloads": {deep, 30, true}} {
		sh := VSCTransactionShell{Type: "vsc-tx", Version: "0.2"}
		for i := 0; i < c.n; i++ {
			sh.Tx = append(sh.Tx, VSCTransactionOp{Type: "call", Payload: c.payload})
		}
		b, err := common.EncodeDagCbor(sh)
		if err != nil || len(b) > MAX_TX_SIZE {
			t.Fatal(len(b), err)
		}
		_, err = (&TransactionPool{}).IngestTx(SerializedVSCTransaction{Tx: b, Sig: sig})
		if got := err != nil && strings.Contains(err.Error(), "too costly"); got != c.want {
			t.Errorf("%s in %d bytes: %v, want refused %v", name, len(b), err, c.want)
		}
	}
}

// The largest shapes that still pass stay within the limit.
func TestCborGuard_WhatPassesIsCheap(t *testing.T) {
	list := func(n int) []byte { return append([]byte{0x99, byte(n >> 8), byte(n)}, make([]byte, n)...) }
	shapes := map[string]func(k int) []byte{
		"one long key": func(k int) []byte { return append(append([]byte{0xa1}, cborText(k)...), list(500)...) },
		"many keys": func(k int) (b []byte) {
			for i := 0; i < 28; i++ {
				b = append(append(b, 0xa1), cborText(k/28+1)...)
			}
			return append(b, list(500)...)
		},
		"deep": func(k int) []byte { return append(bytes.Repeat([]byte{0x81}, k), 1) },
		"tags": func(k int) []byte { return append(bytes.Repeat([]byte{0xd8, 0x2a, 0x81}, k), 1) },
		"lists": func(k int) []byte {
			return append([]byte{0x99, byte(k >> 8), byte(k)}, bytes.Repeat([]byte{0x81, 1}, k)...)
		},
	}
	for name, shape := range shapes {
		k := 14000 // the largest one that passes
		for ; len(shape(k)) > MAX_TX_SIZE || cborCost(shape(k)) > maxCborCost; k-- {
		}
		b := shape(k)
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		if n, err := cbornode.Decode(b, multihash.SHA2_256, -1); err == nil {
			n.MarshalJSON()
		}
		runtime.ReadMemStats(&m1)
		kb := (m1.TotalAlloc - m0.TotalAlloc) >> 10
		t.Logf("%s: %d bytes cost %d KB", name, len(b), kb)
		if kb > 8*1024 {
			t.Errorf("%s: %d KB", name, kb)
		}
	}
}
