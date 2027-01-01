package dids

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"vsc-node/lib/lru"
	"vsc-node/lib/vsclog"

	blocks "github.com/ipfs/go-block-format"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multibase"

	bls "github.com/protolambda/bls12-381-util"
)

var log = vsclog.Module("dids")

// pubkeyCache memoizes DID → deserialized BLS pubkey so repeated verifications
// (every produce_block / election result / PoP over the same committee keyset)
// skip the base58 decode + G1 point decompression (~50µs+ each). Pure
// performance cache: Identifier() returns a copy of the cached key, so callers
// can never observe or corrupt shared state, and malformed DIDs are never
// stored (they keep the nil-return decode path). Capacity covers many epochs of
// committee churn; an eviction only costs one re-deserialization.
var pubkeyCache = lru.New[BlsDID, *BlsPubKey](4096)

// ===== constants =====

const BlsDIDPrefix = "did:key:"

// ===== type aliases for clarity =====

type BlsPubKey = bls.Pubkey
type BlsSig = bls.Signature
type blsAggSig = bls.Signature

// included for completeness, though it's obvious from the name
// that this is the private (secret) key
type BlsPrivKey = bls.SecretKey

// ===== interface assertions =====

var _ DID = BlsDID("")
var _ Provider[cid.Cid] = &blsProvider{}

// ===== BlsDID =====

type BlsDID string

func NewBlsDID(pubKey *BlsPubKey) (BlsDID, error) {
	if pubKey == nil {
		return "", fmt.Errorf("failed to generate pub key from priv key")
	}

	// compress
	pubKeyBytes := pubKey.Serialize()

	// prepend indicator bytes & bytes of compressed key
	data := append([]byte{0xea, 0x01}, pubKeyBytes[:]...)

	// encode to base58, as is standard
	base58Encoded, err := multibase.Encode(multibase.Base58BTC, data)
	if err != nil {
		return "", err
	}

	return BlsDID(BlsDIDPrefix + string(base58Encoded)), nil
}

// ParseBlsDID takes in the election member key
func ParseBlsDID(did string) (BlsDID, error) {
	if !strings.HasPrefix(did, BlsDIDPrefix) {
		return "", fmt.Errorf("invalid BLS DID: %s", did)
	}

	// remove the prefix
	encoded := did[len(BlsDIDPrefix):]
	encoding, data, err := multibase.Decode(encoded)
	if err != nil {
		return "", err
	}

	// ensure the encoding is base58
	if encoding != multibase.Base58BTC {
		return "", fmt.Errorf("invalid encoding for BLS DID: %c", encoding)
	}

	// ensure the data has the right prefix bytes
	if len(data) < 2 || data[0] != 0xea || data[1] != 0x01 {
		return "", fmt.Errorf("invalid BLS DID data: %s", hex.EncodeToString(data))
	}

	// ensure pub key is valid
	pubKeyBytes := data[2:]
	// audit GV-L4: guard the length before the (*[48]byte) cast (the sibling
	// Identifier() at bls.go:127 already does this); a <48-byte body otherwise
	// panics with an index-out-of-range slice conversion.
	if len(pubKeyBytes) != 48 {
		return "", fmt.Errorf("invalid BLS pub key length: got %d, want 48", len(pubKeyBytes))
	}
	pubKey := new(BlsPubKey)
	if err := pubKey.Deserialize((*[48]byte)(pubKeyBytes)); err != nil {
		return "", fmt.Errorf("failed to deserialize pub key: %w", err)
	}

	return BlsDID(did), nil
}

// ===== implementing the DID interface =====

// stringifies the DID
func (d BlsDID) String() string {
	return string(d)
}

// returns the key part of the DID ("did:key:z<what_is_returned>")
func (d BlsDID) Identifier() *BlsPubKey {
	// Fast path: return a copy of a previously deserialized key. Malformed
	// DIDs are never stored (only successful deserializations are cached), so
	// the nil-return decode path below is unchanged.
	if pk, ok := pubkeyCache.Get(d); ok {
		pkCopy := *pk
		return &pkCopy
	}

	// review2 MEDIUM #100: DIDs come from untrusted on-chain data (election
	// keys, tss commitments). Guard every slice/array conversion so a
	// malformed DID returns nil instead of panicking (slice bounds out of
	// range) in block/commitment processing.
	s := string(d)
	if len(s) < len(BlsDIDPrefix) {
		return nil
	}
	base58Encoded := s[len(BlsDIDPrefix):]

	// decode from base58
	_, data, err := multibase.Decode(base58Encoded)
	if err != nil {
		log.Warn("BlsDID.Identifier: multibase decode failed", "err", err)
		return nil
	}

	// remove indicator bytes
	if len(data) < 2 {
		return nil
	}
	pubKeyBytes := data[2:]
	if len(pubKeyBytes) != 48 {
		return nil
	}

	// decompress the pub key
	pubKey := new(BlsPubKey)
	if pubKey.Deserialize((*[48]byte)(pubKeyBytes)) != nil {
		return nil
	}

	pubkeyCache.Put(d, pubKey)

	// return uncompressed pub key (a copy — never hand out the cached
	// instance, so a caller cannot corrupt it)
	pkCopy := *pubKey
	return &pkCopy
}

// verifies if the sig is valid for the block (based on its CID)
func (d BlsDID) Verify(blk blocks.Block, sig string) (bool, error) {
	cid := blk.Cid()
	// get the pub key from the DID
	pubKey := d.Identifier()
	// review2 MEDIUM #101: a malformed DID makes Identifier() nil; don't
	// hand nil to bls.Verify.
	if pubKey == nil {
		return false, fmt.Errorf("invalid DID: %s", d.String())
	}

	// decode the sig from base64
	sigBytes, err := base64.StdEncoding.DecodeString(sig)
	if err != nil {
		return false, fmt.Errorf("failed to decode signature: %w", err)
	}

	if len(sigBytes) != 96 {
		return false, fmt.Errorf("invalid signature length for DID %s: got %d, want 96", d.String(), len(sigBytes))
	}
	// decompress the sig into a P2Affine-type (which is a BlsSig)
	signature := new(BlsSig)
	if signature.Deserialize((*[96]byte)(sigBytes)) == nil {
		return false, fmt.Errorf("failed to uncompress signature for DID: %s", d.String())
	}

	// verify the sig using the pub key and the CID bytes directly
	// verified := signature.Verify(true, pubKey, true, cid.Bytes(), nil)
	verified := bls.Verify(pubKey, cid.Bytes(), signature)

	// return the verification result
	if !verified {
		return false, fmt.Errorf("sig verification failed for DID: %s", d.String())
	}

	return true, nil
}

// ===== BLS proof-of-possession =====

// blsPoPDomain is the application-level domain-separation tag for BLS
// proof-of-possession messages. It is mixed into the signed bytes so a PoP can
// never be confused with any other BLS signature this node produces (block
// attestations, tss commitments, etc.). Bump the version to invalidate old PoPs.
const blsPoPDomain = "VSC-BLS-POP-v1"

// blsPoPMessage builds the exact byte string a witness signs to prove it holds
// the secret behind pubKey, bound to its Hive account. Signer and verifier MUST
// construct this identically. Binding the account prevents a PoP (or key) from
// being replayed under a different account.
func blsPoPMessage(pubKey *BlsPubKey, account string) []byte {
	pkBytes := pubKey.Serialize()
	msg := make([]byte, 0, len(blsPoPDomain)+len(pkBytes)+len(account))
	msg = append(msg, []byte(blsPoPDomain)...)
	msg = append(msg, pkBytes[:]...)
	msg = append(msg, []byte(account)...)
	return msg
}

// GenerateBlsPoP returns a base64 (raw-url) proof-of-possession for privKey,
// bound to account. An honest witness — which knows its secret key — can always
// produce this. A rogue-key attacker who registered pk = s'·G1 − Σ(pkᵢ) cannot:
// that requires signing under sk = s' − Σ(skᵢ), and the honest skᵢ are unknown.
// This is the check that closes the rogue-key aggregate-forgery hole, because at
// consensus-time verify only the aggregate signature is available — possession
// must be proven once here, at registration.
func GenerateBlsPoP(privKey *BlsPrivKey, account string) (string, error) {
	if privKey == nil {
		return "", fmt.Errorf("bls pop: nil private key")
	}
	pubKey, err := bls.SkToPk(privKey)
	if err != nil {
		return "", fmt.Errorf("bls pop: derive pubkey: %w", err)
	}
	sig := bls.Sign(privKey, blsPoPMessage(pubKey, account))
	sigBytes := sig.Serialize()
	return base64.RawURLEncoding.EncodeToString(sigBytes[:]), nil
}

// VerifyBlsPoP checks a base64 (raw-url) proof-of-possession for did, bound to
// account. It is deterministic — a pure function of the announced DID, account,
// and PoP bytes — so every node reaches the same verdict and it is safe to gate
// consensus-relevant decisions on it. (Pubkey deserialization in Identifier()
// performs the BLS subgroup check; an identity/zero key cannot produce a valid
// PoP, so both rogue-key and identity-key registrations fail here.)
func VerifyBlsPoP(did BlsDID, account string, pop string) error {
	pubKey := did.Identifier()
	if pubKey == nil {
		return fmt.Errorf("bls pop: invalid DID: %s", did.String())
	}
	if pop == "" {
		return fmt.Errorf("bls pop: missing proof-of-possession for %s", did.String())
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(pop)
	if err != nil {
		return fmt.Errorf("bls pop: decode signature: %w", err)
	}
	if len(sigBytes) != 96 {
		return fmt.Errorf("bls pop: invalid signature length: got %d, want 96", len(sigBytes))
	}
	sig := new(BlsSig)
	if sig.Deserialize((*[96]byte)(sigBytes)) != nil {
		return fmt.Errorf("bls pop: failed to decompress signature for %s", did.String())
	}
	if !bls.Verify(pubKey, blsPoPMessage(pubKey, account), sig) {
		return fmt.Errorf("bls pop: verification failed for %s", did.String())
	}
	return nil
}

// ===== KeyDIDProvider =====

type blsProvider struct {
	privKey *BlsPrivKey
}

type BlsProvider = *blsProvider

// creates a new BLS provider
func NewBlsProvider(privKey *BlsPrivKey) (BlsProvider, error) {
	if privKey == nil {
		return nil, fmt.Errorf("failed to create BLS provider: private key is nil")
	}

	return &blsProvider{privKey}, nil
}

// signs a block using the BLS priv key
func (b BlsProvider) Sign(cid cid.Cid) (string, error) {

	sigBytes, err := b.SignRaw(cid)
	if err != nil {
		return "", err
	}

	encodedSig := base64.URLEncoding.EncodeToString(sigBytes[:])

	return encodedSig, nil
}

func (b BlsProvider) Type() string {
	return "bls"
}

// signs a block using the BLS priv key
func (b BlsProvider) SignRaw(cid cid.Cid) ([96]byte, error) {

	sig := bls.Sign(b.privKey, cid.Bytes())
	// sign the CID using the BLS priv key
	// sig := new(blst.P2Affine).Sign(b.privKey, cid.Bytes(), nil)

	// compress and encode to base64; make the sig transportable
	sigBytes := sig.Serialize()

	return sigBytes, nil
}

// ===== BLS circuit generator =====

// represents an account and its associated pub key
type Member = BlsDID

// helper struct that allows you to gen a BLS circuit
type BlsCircuitGenerator struct {
	members []Member
	votes   VoteKeys
}

// create a new BLS circuit generator
func NewBlsCircuitGenerator(members []Member) *BlsCircuitGenerator {
	return &BlsCircuitGenerator{members: members}
}

// WithVoteKeys makes the circuit carry the members' secp256k1 signatures too.
func (bcg *BlsCircuitGenerator) WithVoteKeys(votes VoteKeys) *BlsCircuitGenerator {
	bcg.votes = votes
	return bcg
}

// gen a partial BLS circuit
func (bcg BlsCircuitGenerator) Generate(msg cid.Cid) (PartialBlsCircuit, error) {
	circuit, err := newBlsCircuit(&msg, bcg.CircuitMap())
	if err != nil {
		return nil, err
	}
	circuit.votes = bcg.votes

	return &partialBlsCircuit{
		circuit: circuit,
		members: bcg.members,
	}, nil
}

func (bcg *BlsCircuitGenerator) AddMember(member Member) {
	// check if member already exists by DID
	for _, m := range bcg.members {
		if m == member {
			return // already exists, keep operation idempotent, so just pretend it's ok
		}
	}

	// append new member to "must signs"
	bcg.members = append(bcg.members, member)
}

// set the members of the BLS circuit generator
func (bcg *BlsCircuitGenerator) SetMembers(members []Member) error {
	// check if dupe members exist by DID
	seen := make(map[BlsDID]struct{})
	for _, member := range members {
		if _, ok := seen[member]; ok {
			// no duplicate members allowed, else, error
			return fmt.Errorf("duplicate member: %s", member)
		}
		seen[member] = struct{}{}
	}

	// set members
	bcg.members = members
	return nil
}

// get the members of the BLS circuit generator as a list of DIDs
func (bcg BlsCircuitGenerator) CircuitMap() []BlsDID {
	var dids []BlsDID
	for _, member := range bcg.members {
		dids = append(dids, member)
	}
	return dids
}

// ===== partial BLS circuit =====

// a partial BLS circuit that can be finalized later once all members have signed
type partialBlsCircuit struct {
	circuit *BlsCircuit // the underlying full BLS circuit
	members []Member
}

type PartialBlsCircuit = *partialBlsCircuit

func (pbc *partialBlsCircuit) Signers() []BlsDID {
	pbc.circuit.mutex.Lock()
	defer pbc.circuit.mutex.Unlock()
	dids := make([]BlsDID, 0, len(pbc.circuit.sigs))
	for did := range pbc.circuit.sigs {
		dids = append(dids, did)
	}
	return dids
}

func (pbc *partialBlsCircuit) SignerCount() int {
	pbc.circuit.mutex.Lock()
	defer pbc.circuit.mutex.Unlock()
	return len(pbc.circuit.sigs)
}

// get the members of the partial BLS circuit as a list of DIDs
func (pbc *partialBlsCircuit) CircuitMap() []BlsDID {
	var dids []BlsDID
	for _, member := range pbc.members {
		dids = append(dids, member)
	}
	return dids
}

// view the message (Block)
func (pbc *partialBlsCircuit) Msg() cid.Cid {
	return *pbc.circuit.msg
}

// add a sig to the partial BLS circuit and verify it

// from @vaultec note members should be predefined in the structure before AddAndVerify. TH
func (pbc *partialBlsCircuit) AddAndVerify(member Member, sig string) (bool, error) {
	// check if member exists
	found := false
	for _, m := range pbc.members {
		if m == member {
			found = true
			break
		}
	}

	// if not found, error
	if !found {
		return false, fmt.Errorf("member not found: %s", member)
	}

	// add and verify the signature and public key
	added, err := pbc.circuit.add(member, sig)
	if err != nil {
		return false, fmt.Errorf("failed to add and verify signature: %w", err)
	}

	return added, nil
}

func (pbc *partialBlsCircuit) AddAndVerifyRaw(member BlsDID, sig []byte) (bool, error) {
	// check if member exists
	found := false
	for _, m := range pbc.members {
		if m == member {
			found = true
			break
		}
	}

	// if not found, error
	if !found {
		return false, fmt.Errorf("member not found: %s", member)
	}

	// add and verify the signature and public key
	added, err := pbc.circuit.addRaw(member, sig)
	if err != nil {
		return false, fmt.Errorf("failed to add and verify signature: %w", err)
	}

	return added, nil
}

// finalize the partial BLS circuit into a full
// BLS circuit which we can then use
func (pbc *partialBlsCircuit) Finalize() (*BlsCircuit, error) {
	// if the block (message) is nil, fail the finalization
	if pbc.circuit.msg == nil {
		return nil, fmt.Errorf("failed to finalize BLS circuit: block is nil")
	}

	// Lock, set finalized (blocks further addRaw writes), and snapshot sigs
	// so aggregateSignatures can iterate without racing with P2P handlers.
	pbc.circuit.mutex.Lock()
	pbc.circuit.finalized.Store(true)
	if len(pbc.circuit.sigs) == 0 {
		pbc.circuit.mutex.Unlock()
		return nil, fmt.Errorf("failed to finalize BLS circuit: no signatures collected")
	}
	sigsCopy := make(map[BlsDID]*BlsSig, len(pbc.circuit.sigs))
	maps.Copy(sigsCopy, pbc.circuit.sigs)
	pbc.circuit.mutex.Unlock()

	// aggregate signatures and build bit vector from the snapshot
	if err := pbc.circuit.aggregateSignaturesFrom(sigsCopy); err != nil {
		return nil, fmt.Errorf("failed to aggregate signatures: %w", err)
	}

	// returns the fully populated and verified BLS circuit
	return pbc.circuit, nil
}

// ===== full BLS circuit =====

// a full BLS circuit with all members signed
type BlsCircuit struct {
	//Core structure of what is a BLS circuit
	msg       *cid.Cid
	aggSigs   *BlsSig
	bitVector *big.Int

	//External input variable
	keyset []BlsDID
	votes  VoteKeys

	// secp256k1 signatures by seat (vote.go)
	secpSigs map[int][]byte

	//Construction variable
	mutex     sync.Mutex
	finalized atomic.Bool
	sigs      map[BlsDID]*BlsSig

	//Calculated Value
	// includedDIDs []BlsDID
}

// message (Block) getter
func (b *BlsCircuit) Msg() cid.Cid {
	return *b.msg
}

// internal method to create a new BLS circuit
func newBlsCircuit(msg *cid.Cid, keyset []BlsDID) (*BlsCircuit, error) {
	if msg == nil {
		return nil, fmt.Errorf("failed to create BLS circuit: block is nil")
	}
	return &BlsCircuit{
		msg:    msg,
		keyset: keyset,
		// pre-alloc based on size we know it must be
		sigs:     make(map[BlsDID]*BlsSig, len(keyset)),
		secpSigs: make(map[int][]byte),
	}, nil
}

// internally adds a new sig and pub key to the circuit after verification
func (b *BlsCircuit) add(member Member, sig string) (bool, error) {
	// Some senders pad. A 96 byte signature needs no padding, a vote with both does.
	sigBytes, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(sig, "="))
	if err != nil {
		return false, fmt.Errorf("failed to decode signature: %w", err)
	}

	return b.addRaw(member, sigBytes)
}

func (b *BlsCircuit) addRaw(DID BlsDID, sigBytes []byte) (bool, error) {
	seat := slices.Index(b.keyset, DID)
	signature, err := VerifyVote(DID, seat, b.votes, *b.msg, sigBytes)
	if err != nil || signature == nil {
		return false, err
	}

	// store the sig — check finalized under the lock to close the TOCTOU window
	b.mutex.Lock()
	if !b.finalized.Load() {
		b.sigs[DID] = signature
		b.secpSigs[seat] = slices.Clone(sigBytes[blsSigSize:])
	}
	b.mutex.Unlock()

	return true, nil
}

// finalizes the BLS circuit
func (b *BlsCircuit) finalize() {
	b.finalized.Store(true)
}

// aggregates the collected signatures and builds the bit vector
func (b *BlsCircuit) aggregateSignatures() error {
	b.mutex.Lock()
	sigsCopy := make(map[BlsDID]*BlsSig, len(b.sigs))
	maps.Copy(sigsCopy, b.sigs)
	b.mutex.Unlock()
	return b.aggregateSignaturesFrom(sigsCopy)
}

// aggregateSignaturesFrom builds the bit vector and aggregate sig from a snapshot of sigs.
func (b *BlsCircuit) aggregateSignaturesFrom(sigs map[BlsDID]*BlsSig) error {
	if len(sigs) == 0 {
		return fmt.Errorf("no signatures to aggregate")
	}

	if !b.finalized.Load() {
		return fmt.Errorf("circuit not finalized")
	}

	var sigSlice []*BlsSig
	b.bitVector = big.NewInt(0)

	for idx, did := range b.keyset {
		if sig, ok := sigs[did]; ok && (len(b.votes) == 0 || len(b.secpSigs[idx]) > 0) {
			sigSlice = append(sigSlice, sig)
			b.bitVector.SetBit(b.bitVector, idx, 1)
		}
	}

	if len(sigSlice) == 0 {
		return fmt.Errorf("no signatures to aggregate")
	}

	sig, _ := bls.Aggregate(sigSlice)
	b.aggSigs = sig

	return nil
}

// agg sigs
func (b *BlsCircuit) AggregatedSignature() (string, error) {
	if b.aggSigs == nil {
		return "", fmt.Errorf("aggregated signature not generated")
	}
	aggSigBytes := b.aggSigs.Serialize()
	out := aggSigBytes[:]
	if len(b.votes) > 0 {
		for idx := range b.keyset {
			if b.bitVector.Bit(idx) == 1 {
				out = append(out, b.secpSigs[idx]...)
			}
		}
	}
	aggSigEncoded := base64.RawURLEncoding.EncodeToString(out)
	return aggSigEncoded, nil
}

// returns the bit vector as a base64 encoded string
func (b *BlsCircuit) BitVector() (string, error) {
	if b.bitVector == nil {
		return "", fmt.Errorf("bit vector not generated")
	}
	bs := b.bitVector.Bytes()

	bvEncoded := base64.RawURLEncoding.EncodeToString(bs)
	return bvEncoded, nil
}

func (b *BlsCircuit) RawBitVector() *big.Int {
	return b.bitVector
}

// returns the included DIDs
func (b *BlsCircuit) IncludedDIDs() []BlsDID {
	var includedDIDs []BlsDID

	for idx, did := range b.keyset {
		if b.bitVector.Bit(idx) == 1 {
			includedDIDs = append(includedDIDs, did)
		}
	}
	return includedDIDs
}

// SerializedCircuit contains Signature plus Bitvector
// Include MembershipMap when reconstructing
type SerializedCircuit struct {
	Signature string `json:"sig"`
	BitVector string `json:"bv"`
}

// serialize the BLS circuit, including the bit vector
func (b *BlsCircuit) Serialize() (*SerializedCircuit, error) {
	// ensure signatures are aggregated
	if b.aggSigs == nil || b.bitVector == nil {
		if err := b.aggregateSignatures(); err != nil {
			return nil, fmt.Errorf("failed to aggregate signatures: %w", err)
		}
	}

	// get the bit vector
	bvEncoded, err := b.BitVector()
	if err != nil {
		return nil, fmt.Errorf("failed to get bit vector: %w", err)
	}

	sig, err := b.AggregatedSignature()

	if err != nil {
		return nil, fmt.Errorf("failed to get sig: %w", err)
	}

	// create the SerializedCircuit struct
	serializedCircuit := &SerializedCircuit{
		Signature: sig,
		BitVector: bvEncoded,
	}

	return serializedCircuit, nil
}

// reconstructs the aggregate DID from serialized data and keyset
//
// votes are the committee's secp256k1 keys: with them the signature carries one
// secp256k1 signature per signer behind the aggregate, without them none.
func DeserializeBlsCircuit(serialized SerializedCircuit, keyset []BlsDID, msg cid.Cid, votes ...VoteKeys) (*BlsCircuit, error) {
	// unmarshal the JSON data

	// decode the bit vector
	bvBytes, err := base64.RawURLEncoding.DecodeString(serialized.BitVector)
	if err != nil {
		return nil, fmt.Errorf("failed to decode bit vector: %w", err)
	}
	bitset := new(big.Int)
	//SetString was failing
	bitset.SetBytes(bvBytes)

	//Decode should be base64url
	sigBytes, err := base64.RawURLEncoding.DecodeString(serialized.Signature)

	if err != nil {
		return nil, err
	}

	circuit := &BlsCircuit{bitVector: bitset, keyset: keyset, msg: &msg, secpSigs: make(map[int][]byte)}
	if len(votes) > 0 {
		circuit.votes = votes[0]
	}
	want := blsSigSize
	if len(circuit.votes) > 0 {
		for idx := range keyset {
			if bitset.Bit(idx) == 1 {
				if len(sigBytes) >= want+gatewayPoPSigSize {
					circuit.secpSigs[idx] = sigBytes[want : want+gatewayPoPSigSize]
				}
				want += gatewayPoPSigSize
			}
		}
	}
	if len(sigBytes) != want {
		return nil, fmt.Errorf("invalid signature length: got %d, want %d", len(sigBytes), want)
	}
	signature := new(BlsSig)
	err = signature.Deserialize((*[blsSigSize]byte)(sigBytes[:blsSigSize]))
	if err != nil {
		return nil, fmt.Errorf("failed to uncompress signatures")
	}
	circuit.aggSigs = signature

	// return the aggregate DID
	return circuit, nil
}

// verifies the correctness of the BLS circuit by comparing the aggregate signature with the dynamically aggregated pub keys
//
// returns whether it's valid and which BLS DIDs were part of the valid sig aggregation
// "sig": aggregated sig as base64 string
// "bv": bit vector as base64 string (rawurlencoded base64 of bitset.Text(16))
func (b *BlsCircuit) Verify() (bool, []BlsDID, error) {
	if b.msg == nil {
		return false, nil, fmt.Errorf("Msg is nil")
	}

	// should have already been aggregated when the circuit was finalized
	// but just as a "sanity check" we'll ensure they are before we proceed
	//@vaultec note: in production we won't have access to the original signatures.

	// if b.aggSigs == nil || b.bitVector == nil {
	// 	if err := b.aggregateSignatures(); err != nil {
	// 		return false, nil, fmt.Errorf("failed to aggregate signatures: %w", err)
	// 	}
	// }

	// get the aggregated sig and bit vector
	// sig, err := b.AggregatedSignature()
	// if err != nil {
	// 	return false, nil, fmt.Errorf("failed to get aggregated signature: %w", err)
	// }

	if b.bitVector == nil {
		return false, nil, fmt.Errorf("failed to get bit vector: bit vector is nil")
	}

	// decode the sig from base64
	// sigBytes, err := base64.StdEncoding.DecodeString(sig)
	// if err != nil {
	// 	return false, nil, fmt.Errorf("failed to decode signature: %w", err)
	// }

	// decompress the aggregated sig
	// aggSignature := new(BlsSig)
	// if aggSignature.Uncompress(sigBytes) == nil {
	// 	return false, nil, fmt.Errorf("failed to uncompress aggregated signature")
	// }

	// decode the bit vector from base64
	// bvBytes, err := base64.RawURLEncoding.DecodeString(bv)
	// if err != nil {
	// 	return false, nil, fmt.Errorf("failed to decode bit vector: %w", err)
	// }

	// // rebuild the bitset from the hex string
	// bitset := new(big.Int)
	// bitset.SetString(string(bvBytes), 16)

	// build the included public keys based on the bitset
	var includedPubKeys []*BlsPubKey
	var includedDIDs []BlsDID

	for idx, did := range b.keyset {
		if b.bitVector.Bit(idx) == 1 {
			pubKey := did.Identifier()
			// review2 MEDIUM #101: a malformed DID in the keyset would put a
			// nil into includedPubKeys and panic bls.AggregatePubkeys. The
			// keyset is on-chain election data (identical across nodes), so
			// failing the whole verify deterministically is safe and strictly
			// better than a node-wide panic.
			if pubKey == nil {
				return false, nil, fmt.Errorf("invalid DID in keyset: %s", did.String())
			}
			includedPubKeys = append(includedPubKeys, pubKey)
			includedDIDs = append(includedDIDs, did)
		}
	}

	if len(includedPubKeys) == 0 {
		return false, nil, fmt.Errorf("no public keys to verify")
	}

	// aggregate the pub keys
	// agg all the pub keys at once
	// F9 fix: the AggregatePubkeys error was previously dropped. A key that
	// deserialized non-nil but is not a valid group element (e.g. the identity
	// point) makes this fail and return a nil/invalid pubKey, which then panics
	// in bls.Verify below — a network-wide halt. The keyset is on-chain election
	// data (identical across nodes), so failing the whole verify deterministically
	// here is safe and strictly better than a panic.
	pubKey, err := bls.AggregatePubkeys(includedPubKeys)
	if err != nil || pubKey == nil {
		return false, nil, fmt.Errorf("aggregate pubkeys failed: %w", err)
	}
	// aggWorks := aggPub.Aggregate(includedPubKeys, true)
	// aggPubKey := aggPub.ToAffine()

	// verify the aggregated sig
	verified := bls.Verify(pubKey, b.msg.Bytes(), b.aggSigs)
	// verified := b.aggSigs.FastAggregateVerify(true, includedPubKeys, b.msg.Bytes(), nil)

	if verified && len(b.votes) > 0 {
		for idx := range b.keyset {
			if b.bitVector.Bit(idx) == 1 && !secpVoteValid(b.votes.key(idx), *b.msg, b.secpSigs[idx]) {
				return false, nil, fmt.Errorf("no valid secp256k1 signature of member %d", idx)
			}
		}
	}

	return verified, includedDIDs, nil
}
