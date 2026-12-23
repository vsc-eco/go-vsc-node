package wasm_context

import (
	"math/big"
	wasm_types "vsc-node/modules/wasm/types"

	"github.com/JustinKnueppel/go-result"
)

type contextKey string

const WasmExecCtxKey = contextKey("exec")
const WasmExecCodeCtxKey = contextKey("exec-code")

type IOSession interface {
	End() uint
}

// PendulumSwapFeeArgs is the input the pool contract passes to
// system.pendulum_apply_swap_fees. Quantities are base units (int64);
// asset tags are lowercase strings ("hbd", "hive", etc.). The contract
// passes only the swap inputs; the SDK derives gross output, base CLP,
// base protocol fee, and the stabilizer push direction internally on the
// output side — matching the existing pre-pendulum contract math where
// both fee components live in the output asset.
//
// The "exacerbates" hint that older spec drafts asked the contract to
// supply is now derived from the snapshot's s and the swap direction
// (HBD-in raises s, HBD-out lowers s). Letting a contract pass it would
// be a non-determinism vector.
type PendulumSwapFeeArgs struct {
	// Running is the build the calling contract runs, for the gate by approved
	// pool build (0.21.0, PoolBuildGateActive). The execution context sets it
	// from the contract's own record and nothing the contract sends reaches it.
	// The zero value (below 0.21.0) matches no approved build.
	Running ContractBuild

	AssetIn  string
	AssetOut string
	X        int64 // user input, base units
	XReserve int64 // pre-swap input-side reserves
	YReserve int64 // pre-swap output-side reserves
	// Curve, Amp, DecIn, DecOut: a StableSwap pool's own parameters, as the
	// contract sent them (raw JSON values, e.g. `"stable"`, `"100"` or `100`).
	// Read only from consensus 0.13.0
	// (StableSwapActive); below it they are ignored exactly as a binary that
	// predates them ignores the JSON keys, so a contract cannot split the
	// fleet by sending them early.
	Curve  string
	Amp    string
	DecIn  string
	DecOut string
	// XBig, XReserveBig, YReserveBig (0.13.0, BigSwapAmountsActive): the
	// amounts as big integers. When set the applier reads these instead of
	// X/XReserve/YReserve and answers in PendulumSwapFeeResult.Big.
	XBig        *big.Int
	XReserveBig *big.Int
	YReserveBig *big.Int
	// XDec, XReserveDec, YReserveDec: the same amounts as the contract sent
	// them, checked to be base-10 integers but not parsed. The applier parses
	// them into the three above after its whitelist check.
	XDec        string
	XReserveDec string
	YReserveDec string
}

// ContractBuild identifies what a contract executes: the module's CID and the
// runtime it runs under. The deployer names both, and one module under another
// runtime reads its strings differently, so either alone does not say what ran.
type ContractBuild struct {
	Runtime string
	Code    string
}

// String is the form contracts.info answers with, "go:bafk...".
func (b ContractBuild) String() string {
	if b == (ContractBuild{}) {
		return ""
	}
	return b.Runtime + ":" + b.Code
}

// PendulumSwapFeeBig is a big-amount answer (0.13.0): the output-side
// amounts, which need not fit int64.
type PendulumSwapFeeBig struct {
	UserOutput          *big.Int
	NewXReserve         *big.Int
	NewYReserve         *big.Int
	NetworkCreditOutput *big.Int
	LpShareOutput       *big.Int
	NodeShareOutput     *big.Int
}

// PendulumSwapFeeResult is the SDK method's return shape. The contract
// updates its reserves to (NewXReserve, NewYReserve), pays UserOutput to
// the user, and adds NetworkCreditOutput to its single output-asset
// network-share accumulator. The SDK has already credited
// NodeBucketCreditedHBD to pendulum:nodes:HBD.
type PendulumSwapFeeResult struct {
	UserOutput  int64
	NewXReserve int64
	NewYReserve int64
	// NetworkCreditOutput is the 25% network cut on (totalCLP + totalProtocol),
	// in the output asset of the swap (since both fee components live on the
	// output side under the unified model).
	NetworkCreditOutput   int64
	NodeBucketCreditedHBD int64
	// LpShareOutput is the fee retained for LPs (output units): the LP-kept
	// portions of both the CLP and protocol pots after the network cut. It
	// stays in the pool reserves. NodeShareOutput is the node-runner share
	// (output units) before the HBD conversion, i.e. the node portions of
	// both pots. Together with NetworkCreditOutput they reconcile the fee:
	// LpShareOutput + NodeShareOutput + NetworkCreditOutput == grossOut - UserOutput.
	LpShareOutput   int64
	NodeShareOutput int64
	// Curve is "stable" when the swap was priced on the StableSwap curve,
	// empty otherwise (and then absent from the JSON, as before 0.13.0).
	Curve string
	// Big carries the output-side amounts when the swap was given big
	// amounts (0.13.0); the int64 amount fields are then unset.
	Big *PendulumSwapFeeBig
	// MultiplierBps is the stabilizer multiplier m the SDK applied to the base
	// protocol fee, in basis points (10000 = 1.0). SAfterBps is the geometry
	// ratio s = V/E sampled at the snapshot the swap consumed, also in bps.
	MultiplierBps int64
	SAfterBps     int64
}

// AccrueNodeBucketFn is the callback the applier invokes to move the
// node-runner share from the pool contract's HBD ledger account into the
// global `pendulum:nodes` bucket. The execution context constructs this
// closure per-call, binding it to the active LedgerSession so the transfer
// rides on the same rollback unit as the rest of the swap's ledger effects.
//
// Implementations MUST debit the source contract's HBD balance and credit
// the bucket atomically — i.e., a paired (debit, credit) ledger op pair, not
// a unilateral mint. Returning a non-nil error aborts the swap; the wasm
// runtime surfaces the failure to the contract caller.
type AccrueNodeBucketFn func(amountHBD int64) error

// PendulumApplier is the per-call entry point the SDK uses to delegate the
// swap-time fee math + accrual. State engine constructs a concrete
// implementation holding the snapshot DB and whitelist; the per-call ledger
// movement is delegated through the AccrueNodeBucketFn the execution context
// supplies. nil is permitted (e.g. GraphQL read-path simulation) and causes
// the SDK method to return ErrUnimplemented.
type PendulumApplier interface {
	ApplySwapFees(
		contractID, txID string,
		blockHeight uint64,
		args PendulumSwapFeeArgs,
		accrueNodeBucket AccrueNodeBucketFn,
	) result.Result[PendulumSwapFeeResult]
}

// PendulumPoolGate says who may charge the swap fee, for contracts.info
// (consensus 0.21.0). The node's applier implements it. It is not part of
// PendulumApplier so that the appliers contract repos fake in their tests stay
// valid; an applier without it approves nothing.
type PendulumPoolGate interface {
	// MayApplySwapFees reports whether ApplySwapFees lets a contract in: its id
	// is on the pool list at blockHeight, or running is an approved pool build.
	MayApplySwapFees(contractID string, running ContractBuild, blockHeight uint64) bool
	// PoolBuildApproved reports whether build is an approved pool build at
	// blockHeight.
	PoolBuildApproved(build ContractBuild, blockHeight uint64) bool
}

type ExecContextValue interface {
	ContractCall(contractId string, method string, payload string, options string) wasm_types.WasmResult
	ContractStateGet(contractId string, key string) result.Result[string]
	// ContractInfo answers contracts.info (consensus 0.21.0).
	ContractInfo(contractId string) result.Result[string]
	// ContractInfoActive reports whether this execution has contracts.info. When
	// false the VM does not register the function (consensus 0.21.0).
	ContractInfoActive() bool
	DeleteEphemState(key string) result.Result[struct{}]
	DeleteState(key string) result.Result[struct{}]
	EnvVar(key string) result.Result[string]
	GetBalance(account string, asset string) int64
	GetEnv() result.Result[string]
	GetEphemState(contractId string, key string) result.Result[string]
	GetState(key string) result.Result[string]
	IOGas() int
	IOSession() IOSession
	Log(msg string)
	PullBalance(from string, amount int64, asset string) result.Result[struct{}]
	Revert()
	SendBalance(to string, amount int64, asset string) result.Result[struct{}]
	SetGasUsage(gasUsed uint)
	SetEphemState(key string, value string) result.Result[struct{}]
	SetState(key string, value string) result.Result[struct{}]
	WithdrawBalance(to string, amount int64, asset string) result.Result[struct{}]
	TssCreateKey(keyId string, keyType string, epochs uint64) result.Result[string]
	TssRenewKey(keyId string, additionalEpochs uint64) result.Result[string]
	TssGetKey(keyId string) result.Result[string]
	// Sp1WorkPricingActive reports whether sp1_verify_groth16 is priced by work
	// (consensus 0.10.0) rather than at the legacy flat cost.
	Sp1WorkPricingActive() bool
	// BigSwapAmountsActive reports whether pendulum_apply_swap_fees takes big
	// amounts (consensus 0.13.0, SP-0d).
	BigSwapAmountsActive() bool
	// WasmAdmissionGuardActive reports whether a contract module must pass
	// modules/wasm/guard before WasmEdge loads it (consensus 0.19.0, row 5c).
	WasmAdmissionGuardActive() bool
	// TxComputeBudgetActive reports whether this call tree shares one
	// instruction budget (consensus 0.19.0, row 4).
	TxComputeBudgetActive() bool
	// EphemCallPricedActive reports whether every ephem_db host call pays
	// params.EPHEM_CALL_BASE_GAS (consensus 0.19.0).
	EphemCallPricedActive() bool
	// InstrLimit is the instruction cost this VM may still reach: the call
	// tree's budget less what its nested calls already used.
	InstrLimit() uint
	// SetInstrUsage records the instruction cost this VM has spent so far.
	SetInstrUsage(n uint)
	TssKeySign(keyId string, msg string) result.Result[string]
	PendulumApplySwapFees(args PendulumSwapFeeArgs) result.Result[PendulumSwapFeeResult]
}
