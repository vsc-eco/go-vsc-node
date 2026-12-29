package wasm_e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"vsc-node/lib/test_utils"
	"vsc-node/modules/common/params"
	"vsc-node/modules/db/vsc/contracts"
	"vsc-node/modules/db/vsc/elections"
	ledgerDb "vsc-node/modules/db/vsc/ledger"
	stateEngine "vsc-node/modules/state-processing"
)

var (
	taggedMu    sync.Mutex
	taggedBuild = map[string][]byte{}
)

// taggedContract is the test contract with one optional file of go_wasm built
// in: "selflisting" (contracts.info) or "swapfee" (the pendulum call). "" is the
// plain test contract.
func taggedContract(t *testing.T, tag string) []byte {
	t.Helper()
	taggedMu.Lock()
	defer taggedMu.Unlock()
	if code := taggedBuild[tag]; code != nil {
		return code
	}
	path := filepath.Join(t.TempDir(), "main.wasm")
	var tags []string
	if tag != "" {
		tags = append(tags, tag)
	}
	if out, err := buildCmd(projectRoot(t), path, tags...).CombinedOutput(); err != nil {
		t.Fatalf("compile the test contract (tinygo must be on PATH): %v: %s", err, strings.TrimSpace(string(out)))
	}
	code, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	taggedBuild[tag] = code
	return code
}

// chainAt is a chain at the given consensus line on which vscrouter and vscpool
// run the test contracts of the given tags, and which approves the build of the
// contract named ("" for none).
func chainAt(t *testing.T, consensus uint64, routerTag, poolTag, approve string) *test_utils.ContractTest {
	t.Helper()
	ct := newPriceChain(t)
	ct.Deposit(writePricePayer, 500_000_000, ledgerDb.AssetHbd)
	ct.RegisterContract("vscrouter", writePricePayer, taggedContract(t, routerTag))
	ct.RegisterContract("vscpool", writePricePayer, taggedContract(t, poolTag))
	ct.ElectionDb.ElectionsByHeight = map[uint64]elections.ElectionResult{100: electionAt(consensus)}
	if approve != "" {
		body := fmt.Sprintf(`{"pendulumPoolBuilds":[{"runtime":"go","code":%q}]}`, ct.BuildOf(approve).Code)
		path := filepath.Join(t.TempDir(), "sysconfig.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ct.StateEngine.SystemConfig().LoadOverrides(path); err != nil {
			t.Fatal(err)
		}
	}
	return ct
}

// onChain runs a call through TxVscCallContract.ExecuteTx, the node's own path.
func onChain(ct *test_utils.ContractTest, id, action, payload string) stateEngine.TxResult {
	js, _ := json.Marshal(payload)
	tx := stateEngine.TxVscCallContract{
		Self: stateEngine.TxSelf{TxId: "selflisting-" + action, BlockId: "abcdef", BlockHeight: 150,
			Timestamp: "2026-12-23T00:00:00", RequiredAuths: []string{writePricePayer}},
		NetId: ct.StateEngine.SystemConfig().NetId(), ContractId: id, Action: action, Payload: js, RcLimit: 100_000,
	}
	return tx.ExecuteTx(ct.ChainEngine(), ct.LedgerSession, ct.RcSession, ct.CallSession, writePricePayer)
}

func failure(r stateEngine.TxResult) string {
	if r.Err == nil {
		return ""
	}
	return *r.Err + ": " + r.Ret
}

// contracts.info through real contracts and the node's call path, directly and
// one contract down (how the router asks).
func TestContractInfoOnTheChainPath(t *testing.T) {
	for _, via := range []string{"direct", "nested"} {
		id, action, payload := "vscrouter", "info", "vscpool"
		if via == "nested" {
			id, action, payload = "vscrouter", "relayCall", "vscpool,info,vscrouter"
		}
		below := onChain(chainAt(t, 20, "selflisting", "selflisting", "vscpool"), id, action, payload)
		if below.Success || below.Err == nil || *below.Err != contracts.WASM_INIT_ERROR {
			t.Errorf("%s, 0.20: success %v, %s: want %s", via, below.Success, failure(below), contracts.WASM_INIT_ERROR)
		}
		ct := chainAt(t, 21, "selflisting", "selflisting", "vscpool")
		build := ct.BuildOf("vscpool").String()
		want := fmt.Sprintf(`{"owner":"hive:someone","build":%q,"all_builds":[%q],"queued":false,"fee_gate":true,"all_fee_ok":true}`, build, build)
		got := onChain(ct, id, action, payload)
		if !got.Success || got.Ret != want {
			t.Errorf("%s, 0.21: success %v %s\n got %s\nwant %s", via, got.Success, failure(got), got.Ret, want)
		}
		t.Logf("%s: %d bytes answered, %d RC", via, len(want), got.RcUsed)
	}
}

// The price: 20 RC flat, on top of the contract's own instructions, whether the
// contract exists or not.
func TestContractInfoPrice(t *testing.T) {
	ct := chainAt(t, 21, "selflisting", "selflisting", "vscpool")
	// 100 RC is the least a call pays, so the price shows as the difference
	// between a call that asks ten times and one that asks five.
	base := int64(params.CONTRACT_INFO_GAS / params.CYCLE_GAS_PER_RC)
	for _, id := range []string{"vscpool", "vscnothing"} {
		five := onChain(ct, "vscrouter", "infoTimes", "5,"+id)
		ten := onChain(ct, "vscrouter", "infoTimes", "10,"+id)
		if d := ten.RcUsed - five.RcUsed; !five.Success || !ten.Success || d < 5*base || d > 5*base+10 {
			t.Errorf("%s: 5 calls %d RC, 10 calls %d RC: want %d more and a few for instructions", id, five.RcUsed, ten.RcUsed, 5*base)
		}
	}
}

// The swap gate through real contracts: it looks at the contract that asks, not
// at the one that called it. The test chain has no price feed, so a call the gate
// lets in stops at the next step, "pendulum snapshot unavailable".
func TestPoolBuildGateOnTheChainPath(t *testing.T) {
	const swap = `{"asset_in":"hbd","asset_out":"hive","x":"1000","x_reserve":"1000000","y_reserve":"1000000"}`
	const refused, letIn = "contract not whitelisted", "pendulum snapshot unavailable"
	for _, tc := range []struct {
		name      string
		consensus uint64
		approve   string
		want      string
	}{
		{"0.21, the pool's build is approved", 21, "vscpool", letIn},
		{"0.21, no build is approved", 21, "", refused},
		{"0.21, only the caller's build is approved", 21, "vscrouter", refused},
		{"0.20, the pool's build is approved: the line is not active", 20, "vscpool", refused},
	} {
		ct := chainAt(t, tc.consensus, "", "swapfee", tc.approve)
		for via, res := range map[string]stateEngine.TxResult{
			"direct": onChain(ct, "vscpool", "swapFee", swap),
			"nested": onChain(ct, "vscrouter", "relayCall", "vscpool,swapFee,"+swap),
		} {
			if res.Success || !strings.Contains(failure(res), tc.want) {
				t.Errorf("%s, %s: success %v, %q, want %q", tc.name, via, res.Success, failure(res), tc.want)
			}
		}
	}
}
