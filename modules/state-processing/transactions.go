package state_engine

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"vsc-node/lib/datalayer"
	"vsc-node/lib/dids"
	"vsc-node/modules/common"
	"vsc-node/modules/common/common_types"
	"vsc-node/modules/common/consensusversion"
	"vsc-node/modules/common/delegationmode"
	"vsc-node/modules/common/params"
	systemconfig "vsc-node/modules/common/system-config"
	contract_execution_context "vsc-node/modules/contract/execution-context"
	contract_session "vsc-node/modules/contract/session"
	wasm_runtime_ipc "vsc-node/modules/wasm/runtime_ipc"

	"vsc-node/modules/db/vsc/contracts"
	"vsc-node/modules/db/vsc/transactions"
	safetyslash "vsc-node/modules/incentive-pendulum/safety_slash"
	pendulumsettlement "vsc-node/modules/incentive-pendulum/settlement"
	ledgerSystem "vsc-node/modules/ledger-system"
	rcSystem "vsc-node/modules/rc-system"
	transactionpool "vsc-node/modules/transaction-pool"
	wasm_context "vsc-node/modules/wasm/context"

	blocks "github.com/ipfs/go-block-format"

	"github.com/ipfs/go-cid"
	dagCbor "github.com/ipfs/go-ipld-cbor"
	mh "github.com/multiformats/go-multihash"
)

type CustomJson struct {
	Id                   string   `json:"id"`
	RequiredAuths        []string `json:"required_auths"`
	RequiredPostingAuths []string `json:"required_posting_auths"`
	Json                 []byte   `json:"json"`
}

type TxVscCallContract struct {
	Self  TxSelf
	NetId string `json:"net_id"`

	Caller     string             `json:"caller"`
	ContractId string             `json:"contract_id"`
	Action     string             `json:"action"`
	Payload    json.RawMessage    `json:"payload"`
	RcLimit    uint64             `json:"rc_limit"`
	Intents    []contracts.Intent `json:"intents"`
}

func errorToTxResult(err error, RCs int64) TxResult {
	return TxResult{
		Success: false,
		Ret:     err.Error(),
		RcUsed:  RCs,
	}
}

// ExecuteTx implements VSCTransaction.
func (t TxVscCallContract) ExecuteTx(
	se common_types.StateEngine,
	ledgerSession ledgerSystem.LedgerSession,
	rcSession rcSystem.RcSession,
	callSession *contract_session.CallSession,
	rcPayer string,
) TxResult {
	if t.NetId != se.SystemConfig().NetId() {
		return errorToTxResult(fmt.Errorf("wrong net ID"), 100)
	}

	// review2 LOW #70/#110: the contract-call payload was only UTF-8
	// checked, with no explicit length cap — the node implicitly relied
	// on Hive's ~8KB custom_json limit. Enforce an explicit cap here,
	// before any contract fetch or execution, so the bound holds
	// deterministically on every node regardless of the ingest path.
	if len(t.Payload) > params.MAX_CONTRACT_PAYLOAD_SIZE {
		return errorToTxResult(
			fmt.Errorf("payload exceeds maximum size of %d bytes", params.MAX_CONTRACT_PAYLOAD_SIZE),
			100,
		)
	}

	info, exists := se.GetContractInfo(t.ContractId, t.Self.BlockHeight)

	if !exists {
		return errorToTxResult(fmt.Errorf("contract not found"), 100)
	}

	c, err := cid.Decode(info.Code)
	if err != nil {
		return errorToTxResult(err, 100)
	}

	node, err := se.DataLayer().Get(c, nil)
	if err != nil {
		return errorToTxResult(err, 100)
	}

	code := node.RawData()

	hasMinRCs, availableGas, _ := rcSession.CanConsume(rcPayer, t.Self.BlockHeight, 100)

	// 0.18.0 (RC-SLOT-GATE-1): CanConsume reads the payer's committed RC record
	// and the slot's ledger, but not what this slot has already charged it —
	// that total only reaches the record when the slot closes. Without
	// subtracting it, every call of a slot is handed the payer's full RC as its
	// gas budget, and a payer can buy N times its RC in execution by splitting
	// its calls across the ten blocks of one slot while the end-of-slot clamp
	// takes its RC once. availableGas is what is left after the 100 RC
	// minimum, so a negative result is exactly a payer that can no longer meet
	// the minimum.
	if consensusversion.SlotAwareRcGateActive(se.ActiveConsensusVersion(t.Self.BlockHeight)) {
		availableGas -= se.RcChargedInSlot(rcPayer)
		if availableGas < 0 {
			availableGas = 0
			hasMinRCs = false
		}
	}

	if !hasMinRCs {
		return errorToTxResult(fmt.Errorf("minimum RC requirement is not met. RCs available: %d", availableGas), 100)
	}

	gas := min(uint64(availableGas), t.RcLimit)

	// Cap gas to prevent overflow when multiplied by CYCLE_GAS_PER_RC.
	// uint64 (not platform-dependent uint) so the bound is identical on
	// every node regardless of architecture.
	const maxGas = ^uint64(0) / params.CYCLE_GAS_PER_RC
	if gas > maxGas {
		gas = maxGas
	}

	// gasCycles is the cycle-denominated gas budget. The uint64->uint
	// narrowing is forced by WasmEdge's gas meter (SetCostLimit/GetTotalCost
	// are uint) and is sound under two invariants: (1) nodes only run on
	// 64-bit, where uint == uint64, so the cast is lossless; (2) the maxGas
	// cap above keeps gas*CYCLE_GAS_PER_RC within uint64, so the multiply
	// cannot overflow.
	gasCycles := uint(gas * params.CYCLE_GAS_PER_RC)

	var caller string = t.Caller
	if caller == "" {
		if len(t.Self.RequiredAuths) > 0 {
			caller = t.Self.RequiredAuths[0]
		} else if len(t.Self.RequiredPostingAuths) > 0 {
			caller = t.Self.RequiredPostingAuths[0]
		}
	} else if !slices.Contains(t.Self.RequiredAuths, t.Caller) && !slices.Contains(t.Self.RequiredPostingAuths, t.Caller) {
		return errorToTxResult(fmt.Errorf("caller is not in required_auths or required_posting_auths"), 100)
	}

	w := wasm_runtime_ipc.New()
	w.Init()

	// ensure entrypoint contract is appended to outputs regardless of state access or logs
	callSession.GetContractSession(t.ContractId)

	// Resolve the chain-active consensus version ONCE. Two gates below read it, and
	// it costs an election lookup, so resolving it per-gate would double that on
	// every contract call — and would leave two reads that could, in principle,
	// disagree.
	activeVersion := se.ActiveConsensusVersion(t.Self.BlockHeight)

	ctxValue := contract_execution_context.New(contract_execution_context.Environment{
		ContractId:           t.ContractId,
		ContractOwner:        info.Owner,
		ContractBuild:        contract_execution_context.BuildOf(info),
		BlockHeight:          t.Self.BlockHeight,
		TxId:                 t.Self.TxId,
		BlockId:              t.Self.BlockId,
		Index:                t.Self.Index,
		OpIndex:              t.Self.OpIndex,
		Timestamp:            t.Self.Timestamp,
		RequiredAuths:        t.Self.RequiredAuths,
		RequiredPostingAuths: t.Self.RequiredPostingAuths,
		Caller:               caller,
		Sender:               caller,
		Intents:              t.Intents,
		PendulumOracle:       PendulumEnvAt(se.PendulumOracleEnv(), activeVersion),
	}, int64(gas), rcSystem.FreeRcRemaining(rcSession, rcPayer, t.Self.BlockHeight), gasCycles, ledgerSession, callSession, 0,
		append([]contract_execution_context.Option{contract_execution_context.WithPendulumApplier(se.PendulumApplier())},
			ContractCallGates(se.SystemConfig(), t.Self.BlockHeight, activeVersion)...)...,
	)

	validUtf8 := utf8.Valid(t.Payload)
	if !validUtf8 {
		return errorToTxResult(fmt.Errorf("payload does not parse to a UTF-8 string"), 100)
	}

	payload := string(t.Payload)

	// this will pass in unescaped string to the contract if the payload
	// is a JSON string, and so, in the case of an error (i.e. not a JSON
	// string), `payload` will be untouched and errors can be ignored
	json.Unmarshal([]byte(t.Payload), &payload)

	wasmCtx := context.WithValue(
		context.WithValue(context.Background(), wasm_context.WasmExecCtxKey, ctxValue),
		wasm_context.WasmExecCodeCtxKey,
		hex.EncodeToString(code),
	)

	res := w.Execute(wasmCtx, gasCycles, t.Action, payload, info.Runtime)

	// What the call is charged: the gas it used, in whole RC, at least 100, and
	// from 0.15.0 never more than `gas`, the RC it was given to spend.
	rcUsed := ContractCallRcCharge(res.Gas, gas, activeVersion)

	if res.Error != nil {
		return TxResult{
			Success: false,
			Err:     &res.ErrorCode,
			Ret:     *res.Error,
			RcUsed:  rcUsed,
		}
	}

	return TxResult{
		Success: true,
		Ret:     res.Result,
		RcUsed:  rcUsed,
	}
}

func (tx TxVscCallContract) Type() string {
	return "call"
}

func (tx TxVscCallContract) TxSelf() TxSelf {
	return tx.Self
}

func (tx TxVscCallContract) ToData() map[string]interface{} {
	payload := string(tx.Payload)
	json.Unmarshal(tx.Payload, &payload)
	return map[string]interface{}{
		"contract_id": tx.ContractId,
		"action":      tx.Action,
		"payload":     payload,
		"rc_limit":    tx.RcLimit,
		"intents":     tx.Intents,
	}
}

type TxDeposit struct {
	Self   TxSelf
	From   string `json:"from"`
	To     string `json:"to"`
	Amount int64  `json:"amount"`
	Asset  string `json:"asset"`
	Memo   string `json:"memo"`
}

func (tx TxDeposit) Type() string {
	return "deposit"
}

func (tx TxDeposit) TxSelf() TxSelf {
	return tx.Self
}

func (tx TxDeposit) ExecuteTx(
	se common_types.StateEngine,
	ledgerSession ledgerSystem.LedgerSession,
	rcSession rcSystem.RcSession,
	callSession *contract_session.CallSession,
	rcPayer string,
) TxResult {
	return TxResult{
		Success: true,
		RcUsed:  0,
	}
}

func (tx TxDeposit) ToData() map[string]interface{} {
	return map[string]interface{}{
		"from":   tx.From,
		"to":     tx.To,
		"amount": tx.Amount,
		"asset":  tx.Asset,
		"memo":   tx.Memo,
	}
}

func (tx TxDeposit) ToLedger() []ledgerSystem.OpLogEvent {
	return []ledgerSystem.OpLogEvent{
		{
			Id:     tx.Self.TxId,
			From:   tx.From,
			To:     tx.To,
			Amount: tx.Amount,
			Asset:  tx.Asset,
			Memo:   tx.Memo,
			Type:   "deposit",
		},
	}
}

// Costs no RCs as it consumes Hive RCs.
// Only applies if original transaction is Hive
type TxVSCTransfer struct {
	Self  TxSelf
	NetId string `json:"net_id"`

	From   string `json:"from"`
	To     string `json:"to"`
	Amount string `json:"amount"`
	Asset  string `json:"asset"`
	Memo   string `json:"memo"`
}

func (tx TxVSCTransfer) Type() string {
	return "transfer"
}

func (tx TxVSCTransfer) TxSelf() TxSelf {
	return tx.Self
}

func (tx TxVSCTransfer) ExecuteTx(
	se common_types.StateEngine,
	ledgerSession ledgerSystem.LedgerSession,
	rcSession rcSystem.RcSession,
	callSession *contract_session.CallSession,
	rcPayer string,
) TxResult {
	if tx.NetId != se.SystemConfig().NetId() {
		return errorToTxResult(fmt.Errorf("wrong net ID"), 50)
	}
	if tx.To == "" || tx.From == "" {
		return TxResult{
			Success: false,
			Ret:     "Invalid to/from",
			RcUsed:  50,
		}
	}

	if (!strings.HasPrefix(tx.To, "did:") && !strings.HasPrefix(tx.To, "hive:")) ||
		(!strings.HasPrefix(tx.From, "did:") && !strings.HasPrefix(tx.From, "hive:")) {
		return TxResult{
			Success: false,
			Ret:     "Invalid to/from",
			RcUsed:  50,
		}
	}

	if !slices.Contains(tx.Self.RequiredAuths, tx.From) {
		return TxResult{
			Success: false,
			Ret:     "Invalid RequiredAuths",
			RcUsed:  50,
		}
	}

	amount, err := common.ParseAssetAmount(tx.Amount, tx.Asset)

	if err != nil {
		return TxResult{
			Success: false,
			Ret:     fmt.Errorf("Invalid amount: %w", err).Error(),
			RcUsed:  50,
		}
	}

	transferParams := ledgerSystem.OpLogEvent{
		Id:          MakeTxId(tx.Self.TxId, tx.Self.OpIndex),
		BIdx:        int64(tx.Self.Index),
		OpIdx:       int64(tx.Self.OpIndex),
		From:        tx.From,
		To:          tx.To,
		Amount:      amount,
		Asset:       tx.Asset,
		Memo:        tx.Memo,
		BlockHeight: tx.Self.BlockHeight,
	}

	log.Debug("Transfer", "blockHeight", tx.Self.BlockHeight)

	ledgerResult := ledgerSession.ExecuteTransfer(transferParams)

	log.Debug("Transfer LedgerResult", "result", ledgerResult)

	return TxResult{
		Success: ledgerResult.Ok,
		Ret:     ledgerResult.Msg,
		RcUsed:  100,
	}
}

func (tx TxVSCTransfer) ToData() map[string]interface{} {
	return map[string]interface{}{
		"from":   tx.From,
		"to":     tx.To,
		"amount": tx.Amount,
		"asset":  tx.Asset,
		"memo":   tx.Memo,
	}
}

type TxVSCWithdraw struct {
	Self  TxSelf
	NetId string `json:"net_id"`

	From   string `json:"from"`
	To     string `json:"to"`
	Amount string `json:"amount"`
	Asset  string `json:"asset"`
	Memo   string `json:"memo"`
}

func (tx TxVSCWithdraw) Type() string {
	return "withdraw"
}

func (tx TxVSCWithdraw) TxSelf() TxSelf {
	return tx.Self
}

// Development note:
// t.From is a slightly different field from t.Self.RequiredAuths[0]
// It must exist this way for cosigned transaction support.
// Note: this function does the work of translating any and all VSC transactions to the ledger compatible formats
// ledgerExecutor will then do the heavy lifting of executing the input ops
// as LedgerExecutor may be called within other contexts, such as the contract executor
func (t *TxVSCWithdraw) ExecuteTx(
	se common_types.StateEngine,
	ledgerSession ledgerSystem.LedgerSession,
	rcSession rcSystem.RcSession,
	callSession *contract_session.CallSession,
	rcPayer string,
) TxResult {
	if t.NetId != se.SystemConfig().NetId() {
		return errorToTxResult(fmt.Errorf("wrong net ID"), 50)
	}
	if t.To == "" {
		//Maybe default to self later?
		return TxResult{
			Success: false,
			Ret:     "Invalid to",
			RcUsed:  50,
		}
	}

	// NEW-GW-2 at admission (0.17.0): refuse a Hive-side withdrawal Hive could
	// never pay, before the user is debited (it used to freeze every payout).
	if (t.Asset == "hive" || t.Asset == "hbd") &&
		consensusversion.WithdrawHivePayableActive(se.ActiveConsensusVersion(t.Self.BlockHeight)) {
		dest := strings.TrimPrefix(t.To, "hive:")
		switch {
		case strings.Contains(dest, ":") || !common.IsValidHiveAccountName(dest):
			return TxResult{Success: false, Ret: "Invalid to: not a Hive account name", RcUsed: 50}
		case len(t.Memo) >= common.HiveMaxMemoSize:
			return TxResult{Success: false, Ret: "Invalid memo: Hive takes at most 2047 bytes", RcUsed: 50}
		case !utf8.ValidString(t.Memo):
			return TxResult{Success: false, Ret: "Invalid memo: not valid UTF-8", RcUsed: 50}
		}
	}

	amount, err := common.ParseAssetAmount(t.Amount, t.Asset)

	if err != nil {
		return TxResult{
			Success: false,
			Ret:     fmt.Errorf("Invalid amount: %w", err).Error(),
			RcUsed:  50,
		}
	}

	params := ledgerSystem.WithdrawParams{
		Id:          MakeTxId(t.Self.TxId, t.Self.OpIndex),
		BIdx:        int64(t.Self.Index),
		OpIdx:       int64(t.Self.OpIndex),
		To:          t.To,
		Asset:       t.Asset,
		Memo:        t.Memo,
		Amount:      amount,
		BlockHeight: t.Self.BlockHeight,
	}
	if t.From != "" {
		params.From = t.From
	} else if len(t.Self.RequiredAuths) > 0 {
		params.From = t.Self.RequiredAuths[0]
	}

	//Verifies
	if t.From == "" || !slices.Contains(t.Self.RequiredAuths, t.From) {
		return TxResult{
			Success: false,
			Ret:     "Invalid RequiredAuths",
			RcUsed:  50,
		}
	}

	ledgerResult := ledgerSession.Withdraw(params)

	log.Debug("ExecuteTx Result", "params", params, "result", ledgerResult)
	return TxResult{
		Success: ledgerResult.Ok,
		Ret:     ledgerResult.Msg,
		RcUsed:  200,
	}
}
func (tx *TxVSCWithdraw) ToData() map[string]interface{} {
	return map[string]interface{}{
		"from":   tx.From,
		"to":     tx.To,
		"amount": tx.Amount,
		"asset":  tx.Asset,
		"memo":   tx.Memo,
	}
}

type TxStakeHbd struct {
	Self   TxSelf
	From   string `json:"from"`
	To     string `json:"to"`
	Amount string `json:"amount"`
	Asset  string `json:"asset"`
	Typei  string `json:"type"`

	NetId string `json:"net_id"`
}

func (t *TxStakeHbd) ExecuteTx(
	se common_types.StateEngine,
	ledgerSession ledgerSystem.LedgerSession,
	rcSession rcSystem.RcSession,
	callSession *contract_session.CallSession,
	rcPayer string,
) TxResult {
	if t.NetId != se.SystemConfig().NetId() {
		return errorToTxResult(fmt.Errorf("wrong net ID"), 50)
	}
	if t.To == "" {
		return TxResult{
			Success: false,
			Ret:     "Invalid to/from",
			RcUsed:  50,
		}
	}
	// FR-SYNC-SKEW-1 (row 20, 0.17.0): a system: account is protocol
	// bookkeeping, never a user destination. A 0.001 HBD stake to
	// system:fr_balance refreshed that record's height and so kept the
	// gateway's liquid/savings rebalance suppressed indefinitely. Transfer
	// already refuses system: destinations (ledger_session.go ExecuteTransfer).
	if strings.HasPrefix(t.To, "system:") &&
		consensusversion.StakeSystemDestinationRefusedActive(se.ActiveConsensusVersion(t.Self.BlockHeight)) {
		return TxResult{
			Success: false,
			Ret:     "invalid destination",
			RcUsed:  50,
		}
	}

	amount, err := common.ParseAssetAmount(t.Amount, t.Asset)

	if err != nil {
		return TxResult{
			Success: false,
			Ret:     fmt.Errorf("Invalid amount: %w", err).Error(),
			RcUsed:  50,
		}
	}

	params := ledgerSystem.StakeOp{
		OpLogEvent: ledgerSystem.OpLogEvent{
			Id:          MakeTxId(t.Self.TxId, t.Self.OpIndex),
			To:          t.To,
			From:        t.From,
			Asset:       t.Asset,
			Amount:      amount,
			Memo:        "",
			BlockHeight: t.Self.BlockHeight,
		},
	}
	if t.From != "" {
		params.From = t.From
	} else if len(t.Self.RequiredAuths) > 0 {
		params.From = "hive:" + t.Self.RequiredAuths[0]
	}

	if t.From == "" || !slices.Contains(t.Self.RequiredAuths, t.From) {
		return TxResult{
			Success: false,
			Ret:     "Invalid RequiredAuths",
			RcUsed:  50,
		}
	}
	ledgerResult := ledgerSession.Stake(params)

	log.Debug("Stake LedgerResult", "result", ledgerResult)
	return TxResult{
		Success: ledgerResult.Ok,
		Ret:     ledgerResult.Msg,
		RcUsed:  200,
	}
}

func (t *TxStakeHbd) ToData() map[string]interface{} {
	return map[string]interface{}{
		"from":   t.From,
		"to":     t.To,
		"amount": t.Amount,
		"asset":  t.Asset,
	}
}

func (t *TxStakeHbd) TxSelf() TxSelf {
	return t.Self
}

func (t *TxStakeHbd) Type() string {
	return "stake_hbd"
}

type TxUnstakeHbd struct {
	Self   TxSelf
	From   string `json:"from"`
	To     string `json:"to"`
	Amount string `json:"amount"`
	Asset  string `json:"asset"`
	NetId  string `json:"net_id"`
}

func (t *TxUnstakeHbd) ExecuteTx(
	se common_types.StateEngine,
	ledgerSession ledgerSystem.LedgerSession,
	rcSession rcSystem.RcSession,
	callSession *contract_session.CallSession,
	rcPayer string,
) TxResult {
	if t.NetId != se.SystemConfig().NetId() {
		return errorToTxResult(fmt.Errorf("wrong net ID"), 50)
	}
	if t.To == "" {
		return TxResult{
			Success: false,
			Ret:     "Invalid to/from",
			RcUsed:  50,
		}
	}
	// FR-SYNC-SKEW-1 (row 20, 0.17.0): a system: account is protocol
	// bookkeeping, never a user destination. A 0.001 HBD stake to
	// system:fr_balance refreshed that record's height and so kept the
	// gateway's liquid/savings rebalance suppressed indefinitely. Transfer
	// already refuses system: destinations (ledger_session.go ExecuteTransfer).
	if strings.HasPrefix(t.To, "system:") &&
		consensusversion.StakeSystemDestinationRefusedActive(se.ActiveConsensusVersion(t.Self.BlockHeight)) {
		return TxResult{
			Success: false,
			Ret:     "invalid destination",
			RcUsed:  50,
		}
	}

	amount, err := common.ParseAssetAmount(t.Amount, t.Asset)

	if err != nil {
		return TxResult{
			Success: false,
			Ret:     fmt.Errorf("Invalid amount: %w", err).Error(),
			RcUsed:  50,
		}
	}

	params := ledgerSystem.StakeOp{
		OpLogEvent: ledgerSystem.OpLogEvent{
			Id:          MakeTxId(t.Self.TxId, t.Self.OpIndex),
			To:          t.To,
			From:        t.From,
			Asset:       t.Asset,
			Amount:      amount,
			Memo:        "",
			BlockHeight: t.Self.BlockHeight,
			Type:        "unstake",
		},
	}
	if t.From != "" {
		params.From = t.From
	} else if len(t.Self.RequiredAuths) > 0 {
		params.From = "hive:" + t.Self.RequiredAuths[0]
	}

	if t.From == "" || !slices.Contains(t.Self.RequiredAuths, t.From) {
		return TxResult{
			Success: false,
			Ret:     "Invalid RequiredAuths",
			RcUsed:  50,
		}
	}
	ledgerResult := ledgerSession.Unstake(params)
	paramsJson, _ := json.Marshal(params)

	log.Debug("Unstake LedgerResult", "result", ledgerResult, "paramsJson", string(paramsJson))
	return TxResult{
		Success: ledgerResult.Ok,
		Ret:     ledgerResult.Msg,
		RcUsed:  200,
	}
}

func (t *TxUnstakeHbd) ToData() map[string]interface{} {
	return map[string]interface{}{
		"from":   t.From,
		"to":     t.To,
		"amount": t.Amount,
		"asset":  t.Asset,
	}
}

func (t *TxUnstakeHbd) TxSelf() TxSelf {
	return t.Self
}

func (t *TxUnstakeHbd) Type() string {
	return "unstake_hbd"
}

type TxConsensusStake struct {
	Self TxSelf `json:"-"`

	From   string `json:"from"`
	To     string `json:"to"`
	Amount string `json:"amount"`
	Asset  string `json:"asset"`
	NetId  string `json:"net_id"`
}

func (tx *TxConsensusStake) ExecuteTx(
	se common_types.StateEngine,
	ledgerSession ledgerSystem.LedgerSession,
	rcSession rcSystem.RcSession,
	callSession *contract_session.CallSession,
	rcPayer string,
) TxResult {
	if tx.NetId != se.SystemConfig().NetId() {
		return errorToTxResult(fmt.Errorf("wrong net ID"), 50)
	}

	if tx.To == "" || tx.From == "" {
		return TxResult{
			Success: false,
			Ret:     "Invalid to/from",
			RcUsed:  50,
		}
	}

	if !slices.Contains(tx.Self.RequiredAuths, tx.From) {
		return TxResult{
			Success: false,
			Ret:     "Invalid RequiredAuths",
			RcUsed:  50,
		}
	}

	if !strings.HasPrefix(tx.To, "hive:") || !strings.HasPrefix(tx.From, "hive:") {
		return TxResult{
			Success: false,
			Ret:     "Invalid to/from",
			RcUsed:  50,
		}
	}

	// review2 MEDIUM #45: the asset field is part of the signed payload but
	// was never validated; the ledger always stakes "hive", so a tx claiming
	// asset "hbd"/"hbd_savings"/etc was silently treated as a HIVE stake.
	// Reject anything other than the empty default or explicit "hive".
	if tx.Asset != "" && tx.Asset != "hive" {
		return TxResult{
			Success: false,
			Ret:     "Invalid asset",
			RcUsed:  50,
		}
	}

	amount, err := common.ParseAssetAmount(tx.Amount, tx.Asset)

	if err != nil {
		return TxResult{
			Success: false,
			Ret:     fmt.Errorf("Invalid amount: %w", err).Error(),
			RcUsed:  50,
		}
	}

	// Consensus 0.5.0 gate: record a per-delegator edge so the delegator (not the
	// node) can reclaim this stake. Pre-activation (or pre-genesis) → legacy path.
	stakeElec, stakeElecFound := se.GetElectionInfoOrBlock(tx.Self.BlockHeight)
	delegated := stakeElecFound && DelegatedStakeActiveForElection(stakeElec)

	// Consensus 0.5.0: a node must opt in to receive third-party delegation.
	// When `from != to` (someone other than the operator staking to this node),
	// the target node's published mode must allow delegation; a Deactivated node
	// (the default until the operator announces otherwise) rejects it. The
	// operator's own self-stake (from == to) is always allowed, and unstaking an
	// existing delegation is never gated (see TxConsensusUnstake). Pre-0.5.0 the
	// mode is inert and this check is skipped.
	if delegated && tx.From != tx.To &&
		!delegationmode.AllowsDelegation(se.NodeDelegationMode(tx.To, tx.Self.BlockHeight)) {
		return TxResult{
			Success: false,
			Ret:     "node does not accept delegations",
			RcUsed:  100,
		}
	}

	params := ledgerSystem.ConsensusParams{
		Id:          MakeTxId(tx.Self.TxId, tx.Self.OpIndex),
		From:        tx.From,
		To:          tx.To,
		Amount:      amount,
		BlockHeight: tx.Self.BlockHeight,
		Type:        "stake",
		Delegated:   delegated,
	}

	ledgerResult := ledgerSession.ConsensusStake(params)

	return TxResult{
		Success: ledgerResult.Ok,
		Ret:     ledgerResult.Msg,
		RcUsed:  100,
	}
}

func (t *TxConsensusStake) ToData() map[string]interface{} {
	return map[string]interface{}{
		"to":     t.To,
		"from":   t.From,
		"amount": t.Amount,
		"asset":  t.Asset,
	}
}

func (t *TxConsensusStake) TxSelf() TxSelf {
	return t.Self
}

func (t *TxConsensusStake) Type() string {
	return "consensus_stake"
}

type TxConsensusUnstake struct {
	Self TxSelf

	From   string `json:"from"`
	To     string `json:"to"`
	Amount string `json:"amount"`
	Asset  string `json:"asset"`
	NetId  string `json:"net_id"`
}

func (tx *TxConsensusUnstake) ExecuteTx(
	se common_types.StateEngine,
	ledgerSession ledgerSystem.LedgerSession,
	rcSession rcSystem.RcSession,
	callSession *contract_session.CallSession,
	rcPayer string,
) TxResult {
	if tx.NetId != se.SystemConfig().NetId() {
		return errorToTxResult(fmt.Errorf("wrong net ID"), 50)
	}

	if tx.To == "" || tx.From == "" {
		return TxResult{
			Success: false,
			Ret:     "Invalid to/from",
			RcUsed:  50,
		}
	}
	if !slices.Contains(tx.Self.RequiredAuths, tx.From) {
		return TxResult{
			Success: false,
			Ret:     "Invalid RequiredAuths",
			RcUsed:  50,
		}
	}
	if !strings.HasPrefix(tx.To, "hive:") || !strings.HasPrefix(tx.From, "hive:") {
		return TxResult{
			Success: false,
			Ret:     "Invalid to/from",
			RcUsed:  50,
		}
	}

	// review2 MEDIUM #45: see TxConsensusStake — the asset field was never
	// validated; the ledger always unstakes "hive". Reject anything other
	// than the empty default or explicit "hive".
	if tx.Asset != "" && tx.Asset != "hive" {
		return TxResult{
			Success: false,
			Ret:     "Invalid asset",
			RcUsed:  50,
		}
	}

	amount, err := common.ParseAssetAmount(tx.Amount, tx.Asset)

	if err != nil {
		return TxResult{
			Success: false,
			Ret:     fmt.Errorf("Invalid amount: %w", err).Error(),
			RcUsed:  50,
		}
	}

	// #11 bond-lock-until-drained: a witness whose committee holds a fund-holding
	// retiring/draining BTC-vault key's shares cannot unstake its consensus bond
	// until that generation is drained — otherwise the churning old committee banks
	// its keygen reward, leaves, and drops the retiring key below threshold so the
	// migration can never sign (C-A/V-A permanent freeze, no attacker). Deterministic
	// (consensus state at height, via the same predicate as tss signing eligibility);
	// inert unless vault-rotation-v2 is chain-active AND a retiring gen exists → the
	// gate is byte-identical / never fires on mainnet today. The member re-submits
	// after the migration drains its generation.
	if se.IsBondLockedRetiringMember(tx.From, tx.Self.BlockHeight) {
		return TxResult{
			Success: false,
			Ret:     "consensus bond is locked: your committee holds a retiring BTC vault key that is not yet drained; retry the unstake after its migration completes",
			RcUsed:  50,
		}
	}

	// POA collateral exit-halt (B1). A seat that still holds threshold BTC
	// shares — or left the set less than PoaExitHaltBlocks ago — cannot walk its
	// collateral out. That window is what makes the bond a deterrent rather than
	// a formality: theft cannot be prevented (a threshold signature confirms on
	// Bitcoin in ~10 minutes whatever Magi does), so it is deterred by
	// collateral the thief cannot extract before the theft is detected.
	//
	// This composes with, and never replaces, the 5-epoch unstake maturity
	// below: the two are a MAX, enforced again at payout-release time so an
	// unstake submitted just BEFORE exiting cannot slip out just after.
	//
	// Inert below consensus 0.7.0 and for any account with no seat.
	//
	// POA-10: the verdict and its text are the TxResult, so the reads block and
	// retry on an error (PoaExitHaltOrBlock) instead of holding on the one node
	// that failed to read. Error-free outcomes are unchanged.
	if halted, release, armed := se.PoaExitHaltOrBlock(tx.From, tx.Self.BlockHeight); halted {
		// Two shapes of hold: (a) still an electable witness — no fixed release,
		// the operator must stop being electable (disable its witness) before the
		// clock starts; (b) winding down — a concrete release height exists.
		var msg string
		if armed {
			msg = "consensus bond is locked: POA collateral exit-halt runs until block " +
				strconv.FormatUint(release, 10) + "; retry the unstake at or after that height"
		} else {
			msg = "consensus bond is locked: POA collateral exit-halt. Your seat is still an electable committee candidate. Disable your witness so it can no longer be elected; the halt then expires a fixed number of blocks later"
		}
		return TxResult{Success: false, Ret: msg, RcUsed: 50}
	}

	// review4 HIGH #96 (fail-stop): the unstake lock epoch comes from an
	// election read. The prior read swallowed the DB error and returned a
	// zero-value epoch, so a transient failure on one node would lock the
	// unstake to epoch 5 (instant unlock — bypassing the 5-epoch hold) while
	// peers locked it correctly: a fork plus a fund bug. Route through the
	// fail-stop reader instead. An infra error blocks until the DB recovers
	// (no per-node divergence). A deterministic "no election yet"
	// (pre-genesis) cleanly refuses the tx — every node agrees it's absent.
	// A genuine epoch-0 election is accepted normally (locks to epoch 5).
	electionResult, found := se.GetElectionInfoOrBlock(tx.Self.BlockHeight)
	if !found {
		return TxResult{
			Success: false,
			Ret:     "election lookup unavailable; retry unstake later",
			RcUsed:  50,
		}
	}

	// POA-5 (0.9.0): in the delegated era the unstake debits the NODE's bond
	// (tx.To), not the signer's. The two checks above test tx.From, which for a
	// delegator is the wrong account, so an unseated delegator (an operator's own
	// alt, say) could pull collateral out from under a halted seat. Apply the same
	// two locks to the bonded node. A self-unstake (from == to) is already covered
	// above; below 0.9.0 nothing changes.
	if tx.To != tx.From && DelegatedStakeActiveForElection(electionResult) &&
		consensusversion.PoaHaltOnBondedNodeActive(se.ActiveConsensusVersion(tx.Self.BlockHeight)) {
		if se.IsBondLockedRetiringMember(tx.To, tx.Self.BlockHeight) {
			return TxResult{
				Success: false,
				Ret:     "consensus bond is locked: the node you delegated to holds a retiring BTC vault key that is not yet drained; retry the unstake after its migration completes",
				RcUsed:  50,
			}
		}
		// Blocking reads: this verdict and its text are the TxResult, so a read
		// error must not decide it on one node alone.
		if halted, release, armed := se.PoaExitHaltOrBlock(tx.To, tx.Self.BlockHeight); halted {
			var msg string
			if armed {
				msg = "consensus bond is locked: the node you delegated to is under the POA collateral exit-halt until block " +
					strconv.FormatUint(release, 10) + "; retry the unstake at or after that height"
			} else {
				msg = "consensus bond is locked: the node you delegated to holds a POA seat and is still an electable committee candidate; its collateral, including delegated stake, stays locked until it stops being electable and the exit-halt expires"
			}
			return TxResult{Success: false, Ret: msg, RcUsed: 50}
		}
	}

	// POA-1 (0.9.0): while any BTC vault generation is Active, Retiring or
	// Draining (whatever its balance), no unbond while the bonded account is
	// electable, recently active as a witness, in the current committee, or a
	// party of any keygen/reshare of such a generation (see
	// HeldShareOfFundedVaultOrBlock). A reshare keeps the key, so every past
	// committee's share stays usable; the collateral behind it stays locked
	// until the generation is rotated out and swept empty (Inactive)
	// (THORChain: no unbond while active or ready, or while a member of a vault
	// that still holds funds). The refusal text below is unchanged: it is the
	// tx result, and the devnet POA-1 test matches it.
	if consensusversion.PoaBondLockedWhileShareFundedActive(se.ActiveConsensusVersion(tx.Self.BlockHeight)) {
		bonded := tx.From
		if DelegatedStakeActiveForElection(electionResult) {
			bonded = tx.To
		}
		if se.HeldShareOfFundedVaultOrBlock(bonded, tx.Self.BlockHeight) {
			msg := "consensus bond is locked: this node is electable, recently active as a witness, in the current committee, or holds a share of a BTC vault generation that is not yet purged; it frees once its witness has been disabled for the exit-halt window and every such generation has been rotated out and purged"
			if bonded != tx.From {
				msg = "consensus bond is locked: the node you delegated to is electable, recently active as a witness, in the current committee, or holds a share of a BTC vault generation that is not yet purged; retry once it has left and every such generation has been rotated out and purged"
			}
			return TxResult{Success: false, Ret: msg, RcUsed: 50}
		}
	}

	params := ledgerSystem.ConsensusParams{
		Id:            MakeTxId(tx.Self.TxId, tx.Self.OpIndex),
		From:          tx.From,
		To:            tx.To,
		Amount:        amount,
		BlockHeight:   tx.Self.BlockHeight,
		Type:          "unstake",
		ElectionEpoch: electionResult.Epoch + params.CONSENSUS_UNSTAKE_LOCK_EPOCHS,
		// Consensus 0.5.0 gate (reuses the election already read above for the
		// lock epoch): authorize against the signer's delegation edge + debit the
		// node bond + return HIVE to the delegator. Pre-activation → legacy path.
		Delegated: DelegatedStakeActiveForElection(electionResult),
	}
	ledgerResult := ledgerSession.ConsensusUnstake(params)

	return TxResult{
		Success: ledgerResult.Ok,
		Ret:     ledgerResult.Msg,
		RcUsed:  100,
	}
}

func (t *TxConsensusUnstake) ToData() map[string]interface{} {
	return map[string]interface{}{
		"from":   t.From,
		"to":     t.To,
		"amount": t.Amount,
		"asset":  t.Asset,
	}
}

func (t *TxConsensusUnstake) TxSelf() TxSelf {
	return t.Self
}

func (t *TxConsensusUnstake) Type() string {
	return "consensus_unstake"
}

type TransactionSig struct {
	Type string       `json:"__t"`
	Sigs []common.Sig `json:"sigs"`
}

type TransactionHeader struct {
	NetId         string   `json:"net_id"`
	Nonce         uint64   `json:"nonce"`
	RequiredAuths []string `json:"required_auths" jsonschema:"required"`
	RcLimit       uint64   `json:"rc_limit"`
}

// 0: Object
// 		id: "bafyreiclsfy6wld6otvy5djlvd7cu6ewyxutw26lmppzgka5odofy32liu"
// 		type: 2
// 		contract_id: "vs41q9c3ygynfp6kl86qnlaswuwvam748s5lvugns5schg4hte5vhusnx7sg5u8falrt"
// 	1: Object
// 		id: "bafyreifteiviq2ioxbnjbo6vszjjiaqxob3wdra3ve5x7qjbsmz3hnoxga"
// 		data: "iIzpEWkns0Ov47wnPg0KYYTCnB1YvKCajIXdePEDWoI"
// 		type: 5
// 		chain: "hive"

type TransactionContainer struct {
	Self TxSelf

	da *datalayer.DataLayer

	//Guaranteed fields
	Id      string `json:"string"`
	TypeInt int    `json:"type"`

	Obj      map[string]interface{}
	RawBytes []byte
}

func (tx *TransactionContainer) Type() string {
	if tx.TypeInt == int(common.BlockTypeTransaction) {
		return "transaction"
	} else if tx.TypeInt == int(common.BlockTypeOutput) {
		return "output"
	} else if tx.TypeInt == int(common.BlockTypeAnchor) {
		return "anchor"
	} else if tx.TypeInt == int(common.BlockTypeOplog) {
		return "oplog"
	} else if tx.TypeInt == int(common.BlockTypeRcUpdate) {
		return "rc_update"
	} else if tx.TypeInt == int(common.BlockTypePendulumSettlement) {
		return "pendulum_settlement"
	} else if tx.TypeInt == int(common.BlockTypeSafetySlashReverse) {
		return "safety_slash_reverse"
	} else {
		return "unknown"
	}
}

// getDagOrBlock fetches the DAG node for a CID carried in a VSC block,
// fail-stopping (blocking with capped backoff) on a fetch error instead of
// handing it to a caller that would skip the entry. Every CID processed in the
// block path is anchored in a 2/3-BLS-attested block, so its bytes are
// guaranteed to propagate from the producer: a GetDag error here is a transient
// local I/O fault, never missing or malformed payload. Returning the error so
// the caller skips the entry would let a node with a momentary fault apply a
// different op set than its peers and silently fork its ledger. Blocking until
// the fetch succeeds keeps every honest node on the identical op set — the same
// fail-stop contract as blockingRetry's DB readers. The returned node is always
// non-nil. (A genuinely undecodable payload is deterministic and identical on
// every node, so it would block all nodes alike — a network-wide fail-stop, not
// a fork.)
// dagFetchStallWarnAfter is how long a single block-path content fetch may
// retry before the node says, once and loudly, that it is stuck. blockingRetry
// backs off to a 30s ceiling and logs each attempt as a "DB read" failure, so
// without this a network-wide content stall is indistinguishable from a local
// Mongo blip in the logs -- which is how 18r presented: a node that had simply
// stopped advancing, with nothing saying why.
const dagFetchStallWarnAfter = 2 * time.Minute

// dagFetchAttemptTimeout bounds one content-fetch attempt in getDagOrBlock.
// Generous next to a normal fetch (milliseconds from a connected peer), well
// under dagFetchStallWarnAfter so the warning fires on time.
var dagFetchAttemptTimeout = 30 * time.Second

func getDagOrBlock(da *datalayer.DataLayer, c cid.Cid, what string) *dagCbor.Node {
	var node *dagCbor.Node
	start := time.Now()
	warned := false
	blockingRetry(what, func() error {
		var err error
		// DAG-STALL-WARN-BLIND-1 (row 87b, devnet-proven: 206 s stall, zero
		// log lines): a deadline per ATTEMPT, not on the wait. The fetch still
		// retries for as long as it takes (fail-stop, never a skip), but each
		// attempt now returns, so the stall warning below runs and names the
		// missing CID.
		ctx, cancel := context.WithTimeout(context.Background(), dagFetchAttemptTimeout)
		node, err = da.GetDagCtx(ctx, c)
		cancel()
		if err == nil && node == nil {
			err = fmt.Errorf("GetDag returned nil node for %s", c)
		}
		if err != nil && !warned && time.Since(start) >= dagFetchStallWarnAfter {
			warned = true
			// 18r: deliberately NOT a bail-out. Skipping the entry would let
			// this node apply a different op set than its peers and silently
			// fork its ledger, which is precisely what the blocking above
			// exists to prevent -- so the node must keep waiting. What it can
			// do is stop being silent about it, and name the CID that is
			// missing so an operator can go find a peer that still holds it.
			log.Error("CONTENT FETCH STALLED — this node cannot advance until these bytes are found; it is NOT skipping the entry, because doing so would fork its ledger",
				"op", what,
				"cid", c.String(),
				"stalled_for", time.Since(start).String(),
				"err", err,
				"hint", "the payload may be held by no reachable peer; check that the producing/submitting node is up and serving, and that this node's datalayer peers are connected")
		}
		return err
	})
	if warned {
		log.Error("CONTENT FETCH RECOVERED — resuming", "op", what, "cid", c.String(), "stalled_for", time.Since(start).String())
	}
	return node
}

// Converts to Contract Output
func (tx *TransactionContainer) AsContractOutput() (*ContractOutput, error) {
	txCid, err := cid.Parse(tx.Id)
	if err != nil {
		return nil, fmt.Errorf("invalid output CID %q: %w", tx.Id, err)
	}
	dag := getDagOrBlock(tx.da, txCid, fmt.Sprintf("GetDag(output %s)", tx.Id))
	bJson, err := dag.MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("MarshalJSON failed for output %s: %w", tx.Id, err)
	}
	output := ContractOutput{Id: tx.Id}
	if err := json.Unmarshal(bJson, &output); err != nil {
		return nil, fmt.Errorf("Unmarshal failed for output %s: %w", tx.Id, err)
	}
	return &output, nil
}

// As a regular VSC transaction
func (tx *TransactionContainer) AsTransaction() (*OffchainTransaction, error) {
	txCid, err := cid.Parse(tx.Id)
	if err != nil {
		return nil, fmt.Errorf("invalid tx CID %q: %w", tx.Id, err)
	}
	dag := getDagOrBlock(tx.da, txCid, fmt.Sprintf("GetDag(tx %s)", tx.Id))
	bJson, err := dag.MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("MarshalJSON failed for tx %s: %w", tx.Id, err)
	}
	offchainTx := OffchainTransaction{
		TxId: tx.Id,
		Self: tx.Self,
	}
	if err := json.Unmarshal(bJson, &offchainTx); err != nil {
		return nil, fmt.Errorf("Unmarshal failed for tx %s: %w", tx.Id, err)
	}
	return &offchainTx, nil
}

func (tx *TransactionContainer) AsOplog(endBlock uint64) (Oplog, error) {
	txCid, err := cid.Parse(tx.Id)
	if err != nil {
		return Oplog{Self: tx.Self, EndBlock: endBlock}, fmt.Errorf("invalid oplog CID %q: %w", tx.Id, err)
	}
	node := getDagOrBlock(tx.da, txCid, fmt.Sprintf("GetDag(oplog %s)", tx.Id))
	jsonBytes, err := node.MarshalJSON()
	if err != nil {
		return Oplog{Self: tx.Self, EndBlock: endBlock}, fmt.Errorf("MarshalJSON failed for oplog %s: %w", tx.Id, err)
	}
	oplog := Oplog{
		Self:     tx.Self,
		EndBlock: endBlock,
	}
	if err := json.Unmarshal(jsonBytes, &oplog); err != nil {
		return Oplog{Self: tx.Self, EndBlock: endBlock}, fmt.Errorf("Unmarshal failed for oplog %s: %w", tx.Id, err)
	}
	return oplog, nil
}

// AsPendulumSettlement decodes the SettlementRecord pointed at by this
// container's CID. Returns (record, true) on success; (zero, false) only on a
// deterministic decode failure (unparseable CID or malformed payload) that
// every honest node skips alike. A transient DAG fetch fault is a local I/O
// issue, not missing bytes (the carrying block had its CID validated by 2/3 BLS
// aggregation); getDagOrBlock blocks on it rather than dropping the settlement,
// so a momentary fault can't fork this node's ledger.
func (tx *TransactionContainer) AsPendulumSettlement() (pendulumsettlement.SettlementRecord, bool) {
	if tx == nil || tx.da == nil {
		return pendulumsettlement.SettlementRecord{}, false
	}
	txCid, err := cid.Parse(tx.Id)
	if err != nil {
		return pendulumsettlement.SettlementRecord{}, false
	}
	node := getDagOrBlock(tx.da, txCid, fmt.Sprintf("GetDag(pendulum-settlement %s)", tx.Id))
	jsonBytes, err := node.MarshalJSON()
	if err != nil {
		return pendulumsettlement.SettlementRecord{}, false
	}
	var rec pendulumsettlement.SettlementRecord
	if err := json.Unmarshal(jsonBytes, &rec); err != nil {
		return pendulumsettlement.SettlementRecord{}, false
	}
	return rec, true
}

// AsSafetySlashReverse decodes a SafetySlashReverseRecord pointed at by
// this container's CID. Same I/O-vs-malformed-payload story as the other
// As* helpers: deterministic decode failures return false (every node skips
// alike); a transient DAG fetch fault blocks via getDagOrBlock rather than
// skipping, so it can't fork this node's ledger.
func (tx *TransactionContainer) AsSafetySlashReverse() (safetyslash.SafetySlashReverseRecord, bool) {
	if tx == nil || tx.da == nil {
		return safetyslash.SafetySlashReverseRecord{}, false
	}
	txCid, err := cid.Parse(tx.Id)
	if err != nil {
		return safetyslash.SafetySlashReverseRecord{}, false
	}
	node := getDagOrBlock(tx.da, txCid, fmt.Sprintf("GetDag(safetyslash-reverse %s)", tx.Id))
	jsonBytes, err := node.MarshalJSON()
	if err != nil {
		return safetyslash.SafetySlashReverseRecord{}, false
	}
	var rec safetyslash.SafetySlashReverseRecord
	if err := json.Unmarshal(jsonBytes, &rec); err != nil {
		return safetyslash.SafetySlashReverseRecord{}, false
	}
	return rec.Normalize(), true
}

func (tx *TransactionContainer) Decode(bytes []byte) {

}

type Oplog struct {
	Self TxSelf

	LedgerOps []ledgerSystem.OpLogEvent `json:"ledger"`
	Outputs   []OplogOutputEntry        `json:"outputs"`

	EndBlock uint64 `json:"-"`
}

func (oplog *Oplog) ExecuteTx(se *StateEngine) {
	se.LedgerState.Flush()
	se.Flush()

	aoplog := make([]ledgerSystem.OpLogEvent, 0)
	for _, v := range oplog.LedgerOps {
		v.BlockHeight = oplog.Self.BlockHeight
		aoplog = append(aoplog, v)
	}

	vscBlock, _ := se.vscBlocks.GetBlockByHeight(oplog.EndBlock - 1)

	startBlock := uint64(0)
	if vscBlock != nil {
		//Need to confirm the slot height here
		startBlock = uint64(vscBlock.EndBlock)
	}

	// se.log.Debug("Execute Oplog", oplog.EndBlock)
	se.LedgerSystem.IngestOplog(aoplog, ledgerSystem.OplogInjestOptions{
		EndHeight:   oplog.EndBlock,
		StartHeight: startBlock,
	})

	for _, v := range oplog.Outputs {
		status := transactions.TransactionStatusConfirmed
		if !v.Ok {
			status = transactions.TransactionStatusFailed
		}
		se.txDb.SetOutput(transactions.SetResultUpdate{
			Id:     v.Id,
			Status: &status,
		})
	}
}

type OffchainTransaction struct {
	Self TxSelf

	TxId string `json:"-"`

	transactionpool.VSCTransactionShell

	// DataType string `json:"__t" jsonschema:"required"`
	// Version  string `json:"__v" jsonschema:"required"`

	// Headers TransactionHeader `json:"headers"`

	//This this can be any kind of object.
	// Tx []transactionpool.VSCTransactionOp `json:"tx"`
}

// Verify signature of vsc transaction
// Note: VSC uses a segratated witness format (segwit) for transaction signatures
// This eliminates malleability issues and grants flexibility
// Thus signatures are separately stored and serialized
// Segwit only applies to transactions generally speaking

// Note: Signatures are verified on a 1:1 pubKey:sig structure
// In other words, signatures must be sorted the same as requiredAuths sort.
// Only applicable for multisig TXs
func (tx *OffchainTransaction) Verify(txSig TransactionSig, nonce int) (bool, error) {
	//Do verification logic using Key DID and Ethereum DID

	blk, err := tx.ToBlock()
	if err != nil {
		return false, err
	}

	didBufs := make([]dids.DID, len(tx.Headers.RequiredAuths))
	for i, auth := range tx.Headers.RequiredAuths {
		didBufs[i], err = dids.Parse(auth)
		if err != nil {
			return false, err
		}
	}

	return common.VerifySignatures(didBufs, blk, txSig.Sigs)
}

func (tx *OffchainTransaction) Encode() ([]byte, error) {
	return common.EncodeDagCbor(tx)
}

func (tx *OffchainTransaction) Decode(rawData []byte) error {
	// NIL-DECODE-PANIC-1 (row 97): the decode error was dropped, so an input
	// that is not DAG-CBOR (fuzz: the single byte 0xff) left dagNode nil and
	// MarshalJSON panicked. No production caller today; a future one would
	// have been a remote crash.
	dagNode, err := dagCbor.Decode(rawData, mh.SHA2_256, -1)
	if err != nil {
		return fmt.Errorf("offchain transaction is not DAG-CBOR: %w", err)
	}
	if dagNode == nil {
		return fmt.Errorf("offchain transaction decoded to nothing")
	}

	bytes, err := dagNode.MarshalJSON()
	if err != nil {
		return err
	}
	return json.Unmarshal(bytes, tx)
}

func (tx *OffchainTransaction) ToBlock() (*blocks.BasicBlock, error) {
	encodedBytes, _ := common.EncodeDagCbor(tx)

	prefix := cid.Prefix{
		Version:  1,
		Codec:    cid.DagCBOR,
		MhType:   mh.SHA2_256,
		MhLength: -1,
	}

	cid, err := prefix.Sum(encodedBytes)

	if err != nil {
		return nil, err
	}

	blk, err := blocks.NewBlockWithCid(encodedBytes, cid)
	return blk, err
}

func (tx *OffchainTransaction) Cid() cid.Cid {
	txId := cid.MustParse(tx.TxId)
	return txId
}

// Ingest records the transaction in the pool and returns the resolved op list
// plus the resolve error, so the caller (TxProposeBlock.ExecuteTx) reuses the
// resolution instead of decoding the tx a second time. An invalid tx (err !=
// nil) is still recorded — with no ops — so it is queryable and reaches a
// terminal status. It is marked FAILED later via the oplog round-trip driven by
// ExecuteBatch's TxPacket.Invalid branch, exactly as every other tx's status is
// finalized. Resolving zero ops here never means "success": empty Ops on an
// invalid tx ride the FAILED path. Resolve op builds against the version active
// at the anchored height (same height used for execution in ExecuteBatch and by
// the caller) so the indexed op types match what actually executes (e.g. F14
// unstake_hbd direction).
func (tx *OffchainTransaction) Ingest(se *StateEngine, vscBlockTxId string, txSelf TxSelf, trustedSelfActive bool) ([]VSCTransaction, error) {
	anchoredHeight := txSelf.BlockHeight
	anchoredIndex := int64(txSelf.Index)
	// anchoredOpIdx := int64(txSelf.OpIndex)

	// data := make(map[string]interface{})
	txs, resolveErr := tx.ToTransaction(se.ActiveConsensusVersion(anchoredHeight), trustedSelfActive)
	if txs == nil {
		txs = make([]VSCTransaction, 0)
	}

	opTypes := make([]string, 0)
	opTypesM := make(map[string]bool, 0)
	opList := make([]transactions.TransactionOperation, 0)

	for idx, v := range txs {
		// Defense-in-depth: ToTransaction never emits a nil VSCTransaction (it
		// returns an error instead), but guard here too — v.Type() on a nil
		// interface is the panic that halted every node in the devnet PoC.
		if v == nil {
			continue
		}
		op := transactions.TransactionOperation{
			Type: v.Type(),
			Data: v.ToData(),
			Idx:  int64(idx),
		}

		opTypesM[op.Type] = true
		opList = append(opList, op)
	}
	for opType := range opTypesM {
		opTypes = append(opTypes, opType)
	}

	se.txDb.Ingest(transactions.IngestTransactionUpdate{
		Status:         "INCLUDED",
		Id:             tx.TxId,
		AnchoredIndex:  &anchoredIndex,
		AnchoredHeight: &anchoredHeight,
		AnchoredBlock:  &txSelf.BlockId,
		AnchoredId:     &vscBlockTxId,
		Nonce:          tx.Headers.Nonce,
		RcLimit:        tx.Headers.RcLimit,
		RequiredAuths:  tx.Headers.RequiredAuths,
		OpTypes:        opTypes,
		Ops:            opList,
		//Transaction is a VSC transaction
		Type: "vsc",
	})

	return txs, resolveErr
}

func (tx *OffchainTransaction) TxSelf() TxSelf {
	return tx.Self
}

// ToTransaction resolves the offchain op list into executable VSCTransactions.
// It returns an error the moment any op cannot be executed exactly as submitted
// — an unknown op.Type, or an F4/F21 CBOR decode failure on the (fully
// attacker-controlled) op.Payload. A non-nil error means the ENTIRE transaction
// must fail: callers record it FAILED with no op executed (see TxPacket.Invalid
// and the early-fail branch in ExecuteBatch) rather than partially applying it
// or — the old bug — silently dropping the op and reporting a CONFIRMED no-op.
//
// Determinism: invalidity is a pure function of the content-addressed tx bytes
// (op.Type string match + CBOR decodability), so every node either resolves the
// identical op list or fails the identical tx, producing the same block CID.
func (tx *OffchainTransaction) ToTransaction(activeVersion consensusversion.Version, trustedSelfActive bool) ([]VSCTransaction, error) {
	self := tx.TxSelf()
	if consensusversion.TxSelfCopyActive(activeVersion) {
		self = cloneTxSelf(self)
		self.RequiredAuths = slices.Clone(tx.Headers.RequiredAuths)
	} else {
		self.RequiredAuths = tx.Headers.RequiredAuths
	}
	// SELF-INJECTION-1: pristine snapshot of the trusted base Self before the op
	// loop. Each op is decoded via DecodeTxCbor, which (below the gate) may inject
	// a payload "Self"; above the gate we restore each op's Self from this clone.
	// tx.Self was already restored to the trusted anchor upstream (AsTransaction).
	selfPristine := cloneTxSelf(self)

	output := make([]VSCTransaction, 0)
	for idx, op := range tx.Tx {
		var vtx VSCTransaction
		switch op.Type {
		case "call":
			callTx := TxVscCallContract{
				Self:  self,
				NetId: tx.Headers.NetId,
			}
			callTx.Self.OpIndex = idx
			if err := transactionpool.DecodeTxCbor(op, &callTx); err != nil {
				return nil, fmt.Errorf("op %d (%q): %w", idx, op.Type, err)
			}
			if trustedSelfActive {
				callTx.Self = selfPristine
				callTx.Self.OpIndex = idx
			} // SELF-INJECTION-1

			vtx = callTx
		case "transfer":
			transferTx := TxVSCTransfer{
				Self:  self,
				NetId: tx.Headers.NetId,
			}
			if err := transactionpool.DecodeTxCbor(op, &transferTx); err != nil {
				return nil, fmt.Errorf("op %d (%q): %w", idx, op.Type, err)
			}
			if trustedSelfActive {
				transferTx.Self = selfPristine
			} // SELF-INJECTION-1

			vtx = transferTx
		case "withdraw":
			withdrawTx := TxVSCWithdraw{
				Self:  self,
				NetId: tx.Headers.NetId,
			}
			if err := transactionpool.DecodeTxCbor(op, &withdrawTx); err != nil {
				return nil, fmt.Errorf("op %d (%q): %w", idx, op.Type, err)
			}
			if trustedSelfActive {
				withdrawTx.Self = selfPristine
			} // SELF-INJECTION-1

			vtx = &withdrawTx
		case "stake_hbd":
			stakeTx := TxStakeHbd{
				Self: self,

				NetId: tx.Headers.NetId,
			}

			if err := transactionpool.DecodeTxCbor(op, &stakeTx); err != nil {
				return nil, fmt.Errorf("op %d (%q): %w", idx, op.Type, err)
			}
			if trustedSelfActive {
				stakeTx.Self = selfPristine
			} // SELF-INJECTION-1

			vtx = &stakeTx
		case "unstake_hbd":
			// F14: correct the offchain unstake_hbd direction, version-gated on the
			// 0.4.0 consensus line (UnstakeHbdDirectionFixActive). Below the line this
			// case built TxStakeHbd (identical to "stake_hbd"), so an offchain
			// unstake_hbd STAKED funds instead of releasing them — the wrong
			// direction. Correcting it changes ledger state on a VALID input, so it
			// must flip network-wide only once the floor reaches 0.4.0; activeVersion
			// is resolved by the caller from the op's anchored height
			// (ActiveConsensusVersion), on-chain and identical on every node, so a
			// full reindex reproduces historical ledger state. At/above 0.4.0, build
			// the dedicated TxUnstakeHbd, whose ExecuteTx calls ledgerSession.Unstake.
			// (The L1 vsc.unstake_hbd path was already correct; only this offchain
			// path was wrong.)
			if consensusversion.UnstakeHbdDirectionFixActive(activeVersion) {
				unstakeTx := TxUnstakeHbd{
					Self:  self,
					NetId: tx.Headers.NetId,
				}

				if err := transactionpool.DecodeTxCbor(op, &unstakeTx); err != nil {
					return nil, fmt.Errorf("op %d (%q): %w", idx, op.Type, err)
				}
				if trustedSelfActive {
					unstakeTx.Self = selfPristine
				} // SELF-INJECTION-1

				vtx = &unstakeTx
				break
			}

			stakeTx := TxStakeHbd{
				Self:  self,
				NetId: tx.Headers.NetId,
			}

			if err := transactionpool.DecodeTxCbor(op, &stakeTx); err != nil {
				return nil, fmt.Errorf("op %d (%q): %w", idx, op.Type, err)
			}
			if trustedSelfActive {
				stakeTx.Self = selfPristine
			} // SELF-INJECTION-1

			vtx = &stakeTx
		default:
			// F4: an unknown op.Type previously left vtx as a nil VSCTransaction
			// interface, dereferenced (v.Type()) in Ingest/ExecuteBatch and
			// panicking ProcessBlock on every ingesting node (unprivileged,
			// network-wide chain halt, devnet-confirmed). An unknown op cannot be
			// executed as submitted, so fail the entire tx deterministically.
			return nil, fmt.Errorf("op %d: unknown op type %q", idx, op.Type)
		}

		// Defense-in-depth: a known case that forgets to set vtx must still fail
		// the tx, never silently drop the op (a nil here is what halts the chain).
		if vtx == nil {
			return nil, fmt.Errorf("op %d (%q): nil transaction produced", idx, op.Type)
		}
		output = append(output, vtx)
	}

	return output, nil
}

func (tx *OffchainTransaction) Type() string {
	return "offchain"
}

var _ VscTxContainer = &OffchainTransaction{}

type VSCTransaction interface {
	ExecuteTx(
		se common_types.StateEngine,
		ledgerSession ledgerSystem.LedgerSession,
		rcSession rcSystem.RcSession,
		callSession *contract_session.CallSession,
		rcPayer string,
	) TxResult
	TxSelf() TxSelf
	ToData() map[string]interface{}
	Type() string
}

type VscTxContainer interface {
	Type() string //Hive, offchain
	// ToTransaction resolves the offchain op list into executable VSCTransactions.
	// activeVersion is the chain-active consensus version at the tx's anchored
	// height (StateEngine.ActiveConsensusVersion), threaded in so version-gated op
	// builds (e.g. F14 unstake_hbd direction) resolve deterministically on-chain.
	// trustedSelfActive (SELF-INJECTION-1) is resolved from the TRUSTED L1 landing
	// height, not the producer-supplied block range, and gates the per-op Self
	// rebuild; it is separate from activeVersion so the fix cannot be dodged for a
	// window at the 0.14 boundary by a low Br[1].
	ToTransaction(activeVersion consensusversion.Version, trustedSelfActive bool) ([]VSCTransaction, error)
}

// tssKeyAllowlistFor resolves the TSS key-creation allowlist for a transaction
// (KEY-SPAM-1 / 18j), or nil when the restriction is not yet in force.
//
// Returning nil before activation is what keeps the change fork-safe: an empty
// allowlist means unrestricted in TssCreateKey, so a node running this binary
// before 0.13.0 accepts exactly the same create_key calls as one that is not.
func tssKeyAllowlistFor(sconf systemconfig.SystemConfig, blockHeight uint64, activeVersion consensusversion.Version) []string {
	if sconf == nil || !consensusversion.TssKeyAllowlistActive(activeVersion) {
		return nil
	}
	return sconf.TssKeyContractAllowlistAt(blockHeight)
}
