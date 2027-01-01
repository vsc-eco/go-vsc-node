package common_test

import (
	"crypto/rand"
	"encoding/hex"
	"testing"

	"vsc-node/lib/dids"
	"vsc-node/modules/common"

	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/require"
)

func voteIdentity(t *testing.T, seed string) common.IdentityConfig {
	t.Helper()
	id := common.NewIdentityConfig(t.TempDir())
	require.NoError(t, id.Init())
	if seed != "" {
		require.NoError(t, id.SetBlsPrivKeySeed(seed))
	}
	return id
}

func TestGatewayKeys(t *testing.T) {
	var seed [32]byte
	rand.Read(seed[:])
	seed[0] &= 0x3f
	a, b := voteIdentity(t, hex.EncodeToString(seed[:])), voteIdentity(t, hex.EncodeToString(seed[:]))
	oldA, nextA, err := a.GatewayKeys()
	require.NoError(t, err)
	oldB, nextB, err := b.GatewayKeys()
	require.NoError(t, err)
	require.Equal(t, *oldA.GetPublicKeyString(), *oldB.GetPublicKeyString(), "same seed, same old key")
	require.NotEqual(t, *nextA.GetPublicKeyString(), *nextB.GetPublicKeyString(), "the new one needs the libp2p key too")
	_, again, _ := a.GatewayKeys()
	require.Equal(t, *nextA.GetPublicKeyString(), *again.GetPublicKeyString())
}

func TestSignVote_UsesTheListedKey(t *testing.T) {
	id := voteIdentity(t, "")
	did, err := id.BlsDID()
	require.NoError(t, err)
	old, next, err := id.GatewayKeys()
	require.NoError(t, err)
	o, n := *old.GetPublicKeyString(), *next.GetPublicKeyString()
	msg := cid.MustParse("bafyreigh2akiscaildcqabsyg3dfr6chu3fgpregiymsck7e7aqa4s52zy")
	for _, c := range []struct {
		name   string
		listed []string
		length int
		signer string
	}{
		{"committee without keys", nil, 96, ""},
		{"old key listed", []string{"STM1", o}, 161, o},
		{"new key listed", []string{n, "STM1"}, 161, n},
		{"not a member", []string{"STM1", "STM2"}, 96, ""},
	} {
		vote, err := id.SignVote(msg, c.listed)
		require.NoError(t, err)
		require.Len(t, vote, c.length, c.name)
		for _, k := range []string{o, n} {
			sig, err := dids.VerifyVote(did, 0, dids.VoteKeys{k}, msg, vote)
			require.NoError(t, err)
			require.Equal(t, k == c.signer, sig != nil, c.name)
		}
	}
}
