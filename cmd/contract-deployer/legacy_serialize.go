package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/vsc-eco/hivego"
)

// Legacy ("pre-HF26") transaction serialization.
//
// hived derives the signing digest from its own binary form of the
// transaction, and the asset field in that form is
//
//	int64 amount | uint8 precision | [7]byte symbol, NUL-padded
//
// with the symbol spelled as the PRE-RENAME Steem name: HBD is written "SBD"
// and HIVE is written "STEEM". hivego's SerializeTx instead writes a 4-byte NAI
// and no precision byte, so any transaction carrying an asset gets a digest
// hived does not recognise. hived reports that as
//
//	Missing Active Authority <account> / Transaction failed to validate using
//	both new (hf26) and legacy serialization
//
// which is indistinguishable from a wrong key or an insufficient authority — so
// the failure sends you auditing permissions instead of bytes. Every paid
// contract deploy/update carries the fee transfer, so this is not an edge case:
// it is the normal path. We therefore serialize here rather than in hivego, and
// verifyAgainstNode() checks our bytes against the node's own before anything
// is signed.
//
// Only the operations this tool emits are supported; an unknown operation is a
// hard error, never a silent skip.

// legacySymbol maps an asset symbol to the name hived puts on the wire.
func legacySymbol(symbol string) (string, int, error) {
	switch symbol {
	case "HBD":
		return "SBD", 3, nil
	case "HIVE":
		return "STEEM", 3, nil
	case "VESTS":
		return "VESTS", 6, nil
	// Testnet assets are their own legacy names — which is exactly why a
	// testnet-green proof of an asset-carrying op says nothing about mainnet.
	case "TBD":
		return "TBD", 3, nil
	case "TESTS":
		return "TESTS", 3, nil
	default:
		return "", 0, fmt.Errorf("unsupported asset symbol %q", symbol)
	}
}

func appendVarint(b *bytes.Buffer, n uint64) {
	var tmp [binary.MaxVarintLen64]byte
	b.Write(tmp[:binary.PutUvarint(tmp[:], n)])
}

func appendLegacyString(b *bytes.Buffer, s string) {
	appendVarint(b, uint64(len(s)))
	b.WriteString(s)
}

// appendLegacyAsset writes an amount string such as "10.000 HBD".
func appendLegacyAsset(b *bytes.Buffer, asset string) error {
	parts := strings.Fields(asset)
	if len(parts) != 2 {
		return fmt.Errorf("invalid asset %q, want \"<amount> <SYMBOL>\"", asset)
	}
	wire, precision, err := legacySymbol(parts[1])
	if err != nil {
		return err
	}

	// Parse as a fixed-point integer; floats would round the last digit.
	numParts := strings.Split(parts[0], ".")
	if len(numParts) > 2 {
		return fmt.Errorf("invalid amount %q", parts[0])
	}
	frac := ""
	if len(numParts) == 2 {
		frac = numParts[1]
	}
	if len(frac) > precision {
		return fmt.Errorf(
			"amount %q has more than %d decimal places, which would silently truncate",
			parts[0],
			precision,
		)
	}
	frac += strings.Repeat("0", precision-len(frac))
	whole := numParts[0]
	neg := strings.HasPrefix(whole, "-")
	if neg {
		whole = whole[1:]
	}
	if whole == "" {
		whole = "0"
	}
	amount, err := strconv.ParseInt(whole+frac, 10, 64)
	if err != nil {
		return fmt.Errorf("parse amount %q: %w", parts[0], err)
	}
	if neg {
		amount = -amount
	}

	if err := binary.Write(b, binary.LittleEndian, amount); err != nil {
		return err
	}
	b.WriteByte(byte(precision))
	var symbolField [7]byte
	copy(symbolField[:], wire)
	b.Write(symbolField[:])
	return nil
}

// hiveOpIds are the consensus operation ids. Only what this tool emits.
var hiveOpIds = map[string]uint64{
	"transfer":    2,
	"custom_json": 18,
}

func appendLegacyOp(b *bytes.Buffer, op hivego.HiveOperation) error {
	id, ok := hiveOpIds[op.OpName()]
	if !ok {
		return fmt.Errorf("operation %q has no legacy serializer here", op.OpName())
	}
	appendVarint(b, id)

	switch o := op.(type) {
	case hivego.CustomJsonOperation:
		appendVarint(b, uint64(len(o.RequiredAuths)))
		for _, a := range o.RequiredAuths {
			appendLegacyString(b, a)
		}
		appendVarint(b, uint64(len(o.RequiredPostingAuths)))
		for _, a := range o.RequiredPostingAuths {
			appendLegacyString(b, a)
		}
		appendLegacyString(b, o.Id)
		appendLegacyString(b, o.Json)
	case hivego.TransferOperation:
		appendLegacyString(b, o.From)
		appendLegacyString(b, o.To)
		if err := appendLegacyAsset(b, o.Amount); err != nil {
			return fmt.Errorf("transfer amount: %w", err)
		}
		appendLegacyString(b, o.Memo)
	default:
		return fmt.Errorf("operation %q has no legacy serializer here", op.OpName())
	}
	return nil
}

// serializeTxLegacy returns the bytes hived signs over: the transaction without
// its signatures.
func serializeTxLegacy(tx hivego.HiveTransaction) ([]byte, error) {
	var b bytes.Buffer
	if err := binary.Write(&b, binary.LittleEndian, tx.RefBlockNum); err != nil {
		return nil, err
	}
	if err := binary.Write(&b, binary.LittleEndian, tx.RefBlockPrefix); err != nil {
		return nil, err
	}
	exp, err := time.Parse("2006-01-02T15:04:05", tx.Expiration)
	if err != nil {
		return nil, fmt.Errorf("parse expiration %q: %w", tx.Expiration, err)
	}
	if err := binary.Write(&b, binary.LittleEndian, uint32(exp.UTC().Unix())); err != nil {
		return nil, err
	}

	appendVarint(&b, uint64(len(tx.Operations)))
	for i, op := range tx.Operations {
		if err := appendLegacyOp(&b, op); err != nil {
			return nil, fmt.Errorf("operation %d: %w", i, err)
		}
	}
	appendVarint(&b, 0) // extensions
	return b.Bytes(), nil
}

// legacySigDigest is sha256(chainId || serializedTx) — what a signer must sign.
func legacySigDigest(tx hivego.HiveTransaction, chainId string) ([]byte, []byte, error) {
	body, err := serializeTxLegacy(tx)
	if err != nil {
		return nil, nil, err
	}
	cid, err := hexDecodeStrict(chainId)
	if err != nil {
		return nil, nil, fmt.Errorf("decode chain id %q: %w", chainId, err)
	}
	h := sha256.New()
	h.Write(cid)
	h.Write(body)
	return h.Sum(nil), body, nil
}

// legacyTxId is the transaction id hived reports: the first 20 bytes of
// sha256 over the same bytes, hex-encoded.
func legacyTxId(tx hivego.HiveTransaction) (string, error) {
	body, err := serializeTxLegacy(tx)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	return fmt.Sprintf("%x", sum[:20]), nil
}

// hexDecodeStrict rejects a chain id that is not valid hex, rather than
// silently hashing over fewer bytes (hivego's HashTxForSig discards the error).
func hexDecodeStrict(s string) ([]byte, error) {
	if len(s)%2 != 0 {
		return nil, fmt.Errorf("odd length (%d)", len(s))
	}
	out := make([]byte, len(s)/2)
	for i := 0; i < len(out); i++ {
		var v uint64
		var err error
		v, err = strconv.ParseUint(s[i*2:i*2+2], 16, 8)
		if err != nil {
			return nil, err
		}
		out[i] = byte(v)
	}
	return out, nil
}
