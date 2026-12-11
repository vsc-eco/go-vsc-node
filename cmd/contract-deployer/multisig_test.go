package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"testing"

	"github.com/vsc-eco/hivego"
)

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

// base58Encode is the plain (non-check) Bitcoin/Graphene alphabet encoding.
// Written out here so the test needs no new module dependency; hivego's own
// GphBase58Encode drops the version byte and so does not round-trip through
// its decoder.
func base58Encode(in []byte) string {
	n := new(big.Int).SetBytes(in)
	radix := big.NewInt(58)
	mod := new(big.Int)
	out := make([]byte, 0, len(in)*2)
	for n.Sign() > 0 {
		n.DivMod(n, radix, mod)
		out = append(out, base58Alphabet[mod.Int64()])
	}
	for _, b := range in {
		if b != 0 {
			break
		}
		out = append(out, base58Alphabet[0])
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return string(out)
}

// testWif turns a deterministic 32-byte secret into a Hive WIF, so the multisig
// tests can sign with two distinct keys without a key ever being checked into
// the repository.
func testWif(t *testing.T, seed byte) string {
	t.Helper()
	payload := make([]byte, 0, 33)
	payload = append(payload, 0x80)
	for i := 0; i < 32; i++ {
		payload = append(payload, seed)
	}
	first := sha256.Sum256(payload)
	second := sha256.Sum256(first[:])
	return base58Encode(append(payload, second[:4]...))
}

func TestDedupeSignatures(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"empty", nil, []string{}},
		{"order preserved", []string{"bb", "aa"}, []string{"bb", "aa"}},
		{"duplicate dropped", []string{"aa", "bb", "aa"}, []string{"aa", "bb"}},
		{"blank dropped", []string{"", "aa", "   "}, []string{"aa"}},
		{"whitespace trimmed", []string{" aa\n", "aa"}, []string{"aa"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := dedupeSignatures(tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// TestDigestIgnoresSignatures is the property that makes an N-of-M flow work at
// all: signatures already attached must not change the digest the next signer
// has to sign. If serialization ever folded them in, only the first signature
// would ever be valid.
func TestDigestIgnoresSignatures(t *testing.T) {
	chainId := "beeab0de00000000000000000000000000000000000000000000000000000000"
	ops := []hivego.HiveOperation{
		hivego.CustomJsonOperation{
			RequiredAuths:        []string{"vsc.dao"},
			RequiredPostingAuths: []string{},
			Id:                   "vsc.update_contract",
			Json:                 `{"net_id":"vsc-mainnet","id":"vsc1Bd","name":"marketplace"}`,
		},
	}
	tx := hivego.HiveTransaction{
		RefBlockNum:    4242,
		RefBlockPrefix: 0xfeedface,
		Expiration:     "2026-12-11T12:00:00",
		Operations:     ops,
	}

	serialized, err := hivego.SerializeTx(tx)
	if err != nil {
		t.Fatalf("serialize bare: %v", err)
	}
	bareB, err := hivego.HashTxForSig(serialized, chainId)
	if err != nil {
		t.Fatalf("digest bare: %v", err)
	}
	bare := hex.EncodeToString(bareB)

	tx.AddSig("aa")
	tx.AddSig("bb")
	if len(tx.Signatures) != 2 {
		t.Fatalf("AddSig did not accumulate: %v", tx.Signatures)
	}
	serialized, err = hivego.SerializeTx(tx)
	if err != nil {
		t.Fatalf("serialize signed: %v", err)
	}
	signedB, err := hivego.HashTxForSig(serialized, chainId)
	if err != nil {
		t.Fatalf("digest signed: %v", err)
	}
	if got := hex.EncodeToString(signedB); got != bare {
		t.Fatalf("digest changed once signatures were attached:\n bare:   %s\n signed: %s", bare, got)
	}
}

// TestTwoSignersOneBundle walks the real co-signing path: two members sign the
// same prepared bundle in turn, each appending to its "signatures" array, and
// the broadcaster's collection step ends up with both — distinct, in order,
// over the digest the bundle declares.
func TestTwoSignersOneBundle(t *testing.T) {
	chainId := "beeab0de00000000000000000000000000000000000000000000000000000000"
	ops := []hivego.HiveOperation{
		hivego.CustomJsonOperation{
			RequiredAuths:        []string{"vsc.dao"},
			RequiredPostingAuths: []string{},
			Id:                   "vsc.update_contract",
			Json:                 `{"net_id":"vsc-mainnet","id":"vsc1Bd"}`,
		},
	}
	wire, err := opsToWire(ops)
	if err != nil {
		t.Fatalf("opsToWire: %v", err)
	}
	tx := hivego.HiveTransaction{
		RefBlockNum:    7,
		RefBlockPrefix: 9,
		Expiration:     "2026-12-11T12:00:00",
		Operations:     ops,
	}
	serialized, err := hivego.SerializeTx(tx)
	if err != nil {
		t.Fatalf("serialize: %v", err)
	}
	digest, err := hivego.HashTxForSig(serialized, chainId)
	if err != nil {
		t.Fatalf("digest: %v", err)
	}

	bundle := signingBundle{
		ChainId:       chainId,
		Account:       "vsc.dao",
		SigningDigest: hex.EncodeToString(digest),
		Transaction: unsignedTx{
			RefBlockNum:    tx.RefBlockNum,
			RefBlockPrefix: tx.RefBlockPrefix,
			Expiration:     tx.Expiration,
			Operations:     wire,
			Extensions:     []string{},
			Signatures:     []string{},
		},
	}

	// Each signer reads the bundle from disk, re-derives the digest from the
	// bundle's own operations, signs that, and appends.
	for _, seed := range []byte{0x11, 0x22} {
		encoded, err := json.Marshal(bundle)
		if err != nil {
			t.Fatalf("marshal bundle: %v", err)
		}
		var read signingBundle
		if err := json.Unmarshal(encoded, &read); err != nil {
			t.Fatalf("unmarshal bundle: %v", err)
		}
		reOps, err := wireToOps(read.Transaction.Operations)
		if err != nil {
			t.Fatalf("wireToOps: %v", err)
		}
		reSerialized, err := hivego.SerializeTx(hivego.HiveTransaction{
			RefBlockNum:    read.Transaction.RefBlockNum,
			RefBlockPrefix: read.Transaction.RefBlockPrefix,
			Expiration:     read.Transaction.Expiration,
			Operations:     reOps,
		})
		if err != nil {
			t.Fatalf("serialize reconstructed: %v", err)
		}
		reDigest, err := hivego.HashTxForSig(reSerialized, read.ChainId)
		if err != nil {
			t.Fatalf("digest reconstructed: %v", err)
		}
		if hex.EncodeToString(reDigest) != read.SigningDigest {
			t.Fatalf("digest drift for signer %#x", seed)
		}

		wif := testWif(t, seed)
		sigBytes, err := hivego.SignDigest(reDigest, &wif)
		if err != nil {
			t.Fatalf("sign with %#x: %v", seed, err)
		}
		read.Transaction.Signatures = dedupeSignatures(
			append(read.Transaction.Signatures, hex.EncodeToString(sigBytes)),
		)
		bundle = read
	}

	if len(bundle.Transaction.Signatures) != 2 {
		t.Fatalf("expected 2 signatures in the bundle, got %d", len(bundle.Transaction.Signatures))
	}
	if bundle.Transaction.Signatures[0] == bundle.Transaction.Signatures[1] {
		t.Fatal("two different keys produced the same signature")
	}

	// The broadcaster's collection step: bundle first, then -signature, deduped.
	sigs := dedupeSignatures(append(
		append([]string{}, bundle.Transaction.Signatures...),
		// re-passing a signature already in the bundle must not attach it twice
		bundle.Transaction.Signatures[0],
		"cc",
	))
	if len(sigs) != 3 || sigs[2] != "cc" {
		t.Fatalf("collection step wrong: %v", sigs)
	}
}

func TestStringListSet(t *testing.T) {
	var s stringList
	if err := s.Set("aa"); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(" bb , cc "); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(""); err != nil {
		t.Fatal(err)
	}
	want := []string{"aa", "bb", "cc"}
	if len(s) != len(want) {
		t.Fatalf("got %v, want %v", s, want)
	}
	for i := range want {
		if s[i] != want[i] {
			t.Fatalf("got %v, want %v", s, want)
		}
	}
	if s.String() != "aa,bb,cc" {
		t.Fatalf("String() = %q", s.String())
	}
}
