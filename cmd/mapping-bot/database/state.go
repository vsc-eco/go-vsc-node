package database

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
	contractinterface "vsc-node/cmd/mapping-bot/contract-interface"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/txscript"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// === StateStore Methods ===

// SetBlockHeight sets the last processed block height
func (s *StateStore) SetBlockHeight(ctx context.Context, height uint64) error {
	doc := BlockHeight{
		ID:     "current",
		Height: height,
	}

	opts := options.Replace().SetUpsert(true)
	_, err := s.heightCollection.ReplaceOne(ctx, bson.M{"_id": "current"}, doc, opts)
	if err != nil {
		return fmt.Errorf("failed to set block height: %w", err)
	}
	return nil
}

// GetBlockHeight retrieves the last processed block height
// Returns 0 if no height has been set yet
func (s *StateStore) GetBlockHeight(ctx context.Context) (uint64, error) {
	var result BlockHeight
	err := s.heightCollection.FindOne(ctx, bson.M{"_id": "current"}).Decode(&result)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return 0, nil
		}
		return 0, fmt.Errorf("failed to get block height: %w", err)
	}
	return result.Height, nil
}

// IncrementBlockHeight atomically increments the block height by 1
// Returns the new height after increment
// If no height exists, initializes to 1
func (s *StateStore) IncrementBlockHeight(ctx context.Context) (uint64, error) {
	filter := bson.M{"_id": "current"}
	update := bson.M{
		"$inc": bson.M{"height": 1},
	}

	opts := options.FindOneAndUpdate().
		SetUpsert(true).
		SetReturnDocument(options.After)

	var result BlockHeight
	err := s.heightCollection.FindOneAndUpdate(ctx, filter, update, opts).Decode(&result)
	if err != nil {
		return 0, fmt.Errorf("failed to increment block height: %w", err)
	}

	return result.Height, nil
}

// AdvanceBlockHeightIfCurrent atomically advances height from current to next.
// Returns true if the advance was applied, false if current did not match.
func (s *StateStore) AdvanceBlockHeightIfCurrent(ctx context.Context, current, next uint64) (bool, error) {
	result, err := s.heightCollection.UpdateOne(
		ctx,
		bson.M{"_id": "current", "height": current},
		bson.M{"$set": bson.M{"height": next}},
	)
	if err != nil {
		return false, fmt.Errorf("failed to advance block height from %d to %d: %w", current, next, err)
	}
	return result.MatchedCount > 0, nil
}

// TryAcquireBlockLease attempts to lease processing rights for a specific height.
// Returns true if the lease was acquired by owner.
func (s *StateStore) TryAcquireBlockLease(
	ctx context.Context,
	height uint64,
	owner string,
	ttl time.Duration,
) (bool, error) {
	now := time.Now().UTC()
	until := now.Add(ttl)
	filter := bson.M{
		"_id":    "current",
		"height": height,
		"$or": bson.A{
			bson.M{"lockUntil": bson.M{"$exists": false}},
			bson.M{"lockUntil": bson.M{"$lt": now}},
			bson.M{"lockOwner": owner},
		},
	}
	update := bson.M{
		"$set": bson.M{
			"lockOwner": owner,
			"lockUntil": until,
		},
	}
	result, err := s.heightCollection.UpdateOne(ctx, filter, update)
	if err != nil {
		return false, fmt.Errorf("failed to acquire block lease [height:%d owner:%s]: %w", height, owner, err)
	}
	return result.MatchedCount > 0, nil
}

// ReleaseBlockLease releases a previously acquired block lease.
//
// The lease is released by OWNER, not by height: a cycle that processed its
// block advances "current" to the next height before it releases, so a release
// keyed on the old height matched nothing and the lease stayed held until it
// expired. A restarted bot (a new owner id) then sat idle for up to 2 x
// BlockInterval, 20 minutes on BTC (BOT-LEASE-1, testnet 2026-10-06). There is
// one "current" document, so the owner alone identifies the lease.
func (s *StateStore) ReleaseBlockLease(ctx context.Context, height uint64, owner string) error {
	_, err := s.heightCollection.UpdateOne(
		ctx,
		bson.M{"_id": "current", "lockOwner": owner},
		bson.M{"$unset": bson.M{"lockOwner": "", "lockUntil": ""}},
	)
	if err != nil {
		return fmt.Errorf("failed to release block lease [height:%d owner:%s]: %w", height, owner, err)
	}
	return nil
}

// === Transaction Methods ===

// AddPendingTransaction adds a new unsigned transaction
func (s *StateStore) AddPendingTransaction(
	ctx context.Context,
	txID string,
	rawTx []byte,
	unsignedHashes []contractinterface.UnsignedSigHash,
) error {
	signatures := make([]SignatureSlot, len(unsignedHashes))
	for i, uh := range unsignedHashes {
		signatures[i] = SignatureSlot{
			Index:         uint64(uh.Index),
			SigHash:       uh.SigHash,
			WitnessScript: uh.WitnessScript,
			Signature:     nil,
		}
	}

	doc := Transaction{
		TxID:              txID,
		State:             TxStatePending,
		RawTx:             rawTx,
		TotalSignatures:   uint64(len(unsignedHashes)),
		CurrentSignatures: 0,
		CreatedAt:         time.Now().UTC(),
		Signatures:        signatures,
	}

	_, err := s.txCollection.InsertOne(ctx, doc)
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return ErrTxExists
		}
		return fmt.Errorf("failed to insert pending transaction [txID:%s]: %w", txID, err)
	}
	return nil
}

// GetPendingTransaction retrieves a pending transaction by ID
func (s *StateStore) GetPendingTransaction(ctx context.Context, txID string) (*Transaction, error) {
	if len(txID) != 64 {
		return nil, fmt.Errorf("invalid txID length %d: %w", len(txID), ErrTxNotFound)
	}
	// sort of silly but this breaks the Code QL taint chain that flags this as a user-provided input despite
	// length and hex validation
	decoded, err := hex.DecodeString(txID)
	if err != nil {
		return nil, fmt.Errorf("invalid txID hex: %w", ErrTxNotFound)
	}
	safeTxID := hex.EncodeToString(decoded)

	var tx Transaction
	err = s.txCollection.FindOne(ctx, bson.M{"_id": safeTxID, "state": TxStatePending}).Decode(&tx)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, fmt.Errorf("transaction %s not found: %w", txID, ErrTxNotFound)
		}
		return nil, fmt.Errorf("failed to get transaction %s: %w", txID, err)
	}
	return &tx, nil
}

// GetAllPendingTransactions retrieves all pending transactions
func (s *StateStore) GetAllPendingTransactions(ctx context.Context) ([]Transaction, error) {
	cursor, err := s.txCollection.Find(ctx, bson.M{"state": TxStatePending})
	if err != nil {
		return nil, fmt.Errorf("failed to get all pending transactions: %w", err)
	}
	defer cursor.Close(ctx)

	var txs []Transaction
	if err := cursor.All(ctx, &txs); err != nil {
		return nil, fmt.Errorf("failed to decode pending transactions: %w", err)
	}
	return txs, nil
}

// GetFullySignedPendingTransactions returns pending transactions where all signatures have been collected.
// This catches transactions that were fully signed but never transitioned out of "pending" state
// (e.g., due to a crash or race condition after the last signature was applied).
func (s *StateStore) GetFullySignedPendingTransactions(ctx context.Context) ([]*Transaction, error) {
	filter := bson.M{
		"state":           TxStatePending,
		"totalSignatures": bson.M{"$gt": 0},
		"$expr":           bson.M{"$gte": bson.A{"$currentSignatures", "$totalSignatures"}},
	}

	cursor, err := s.txCollection.Find(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("failed to get fully signed pending transactions: %w", err)
	}
	defer cursor.Close(ctx)

	var txs []*Transaction
	if err := cursor.All(ctx, &txs); err != nil {
		return nil, fmt.Errorf("failed to decode fully signed pending transactions: %w", err)
	}
	return txs, nil
}

// GetAllPendingSigHashes returns all signature hashes that are still unsigned
func (s *StateStore) GetAllPendingSigHashes(ctx context.Context) ([]string, error) {
	pipeline := mongo.Pipeline{
		{{Key: "$match", Value: bson.M{"state": TxStatePending}}},
		{{Key: "$unwind", Value: "$signatures"}},
		{{Key: "$match", Value: bson.M{"signatures.signature": nil}}},
		{{Key: "$project", Value: bson.M{"_id": 0, "sigHash": "$signatures.sigHash"}}},
	}

	cursor, err := s.txCollection.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("failed to get pending sig hashes: %w", err)
	}
	defer cursor.Close(ctx)

	var results []struct {
		SigHash []byte `bson:"sigHash"`
	}
	if err := cursor.All(ctx, &results); err != nil {
		return nil, fmt.Errorf("failed to decode sig hashes: %w", err)
	}

	hashes := make([]string, len(results))
	for i, r := range results {
		hashes[i] = hex.EncodeToString(r.SigHash)
	}
	return hashes, nil
}

// SignatureUpdate carries a signature and whether it was submitted via the backup (HTTP) path.
type SignatureUpdate struct {
	Bytes    []byte
	IsBackup bool
}

// Fit returns sig in the one form Bitcoin takes, or false when it is not a
// signature of slot by the key of its path (the script's first key signs, its last
// is the backup key).
//
// Only such a signature takes the slot, in its plain form.
// A script without keys is not a vault's: sig is kept as it is.
func (slot SignatureSlot) Fit(sig []byte, backup bool) ([]byte, bool) {
	var keys []*btcec.PublicKey
	for t := txscript.MakeScriptTokenizer(0, slot.WitnessScript); t.Next(); {
		if k, err := btcec.ParsePubKey(t.Data()); err == nil {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return sig, true
	}
	key := keys[0]
	if backup {
		key = keys[len(keys)-1]
	}
	parsed, err := ecdsa.ParseDERSignature(sig)
	if err != nil || !parsed.Verify(slot.SigHash, key) {
		return nil, false
	}
	return parsed.Serialize(), true
}

// UpdateSignatures updates transactions with new signatures
// Returns transactions that are now fully signed
func (s *StateStore) UpdateSignatures(
	ctx context.Context,
	signatures map[string]SignatureUpdate,
) ([]*Transaction, error) {
	fullySignedTxs := make([]*Transaction, 0)

	for sigHash, update := range signatures {
		sigBytes := update.Bytes
		sigHashBytes, decErr := hex.DecodeString(sigHash)
		if decErr != nil {
			return nil, fmt.Errorf("invalid sigHash %s: %w", sigHash, decErr)
		}
		filter := bson.M{"state": TxStatePending, "signatures.sigHash": sigHashBytes}

		var tx Transaction
		err := s.txCollection.FindOne(ctx, filter).Decode(&tx)
		if err != nil {
			if errors.Is(err, mongo.ErrNoDocuments) {
				continue
			}
			return nil, fmt.Errorf("failed to find transaction for sigHash %s: %w", sigHash, err)
		}

		for i := range tx.Signatures {
			if hex.EncodeToString(tx.Signatures[i].SigHash) == sigHash && tx.Signatures[i].Signature == nil {
				sigBytes, fits := tx.Signatures[i].Fit(sigBytes, update.IsBackup)
				if !fits {
					break
				}
				dbUpdate := bson.M{
					"$set": bson.M{
						fmt.Sprintf("signatures.%d.signature", i): sigBytes,
						fmt.Sprintf("signatures.%d.isBackup", i):  update.IsBackup,
					},
					"$inc": bson.M{
						"currentSignatures": 1,
					},
				}

				// Only an empty place: /sign and the loop may write at the same time, and each
				// signature counts once.
				res, err := s.txCollection.UpdateOne(ctx, bson.M{"_id": tx.TxID,
					"signatures": bson.M{"$elemMatch": bson.M{"sigHash": sigHashBytes, "signature": nil}}}, dbUpdate)
				if err != nil {
					return nil, fmt.Errorf("failed to update signature for txID %s: %w", tx.TxID, err)
				}
				if res.MatchedCount == 0 {
					break
				}

				tx.Signatures[i].Signature = sigBytes
				tx.Signatures[i].IsBackup = update.IsBackup
				tx.CurrentSignatures++
				if tx.CurrentSignatures >= tx.TotalSignatures {
					fullySignedTxs = append(fullySignedTxs, &tx)
				}
				break
			}
		}
	}

	return fullySignedTxs, nil
}

// MarkTransactionSent atomically transitions a transaction from pending to sent,
// retaining signature data. blockHeight is the chain height at the time of broadcast.
func (s *StateStore) MarkTransactionSent(ctx context.Context, txID string, blockHeight uint64) error {
	now := time.Now().UTC()
	result, err := s.txCollection.UpdateOne(
		ctx,
		bson.M{"_id": txID, "state": TxStatePending},
		bson.M{"$set": bson.M{"state": TxStateSent, "sentAt": now, "sentAtHeight": blockHeight}},
	)
	if err != nil {
		return fmt.Errorf("failed to mark transaction as sent [txID:%s]: %w", txID, err)
	}
	if result.MatchedCount == 0 {
		return ErrTxNotFound
	}
	return nil
}

// MarkTransactionConfirmed atomically transitions a transaction from sent to confirmed
// and drops the raw tx and signature data
func (s *StateStore) MarkTransactionConfirmed(ctx context.Context, txID string) error {
	now := time.Now().UTC()
	result, err := s.txCollection.UpdateOne(
		ctx,
		bson.M{"_id": txID, "state": TxStateSent},
		bson.M{
			"$set":   bson.M{"state": TxStateConfirmed, "confirmedAt": now},
			"$unset": bson.M{"rawTx": "", "signatures": ""},
		},
	)
	if err != nil {
		return fmt.Errorf("failed to mark transaction as confirmed [txID:%s]: %w", txID, err)
	}
	if result.MatchedCount == 0 {
		return ErrTxNotFound
	}
	return nil
}

// IsTransactionProcessed checks if a transaction has been sent or confirmed
func (s *StateStore) IsTransactionProcessed(ctx context.Context, txID string) (bool, error) {
	count, err := s.txCollection.CountDocuments(ctx, bson.M{
		"_id":   txID,
		"state": bson.M{"$in": bson.A{TxStateSent, TxStateConfirmed}},
	})
	if err != nil {
		return false, fmt.Errorf("failed to check transaction [txID:%s]: %w", txID, err)
	}
	return count > 0, nil
}

// GetAllTransactions retrieves all sent and confirmed transaction IDs
func (s *StateStore) GetAllTransactions(ctx context.Context) ([]string, error) {
	cursor, err := s.txCollection.Find(
		ctx,
		bson.M{"state": bson.M{"$in": bson.A{TxStateSent, TxStateConfirmed}}},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to get transactions: %w", err)
	}
	defer cursor.Close(ctx)

	var results []Transaction
	if err := cursor.All(ctx, &results); err != nil {
		return nil, fmt.Errorf("failed to decode results: %w", err)
	}

	txIDs := make([]string, len(results))
	for i, tx := range results {
		txIDs[i] = tx.TxID
	}
	return txIDs, nil
}

// GetSentTransactions returns all transactions in the "sent" state, including raw tx data.
func (s *StateStore) GetSentTransactions(ctx context.Context) ([]Transaction, error) {
	cursor, err := s.txCollection.Find(ctx, bson.M{"state": TxStateSent})
	if err != nil {
		return nil, fmt.Errorf("failed to get sent transactions: %w", err)
	}
	defer cursor.Close(ctx)

	var results []Transaction
	if err := cursor.All(ctx, &results); err != nil {
		return nil, fmt.Errorf("failed to decode sent transactions: %w", err)
	}
	return results, nil
}

// GetOldestSentAtHeight returns the lowest sentAtHeight among sent transactions.
// Returns 0 if there are no sent transactions.
func (s *StateStore) GetOldestSentAtHeight(ctx context.Context) (uint64, error) {
	opts := options.FindOne().
		SetSort(bson.D{{Key: "sentAtHeight", Value: 1}}).
		SetProjection(bson.M{"sentAtHeight": 1})
	var result struct {
		SentAtHeight uint64 `bson:"sentAtHeight"`
	}
	err := s.txCollection.FindOne(ctx, bson.M{"state": TxStateSent}, opts).Decode(&result)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return 0, nil
		}
		return 0, fmt.Errorf("failed to get oldest sent transaction height: %w", err)
	}
	return result.SentAtHeight, nil
}

// GetSentTransactionIDs returns the IDs of all transactions in the "sent" state
func (s *StateStore) GetSentTransactionIDs(ctx context.Context) ([]string, error) {
	cursor, err := s.txCollection.Find(ctx, bson.M{"state": TxStateSent})
	if err != nil {
		return nil, fmt.Errorf("failed to get sent transactions: %w", err)
	}
	defer cursor.Close(ctx)

	var results []Transaction
	if err := cursor.All(ctx, &results); err != nil {
		return nil, fmt.Errorf("failed to decode results: %w", err)
	}

	txIDs := make([]string, len(results))
	for i, tx := range results {
		txIDs[i] = tx.TxID
	}
	return txIDs, nil
}

// DeleteOldPendingTransactions removes pending transactions created before the given age
func (s *StateStore) DeleteOldPendingTransactions(ctx context.Context, age time.Duration) (int64, error) {
	cutoffTime := time.Now().UTC().Add(-age)
	result, err := s.txCollection.DeleteMany(ctx, bson.M{
		"state":     TxStatePending,
		"createdAt": bson.M{"$lt": cutoffTime},
	})
	if err != nil {
		return 0, fmt.Errorf("failed to delete old pending transactions: %w", err)
	}
	return result.DeletedCount, nil
}

// DeleteOldSentTransactions removes sent transactions sent before the given age
func (s *StateStore) DeleteOldSentTransactions(ctx context.Context, age time.Duration) (int64, error) {
	cutoffTime := time.Now().UTC().Add(-age)
	result, err := s.txCollection.DeleteMany(ctx, bson.M{
		"state":  TxStateSent,
		"sentAt": bson.M{"$lt": cutoffTime},
	})
	if err != nil {
		return 0, fmt.Errorf("failed to delete old sent transactions: %w", err)
	}
	return result.DeletedCount, nil
}

// GetOldestPendingCreatedAt returns the CreatedAt time of the oldest pending transaction.
// Returns a zero time if there are no pending transactions.
func (s *StateStore) GetOldestPendingCreatedAt(ctx context.Context) (time.Time, error) {
	opts := options.FindOne().
		SetSort(bson.D{{Key: "createdAt", Value: 1}}).
		SetProjection(bson.M{"createdAt": 1})
	var result struct {
		CreatedAt time.Time `bson:"createdAt"`
	}
	err := s.txCollection.FindOne(ctx, bson.M{"state": TxStatePending}, opts).Decode(&result)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return time.Time{}, nil
		}
		return time.Time{}, fmt.Errorf("failed to get oldest pending transaction: %w", err)
	}
	return result.CreatedAt, nil
}

// ClearAllTransactions removes all transaction records
func (s *StateStore) ClearAllTransactions(ctx context.Context) error {
	_, err := s.txCollection.DeleteMany(ctx, bson.M{})
	return err
}

// PendingReconcileGrace is how long a pending transaction is left alone before
// DeletePendingNotIn will consider it stale. It guards against deleting a spend
// that the contract created between the caller's read and this write, and
// against a GraphQL node that briefly served state from behind the tip.
const PendingReconcileGrace = 15 * time.Minute

// DeletePendingNotIn removes pending transactions whose txid is not in live, the
// contract's current set of pending spends. A spend the contract no longer lists
// has settled (its confirmSpend landed, from this instance or another) or was
// abandoned, so nothing will ever sign or post it again.
//
// BOT-PENDING-STALE-1: without this, such a record stays pending forever. It is
// never posted (BOT-ABANDON-1 skips it) and never deleted (the 24h cleanup only
// prunes *sent* txs), but GetAllPendingSigHashes still counts its sig hashes, so
// /health reports pendingUnsigned and returns 503 permanently after 20 minutes.
// A standby instance hits this for every spend the primary settles.
//
// Only call this with a live set that was read successfully — an empty live set
// is taken to mean "the contract has no pending spends", not "the read failed".
func (s *StateStore) DeletePendingNotIn(ctx context.Context, live []string) (int64, error) {
	filter := bson.M{
		"state":     TxStatePending,
		"createdAt": bson.M{"$lt": time.Now().UTC().Add(-PendingReconcileGrace)},
	}
	if len(live) > 0 {
		filter["_id"] = bson.M{"$nin": live}
	}
	result, err := s.txCollection.DeleteMany(ctx, filter)
	if err != nil {
		return 0, fmt.Errorf("failed to delete settled pending transactions: %w", err)
	}
	return result.DeletedCount, nil
}
