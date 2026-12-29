package devnet

// Multi-node devnet proof of consensus 0.21.0: contracts.info and the swap gate
// by approved pool build.
//
// Both rules are consensus. Before the line is active an upgraded node has to
// fail exactly like one that was never upgraded, or the fleet splits while it is
// being upgraded; from the line on every node has to give the same answer,
// also one that replays the chain years later.
//
//  1. A mixed fleet (SELF_LISTING_OLD on magi-4 and magi-5) at 0.20. The real
//     pool build is deployed by a stranger, listed nowhere: its swap is refused.
//     A contract that imports contracts.info does not run. Every node records
//     the same result, text included.
//  2. The old nodes are upgraded in place; 0.21 activates by proposal.
//  3. The stranger's pool trades, and contracts.info says so.
//  4. Its owner queues other code: contracts.info shows it before it runs, and
//     once it runs the pool can no longer trade.
//  5. magi-4 loses its database and replays everything, old-build blocks
//     included. It must reach the same results, which holds only if the answer
//     depends on the height of the call and not on what the database knows now.
//
//	SELF_LISTING_OLD=<a tree of the 0.20.0 release> DEX_WASM=<dex-contracts bin/dex.wasm> \
//	go test -v -run '^TestSelfListingDevnet$' -timeout 90m ./tests/devnet/

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"vsc-node/modules/common/params"
	systemconfig "vsc-node/modules/common/system-config"

	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// slOutcome is what one node recorded for one contract call. Output holds the CIDs
// of every contract output the call is in, one per contract it reached, so two
// nodes with the same Output agree on every result, error text included, and on the
// state of all those contracts after it. Ret and the error are the called
// contract's: the others record none.
type slOutcome struct {
	Ok               bool
	Ret, Err, ErrMsg string
	Status, Output   string
}

func slBuildOf(t *testing.T, wasmPath string) string {
	t.Helper()
	code, err := os.ReadFile(wasmPath)
	if err != nil {
		t.Fatal(err)
	}
	mh, err := multihash.Sum(code, multihash.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	return cid.NewCidV1(cid.Raw, mh).String()
}

// slOutcomeOn reads the outcome from the node's database: a refusal's text is in
// errMsg, which findContractOutput does not return.
func (d *Devnet) slOutcomeOn(ctx context.Context, node int, txId string) (slOutcome, bool) {
	client, err := d.mongoClient(ctx)
	if err != nil {
		return slOutcome{}, false
	}
	defer client.Disconnect(ctx)
	cur, err := client.Database(d.nodeDbName(node)).Collection("contract_state").Find(ctx, bson.M{"inputs": txId}, options.Find().SetSort(bson.M{"contract_id": 1}))
	if err != nil {
		return slOutcome{}, false
	}
	var outs []struct {
		Id      string   `bson:"id"`
		Inputs  []string `bson:"inputs"`
		Results []struct {
			Ok     bool    `bson:"ok"`
			Ret    string  `bson:"ret"`
			Err    *string `bson:"err"`
			ErrMsg string  `bson:"errMsg"`
		} `bson:"results"`
	}
	if err := cur.All(ctx, &outs); err != nil || len(outs) == 0 {
		return slOutcome{}, false
	}
	o := slOutcome{Ok: true}
	for _, out := range outs {
		i := slices.Index(out.Inputs, txId)
		if i < 0 || i >= len(out.Results) {
			return slOutcome{}, false
		}
		r := out.Results[i]
		o.Ok, o.Ret, o.ErrMsg = o.Ok && r.Ok, o.Ret+r.Ret, o.ErrMsg+r.ErrMsg
		if r.Err != nil {
			o.Err += *r.Err
		}
		o.Output += " " + out.Id
	}
	o.Status, _ = d.FindTransactionStatus(ctx, node, txId)
	return o, o.Status == "CONFIRMED" || o.Status == "FAILED"
}

// slSame waits until every node has recorded the call and fails unless all of
// them recorded the same thing.
func slSame(t *testing.T, d *Devnet, ctx context.Context, nodes []int, what, txId string) slOutcome {
	t.Helper()
	got := map[int]slOutcome{}
	for deadline := devnetNow().Add(5 * time.Minute); len(got) < len(nodes); devnetSleep(3 * time.Second) {
		for _, n := range nodes {
			if _, ok := got[n]; ok {
				continue
			}
			if o, ok := d.slOutcomeOn(ctx, n, txId); ok {
				got[n] = o
			}
		}
		if len(got) < len(nodes) && devnetNow().After(deadline) {
			dumpDiagnostics(t, d, ctx)
			for _, n := range nodes {
				o, _ := d.slOutcomeOn(ctx, n, txId)
				t.Logf("magi-%d: head %d, status %q, so far %+v", n, nodeBlock(t, d, ctx, n), o.Status, o)
			}
			t.Fatalf("%s (%s): only %d of %d nodes recorded it: %+v", what, txId, len(got), len(nodes), got)
		}
	}
	// A node stores the outputs of a block one by one, so one that is just at it may
	// not show all of them yet: read again before calling it a difference.
	differs := func() bool {
		return slices.ContainsFunc(nodes, func(n int) bool { return got[n] != got[nodes[0]] })
	}
	for deadline := devnetNow().Add(time.Minute); differs() && devnetNow().Before(deadline); {
		devnetSleep(3 * time.Second)
		for _, n := range nodes {
			if o, ok := d.slOutcomeOn(ctx, n, txId); ok {
				got[n] = o
			}
		}
	}
	first := got[nodes[0]]
	for _, n := range nodes[1:] {
		if got[n] != first {
			t.Fatalf("%s (%s) DIVERGED: magi-%d %+v, magi-%d %+v", what, txId, nodes[0], first, n, got[n])
		}
	}
	t.Logf("VERDICT %s: same on nodes %v: %+v", what, nodes, first)
	return first
}

func TestSelfListingDevnet(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping devnet integration test in short mode")
	}
	old, poolWasm := os.Getenv("SELF_LISTING_OLD"), os.Getenv("DEX_WASM")
	if old == "" || poolWasm == "" {
		t.Skip("set SELF_LISTING_OLD (a tree of the 0.20.0 release) and DEX_WASM (dex-contracts bin/dex.wasm)")
	}
	requireDocker(t)
	buildCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	listedWasm, err := BuildAmmPoolContract(buildCtx)
	if err != nil {
		t.Fatal(err)
	}
	askerWasm, err := BuildAmmPoolInfoContract(buildCtx)
	if err != nil {
		t.Fatal(err)
	}
	poolBuild, listedBuild := slBuildOf(t, poolWasm), slBuildOf(t, listedWasm)

	cfg := DefaultConfig()
	cfg.LogLevel = "error,pendulum=trace,oracle=trace"
	cfg.OldCodeSourceDir = old
	cfg.OldCodeNodes = []int{4, 5}
	cfg.OldCodeSysconfig = true
	builds := []systemconfig.PendulumPoolBuild{{Runtime: "go", Code: poolBuild}}
	cfg.SysConfigOverrides = &systemconfig.SysConfigOverrides{
		ConsensusParams: &params.ConsensusParams{
			ConsensusVersionFloorEpoch:     1,
			ConsensusVersionFloorConsensus: 20,
			ElectionInterval:               20,
		},
		PendulumPoolBuilds: &builds,
	}
	d, ctx := startDevnetNoKey(t, cfg, vfTestBudget(85*time.Minute))
	all := vfAllNodes(cfg.Nodes)
	for _, n := range all {
		if err := d.waitForElectionEpoch(ctx, n, 1, 10*time.Minute); err != nil {
			t.Fatalf("magi-%d never ingested epoch 1: %v", n, err)
		}
	}
	line := func(want uint64) {
		t.Helper()
		epoch, v, err := rhLatestElection(ctx, d, 1)
		if err != nil || v != want {
			t.Fatalf("PRECONDITION: election %d carries 0.%d, want 0.%d (%v)", epoch, v, want, err)
		}
		t.Logf("VERDICT election %d carries protocol version %d", epoch, v)
	}
	line(20)

	deploy := func(wasm, name string, node int) string {
		t.Helper()
		id, err := d.DeployContract(ctx, ContractDeployOpts{WasmPath: wasm, Name: name, DeployerNode: node, GQLNode: 2})
		if err != nil {
			t.Fatalf("deploy %s: %v", name, err)
		}
		return id
	}
	const stranger = 3
	listed := deploy(listedWasm, "listed-pool", 1)
	asker := deploy(askerWasm, "asker", 1)
	pool := deploy(poolWasm, "strangers-pool", stranger)
	t.Logf("listed by id %s, asker %s, stranger's pool %s", listed, asker, pool)

	// The listed pool gives the pendulum its geometry. Its id was not known until
	// now, so list it and restart, as pendulum_lpfloor does.
	if err := d.setPendulumWhitelistAndRestart(ctx, []string{listed}); err != nil {
		t.Fatalf("listing the pool: %v", err)
	}
	head := nodeBlock(t, d, ctx, 1)
	for _, n := range all {
		if err := d.WaitForBlockProcessing(ctx, n, head+10, 8*time.Minute); err != nil {
			t.Fatalf("magi-%d did not resume: %v", n, err)
		}
	}
	waitForFeedWarmup(t, d, ctx)

	// Every call of the run, to compare again after the replay.
	type rec struct{ what, tx string }
	var calls []rec
	intent := func(token, limit string) map[string]interface{} {
		return map[string]interface{}{"type": "transfer.allow", "args": map[string]string{"token": token, "limit": limit}}
	}
	call := func(node int, what, id, action, payload string, intents ...map[string]interface{}) slOutcome {
		t.Helper()
		tx, err := d.CallContractWithIntents(ctx, node, id, action, payload, intents, 10_000)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		calls = append(calls, rec{what, tx})
		return slSame(t, d, ctx, all, what, tx)
	}
	must := func(o slOutcome, ok bool, text string) {
		t.Helper()
		if o.Ok != ok || !strings.Contains(o.Ret+o.ErrMsg, text) {
			t.Fatalf("got %+v, want ok=%v with %q", o, ok, text)
		}
	}

	for _, asset := range []string{"hbd", "hive"} {
		if _, err := d.Deposit(ctx, stranger, "70.000", asset); err != nil {
			t.Fatalf("deposit %s: %v", asset, err)
		}
		if !waitForL2Balance(t, d, ctx, 1, witnessHive(d, stranger), asset, 65_000, 4*time.Minute) {
			t.Fatalf("the %s deposit never credited", asset)
		}
	}
	must(call(1, "listed pool: setup", listed, "setup", "1000000000,1000000000"), true, "")
	must(call(stranger, "stranger's pool: init", pool, "init", fmt.Sprintf(`{"asset0":"hbd","asset1":"hive","fee_bps":8,"router_contract":"%s"}`, asker)), true, "")
	lp := fmt.Sprintf(`{"amount0":"20000","amount1":"20000","recipient":"%s"}`, witnessHive(d, stranger))
	must(call(stranger, "stranger's pool: add liquidity", pool, "add_liquidity", lp, intent("hbd", "20.000"), intent("hive", "20.000")), true, "")

	me := witnessHive(d, stranger)
	swap := func(what string) slOutcome {
		t.Helper()
		return call(stranger, what, pool, "swap",
			fmt.Sprintf(`{"asset_in":"hive","amount_in":"1000","asset_out":"hbd","from":"%s","to":"%s"}`, me, me), intent("hive", "1.000"))
	}
	const refused = "contract not whitelisted"

	// 1. Mixed fleet at 0.20.
	line(20)
	must(swap("0.20, mixed fleet: swap on the stranger's pool"), false, refused)
	noRun := call(1, "0.20, mixed fleet: contracts.info", asker, "askInfo", pool)
	must(noRun, false, "unknown import")

	// 2. Upgrade in place, then the line by proposal.
	for _, n := range []int{4, 5} {
		if err := d.rhUpgradeNode(ctx, n); err != nil {
			t.Fatalf("upgrading magi-%d: %v", n, err)
		}
		if err := d.WaitForBlockProcessing(ctx, n, nodeBlock(t, d, ctx, 1)+5, 8*time.Minute); err != nil {
			t.Fatalf("magi-%d did not resume after its upgrade: %v", n, err)
		}
	}
	line(20)
	must(swap("0.20, all upgraded: swap on the stranger's pool"), false, refused)
	if again := call(1, "0.20, all upgraded: contracts.info", asker, "askInfo", pool); again.ErrMsg != noRun.ErrMsg || again.Err != noRun.Err {
		t.Fatalf("the refusal changed with the upgrade: %+v, then %+v", noRun, again)
	}
	epoch, err := d.currentEpoch(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range all {
		if _, err := d.proposeConsensusVersion(n, 0, 21, epoch+2); err != nil {
			t.Logf("propose from magi-%d: %v", n, err)
		}
	}
	if err := pollAllNodes(cfg.Nodes, 15*time.Minute, func(n int) bool {
		_, v, err := rhLatestElection(ctx, d, n)
		return err == nil && v == 21
	}); err != nil {
		t.Fatalf("0.21 never activated: %v", err)
	}
	if err := d.WaitForBlockProcessing(ctx, 1, nodeBlock(t, d, ctx, 1)+12, 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	line(21)

	// 3. The stranger's pool trades; the answers say why.
	waitForFeedWarmup(t, d, ctx)
	must(swap("0.21: swap on the stranger's pool"), true, "")
	info := func(what, id string) (a struct {
		Owner     string   `json:"owner"`
		Build     string   `json:"build"`
		AllBuilds []string `json:"all_builds"`
		Queued    bool     `json:"queued"`
		FeeGate   bool     `json:"fee_gate"`
		AllFeeOk  bool     `json:"all_fee_ok"`
	}) {
		t.Helper()
		o := call(1, what, asker, "askInfo", id)
		must(o, true, "")
		if o.Ret != "" {
			if err := json.Unmarshal([]byte(o.Ret), &a); err != nil {
				t.Fatalf("%s: %q: %v", what, o.Ret, err)
			}
		}
		return a
	}
	if a := info("0.21: info of the stranger's pool", pool); a.Owner != me || a.Build != "go:"+poolBuild || len(a.AllBuilds) != 1 || a.Queued || !a.FeeGate || !a.AllFeeOk {
		t.Fatalf("stranger's pool: %+v", a)
	}
	if a := info("0.21: info of the pool listed by id", listed); a.Build != "go:"+listedBuild || !a.FeeGate || a.AllFeeOk {
		t.Fatalf("listed pool: %+v", a)
	}
	if a := info("0.21: info of no contract", "vsc1NoSuchContract"); a.Build != "" {
		t.Fatalf("no contract: %+v", a)
	}

	// 4. Other code, first queued, then running.
	if err := d.UpdateContract(ctx, ContractUpdateOpts{ContractId: pool, WasmPath: listedWasm, Name: "strangers-pool", DeployerNode: stranger, GQLNode: 2}); err != nil {
		t.Fatalf("queueing the update: %v", err)
	}
	queuedOn := map[int]ContractGQL{}
	if err := pollAllNodes(cfg.Nodes, 4*time.Minute, func(n int) bool {
		rows, err := d.PendingUpdates(ctx, n, pool)
		if err == nil && len(rows) == 1 {
			queuedOn[n] = rows[0]
		}
		_, ok := queuedOn[n]
		return ok
	}); err != nil {
		t.Fatalf("the update was not queued on every node: %v", err)
	}
	a := info("0.21: info with other code queued", pool)
	if h := nodeBlock(t, d, ctx, 1); a.Queued || h < queuedOn[1].ActivationHeight {
		if a.Build != "go:"+poolBuild || len(a.AllBuilds) != 2 || !a.Queued || !a.FeeGate || a.AllFeeOk {
			t.Fatalf("queued: %+v", a)
		}
	} else {
		t.Logf("VERDICT the delay (activation %d) was over before the answer (head %d): queued case NOT covered", queuedOn[1].ActivationHeight, h)
	}
	if err := d.WaitForBlockProcessing(ctx, 1, queuedOn[1].ActivationHeight+12, 8*time.Minute); err != nil {
		t.Fatal(err)
	}
	if a := info("0.21: info with the other code running", pool); a.Build != "go:"+listedBuild || len(a.AllBuilds) != 2 || a.Queued || a.FeeGate || a.AllFeeOk {
		t.Fatalf("replaced: %+v", a)
	}
	must(call(1, "0.21: swap after the code was replaced", pool, "swap",
		`{"asset_in":"hive","asset_out":"hbd","x":"1000","x_reserve":"20000","y_reserve":"20000"}`), false, refused)

	// 5. A full replay.
	vfStopNodes(t, d, ctx, []int{4})
	vfDropNodeDb(t, d, ctx, 4)
	vfStartNodes(t, d, ctx, []int{4})
	target, err := d.getLastProcessedBlock(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !vfWaitProcessed(t, d, ctx, 4, target, 20*time.Minute) {
		t.Fatalf("magi-4 never replayed to block %d", target)
	}
	for _, c := range calls {
		slSame(t, d, ctx, []int{1, 4}, "after the replay, "+c.what, c.tx)
	}
	t.Logf("VERDICT %d calls identical on all nodes and after a full replay", len(calls))
}
