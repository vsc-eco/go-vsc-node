package dids

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"math/big"
	"strings"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	blocks "github.com/ipfs/go-block-format"
)

// btcDIDHalfOrderN is N/2 of the secp256k1 group order. A compact-signature S
// value above it is the non-canonical (high-S) form. HG-H5: RecoverCompact
// recovers the same pubkey from both S and N-S (with the recovery id flipped),
// so without a low-S guard a single message has two distinct valid signature
// strings — signature malleability that defeats any sig-string-based dedup.
var btcDIDHalfOrderN = new(big.Int).Rsh(btcec.S256().Params().N, 1)

// ===== constants =====

// did:pkh:bip122 method for Bitcoin mainnet
// CAIP-2 chain ID: first 32 hex chars of genesis block hash
const BtcDIDPrefix = "did:pkh:bip122:000000000019d6689c085ae165831e93:"

// did:pkh:bip122 method for Bitcoin testnet3
// CAIP-2 chain ID: first 32 hex chars of testnet3 genesis block hash
const BtcTestnetDIDPrefix = "did:pkh:bip122:000000000933ea01ad0ee984209779ba:"

// ===== interface assertions =====

var _ DID = BtcDID("")

// ===== BtcDID =====

type BtcDID string

// maxBtcAddressLen is more than any address the two parsers below accept (a
// bech32 string is at most 90 characters, a base58 address 35). A longer one is
// refused before it is decoded.
const maxBtcAddressLen = 90

func ParseBtcDID(did string) (BtcDID, error) {
	addr, hasPrefix := strings.CutPrefix(did, BtcDIDPrefix)
	if !hasPrefix {
		return "", fmt.Errorf("does not have btc prefix")
	}

	if strings.HasPrefix(addr, "bc1p") {
		return "", fmt.Errorf("taproot (P2TR) addresses not supported, Phase 2")
	}

	if len(addr) > maxBtcAddressLen {
		return "", fmt.Errorf("invalid Bitcoin address: too long")
	}

	decoded, err := btcutil.DecodeAddress(addr, &chaincfg.MainNetParams)
	if err != nil {
		return "", fmt.Errorf("invalid Bitcoin address: %w", err)
	}

	switch decoded.(type) {
	case *btcutil.AddressPubKeyHash, *btcutil.AddressScriptHash, *btcutil.AddressWitnessPubKeyHash:
		// supported
	default:
		return "", fmt.Errorf("unsupported Bitcoin address type: %T", decoded)
	}

	return BtcDID(did), nil
}

func NewBtcDID(btcAddr string) BtcDID {
	return BtcDID(BtcDIDPrefix + btcAddr)
}

func ParseBtcTestnetDID(did string) (BtcDID, error) {
	addr, hasPrefix := strings.CutPrefix(did, BtcTestnetDIDPrefix)
	if !hasPrefix {
		return "", fmt.Errorf("does not have btc testnet prefix")
	}

	if len(addr) > maxBtcAddressLen {
		return "", fmt.Errorf("invalid Bitcoin testnet address: too long")
	}

	decoded, err := btcutil.DecodeAddress(addr, &chaincfg.TestNet3Params)
	if err != nil {
		return "", fmt.Errorf("invalid Bitcoin testnet address: %w", err)
	}

	switch decoded.(type) {
	case *btcutil.AddressPubKeyHash, *btcutil.AddressScriptHash, *btcutil.AddressWitnessPubKeyHash:
		// supported
	default:
		return "", fmt.Errorf("unsupported Bitcoin testnet address type: %T", decoded)
	}

	return BtcDID(did), nil
}

// ===== implementing the DID interface =====

func (d BtcDID) String() string {
	return string(d)
}

func (d BtcDID) Identifier() string {
	return string(d)[len(BtcDIDPrefix):]
}

func (d BtcDID) Verify(data blocks.Block, sig string) (bool, error) {
	addr := d.Identifier()

	addrType, err := classifyBtcAddress(addr)
	if err != nil {
		return false, fmt.Errorf("unsupported address: %w", err)
	}

	// decode base64 signature
	sigBytes, err := base64.StdEncoding.DecodeString(sig)
	if err != nil {
		return false, fmt.Errorf("failed to decode signature: %w", err)
	}

	// BIP-137 compact signature (65 bytes)
	if len(sigBytes) == 65 {
		return verifyBIP137(addr, addrType, data, sigBytes)
	}

	// BIP-322 "simple" signature (variable length, typically ~107 bytes for P2WPKH)
	if addrType == "p2wpkh" {
		return verifyBIP322Simple(addr, data, sigBytes)
	}

	return false, fmt.Errorf("invalid signature length %d for address type %s: expected 65 (BIP-137)", len(sigBytes), addrType)
}

// ===== BIP-137 verification =====

func verifyBIP137(addr string, addrType string, data blocks.Block, sigBytes []byte) (bool, error) {
	hash := BitcoinMessageHash(data.Cid().String())

	// HG-H5: reject non-canonical (high-S) signatures before recovery. A
	// 65-byte compact signature is [header(1) | R(32) | S(32)]; RecoverCompact
	// accepts both S and N-S, so enforce the low-S canonical form (0 < S <= N/2)
	// to make a signature string unique per (key, message).
	if len(sigBytes) == 65 {
		s := new(big.Int).SetBytes(sigBytes[33:65])
		if s.Sign() <= 0 || s.Cmp(btcDIDHalfOrderN) > 0 {
			return false, fmt.Errorf("non-canonical signature: high-S form not allowed")
		}
	}

	// recover public key — RecoverCompact handles the header byte internally
	pubKey, _, err := ecdsa.RecoverCompact(sigBytes, hash)
	if err != nil {
		return false, fmt.Errorf("failed to recover public key: %w", err)
	}

	// derive address from recovered key based on the DID's address type
	switch addrType {
	case "p2pkh":
		// try compressed key first
		compHash := btcutil.Hash160(pubKey.SerializeCompressed())
		compAddr, err := btcutil.NewAddressPubKeyHash(compHash, &chaincfg.MainNetParams)
		if err != nil {
			return false, err
		}
		if compAddr.String() == addr {
			return true, nil
		}
		// try uncompressed key (legacy P2PKH supports both)
		uncompHash := btcutil.Hash160(pubKey.SerializeUncompressed())
		uncompAddr, err := btcutil.NewAddressPubKeyHash(uncompHash, &chaincfg.MainNetParams)
		if err != nil {
			return false, err
		}
		return uncompAddr.String() == addr, nil

	case "p2sh":
		// P2SH-P2WPKH requires compressed key
		pubKeyHash := btcutil.Hash160(pubKey.SerializeCompressed())
		redeemScript := append([]byte{0x00, 0x14}, pubKeyHash...)
		derived, err := btcutil.NewAddressScriptHash(redeemScript, &chaincfg.MainNetParams)
		if err != nil {
			return false, err
		}
		return derived.String() == addr, nil

	case "p2wpkh":
		// native segwit requires compressed key
		pubKeyHash := btcutil.Hash160(pubKey.SerializeCompressed())
		derived, err := btcutil.NewAddressWitnessPubKeyHash(pubKeyHash, &chaincfg.MainNetParams)
		if err != nil {
			return false, err
		}
		return derived.String() == addr, nil
	}

	return false, fmt.Errorf("unknown address type")
}

// ===== BIP-322 "simple" verification =====

// verifyBIP322Simple verifies a BIP-322 "simple" signature for P2WPKH addresses.
// BIP-322 signs a virtual transaction sighash (BIP-143), NOT the Bitcoin message hash.
// Leather wallet returns BIP-322 for all SegWit (bc1q) addresses.
func verifyBIP322Simple(addr string, data blocks.Block, sigBytes []byte) (bool, error) {
	// 1. Parse witness stack: [num_items, sig_len, sig_bytes, pubkey_len, pubkey_bytes]
	items, err := parseCompactWitnessStack(sigBytes)
	if err != nil {
		return false, fmt.Errorf("BIP-322: %w", err)
	}
	if len(items) != 2 {
		return false, fmt.Errorf("BIP-322: expected 2 witness items, got %d", len(items))
	}

	sigWithSighash := items[0]
	pubkeyBytes := items[1]

	// 2. Parse and validate compressed public key
	if len(pubkeyBytes) != 33 {
		return false, fmt.Errorf("BIP-322: expected 33-byte compressed pubkey, got %d", len(pubkeyBytes))
	}
	pubkey, err := btcec.ParsePubKey(pubkeyBytes)
	if err != nil {
		return false, fmt.Errorf("BIP-322: invalid public key: %w", err)
	}

	// 3. Verify public key matches the P2WPKH address
	pubkeyHash := btcutil.Hash160(pubkey.SerializeCompressed())
	derivedAddr, err := btcutil.NewAddressWitnessPubKeyHash(pubkeyHash, &chaincfg.MainNetParams)
	if err != nil {
		return false, fmt.Errorf("BIP-322: failed to derive address: %w", err)
	}
	if derivedAddr.String() != addr {
		return false, nil // pubkey doesn't match address
	}

	// 4. Compute BIP-322 tagged message hash
	msgHash := bip322TaggedHash([]byte(data.Cid().String()))

	// 5. Build scriptPubKey for the P2WPKH address
	decoded, err := btcutil.DecodeAddress(addr, &chaincfg.MainNetParams)
	if err != nil {
		return false, fmt.Errorf("BIP-322: failed to decode address: %w", err)
	}
	scriptPubKey, err := txscript.PayToAddrScript(decoded)
	if err != nil {
		return false, fmt.Errorf("BIP-322: failed to build scriptPubKey: %w", err)
	}

	// 6. Build the "to_spend" virtual transaction (BIP-322 spec)
	toSpend := wire.NewMsgTx(0)
	scriptSig := make([]byte, 0, 34)
	scriptSig = append(scriptSig, txscript.OP_0)
	scriptSig = append(scriptSig, txscript.OP_DATA_32)
	scriptSig = append(scriptSig, msgHash...)
	nullHash := chainhash.Hash{}
	txIn := wire.NewTxIn(wire.NewOutPoint(&nullHash, 0xFFFFFFFF), scriptSig, nil)
	txIn.Sequence = 0
	toSpend.AddTxIn(txIn)
	toSpend.AddTxOut(wire.NewTxOut(0, scriptPubKey))

	// 7. Build the "to_sign" virtual transaction
	toSpendHash := toSpend.TxHash()
	toSign := wire.NewMsgTx(0)
	toSignIn := wire.NewTxIn(wire.NewOutPoint(&toSpendHash, 0), nil, nil)
	toSignIn.Sequence = 0
	toSign.AddTxIn(toSignIn)
	toSign.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN}))

	// 8. Compute BIP-143 segwit sighash
	// For P2WPKH, the scriptCode is the equivalent P2PKH script
	scriptCode, err := txscript.NewScriptBuilder().
		AddOp(txscript.OP_DUP).
		AddOp(txscript.OP_HASH160).
		AddData(pubkeyHash).
		AddOp(txscript.OP_EQUALVERIFY).
		AddOp(txscript.OP_CHECKSIG).
		Script()
	if err != nil {
		return false, fmt.Errorf("BIP-322: failed to build scriptCode: %w", err)
	}

	// Determine sighash type from the trailing byte after the DER signature
	sighashType := txscript.SigHashAll
	if len(sigWithSighash) > 2 && sigWithSighash[0] == 0x30 {
		derLen := int(sigWithSighash[1]) + 2
		if len(sigWithSighash) > derLen {
			sighashType = txscript.SigHashType(sigWithSighash[derLen])
		}
	}

	prevOutputFetcher := txscript.NewCannedPrevOutputFetcher(scriptPubKey, 0)
	sigHashes := txscript.NewTxSigHashes(toSign, prevOutputFetcher)
	sighashBytes, err := txscript.CalcWitnessSigHash(scriptCode, sigHashes, sighashType, toSign, 0, 0)
	if err != nil {
		return false, fmt.Errorf("BIP-322: failed to compute sighash: %w", err)
	}

	// 9. Parse DER signature (strip sighash type byte) and verify
	derSig := stripSighashType(sigWithSighash)
	parsedSig, err := ecdsa.ParseDERSignature(derSig)
	if err != nil {
		return false, fmt.Errorf("BIP-322: failed to parse DER signature: %w", err)
	}

	return parsedSig.Verify(sighashBytes, pubkey), nil
}

// bip322TaggedHash computes the BIP-322 tagged message hash.
// SHA256(SHA256("BIP0322-signed-message") || SHA256("BIP0322-signed-message") || message)
func bip322TaggedHash(message []byte) []byte {
	tag := sha256.Sum256([]byte("BIP0322-signed-message"))
	h := sha256.New()
	h.Write(tag[:])
	h.Write(tag[:])
	h.Write(message)
	result := h.Sum(nil)
	return result
}

// parseCompactWitnessStack parses a serialized witness stack.
// Format: varint(num_items) [varint(item_len) item_bytes]...
func parseCompactWitnessStack(data []byte) ([][]byte, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("empty witness data")
	}
	offset := 0
	numItems64, offset, err := readVarInt(data, offset)
	if err != nil {
		return nil, fmt.Errorf("witness item count: %w", err)
	}
	// Each witness item consumes >=1 byte on the wire (its length prefix), so a
	// legitimate numItems can never exceed the remaining buffer length. This
	// bound also prevents a hostile varint (e.g. 0xFF...) from triggering an
	// oversized make([][]byte, 0, numItems) — either a panic from a negative
	// int cast on 64-bit platforms, or a multi-GB allocation.
	if numItems64 > uint64(len(data)-offset) {
		return nil, fmt.Errorf("witness item count %d exceeds remaining data length %d", numItems64, len(data)-offset)
	}
	numItems := int(numItems64)

	items := make([][]byte, 0, numItems)
	for i := 0; i < numItems; i++ {
		itemLen64, newOffset, err := readVarInt(data, offset)
		if err != nil {
			return nil, fmt.Errorf("witness item %d length: %w", i, err)
		}
		offset = newOffset
		itemLen := int(itemLen64)
		if itemLen < 0 || offset+itemLen > len(data) {
			return nil, fmt.Errorf("witness item %d length %d exceeds data bounds", i, itemLen)
		}
		items = append(items, data[offset:offset+itemLen])
		offset += itemLen
	}
	return items, nil
}

// readVarInt reads a Bitcoin compact-size (varint) unsigned integer from data
// starting at offset. It returns the decoded value, the new offset positioned
// just past the varint, and an error if the buffer is truncated.
//
//	0x00..0xFC : value is the single byte
//	0xFD       : value is the next 2 bytes, little-endian
//	0xFE       : value is the next 4 bytes, little-endian
//	0xFF       : value is the next 8 bytes, little-endian
func readVarInt(data []byte, offset int) (uint64, int, error) {
	if offset < 0 || offset >= len(data) {
		return 0, offset, fmt.Errorf("unexpected end of data reading varint prefix")
	}
	prefix := data[offset]
	offset++
	switch prefix {
	case 0xFD:
		if offset+2 > len(data) {
			return 0, offset, fmt.Errorf("unexpected end of data reading 2-byte varint")
		}
		v := uint64(data[offset]) | uint64(data[offset+1])<<8
		return v, offset + 2, nil
	case 0xFE:
		if offset+4 > len(data) {
			return 0, offset, fmt.Errorf("unexpected end of data reading 4-byte varint")
		}
		v := uint64(data[offset]) | uint64(data[offset+1])<<8 |
			uint64(data[offset+2])<<16 | uint64(data[offset+3])<<24
		return v, offset + 4, nil
	case 0xFF:
		if offset+8 > len(data) {
			return 0, offset, fmt.Errorf("unexpected end of data reading 8-byte varint")
		}
		v := uint64(data[offset]) | uint64(data[offset+1])<<8 |
			uint64(data[offset+2])<<16 | uint64(data[offset+3])<<24 |
			uint64(data[offset+4])<<32 | uint64(data[offset+5])<<40 |
			uint64(data[offset+6])<<48 | uint64(data[offset+7])<<56
		return v, offset + 8, nil
	default:
		return uint64(prefix), offset, nil
	}
}

// stripSighashType removes the trailing sighash type byte from a DER+sighash signature.
func stripSighashType(sigWithSighash []byte) []byte {
	if len(sigWithSighash) < 3 || sigWithSighash[0] != 0x30 {
		return sigWithSighash
	}
	derLen := int(sigWithSighash[1]) + 2
	if len(sigWithSighash) > derLen {
		return sigWithSighash[:derLen]
	}
	return sigWithSighash
}

// ===== helpers =====

// BitcoinMessageHash computes the double-SHA256 hash of a Bitcoin Signed Message.
// Format: \x18"Bitcoin Signed Message:\n" + varint(len(msg)) + msg
func BitcoinMessageHash(msg string) []byte {
	prefix := []byte("\x18Bitcoin Signed Message:\n")
	vi := writeVarInt(len(msg))
	buf := make([]byte, 0, len(prefix)+len(vi)+len(msg))
	buf = append(buf, prefix...)
	buf = append(buf, vi...)
	buf = append(buf, []byte(msg)...)
	first := sha256.Sum256(buf)
	second := sha256.Sum256(first[:])
	return second[:]
}

func writeVarInt(n int) []byte {
	if n < 0xFD {
		return []byte{byte(n)}
	}
	if n <= 0xFFFF {
		return []byte{0xFD, byte(n), byte(n >> 8)}
	}
	if n <= 0xFFFFFFFF {
		return []byte{0xFE, byte(n), byte(n >> 8), byte(n >> 16), byte(n >> 24)}
	}
	return []byte{0xFF, byte(n), byte(n >> 8), byte(n >> 16), byte(n >> 24),
		byte(n >> 32), byte(n >> 40), byte(n >> 48), byte(n >> 56)}
}

func classifyBtcAddress(addr string) (string, error) {
	decoded, err := btcutil.DecodeAddress(addr, &chaincfg.MainNetParams)
	if err != nil {
		return "", err
	}
	switch decoded.(type) {
	case *btcutil.AddressPubKeyHash:
		return "p2pkh", nil
	case *btcutil.AddressScriptHash:
		return "p2sh", nil
	case *btcutil.AddressWitnessPubKeyHash:
		return "p2wpkh", nil
	default:
		return "", fmt.Errorf("unsupported Bitcoin address type: %T", decoded)
	}
}
