package ledger_db

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"vsc-node/modules/common"
	"vsc-node/modules/db"
	"vsc-node/modules/db/vsc"
	"vsc-node/modules/db/vsc/hive_blocks"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type ledger struct {
	*db.Collection
}

func New(d *vsc.VscDb) Ledger {
	return &ledger{db.NewCollection(d.DbInstance, "ledger")}
}

// review2 HIGH #27: the ledger collection had only the _id index, so every
// per-account/height lookup and every StoreLedger upsert was a full
// collection scan.
func (e *ledger) Init() error {
	if err := e.Collection.Init(); err != nil {
		return err
	}
	for _, m := range []mongo.IndexModel{
		{Keys: bson.D{{Key: "owner", Value: 1}, {Key: "block_height", Value: 1}}},
		{Keys: bson.D{{Key: "id", Value: 1}}},
		// GetLedgerRecordsByType (the per-epoch delegation and settlement scan).
		{Keys: bson.D{{Key: "t", Value: 1}, {Key: "block_height", Value: 1}}},
	} {
		if err := e.CreateIndexIfNotExist(m); err != nil {
			return err
		}
	}
	return nil
}

// StoreLedger is NOT ATOMIC ACROSS RECORDS, and cannot be made so here.
//
// It loops per record and returns on the first error, so a multi-record call
// can half-apply: the debit lands and the credit does not. True atomicity needs
// a Mongo transaction, which needs a replica set; the deployment runs a
// STANDALONE mongod (verified 2026-08-18: `rs.status()` reports "not running
// with --replSet"). Fixing this properly is therefore an infrastructure change
// across every operator, not a code change, and is tracked separately.
//
// What bounds the damage today:
//
//   - Every consensus-relevant caller now fail-stops rather than logging and
//     continuing (storeLedgerOrFail / blockingRetry). A transient failure is
//     retried instead of leaving a half-applied write behind.
//   - Every record carries a deterministic id and this is an upsert, so a retry
//     REWRITES the records that already landed and completes the ones that did
//     not. Partial + retry therefore converges on the complete set — see
//     TestStoreLedger_PartialWriteThenRetry_Converges.
//   - SafetySlashConsensusBond additionally verifies BOTH legs exist before
//     short-circuiting a replay, so a batch interrupted by a process death (the
//     one case a retry cannot cover, since the process is gone) is completed on
//     the next pass instead of being mistaken for done.
//
// The irreducible residual is a process death mid-batch on a path with no
// replay driver. Do not add new multi-record callers that lack one.
func (ledger *ledger) StoreLedger(ledgerRecords ...LedgerRecord) error {
	for _, ledgerRecord := range ledgerRecords {
		findUpdateOpts := options.FindOneAndUpdate().SetUpsert(true)
		res := ledger.FindOneAndUpdate(context.Background(), bson.M{
			"id": ledgerRecord.Id,
		}, bson.M{
			"$set": ledgerRecord,
		}, findUpdateOpts)
		// With SetUpsert(true) and the default ReturnDocument (Before), a
		// newly-inserted record reports ErrNoDocuments — that is the success
		// path, not a write failure. Any other error is a real DB failure that
		// callers must be able to see (previously this was swallowed entirely).
		if err := res.Err(); err != nil && err != mongo.ErrNoDocuments {
			return err
		}
	}
	return nil
}

// DeleteLegacyInterestRecords removes legacy (pre-account-keyed) interest rows
// at recordBlockHeight — those whose id has no '#' separator, i.e. the old
// hbd_interest_<h>_<index> scheme. Account-keyed rows (id contains '#') are left
// intact, so this is safe to call on every ClaimHBDInterest reprocess and is a
// no-op once a block holds only new-scheme rows. See ClaimHBDInterest.
func (ledger *ledger) DeleteLegacyInterestRecords(recordBlockHeight uint64, owners []string) error {
	// Scoped to `owners` on purpose: only accounts that receive a replacement
	// account-keyed row may have their legacy row dropped. Deleting a legacy
	// row for an account we do NOT rewrite would destroy that credit outright.
	if len(owners) == 0 {
		return nil
	}
	_, err := ledger.DeleteMany(context.Background(), bson.M{
		"t":            "interest",
		"block_height": recordBlockHeight,
		"owner":        bson.M{"$in": owners},
		"id":           bson.M{"$not": primitive.Regex{Pattern: "#"}},
	})
	return err
}

// Get ledger ops after height inclusive
func (ledger *ledger) GetLedgerAfterHeight(
	account string,
	blockHeight uint64,
	asset string,
	limit *int64,
) (*[]LedgerRecord, error) {
	opts := options.Find().SetSort(bson.M{"block_height": 1})
	if limit != nil {
		opts.SetLimit(*limit)
	}
	findResult, err := ledger.Find(context.Background(), bson.M{
		"owner": account,
		"block_height": bson.M{
			"$gte": blockHeight,
		},
	}, opts)
	if err != nil {
		return nil, err
	}

	results := make([]LedgerRecord, 0)
	for findResult.Next(context.Background()) {
		ledRes := LedgerRecord{}
		if decErr := findResult.Decode(&ledRes); decErr != nil {
			// M-10: a row that fails to decode was previously appended as a
			// zero-value record, silently polluting the result set (and
			// under-counting a hive_consensus sum by the lost row). Skip it.
			// Deterministic: the same stored document decodes identically on
			// every node, so all nodes skip the same row — no cross-node
			// divergence (and for a sum, a skipped row and a zero row are
			// equivalent anyway).
			continue
		}
		results = append(results, ledRes)
	}
	if err := findResult.Err(); err != nil {
		// M-10 (completeness): surface a mid-stream cursor error instead of
		// silently returning a truncated result set (a per-node
		// non-deterministic truncation would diverge any sum consumer). Return
		// the PARTIAL slice (not nil) so legacy `res, _ :=` deref callers don't
		// panic; error-aware callers fail-stop. See GetLedgerRange for the full
		// rationale.
		return &results, err
	}

	return &results, nil
	// return nil
}

// Get ledger ops after height inclusive
func (ledger *ledger) GetLedgerRange(
	account string,
	start uint64,
	end uint64,
	asset string,
	searchOps ...LedgerOptions,
) (*[]LedgerRecord, error) {
	opts := options.Find().SetSort(bson.M{"block_height": 1})

	query := bson.M{
		"owner": account,
		"block_height": bson.M{
			"$gte": start,
			"$lte": end,
		},
	}
	if asset != "" {
		query["tk"] = asset
	}

	for _, op := range searchOps {
		if len(op.OpType) > 0 {
			query["t"] = bson.M{
				"$in": op.OpType,
			}
		}
	}
	findResult, err := ledger.Find(context.Background(), query, opts)
	if err != nil {
		return nil, err
	}

	results := make([]LedgerRecord, 0)
	for findResult.Next(context.Background()) {
		ledRes := LedgerRecord{}
		if decErr := findResult.Decode(&ledRes); decErr != nil {
			// M-10: a row that fails to decode was previously appended as a
			// zero-value record, silently polluting the result set (and
			// under-counting a hive_consensus sum by the lost row). Skip it.
			// Deterministic: the same stored document decodes identically on
			// every node, so all nodes skip the same row — no cross-node
			// divergence (and for a sum, a skipped row and a zero row are
			// equivalent anyway).
			continue
		}
		results = append(results, ledRes)
	}
	if err := findResult.Err(); err != nil {
		// M-10 (completeness): a cursor error mid-stream (transient getMore /
		// network) makes Next() return false WITHOUT exhausting the result set,
		// silently truncating it. Unlike a per-row Decode error (deterministic
		// corrupt BSON), a cursor error is per-node and NON-deterministic — a
		// truncated read on one node would diverge its hive_consensus sum and
		// thus the election committee/CID. Surface it so error-aware callers
		// (GetConsensusBalanceAt → the bond gate) fail-stop on a partial read.
		// Return the PARTIAL slice (not nil) alongside the error: the legacy
		// GetBalance callers do `res, _ := GetLedgerRange(...)` then deref
		// `*res` with no nil-check, so a nil return would panic them — they keep
		// their pre-existing silent-partial behaviour, while the error-aware
		// gate path fail-stops on the error.
		return &results, err
	}

	return &results, nil
}

// GetLedgerRecordsByType returns every ledger record (all accounts) of the given
// types up to toBlock, sorted by (block_height, id) for a deterministic order.
func (ledger *ledger) GetLedgerRecordsByType(types []string, toBlock uint64) ([]LedgerRecord, error) {
	opts := options.Find().SetSort(bson.D{{Key: "block_height", Value: 1}, {Key: "id", Value: 1}})
	query := bson.M{
		"t":            bson.M{"$in": types},
		"block_height": bson.M{"$lte": toBlock},
	}
	findResult, err := ledger.Find(context.Background(), query, opts)
	if err != nil {
		return nil, err
	}
	defer findResult.Close(context.Background())
	// A decode or cursor error is returned, not swallowed: the settlement and
	// delegation readers fail-stop on an error, and a partial set read as
	// complete would give this node a different settlement than its peers.
	results := make([]LedgerRecord, 0)
	for findResult.Next(context.Background()) {
		ledRes := LedgerRecord{}
		if err := findResult.Decode(&ledRes); err != nil {
			return nil, err
		}
		results = append(results, ledRes)
	}
	if err := findResult.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

// GetLedgersByTxId returns every ledger record produced by the given
// transaction. Record ids are MakeTxId(txId, opIdx) with optional type
// suffixes (#in/#out/#edge/...), so a prefix match on the tx id recovers the
// full event set. Anchored regex → served by the (id) index.
func (ledger *ledger) GetLedgersByTxId(txId string) ([]LedgerRecord, error) {
	opts := options.Find().SetSort(bson.M{"block_height": 1})
	findResult, err := ledger.Find(context.Background(), bson.M{
		"id": bson.M{
			"$regex": "^" + regexp.QuoteMeta(txId),
		},
	}, opts)
	if err != nil {
		return nil, err
	}

	results := make([]LedgerRecord, 0)
	for findResult.Next(context.Background()) {
		ledRes := LedgerRecord{}
		if decErr := findResult.Decode(&ledRes); decErr != nil {
			continue
		}
		results = append(results, ledRes)
	}
	return results, findResult.Err()
}

func (ledger *ledger) GetLedgersTsRange(
	account *string,
	txId *string,
	txTypes []string,
	asset *Asset,
	fromBlock *uint64,
	toBlock *uint64,
	offset int,
	limit int,
) ([]LedgerRecord, error) {
	filters := bson.D{}
	if account != nil {
		filters = append(filters, bson.E{Key: "$or", Value: bson.A{
			bson.D{{Key: "from", Value: *account}},
			bson.D{{Key: "owner", Value: *account}},
		}})
	}
	if txId != nil {
		filters = append(filters, bson.E{Key: "id", Value: bson.D{{Key: "$regex", Value: "^" + regexp.QuoteMeta(*txId)}}})
	}
	if fromBlock != nil {
		filters = append(filters, bson.E{Key: "block_height", Value: bson.D{{Key: "$gte", Value: *fromBlock}}})
	}
	if toBlock != nil {
		filters = append(filters, bson.E{Key: "block_height", Value: bson.D{{Key: "$lte", Value: *toBlock}}})
	}
	if len(txTypes) > 0 {
		filters = append(filters, bson.E{Key: "t", Value: bson.D{{Key: "$in", Value: txTypes}}})
	}
	if asset != nil {
		filters = append(filters, bson.E{Key: "tk", Value: string(*asset)})
	}
	pipe := hive_blocks.GetAggTimestampPipeline(filters, "block_height", "timestamp", offset, limit)
	cursor, err := ledger.Aggregate(context.TODO(), pipe)
	if err != nil {
		return []LedgerRecord{}, err
	}
	defer cursor.Close(context.TODO())
	var results []LedgerRecord
	for cursor.Next(context.TODO()) {
		var elem LedgerRecord
		if err := cursor.Decode(&elem); err != nil {
			return []LedgerRecord{}, err
		}
		results = append(results, elem)
	}
	return results, nil
}

func (ledger *ledger) GetRawLedgerRange(
	account *string,
	txId *string,
	txTypes []string,
	asset *Asset,
	fromBlock *uint64,
	toBlock *uint64,
	offset int,
	limit int,
) ([]LedgerRecord, error) {
	filters := bson.D{}
	if account != nil {
		filters = append(filters, bson.E{Key: "$or", Value: bson.A{
			bson.D{{Key: "from", Value: *account}},
			bson.D{{Key: "owner", Value: *account}},
		}})
	}
	if txId != nil {
		filters = append(filters, bson.E{Key: "id", Value: bson.D{{Key: "$regex", Value: "^" + regexp.QuoteMeta(*txId)}}})
	}
	if fromBlock != nil {
		filters = append(filters, bson.E{Key: "block_height", Value: bson.D{{Key: "$gte", Value: *fromBlock}}})
	}
	if toBlock != nil {
		filters = append(filters, bson.E{Key: "block_height", Value: bson.D{{Key: "$lte", Value: *toBlock}}})
	}
	if len(txTypes) > 0 {
		filters = append(filters, bson.E{Key: "t", Value: bson.D{{Key: "$in", Value: txTypes}}})
	}
	if asset != nil {
		filters = append(filters, bson.E{Key: "tk", Value: string(*asset)})
	}

	cursor, err := ledger.Aggregate(context.TODO(), mongo.Pipeline{
		{{Key: "$match", Value: filters}},
		{{Key: "$skip", Value: offset}},
		{{Key: "$limit", Value: limit}},
	})
	if err != nil {
		return []LedgerRecord{}, err
	}
	defer cursor.Close(context.TODO())
	var results []LedgerRecord
	for cursor.Next(context.TODO()) {
		var elem LedgerRecord
		if err := cursor.Decode(&elem); err != nil {
			return []LedgerRecord{}, err
		}
		results = append(results, elem)
	}
	return results, nil
}

func (ledger *ledger) GetDistinctAccountsRange(startHeight, endHeight uint64) ([]string, error) {
	arr, err := ledger.Distinct(context.Background(), "owner", bson.M{
		"block_height": bson.M{
			//Example: 21
			"$gte": startHeight,
			//Example: 30
			"$lte": endHeight,
			//Captures range of 21 - 30 (inclusive)
		},
	})

	if err != nil {
		return nil, err
	}

	accounts := make([]string, 0)
	for _, v := range arr {
		accounts = append(accounts, v.(string))
	}

	return accounts, nil
}

type balances struct {
	*db.Collection
}

// review2 HIGH #27: ledger_balances is read by {account, latest block_height}
// on every balance lookup — index it.
func (e *balances) Init() error {
	if err := e.Collection.Init(); err != nil {
		return err
	}
	return e.CreateIndexIfNotExist(mongo.IndexModel{
		Keys: bson.D{{Key: "account", Value: 1}, {Key: "block_height", Value: -1}},
	})
}

func NewBalances(d *vsc.VscDb) Balances {
	return &balances{db.NewCollection(d.DbInstance, "ledger_balances")}
}

// Gets the balance record for a given account and asset
// Note: this does not return updated ledger records
func (balances *balances) GetBalanceRecord(account string, blockHeight uint64) (*BalanceRecord, error) {
	options := options.FindOne().SetSort(bson.D{{"block_height", -1}})
	singleResult := balances.FindOne(context.Background(), bson.M{
		"account": account,
		"block_height": bson.M{
			"$lte": blockHeight,
		},
	}, options)

	if singleResult.Err() != nil {
		if singleResult.Err().Error() == "mongo: no documents in result" {
			return nil, nil
		}
		return nil, singleResult.Err()
	}
	balRecord := BalanceRecord{}
	if decErr := singleResult.Decode(&balRecord); decErr != nil {
		// M-10: surface a corrupt/undecodable balance row instead of returning
		// a zero-value record (which silently reads as a 0 balance — a wrong
		// bond in the inclusion gate). (nil, err) matches the existing
		// no-document nil contract every caller already handles; the
		// error-aware consumer (GetConsensusBalanceAt / the bond gate)
		// fail-stops. Deterministic: the same stored document decodes
		// identically on all nodes.
		return nil, fmt.Errorf("balance record decode failed for %s at %d: %w", account, blockHeight, decErr)
	}

	return &balRecord, nil
}

// FIX ME!!
func (balances *balances) UpdateBalanceRecord(record BalanceRecord) error {
	findUpdateOpts := options.FindOneAndUpdate().SetUpsert(true)
	res := balances.FindOneAndUpdate(context.Background(), bson.M{
		"account":      record.Account,
		"block_height": record.BlockHeight,
	}, bson.M{
		"$set": record,
	}, findUpdateOpts)
	// This returned nil unconditionally, which made the blockingBalanceWrite
	// fail-stop in UpdateBalances inert against the real DB — it could never
	// observe a failure. Same treatment as StoreLedger and rcDb.SetRecord: with
	// SetUpsert and the default ReturnDocument (Before), a fresh insert reports
	// ErrNoDocuments, which is the success path; anything else is a real write
	// failure, and this snapshot carries HBD_AVG / HBD_MODIFY_HEIGHT /
	// HBD_CLAIM_HEIGHT, which are never rebuilt from the ledger.
	if err := res.Err(); err != nil && err != mongo.ErrNoDocuments {
		return err
	}
	return nil
}

// UpdateBalanceRecords persists a batch of balance snapshots in a single round
// trip (upserts keyed on (account, block_height)). Used by the per-slot balance
// fold so N accounts cost one write instead of N.
func (balances *balances) UpdateBalanceRecords(records []BalanceRecord) error {
	if len(records) == 0 {
		return nil
	}
	models := make([]mongo.WriteModel, len(records))
	for i, record := range records {
		models[i] = mongo.NewUpdateOneModel().
			SetFilter(bson.M{
				"account":      record.Account,
				"block_height": record.BlockHeight,
			}).
			SetUpdate(bson.M{"$set": record}).
			SetUpsert(true)
	}
	_, err := balances.BulkWrite(context.Background(), models)
	return err
}

func (balances *balances) GetAll(blockHeight uint64) ([]BalanceRecord, error) {
	distinctAccountZ, err := balances.Distinct(context.Background(), "account", bson.M{})
	if err != nil {
		return nil, err
	}
	distinctAccount := common.ArrayToStringArray(distinctAccountZ)

	records := make([]BalanceRecord, 0)
	for _, act := range distinctAccount {
		br, err := balances.GetBalanceRecord(act, blockHeight)
		if err != nil {
			return nil, err
		}
		if br != nil {
			records = append(records, *br)
		}
	}

	return records, nil
}

type actionsDb struct {
	*db.Collection
}

func NewActionsDb(d *vsc.VscDb) BridgeActions {
	return &actionsDb{db.NewCollection(d.DbInstance, "ledger_actions")}
}

// review2 HIGH #27: ledger_actions is scanned every gateway tick by
// {status, block_height} (GetPendingActions) and by {id} (Get/ExecuteComplete)
// with only the _id index.
func (e *actionsDb) Init() error {
	if err := e.Collection.Init(); err != nil {
		return err
	}
	for _, m := range []mongo.IndexModel{
		{Keys: bson.D{{Key: "status", Value: 1}, {Key: "block_height", Value: 1}}},
		{Keys: bson.D{{Key: "id", Value: 1}}},
	} {
		if err := e.CreateIndexIfNotExist(m); err != nil {
			return err
		}
	}
	return nil
}

// StoreAction upserts a pending action and RETURNS the write error
// (STOREACTION-NOFAILSTOP-1: it used to be dropped, so one failed write left
// this node without a withdrawal / stake its peers hold, detector-blind).
// With upsert and ReturnDocument(Before) a fresh insert reports
// ErrNoDocuments: the success path.
func (actionsDb *actionsDb) StoreAction(withdraw ActionRecord) error {
	findUpdateOpts := options.FindOneAndUpdate().SetUpsert(true)
	res := actionsDb.FindOneAndUpdate(context.Background(), bson.M{
		"id": withdraw.Id,
	}, bson.M{
		"$set": withdraw,
	}, findUpdateOpts)
	if err := res.Err(); err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return err
	}
	return nil
}

// ExecuteComplete marks the given actions settled, and RETURNS AN ERROR because
// losing this one write is the gateway's double-pay bug.
//
// GetPendingActions selects purely on status == "pending". There is no
// per-withdrawal in-flight lock -- that marker was added in c9a86798 and
// reverted in cc6b7d33 because cosigners marked actions "processing" in their
// own DB and stranded the withdrawal forever when the leader's broadcast
// failed. So this status flip is the ONLY thing that stops an action whose L1
// payout has already mined from being selected and PAID AGAIN on the next
// action tick (~60 s), and again every tick after that, for as long as the
// write keeps failing. The 2026-05 mainnet incident (34 duplicate action
// groups / 68 extra payouts, action 24f87dab paid 9x) is this shape reached by
// a different route.
//
// The previous signature returned nothing and discarded both the UpdateMany
// result and its error, so a transient Mongo fault at the ingest block armed
// exactly that loop silently and permanently on the affected node.
//
// Callers MUST fail-stop on the error (blockingRetry), never log-and-continue.
// Fail-stop is also the circuit breaker, with no new state and no marker:
// hive/block-consumer.ProcessBlock runs the sync block ticks and the state
// engine on ONE goroutine, so a node blocked on this write processes no further
// blocks and therefore fires no further gateway action ticks -- it stops
// signing payouts until its DB recovers. A node that cannot record settlement
// must not keep paying.
//
// A short MatchedCount is deliberately NOT an error here: ids absent from the
// collection can never be completed by retrying, so returning an error would
// wedge the node forever. That residue is what the paid-action reconciler in
// modules/state-processing/action_reconciler.go reports.
func (actionsDb *actionsDb) ExecuteComplete(actionId *string, ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	updated := bson.M{
		"status": "complete",
	}
	if actionId != nil {
		updated["action_id"] = *actionId
	}
	res, err := actionsDb.UpdateMany(context.Background(), bson.M{
		"id": bson.M{
			"$in": ids,
		},
	}, bson.M{
		"$set": updated,
	})
	if err != nil {
		return fmt.Errorf("ExecuteComplete(%d action(s)): %w", len(ids), err)
	}
	if res == nil {
		return fmt.Errorf("ExecuteComplete(%d action(s)): nil update result", len(ids))
	}
	return nil
}

// ExecuteRefunded sets status "refunded" on the given actions (a withdrawal the
// gateway refunded to its sender instead of paying, WithdrawRefundActive). A
// refunded action is not pending, so GetPendingActions never selects it again.
func (actionsDb *actionsDb) ExecuteRefunded(actionId *string, ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	updated := bson.M{"status": "refunded"}
	if actionId != nil {
		updated["action_id"] = *actionId
	}
	res, err := actionsDb.UpdateMany(context.Background(), bson.M{"id": bson.M{"$in": ids}}, bson.M{"$set": updated})
	if err != nil {
		return fmt.Errorf("ExecuteRefunded(%d action(s)): %w", len(ids), err)
	}
	if res == nil {
		return fmt.Errorf("ExecuteRefunded(%d action(s)): nil update result", len(ids))
	}
	return nil
}

// RevertProcessingToPending re-queues any actions left in the legacy
// "processing" state so they are re-selected on the next gateway action tick
// and paid. The "processing" intermediate state was removed (it caused the
// cosigner split-brain: a cosigner that marked a batch "processing" in its own
// DB was stranded forever if the leader's broadcast then failed). This is a
// one-time, idempotent rollout heal for actions stranded by the old code.
//
// Safety: a payout that actually landed on L1 flips its action to "complete"
// (ExecuteComplete — an unconditional $set driven by the same atomic
// vsc.actions header that carries the transfer). So any action still
// "processing" never settled on L1, and re-queueing it cannot double-pay. After
// rollout nothing writes "processing", so this is a permanent no-op. Returns the
// reverted records for audit logging.
func (actionsDb *actionsDb) RevertProcessingToPending() ([]ActionRecord, error) {
	ctx := context.Background()
	cursor, err := actionsDb.Find(ctx, bson.M{"status": "processing"})
	if err != nil {
		return nil, err
	}
	reverted := make([]ActionRecord, 0)
	for cursor.Next(ctx) {
		var a ActionRecord
		if err := cursor.Decode(&a); err != nil {
			cursor.Close(ctx)
			return nil, err
		}
		reverted = append(reverted, a)
	}
	cursor.Close(ctx)
	if len(reverted) == 0 {
		return reverted, nil
	}
	actionsDb.UpdateMany(ctx, bson.M{
		"status": "processing",
	}, bson.M{
		"$set": bson.M{"status": "pending"},
	})
	return reverted, nil
}

func (actionsDb *actionsDb) Get(id string) (*ActionRecord, error) {
	findResult := actionsDb.FindOne(context.Background(), bson.M{
		"id": id,
	})

	if findResult.Err() != nil {
		return nil, findResult.Err()
	}

	ac := ActionRecord{}

	findResult.Decode(&ac)

	return &ac, nil
}

// SetStatus transitions a single action to the given status.
// review2 HIGH #30: this was an empty body — any caller relying on it (it is
// part of the BridgeActions interface) would silently no-op, leaving the
// action in its prior state. Implemented to mirror ExecuteComplete.
func (actionsDb *actionsDb) SetStatus(id string, status string) {
	if id == "" || status == "" {
		return
	}
	actionsDb.UpdateMany(context.Background(), bson.M{
		"id": id,
	}, bson.M{
		"$set": bson.M{
			"status": status,
		},
	})
}

// MaxGatewayActionBatch bounds how many pending bridge actions a single gateway
// tick loads and processes. review7 C11-a/b: without a bound, an attacker who
// queues many tiny withdraw/stake/unstake actions makes the gateway load an
// unbounded result set into RAM and build an oversized L1 multisig tx (which
// can exceed Hive's tx-size limit and stall the gateway). The query is sorted
// (block_height, id) deterministically, so the remainder is processed on
// subsequent ticks in a stable order across all nodes.
const MaxGatewayActionBatch = 100

// GatewayDustBelow is the amount (3 decimals: 1.000 HBD or 1.000 HIVE) under
// which a Hive withdrawal is dust for the gateway's batch order from 0.20.0
// (GATEWAY-DUST-STARVE-1, GetPendingActionsDustLast).
const GatewayDustBelow = int64(1_000)

// GetPendingActionsDustLast returns the gateway's next batch with dust last
// (GATEWAY-DUST-STARVE-1): every pending action that is not a Hive withdrawal
// below dustBelow, oldest first, then the dust, oldest first, up to
// MaxGatewayActionBatch in all. Two sorted, limited queries; deterministic.
func (actionsDb *actionsDb) GetPendingActionsDustLast(bh uint64, dustBelow int64, t ...string) ([]ActionRecord, error) {
	base := func() bson.M {
		q := bson.M{"status": "pending", "block_height": bson.M{"$lte": bh}}
		if len(t) > 0 {
			q["type"] = bson.M{"$in": t}
		}
		return q
	}
	dust := bson.M{"type": "withdraw", "asset": bson.M{"$in": []string{"hive", "hbd"}}, "amount": bson.M{"$lt": dustBelow}}
	find := func(q bson.M, limit int) ([]ActionRecord, error) {
		opts := options.Find().SetSort(bson.D{{Key: "block_height", Value: 1}, {Key: "id", Value: 1}}).SetLimit(int64(limit))
		cursor, err := actionsDb.Find(context.Background(), q, opts)
		if err != nil {
			return nil, err
		}
		defer cursor.Close(context.Background())
		out := make([]ActionRecord, 0)
		for cursor.Next(context.Background()) {
			var a ActionRecord
			if err := cursor.Decode(&a); err != nil {
				return nil, err
			}
			out = append(out, a)
		}
		return out, cursor.Err()
	}
	first := base()
	first["$nor"] = []bson.M{dust}
	out, err := find(first, MaxGatewayActionBatch)
	if err != nil || len(out) >= MaxGatewayActionBatch {
		return out, err
	}
	rest := base()
	rest["$and"] = []bson.M{dust}
	more, err := find(rest, MaxGatewayActionBatch-len(out))
	if err != nil {
		return nil, err
	}
	return append(out, more...), nil
}

func (actionsDb *actionsDb) GetPendingActions(bh uint64, t ...string) ([]ActionRecord, error) {
	options := options.Find().SetSort(bson.D{
		{
			Key:   "block_height",
			Value: 1,
		},
		{
			Key:   "id",
			Value: 1,
		},
	}).SetLimit(int64(MaxGatewayActionBatch))
	query := bson.M{
		"status": "pending",
		"block_height": bson.M{
			"$lte": bh,
		},
	}
	if len(t) > 0 {
		query["type"] = bson.M{
			"$in": t,
		}
	}
	cursor, err := actionsDb.Find(context.Background(), query, options)

	if err != nil {
		return nil, err
	}

	results := make([]ActionRecord, 0)
	for cursor.Next(context.Background()) {
		action := ActionRecord{}
		cursor.Decode(&action)
		results = append(results, action)
	}

	return results, nil
}

// Gets list of actions equal or less than the supplied epoch
func (actions *actionsDb) GetPendingActionsByEpoch(epoch uint64, t ...string) ([]ActionRecord, error) {
	options := options.Find().SetSort(bson.D{
		{
			Key:   "block_height",
			Value: 1,
		},
		{
			Key:   "id",
			Value: 1,
		},
	})
	query := bson.M{
		"data.epoch": bson.M{
			"$lte":    epoch,
			"$exists": true,
		},
		"status": "pending",
	}
	if len(t) > 0 {
		query["type"] = bson.M{
			"$in": t,
		}
	}
	// Return the Find error rather than discarding it: on a Mongo failure
	// Find yields a nil cursor and the old `cursor.Next()` loop panicked. The
	// sole caller (consensus_unstake release) fail-stops on this error, so a
	// transient failure halts the slot instead of crashing or silently
	// releasing a divergent set.
	cursor, err := actions.Find(context.Background(), query, options)
	if err != nil {
		return nil, err
	}

	actionRecords := make([]ActionRecord, 0)

	for cursor.Next(context.Background()) {
		record := ActionRecord{}
		cursor.Decode(&record)

		actionRecords = append(actionRecords, record)
	}

	return actionRecords, nil
}

func (actions *actionsDb) GetActionsRange(
	txId *string,
	actionId *string,
	account *string,
	byTypes []string,
	asset *Asset,
	status *string,
	fromBlock *uint64,
	toBlock *uint64,
	offset int,
	limit int,
) ([]ActionRecord, error) {
	filters := bson.D{}
	if txId != nil {
		filters = append(filters, bson.E{Key: "id", Value: *txId})
	}
	if actionId != nil {
		filters = append(filters, bson.E{Key: "action_id", Value: *actionId})
	}
	if account != nil {
		filters = append(filters, bson.E{Key: "to", Value: *account})
	}
	if len(byTypes) > 0 {
		filters = append(filters, bson.E{Key: "type", Value: bson.D{{Key: "$in", Value: byTypes}}})
	}
	if asset != nil {
		filters = append(filters, bson.E{Key: "asset", Value: string(*asset)})
	}
	if status != nil {
		filters = append(filters, bson.E{Key: "status", Value: strings.ToLower(*status)})
	}
	if fromBlock != nil {
		filters = append(filters, bson.E{Key: "block_height", Value: bson.D{{Key: "$gte", Value: *fromBlock}}})
	}
	if toBlock != nil {
		filters = append(filters, bson.E{Key: "block_height", Value: bson.D{{Key: "$lte", Value: *toBlock}}})
	}
	pipe := hive_blocks.GetAggTimestampPipeline(filters, "block_height", "timestamp", offset, limit)
	cursor, err := actions.Aggregate(context.TODO(), pipe)
	if err != nil {
		return []ActionRecord{}, err
	}
	defer cursor.Close(context.TODO())
	var results []ActionRecord
	for cursor.Next(context.TODO()) {
		var elem ActionRecord
		if err := cursor.Decode(&elem); err != nil {
			return []ActionRecord{}, err
		}
		results = append(results, elem)
	}
	return results, nil
}

func (actions *actionsDb) GetAccountPendingConsensusUnstake(account string) (int64, error) {
	cursor, err := actions.Aggregate(context.TODO(), mongo.Pipeline{
		{{Key: "$match", Value: bson.D{
			{Key: "to", Value: account},
			{Key: "status", Value: "pending"},
			{Key: "type", Value: "consensus_unstake"},
		}}},
		{{Key: "$group", Value: bson.D{
			{Key: "_id", Value: nil},
			{Key: "totalAmount", Value: bson.M{"$sum": "$amount"}},
		}}},
	})
	if err != nil {
		return -1, err
	}
	defer cursor.Close(context.TODO())

	var result struct {
		TotalAmount int64 `bson:"totalAmount"`
	}
	if cursor.Next(context.TODO()) {
		if err := cursor.Decode(&result); err != nil {
			return -1, err
		}
		return result.TotalAmount, nil
	}
	return 0, nil
}

func (actions *actionsDb) GetActionsByTxId(txId string) ([]ActionRecord, error) {
	cursor, err := actions.Find(context.Background(), bson.M{
		"id": bson.M{
			"$regex": "^" + regexp.QuoteMeta(txId),
		},
	})
	if err != nil {
		return nil, err
	}

	actionRecords := make([]ActionRecord, 0)

	for cursor.Next(context.Background()) {
		record := ActionRecord{}
		cursor.Decode(&record)

		actionRecords = append(actionRecords, record)
	}

	return actionRecords, nil
}

type interestClaims struct {
	*db.Collection
}

func (ic *interestClaims) GetLastClaim(blockHeight uint64) *ClaimRecord {
	options := options.FindOne().SetSort(bson.D{{"block_height", -1}})
	findResult := ic.FindOne(context.Background(), bson.M{
		"block_height": bson.M{
			"$lt": blockHeight,
		},
	}, options)
	if findResult.Err() != nil {
		return nil
	}
	claimRecord := ClaimRecord{}
	findResult.Decode(&claimRecord)
	return &claimRecord
}

func (ic *interestClaims) GetLastClaimStrict(blockHeight uint64) (*ClaimRecord, error) {
	options := options.FindOne().SetSort(bson.D{{"block_height", -1}})
	findResult := ic.FindOne(context.Background(), bson.M{
		"block_height": bson.M{
			"$lt": blockHeight,
		},
	}, options)
	if err := findResult.Err(); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, nil
		}
		return nil, err
	}
	claimRecord := ClaimRecord{}
	if err := findResult.Decode(&claimRecord); err != nil {
		return nil, fmt.Errorf("%w: claim record: %v", db.ErrDecode, err)
	}
	return &claimRecord, nil
}

func (ic *interestClaims) SaveClaim(claim ClaimRecord) {

	options := options.FindOneAndUpdate().SetUpsert(true)
	ic.FindOneAndUpdate(context.Background(), bson.M{
		"block_height": claim.BlockHeight,
	}, bson.M{
		"$set": claim,
	}, options)
}

func (ic *interestClaims) FindClaims(fromBlock *uint64, toBlock *uint64, offset int, limit int) ([]ClaimRecord, error) {
	filters := bson.D{}
	if fromBlock != nil {
		filters = append(filters, bson.E{Key: "block_height", Value: bson.D{{Key: "$gte", Value: *fromBlock}}})
	}
	if toBlock != nil {
		filters = append(filters, bson.E{Key: "block_height", Value: bson.D{{Key: "$lte", Value: *toBlock}}})
	}
	pipe := hive_blocks.GetAggTimestampPipeline(filters, "block_height", "timestamp", offset, limit)
	cursor, err := ic.Aggregate(context.TODO(), pipe)
	if err != nil {
		return []ClaimRecord{}, err
	}
	defer cursor.Close(context.TODO())
	var results []ClaimRecord
	for cursor.Next(context.TODO()) {
		var elem ClaimRecord
		if err := cursor.Decode(&elem); err != nil {
			return []ClaimRecord{}, err
		}
		results = append(results, elem)
	}
	return results, nil
}

func NewInterestClaimDb(d *vsc.VscDb) InterestClaims {
	return &interestClaims{db.NewCollection(d.DbInstance, "ledger_claims")}
}

// Init creates the block_height index backing GetLastClaim
// ({block_height $lt} sorted desc) — previously unindexed, so every claim
// lookup (once per account per slot in UpdateBalances) was a full
// collection scan.
func (ic *interestClaims) Init() error {
	if err := ic.Collection.Init(); err != nil {
		return err
	}
	return ic.CreateIndexIfNotExist(mongo.IndexModel{
		Keys: bson.D{{Key: "block_height", Value: 1}},
	})
}
