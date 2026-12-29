package gqlgen

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"vsc-node/lib/test_utils"
	"vsc-node/modules/common/consensusversion"
	"vsc-node/modules/common/params"
	contract_execution_context "vsc-node/modules/contract/execution-context"
	contract_session "vsc-node/modules/contract/session"
	tss_db "vsc-node/modules/db/vsc/tss"
	stateEngine "vsc-node/modules/state-processing"
)

// A dry run must read TssGetKey exactly as the chain does at that height. The
// devnet (2026-10-13) showed simulateContractCalls refusing migrateVault as "not
// reshared" with the key at epoch 38 and its keygen at epoch 7, while the real
// call passed that check: the preview never got the 0.11.0 fifth field, so the
// mapping bot, which dry-runs migrateVault first, would have waited forever.
func TestSimulateTssKeyOptsMatchTheChain(t *testing.T) {
	const contractId, keyName = "vsc1Vault", "mainv1"
	const fullKey = contractId + "-" + keyName
	pub := "02aa"
	keys := &test_utils.MockTssKeysDb{Keys: map[string]tss_db.TssKey{fullKey: {
		Id: fullKey, Status: "active", PublicKey: pub, Algo: tss_db.EcdsaType, Epoch: 38, SignatureVerified: true,
	}}}
	commitments := &test_utils.MockTssCommitmentsDb{Commitments: map[string]tss_db.TssCommitment{
		"0": {Type: "keygen", KeyId: fullKey, Epoch: 7, BlockHeight: 420, PublicKey: &pub},
		"1": {Type: "reshare", KeyId: fullKey, Epoch: 38, BlockHeight: 1980},
	}}
	v := func(c uint64) consensusversion.Version { return consensusversion.Version{Consensus: c} }

	cases := []struct {
		name   string
		pin    uint64
		active consensusversion.Version
		want   string
	}{
		{"0.3.0, no pin: legacy three fields", 0, v(3), "active,02aa,ecdsa"},
		{"0.10.0: check-signature field only", 0, v(10), "active,02aa,ecdsa,1"},
		{"0.11.0: the reshared field too", 0, v(11), "active,02aa,ecdsa,1,1"},
		{"v2 height pin (ephemeral network): both", 400, v(3), "active,02aa,ecdsa,1,1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp := params.ConsensusParams{VaultRotationV2ActivationHeight: tc.pin}
			opts := stateEngine.ContractCallGatesFor(true, cp, nil, 2000, tc.active)
			ctx := contract_execution_context.New(contract_execution_context.Environment{ContractId: contractId}, 1000, 100000, 100000, nil,
				contract_session.NewCallSession(nil, nil, nil, keys, commitments, 0, nil), 0, opts...)
			res := ctx.TssGetKey(keyName)
			if res.IsErr() {
				t.Fatalf("TssGetKey: %v", res.UnwrapErr())
			}
			if got := res.Unwrap(); got != tc.want {
				t.Fatalf("simulated TssGetKey = %q, want %q", got, tc.want)
			}
		})
	}
}

// SIM-TRY-1 (2026-11-17): the dry run built its execution context without
// try/catch and without the TSS key allowlist, which the chain has run with
// since 0.2.0 and 0.14.0. A dry run of a deposit whose swap the router refuses
// aborted, where the real call catches the refusal and credits the deposit; the
// bots size their calls from dry runs. The dry run now takes its gated options
// from the list the chain uses (stateEngine.ContractCallGates); this pins each
// gate of that list at the version it starts.
func TestSimulateRunsWithTheChainsGates(t *testing.T) {
	v := func(c uint64) consensusversion.Version { return consensusversion.Version{Consensus: c} }
	type gates struct {
		try, sp1, big, keyListed bool
		// write is the RC charged for each new stored byte.
		write int
		// size: one stored value and key are bounded.
		size bool
		// nested: contracts.call carries the TSS key allowlist.
		nested bool
		// pullActive: a pull from a user needs that user's active auth (NEW-GW-3).
		pullActive bool
		// overhead: gas added per contracts.call (H36).
		overhead uint
		// noSlash: a state key with "/" is refused (NESTED-KEY-1).
		noSlash bool
		// guard: the module passes the wasm admission guard (0.19.0, row 5c).
		guard bool
		// budget: the call tree shares one instruction budget (0.19.0, row 4).
		budget bool
		// ephem: every ephem_db host call pays a base price (0.20.0).
		ephem bool
		// savings: hbd_savings intent limits use the strict parse (0.20.0).
		savings bool
		// info: the host call contracts.info exists (0.21.0).
		info bool
		// poolBuild: an approved pool build opens the swap-fee gate (0.21.0).
		poolBuild bool
	}
	const listed, unlisted = "vsc1TheBridge", "vsc1SomeoneElse"
	for _, tc := range []struct {
		name   string
		active consensusversion.Version
		want   gates
	}{
		{"0.1.0: nothing yet", v(1), gates{write: 19}},
		{"0.2.0: try/catch", v(2), gates{try: true, write: 19}},
		{"0.10.0: SP1 priced by work", v(10), gates{try: true, sp1: true, write: 19}},
		{"0.13.0: big swap amounts", v(13), gates{try: true, sp1: true, big: true, write: 19}},
		{"0.14.0: a new byte still costs 19 RC", v(14), gates{try: true, sp1: true, big: true, write: 19}},
		{"0.15.0: a new byte costs 1 RC; values and keys not yet bounded", v(15), gates{try: true, sp1: true, big: true, write: 1}},
		{"0.16.0: values and keys are bounded, nested calls keep the allowlist", v(16), gates{try: true, sp1: true, big: true, write: 1, size: true, nested: true}},
		{"0.17.0: a pull needs the debited account's active auth", v(17), gates{try: true, sp1: true, big: true, write: 1, size: true, nested: true, pullActive: true, overhead: 250_000, noSlash: true}},
		{"0.18.0: no admission guard yet", v(18), gates{try: true, sp1: true, big: true, write: 1, size: true, nested: true, pullActive: true, overhead: 250_000, noSlash: true}},
		{"0.19.0: the wasm admission guard runs", v(19), gates{try: true, sp1: true, big: true, write: 1, size: true, nested: true, pullActive: true, overhead: 250_000, noSlash: true, guard: true, budget: true}},
		{"0.20.0: ephem_db is priced, hbd_savings limits are strict", v(20), gates{try: true, sp1: true, big: true, write: 1, size: true, nested: true, pullActive: true, overhead: 250_000, noSlash: true, guard: true, budget: true, ephem: true, savings: true}},
		{"0.21.0: contracts.info exists, an approved pool build may charge the swap fee", v(21), gates{try: true, sp1: true, big: true, write: 1, size: true, nested: true, pullActive: true, overhead: 250_000, noSlash: true, guard: true, budget: true, ephem: true, savings: true, info: true, poolBuild: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := stateEngine.ContractCallGatesFor(true, params.ConsensusParams{}, nil, 2000, tc.active)
			ctx := contract_execution_context.New(contract_execution_context.Environment{ContractId: unlisted}, 1000, 100000, 100000, nil,
				contract_session.NewCallSession(nil, nil, nil, &test_utils.MockTssKeysDb{Keys: map[string]tss_db.TssKey{}}, &test_utils.MockTssCommitmentsDb{}, 0, nil), 0, opts...)
			got := gates{try: ctx.TryCatchActive(), sp1: ctx.Sp1WorkPricingActive(), big: ctx.BigSwapAmountsActive(), write: ctx.IoWriteRcCost(), size: ctx.StateSizeBoundActive(), nested: ctx.TssKeyAllowlistNestedActive(), pullActive: ctx.PullRequiresCallerActive(), overhead: ctx.NestedCallOverheadGas(), noSlash: ctx.StateKeySlashRefusedActive(), guard: ctx.WasmAdmissionGuardActive(), budget: ctx.TxComputeBudgetActive(), ephem: ctx.EphemCallPricedActive(), savings: ctx.StrictSavingsIntentLimitsActive(), info: ctx.ContractInfoActive(), poolBuild: ctx.PoolBuildGateActive()}
			if got != tc.want {
				t.Fatalf("gates %+v, want %+v", got, tc.want)
			}
		})
	}
	// The allowlist the chain resolves reaches the dry run's context: a contract
	// that is not on it is refused, as on chain.
	opts := stateEngine.ContractCallGatesFor(true, params.ConsensusParams{}, []string{listed}, 2000, v(13))
	ctx := contract_execution_context.New(contract_execution_context.Environment{ContractId: unlisted}, 1000, 100000, 100000, nil,
		contract_session.NewCallSession(nil, nil, nil, &test_utils.MockTssKeysDb{Keys: map[string]tss_db.TssKey{}}, &test_utils.MockTssCommitmentsDb{}, 0, nil), 0, opts...)
	if res := ctx.TssCreateKey("main", "ecdsa", 0); !res.IsErr() {
		t.Fatalf("an unlisted contract's create_key passed in a dry-run context: %q", res.Unwrap())
	}
}

// The chain's contract call and the dry run must not set a version-gated option
// by hand again: that is how they drifted (KeyReshared 2026-10-13, try/catch and
// the key allowlist 2026-11-17). Both take them from
// stateEngine.ContractCallGates; the only option either may set itself is the
// pendulum applier, which is not a gate.
func TestContractContextBuildersTakeTheirGatesFromOneList(t *testing.T) {
	direct := regexp.MustCompile(`contract_execution_context\.With([A-Za-z0-9]+)\(`)
	// the dry run's builder (state_read.go), the chain's (transactions.go), and
	// the resolver file the dry run used to be built in
	for f, builds := range map[string]bool{"state_read.go": true, "../../state-processing/transactions.go": true, "schema.resolvers.go": false} {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if builds && !strings.Contains(string(src), "ContractCallGates(") {
			t.Errorf("%s does not call ContractCallGates", f)
		}
		// PENDULUM-WARMUP-APR-DIVERGE-1: the pendulum env reaches a contract only
		// through PendulumEnvAt, which applies the 0.20.0 APR rule.
		if builds && !strings.Contains(string(src), "PendulumEnvAt(") {
			t.Errorf("%s gives a contract the pendulum env without stateEngine.PendulumEnvAt (the 0.20.0 APR rule)", f)
		}
		// 0.21.0: a builder that does not say which build runs closes the gate by
		// approved pool build on that path only, silently.
		if builds && !strings.Contains(string(src), "contract_execution_context.BuildOf(info)") {
			t.Errorf("%s does not hand the running build to the execution context", f)
		}
		for _, m := range direct.FindAllStringSubmatch(string(src), -1) {
			if m[1] != "PendulumApplier" {
				t.Errorf("%s sets With%s itself: put it in stateEngine.ContractCallGatesFor so the chain and the dry run both get it", f, m[1])
			}
		}
	}
}
