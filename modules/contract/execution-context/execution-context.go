package contract_execution_context

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"vsc-node/lib/failstop"
	"vsc-node/lib/vsclog"
	"vsc-node/modules/common"
	"vsc-node/modules/common/params"
	contract_session "vsc-node/modules/contract/session"
	"vsc-node/modules/db"
	"vsc-node/modules/db/vsc/contracts"
	tss_db "vsc-node/modules/db/vsc/tss"
	ledgerSystem "vsc-node/modules/ledger-system"

	wasm_context "vsc-node/modules/wasm/context"
	wasm_runtime_ipc "vsc-node/modules/wasm/runtime_ipc"
	wasm_types "vsc-node/modules/wasm/types"

	"github.com/JustinKnueppel/go-result"
	"go.mongodb.org/mongo-driver/mongo"
)

var tssLog = vsclog.Module("tss")

type contractExecutionContext struct {
	ledger  ledgerSystem.LedgerSession
	env     Environment
	rcLimit int64
	// Remaining RCs the RC payer can consume from their free tier (e.g.
	// RC_HIVE_FREE_AMOUNT for Hive accounts minus already-frozen RCs). Used
	// by PullBalance to decide how much HBD to reserve against RC consumption.
	// Zero when the source isn't the RC payer (inter-contract calls) or when
	// the payer has no free-tier capacity left.
	rcFreeRemaining int64
	gasRemain       uint
	callSession     *contract_session.CallSession
	recursion       int
	gasUsage        uint

	ioReadGas  int
	ioWriteGas int
	ioSessions []*ioSession

	// ioWriteRcCost is the RC charged for each new stored byte of state. The
	// state engine sets it per tx from the chain-active consensus version
	// (params.WriteIoGasRcCost, WithIoWriteRcCost) and it propagates into
	// nested calls, exactly like sp1WorkPricing: the price decides whether a
	// call finishes inside its rc_limit, so it must change at one coordinated
	// height and history must re-execute at the price it was charged. New
	// sets it to the original params.WRITE_IO_GAS_RC_COST, so a context built
	// without the option charges what every node charged before 0.15.0.
	ioWriteRcCost int

	// stateSizeBound is consensus 0.16.0's bound on one stored value and key
	// (params.MAX_STATE_VALUE_BYTES, MAX_STATE_KEY_BYTES). Set
	// per tx like ioWriteRcCost and carried into nested calls; off, a context
	// stores values and keys of any size, as before.
	stateSizeBound bool
	// stateKeyNoSlash (0.17.0, NESTED-KEY-1): a state key with "/" is refused.
	stateKeyNoSlash bool
	// strictIntentLimits: 0.17.0 rows 19/63 (WithStrictIntentLimits).
	strictIntentLimits bool
	// strictSavingsIntentLimits extends the strict limit parse to hbd_savings
	// (0.19.0, SAVINGS-INTENT-LIMIT-SCALE-1).
	strictSavingsIntentLimits bool
	// nestedCallOverhead: 0.17.0, gas added to every contracts.call
	// (params.NESTED_CALL_OVERHEAD_GAS; 0 before the line).
	nestedCallOverhead uint
	// pullRequiresCallerActive: 0.17.0 NEW-GW-3, a pull from a user account
	// needs that account in RequiredAuths (WithPullRequiresCallerActive).
	pullRequiresCallerActive bool

	tokenLimits map[string]*int64

	pendulumApplier wasm_context.PendulumApplier

	// tryCatchActive gates the ICCallOptions.Try semantics on the chain-active
	// consensus version (>= TryCatchICCVersion). False => Try is ignored and a
	// reverting callee traps as before, keeping pre-activation behaviour identical
	// across binaries. Set once per tx by the state engine and propagated into
	// nested calls.
	tryCatchActive bool

	// vaultRotationV2Active gates the BRK-2 SignatureVerified 4th field appended
	// to TssGetKey's output. That return string feeds deterministic contract
	// execution whose state writes ARE hashed into the consensus state root, so
	// the format change is CONSENSUS-relevant and MUST be gated exactly like
	// tryCatchActive: the state engine computes it per-tx from the
	// height-addressable VaultRotationV2Enabled flag and plumbs it in via
	// WithVaultRotationV2 (propagated into nested calls). Appending the field
	// unconditionally would fork a rolling deploy (upgraded vs not-yet-upgraded
	// nodes emit different strings) and break historical re-execution. False =>
	// TssGetKey returns the byte-identical legacy 3-field string.
	vaultRotationV2Active bool

	// sp1WorkPricing gates the 0.10.0 SP1 work-based pricing exactly like
	// tryCatchActive: the state engine sets it per tx from the chain-active
	// consensus version and it propagates into nested calls, so the new price
	// starts at a coordinated height and history re-executes unchanged.
	sp1WorkPricing bool
	// bigSwapAmounts: pendulum_apply_swap_fees takes big amounts (0.13.0).
	bigSwapAmounts bool
	// wasmAdmissionGuard: the module passes modules/wasm/guard before WasmEdge
	// loads it (0.19.0, row 5c).
	wasmAdmissionGuard bool
	// Per-transaction compute budget (0.19.0, row 4): instrBudget is what this
	// call tree may spend from here down, instrUsage this VM's own instruction
	// cost so far, childInstr what its nested calls used.
	computeBudget bool
	instrBudget   uint
	instrUsage    uint
	childInstr    uint
	// ephemCallPriced: every ephem_db host call pays
	// params.EPHEM_CALL_BASE_GAS (0.19.0, EPHEM-CALL-UNDERPRICED-1).
	ephemCallPriced bool

	// keyResharedActive gates TssGetKey's fifth field (consensus 0.11.0): "1"
	// once the key has been reshared since the keygen that created it. Like
	// vaultRotationV2Active it changes a hashed contract-execution output, so the
	// state engine sets it per tx from the chain-active version and it propagates
	// into nested calls; the field is appended only together with the fourth.
	keyResharedActive bool

	// tssKeyContractAllowlist restricts which contracts may create TSS keys
	// (KEY-SPAM-1 / 18j). Set per tx by the state engine from the
	// height-addressable sysconfig list, and only once
	// consensusversion.TssKeyAllowlistActive -- nil before activation, which
	// makes create_key behave byte-identically to today. nil or empty means
	// unrestricted, so an un-gated or unconfigured network is unaffected.
	tssKeyContractAllowlist []string
	// tssKeyAllowlistNested (consensus 0.16.0) carries tssKeyContractAllowlist
	// into contracts reached through contracts.call. Off, a nested context gets
	// no allowlist, which is unrestricted, as before.
	tssKeyAllowlistNested bool

	// contractInfo: the contract may call contracts.info (0.21.0,
	// consensusversion.ContractInfoActive). Off, the VM does not register it.
	contractInfo bool
	// poolBuildGate: an approved pool build may call the pendulum without being
	// listed by id (0.21.0, consensusversion.PoolBuildGateActive).
	poolBuildGate bool
}

type ContractExecutionContext = *contractExecutionContext

type StateStore interface {
	Get(key string) []byte
	Set(key string, value []byte)
	Delete(key string)
	Commit()
	Rollback()
}

type Environment struct {
	ContractId    string
	ContractOwner string
	// ContractBuild is the runtime and code this execution runs, from the
	// contract's active version. Host-side only: it is in no env key.
	ContractBuild        wasm_context.ContractBuild
	BlockHeight          uint64
	TxId                 string
	BlockId              string
	Index                int
	OpIndex              int
	Timestamp            string
	RequiredAuths        []string
	RequiredPostingAuths []string
	Caller               string
	Sender               string
	Intents              []contracts.Intent
	// PendulumOracle is merged into wasm env JSON (system.get_env) and visible via system.get_env_key.
	PendulumOracle map[string]interface{}
}

var _ wasm_context.ExecContextValue = &contractExecutionContext{}

func New(
	env Environment,
	rcLimit int64,
	rcFreeRemaining int64,
	gasRemain uint,
	ledger ledgerSystem.LedgerSession,
	callSession *contract_session.CallSession,
	recursionDepth int,
	opts ...Option,
) ContractExecutionContext {
	tokenLimits := make(map[string]*int64)
	ctx := &contractExecutionContext{
		ledger:          ledger,
		env:             env,
		rcLimit:         rcLimit,
		rcFreeRemaining: rcFreeRemaining,
		gasRemain:       gasRemain,
		callSession:     callSession,
		recursion:       recursionDepth,
		tokenLimits:     tokenLimits,
		ioWriteRcCost:   params.WRITE_IO_GAS_RC_COST,
	}
	for _, opt := range opts {
		opt(ctx)
	}
	ctx.parseIntentLimits()
	return ctx
}

// parseIntentLimits turns the call's transfer.allow intents into per-token
// pull limits. Runs after the options so it sees the 0.17.0 rule.
//
// INTENT-LIMIT-SCALE-1 / INTENT-LIMIT-OVERFLOW-UNLIMITED-1 (rows 19, 63,
// 0.17.0 consensusversion.IntentLimitsStrictActive): without a `decimals` arg
// the limit's precision was read from the STRING, so "10.0000" HBD (a user
// reading 10 HBD) allowed 100 HBD; and a limit that overflowed int64 parsed to
// MaxInt64 (the ParseInt error was dropped) = an UNLIMITED pull. From the line
// a hive/hbd limit whose precision exceeds the asset's 3 decimals allows
// nothing, and an unparseable or overflowing limit allows nothing; every other
// limit parses exactly as before.
func (ctx *contractExecutionContext) parseIntentLimits() {
	seenTypes := make(map[string]bool)
	for _, intent := range ctx.env.Intents {
		if intent.Type != "transfer.allow" {
			continue
		}
		limit, ok := intent.Args["limit"]
		if !ok {
			continue
		}
		token, ok := intent.Args["token"]
		if !ok {
			continue
		}
		decimals := -1
		decimalsStr, hasDecimals := intent.Args["decimals"]
		if hasDecimals {
			dec, err := strconv.Atoi(decimalsStr)
			if err == nil {
				decimals = dec
			}
		}
		key := intent.Type + "-" + token
		if seenTypes[key] {
			continue
		}
		seenTypes[key] = true
		if ctx.strictIntentLimits && (token == "hive" || token == "hbd" || (ctx.strictSavingsIntentLimits && token == "hbd_savings")) {
			// Same parse as before in every case but the two defects: the
			// effective precision (the `decimals` arg, else the string's own
			// fractional digits) may not exceed the asset's 3 decimals, and a
			// parse error / overflow allows nothing. An integer string keeps
			// meaning base units (Altera's add-liquidity sends "50000" for 50
			// HBD); "4.395" keeps meaning 4.395.
			precision := decimals
			if precision < 0 {
				precision = 0
				if i := strings.IndexByte(limit, '.'); i >= 0 {
					precision = len(limit) - i - 1
				}
			}
			var val int64
			if precision <= 3 {
				if v, err := common.ParseDecimalsToBaseUnits(limit, decimals); err == nil && v >= 0 {
					val = v
				}
			}
			ctx.tokenLimits[token] = &val
			continue
		}
		val, _ := common.ParseDecimalsToBaseUnits(limit, decimals)
		ctx.tokenLimits[token] = &val
	}
}

// Option mutates a fresh contractExecutionContext during construction.
// Options exist so callers can wire in deps (currently the pendulum
// applier) without growing New's positional arg list and breaking the
// existing call sites that don't need them.
type Option func(*contractExecutionContext)

func WithPendulumApplier(p wasm_context.PendulumApplier) Option {
	return func(ctx *contractExecutionContext) { ctx.pendulumApplier = p }
}

// WithTryCatch enables the ICCallOptions.Try semantics. The state engine sets
// this from the chain-active consensus version so try/catch only activates at a
// coordinated version floor.
func WithTryCatch(active bool) Option {
	return func(ctx *contractExecutionContext) { ctx.tryCatchActive = active }
}

// TryCatchActive reports whether this execution honours ICCallOptions.Try.
func (ctx *contractExecutionContext) TryCatchActive() bool {
	return ctx.tryCatchActive
}

// WithVaultRotationV2 enables the BRK-2 SignatureVerified 4th field in
// TssGetKey. The state engine sets this from the chain-active
// VaultRotationV2Enabled flag so the new contract-execution output format
// activates only at a coordinated height (mirror of WithTryCatch; see the
// vaultRotationV2Active field doc for the fork-avoidance rationale).
func WithVaultRotationV2(active bool) Option {
	return func(ctx *contractExecutionContext) { ctx.vaultRotationV2Active = active }
}

// WithKeyReshared enables TssGetKey's fifth field, whether the key has been
// reshared since its keygen (consensusversion.KeyResharedFlagActive).
func WithKeyReshared(active bool) Option {
	return func(ctx *contractExecutionContext) { ctx.keyResharedActive = active }
}

// WithTssKeyAllowlist restricts tss.create_key to the given contracts
// (KEY-SPAM-1 / 18j). The state engine passes the sysconfig list only when
// consensusversion.TssKeyAllowlistActive, and nil otherwise, so the
// restriction starts at a coordinated height: an un-gated rollout would have
// upgraded nodes rejecting a create_key that un-upgraded nodes accept, which
// forks. nil or empty = unrestricted.
func WithTssKeyAllowlist(contracts []string) Option {
	return func(ctx *contractExecutionContext) { ctx.tssKeyContractAllowlist = contracts }
}

// WithTssKeyAllowlistNested holds a contract reached through contracts.call
// to the caller's TSS key allowlist (consensusversion.TssKeyAllowlistNestedActive).
func WithTssKeyAllowlistNested(active bool) Option {
	return func(ctx *contractExecutionContext) { ctx.tssKeyAllowlistNested = active }
}

// TssKeyAllowlistNestedActive reports whether nested calls carry this
// execution's TSS key allowlist.
func (ctx *contractExecutionContext) TssKeyAllowlistNestedActive() bool {
	return ctx.tssKeyAllowlistNested
}

// nestedTssKeyAllowlist is the allowlist a nested call runs with.
func (ctx *contractExecutionContext) nestedTssKeyAllowlist() []string {
	if ctx.tssKeyAllowlistNested {
		return ctx.tssKeyContractAllowlist
	}
	return nil
}

// WithSp1WorkPricing prices sp1_verify_groth16 by work
// (consensusversion.Sp1WorkPricingActive).
func WithSp1WorkPricing(active bool) Option {
	return func(ctx *contractExecutionContext) { ctx.sp1WorkPricing = active }
}

// Sp1WorkPricingActive reports whether this execution prices SP1 proof checks
// by work; the SDK host call reads it.
func (ctx *contractExecutionContext) Sp1WorkPricingActive() bool {
	return ctx.sp1WorkPricing
}

// WithBigSwapAmounts lets pendulum_apply_swap_fees take big amounts
// (consensus 0.13.0, consensusversion.BigSwapAmountsActive).
func WithBigSwapAmounts(active bool) Option {
	return func(ctx *contractExecutionContext) { ctx.bigSwapAmounts = active }
}

// BigSwapAmountsActive reports whether this execution takes big swap amounts.
func (ctx *contractExecutionContext) BigSwapAmountsActive() bool {
	return ctx.bigSwapAmounts
}

// WithWasmAdmissionGuard makes the module pass modules/wasm/guard before
// WasmEdge loads it (consensus 0.19.0, consensusversion.WasmAdmissionGuardActive).
func WithWasmAdmissionGuard(active bool) Option {
	return func(ctx *contractExecutionContext) { ctx.wasmAdmissionGuard = active }
}

// WasmAdmissionGuardActive reports whether this execution runs the admission guard.
func (ctx *contractExecutionContext) WasmAdmissionGuardActive() bool {
	return ctx.wasmAdmissionGuard
}

// WithTxComputeBudget gives the call tree one instruction budget,
// params.MAX_TX_INSTR_COST (consensus 0.19.0, consensusversion.TxComputeBudgetActive).
func WithTxComputeBudget(active bool) Option {
	return func(ctx *contractExecutionContext) {
		ctx.computeBudget = active
		if active {
			ctx.instrBudget = params.MAX_TX_INSTR_COST
		}
	}
}

// withInstrBudget sets what is left of the caller's budget on a nested call.
func withInstrBudget(n uint) Option {
	return func(ctx *contractExecutionContext) { ctx.instrBudget = n }
}

// TxComputeBudgetActive reports whether this call tree shares one instruction budget.
func (ctx *contractExecutionContext) TxComputeBudgetActive() bool {
	return ctx.computeBudget
}

// WithEphemCallPriced charges every ephem_db host call
// params.EPHEM_CALL_BASE_GAS (consensus 0.19.0, consensusversion.EphemCallPricedActive).
func WithEphemCallPriced(active bool) Option {
	return func(ctx *contractExecutionContext) { ctx.ephemCallPriced = active }
}

// EphemCallPricedActive reports whether ephem_db host calls pay the base price.
func (ctx *contractExecutionContext) EphemCallPricedActive() bool {
	return ctx.ephemCallPriced
}

// WithContractInfo gives the contract the host call contracts.info (consensus
// 0.21.0, consensusversion.ContractInfoActive).
func WithContractInfo(active bool) Option {
	return func(ctx *contractExecutionContext) { ctx.contractInfo = active }
}

// ContractInfoActive reports whether this execution has contracts.info.
func (ctx *contractExecutionContext) ContractInfoActive() bool {
	return ctx.contractInfo
}

// WithPoolBuildGate lets a contract that runs an approved pool build call the
// pendulum (consensus 0.21.0, consensusversion.PoolBuildGateActive).
func WithPoolBuildGate(active bool) Option {
	return func(ctx *contractExecutionContext) { ctx.poolBuildGate = active }
}

// PoolBuildGateActive reports whether the pendulum gate looks at the build.
func (ctx *contractExecutionContext) PoolBuildGateActive() bool {
	return ctx.poolBuildGate
}

// gateBuild is the build the pendulum gate sees: none before 0.21.0, so only
// the pool id list opens the gate there.
func (ctx *contractExecutionContext) gateBuild(b wasm_context.ContractBuild) wasm_context.ContractBuild {
	if !ctx.poolBuildGate {
		return wasm_context.ContractBuild{}
	}
	return b
}

// InstrLimit is the instruction cost this VM may still reach: the budget less
// what its nested calls used (never below zero).
func (ctx *contractExecutionContext) InstrLimit() uint {
	if ctx.childInstr >= ctx.instrBudget {
		return 0
	}
	return ctx.instrBudget - ctx.childInstr
}

// SetInstrUsage records this VM's own instruction cost so far.
func (ctx *contractExecutionContext) SetInstrUsage(n uint) {
	ctx.instrUsage = n
}

// instrConsumed is what this call tree used: its own VM plus its nested calls.
func (ctx *contractExecutionContext) instrConsumed() uint {
	return ctx.instrUsage + ctx.childInstr
}

// childInstrBudget is what a nested call may spend: the budget less this VM's
// own cost so far and what earlier nested calls used.
func (ctx *contractExecutionContext) childInstrBudget() uint {
	used := ctx.instrUsage + ctx.childInstr
	if used >= ctx.instrBudget {
		return 0
	}
	return ctx.instrBudget - used
}

// WithIoWriteRcCost sets the RC charged for each new stored byte of state
// (params.WriteIoGasRcCost of the chain-active consensus version, which never
// returns less than 1; params' tests pin that). A cost below 1 is refused and
// the original price stays: the price is the only bound on how much one call
// can store, so a zero that slipped through would make new state free.
func WithIoWriteRcCost(cost int) Option {
	return func(ctx *contractExecutionContext) {
		if cost >= 1 {
			ctx.ioWriteRcCost = cost
		}
	}
}

// WithPullRequiresCallerActive turns on 0.17.0's rule that a pull from a user
// account needs that account's own ACTIVE signature
// (consensusversion.PullRequiresCallerActiveAuthActive, NEW-GW-3).
func WithPullRequiresCallerActive(active bool) Option {
	return func(ctx *contractExecutionContext) { ctx.pullRequiresCallerActive = active }
}

// WithStrictIntentLimits applies 0.17.0's intent-limit rules
// (consensusversion.IntentLimitsStrictActive, rows 19 / 63).
func WithStrictIntentLimits(active bool) Option {
	return func(ctx *contractExecutionContext) { ctx.strictIntentLimits = active }
}

// WithStrictSavingsIntentLimits reads hbd_savings intent limits with the strict
// parse (consensus 0.19.0, consensusversion.SavingsIntentLimitsStrictActive).
func WithStrictSavingsIntentLimits(active bool) Option {
	return func(ctx *contractExecutionContext) { ctx.strictSavingsIntentLimits = active }
}

// StrictSavingsIntentLimitsActive reports whether hbd_savings intent limits use the strict parse.
func (ctx *contractExecutionContext) StrictSavingsIntentLimitsActive() bool {
	return ctx.strictSavingsIntentLimits
}

// WithNestedCallOverhead charges params.NESTED_CALL_OVERHEAD_GAS per
// contracts.call from 0.17.0 (consensusversion.NestedCallOverheadActive).
func WithNestedCallOverhead(active bool) Option {
	return func(ctx *contractExecutionContext) {
		ctx.nestedCallOverhead = 0
		if active {
			ctx.nestedCallOverhead = params.NESTED_CALL_OVERHEAD_GAS
		}
	}
}

// NestedCallOverheadGas is the overhead this execution charges per
// contracts.call (0 before 0.17.0).
func (ctx *contractExecutionContext) NestedCallOverheadGas() uint {
	return ctx.nestedCallOverhead
}

// StateKeySlashRefusedActive reports whether a state key with "/" is refused
// (WithStateKeySlashRefused, NESTED-KEY-1).
func (ctx *contractExecutionContext) StateKeySlashRefusedActive() bool {
	return ctx.stateKeyNoSlash
}

// PullRequiresCallerActive reports whether this execution applies 0.17.0's
// active-auth rule to pulls (NEW-GW-3).
func (ctx *contractExecutionContext) PullRequiresCallerActive() bool {
	return ctx.pullRequiresCallerActive
}

// WithStateSizeBound turns on consensus 0.16.0's bound on one stored value
// (params.MAX_STATE_VALUE_BYTES) and one key (params.MAX_STATE_KEY_BYTES):
// a write over either fails. A stored value or a directory shard is one block,
// which other nodes fetch from a peer in one message
// (consensusversion.SlotObjectSizeBoundActive).
func WithStateSizeBound(active bool) Option {
	return func(ctx *contractExecutionContext) { ctx.stateSizeBound = active }
}

// WithStateKeySlashRefused refuses a state write whose key contains "/"
// (consensusversion.StateKeySlashRefusedActive, NESTED-KEY-1).
func WithStateKeySlashRefused(active bool) Option {
	return func(ctx *contractExecutionContext) { ctx.stateKeyNoSlash = active }
}

// StateSizeBoundActive reports whether this execution bounds stored values and keys.
func (ctx *contractExecutionContext) StateSizeBoundActive() bool {
	return ctx.stateSizeBound
}

// IoWriteRcCost is the RC this execution charges for each new stored byte.
func (ctx *contractExecutionContext) IoWriteRcCost() int {
	return ctx.ioWriteRcCost
}

// ioGas prices counted I/O bytes: read (and rewritten) bytes at the read
// price, new bytes at this execution's write price. The one formula, so the
// running total (IOGas) and a host call's own share (IOSession) cannot drift.
func (ctx *contractExecutionContext) ioGas(readBytes int, newBytes int) int {
	return (readBytes*params.READ_IO_GAS_RC_COST + newBytes*ctx.ioWriteRcCost) * params.CYCLE_GAS_PER_RC
}

func (ctx *contractExecutionContext) IOGas() int {
	return ctx.ioGas(ctx.ioReadGas, ctx.ioWriteGas)
}

type ioSession struct {
	ioReadGas  int
	ioWriteGas int
	end        func() int
}

func (ctx *contractExecutionContext) IOSession() wasm_context.IOSession {
	session := &ioSession{}
	session.end = func() int {
		i := slices.Index(ctx.ioSessions, session)
		ctx.ioSessions[i] = nil
		return ctx.ioGas(session.ioReadGas, session.ioWriteGas)
	}

	i := slices.Index(ctx.ioSessions, nil)
	if i == -1 {
		ctx.ioSessions = append(ctx.ioSessions, session)
	} else {
		ctx.ioSessions[i] = session
	}

	return session
}

func (session *ioSession) End() uint {
	return uint(session.end())
}

func (ctx *contractExecutionContext) doIO(readGas int, WriteGas ...int) {
	writeGas := 0
	if len(WriteGas) > 0 {
		writeGas = WriteGas[0]
	}
	for _, session := range ctx.ioSessions {
		session.ioReadGas += readGas
		session.ioWriteGas += writeGas
	}
	ctx.ioReadGas += readGas
	ctx.ioWriteGas += writeGas
}

func (ctx *contractExecutionContext) Revert() {
	ctx.ledger.Revert()
	ctx.callSession.Rollback()
}

func (ctx *contractExecutionContext) SetGasUsage(gasUsed uint) {
	ctx.gasUsage = gasUsed
}

func (ctx *contractExecutionContext) Log(msg string) {
	ctx.doIO(len(msg))
	ctx.callSession.AppendLogs(ctx.env.ContractId, msg)
}

func (ctx *contractExecutionContext) EnvVar(key string) result.Result[string] {
	switch key {
	case "contract.id":
		return result.Ok(ctx.env.ContractId)
	case "contract.owner":
		return result.Ok(ctx.env.ContractOwner)
	case "tx.id": // tx ID
		return result.Ok(ctx.env.TxId)
	case "tx.index":
		return result.Ok(fmt.Sprint(ctx.env.Index))
	case "tx.op_index":
		return result.Ok(fmt.Sprint(ctx.env.OpIndex))
	case "tx.origin":
		fallthrough
	case "msg.sender":
		if len(ctx.env.RequiredAuths) > 0 {
			return result.Ok(ctx.env.RequiredAuths[0])
		}
		if len(ctx.env.RequiredPostingAuths) > 0 {
			return result.Ok(ctx.env.RequiredPostingAuths[0])
		}
		return result.Err[string](errors.Join(fmt.Errorf(contracts.ENV_VAR_ERROR), fmt.Errorf("no value for %s", key)))
	case "msg.required_auths":
		return result.Map(
			resultWrap(json.Marshal(ctx.env.RequiredAuths)),
			func(b []byte) string {
				return string(b)
			},
		)
	case "msg.required_posting_auths":
		return result.Map(
			resultWrap(json.Marshal(ctx.env.RequiredPostingAuths)),
			func(b []byte) string {
				return string(b)
			},
		)
	case "msg.payer":
		//TODO: implement payer logic
		if len(ctx.env.RequiredAuths) > 0 {
			return result.Ok(ctx.env.RequiredAuths[0])
		} else if len(ctx.env.RequiredPostingAuths) > 0 {
			return result.Ok(ctx.env.RequiredPostingAuths[0])
		}
	case "msg.caller":
		return result.Ok(ctx.env.Caller)
	case "intents":
		return result.Map(
			resultWrap(json.Marshal(ctx.env.Intents)),
			func(b []byte) string {
				return string(b)
			},
		)
	case "block.id": // block ID
		return result.Ok(ctx.env.BlockId)
	case "block.height":
		return result.Ok(fmt.Sprint(ctx.env.BlockHeight))
	case "block.timestamp":
		return result.Ok(ctx.env.Timestamp)
	}
	if ctx.env.PendulumOracle != nil {
		if v, ok := ctx.env.PendulumOracle[key]; ok {
			return envOracleValueToResult(v)
		}
	}
	return result.Err[string](
		errors.Join(
			fmt.Errorf(contracts.ENV_VAR_ERROR),
			fmt.Errorf("environment does not contain value for \"%s\"", key),
		),
	)
}

// GetEnv returns the environment variables in a standard contract format
func (ctx *contractExecutionContext) GetEnv() result.Result[string] {
	var payer string
	if len(ctx.env.RequiredAuths) > 0 {
		payer = ctx.env.RequiredAuths[0]
	} else if len(ctx.env.RequiredPostingAuths) > 0 {
		payer = ctx.env.RequiredPostingAuths[0]
	}

	if ctx.env.RequiredAuths == nil {
		ctx.env.RequiredAuths = []string{}
	}

	if ctx.env.RequiredPostingAuths == nil {
		ctx.env.RequiredPostingAuths = []string{}
	}

	envMap := map[string]interface{}{
		// contract section
		"contract.id":    ctx.env.ContractId,
		"contract.owner": ctx.env.ContractOwner,

		// tx section
		"tx.id":       ctx.env.TxId,
		"tx.index":    ctx.env.Index,
		"tx.op_index": ctx.env.OpIndex,

		// block section
		"block.id":        ctx.env.BlockId,
		"block.height":    ctx.env.BlockHeight,
		"block.timestamp": ctx.env.Timestamp,

		//msg section
		"msg.sender":                 ctx.env.Sender,
		"msg.required_auths":         ctx.env.RequiredAuths,
		"msg.required_posting_auths": ctx.env.RequiredPostingAuths,
		"msg.payer":                  payer,
		"msg.caller":                 ctx.env.Caller,
		"intents":                    ctx.env.Intents,
	}
	for k, v := range ctx.env.PendulumOracle {
		envMap[k] = v
	}

	envBytes, err := json.Marshal(envMap)
	if err != nil {
		return result.Err[string](
			errors.Join(fmt.Errorf(contracts.ENV_VAR_ERROR), fmt.Errorf("failed to marshal env map: %w", err)),
		)
	}
	return result.Ok(string(envBytes))
}

func (ctx *contractExecutionContext) SetState(key string, value string) result.Result[struct{}] {
	if ctx.stateKeyNoSlash && strings.Contains(key, "/") {
		return result.Err[struct{}](errors.Join(fmt.Errorf(contracts.SDK_ERROR), fmt.Errorf("state key %q contains '/': it would be stored as a directory the state loader cannot read back", key)))
	}
	if ctx.stateSizeBound {
		if len(key) > params.MAX_STATE_KEY_BYTES {
			return result.Err[struct{}](errors.Join(fmt.Errorf(contracts.SDK_ERROR), fmt.Errorf("state key of %d bytes is over the %d-byte limit", len(key), params.MAX_STATE_KEY_BYTES)))
		}
		if len(value) > params.MAX_STATE_VALUE_BYTES {
			return result.Err[struct{}](errors.Join(fmt.Errorf(contracts.SDK_ERROR), fmt.Errorf("state value of %d bytes is over the %d-byte limit", len(value), params.MAX_STATE_VALUE_BYTES)))
		}
	}
	newWriteToAdd := 0
	result.MapOrElse(
		ctx.GetState(key),
		func(err error) any { // key didn't exist before
			// new write key & value
			// no modifications
			newWriteToAdd = len(key) + len(value)
			return nil
		},
		func(prevValue string) any {
			if len(prevValue) < len(value) { // previous value is shorter than new value
				// new write value excluding previously written bytes
				// modification previous value
				newWriteToAdd = len(value) - len(prevValue)
				ctx.doIO(len(prevValue))
			} else {
				// no new write
				// modification value
				ctx.doIO(len(value))
			}
			return nil
		},
	)
	newWriteGas := ctx.callSession.IncSize(ctx.env.ContractId, newWriteToAdd)
	ctx.doIO(newWriteToAdd-newWriteGas, newWriteGas)
	ctx.callSession.GetStateStore(ctx.env.ContractId).Set(key, []byte(value))
	return result.Ok(struct{}{})
}

func (ctx *contractExecutionContext) GetState(key string) result.Result[string] {
	ctx.doIO(len(key))
	res := ctx.callSession.GetStateStore(ctx.env.ContractId).Get(key)
	if res == nil {
		return result.Ok("")
	}
	ctx.doIO(len(string(res)))
	return result.Ok(string(res))
}

func (ctx *contractExecutionContext) DeleteState(key string) result.Result[struct{}] {
	ctx.doIO(len(key))
	value := ctx.GetState(key).Unwrap()
	ctx.callSession.IncSize(ctx.env.ContractId, len(key)-len(value))
	ctx.callSession.GetStateStore(ctx.env.ContractId).Delete(key)
	return result.Ok(struct{}{})
}

func (ctx *contractExecutionContext) GetEphemState(contractId string, key string) result.Result[string] {
	c := contractId
	if c == "" {
		c = ctx.env.ContractId
	}
	res := ctx.callSession.GetStateStore(c).GetEphem(key)
	return result.Ok(string(res))
}

func (ctx *contractExecutionContext) SetEphemState(key string, value string) result.Result[struct{}] {
	ctx.callSession.GetStateStore(ctx.env.ContractId).SetEphem(key, []byte(value))
	return result.Ok(struct{}{})
}

func (ctx *contractExecutionContext) DeleteEphemState(key string) result.Result[struct{}] {
	ctx.callSession.GetStateStore(ctx.env.ContractId).DeleteEphem(key)
	return result.Ok(struct{}{})
}

func (ctx *contractExecutionContext) GetBalance(account string, asset string) int64 {
	getBal := ctx.ledger.GetBalance(account, ctx.env.BlockHeight, asset)

	return getBal
}

func (ctx *contractExecutionContext) PullBalance(from string, amount int64, asset string) result.Result[struct{}] {
	if len(ctx.env.RequiredAuths) == 0 {
		return result.Err[struct{}](
			errors.Join(fmt.Errorf(contracts.MISSING_REQ_AUTH), fmt.Errorf("no active authority")),
		)
	}
	switch from {
	case ctx.env.Caller, "":
		// NEW-GW-3 (0.17.0): the account being debited must itself have signed
		// with ACTIVE authority. Checking only that some active signer was
		// present let a dApp holding the user's posting key, plus any active key
		// of its own, drain the user. A contract pulling its own balance in a
		// nested call (caller "contract:...") is governed by the intents of the
		// call that reached it, as before. Runs before the token limit is
		// touched, so a refused pull never lowers it.
		if ctx.pullRequiresCallerActive && !strings.HasPrefix(ctx.env.Caller, "contract:") &&
			!slices.Contains(ctx.env.RequiredAuths, ctx.env.Caller) {
			return result.Err[struct{}](errors.Join(
				fmt.Errorf(contracts.MISSING_REQ_AUTH),
				fmt.Errorf("active authority of %s required to pull its funds (posting authority cannot move funds)", ctx.env.Caller),
			))
		}
		tokenLimit, ok := ctx.tokenLimits[asset]
		if !ok {
			return result.Err[struct{}](
				errors.Join(fmt.Errorf(contracts.LEDGER_INTENT_ERROR), fmt.Errorf("no caller intent for: %s", asset)),
			)
		}
		if amount > *tokenLimit {
			return result.Err[struct{}](
				errors.Join(
					fmt.Errorf(contracts.LEDGER_INTENT_ERROR),
					fmt.Errorf("amount (%d) is over remaining token limit (%d)", amount, *tokenLimit),
				),
			)
		}
		*tokenLimit -= amount
		from = ctx.env.Caller
	default:
		return result.Err[struct{}](
			errors.Join(errors.New(contracts.LEDGER_INTENT_ERROR), errors.New("user does not match caller")),
		)
	}

	// Reserve HBD for RC consumption only when the source is the RC payer.
	// Inter-contract pulls (from = "contract:...") originate from a contract
	// that isn't paying RCs, so no exclusion applies. The RC payer's free
	// tier (RC_HIVE_FREE_AMOUNT minus what's already frozen) covers part of
	// rcLimit without needing HBD backing — only the remainder is reserved.
	var transferOptions []ledgerSystem.TransferOptions
	if asset == "hbd" && !strings.HasPrefix(from, "contract:") {
		exclusion := ctx.rcLimit - ctx.rcFreeRemaining
		if exclusion > 0 {
			transferOptions = []ledgerSystem.TransferOptions{
				{Exclusion: exclusion},
			}
		}
	}
	res := ctx.ledger.ExecuteTransfer(ledgerSystem.OpLogEvent{
		To:     "contract:" + ctx.env.ContractId,
		From:   from,
		Amount: amount,
		Asset:  asset,
		// Memo   string `json:"mo" // TODO add in future
		Type: "transfer",

		//Not parted of compiled state
		// Id          string `json:"id"`
		Id:          ctx.env.TxId,
		BlockHeight: ctx.env.BlockHeight,
	}, transferOptions...)
	if !res.Ok {
		return result.Err[struct{}](errors.Join(fmt.Errorf(contracts.LEDGER_ERROR), fmt.Errorf("%s", res.Msg)))
	}
	return result.Ok(struct{}{})
}

func (ctx *contractExecutionContext) SendBalance(to string, amount int64, asset string) result.Result[struct{}] {
	res := ctx.ledger.ExecuteTransfer(ledgerSystem.OpLogEvent{
		From:   "contract:" + ctx.env.ContractId,
		To:     to,
		Amount: amount,
		Asset:  asset,
		// Memo   string `json:"mo" // TODO add in future
		Type: "transfer",

		//Not parted of compiled state
		// Id          string `json:"id"`
		Id:          ctx.env.TxId,
		BlockHeight: ctx.env.BlockHeight,
	})
	if !res.Ok {
		return result.Err[struct{}](errors.Join(fmt.Errorf(contracts.LEDGER_ERROR), fmt.Errorf("%s", res.Msg)))
	}
	return result.Ok(struct{}{})
}

func (ctx *contractExecutionContext) PendulumApplySwapFees(
	args wasm_context.PendulumSwapFeeArgs,
) result.Result[wasm_context.PendulumSwapFeeResult] {
	if ctx.pendulumApplier == nil {
		return result.Err[wasm_context.PendulumSwapFeeResult](
			errors.Join(fmt.Errorf(contracts.SDK_ERROR), fmt.Errorf("pendulum applier not configured")),
		)
	}
	// Construct the per-call accrual closure bound to the active ledger
	// session. The applier invokes it with the HBD amount to move from the
	// pool contract's account into the global pendulum:nodes bucket.
	// ExecuteTransfer is the same primitive hive.transfer / hive.draw use,
	// so the accrual is a paired (debit, credit) ledger op — no minting.
	//
	// Id matches the convention used by SendBalance/PullBalance: pass the
	// bare TxId. ledgerSession.AppendOplog disambiguates multiple
	// ExecuteTransfer calls in one session via its `idCache` (txId → txId:1
	// → txId:2 …); manually appending a tag here would bypass that
	// machinery and break callers that correlate ledger records by the
	// canonical {txId}[:N]#in/out shape.
	accrue := func(amountHBD int64) error {
		if amountHBD <= 0 {
			return nil
		}
		res := ctx.ledger.ExecuteTransfer(ledgerSystem.OpLogEvent{
			From:        "contract:" + ctx.env.ContractId,
			To:          ledgerSystem.PendulumNodesHBDBucket,
			Amount:      amountHBD,
			Asset:       "hbd",
			Type:        "transfer",
			Id:          ctx.env.TxId,
			BlockHeight: ctx.env.BlockHeight,
		})
		if !res.Ok {
			return errors.New(res.Msg)
		}
		return nil
	}
	args.Running = ctx.gateBuild(ctx.env.ContractBuild)
	return ctx.pendulumApplier.ApplySwapFees(ctx.env.ContractId, ctx.env.TxId, ctx.env.BlockHeight, args, accrue)
}

func (ctx *contractExecutionContext) WithdrawBalance(to string, amount int64, asset string) result.Result[struct{}] {
	res := ctx.ledger.Withdraw(ledgerSystem.WithdrawParams{
		From:   "contract:" + ctx.env.ContractId,
		To:     to,
		Amount: amount,
		Asset:  asset,
		// Memo   string `json:"mo" // TODO add in future

		//Not parted of compiled state
		// Id          string `json:"id"`
		Id:          ctx.env.TxId,
		BlockHeight: ctx.env.BlockHeight,
	})
	if !res.Ok {
		return result.Err[struct{}](errors.Join(fmt.Errorf(contracts.LEDGER_ERROR), fmt.Errorf("%s", res.Msg)))
	}
	return result.Ok(struct{}{})
}

func (ctx *contractExecutionContext) ContractStateGet(contractId string, key string) result.Result[string] {
	ctx.doIO(len(key))
	res := ctx.callSession.GetStateStore(contractId).Get(key)
	if res == nil {
		return result.Ok("")
	}
	resStr := string(res)
	ctx.doIO(len(resStr))
	return result.Ok(resStr)
}

// BuildOf is the build a contract version runs.
func BuildOf(c contracts.Contract) wasm_context.ContractBuild {
	return wasm_context.ContractBuild{Runtime: c.Runtime.String(), Code: c.Code}
}

// contractInfoTooMany stands in for the builds of a contract whose history is
// over params.CONTRACT_INFO_MAX_ROWS or CONTRACT_INFO_MAX_BUILDS. It is an entry
// of all_builds rather than a flag beside a cut or empty list, so a caller that
// only asks "is every entry approved?" refuses such a contract.
const contractInfoTooMany = "too_many"

// contractInfoAnswer is the answer of contracts.info. The field order is the wire
// order: the string enters contract execution on every node.
type contractInfoAnswer struct {
	// Owner and Build are those of the version calls run now; both are empty
	// while no version is active.
	Owner string `json:"owner"`
	Build string `json:"build"`
	// AllBuilds is every distinct build the contract ever had or has queued, in
	// the order they were submitted. A build counts from the block it was queued
	// in and stops counting only if it was cancelled, which is possible only
	// before it ran.
	AllBuilds []string `json:"all_builds"`
	// Queued: an update is waiting for its activation height.
	Queued bool `json:"queued"`
	// FeeGate: this contract may charge the pendulum swap fee now.
	FeeGate bool `json:"fee_gate"`
	// AllFeeOk: every entry of AllBuilds is an approved pool build.
	AllFeeOk bool `json:"all_fee_ok"`
}

// ContractInfo answers contracts.info (consensus 0.21.0): who owns a contract,
// which build it runs and every build it ever had, as of this transaction's
// block height. A contract cannot learn any of it from another's state, which
// the other's own code wrote: an owner can deploy one build, let it write
// whatever it likes, and update to a build people trust.
//
// "" means there is no such contract, like contracts.read on one.
func (ctx *contractExecutionContext) ContractInfo(contractId string) result.Result[string] {
	// Only a string shaped like a contract id reaches the database: the read
	// below blocks until it succeeds, so an input the database could reject must
	// not get there. Any other string can be of any length, so it pays per byte.
	if !contractIdShaped(contractId) {
		ctx.doIO(len(contractId))
		return result.Ok("")
	}
	rec, err := ctx.callSession.GetContractRecord(contractId, ctx.env.BlockHeight, params.CONTRACT_INFO_MAX_ROWS+1)
	if err != nil {
		return result.Err[string](errors.Join(fmt.Errorf(contracts.IC_CONTRT_GET_ERR), err))
	}
	if rec.Active == nil && len(rec.Versions) == 0 {
		return result.Ok("")
	}

	info := contractInfoAnswer{AllBuilds: []string{}}
	gate, haveGate := ctx.pendulumApplier.(wasm_context.PendulumPoolGate)
	if rec.Active != nil {
		build := BuildOf(*rec.Active)
		info.Owner, info.Build = rec.Active.Owner, build.String()
		info.FeeGate = haveGate && gate.MayApplySwapFees(contractId, ctx.gateBuild(build), ctx.env.BlockHeight)
	}
	allApproved := haveGate
	for _, v := range rec.Versions {
		if v.CancelledAt(ctx.env.BlockHeight) {
			continue
		}
		if v.ActivationHeight > ctx.env.BlockHeight {
			info.Queued = true
		}
		build := wasm_context.ContractBuild{Runtime: v.Runtime.String(), Code: v.Code}
		if slices.Contains(info.AllBuilds, build.String()) {
			continue
		}
		info.AllBuilds = append(info.AllBuilds, build.String())
		allApproved = allApproved && gate.PoolBuildApproved(ctx.gateBuild(build), ctx.env.BlockHeight)
	}
	if len(rec.Versions) > params.CONTRACT_INFO_MAX_ROWS || len(info.AllBuilds) > params.CONTRACT_INFO_MAX_BUILDS {
		info.AllBuilds, allApproved = []string{contractInfoTooMany}, false
	}
	info.AllFeeOk = allApproved && len(info.AllBuilds) > 0

	answer, err := json.Marshal(info)
	if err != nil {
		return result.Err[string](errors.Join(fmt.Errorf(contracts.SDK_ERROR), err))
	}
	return result.Ok(string(answer))
}

// contractIdShaped: 1 to 64 letters and digits. Contract ids are "vsc1" and 34
// base58 characters; the harness and the test networks use shorter names.
func contractIdShaped(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return true
}

// tryOutcome encodes the structured result a try/catch inter-contract call hands
// back to the caller (instead of trapping). The caller's SDK decodes the "ok"
// field to branch. gas is what the callee actually consumed — charged either way,
// since the callee really executed.
func tryOutcome(ok bool, errorCode contracts.ContractOutputError, errMsg, resultStr string, gas uint) wasm_types.WasmResultStruct {
	payload, _ := json.Marshal(struct {
		Ok        bool   `json:"ok"`
		Result    string `json:"result,omitempty"`
		ErrorCode string `json:"error_code,omitempty"`
		Error     string `json:"error,omitempty"`
	}{Ok: ok, Result: resultStr, ErrorCode: string(errorCode), Error: errMsg})
	return wasm_types.WasmResultStruct{Result: string(payload), Gas: gas}
}

func (ctx *contractExecutionContext) ContractCall(
	contractId string,
	method string,
	payload string,
	options string,
) wasm_types.WasmResult {
	nextRecursion := ctx.recursion + 1
	if nextRecursion > params.CONTRACT_CALL_MAX_RECURSION_DEPTH {
		return result.Err[wasm_types.WasmResultStruct](
			errors.Join(fmt.Errorf(contracts.IC_RCSE_LIMIT_HIT), fmt.Errorf("call recursion limit hit")),
		)
	}
	payloadJson := json.RawMessage(payload)
	if !utf8.Valid(payloadJson) {
		return result.Err[wasm_types.WasmResultStruct](
			errors.Join(fmt.Errorf(contracts.IC_INVALD_PAYLD), fmt.Errorf("payload does not parse to a UTF-8 string")),
		)
	}
	opts := contracts.ICCallOptions{
		Intents: []contracts.Intent{},
	}
	json.Unmarshal([]byte(options), &opts)

	return result.Flatten(result.Map(
		ctx.callSession.GetContractFromDb(contractId, ctx.env.BlockHeight),
		func(ct contract_session.ContractWithCode) wasm_types.WasmResult {
			w := wasm_runtime_ipc.New()
			w.Init()
			// Pentest finding N-L3: gasRemain and gasUsage are
			// uint; bare subtraction wraps to a near-MaxUint64
			// value if gasUsage exceeds gasRemain, handing a
			// child contract call essentially unlimited gas.
			// Clamp at zero so the child gets at most what's left.
			var gasRemaining uint
			if ctx.gasRemain > ctx.gasUsage {
				gasRemaining = ctx.gasRemain - ctx.gasUsage
			}

			ctxValue := New(Environment{
				ContractId:           contractId,
				ContractOwner:        ct.Info.Owner,
				ContractBuild:        BuildOf(ct.Info),
				BlockHeight:          ctx.env.BlockHeight,
				TxId:                 ctx.env.TxId,
				BlockId:              ctx.env.BlockId,
				Index:                ctx.env.Index,
				OpIndex:              ctx.env.OpIndex,
				Timestamp:            ctx.env.Timestamp,
				RequiredAuths:        ctx.env.RequiredAuths,
				RequiredPostingAuths: ctx.env.RequiredPostingAuths,
				Caller:               "contract:" + ctx.env.ContractId,
				Sender:               ctx.env.Sender,
				Intents:              opts.Intents,
				// Propagate the pendulum oracle env so a contract reached via
				// contracts.call can still read pendulum.* keys through
				// system.get_env / get_env_key.
				PendulumOracle: ctx.env.PendulumOracle,
			}, ctx.rcLimit, 0, gasRemaining, ctx.ledger, ctx.callSession, nextRecursion,
				// Propagate the pendulum applier into the nested context.
				// Without this, a pool contract reached via contracts.call
				// (e.g. router → pair) calls system.pendulum_apply_swap_fees
				// against a nil applier and gets "pendulum applier not
				// configured". When the parent context has no applier (e.g.
				// the GraphQL simulate path), this propagates nil — same
				// behaviour as before, just now consistent across the call depth.
				WithPendulumApplier(ctx.pendulumApplier),
				WithTryCatch(ctx.tryCatchActive),
				// Propagate the BRK-2 gate so a nested contract call sees the same
				// TssGetKey output format as the top-level tx (fork-safe at depth).
				WithVaultRotationV2(ctx.vaultRotationV2Active),
				WithKeyReshared(ctx.keyResharedActive),
				WithSp1WorkPricing(ctx.sp1WorkPricing),
				// A pool reached through the router swaps in the nested context.
				WithBigSwapAmounts(ctx.bigSwapAmounts),
				// A contract reached through contracts.call stores at the price
				// of the transaction that called it (router -> pool -> mapping
				// contract): without this its writes would stay at the original
				// price while the caller's own were charged the new one.
				WithIoWriteRcCost(ctx.ioWriteRcCost),
				// The nested contract's writes are bounded like the caller's.
				WithStateSizeBound(ctx.stateSizeBound),
				WithStateKeySlashRefused(ctx.stateKeyNoSlash),
				// From 0.16.0 the nested contract may create a TSS key only if
				// it is on the caller's allowlist; before, it ran unrestricted.
				WithTssKeyAllowlist(ctx.nestedTssKeyAllowlist()),
				WithTssKeyAllowlistNested(ctx.tssKeyAllowlistNested),
				// NEW-GW-3: the nested context's caller is "contract:...", which
				// the rule exempts, but carry the flag so depth never changes it.
				WithPullRequiresCallerActive(ctx.pullRequiresCallerActive),
				WithNestedCallOverhead(ctx.nestedCallOverhead > 0),
				WithStrictIntentLimits(ctx.strictIntentLimits),
				WithStrictSavingsIntentLimits(ctx.strictSavingsIntentLimits),
				// The callee's module is admitted by the same guard as the caller's:
				// a nested call must not be a way around it.
				WithWasmAdmissionGuard(ctx.wasmAdmissionGuard),
				// One instruction budget for the whole call tree (row 4): the callee
				// gets what is left of the caller's, as it gets what is left of its gas.
				WithTxComputeBudget(ctx.computeBudget),
				// The callee's ephem_db calls cost what the caller's do.
				WithEphemCallPriced(ctx.ephemCallPriced),
				// The router checks a pool, and the pool swaps, in nested contexts.
				WithContractInfo(ctx.contractInfo),
				WithPoolBuildGate(ctx.poolBuildGate),
				withInstrBudget(ctx.childInstrBudget()))

			callPayload := payload
			json.Unmarshal([]byte(payloadJson), &callPayload)

			wasmCtx := context.WithValue(
				context.WithValue(context.Background(), wasm_context.WasmExecCtxKey, ctxValue),
				wasm_context.WasmExecCodeCtxKey,
				hex.EncodeToString(ct.Code),
			)
			// try/catch (ICCallOptions.Try): snapshot state + ledger just before
			// the callee runs, so a revert can be unwound without disturbing the
			// caller. Gated on the chain-active consensus version (tryCatchActive);
			// when inactive, or Try unset, the legacy abort-propagates path runs.
			tryMode := opts.Try && ctx.tryCatchActive
			var stateSnap *contract_session.CallSnapshot
			var ledgerSp ledgerSystem.LedgerSavepoint
			if tryMode {
				stateSnap = ctx.callSession.Snapshot()
				if ctx.ledger != nil {
					ledgerSp = ctx.ledger.Savepoint()
				}
			}

			res := w.Execute(wasmCtx, gasRemaining, method, callPayload, ct.Info.Runtime)
			if ctx.computeBudget {
				// What the callee's tree spent comes off this caller's budget,
				// whether it succeeded or failed (it really executed).
				ctx.childInstr += ctxValue.instrConsumed()
			}
			if res.Error != nil {
				if tryMode {
					// Roll back every state/ledger effect of the failed callee and
					// hand the caller a structured failure instead of trapping. Gas
					// (res.Gas) is still charged — the callee really executed.
					ctx.callSession.Restore(stateSnap)
					if ctx.ledger != nil {
						ctx.ledger.RestoreSavepoint(ledgerSp)
					}
					return result.Ok(tryOutcome(false, res.ErrorCode, *res.Error, "", res.Gas+ctx.nestedCallOverhead))
				}
				return result.Err[wasm_types.WasmResultStruct](
					errors.Join(
						fmt.Errorf("%s", res.ErrorCode),
						fmt.Errorf("%s", *res.Error),
						fmt.Errorf("%d", res.Gas+ctx.nestedCallOverhead),
					),
				)
			}
			if tryMode {
				return result.Ok(tryOutcome(true, "", "", res.Result, res.Gas+ctx.nestedCallOverhead))
			}
			res.Gas += ctx.nestedCallOverhead
			return result.Ok(res)
		},
	))
}

// ContractMayCreateTssKey reports whether contractId may create a TSS key under
// the given allowlist (KEY-SPAM-1 / 18j).
//
// A nil or empty allowlist is UNRESTRICTED: that is both the pre-activation
// state (the state engine passes nil until consensus 0.13.0) and how test
// networks are configured, so this must stay permissive or the gate would not
// be fork-safe. Membership is an exact match, never a prefix.
//
// Exported and kept separate from TssCreateKey so the decision is testable on
// its own: TssCreateKey's success path writes a session log, which needs a real
// datalayer, and that scaffolding would obscure what is being asserted.
func ContractMayCreateTssKey(allowlist []string, contractId string) bool {
	if len(allowlist) == 0 {
		return true
	}
	for _, id := range allowlist {
		if id == contractId {
			return true
		}
	}
	return false
}

func (ctx *contractExecutionContext) TssCreateKey(keyId string, keyType string, epochs uint64) result.Result[string] {
	// KEY-SPAM-1 (18j): the only checks before this were that the key name was
	// alphanumeric and the type was eddsa/ecdsa, for 1,000,000 gas. Any contract
	// could mint unlimited keys; every "created" key becomes a keygen at each
	// rotate block with no cap and no expiry, and each keygen waits for
	// pre-parameters holding tssMgr.lock, so N junk keys hold that lock for
	// about N minutes while every reshare and sign tick in between is dropped.
	//
	// Enforced here rather than in the SDK functions because both the `tss` and
	// `tss_v2` namespaces funnel through this one method, so neither namespace
	// can be left behind.
	//
	// nil/empty allowlist = unrestricted, which is both the pre-activation state
	// and the test-network configuration.
	if !ContractMayCreateTssKey(ctx.tssKeyContractAllowlist, ctx.env.ContractId) {
		return result.Err[string](errors.New("contract not permitted to create TSS keys"))
	}

	fullKey := ctx.env.ContractId + "-" + keyId
	_, err := findTssKeyOrBlock(ctx.callSession, fullKey)

	if err == mongo.ErrNoDocuments {
		ctx.callSession.AppendTssLog(ctx.env.ContractId, tss_db.TssOp{
			Type:   "create",
			KeyId:  fullKey,
			Args:   keyType,
			Epochs: epochs,
		})
		return result.Ok("created")
	}
	if err == nil {
		return result.Ok("already_exists")
	}
	return result.Err[string](errors.New("runtime error"))
}

func (ctx *contractExecutionContext) TssRenewKey(keyId string, additionalEpochs uint64) result.Result[string] {
	fullKey := ctx.env.ContractId + "-" + keyId
	key, err := findTssKeyOrBlock(ctx.callSession, fullKey)

	if err == mongo.ErrNoDocuments {
		return result.Err[string](errors.New("key not found"))
	}
	if err != nil {
		return result.Err[string](errors.New("runtime error"))
	}
	if key.Status == tss_db.TssKeyRetired {
		return result.Err[string](errors.New("key is retired and cannot be renewed"))
	}
	// Active keys with no expiry were intentionally created without a lifespan and cannot be renewed.
	// Deprecated keys with ExpiryEpoch==0 are legacy keys — renewal is allowed and the state engine
	// will base the new expiry on the current epoch.
	if key.Status == tss_db.TssKeyActive && key.ExpiryEpoch == 0 {
		return result.Err[string](errors.New("key has no expiry to renew"))
	}

	ctx.callSession.AppendTssLog(ctx.env.ContractId, tss_db.TssOp{
		Type:   "renew",
		KeyId:  fullKey,
		Epochs: additionalEpochs,
	})
	return result.Ok("renewed")
}

func (ctx *contractExecutionContext) TssGetKey(keyId string) result.Result[string] {
	fullKey := ctx.env.ContractId + "-" + keyId

	tssKey, err := findTssKeyOrBlock(ctx.callSession, fullKey)

	var status string
	if err == mongo.ErrNoDocuments {
		status = "null"
	}

	status = tssKey.Status

	res := status
	if status == tss_db.TssKeyActive || status == tss_db.TssKeyDeprecated || status == "deleted" {
		res += "," + tssKey.PublicKey
		res += "," + string(tssKey.Algo)
		// BRK-2 (D1, activation-gated): expose the check-signature flag as a 4th
		// CSV field so the contract's attestPrimaryKey can require a produced +
		// verified signature before activating a vault generation. Appended ONLY
		// when vault-rotation-v2 is chain-active; otherwise the return is the
		// byte-identical legacy 3-field string (no rolling-deploy fork, no
		// historical-re-exec break). Backward-compatible: existing callers read
		// parts[0]/[1]/[2] and ignore extra fields.
		if ctx.vaultRotationV2Active {
			if tssKey.SignatureVerified {
				res += ",1"
			} else {
				res += ",0"
			}
			// 0.11.0: a fifth field, whether the key has been handed to a
			// committee by a reshare since its keygen. The BTC vault refuses to
			// start a migration into a key that has not.
			if ctx.keyResharedActive {
				if keyResharedSinceKeygen(ctx.callSession.TssCommitments, fullKey, tssKey) {
					res += ",1"
				} else {
					res += ",0"
				}
			}
		}
	}

	return result.Ok(res)
}

// findTssKeyOrBlock is FindKey for the TSS host calls (TSSKEY-READERR-1, row
// 35). A transient read error used to give the contract a different answer on
// that node only: TssGetKey "" instead of "active,<pub>,...", TssKeySign "fail"
// with no sign op, TssCreateKey / TssRenewKey "runtime error". It now blocks
// and retries until the DB answers (the G4 fail-stop rule), so every node
// returns what the data says. "Not found" (mongo.ErrNoDocuments) and a decode
// failure are the same on every node and are returned unchanged. A healthy
// node's answers are byte-identical to before.
// In a dry run (cs.SetFailFast) the read is tried once: a transient error is
// returned (the host call then fails) and recorded on the session, so the
// preview reports "node database unavailable" instead of hanging.
func findTssKeyOrBlock(cs *contract_session.CallSession, fullKey string) (tss_db.TssKey, error) {
	var key tss_db.TssKey
	var miss error
	keys := cs.TssKeys
	cs.ReadRetry("TssKeys.FindKey("+fullKey+")", func() error {
		k, err := keys.FindKey(fullKey)
		if err != nil && !failstop.IsDeterministicMiss(err) {
			return err
		}
		key, miss = k, err
		return nil
	})
	if miss == nil && key.Id == "" && cs.DbErr() != nil {
		return key, cs.DbErr()
	}
	return key, miss
}

// keyResharedSinceKeygen reports whether key's epoch has moved past the keygen
// that created it, which only an accepted reshare does (the state engine
// advances the epoch on a reshare and refuses a second keygen for an active
// key). The creating keygen is the keygen commitment that carries the key's own
// public key; derived from commitments and the key record, which every node
// writes identically, so no node-local state can make two nodes disagree. A
// transient read error blocks and retries rather than answer differently from
// the other nodes; a record that cannot decode is the same on every node and
// reads as "not reshared".
func keyResharedSinceKeygen(commitments tss_db.TssCommitments, keyId string, key tss_db.TssKey) bool {
	if commitments == nil || key.PublicKey == "" {
		return false
	}
	var keygens []tss_db.TssCommitment
	for delay := 100 * time.Millisecond; ; {
		var err error
		keygens, err = commitments.FindCommitmentsSimple(&keyId, []string{"keygen"}, nil, nil, nil, 0)
		if err == nil {
			break
		}
		if errors.Is(err, db.ErrDecode) {
			return false
		}
		tssLog.Error("TssGetKey: commitment read failed; retrying until the DB recovers", "keyId", keyId, "retryIn", delay.String(), "err", err)
		time.Sleep(delay)
		if delay < 30*time.Second {
			delay *= 2
		}
	}
	created := false
	var createdEpoch uint64
	for _, c := range keygens {
		if c.PublicKey == nil || *c.PublicKey != key.PublicKey {
			continue
		}
		if !created || c.Epoch < createdEpoch {
			created, createdEpoch = true, c.Epoch
		}
	}
	return created && key.Epoch > createdEpoch
}

func (ctx *contractExecutionContext) TssKeySign(keyId string, msg string) result.Result[string] {
	fullKey := ctx.env.ContractId + "-" + keyId

	keyInfo, err := findTssKeyOrBlock(ctx.callSession, fullKey)

	if err == mongo.ErrNoDocuments {
		tssLog.Verbose("key sign rejected: key not found", "keyId", fullKey)
		return result.Ok("fail")
	}

	if keyInfo.Status != tss_db.TssKeyActive {
		tssLog.Verbose("key sign rejected: not active", "keyId", fullKey, "status", keyInfo.Status)
		return result.Ok("fail")
	}

	ctx.callSession.AppendTssLog(ctx.env.ContractId, tss_db.TssOp{
		Type:  "sign",
		KeyId: fullKey,
		Args:  msg,
	})
	return result.Ok("ok")
}

// envOracleValueToResult stringifies values from PendulumOracle for system.get_env_key.
//
// Float values are intentionally NOT supported: every pendulum.* numeric key
// is integer-typed (basis points or raw counts) so wasm contracts always see
// a deterministic integer string. A float in this map is a programmer error
// upstream — surfaced as ENV_VAR_ERROR rather than silently formatted.
func envOracleValueToResult(v interface{}) result.Result[string] {
	switch t := v.(type) {
	case string:
		return result.Ok(t)
	case bool:
		return result.Ok(strconv.FormatBool(t))
	case int:
		return result.Ok(strconv.Itoa(t))
	case int32:
		return result.Ok(strconv.FormatInt(int64(t), 10))
	case int64:
		return result.Ok(strconv.FormatInt(t, 10))
	case uint:
		return result.Ok(strconv.FormatUint(uint64(t), 10))
	case uint32:
		return result.Ok(strconv.FormatUint(uint64(t), 10))
	case uint64:
		return result.Ok(strconv.FormatUint(t, 10))
	case []string:
		b, err := json.Marshal(t)
		if err != nil {
			return result.Err[string](errors.Join(fmt.Errorf(contracts.ENV_VAR_ERROR), err))
		}
		return result.Ok(string(b))
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return result.Err[string](errors.Join(fmt.Errorf(contracts.ENV_VAR_ERROR), err))
		}
		return result.Ok(string(b))
	}
}

// wrap the result of json.Marshal as used by EnvVar(), joins with ENV_VAR_ERROR symbol if Err
func resultWrap[T any](res T, err error) result.Result[T] {
	if err != nil {
		return result.Err[T](errors.Join(fmt.Errorf(contracts.ENV_VAR_ERROR), err))
	}
	return result.Ok(res)
}
