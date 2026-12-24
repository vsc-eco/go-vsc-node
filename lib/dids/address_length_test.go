package dids_test

import (
	"math/rand"
	"strings"
	"testing"
	"time"

	"vsc-node/lib/dids"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/base58"
	"github.com/btcsuite/btcd/btcutil/bech32"
	"github.com/btcsuite/btcd/chaincfg"
)

// btcSupported is what the Bitcoin DID parsers accepted before they checked the
// length.
func btcSupported(addr string, p *chaincfg.Params) bool {
	if p == &chaincfg.MainNetParams && strings.HasPrefix(addr, "bc1p") {
		return false
	}
	d, err := btcutil.DecodeAddress(addr, p)
	if err != nil {
		return false
	}
	switch d.(type) {
	case *btcutil.AddressPubKeyHash, *btcutil.AddressScriptHash, *btcutil.AddressWitnessPubKeyHash:
		return true
	}
	return false
}

// The length limit refuses nothing that was accepted: every node must answer
// system.verify_address the same, with this change or without it.
func TestVerifyAddress_LengthLimitChangesNoAnswer(t *testing.T) {
	rng := rand.New(rand.NewSource(24))
	check := func(addr string) {
		t.Helper()
		for _, n := range []struct {
			prefix string
			p      *chaincfg.Params
			main   bool
		}{{dids.BtcDIDPrefix, &chaincfg.MainNetParams, true}, {dids.BtcTestnetDIDPrefix, &chaincfg.TestNet3Params, false}} {
			want := "unknown"
			if btcSupported(addr, n.p) {
				want = "user:btc"
			}
			if got := dids.VerifyAddress(n.prefix+addr, n.main); got != want {
				t.Fatalf("%q (mainnet %v): %s, want %s", addr, n.main, got, want)
			}
		}
	}
	accepted := 0
	for i := 0; i < 20_000; i++ {
		// Valid checksums over payloads of every length, so the only thing that
		// can refuse them is the length.
		payload := make([]byte, rng.Intn(130))
		if i%4 == 0 {
			payload = make([]byte, 20)
		}
		rng.Read(payload)
		if i%3 == 0 { // leading zero bytes become leading ones
			clear(payload[:rng.Intn(len(payload)+1)])
		}
		b58 := base58.CheckEncode(payload, []byte{0x00, 0x05, 0x6f, 0xc4, 0x80}[rng.Intn(5)])
		check(b58)
		if btcSupported(b58, &chaincfg.MainNetParams) {
			accepted++
		}
		if data, err := bech32.ConvertBits(payload, 8, 5, true); err == nil {
			if s, err := bech32.Encode([]string{"bc", "tb"}[rng.Intn(2)], append([]byte{0}, data...)); err == nil {
				check(s)
				check(strings.ToUpper(s))
			}
		}
	}
	if accepted < 1000 {
		t.Fatalf("only %d of the addresses were valid: the test tests nothing", accepted)
	}
	const hexd = "0123456789abcdef"
	for _, n := range []int{66, 130} { // raw public keys: never a supported type
		b := make([]byte, n)
		for i := range b {
			b[i] = hexd[rng.Intn(16)]
		}
		check("02" + string(b[2:]))
		check("04" + string(b[2:]))
	}
	check("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")
	check("0479be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798483ada7726a3c4655da4fbfc0e1108a8fd17b448a68554199c47d08ffb10d4b8")
}

// A string too long to be an address is refused without decoding it.
func TestVerifyAddress_LongInputIsNotDecoded(t *testing.T) {
	long := strings.Repeat("z", 3_000_000)
	start := time.Now()
	for _, mainnet := range []bool{true, false} {
		for _, prefix := range []string{dids.BtcDIDPrefix, dids.BtcTestnetDIDPrefix, dids.EthDIDPrefix, "hive:", "contract:vsc1", "system"} {
			if got := dids.VerifyAddress(prefix+long, mainnet); got != "unknown" {
				t.Fatalf("%s (mainnet %v): %s", prefix, mainnet, got)
			}
		}
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("it took %v", d)
	}
}

func TestVerifyAddress_HiveLengths(t *testing.T) {
	for name, want := range map[string]string{"ab": "unknown", "abc": "user:hive", strings.Repeat("a", 16): "user:hive",
		strings.Repeat("a", 17): "unknown", "a.bc": "unknown", "ab.cd": "user:hive", "-ab": "unknown", "Abc": "unknown"} {
		if got := dids.VerifyAddress("hive:"+name, true); got != want {
			t.Fatalf("hive:%s: %s, want %s", name, got, want)
		}
	}
}
