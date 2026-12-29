package state_engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"vsc-node/lib/datalayer"
	"vsc-node/lib/dids"
	"vsc-node/lib/test_utils"
	"vsc-node/modules/aggregate"
	"vsc-node/modules/common"
	"vsc-node/modules/common/common_types"
	systemconfig "vsc-node/modules/common/system-config"
	"vsc-node/modules/db/vsc/contracts"
	"vsc-node/modules/db/vsc/elections"
	"vsc-node/modules/db/vsc/hive_blocks"
	ledgerDb "vsc-node/modules/db/vsc/ledger"
	rcDb "vsc-node/modules/db/vsc/rcs"
	"vsc-node/modules/db/vsc/transactions"
	tss_db "vsc-node/modules/db/vsc/tss"
	vscBlocks "vsc-node/modules/db/vsc/vsc_blocks"
	"vsc-node/modules/db/vsc/witnesses"
	p2pInterface "vsc-node/modules/p2p"
	stateEngine "vsc-node/modules/state-processing"
	wasm_runtime "vsc-node/modules/wasm/runtime"

	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multicodec"
	mh "github.com/multiformats/go-multihash"
	"github.com/vsc-eco/hivego"
)

func cbStartDA(t *testing.T) *datalayer.DataLayer {
	t.Helper()
	identityConfig, p2pConfig := common.NewIdentityConfig(), p2pInterface.NewConfig()
	sconf := systemconfig.MocknetConfig()
	p2p := p2pInterface.New(witnesses.NewEmptyWitnesses(), p2pConfig, identityConfig, sconf, nil)
	da := datalayer.New(p2p)
	agg := aggregate.New([]aggregate.Plugin{identityConfig, p2pConfig, p2p, da})
	if err := agg.Init(); err != nil {
		t.Fatalf("init datalayer: %v", err)
	}
	if _, err := agg.Start().Await(context.Background()); err != nil {
		t.Fatalf("start datalayer: %v", err)
	}
	t.Cleanup(func() { _ = agg.Stop() })
	return da
}

// cbEnvWithDA is newTestEnvWithConsensus with a real data layer.
func cbEnvWithDA(da *datalayer.DataLayer) *testEnv {
	sconf := systemconfig.MocknetConfig()
	witnessesDb := &test_utils.MockWitnessDb{ByAccount: make(map[string]*witnesses.Witness), ByPeerId: make(map[string][]witnesses.Witness)}
	electionDb := &test_utils.MockElectionDb{Elections: make(map[uint64]*elections.ElectionResult), ElectionsByHeight: make(map[uint64]elections.ElectionResult)}
	contractDb := &test_utils.MockContractDb{Contracts: make(map[string]contracts.Contract)}
	contractState := &test_utils.MockContractStateDb{Outputs: make(map[string]contracts.ContractOutput)}
	txDb := &test_utils.MockTxDb{Records: make(map[string]transactions.TransactionRecord)}
	ledgerDbImpl := &test_utils.MockLedgerDb{LedgerRecords: make(map[string][]ledgerDb.LedgerRecord)}
	balanceDb := &test_utils.MockBalanceDb{BalanceRecords: make(map[string][]ledgerDb.BalanceRecord)}
	interestClaims := &test_utils.MockInterestClaimsDb{}
	vscBlocksDb := &test_utils.MockVscBlocksDb{Blocks: make([]vscBlocks.VscHeaderRecord, 0)}
	actionsDb := &test_utils.MockActionsDb{Actions: make(map[string]ledgerDb.ActionRecord)}
	mockRcDb := &test_utils.MockRcDb{Records: make(map[string][]rcDb.RcRecord)}
	nonceDb := &test_utils.MockNonceDb{Nonces: make(map[string]uint64)}
	tssKeys := &test_utils.MockTssKeysDb{Keys: make(map[string]tss_db.TssKey)}
	tssCommitments := &test_utils.MockTssCommitmentsDb{Commitments: make(map[string]tss_db.TssCommitment)}
	tssRequests := &test_utils.MockTssRequestsDb{Requests: make(map[string]tss_db.TssRequest)}
	poaSeats := test_utils.NewMockPoaSeatsDb()
	se := stateEngine.New(
		sconf, da,
		witnessesDb, electionDb, contractDb, contractState,
		txDb, ledgerDbImpl, balanceDb, nil,
		interestClaims, vscBlocksDb, actionsDb, mockRcDb, nonceDb,
		tssKeys, tssCommitments, tssRequests,
		nil, poaSeats, nil, nil, nil, nil,
	)
	mockReader := stateEngine.NewMockReader()
	mockReader.ProcessFunction = func(block hive_blocks.HiveBlock, headHeight *uint64) {
		se.ProcessBlock(block)
	}
	return &testEnv{
		SE: se, Reader: mockReader, Creator: stateEngine.NewMockCreator(mockReader),
		WitnessDb: witnessesDb, ElectionDb: electionDb, ContractDb: contractDb, ContractState: contractState,
		TxDb: txDb, LedgerDb: ledgerDbImpl, BalanceDb: balanceDb, InterestClaims: interestClaims,
		VscBlocksDb: vscBlocksDb, ActionsDb: actionsDb, RcDb: mockRcDb, NonceDb: nonceDb,
		TssKeys: tssKeys, TssCommitments: tssCommitments, TssRequests: tssRequests, PoaSeats: poaSeats,
	}
}

func cbRawCid(t *testing.T, b []byte) cid.Cid {
	t.Helper()
	c, err := cid.Prefix{Version: 1, Codec: uint64(multicodec.Raw), MhType: mh.SHA2_256, MhLength: -1}.Sum(b)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// cbProof is what the DA servers of the election hand any requester for data
// d: every member's BLS signature over the raw CID of d.
func cbProof(t *testing.T, ms []kgMember, d cid.Cid) stateEngine.StorageProof {
	t.Helper()
	keys := make([]dids.BlsDID, len(ms))
	for i, m := range ms {
		keys[i] = m.did
	}
	circ, err := dids.NewBlsCircuitGenerator(keys).Generate(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		prov, _ := dids.NewBlsProvider(m.priv)
		sig, err := prov.Sign(d)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := circ.AddAndVerify(m.did, sig); !ok || err != nil {
			t.Fatalf("member signature: %v %v", ok, err)
		}
	}
	final, err := circ.Finalize()
	if err != nil {
		t.Fatal(err)
	}
	ser, err := final.Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return stateEngine.StorageProof{Hash: d.String(), Signature: *ser}
}

func cbDeploy(te *testEnv, code string, sp stateEngine.StorageProof, txId string) {
	j, _ := json.Marshal(stateEngine.TxCreateContract{
		NetId: "vsc-mocknet", Name: "cb", Code: code, Runtime: wasm_runtime.Go,
		Owner: "hive:alice", Description: "cb", StorageProof: sp,
	})
	te.Creator.BroadcastOps([]hivego.Operation{
		{Type: "custom_json", Value: map[string]interface{}{
			"id": "vsc.create_contract", "json": string(j),
			"required_auths": []string{"alice"}, "required_posting_auths": []string{},
		}},
		{Type: "transfer", Value: map[string]interface{}{
			"from": "alice", "to": "vsc.gateway",
			"amount": map[string]interface{}{"amount": "10000", "nai": "@@000000013", "precision": 3},
			"memo":   "contract_deployment",
		}},
	}, txId)
	te.processAndWait()
}

func cbContractWithCode(te *testEnv, code string) (string, bool) {
	for id, c := range te.ContractDb.Contracts {
		if c.Code == code {
			return id, true
		}
	}
	return "", false
}

// CONTRACT-CODE-UNBOUND-HALT-1 (R1b row 18, 0.19.0): vsc.create_contract and a
// code-changing vsc.update_contract verified the storage proof but never
// compared its CID with the contract's code. A contract could point at code
// nobody holds; its first call left every node waiting in DataLayer.Get with
// no deadline (transactions.go, Background ctx). From 0.19.0 the code must be
// the CID the proof signed. Below 0.19.0 nothing changes (the A arm).
func TestContractCodeMustBeTheProvenCid(t *testing.T) {
	da := cbStartDA(t)
	signed := []byte("0.19: bytes the DA servers stored and signed")
	if _, err := da.PutRaw(signed, common_types.PutRawOptions{Pin: true}); err != nil {
		t.Fatal(err)
	}
	signedCid := cbRawCid(t, signed)
	unheld := cbRawCid(t, []byte("0.19: bytes nobody ever stored")).String()

	for _, tc := range []struct {
		consensus uint64
		unbound   bool // the unbound create and update are accepted
	}{{18, true}, {19, false}} {
		te := cbEnvWithDA(da)
		ms := kgMembers(t, 4)
		members := make([]elections.ElectionMember, len(ms))
		for i, m := range ms {
			members[i] = elections.ElectionMember{Account: "w" + string(rune('1'+i)), Key: m.did.String()}
		}
		el := elections.ElectionResult{
			ElectionCommonInfo: elections.ElectionCommonInfo{Epoch: 1, NetId: "vsc-mocknet"},
			ElectionDataInfo:   elections.ElectionDataInfo{Members: members, Weights: []uint64{1, 1, 1, 1}, ProtocolVersion: tc.consensus},
			BlockHeight:        1,
			TotalWeight:        4,
		}
		te.ElectionDb.ElectionsByHeight[1] = el
		te.ElectionDb.Elections[1] = &el
		te.Reader.MineNullBlocks(2)
		sp := cbProof(t, ms, signedCid)

		// Honest create: code = the proof's CID. Accepted on both lines.
		cbDeploy(te, signedCid.String(), sp, fmt.Sprintf("cb-honest-%d", tc.consensus))
		honestId, ok := cbContractWithCode(te, signedCid.String())
		if !ok {
			t.Fatalf("0.%d: an honest contract (code = proof CID) was not registered", tc.consensus)
		}
		// Unbound create: the same proof, code nobody holds.
		cbDeploy(te, unheld, sp, fmt.Sprintf("cb-unbound-%d", tc.consensus))
		if _, got := cbContractWithCode(te, unheld); got != tc.unbound {
			t.Fatalf("0.%d: unbound create registered = %v, want %v", tc.consensus, got, tc.unbound)
		}
		// Unbound update of the honest contract's code.
		rt := wasm_runtime.Go
		j, _ := json.Marshal(stateEngine.TxUpdateContract{
			NetId: "vsc-mocknet", Id: honestId, Code: unheld, Runtime: &rt, StorageProof: &sp,
		})
		te.Creator.BroadcastOps([]hivego.Operation{
			{Type: "custom_json", Value: map[string]interface{}{
				"id": "vsc.update_contract", "json": string(j),
				"required_auths": []string{"alice"}, "required_posting_auths": []string{},
			}},
			{Type: "transfer", Value: map[string]interface{}{
				"from": "alice", "to": "vsc.gateway",
				"amount": map[string]interface{}{"amount": "10000", "nai": "@@000000013", "precision": 3},
				"memo":   "contract_deployment",
			}},
		}, fmt.Sprintf("cb-update-%d", tc.consensus))
		te.processAndWait()
		updated := te.ContractDb.Contracts[honestId].Code == unheld
		if updated != tc.unbound {
			t.Fatalf("0.%d: unbound code update applied = %v, want %v", tc.consensus, updated, tc.unbound)
		}
		t.Logf("0.%d: honest create ok; unbound create and update accepted = %v", tc.consensus, tc.unbound)
	}
}

// One storage proof is good for any number of deploys of the same code while its
// signers are in office, also when they are elected again. Services that hand out
// proofs for approved code (the Hive Engine migration) rely on it. After an election
// with other members it is refused.
func TestStorageProofDeploysTheSameCodeAgain(t *testing.T) {
	da := cbStartDA(t)
	code := []byte("0.21: a build that many people deploy")
	if _, err := da.PutRaw(code, common_types.PutRawOptions{Pin: true}); err != nil {
		t.Fatal(err)
	}
	c := cbRawCid(t, code)
	te := cbEnvWithDA(da)
	elect := func(epoch uint64, ms []kgMember) {
		height := te.Reader.LastBlock + 1
		members := make([]elections.ElectionMember, len(ms))
		for i, m := range ms {
			members[i] = elections.ElectionMember{Account: "w" + string(rune('1'+i)), Key: m.did.String()}
		}
		el := elections.ElectionResult{
			ElectionCommonInfo: elections.ElectionCommonInfo{Epoch: epoch, NetId: "vsc-mocknet"},
			ElectionDataInfo:   elections.ElectionDataInfo{Members: members, Weights: []uint64{1, 1, 1, 1}, ProtocolVersion: 21},
			BlockHeight:        height,
			TotalWeight:        4,
		}
		te.ElectionDb.ElectionsByHeight[height] = el
		te.ElectionDb.Elections[epoch] = &el
		te.Reader.MineNullBlocks(2)
	}
	all := kgMembers(t, 5) // the keys are the same on every call
	first, second := all[:4], all[1:]
	elect(1, first)
	proof := cbProof(t, first, c)
	for i := 1; i <= 3; i++ {
		if i == 3 {
			elect(2, first)
		}
		cbDeploy(te, c.String(), proof, fmt.Sprintf("again-%d", i))
		if n := len(te.ContractDb.Contracts); n != i {
			t.Fatalf("deploy %d with the same proof: %d contracts", i, n)
		}
	}
	elect(3, second)
	cbDeploy(te, c.String(), proof, "old-proof")
	if n := len(te.ContractDb.Contracts); n != 3 {
		t.Fatalf("a proof of members who left office was accepted: %d contracts", n)
	}
	cbDeploy(te, c.String(), cbProof(t, second, c), "new-proof")
	if n := len(te.ContractDb.Contracts); n != 4 {
		t.Fatalf("the new members' proof was refused: %d contracts", n)
	}
}

// The DAO's contracts moved to magi.dao on 24.12.2026, but the fee of every
// contract still went to vsc.dao. From 0.21.0 on it goes to magi.dao. A fee for
// something that was refused goes back to who paid it, as before.
func TestContractFeeGoesToMagiDaoFrom021(t *testing.T) {
	da := cbStartDA(t)
	first, second := []byte("fee: first build"), []byte("fee: second build")
	for _, b := range [][]byte{first, second} {
		if _, err := da.PutRaw(b, common_types.PutRawOptions{Pin: true}); err != nil {
			t.Fatal(err)
		}
	}
	a, b := cbRawCid(t, first), cbRawCid(t, second)
	te := cbEnvWithDA(da)
	ms := kgMembers(t, 4)
	got := func(who string) (sum int64) {
		for _, r := range te.LedgerDb.LedgerRecords[who] {
			if r.Asset == "hbd" {
				sum += r.Amount
			}
		}
		return sum
	}
	for i, step := range []struct {
		consensus        uint64
		vsc, magi, alice int64
	}{{20, 20_000, 0, 10_000}, {21, 20_000, 20_000, 20_000}} {
		epoch, height := uint64(i+1), te.Reader.LastBlock+1
		members := make([]elections.ElectionMember, len(ms))
		for i, m := range ms {
			members[i] = elections.ElectionMember{Account: "w" + string(rune('1'+i)), Key: m.did.String()}
		}
		el := elections.ElectionResult{
			ElectionCommonInfo: elections.ElectionCommonInfo{Epoch: epoch, NetId: "vsc-mocknet"},
			ElectionDataInfo:   elections.ElectionDataInfo{Members: members, Weights: []uint64{1, 1, 1, 1}, ProtocolVersion: step.consensus},
			BlockHeight:        height,
			TotalWeight:        4,
		}
		te.ElectionDb.ElectionsByHeight[height] = el
		te.ElectionDb.Elections[epoch] = &el
		te.Reader.MineNullBlocks(2)

		// A new contract, a code update of it, and a deploy with somebody else's proof.
		before := len(te.ContractDb.Contracts)
		cbDeploy(te, a.String(), cbProof(t, ms, a), fmt.Sprintf("fee-new-%d", step.consensus))
		id := common.ContractId(fmt.Sprintf("fee-new-%d", step.consensus), 0)
		if te.ContractDb.Contracts[id].Code != a.String() || len(te.ContractDb.Contracts) != before+1 {
			t.Fatalf("0.%d: the contract is not there", step.consensus)
		}
		rt, sp := wasm_runtime.Go, cbProof(t, ms, b)
		j, _ := json.Marshal(stateEngine.TxUpdateContract{NetId: "vsc-mocknet", Id: id, Code: b.String(), Runtime: &rt, StorageProof: &sp})
		te.Creator.BroadcastOps([]hivego.Operation{
			{Type: "custom_json", Value: map[string]interface{}{
				"id": "vsc.update_contract", "json": string(j),
				"required_auths": []string{"alice"}, "required_posting_auths": []string{},
			}},
			{Type: "transfer", Value: map[string]interface{}{
				"from": "alice", "to": "vsc.gateway",
				"amount": map[string]interface{}{"amount": "10000", "nai": "@@000000013", "precision": 3},
				"memo":   "contract_deployment",
			}},
		}, fmt.Sprintf("fee-update-%d", step.consensus))
		te.processAndWait()
		if te.ContractDb.Contracts[id].Code != b.String() {
			t.Fatalf("0.%d: the update did not count", step.consensus)
		}
		cbDeploy(te, b.String(), cbProof(t, ms, a), fmt.Sprintf("fee-refused-%d", step.consensus))
		if len(te.ContractDb.Contracts) != before+1 {
			t.Fatalf("0.%d: a deploy with the proof of other code was taken", step.consensus)
		}
		if v, m, back := got("hive:vsc.dao"), got("hive:magi.dao"), got("hive:alice"); v != step.vsc || m != step.magi || back != step.alice {
			t.Fatalf("0.%d: vsc.dao %d, magi.dao %d, back to alice %d, want %d, %d, %d", step.consensus, v, m, back, step.vsc, step.magi, step.alice)
		}
	}
}
