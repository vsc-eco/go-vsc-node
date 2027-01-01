package dids

import (
	"crypto/sha256"
	"fmt"

	"github.com/decred/dcrd/dcrec/secp256k1/v2"
	"github.com/ipfs/go-cid"
	bls "github.com/protolambda/bls12-381-util"
	"github.com/vsc-eco/hivego"
)

// A committee member votes for a statement (an L2 block, an election, a key
// commitment, ...) by signing its CID with its BLS key and, when its election
// lists the members' secp256k1 keys, with that key too. A vote is the 96 byte
// BLS signature followed by the 65 byte secp256k1 one. A finished circuit is the
// BLS aggregate followed by the secp256k1 signatures of its signers in seat
// order: these do not aggregate, so they travel as a list, as in THORChain.

const (
	blsSigSize = 96
	// voteDomain keeps a vote apart from everything else these keys sign (Hive
	// transactions of vsc.gateway, the proof of possession).
	voteDomain = "vsc-committee-vote:"
)

// VoteKeys are the secp256k1 keys of a committee in seat order, none for a
// committee elected without them. With them a vote has both signatures, and a
// member listed without a key has no vote.
type VoteKeys []string

// key is the key of a seat, "" when the committee lists none for it.
func (v VoteKeys) key(seat int) string {
	if seat < 0 || seat >= len(v) {
		return ""
	}
	return v[seat]
}

func voteDigest(msg cid.Cid) []byte {
	h := sha256.Sum256(append([]byte(voteDomain), msg.Bytes()...))
	return h[:]
}

// SignVoteSecp returns the secp256k1 half of a vote.
func SignVoteSecp(kp *hivego.KeyPair, msg cid.Cid) ([]byte, error) {
	return secp256k1.SignCompact(kp.PrivateKey, voteDigest(msg), true)
}

// VerifyVote checks the vote of the member at seat: its BLS signature, and its
// secp256k1 one when the committee has such keys. It returns nil when a signature
// does not verify.
func VerifyVote(member BlsDID, seat int, committee VoteKeys, msg cid.Cid, vote []byte) (*BlsSig, error) {
	pubKey := member.Identifier()
	// review2 MEDIUM #101: reject a malformed DID instead of nil→bls.Verify.
	if pubKey == nil {
		return nil, fmt.Errorf("invalid DID: %s", member.String())
	}
	if len(vote) != blsSigSize && len(vote) != blsSigSize+gatewayPoPSigSize {
		return nil, fmt.Errorf("invalid signature length for DID %s: got %d, want %d or %d",
			member.String(), len(vote), blsSigSize, blsSigSize+gatewayPoPSigSize)
	}
	sig := new(BlsSig)
	if sig.Deserialize((*[blsSigSize]byte)(vote[:blsSigSize])) != nil {
		return nil, fmt.Errorf("failed to uncompress signature for DID: %s", member.String())
	}
	if !bls.Verify(pubKey, msg.Bytes(), sig) || (len(committee) > 0 && !secpVoteValid(committee.key(seat), msg, vote[blsSigSize:])) {
		return nil, nil
	}
	return sig, nil
}

func secpVoteValid(key string, msg cid.Cid, sig []byte) bool {
	recovered, err := recoverSecpKey(sig, voteDigest(msg))
	return err == nil && key != "" && recovered == key
}
