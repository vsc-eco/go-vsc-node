package tss

import (
	"context"
	"testing"

	"vsc-node/lib/test_utils"
	"vsc-node/modules/db/vsc/elections"
	tss_db "vsc-node/modules/db/vsc/tss"
	tss_helpers "vsc-node/modules/tss/helpers"

	"github.com/stretchr/testify/require"
)

// Row 46c OLD-EPOCH-SHARES-KEPT: a live key's shares below the newest two
// accepted epochs are erased; the newest two always survive; nothing is erased
// when the node cannot prove its newest share loads or a read fails.
func TestPruneOldEpochShares(t *testing.T) {
	const cur = uint64(10)
	members := []string{"magi.test1", "magi.test2", "magi.test3"}
	mgr := shareStoreManager(t, true, true)
	elecs := map[uint64]*elections.ElectionResult{}
	for ep := uint64(0); ep <= 30; ep++ {
		elecs[ep] = makeElection(ep, members)
	}
	mgr.electionDb = &test_utils.MockElectionDb{Elections: elecs, ElectionsByHeight: map[uint64]elections.ElectionResult{5000: *elecs[cur]}}
	keys := map[string]tss_db.TssKey{}
	mgr.tssKeys = allActiveKeys{&test_utils.MockTssKeysDb{Keys: keys}}
	nc := newestCommitment{&test_utils.MockTssCommitmentsDb{Commitments: map[string]tss_db.TssCommitment{}}, map[string]tss_db.TssCommitment{}}
	mgr.tssCommitments = nc

	ctx := context.Background()
	shareOf := map[string][]byte{}
	pubOf := map[string]string{}
	nextK := int64(11)
	save := func(keyId string, ep uint64) {
		require.NoError(t, keystorePutEncrypted(ctx, mgr.keyStore, makeKey("key", keyId, int(ep)), shareOf[keyId], mgr.keystoreKey))
	}
	has := func(keyId string, ep uint64) bool {
		ok, err := mgr.keyStore.Has(ctx, makeKey("key", keyId, int(ep)))
		require.NoError(t, err)
		return ok
	}
	add := func(id string, keyEpoch, commitEpoch uint64, bits string, onDisk ...uint64) {
		raw, pub := testShare(t, tss_helpers.SigningAlgoEcdsa, nextK)
		nextK++
		shareOf[id], pubOf[id] = raw, pub
		keys[id] = tss_db.TssKey{Id: id, Status: tss_db.TssKeyActive, Epoch: keyEpoch, Algo: tss_db.EcdsaType, PublicKey: pub}
		nc.byKey[id] = tss_db.TssCommitment{KeyId: id, Type: "reshare", Epoch: commitEpoch, Commitment: bits}
		for _, ep := range onDisk {
			save(id, ep)
		}
	}

	// live: listed holder of 10 and its share loads -> erase < 9, keep 9 and 10.
	add("live", cur, cur, bitsetOf(0, 1, 2), 5, 6, 7, 8, 9, 10)
	kgPub := pubOf["live"]
	nc.Commitments["kg-live"] = tss_db.TssCommitment{KeyId: "live", Type: "keygen", Epoch: 5, PublicKey: &kgPub, Commitment: bitsetOf(0, 1, 2)}
	require.NoError(t, keystorePutEncrypted(ctx, mgr.keyStore, keygenShareKey(kgPub), shareOf["live"], mgr.keystoreKey))
	// KEYSTORE-SLOT-ALIAS-1: for this id length "x-mainv1" epoch 1N is the
	// same keystore slot as "x-mainv15" epoch N. mainv1 sits at epoch 25, so its
	// pruner walks epochs 0..23, including slot 13 = mainv15's live epoch-3
	// share, which must survive (it decrypts to another public key).
	const a, b = "vsc1Contractx-mainv1", "vsc1Contractx-mainv15"
	require.Equal(t, makeKey("key", a, 13), makeKey("key", b, 3), "fixture: the alias exists")
	add(a, 25, 25, bitsetOf(0, 1, 2), 22, 23, 24, 25)
	add(b, 3, 3, bitsetOf(0, 1, 2), 2, 3)
	// lost: listed at 10 but its 10 share is gone -> keep everything.
	add("lost", cur, cur, bitsetOf(0, 1, 2), 7, 8, 9)
	// left: not listed at 10 (left the committee) -> its old shares go.
	add("left", cur, cur, bitsetOf(1, 2), 6, 7, 8)
	// young: epoch 1 -> nothing to erase.
	add("young", 1, 1, bitsetOf(0, 1, 2), 0, 1)
	// lagging: key record at 8, commitment at 10 -> floor from the smaller (7).
	add("lagging", 8, cur, bitsetOf(0, 1, 2), 5, 6, 7, 8, 10)
	// nocommit: commitment read fails -> nothing.
	keys["nocommit"] = tss_db.TssKey{Id: "nocommit", Status: tss_db.TssKeyActive, Epoch: cur}
	save("nocommit", 3)

	for run := 0; run < 2; run++ { // second run: idempotent
		mgr.pruneOldEpochShares(5000)

		for _, ep := range []uint64{5, 6, 7, 8} {
			require.False(t, has("live", ep), "live epoch %d must be erased", ep)
		}
		require.True(t, has("live", 9), "E-1 must survive")
		require.True(t, has("live", 10), "E must survive")
		kgHas, err := mgr.keyStore.Has(ctx, keygenShareKey(kgPub))
		require.NoError(t, err)
		require.False(t, kgHas, "keygen copy (epoch 5 < floor 9) must be erased")
		// Survivors still decrypt (not zeroized by mistake).
		_, err = keystoreGetDecrypted(ctx, mgr.keyStore, makeKey("key", "live", 10), mgr.keystoreKey)
		require.NoError(t, err)
		_, err = keystoreGetDecrypted(ctx, mgr.keyStore, makeKey("key", "live", 9), mgr.keystoreKey)
		require.NoError(t, err)

		for _, ep := range []uint64{7, 8, 9} {
			require.True(t, has("lost", ep), "lost: nothing may be erased while E does not load (epoch %d)", ep)
		}
		for _, ep := range []uint64{6, 7, 8} {
			require.False(t, has("left", ep), "left: epoch %d must be erased", ep)
		}
		require.True(t, has("young", 0))
		require.True(t, has("young", 1))
		require.False(t, has("lagging", 5))
		require.False(t, has("lagging", 6))
		require.True(t, has("lagging", 7), "lagging: floor is min(8,10)-1 = 7")
		require.True(t, has("lagging", 8))
		require.True(t, has("lagging", 10))
		require.True(t, has("nocommit", 3), "no commitment -> nothing erased")

		require.False(t, has(a, 22))
		require.False(t, has(a, 23))
		require.True(t, has(a, 24))
		require.True(t, has(a, 25))
		require.True(t, has(b, 2))
		raw, err := keystoreGetDecrypted(ctx, mgr.keyStore, makeKey("key", b, 3), mgr.keystoreKey)
		require.NoError(t, err, "the aliased slot must still hold mainv15's live share")
		pub, err := sharePubHex(tss_helpers.SigningAlgoEcdsa, raw)
		require.NoError(t, err)
		require.Equal(t, pubOf[b], pub)
	}

	// A keystore key that cannot be derived means the E share cannot be shown to
	// load: nothing erased.
	noKey := shareStoreManager(t, true, false)
	noKey.electionDb, noKey.tssKeys, noKey.tssCommitments = mgr.electionDb, mgr.tssKeys, mgr.tssCommitments
	require.NoError(t, noKey.keyStore.Put(ctx, makeKey("key", "live", 2), []byte("x")))
	noKey.pruneOldEpochShares(5000)
	ok, err := noKey.keyStore.Has(ctx, makeKey("key", "live", 2))
	require.NoError(t, err)
	require.True(t, ok)

	// A manager without a keystore (tests, tools) does nothing and never panics.
	newTestTssManager(t, "magi.test1").pruneOldEpochShares(5000)
}
