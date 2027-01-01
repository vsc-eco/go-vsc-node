package transactionpool

import (
	"crypto/rand"
	"testing"

	"vsc-node/lib/dids"
	"vsc-node/modules/common"
	"vsc-node/modules/db/vsc/elections"

	blocks "github.com/ipfs/go-block-format"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multicodec"
	blsu "github.com/protolambda/bls12-381-util"
	"github.com/vsc-eco/hivego"
)

// A call in the committee's name (did:vsc, the chain relay) counts with both
// signatures of its members, and with BLS alone from a committee elected without
// their keys.
func TestRelayCallNeedsBothSignatures(t *testing.T) {
	var el elections.ElectionResult
	var bls []dids.BlsProvider
	var secp []*hivego.KeyPair
	for range 5 {
		var seed, wif [32]byte
		rand.Read(seed[:])
		rand.Read(wif[:])
		seed[0] &= 0x3f
		sk := new(dids.BlsPrivKey)
		if err := sk.Deserialize(&seed); err != nil {
			t.Fatal(err)
		}
		pk, _ := blsu.SkToPk(sk)
		did, err := dids.NewBlsDID(pk)
		if err != nil {
			t.Fatal(err)
		}
		p, _ := dids.NewBlsProvider(sk)
		kp := hivego.KeyPairFromBytes(wif[:])
		bls, secp = append(bls, p), append(secp, kp)
		el.Members = append(el.Members, elections.ElectionMember{Account: did.String(), Key: did.String(), GatewayKey: *kp.GetPublicKeyString()})
		el.Weights = append(el.Weights, 1)
	}
	plain := el
	plain.Members = append([]elections.ElectionMember{}, el.Members...)
	for i := range plain.Members {
		plain.Members[i].GatewayKey = ""
	}
	raw, _ := common.EncodeDagCbor(map[string]any{"op": "addBlocks"})
	c, err := common.HashBytes(raw, multicodec.DagCbor)
	if err != nil {
		t.Fatal(err)
	}
	blk, err := blocks.NewBlockWithCid(raw, c)
	if err != nil {
		t.Fatal(err)
	}
	sign := func(votes dids.VoteKeys, signers int, c cid.Cid) common.Sig {
		circ, err := dids.NewBlsCircuitGenerator(el.MemberKeys()).WithVoteKeys(votes).Generate(c)
		if err != nil {
			t.Fatal(err)
		}
		for i := range signers {
			s, _ := bls[i].SignRaw(c)
			two, err := dids.SignVoteSecp(secp[i], c)
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := circ.AddAndVerifyRaw(dids.BlsDID(el.Members[i].Key), append(s[:], two...)); !ok || err != nil {
				t.Fatal(ok, err)
			}
		}
		f, err := circ.Finalize()
		if err != nil {
			t.Fatal(err)
		}
		s, err := f.Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return common.Sig{Algo: "bls-agg", Kid: "did:vsc:oracle:btc", Sig: s.Signature, Bv: s.BitVector}
	}
	for _, x := range []struct {
		name string
		el   elections.ElectionResult
		sig  common.Sig
		ok   bool
	}{
		{"elected without keys, BLS alone", plain, sign(nil, 4, c), true},
		{"both signatures", el, sign(el.VoteKeys(), 4, c), true},
		{"BLS alone", el, sign(nil, 5, c), false},
		{"too few members", el, sign(el.VoteKeys(), 3, c), false},
		{"both, elected without keys", plain, sign(el.VoteKeys(), 4, c), false},
	} {
		keys, byVsc, err := makeDIDs(x.el.Members, x.el.Weights, []string{"did:vsc:oracle:btc"}, []common.Sig{x.sig}, x.el.VoteKeys())
		if err != nil || !byVsc || len(keys) != 1 {
			t.Fatal(keys, byVsc, err)
		}
		ok, _ := keys[0].Verify(blk, x.sig.Sig)
		t.Logf("RESULT relay call, %s: accepted=%v", x.name, ok)
		if ok != x.ok {
			t.Errorf("%s: want accepted=%v", x.name, x.ok)
		}
	}
}
