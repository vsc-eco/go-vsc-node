package state_engine

import (
	"bytes"
	"fmt"
	"strings"

	"vsc-node/modules/common"
	pendulumoracle "vsc-node/modules/incentive-pendulum/oracle"
	"vsc-node/modules/incentive-pendulum/rewards"
	pendulumsettlement "vsc-node/modules/incentive-pendulum/settlement"
	ledgerSystem "vsc-node/modules/ledger-system"

	pendulum_settlements_db "vsc-node/modules/db/vsc/pendulum_settlements"
)

// GetLatestSettledEpoch returns the highest epoch that has been finalized by
// applyPendulumSettlement (and persisted to pendulum_settlements). Used by
// the election proposer's `canHold` guard and by the `vsc.election_result`
// handler's "prior epoch must be settled" check.
//
// Returns 0 if no settlement has been recorded yet — that is "no epoch has
// closed cleanly" and matches the genesis state.
func (se *StateEngine) GetLatestSettledEpoch() uint64 {
	if se == nil || se.pendulumSettlementsDb == nil {
		return 0
	}
	// H9 SETTLE-REFUSE-WEDGE-1: fail-stop. A failed read used to come back
	// as 0 ("nothing settled"), so one transient Mongo error made the next
	// settlement fail its prev_epoch check and the election defer on this
	// node, for good (devnet: wedged 3 epochs behind, no recovery).
	var epoch uint64
	blockingRetry("pendulum_settlements.LatestSettledEpoch", func() error {
		var err error
		epoch, _, err = se.pendulumSettlementsDb.LatestSettledEpoch()
		return err
	})
	return epoch
}

// seedPendulumSettlement bootstraps the settlement chain on a network that
// pre-dates inlined settlement. Run once at state-engine Init, before block
// consumption.
//
// On an in-place upgrade the pendulum_settlements collection is empty, so
// GetLatestSettledEpoch() returns 0 and the proposer's canHold gate
// (latestSettled >= closingEpoch-1) can never be satisfied — elections halt.
// Seeding a single marker for the network-wide PendulumSeedEpoch constant
// fixes that: every node (in-place or reindexed) arrives at the identical
// latestSettledEpoch, so composed settlement PrevEpoch values agree and the
// gate passes for the first post-rollout election.
//
// No-ops when: PendulumSeedEpoch is 0 (fresh chain built with settlement
// already present — latestSettledEpoch advances naturally from genesis), or a
// marker already exists (already seeded, or the chain has advanced past it —
// must not clobber real state with the seed value).
func (se *StateEngine) seedPendulumSettlement() {
	if se == nil || se.pendulumSettlementsDb == nil || se.sconf == nil {
		return
	}
	cp := se.sconf.ConsensusParams()
	if !cp.PendulumSeedConfigured() {
		return
	}
	seedEpoch := cp.PendulumSeedEpoch
	var found bool
	blockingRetry("pendulum_settlements.LatestSettledEpoch(seed)", func() error {
		var err error
		_, found, err = se.pendulumSettlementsDb.LatestSettledEpoch()
		return err
	})
	if found {
		return
	}
	// SETTLE-MARKER family: an upsert by epoch, safe to repeat.
	blockingRetry("pendulum_settlements.SaveMarker(seed)", func() error {
		return se.pendulumSettlementsDb.SaveMarker(pendulum_settlements_db.SettlementMarker{
			Epoch: seedEpoch,
		})
	})
	log.Info("pendulum settlement: seeded bootstrap marker", "seed_epoch", seedEpoch)
}

// applyPendulumSettlement applies a SettlementRecord that landed inside a VSC
// block. The record's bytes were already validated by the closing committee's
// 2/3 BLS aggregate at block-acceptance time; this function adds two layers
// of defense-in-depth before touching the ledger:
//
//  1. Structural validation (validatePendulumSettlement) — pure-arithmetic
//     conservation + committee-membership check. Cheap, no flush-timing
//     risk. Hard-fails the apply on violation.
//  2. Re-derivation (rederivePendulumSettlement) — re-runs ComposeRecord
//     against the same on-chain inputs at the snapshot heights and byte-
//     compares the CBOR encoding. Hard-fails on byte mismatch; transient
//     inability to run the re-derivation falls through to the structural
//     check we already passed.
//
// Per-distribution failures inside the loop are logged and skipped (matches
// the codebase-wide ledger-write convention — recovery via restart-replay
// + idempotent upserts, not transactional rollback). Real atomicity should
// come from a future refactor that wraps multi-record writes in
// mongo.Session.WithTransaction at the LedgerDb level.
//
// Idempotency: the pendulum_settlements collection's epoch index gates
// re-application; a record for an already-settled epoch is a no-op.
//
// Chain-continuity: rec.PrevEpoch must equal the current latestSettledEpoch.
// Mismatches indicate a misordered or skipped settlement and are dropped.
func (se *StateEngine) applyPendulumSettlement(rec pendulumsettlement.SettlementRecord, blockHeight uint64) {
	if se == nil || se.LedgerSystem == nil || se.pendulumSettlementsDb == nil {
		return
	}

	latest := se.GetLatestSettledEpoch()
	if rec.Epoch <= latest {
		log.Warn("pendulum settlement: duplicate or stale epoch dropped",
			"record_epoch", rec.Epoch, "latest_settled_epoch", latest)
		return
	}
	if rec.PrevEpoch != latest {
		log.Warn("pendulum settlement: prev_epoch mismatch — chain continuity broken",
			"record_epoch", rec.Epoch, "record_prev_epoch", rec.PrevEpoch,
			"latest_settled_epoch", latest)
		return
	}

	// Defense-in-depth pass 1: structural safety. Catches paying outsiders,
	// over-spending the bucket, and sum/distribution conservation breaks
	// regardless of any other state. Pure-arithmetic over the payload plus
	// a committee-membership lookup at the snapshot height; cannot false-
	// positive due to per-node DB flush timing.
	if err := se.validatePendulumSettlement(rec); err != nil {
		log.Error("pendulum settlement: structural validation failed; refusing to apply",
			"epoch", rec.Epoch, "err", err)
		return
	}

	// Defense-in-depth pass 2: re-derive the expected payload from on-chain
	// reads at the snapshot heights and byte-compare via CBOR. The 2/3 BLS
	// aggregate is the primary check; this is the second line — if our own
	// re-derivation disagrees with what the chain attested, refuse rather
	// than silently apply a payload we would not have signed.
	//
	// TESTNET-ONLY HISTORICAL-REPLAY GUARD — do NOT replicate to any other
	// network. Early testnet history contains settlements composed and 2/3-BLS-
	// ratified against a HIVE_CONSENSUS bond that a NON-DETERMINISTIC liveness
	// slash reduced live (an honest producer slashed because its committee was
	// too slow to attest a block). That slash left no deterministic on-chain
	// fault, so a from-scratch reindex never reproduces it: re-derivation always
	// recomputes the pre-slash bond and byte-mismatches the attested record,
	// freezing every reindex at the first affected epoch (555, L1 ~3,425,393).
	// Below this pinned L1 height we skip pass 2 and rely on pass 1 (structural
	// validation — conservation + committee/delegator membership, already run
	// above) plus the record's own 2/3 BLS aggregate, applying the attested
	// history as-is. At/above the height, strict re-derivation stays fully in
	// force for all new epochs. Hardcoded (not config) and testnet-gated so it
	// can never be enabled on mainnet: mainnet has no such history and this must
	// never weaken its consensus boundary. blockHeight is the L1 height at which
	// the carrying election_result confirmed.
	const testnetReplayNoRederiveBelowHeight = 4769770
	skipRederive := se.sconf != nil && se.sconf.OnTestnet() && blockHeight < testnetReplayNoRederiveBelowHeight
	if skipRederive {
		log.Warn("pendulum settlement: TESTNET replay guard active — skipping re-derivation, applying attested record on structural validation + BLS only",
			"epoch", rec.Epoch, "block_height", blockHeight, "boundary_height", testnetReplayNoRederiveBelowHeight)
	} else if mismatchErr, ran := se.rederivePendulumSettlement(rec); ran && mismatchErr != nil {
		log.Error("pendulum settlement: re-derivation mismatch; refusing to apply",
			"epoch", rec.Epoch, "err", mismatchErr)
		return
	} else if !ran {
		log.Warn("pendulum settlement: re-derivation could not run; relying on structural validation only",
			"epoch", rec.Epoch)
	}

	txID := pendulumSettlementTxID(rec.Epoch)

	// Per-distribution apply. Validation layer 1 already guarantees
	// TotalDistributed ≤ Bucket, so PendulumDistribute can't fail from
	// insufficient funds; the remaining failure surface is a transient Mongo
	// write error, which StoreLedger now surfaces (it used to be swallowed) as
	// res.Ok == false.
	//
	// If ANY distribution write fails we must NOT advance the settlement marker
	// below: leaving the epoch unsettled lets restart-replay re-attempt it. The
	// record IDs are deterministic (txID#acct) so the retry idempotently
	// re-upserts the writes that did land and completes the ones that didn't —
	// the codebase's documented "deterministic IDs + idempotent upserts +
	// restart-replay" recovery story. Advancing the marker past a failed write
	// would mark a lossy epoch permanently settled, the exact silent-fund-loss
	// bug this guards against.
	distributeFailed := false
	for _, d := range rec.Distributions {
		if d.HBDAmt <= 0 {
			continue
		}
		acct := d.Account
		if !strings.HasPrefix(acct, "hive:") {
			acct = "hive:" + acct
		}
		txKey := txID + "#" + acct
		res := se.LedgerSystem.PendulumDistribute(acct, d.HBDAmt, txKey, blockHeight)
		if !res.Ok {
			log.Error("pendulum settlement: distribute failed; epoch will not be marked settled",
				"account", acct, "amount_hbd", d.HBDAmt, "msg", res.Msg, "epoch", rec.Epoch)
			distributeFailed = true
		}
	}

	if distributeFailed {
		// Do not SaveMarker — restart-replay will re-attempt this epoch.
		return
	}

	if remaining := se.LedgerSystem.PendulumBucketBalance(ledgerSystem.PendulumNodesHBDBucket, blockHeight); remaining != rec.ResidualHBD {
		log.Warn("pendulum settlement: residual differs from record",
			"epoch", rec.Epoch, "blockHeight", blockHeight, "record_residual", rec.ResidualHBD, "live_residual", remaining)
	}

	// SETTLE-MARKER-WRITE-WEDGE-1: fail-stop. The distributions above have
	// landed; returning here without the marker left the epoch unsettled on
	// this node and deferred every later election (devnet: 3 epochs behind,
	// no recovery). SaveMarker is an upsert by epoch, so retrying is safe.
	marker := pendulum_settlements_db.SettlementMarker{
		Epoch:               rec.Epoch,
		BlockHeight:         blockHeight,
		SnapshotRangeFrom:   rec.SnapshotRangeFrom,
		SnapshotRangeTo:     rec.SnapshotRangeTo,
		TotalDistributedHBD: rec.TotalDistributedHBD,
		ResidualHBD:         rec.ResidualHBD,
	}
	blockingRetry(fmt.Sprintf("pendulum_settlements.SaveMarker(epoch %d)", rec.Epoch), func() error {
		return se.pendulumSettlementsDb.SaveMarker(marker)
	})

	log.Info("pendulum settlement applied",
		"epoch", rec.Epoch, "prev_epoch", rec.PrevEpoch,
		"total_distributed_hbd", rec.TotalDistributedHBD,
		"residual_hbd", rec.ResidualHBD,
		"distributions", len(rec.Distributions),
		"reductions", len(rec.RewardReductions))
}

// validatePendulumSettlement performs structural safety checks that hold
// regardless of state-engine flush timing — pure arithmetic over the
// payload plus a committee-membership lookup at the snapshot height. Even
// though the carrying VSC block is BLS-attested by 2/3 of the committee,
// these checks catch the most exploitable abuse classes (paying non-
// members, over-spending the bucket, sum/distribution mismatch) that a
// malicious leader plus complicit signers could attempt.
//
// Returns an error on any structural violation; the caller refuses the
// apply. A transient electionDb error during the membership check is
// downgraded to a warning so a single-node DB blip doesn't cause this
// node to drop a legitimate settlement — the arithmetic invariants above
// still bound the worst case.
func (se *StateEngine) validatePendulumSettlement(rec pendulumsettlement.SettlementRecord) error {
	if rec.BucketBalanceHBD < 0 {
		return fmt.Errorf("negative BucketBalanceHBD %d", rec.BucketBalanceHBD)
	}
	if rec.TotalDistributedHBD < 0 {
		return fmt.Errorf("negative TotalDistributedHBD %d", rec.TotalDistributedHBD)
	}
	// Over-spend check fires before negative-residual so the more exploit-
	// relevant message wins when both are violated by the same payload.
	if rec.TotalDistributedHBD > rec.BucketBalanceHBD {
		return fmt.Errorf("TotalDistributedHBD %d exceeds BucketBalanceHBD %d",
			rec.TotalDistributedHBD, rec.BucketBalanceHBD)
	}
	if rec.ResidualHBD < 0 {
		return fmt.Errorf("negative ResidualHBD %d", rec.ResidualHBD)
	}
	if rec.TotalDistributedHBD+rec.ResidualHBD != rec.BucketBalanceHBD {
		return fmt.Errorf("conservation broken: distributed %d + residual %d != bucket %d",
			rec.TotalDistributedHBD, rec.ResidualHBD, rec.BucketBalanceHBD)
	}

	var sum int64
	for _, d := range rec.Distributions {
		if d.HBDAmt < 0 {
			return fmt.Errorf("negative distribution amount %d for %s", d.HBDAmt, d.Account)
		}
		sum += d.HBDAmt
	}
	if sum != rec.TotalDistributedHBD {
		return fmt.Errorf("sum(distributions)=%d != TotalDistributedHBD=%d",
			sum, rec.TotalDistributedHBD)
	}

	if se.electionDb == nil {
		return nil
	}
	// SETTLE-VALIDATE-FAILOPEN-1 (H12, row 86): a transient read used to
	// skip the membership check (and, below, the re-derivation) on that node
	// only. Fail-stop; only a deterministic miss (the same on every node)
	// still skips it.
	election, ok := se.electionByHeightOrBlock(rec.SnapshotRangeTo, "settlement validation")
	if !ok {
		log.Warn("pendulum settlement: no election at snapshot height during validation; membership check skipped",
			"epoch", rec.Epoch, "snapshot_to", rec.SnapshotRangeTo)
		return nil
	}
	if len(election.Members) == 0 {
		return fmt.Errorf("election at snapshot_to=%d has no members", rec.SnapshotRangeTo)
	}
	members := make(map[string]struct{}, len(election.Members))
	memberList := make([]string, 0, len(election.Members))
	for _, m := range election.Members {
		acct := m.Account
		if !strings.HasPrefix(acct, "hive:") {
			acct = "hive:" + acct
		}
		members[acct] = struct{}{}
		memberList = append(memberList, acct)
	}

	// Consensus 0.5.0: share-mode nodes pay their delegators, so a distribution
	// to a non-committee account is legitimate iff that account is a delegator
	// to a share-mode committee node at the snapshot height. Build the allowed
	// delegator set from the same deterministic source the re-derivation uses.
	//
	// On a transient read failure the set is empty, so a (legitimate) delegator
	// distribution would be strictly rejected here and the apply refused WITHOUT
	// advancing the settlement marker — restart-replay then re-attempts the
	// epoch once the read recovers (the codebase's standard "deterministic ids +
	// idempotent upserts + replay" self-healing path). So a read blip delays the
	// settlement on that node, it never diverges, and the actual payouts always
	// come from the attested, BLS-aggregated record. With no share nodes the set
	// is empty and this is byte-identical to the pre-0.5.0 members-only check.
	shareDelegations, _ := se.PendulumShareDelegations(memberList, rec.SnapshotRangeTo)
	allowedDelegators := make(map[string]struct{})
	for _, edges := range shareDelegations {
		for dlg := range edges {
			allowedDelegators[dlg] = struct{}{}
		}
	}
	for _, d := range rec.Distributions {
		acct := d.Account
		if !strings.HasPrefix(acct, "hive:") {
			acct = "hive:" + acct
		}
		if _, ok := members[acct]; ok {
			continue
		}
		if _, ok := allowedDelegators[acct]; ok {
			continue
		}
		return fmt.Errorf("distribution to non-committee account %s at epoch=%d",
			d.Account, rec.Epoch)
	}
	for _, r := range rec.RewardReductions {
		acct := r.Account
		if !strings.HasPrefix(acct, "hive:") {
			acct = "hive:" + acct
		}
		if _, ok := members[acct]; !ok {
			return fmt.Errorf("reward reduction for non-committee account %s at epoch=%d",
				r.Account, rec.Epoch)
		}
	}
	return nil
}

// rederivePendulumSettlement re-runs ComposeRecord against the same on-chain
// inputs the leader used and byte-compares the CBOR encoding with rec. The
// snapshot heights (SnapshotRangeFrom/To) are the contract that lets every
// honest node — at any apply time, regardless of when its consumer caught
// up — read identical inputs and produce a byte-equal record.
//
// Returns:
//   - (nil, true) if the re-derivation ran and matched the payload,
//   - (mismatchErr, true) if it ran and the bytes diverged (caller refuses apply),
//   - (nil, false) if it could not run because of a transient input
//     unavailability (caller falls back to structural validation only).
func (se *StateEngine) rederivePendulumSettlement(rec pendulumsettlement.SettlementRecord) (mismatchErr error, ran bool) {
	if se == nil || se.electionDb == nil || se.balanceDb == nil || se.LedgerSystem == nil {
		return nil, false
	}
	election, ok := se.electionByHeightOrBlock(rec.SnapshotRangeTo, "settlement re-derivation") // row 86
	if !ok || len(election.Members) == 0 {
		return nil, false
	}

	members := make([]string, 0, len(election.Members))
	for _, m := range election.Members {
		acct := m.Account
		if !strings.HasPrefix(acct, "hive:") {
			acct = "hive:" + acct
		}
		members = append(members, acct)
	}

	bonds, bondsErr := pendulumsettlement.ReadCommitteeBonds(se.balanceDb, members, rec.SnapshotRangeFrom, rec.SnapshotRangeTo)
	if bondsErr != nil {
		// Fail-stop (audit GAP-1): a non-deterministic bond-read error must make
		// this node abstain from re-deriving the settlement (return no expected
		// record) rather than compute a divergent one — same contract as the
		// election read failure above.
		return nil, false
	}
	bucket := se.LedgerSystem.PendulumBucketBalance(ledgerSystem.PendulumNodesHBDBucket, rec.SnapshotRangeTo)
	// bucket==0 is a real (empty-activity) state ComposeRecord must
	// re-derive against; bonds==0 only matters when bucket>0 and the
	// composer would have errored. Both are passed through and let
	// ComposeRecord decide.
	if bucket < 0 {
		return nil, false
	}

	reductions := rewards.ComputeReductionsForEpoch(
		se.PendulumEpochInputsProvider(),
		rec.SnapshotRangeFrom,
		rec.SnapshotRangeTo,
		uint64(pendulumoracle.DefaultTickIntervalBlocks),
	)

	// Consensus 0.5.0: re-read the share-mode delegation edges at the SAME
	// pinned height (SnapshotRangeTo) the producer used, so the re-derived
	// record's per-delegator distributions byte-match. A transient read failure
	// means we can't re-derive deterministically — fall back to structural
	// validation rather than risk a false byte-mismatch.
	shareDelegations, sdOk := se.PendulumShareDelegations(members, rec.SnapshotRangeTo)
	if !sdOk {
		return nil, false
	}

	expected, err := pendulumsettlement.ComposeRecord(pendulumsettlement.ComposeInputs{
		Epoch:               rec.Epoch,
		PrevEpoch:           rec.PrevEpoch,
		EpochStartBh:        rec.SnapshotRangeFrom,
		SlotHeight:          rec.SnapshotRangeTo,
		CommitteeBonds:      bonds,
		BucketBalanceHBD:    bucket,
		ReductionsByAccount: reductions,
		ShareDelegations:    shareDelegations,
	})
	if err != nil || expected == nil {
		return nil, false
	}

	expectedBytes, err := common.EncodeDagCbor(*expected)
	if err != nil {
		return nil, false
	}
	actualBytes, err := common.EncodeDagCbor(rec)
	if err != nil {
		return nil, false
	}
	if !bytes.Equal(expectedBytes, actualBytes) {
		// Diagnostic: name the field(s) that diverge so an operator can localise a
		// replay divergence WITHOUT another instrumented rebuild — a differing
		// bucket_hbd points at the pendulum bucket (seed / accrual / a dropped
		// historical settlement), a differing per-account distribution or a
		// residual/total points at the committee-bond inputs (ledger state). The
		// refuse-to-apply behaviour is unchanged; this only enriches the error the
		// caller already logs.
		return fmt.Errorf("settlement byte mismatch (expected %d bytes, got %d): %s",
			len(expectedBytes), len(actualBytes), diffSettlementRecords(*expected, rec)), true
	}
	return nil, true
}

// diffSettlementRecords formats the fields that differ between a re-derived
// settlement (exp) and the on-chain record (got). Diagnostic only — it builds a
// log string and never affects state or the byte compare above. Accounts are
// iterated in the records' existing (Account-sorted) order for stable output.
func diffSettlementRecords(exp, got pendulumsettlement.SettlementRecord) string {
	var b strings.Builder
	addU := func(field string, e, g uint64) {
		if e != g {
			fmt.Fprintf(&b, " %s(exp=%d got=%d)", field, e, g)
		}
	}
	addI := func(field string, e, g int64) {
		if e != g {
			fmt.Fprintf(&b, " %s(exp=%d got=%d)", field, e, g)
		}
	}
	addU("epoch", exp.Epoch, got.Epoch)
	addU("prev_epoch", exp.PrevEpoch, got.PrevEpoch)
	addU("snapshot_from", exp.SnapshotRangeFrom, got.SnapshotRangeFrom)
	addU("snapshot_to", exp.SnapshotRangeTo, got.SnapshotRangeTo)
	addI("bucket_hbd", exp.BucketBalanceHBD, got.BucketBalanceHBD)
	addI("total_distributed_hbd", exp.TotalDistributedHBD, got.TotalDistributedHBD)
	addI("residual_hbd", exp.ResidualHBD, got.ResidualHBD)

	gotDist := make(map[string]int64, len(got.Distributions))
	for _, d := range got.Distributions {
		gotDist[d.Account] = d.HBDAmt
	}
	expDist := make(map[string]int64, len(exp.Distributions))
	for _, d := range exp.Distributions {
		expDist[d.Account] = d.HBDAmt
		if g, ok := gotDist[d.Account]; !ok {
			fmt.Fprintf(&b, " dist[%s](exp=%d got=<absent>)", d.Account, d.HBDAmt)
		} else if g != d.HBDAmt {
			fmt.Fprintf(&b, " dist[%s](exp=%d got=%d)", d.Account, d.HBDAmt, g)
		}
	}
	for _, d := range got.Distributions {
		if _, ok := expDist[d.Account]; !ok {
			fmt.Fprintf(&b, " dist[%s](exp=<absent> got=%d)", d.Account, d.HBDAmt)
		}
	}

	gotReduc := make(map[string]int, len(got.RewardReductions))
	for _, r := range got.RewardReductions {
		gotReduc[r.Account] = r.Bps
	}
	expReduc := make(map[string]int, len(exp.RewardReductions))
	for _, r := range exp.RewardReductions {
		expReduc[r.Account] = r.Bps
		if g, ok := gotReduc[r.Account]; !ok {
			fmt.Fprintf(&b, " reduc[%s](exp=%d got=<absent>)", r.Account, r.Bps)
		} else if g != r.Bps {
			fmt.Fprintf(&b, " reduc[%s](exp=%d got=%d)", r.Account, r.Bps, g)
		}
	}
	for _, r := range got.RewardReductions {
		if _, ok := expReduc[r.Account]; !ok {
			fmt.Fprintf(&b, " reduc[%s](exp=<absent> got=%d)", r.Account, r.Bps)
		}
	}

	if b.Len() == 0 {
		return "fields equal (CBOR ordering/encoding difference only)"
	}
	return "differing fields:" + b.String()
}

// pendulumSettlementTxID is the deterministic ledger-record id prefix used to
// pair the per-account credits with the pendulum:nodes bucket debit. Includes
// the closing epoch so two epochs' settlements never collide.
func pendulumSettlementTxID(epoch uint64) string {
	// Format chosen to match the prior tx ID convention while making epoch
	// the natural collision key. Plain string concat is fine — no nesting.
	return "pendulum:settlement:" + uintToDecString(epoch)
}

func uintToDecString(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

// stateEngineEpochInputsProvider adapts the state engine to the
// rewards.EpochInputsProvider interface so settlement composition can pull
// per-tick L2 evidence directly from on-chain reads.
//
// All inputs come from MongoDB-backed on-chain caches (vsc_blocks,
// tss_commitments, schedule). Two honest nodes with identical chain state
// produce byte-equal inputs and therefore byte-equal reductions.
type stateEngineEpochInputsProvider struct {
	se *StateEngine
}

func (p *stateEngineEpochInputsProvider) TickInputsForRange(tickHeight uint64) (rewards.TickInputs, bool) {
	if p == nil || p.se == nil {
		return rewards.TickInputs{}, false
	}
	in := p.se.buildTickInputs(tickHeight)
	if len(in.Committee) == 0 {
		return rewards.TickInputs{}, false
	}
	return in, true
}

// PendulumEpochInputsProvider returns the EpochInputsProvider the block
// producer uses when composing a SettlementRecord. Exposed so the
// block-producer package can re-derive reductions deterministically without
// importing internal state-engine types.
func (se *StateEngine) PendulumEpochInputsProvider() rewards.EpochInputsProvider {
	return &stateEngineEpochInputsProvider{se: se}
}

// pendulumNodesBucketBalance is a thin shim used by the block producer to read
// the bucket balance at the slot it's composing for, without exposing the
// LedgerSystem reference.
func (se *StateEngine) PendulumNodesBucketBalance(blockHeight uint64) int64 {
	if se == nil || se.LedgerSystem == nil {
		return 0
	}
	return se.LedgerSystem.PendulumBucketBalance(ledgerSystem.PendulumNodesHBDBucket, blockHeight)
}

// PendulumOracleTickInterval returns the per-tick interval used by the
// reward-reduction aggregator (oracle.DefaultTickIntervalBlocks). Re-exported
// for callers that don't already depend on the oracle package.
func (se *StateEngine) PendulumOracleTickInterval() uint64 {
	return uint64(pendulumoracle.DefaultTickIntervalBlocks)
}

// PendulumBalanceRecordReader returns the BalanceRecordReader the settlement
// composer uses to read HIVE_CONSENSUS bonds at the settlement slot. Reads
// directly from the balance DB to bypass GetBalance's op-type filter, which
// hides freshly-staked HIVE on some code paths (see ReadCommitteeBonds doc).
func (se *StateEngine) PendulumBalanceRecordReader() pendulumsettlement.BalanceRecordReader {
	if se == nil || se.balanceDb == nil {
		return nil
	}
	return se.balanceDb
}
