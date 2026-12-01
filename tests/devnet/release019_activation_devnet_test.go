package devnet

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

// Release 0.19.0 on a live network, the way mainnet gets it: the floor stands at
// 0.18 (mainnet's line), contracts are deployed and called, a witness proposes
// 0.19, the floor rises at the next election, and the same calls run again.
// Every node must agree on every outcome, before and after.
//
// What 0.19.0 changes, and what this checks of each:
//   - wasm admission guard (row 5c): a working contract that uses one SIMD
//     instruction runs at 0.18 and is refused with wasm_guard_refused at 0.19,
//     on chain and in the dry run;
//   - per-transaction compute budget (row 4): one call needing ~1.5x the budget
//     and a call tree of 4 nested calls needing ~2x run to the end at 0.18 and
//     stop with gas_limit_hit at 0.19, charged about the budget; a call under
//     the budget is unchanged;
//   - nothing else moves: a TSS key created through a contract after the switch
//     is generated; elections and reshares carry on.
//
// Every node takes Hive blocks from two providers, drone and the plain hived
// (which serves blocks but no account history; "drone:9000/" is the same
// provider as "drone:9000" and is folded into it), so every Magi-op batch goes
// through the 0.19 cross-check on a live chain.
//
//	DEVNET_PREPARAMS_DIR=$HOME/.cache/magi-devnet-preparams DEVNET_FASTBLOCKS=1 \
//	  PATH=$HOME/tinygo/bin:$PATH go test -v -run '^TestRelease019ActivationDevnet$' -timeout 120m ./tests/devnet/
func TestRelease019ActivationDevnet(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping devnet integration test in short mode")
	}
	probeWasm := buildBudgetProbe(t)
	simdWasm := filepath.Join(t.TempDir(), "simd.wasm")
	if err := os.WriteFile(simdWasm, simdContract, 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := tssTestConfig()
	cfg.Nodes = 4
	cfg.GenesisNode = 4     // genesis = last node (DefaultConfig invariant)
	cfg.SkipFunding = false // witness HBD on L2: RC well above what the over-budget calls need
	cp := cfg.SysConfigOverrides.ConsensusParams
	cp.ConsensusVersionFloorMajor = 0
	cp.ConsensusVersionFloorConsensus = 18
	cp.ConsensusVersionFloorEpoch = 1
	if cfg.MagiEnv == nil {
		cfg.MagiEnv = map[string]string{}
	}
	cfg.MagiEnv["HIVE_API"] = "http://drone:9000,http://drone:9000/,http://haf:8091"
	d, ctx := startDevnetNoKey(t, cfg, 110*time.Minute)
	t.Cleanup(func() {
		if t.Failed() {
			tssDumpLogs(t, d, cfg.Nodes, "H4|wasm admission|cost limit|consensus|panic")
		}
	})

	if err := pollAllNodes(cfg.Nodes, 10*time.Minute, func(n int) bool {
		line, _, _, err := d.ConsensusInfo(ctx, n)
		return err == nil && line == "0.18"
	}); err != nil {
		t.Fatalf("the network never stood at 0.18: %v", err)
	}
	t.Log("[019] floor at 0.18 on every node")

	deploy := func(path, name string) string {
		id, err := d.DeployContract(ctx, ContractDeployOpts{WasmPath: path, Name: name, DeployerNode: 4, GQLNode: 1})
		if err != nil {
			t.Fatalf("deploying %s: %v", name, err)
		}
		return id
	}
	probeA := deploy(probeWasm, "budget-probe-a")
	probeB := deploy(probeWasm, "budget-probe-b")
	simd := deploy(simdWasm, "simd-probe")
	callTssWasm, err := BuildCallTssContract(ctx)
	if err != nil {
		t.Fatalf("building call-tss: %v", err)
	}
	callTss := deploy(callTssWasm, "call-tss")
	t.Logf("[019] deployed probe A %s, probe B %s, SIMD %s, call-tss %s", probeA, probeB, simd, callTss)

	nested := fmt.Sprintf("%s,spin,%d,%d", probeB, nestedSpin, nestedN)
	type call struct {
		name, contract, action, payload string
		caller, rc                      int
	}
	// Funded witnesses; the calls are still spread over payers so no call can be
	// stopped by its payer's RC instead of the rule under test.
	before := []call{
		{"one call ~1.5x the budget", probeA, "spin", fmt.Sprint(spinOver), 1, 9_000},
		{"4 nested calls ~2x the budget", probeA, "relayLoop", nested, 2, 9_000},
		{"a call under the budget", probeA, "spin", fmt.Sprint(spinUnder), 3, 9_000},
		{"the SIMD contract", simd, "main", "x", 3, 1_000},
	}
	after := []call{
		{"one call ~1.5x the budget", probeA, "spin", fmt.Sprint(spinOver), 3, 6_000},
		{"4 nested calls ~2x the budget", probeA, "relayLoop", nested, 4, 6_000},
		{"a call under the budget", probeA, "spin", fmt.Sprint(spinUnder), 1, 3_000},
		{"the SIMD contract", simd, "main", "x", 1, 1_000},
	}
	run := func(phase string, cs []call) map[string]callOutcome {
		out := map[string]callOutcome{}
		for _, c := range cs {
			sim := simulateEverywhere(t, d, ctx, c.caller, c.contract, c.action, c.payload, c.rc)
			o := callEverywhere(t, d, ctx, c.caller, c.contract, c.action, c.payload, c.rc)
			t.Logf("[019] %s, %s: chain ok=%v err=%q (%s) | dry run ok=%v err=%q rc=%d", phase, c.name, o.Ok, o.Err, o.ErrMsg, sim.Ok, sim.Err, sim.Rc)
			if sim.Ok != o.Ok || sim.Err != o.Err {
				t.Errorf("%s, %s: dry run (ok=%v %q) and chain (ok=%v %q) differ", phase, c.name, sim.Ok, sim.Err, o.Ok, o.Err)
			}
			o.Rc = sim.Rc
			out[c.name] = o
		}
		return out
	}

	pre := run("0.18", before)
	for name, o := range pre {
		if !o.Ok {
			t.Errorf("0.18, %s: failed (%q %s); below 0.19 nothing may change", name, o.Err, o.ErrMsg)
		}
	}
	if rc := pre["one call ~1.5x the budget"].Rc; rc < 4_000 {
		t.Errorf("setup: at 0.18 the over-budget call used only %d RC; it must exceed the budget (3,000 RC) clearly", rc)
	}

	cur, err := d.currentEpoch(ctx, 1)
	if err != nil || cur == 0 {
		t.Fatalf("current epoch: %d %v", cur, err)
	}
	if _, err := d.proposeConsensusVersion(1, 0, 19, cur+1); err != nil {
		t.Fatalf("proposing 0.19: %v", err)
	}
	t.Logf("[019] proposed 0.19.0 at epoch %d for epoch %d", cur, cur+1)
	if err := pollAllNodes(cfg.Nodes, 15*time.Minute, func(n int) bool {
		line, _, _, err := d.ConsensusInfo(ctx, n)
		return err == nil && line == "0.19"
	}); err != nil {
		t.Fatalf("the floor never rose to 0.19 on every node: %v", err)
	}
	t.Log("[019] floor at 0.19 on every node")

	// From 0.19 a contract's code must be the CID its storage proof signed
	// (CONTRACT-CODE-UNBOUND-HALT-1): the official deployer still deploys, and
	// the new contract runs.
	probe019 := deploy(probeWasm, "budget-probe-019")
	if o := callEverywhere(t, d, ctx, 2, probe019, "spin", fmt.Sprint(spinUnder), 3_000); !o.Ok {
		t.Fatalf("0.19: a contract deployed by the official deployer after the switch failed its first call: %+v", o)
	}
	t.Logf("[019] deployed and called %s at 0.19", probe019)

	post := run("0.19", after)
	for _, name := range []string{"one call ~1.5x the budget", "4 nested calls ~2x the budget"} {
		o := post[name]
		if o.Ok || o.Err != "gas_limit_hit" {
			t.Errorf("0.19, %s: ok=%v err=%q, want gas_limit_hit", name, o.Ok, o.Err)
		}
		if o.Rc > 3_200 {
			t.Errorf("0.19, %s: charged %d RC, want about the budget's 3,000", name, o.Rc)
		}
	}
	if o := post["a call under the budget"]; !o.Ok || o.Rc != pre["a call under the budget"].Rc {
		t.Errorf("0.19, a call under the budget changed: 0.18 %+v, 0.19 %+v", pre["a call under the budget"], o)
	}
	if o := post["the SIMD contract"]; o.Ok || o.Err != "wasm_guard_refused" {
		t.Errorf("0.19, the SIMD contract: ok=%v err=%q, want wasm_guard_refused", o.Ok, o.Err)
	}

	// TSS through a contract after the switch: the budget leaves host calls alone.
	if _, err := d.CallContract(ctx, 4, callTss, "tssCreate", `{"key_name":"k019","epochs":10}`); err != nil {
		t.Fatalf("tssCreate: %v", err)
	}
	if _, err := d.WaitForTssKey(ctx, 1, bson.M{"id": callTss + "-k019"}, 5*time.Minute); err != nil {
		t.Fatalf("tssCreate at 0.19 recorded no key: %v", err)
	}
	keygen, err := d.WaitForCommitment(ctx, 1, bson.M{"key_id": callTss + "-k019", "type": "keygen"}, 15*time.Minute)
	if err != nil {
		t.Fatalf("a TSS key created through a contract at 0.19 was not generated: %v", err)
	}
	if _, err := d.WaitForCommitment(ctx, 1, bson.M{"key_id": callTss + "-k019", "type": "reshare", "block_height": bson.M{"$gt": keygen.BlockHeight}}, 20*time.Minute); err != nil {
		t.Fatalf("the 0.19 key was never reshared: %v", err)
	}
	t.Log("[019] TSS key created through a contract at 0.19: generated and reshared")
}

// simdContract is a working contract (memory, alloc, main) whose main executes
// one SIMD instruction (v128.const 0; drop) and returns nothing. WasmEdge
// 0.13.4 runs it; the 0.19 admission guard refuses it.
var simdContract = []byte("\x00asm\x01\x00\x00\x00" +
	"\x01\x06\x01\x60\x01\x7f\x01\x7f" + // type 0: (i32) -> i32
	"\x03\x03\x02\x00\x00" + // two functions of type 0
	"\x05\x03\x01\x00\x01" + // one memory, 1 page
	"\x07\x19\x03" + "\x06memory\x02\x00" + "\x05alloc\x00\x00" + "\x04main\x00\x01" +
	"\x0a\x1e\x02" + "\x04\x00\x41\x10\x0b" + // alloc: i32.const 16
	"\x17\x00\xfd\x0c" + strings.Repeat("\x00", 16) + "\x1a\x41\x00\x0b") // main: v128.const 0, drop, i32.const 0

// Spin sizes from the e2e calibration (TestComputeBudget_NestedLoopIsBoundedFrom019:
// one spin iteration ~17 instruction cost), so the 0.19 budget
// (params.MAX_TX_INSTR_COST = 300M, 3,000 RC) is ~17.6M iterations.
const (
	spinOver   = 26_000_000 // ~1.5x the budget
	spinUnder  = 5_000_000  // ~0.3x
	nestedSpin = 8_800_000  // ~0.5x each ...
	nestedN    = 4          // ... four nested: ~2x in one call tree
)

// buildBudgetProbe builds the e2e test contract (spin, relayLoop) with TinyGo.
func buildBudgetProbe(t *testing.T) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "probe.wasm")
	cmd := exec.Command("tinygo", "build", "-no-debug", "-gc=custom", "-scheduler=none", "-panic=trap", "-target=wasm-unknown", "-o", out, ".")
	cmd.Dir = filepath.Join(findSourceRoot(), "modules", "wasm", "e2e", "go_wasm")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the probe contract (tinygo on PATH?): %v\n%s", err, b)
	}
	return out
}

type callOutcome struct {
	Ok     bool
	Err    string
	ErrMsg string
	Rc     int64
}

// contractOutcome reads one transaction's contract result from a node's database.
func (d *Devnet) contractOutcome(ctx context.Context, node int, txId string) (callOutcome, bool, error) {
	client, err := d.mongoClient(ctx)
	if err != nil {
		return callOutcome{}, false, err
	}
	defer client.Disconnect(ctx)
	var doc struct {
		Inputs  []string `bson:"inputs"`
		Results []struct {
			Ok     bool   `bson:"ok"`
			Err    string `bson:"err"`
			ErrMsg string `bson:"errMsg"`
		} `bson:"results"`
	}
	err = client.Database(d.nodeDbName(node)).Collection("contract_state").
		FindOne(ctx, bson.M{"inputs": bson.M{"$regex": "^" + regexp.QuoteMeta(txId)}}).Decode(&doc)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return callOutcome{}, false, nil
	}
	if err != nil {
		return callOutcome{}, false, err
	}
	for i, in := range doc.Inputs {
		if strings.HasPrefix(in, txId) && i < len(doc.Results) {
			r := doc.Results[i]
			return callOutcome{Ok: r.Ok, Err: r.Err, ErrMsg: r.ErrMsg}, true, nil
		}
	}
	return callOutcome{}, false, fmt.Errorf("tx %s listed without a result", txId)
}

// callEverywhere broadcasts one contract call and returns its outcome once every
// node holds it, failing the test if any two nodes disagree.
func callEverywhere(t *testing.T, d *Devnet, ctx context.Context, caller int, contract, action, payload string, rcLimit int) callOutcome {
	t.Helper()
	tx, err := d.CallContractWithIntents(ctx, caller, contract, action, payload, nil, rcLimit)
	if err != nil {
		t.Fatalf("%s(%s): %v", action, payload, err)
	}
	got := map[int]callOutcome{}
	if err := pollAllNodes(d.cfg.Nodes, 5*time.Minute, func(n int) bool {
		if _, ok := got[n]; ok {
			return true
		}
		o, found, err := d.contractOutcome(ctx, n, tx)
		if err != nil || !found {
			return false
		}
		got[n] = o
		return true
	}); err != nil {
		t.Fatalf("%s(%s) tx %s: no result on every node: %v (have %+v)", action, payload, tx, err, got)
	}
	for n := 2; n <= d.cfg.Nodes; n++ {
		if got[n] != got[1] {
			t.Fatalf("%s(%s) tx %s: nodes disagree: magi-1 %+v, magi-%d %+v", action, payload, tx, got[1], n, got[n])
		}
	}
	return got[1]
}

// simulateEverywhere dry-runs one call on every node (the dry run applies the
// same consensus gates as the chain) and requires the nodes to agree.
func simulateEverywhere(t *testing.T, d *Devnet, ctx context.Context, caller int, contract, action, payload string, rcLimit int) callOutcome {
	t.Helper()
	var first callOutcome
	for n := 1; n <= d.cfg.Nodes; n++ {
		var out struct {
			Sim []struct {
				Success bool    `json:"success"`
				Err     *string `json:"err"`
				ErrMsg  *string `json:"err_msg"`
				RcUsed  int64   `json:"rc_used"`
			} `json:"simulateContractCalls"`
		}
		err := d.gqlQuery(ctx, n, `query($i: SimulateContractCallsInput!){ simulateContractCalls(input: $i){ success err err_msg rc_used } }`,
			map[string]any{"i": map[string]any{
				"tx_id":          fmt.Sprintf("r019-dry-%s-%s-%d", action, payload, n),
				"required_auths": []string{"hive:" + d.witnessAccount(caller)},
				"calls": []map[string]any{{
					"contract_id": contract, "action": action, "payload": payload, "rc_limit": rcLimit,
				}},
			}}, &out)
		if err != nil || len(out.Sim) != 1 {
			t.Fatalf("dry run %s(%s) on magi-%d: %v (%d results)", action, payload, n, err, len(out.Sim))
		}
		o := callOutcome{Ok: out.Sim[0].Success, Rc: out.Sim[0].RcUsed}
		if out.Sim[0].Err != nil {
			o.Err = *out.Sim[0].Err
		}
		if out.Sim[0].ErrMsg != nil {
			o.ErrMsg = *out.Sim[0].ErrMsg
		}
		if n == 1 {
			first = o
		} else if o.Ok != first.Ok || o.Err != first.Err {
			t.Fatalf("dry run %s(%s): magi-1 %+v, magi-%d %+v", action, payload, first, n, o)
		}
	}
	return first
}
