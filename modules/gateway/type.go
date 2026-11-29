package gateway

import "github.com/vsc-eco/hivego"

type ChainAction struct {
	Ops        []string `json:"ops"`
	ClearedOps string   `json:"cleared_ops"`
	// RefundedOps (0.17.0, WithdrawRefundActive): withdrawals this batch does
	// not pay because Hive never could; each is credited back to its sender at
	// ingest. Omitted when empty, so every header without one is byte-identical
	// to the pre-0.17 format.
	RefundedOps []string `json:"refunded_ops,omitempty"`
}

type signingPackage struct {
	Ops  []hivego.HiveOperation
	Tx   hivego.HiveTransaction
	TxId string
}
