package state_engine_test

import (
	"crypto/rand"
	"encoding/json"
	"testing"

	"vsc-node/lib/dids"
	"vsc-node/modules/common"
	systemconfig "vsc-node/modules/common/system-config"
	"vsc-node/modules/db/vsc/elections"
	tss_db "vsc-node/modules/db/vsc/tss"
	vscBlocks "vsc-node/modules/db/vsc/vsc_blocks"
	stateEngine "vsc-node/modules/state-processing"

	"github.com/ipfs/go-cid"
	cbornode "github.com/ipfs/go-ipld-cbor"
	"github.com/multiformats/go-multicodec"
	"github.com/vsc-eco/hivego"
)

func voteKeys(t *testing.T, n int) []*hivego.KeyPair {
	t.Helper()
	out := make([]*hivego.KeyPair, n)
	for i := range out {
		var b [32]byte
		rand.Read(b[:])
		out[i] = hivego.KeyPairFromBytes(b[:])
	}
	return out
}

// withKeys is the election with the members' secp256k1 keys in it.
func withKeys(el elections.ElectionResult, keys []*hivego.KeyPair) elections.ElectionResult {
	el.Members = append([]elections.ElectionMember{}, el.Members...)
	for i := range el.Members {
		el.Members[i].GatewayKey = *keys[i].GetPublicKeyString()
	}
	return el
}

// votePost is the finished post of all members, their second signature made with
// keys[i] whether the election lists it or not (nil: BLS alone).
func votePost(t *testing.T, ms []kgMember, el elections.ElectionResult, keys []*hivego.KeyPair, c cid.Cid) dids.SerializedCircuit {
	t.Helper()
	var listed dids.VoteKeys
	for _, k := range keys {
		listed = append(listed, *k.GetPublicKeyString())
	}
	circ, err := dids.NewBlsCircuitGenerator(el.MemberKeys()).WithVoteKeys(listed).Generate(c)
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range ms {
		prov, _ := dids.NewBlsProvider(m.priv)
		sig, err := prov.SignRaw(c)
		if err != nil {
			t.Fatal(err)
		}
		vote := sig[:]
		if keys != nil {
			s, err := dids.SignVoteSecp(keys[i], c)
			if err != nil {
				t.Fatal(err)
			}
			vote = append(vote, s...)
		}
		if _, err := circ.AddAndVerifyRaw(m.did, vote); err != nil {
			t.Fatal(err)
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
	return *s
}

// The keys survive the way every node reads an election (DAG node, then its
// database), and an election without them keeps its CID.
func TestVotes_ElectionRoundTrip(t *testing.T) {
	_, el := posterCommittee(t, 22)
	keyed := withKeys(el, voteKeys(t, 4))
	encode := func(e elections.ElectionResult) (cid.Cid, elections.ElectionData) {
		d := elections.ElectionData{ElectionCommonInfo: e.ElectionCommonInfo, ElectionDataInfo: e.ElectionDataInfo}
		n, err := d.Node()
		if err != nil {
			t.Fatal(err)
		}
		j, err := n.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		var back elections.ElectionData
		if err := json.Unmarshal(j, &back); err != nil {
			t.Fatal(err)
		}
		return n.Cid(), back
	}
	a, _ := encode(el)
	b, back := encode(keyed)
	if a == b {
		t.Fatal("the keys are not part of what the committee signs")
	}
	for i, m := range back.Members {
		if m.GatewayKey != keyed.Members[i].GatewayKey || m.GatewayKey == "" {
			t.Fatalf("member %d: key %q", i, m.GatewayKey)
		}
	}
}

func TestVotes_KeyCommitment(t *testing.T) {
	const pub = "037c8b7caf4cbfd635e2364d7761a69ff63686e9d521608ddf4594d2e21c135a04"
	keys, other := voteKeys(t, 4), voteKeys(t, 4)
	for _, c := range []struct {
		name    string
		version uint64
		listed  bool
		signed  []*hivego.KeyPair
		ok      bool
	}{
		{"0.21, as today", 21, false, nil, true},
		{"0.22, committee elected before it", 22, false, nil, true},
		{"0.22, both signatures", 22, true, keys, true},
		{"0.22, BLS alone", 22, true, nil, false},
		{"0.22, other keys", 22, true, other, false},
	} {
		te := newTestEnv()
		ms, el := posterCommittee(t, c.version)
		if c.listed {
			el = withKeys(el, keys)
		}
		te.ElectionDb.ElectionsByHeight[1] = el
		te.ElectionDb.Elections[5] = &el
		te.TssKeys.Keys["vsc1bridge-primary"] = tss_db.TssKey{Id: "vsc1bridge-primary", Status: tss_db.TssKeyCreated, Algo: tss_db.EcdsaType, Epochs: 365}
		te.Reader.LastBlock = 999
		sc := kgCommitment(t, ms, "keygen-500-0-vsc1bridge-primary", pub, 990, 5)
		data, _ := common.EncodeDagCbor(sc.BaseCommitment)
		h, err := common.HashBytes(data, multicodec.DagCbor)
		if err != nil {
			t.Fatal(err)
		}
		p := votePost(t, ms, el, c.signed, h)
		sc.Signature, sc.BitSet = p.Signature, p.BitVector
		b, _ := json.Marshal([]any{sc})
		te.Creator.CustomJson(stateEngine.MockJson{RequiredAuths: []string{"w1"}, Id: "vsc.tss_commitment", Json: string(b)})
		te.processAndWait()
		got := te.TssKeys.Keys["vsc1bridge-primary"].Status == tss_db.TssKeyActive
		t.Logf("RESULT commitment, %s: accepted=%v", c.name, got)
		if got != c.ok {
			t.Errorf("%s: want accepted=%v", c.name, c.ok)
		}
	}
}

// A key result names the height whose committee judges it. Once the committee in
// office lists second keys, one that a committee without them judges is refused.
func TestVotes_KeyCommitmentAfterTheChange(t *testing.T) {
	const pub = "037c8b7caf4cbfd635e2364d7761a69ff63686e9d521608ddf4594d2e21c135a04"
	keys := voteKeys(t, 4)
	for _, c := range []struct {
		name   string
		since  uint64 // block of the newer election, the result lands in block 1000
		listed bool   // the newer election lists second keys
		height uint64 // named by the result
		signed []*hivego.KeyPair
		ok     bool
	}{
		{"same committee", 1100, true, 990, nil, true},
		{"newer committee without keys", 995, false, 990, nil, true},
		{"newer committee with keys", 995, true, 990, nil, false},
		{"newer committee with keys, last height before it", 995, true, 995, nil, false},
		{"newer committee with keys, its own height", 995, true, 996, keys, true},
		{"newer committee with keys, in office from the next block", 1000, true, 990, nil, true},
	} {
		te := newTestEnv()
		ms, el := posterCommittee(t, 22)
		newer := el
		if c.listed {
			newer = withKeys(el, keys)
		}
		newer.Epoch, newer.BlockHeight = 6, c.since
		te.ElectionDb.ElectionsByHeight[1], te.ElectionDb.Elections[5] = el, &el
		te.ElectionDb.ElectionsByHeight[c.since+1], te.ElectionDb.Elections[6] = newer, &newer // as in TestVotes_BlockAroundAnElection
		te.TssKeys.Keys["vsc1bridge-primary"] = tss_db.TssKey{Id: "vsc1bridge-primary", Status: tss_db.TssKeyCreated, Algo: tss_db.EcdsaType, Epochs: 365}
		te.Reader.LastBlock = 999
		sc := kgCommitment(t, ms, "keygen-500-0-vsc1bridge-primary", pub, c.height, 5)
		data, _ := common.EncodeDagCbor(sc.BaseCommitment)
		h, err := common.HashBytes(data, multicodec.DagCbor)
		if err != nil {
			t.Fatal(err)
		}
		p := votePost(t, ms, el, c.signed, h)
		sc.Signature, sc.BitSet = p.Signature, p.BitVector
		b, _ := json.Marshal([]any{sc})
		te.Creator.CustomJson(stateEngine.MockJson{RequiredAuths: []string{"w1"}, Id: "vsc.tss_commitment", Json: string(b)})
		te.processAndWait()
		if got := te.TssKeys.Keys["vsc1bridge-primary"].Status == tss_db.TssKeyActive; got != c.ok {
			t.Errorf("%s: accepted=%v, want %v", c.name, got, c.ok)
		}
	}
}

// A block is checked with the keys its signers had at the slot, wherever a new
// election lands; one that confirms late is stale.
func TestVotes_BlockAroundAnElection(t *testing.T) {
	da := cbStartDA(t)
	cbornode.RegisterCborType(vscBlocks.VscHeader{}.Headers) // the block producer does this
	cbornode.RegisterCborType(vscBlocks.VscHeader{})
	const slot = 1000
	ms, plain := posterCommittee(t, 22)
	oldKeys, newKeys := voteKeys(t, 4), voteKeys(t, 4)
	for _, before := range []struct {
		name  string
		el    elections.ElectionResult
		sign  []*hivego.KeyPair
		stays [2]int // seats the next committee keeps
	}{
		{"first election with keys", plain, nil, [2]int{0, 4}},
		{"first election with keys, last member left", plain, nil, [2]int{0, 3}},
		{"members changed their key", withKeys(plain, oldKeys), oldKeys, [2]int{0, 4}},
		{"members changed their key, last member left", withKeys(plain, oldKeys), oldKeys, [2]int{0, 3}},
		{"members changed their key, first member left", withKeys(plain, oldKeys), oldKeys, [2]int{1, 4}},
	} {
		from, to := before.stays[0], before.stays[1]
		for _, landed := range []uint64{slot - 20, slot - 1, slot, slot + 1, slot + 5} {
			te := cbEnvWithDA(da)
			first, second := before.el, withKeys(plain, newKeys)
			first.BlockHeight, second.BlockHeight, second.Epoch = 1, landed, 6
			second.Members, second.Weights = second.Members[from:to], second.Weights[from:to]
			te.ElectionDb.ElectionsByHeight[1] = first
			// The database answers with an election from the block after it on; the
			// mock from its key on.
			te.ElectionDb.ElectionsByHeight[landed+1] = second

			body, err := da.PutObject(map[string]any{"x": 1})
			if err != nil {
				t.Fatal(err)
			}
			mr := "root"
			var tx stateEngine.TxProposeBlock
			tx.SignedBlock.Type, tx.SignedBlock.Version = "vsc-bh", "0.1"
			tx.SignedBlock.Headers.Br = [2]int{slot - 10, slot}
			tx.SignedBlock.MerkleRoot, tx.SignedBlock.Block = &mr, body.String()
			hdr := vscBlocks.VscHeader{Type: "vsc-bh", Version: "0.1", MerkleRoot: &mr, Block: *body}
			hdr.Headers.Br = tx.SignedBlock.Headers.Br
			h, err := da.HashObject(hdr)
			if err != nil {
				t.Fatal(err)
			}
			atSlot, _ := te.ElectionDb.GetElectionByHeight(slot)
			sign, signers := before.sign, ms
			if atSlot.Epoch == 6 {
				sign, signers = newKeys[from:to], ms[from:to]
			}
			tx.SignedBlock.Signature = votePost(t, signers, atSlot, sign, *h)
			for _, c := range []struct {
				at   uint64
				want stateEngine.BlockValidationKind
			}{{slot + 6, stateEngine.BlockValid}, {slot + 12, stateEngine.BlockStale}} {
				tx.Self.BlockHeight, tx.Signers = c.at, nil
				out := tx.ValidateDetailed(te.SE)
				t.Logf("RESULT %s, election at slot%+d, confirmed at slot+%d: kind=%v %s", before.name, int64(landed)-slot, c.at-slot, out.Kind, out.Reason)
				if out.Kind != c.want {
					t.Errorf("want kind %v", c.want)
				}
				if out.Kind == stateEngine.BlockValid && (tx.Epoch != atSlot.Epoch || len(tx.Signers) != len(signers)) {
					t.Errorf("counted for epoch %d with signers %v, signed by the committee of epoch %d", tx.Epoch, tx.Signers, atSlot.Epoch)
				}
			}
		}
	}
}

func TestVotes_Election(t *testing.T) {
	da := cbStartDA(t)
	keys, other := voteKeys(t, 4), voteKeys(t, 4)
	for _, c := range []struct {
		name   string
		listed bool
		signed []*hivego.KeyPair
		ok     bool
	}{
		{"committee elected before 0.22", false, nil, true},
		{"both signatures", true, keys, true},
		{"BLS alone", true, nil, false},
		{"other keys", true, other, false},
	} {
		te := cbEnvWithDA(da)
		ms, el := posterCommittee(t, 22)
		if c.listed {
			el = withKeys(el, keys)
		}
		el.BlockHeight, el.NetId, el.Epoch = 1, "vsc-mocknet", 0
		te.ElectionDb.ElectionsByHeight[1] = el
		te.ElectionDb.Elections[0] = &el
		te.Reader.LastBlock = 999
		var stored *elections.ElectionResult
		te.ElectionDb.OnStore = func(e elections.ElectionResult) { stored = &e }
		next := withKeys(el, other)
		n, err := elections.ElectionData{ElectionCommonInfo: elections.ElectionCommonInfo{Epoch: 1, NetId: "vsc-mocknet", Type: "initial"},
			ElectionDataInfo: next.ElectionDataInfo}.Node()
		if err != nil {
			t.Fatal(err)
		}
		var obj map[string]any
		j, _ := n.MarshalJSON()
		if err := json.Unmarshal(j, &obj); err != nil {
			t.Fatal(err)
		}
		body, err := da.PutObject(obj)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := common.EncodeDagCbor(map[string]any{"__t": "approve_election", "data": body.String(), "epoch": uint64(1), "net_id": "vsc-mocknet", "type": "initial"})
		h, err := common.HashBytes(data, multicodec.DagCbor)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(map[string]any{"data": body.String(), "epoch": 1, "net_id": "vsc-mocknet", "type": "initial", "signature": votePost(t, ms, el, c.signed, h)})
		te.Creator.CustomJson(stateEngine.MockJson{RequiredAuths: []string{"w1"}, Id: "vsc.election_result", Json: string(b)})
		te.processAndWait()
		t.Logf("RESULT election, %s: accepted=%v", c.name, stored != nil)
		if (stored != nil) != c.ok {
			t.Errorf("%s: want accepted=%v", c.name, c.ok)
		}
		// What the node stores is what the next votes are checked with.
		if stored != nil {
			for i, m := range stored.Members {
				if m.GatewayKey != *other[i].GetPublicKeyString() {
					t.Errorf("%s: stored member %d without its key", c.name, i)
				}
			}
		}
	}
}

func TestVotes_StorageProof(t *testing.T) {
	keys, other := voteKeys(t, 4), voteKeys(t, 4)
	ms, plain := posterCommittee(t, 22)
	keyed := withKeys(plain, keys)
	data, _ := common.EncodeDagCbor(map[string]any{"code": 1})
	code, err := common.HashBytes(data, multicodec.Raw)
	if err != nil {
		t.Fatal(err)
	}
	sconf := systemconfig.MocknetConfig()
	for _, c := range []struct {
		name   string
		el     elections.ElectionResult
		signed []*hivego.KeyPair
		ok     bool
	}{
		{"committee elected before 0.22", plain, nil, true},
		{"both signatures", keyed, keys, true},
		{"BLS alone", keyed, nil, false},
		{"other keys", keyed, other, false},
	} {
		proof := stateEngine.StorageProof{Hash: code.String(), Signature: votePost(t, ms, c.el, c.signed, code)}
		got := proof.Verify(c.el, sconf)
		t.Logf("RESULT storage proof, %s: accepted=%v", c.name, got)
		if got != c.ok {
			t.Errorf("%s: want accepted=%v", c.name, c.ok)
		}
	}
}
