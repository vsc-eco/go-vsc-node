package dids_test

import (
	"crypto/rand"
	"encoding/base64"
	"math/big"
	mrand "math/rand"
	"testing"

	"vsc-node/lib/dids"

	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
	blsu "github.com/protolambda/bls12-381-util"
	"github.com/stretchr/testify/require"
	"github.com/vsc-eco/hivego"
)

type voter struct {
	bls  dids.BlsProvider
	did  dids.BlsDID
	secp *hivego.KeyPair
}

func voteCommittee(t testing.TB, n int) ([]voter, []dids.BlsDID, []string) {
	t.Helper()
	vs, members, keys := make([]voter, n), make([]dids.BlsDID, n), make([]string, n)
	for i := range vs {
		var seed, wif [32]byte
		rand.Read(seed[:])
		rand.Read(wif[:])
		seed[0] &= 0x3f
		sk := new(dids.BlsPrivKey)
		require.NoError(t, sk.Deserialize(&seed))
		pk, err := blsu.SkToPk(sk)
		require.NoError(t, err)
		did, err := dids.NewBlsDID(pk)
		require.NoError(t, err)
		p, err := dids.NewBlsProvider(sk)
		require.NoError(t, err)
		vs[i] = voter{p, did, hivego.KeyPairFromBytes(wif[:])}
		members[i], keys[i] = did, *vs[i].secp.GetPublicKeyString()
	}
	return vs, members, keys
}

func voteMsg(t testing.TB, s string) cid.Cid {
	t.Helper()
	c, err := cid.Prefix{Version: 1, Codec: cid.DagCBOR, MhType: multihash.SHA2_256, MhLength: -1}.Sum([]byte(s))
	require.NoError(t, err)
	return c
}

func (v voter) vote(t testing.TB, msg cid.Cid, secp *hivego.KeyPair) []byte {
	t.Helper()
	sig, err := v.bls.SignRaw(msg)
	require.NoError(t, err)
	if secp == nil {
		return sig[:]
	}
	s, err := dids.SignVoteSecp(secp, msg)
	require.NoError(t, err)
	return append(sig[:], s...)
}

// post is a finished circuit of the given votes, as it goes on Hive.
func post(t testing.TB, members []dids.BlsDID, votes dids.VoteKeys, msg cid.Cid, cast map[int][]byte) dids.SerializedCircuit {
	t.Helper()
	c, err := dids.NewBlsCircuitGenerator(members).WithVoteKeys(votes).Generate(msg)
	require.NoError(t, err)
	for i, v := range cast {
		_, err := c.AddAndVerifyRaw(members[i], v)
		require.NoError(t, err)
	}
	f, err := c.Finalize()
	require.NoError(t, err)
	s, err := f.Serialize()
	require.NoError(t, err)
	return *s
}

func check(s dids.SerializedCircuit, members []dids.BlsDID, msg cid.Cid, votes dids.VoteKeys) (bool, int) {
	c, err := dids.DeserializeBlsCircuit(s, members, msg, votes)
	if err != nil {
		return false, 0
	}
	ok, in, err := c.Verify()
	return ok && err == nil, len(in)
}

func cast(t testing.TB, vs []voter, msg cid.Cid, n int, secp bool) map[int][]byte {
	out := map[int][]byte{}
	for i := 0; i < n; i++ {
		var k *hivego.KeyPair
		if secp {
			k = vs[i].secp
		}
		out[i] = vs[i].vote(t, msg, k)
	}
	return out
}

func TestVote_RoundTrip(t *testing.T) {
	vs, members, keys := voteCommittee(t, 18)
	msg := voteMsg(t, "block")

	// A committee without keys: the post is what it is today, byte for byte.
	today := post(t, members, nil, msg, cast(t, vs, msg, 12, true))
	plain := post(t, members, nil, msg, cast(t, vs, msg, 12, false))
	require.Equal(t, plain, today)
	ok, n := check(plain, members, msg, nil)
	require.True(t, ok)
	require.Equal(t, 12, n)

	s := post(t, members, keys, msg, cast(t, vs, msg, 16, true))
	raw, err := base64.RawURLEncoding.DecodeString(s.Signature)
	require.NoError(t, err)
	require.Len(t, raw, 96+16*65)
	t.Logf("RESULT 16 of 18 signers: %d characters instead of %d", len(s.Signature), len(plain.Signature))
	ok, n = check(s, members, msg, keys)
	require.True(t, ok)
	require.Equal(t, 16, n)
	// Neither form passes for the other kind of committee.
	ok, _ = check(s, members, msg, nil)
	require.False(t, ok)
	ok, _ = check(plain, members, msg, keys)
	require.False(t, ok)
}

func TestVote_MembersWithoutTheSecondSignature(t *testing.T) {
	vs, members, keys := voteCommittee(t, 18)
	msg := voteMsg(t, "block")
	votes := cast(t, vs, msg, 12, true)
	for i := 12; i < 18; i++ {
		votes[i] = vs[i].vote(t, msg, nil)
	}
	votes[17] = vs[17].vote(t, msg, vs[3].secp) // somebody else's key

	s := post(t, members, keys, msg, votes)
	ok, n := check(s, members, msg, keys)
	require.True(t, ok)
	require.Equal(t, 12, n, "the leader counts only members with both")
}

func TestVote_PaddingAndLength(t *testing.T) {
	vs, members, keys := voteCommittee(t, 3)
	msg := voteMsg(t, "x")
	votes := dids.VoteKeys(keys)
	for _, enc := range []*base64.Encoding{base64.URLEncoding, base64.RawURLEncoding} {
		c, err := dids.NewBlsCircuitGenerator(members).WithVoteKeys(votes).Generate(msg)
		require.NoError(t, err)
		ok, err := c.AddAndVerify(members[0], enc.EncodeToString(vs[0].vote(t, msg, vs[0].secp)))
		require.NoError(t, err)
		require.True(t, ok)
		// again, cut to the BLS half: refused, and the first one stays
		ok, _ = c.AddAndVerify(members[0], enc.EncodeToString(vs[0].vote(t, msg, nil)))
		require.False(t, ok)
		f, err := c.Finalize()
		require.NoError(t, err)
		s, err := f.Serialize()
		require.NoError(t, err)
		ok, _ = check(*s, members, msg, votes)
		require.True(t, ok)
	}
	c, _ := dids.NewBlsCircuitGenerator(members).WithVoteKeys(votes).Generate(msg)
	v := vs[0].vote(t, msg, vs[0].secp)
	for _, l := range []int{0, 1, 95, 97, 160} {
		_, err := c.AddAndVerifyRaw(members[0], v[:l])
		require.Error(t, err, l)
	}
	_, err := c.AddAndVerifyRaw(members[0], append(v, 0))
	require.Error(t, err)
}

// One key at two seats is one signer: it holds one secp256k1 key.
func TestVote_SameBlsKeyTwice(t *testing.T) {
	vs, members, keys := voteCommittee(t, 4)
	members[3] = members[0]
	msg := voteMsg(t, "x")
	for _, votes := range []dids.VoteKeys{nil, keys} {
		s := post(t, members, votes, msg, map[int][]byte{0: vs[0].vote(t, msg, vs[0].secp), 1: vs[1].vote(t, msg, vs[1].secp)})
		ok, n := check(s, members, msg, votes)
		require.True(t, ok)
		require.Equal(t, map[bool]int{true: 3, false: 2}[votes == nil], n)
	}
}

// Whatever is posted, checking it never panics, and what still counts names the
// same four signers.
func TestVote_RandomPosts(t *testing.T) {
	vs, members, keys := voteCommittee(t, 5)
	msg := voteMsg(t, "x")
	good := post(t, members, keys, msg, cast(t, vs, msg, 4, true))
	raw, _ := base64.RawURLEncoding.DecodeString(good.Signature)
	r := mrand.New(mrand.NewSource(1))
	accepted := 0
	for i := 0; i < 1500; i++ {
		b := append([]byte{}, raw...)
		bits := new(big.Int).SetInt64(15)
		switch r.Intn(5) {
		case 0:
			b[96+r.Intn(len(b)-96)] ^= byte(1 + r.Intn(255))
		case 1:
			b = b[:r.Intn(len(b)+1)]
		case 2:
			bits.SetInt64(int64(r.Intn(4096)))
		case 3:
			for k := range 65 {
				b[96+k] = 0
			}
		case 4:
			extra := make([]byte, r.Intn(200))
			r.Read(extra)
			b = append(b, extra...)
		}
		s := dids.SerializedCircuit{Signature: base64.RawURLEncoding.EncodeToString(b), BitVector: base64.RawURLEncoding.EncodeToString(bits.Bytes())}
		if ok, n := check(s, members, msg, keys); ok {
			accepted++
			require.Equal(t, 4, n)
		}
	}
	t.Logf("RESULT 1500 changed posts, %d still count (same content, other bytes)", accepted)
}

func BenchmarkVote_Check16of18(b *testing.B) {
	vs, members, keys := voteCommittee(b, 18)
	msg := voteMsg(b, "block")
	for name, v := range map[string]dids.VoteKeys{"today": nil, "both": keys} {
		s := post(b, members, v, msg, cast(b, vs, msg, 16, len(v) > 0))
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				if ok, _ := check(s, members, msg, v); !ok {
					b.Fatal("refused")
				}
			}
		})
	}
}
