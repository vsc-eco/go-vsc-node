package contracts

import (
	a "vsc-node/modules/aggregate"
	tss_db "vsc-node/modules/db/vsc/tss"
)

type Contracts interface {
	a.Plugin
	RegisterContract(contractId string, args Contract)
	ContractById(contractId string, height uint64) (Contract, error)
	FindContracts(contractId *string, code *string, historical *bool, offset int, limit int) ([]Contract, error)
	// FindActiveContracts returns the version active at head for each matching id
	// (excludes pending/timelocked and cancelled versions).
	FindActiveContracts(contractId *string, code *string, head uint64, offset int, limit int) ([]Contract, error)
	// FindPendingUpdates returns queued updates not yet active at head.
	FindPendingUpdates(contractId *string, head uint64, offset int, limit int) ([]Contract, error)
	// ContractHistory returns the versions of a contract submitted at or below
	// height, oldest first, at most limit of them. It surfaces every read error,
	// so a caller on the block path can fail-stop. Only the fields that say which
	// build a version is and whether it was cancelled are filled
	// (ContractVersion).
	ContractHistory(contractId string, height uint64, limit int) ([]ContractVersion, error)
	// CancelPendingUpdate tombstones still-pending versions of a contract; returns
	// how many were cancelled.
	CancelPendingUpdate(contractId string, head uint64, cancelledHeight uint64, cancelledTx string, targetTx *string) (int, error)
}

type ContractState interface {
	a.Plugin
	// IngestOutput upserts a contract output and RETURNS the write error
	// (CONTRACT-OUTPUT-WRITE-NOFAILSTOP-1): callers on the block path fail-stop.
	IngestOutput(inputArgs IngestOutputArgs) error
	GetLastOutput(contractId string, height uint64) (ContractOutput, error)
	// GetLastOutputStrict is GetLastOutput but SURFACES the FindOne error instead of
	// swallowing it, so a consensus-critical caller (#11 bond-lock) can fail-STOP on a
	// transient per-node infra error rather than fail-open (diverge → fork). A
	// mongo.ErrNoDocuments error is a DETERMINISTIC absence (no output <= height,
	// identical on all nodes); any other error is treated as transient.
	GetLastOutputStrict(contractId string, height uint64) (ContractOutput, error)
	FindOutputs(id *string, input *string, contract *string, fromBlock *uint64, toBlock *uint64, offset int, limit int) ([]ContractOutput, error)
}

type IngestOutputArgs struct {
	Id          string
	ContractId  string
	StateMerkle string

	Inputs  []string
	Results []ContractOutputResult `bson:"results"`

	Metadata ContractMetadata `bson:"metadata"`

	AnchoredBlock  string
	AnchoredHeight int64
	AnchoredId     string
	AnchoredIndex  int64
}

type ContractOutputResult struct {
	Ret    string               `json:"ret" bson:"ret"`
	Ok     bool                 `json:"ok" bson:"ok"`
	Err    *ContractOutputError `json:"err,omitempty" bson:"err,omitempty"`
	ErrMsg string               `json:"errMsg,omitempty" bson:"errMsg,omitempty"`
	Logs   []string             `json:"logs,omitempty" bson:"logs,omitempty"`
	TssOps []tss_db.TssOp       `json:"tss_ops,omitempty" bson:"tss_ops,omitempty"`
}

type ContractOutput struct {
	Id          string           `json:"id"`
	BlockHeight int64            `json:"block_height" bson:"block_height"`
	Timestamp   *string          `json:"timestamp,omitempty" bson:"timestamp,omitempty"`
	ContractId  string           `json:"contract_id" bson:"contract_id"`
	Inputs      []string         `json:"inputs"`
	Metadata    ContractMetadata `json:"metadata"`
	//This might not be used

	Results     []ContractOutputResult `json:"results" bson:"results"`
	StateMerkle string                 `json:"state_merkle" bson:"state_merkle"`
}

type ContractUpdate struct {
	Id          string  `json:"id" bson:"_id"`
	ContractId  string  `json:"contract_id" bson:"contract_id"`
	BlockHeight int64   `json:"block_height" bson:"block_height"`
	Ts          *string `json:"ts,omitempty" bson:"ts,omitempty"`
	Owner       string  `json:"owner" bson:"owner"`
	Code        string  `json:"code" bson:"code"`
}

type ContractOutputError = string

type ContractMetadata struct {
	CurrentSize int `json:"currentSize,omitempty"`
	MaxSize     int `json:"maxSize,omitempty"`
}

type ICCallOptions struct {
	Intents []Intent `json:"intents,omitempty"`
	// Try opts the call into try/catch semantics: if the callee reverts, the
	// caller is NOT trapped — instead the call returns a structured outcome
	// ({"ok":false,...}) and every state/ledger effect of the callee is rolled
	// back to a savepoint taken just before it. RC and gas are still charged (the
	// callee really executed). Default false keeps the legacy abort-propagates
	// behaviour, so existing contracts are unaffected.
	Try bool `json:"try,omitempty"`
}

const (
	RUNTIME_ERROR       ContractOutputError = "runtime_error"
	RUNTIME_ABORT       ContractOutputError = "runtime_abort"
	RUNTIME_INVALID     ContractOutputError = "runtime_invalid"
	IC_INVALD_PAYLD     ContractOutputError = "ic_invalid_payload"
	IC_CONTRT_NOT_FND   ContractOutputError = "ic_contract_not_found"
	IC_CONTRT_GET_ERR   ContractOutputError = "ic_contract_get_error"
	IC_CODE_FET_ERR     ContractOutputError = "ic_code_fetch_error"
	IC_CID_DEC_ERR      ContractOutputError = "ic_cid_decode_error"
	IC_RCSE_LIMIT_HIT   ContractOutputError = "ic_recursion_limit_hit"
	GAS_LIMIT_HIT       ContractOutputError = "gas_limit_hit"
	SDK_ERROR           ContractOutputError = "sdk_error"
	MISSING_REQ_AUTH    ContractOutputError = "missing_required_auth"
	ENV_VAR_ERROR       ContractOutputError = "env_var_error"
	LEDGER_ERROR        ContractOutputError = "ledger_error"
	LEDGER_INTENT_ERROR ContractOutputError = "ledger_intent_error"
	WASM_INIT_ERROR     ContractOutputError = "wasm_init_error"
	WASM_RET_ERROR      ContractOutputError = "wasm_ret_error"
	WASM_FUNC_NOT_FND   ContractOutputError = "wasm_function_not_found"
	UNK_ERROR           ContractOutputError = "unknown_error"
	TSS_KEY_NOT_FOUND   ContractOutputError = "tss_key_not_found"
	TSS_KEY_DUPLICATE   ContractOutputError = "tss_key_duplicate"
	// From consensus 0.16.0: the call would take its contract's output for the
	// block, or the block's ledger record, over its size bound.
	OUTPUT_TOO_LARGE ContractOutputError = "output_too_large"
	// From consensus 0.19.0: the contract module did not pass the wasm
	// admission guard (modules/wasm/guard), so WasmEdge never loaded it.
	WASM_GUARD_REFUSED ContractOutputError = "wasm_guard_refused"
	// From consensus 0.20.0: the slot's user contract calls have used
	// params.MAX_SLOT_CALL_RC, so the call did not run.
	SLOT_CALL_BUDGET_USED ContractOutputError = "slot_call_budget_used"
)
