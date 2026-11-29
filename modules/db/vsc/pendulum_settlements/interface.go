package pendulum_settlements

import a "vsc-node/modules/aggregate"

// PendulumSettlements stores the per-epoch settlement markers written by the
// state engine after applying a BlockTypePendulumSettlement record. It is a
// summary index only — the full payload lives in the VSC block that carried
// the settlement tx.
type PendulumSettlements interface {
	a.Plugin

	// SaveMarker upserts a marker for the given epoch.
	SaveMarker(rec SettlementMarker) error

	// GetLatestSettledEpoch returns the highest epoch that has been settled.
	// Returns 0, false if no settlement has been applied yet.
	GetLatestSettledEpoch() (uint64, bool)

	// LatestSettledEpoch is GetLatestSettledEpoch with the read error
	// surfaced: (0, false, nil) means no marker exists, a non-nil error means
	// the read failed and the answer is UNKNOWN. Consensus callers must use
	// this one and fail-stop on the error (H9 SETTLE-REFUSE-WEDGE-1: reading
	// a failed read as "nothing settled" wedged a node on its old committee).
	LatestSettledEpoch() (uint64, bool, error)

	// GetMarker returns the marker for `epoch`, if present.
	GetMarker(epoch uint64) (*SettlementMarker, bool, error)
}
