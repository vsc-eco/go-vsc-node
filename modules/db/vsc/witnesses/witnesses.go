package witnesses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"vsc-node/modules/db"
	"vsc-node/modules/db/vsc"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const WITNESS_EXPIRE_BLOCKS = 86_400

type witnesses struct {
	*db.Collection
}

func New(d *vsc.VscDb) Witnesses {
	return &witnesses{db.NewCollection(d.DbInstance, "witnesses")}
}

func (e *witnesses) Init() error {
	err := e.Collection.Init()
	if err != nil {
		return err
	}

	// review2 HIGH #27: witnesses is queried by {account, height} with only
	// the _id index.
	return e.CreateIndexIfNotExist(mongo.IndexModel{
		Keys: bson.D{{Key: "account", Value: 1}, {Key: "height", Value: -1}},
	})
}

// StoreNodeAnnouncement implements Witnesses.
func (w *witnesses) StoreNodeAnnouncement(nodeId string) error {
	_, err := w.InsertOne(context.Background(), Witness{})
	return err
}

// ErrNoConsensusKey: the announcement carries no consensus DID key. It is a
// property of the (on-chain) announcement, so every node returns it for the
// same op: callers must not retry it.
var ErrNoConsensusKey = errors.New("no consensus key found in did keys")

func (w *witnesses) SetWitnessUpdate(requestIn SetWitnessUpdateType) error {
	ctx := context.Background()
	findOptions := options.FindOneAndUpdate().SetUpsert(true)

	bbytes, _ := json.Marshal(requestIn)
	request := SetWitnessUpdateType{}
	json.Unmarshal(bbytes, &request)

	//Find duplicate registered node

	var consensusKey string

	for _, key := range request.Metadata.DidKeys {
		if key.Type == "consensus" {
			consensusKey = key.Key
			break
		}
	}

	if consensusKey == "" {
		return ErrNoConsensusKey
	}

	query := bson.M{
		"account": request.Account,
		"height":  request.Height,
	}
	set := bson.M{
		"peer_id":    request.Metadata.VscNode.PeerId,
		"peer_addrs": request.Metadata.VscNode.PeerAddrs,
		//timestamp
		"ts":                    request.Metadata.VscNode.Ts,
		"tx_id":                 request.TxId,
		"version_id":            request.Metadata.VscNode.VersionId,
		"git_commit":            request.Metadata.VscNode.GitCommit,
		"net_id":                request.Metadata.VscNode.NetId,
		"version_major":         request.Metadata.VscNode.VersionMajor,
		"protocol_version":      request.Metadata.VscNode.ProtocolVersion,
		"version_non_consensus": request.Metadata.VscNode.VersionNonConsensus,
		"enabled":               request.Metadata.VscNode.Witness.Enabled,
		"did_keys":              request.Metadata.DidKeys,
		"gateway_key":           request.Metadata.VscNode.GatewayKey,
		"gateway_key_pop":       request.Metadata.VscNode.GatewayKeyPoP,
		// Operator's consensus-delegation policy (consensus 0.5.0+); empty
		// when the announcement predates the field. Normalized by readers.
		"delegation_mode": request.Metadata.VscNode.DelegationMode,
	}
	// Delegation-mode downgrade timelock (consensus 0.5.0+): only written when a
	// downgrade is actually pending (MaturityEpoch != 0), so pre-0.5.0 and
	// non-adverse rows stay byte-identical to before the feature.
	if request.DelegationModeMaturityEpoch != 0 {
		set["delegation_mode_effective"] = request.DelegationModeEffective
		set["delegation_mode_maturity_epoch"] = request.DelegationModeMaturityEpoch
	}
	// B1: only written when the peer_id proof verified (consensus 0.12.0+), so
	// rows below the line stay byte-identical.
	if request.PeerIdPoPOk {
		set["peer_id_pop_ok"] = true
	}
	update := bson.M{"$set": set}
	// WITNESS-UPSERT-ERR-1 (H40): this result was ignored, so a failed write
	// left this node's witness table behind its peers' with no error at all.
	// An upsert that inserts returns ErrNoDocuments (there was no pre-image):
	// that is success.
	if err := w.FindOneAndUpdate(ctx, query, update, findOptions).Err(); err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return fmt.Errorf("witness upsert: %w", err)
	}

	oldRecordsFilter := bson.M{
		"account": request.Account,
	}
	//Maximum of 5 old records on a node should be maintained
	oldRecordsOptions := options.Find().SetLimit(6).SetSort(bson.D{{
		Key:   "height",
		Value: -1,
	}})
	cursor, err := w.Find(ctx, oldRecordsFilter, oldRecordsOptions)
	if err != nil {
		return err
	}
	var deletionHeight *uint64
	for cursor.Next(ctx) {
		var result bson.M
		if err := cursor.Decode(&result); err != nil {
			return fmt.Errorf("%w: witness record: %v", db.ErrDecode, err)
		}
		delHeight := uint64(result["height"].(int64))
		deletionHeight = &delHeight
	}

	if deletionHeight != nil {
		filter := bson.M{
			"account": request.Account,
			"height": bson.M{
				"$lt": *deletionHeight,
			},
		}
		// WITNESS-ROW-PRUNE-1 (row 92): this error was ignored, so a node whose
		// prune failed kept rows its peers deleted. The whole update is
		// idempotent (upsert by account + height, then this prune), so the
		// caller's fail-stop retry can simply run it again.
		if _, err := w.DeleteMany(ctx, filter); err != nil {
			return fmt.Errorf("witness prune: %w", err)
		}
	}

	return nil
}

func (w *witnesses) GetWitnessNode(account string, blockHeight *int64) {
	ctx := context.Background()
	var filter bson.M
	//Get at specific block interval. More safe
	if blockHeight != nil {
		filter = bson.M{
			"account": account,
			"height": bson.M{
				"$lte": blockHeight,
			},
		}
	} else {
		//Get most latest record
		filter = bson.M{
			"account": account,
		}
	}
	findOptions := options.FindOne().SetSort(bson.D{{
		Key:   "height",
		Value: -1,
	}})
	mongoResult := w.FindOne(ctx, filter, findOptions)

	result := bson.M{}
	mongoResult.Decode(&result)
}

func (w *witnesses) GetLastestWitnesses(searchOptions ...SearchOption) ([]Witness, error) {
	ctx := context.Background()
	findOptions := options.Find().SetSort(bson.D{{
		Key:   "height",
		Value: -1,
	}})
	cursor, err := w.Find(ctx, bson.M{}, findOptions)
	if err != nil {
		return nil, err
	}

	var witnesses []Witness
	for cursor.Next(ctx) {
		var result Witness
		if err := cursor.Decode(&result); err != nil {
			return nil, fmt.Errorf("failed to decode witness: %w", err)
		}
		witnesses = append(witnesses, result)
	}

	return witnesses, nil
}

//Get valid witnesses at block height
//

const maxSignedDiff = (3 * 24 * 60 * 20)

// Deterministically sorted (alphetical) list of witnesses at a given block height
func (w *witnesses) GetWitnessesAtBlockHeight(bh uint64, opts ...SearchOption) ([]Witness, error) {
	ctx := context.Background()

	var gte uint64
	if bh > maxSignedDiff {
		gte = bh - maxSignedDiff
	} else {
		gte = 0
	}

	distinctAccounts, err := w.Distinct(ctx, "account", bson.M{
		"height": bson.M{
			"$gte": gte,
			"$lt":  bh,
		},
	})

	if err != nil {
		return nil, err
	}

	query := bson.M{
		"height": bson.M{
			"$gte": gte,
			"$lt":  bh,
		},

		"account": bson.M{"$in": distinctAccounts},
	}

	findOptions := options.Find().SetSort(bson.D{{
		Key:   "height",
		Value: -1,
	}})
	cursor, err := w.Find(ctx, query, findOptions)
	if err != nil {
		return nil, err
	}

	defer cursor.Close(ctx)
	var witnesses []Witness
	for cursor.Next(ctx) {
		var result Witness
		if err := cursor.Decode(&result); err != nil {
			return nil, fmt.Errorf("failed to decode witness: %w: %w", db.ErrDecode, err)
		}
		witnesses = append(witnesses, result)
	}
	// A failed fetch of a later batch ends Next() early: without this check
	// the caller would get a truncated list and no error.
	if err := cursor.Err(); err != nil {
		return nil, err
	}

	//TODO: add filtering options equivalent to the old VSC network

	// Dedupe to the most recent record per account (cursor is height-desc,
	// so the first occurrence wins). SearchOption filters are applied AFTER
	// this — applying them to the Mongo query would let an older enabled=true
	// record stand in for an account whose latest announcement is disabled.
	witnessMap := make(map[string]*Witness)

	for _, witness := range witnesses {
		if witnessMap[witness.Account] == nil {
			witnessMap[witness.Account] = &witness
		}
	}

	outNames := make([]string, 0)
	for _, witness := range witnessMap {
		keep := true
		for _, opt := range opts {
			if !opt(*witness) {
				keep = false
				break
			}
		}
		if !keep {
			continue
		}
		outNames = append(outNames, witness.Account)
	}

	sort.Strings(outNames)

	outWit := make([]Witness, 0)
	for _, name := range outNames {
		outWit = append(outWit, *witnessMap[name])
	}

	return outWit, nil
}

func (w *witnesses) GetWitnessesByPeerId(PeerIds []string, options ...SearchOption) ([]Witness, error) {
	findResult, err := w.Find(context.Background(), bson.M{
		"peer_id": bson.M{
			"$in": PeerIds,
		},
	})

	if err != nil {
		return nil, err
	}

	witnessSet := make(map[string]Witness)
	for findResult.Next(context.Background()) {
		var result Witness
		if err := findResult.Decode(&result); err != nil {
			return nil, fmt.Errorf("failed to decode witness: %w", err)
		}

		var witness Witness
		err := findResult.Decode(&witness)
		if err != nil {
			return nil, err
		}

		witnessSet[witness.Account] = witness
	}

	witnesses := make([]Witness, 0)
	for _, witness := range witnessSet {
		witnesses = append(witnesses, witness)
	}

	return witnesses, nil
}

// GetCurrentWitnessesByPeerId lists the accounts whose LATEST announcement carries one of
// PeerIds (B1). GetWitnessesByPeerId returns every account that has EVER announced the
// peer id, in map order, so a caller taking the first entry can pick an account that
// moved on, or one that merely copied the peer id. This one keeps the latest row per
// account only, ordered peer-id-proof-verified first, then newest, then by account, so
// every node resolves a leftover collision the same way. TSS message attribution uses
// it (node-local, no gate); the election proposer's presence check keeps
// GetWitnessesByPeerId.
// The production store must keep the current-row lookup TSS asserts for (B1).
var _ interface {
	GetCurrentWitnessesByPeerId([]string) ([]Witness, error)
} = (*witnesses)(nil)

func (w *witnesses) GetCurrentWitnessesByPeerId(PeerIds []string) ([]Witness, error) {
	ctx := context.Background()
	want := make(map[string]bool, len(PeerIds))
	for _, p := range PeerIds {
		want[p] = true
	}
	findResult, err := w.Find(ctx, bson.M{"peer_id": bson.M{"$in": PeerIds}},
		options.Find().SetProjection(bson.M{"account": 1}))
	if err != nil {
		return nil, err
	}
	accounts := make(map[string]struct{})
	for findResult.Next(ctx) {
		var row struct {
			Account string `bson:"account"`
		}
		if err := findResult.Decode(&row); err != nil {
			return nil, fmt.Errorf("failed to decode witness: %w", err)
		}
		accounts[row.Account] = struct{}{}
	}
	if err := findResult.Err(); err != nil {
		return nil, err
	}

	out := make([]Witness, 0, len(accounts))
	for account := range accounts {
		latest, err := w.GetWitnessAtHeight(account, nil)
		if err != nil {
			return nil, err
		}
		if latest != nil && want[latest.PeerId] {
			out = append(out, *latest)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].PeerIdPoPOk != out[j].PeerIdPoPOk {
			return out[i].PeerIdPoPOk
		}
		if out[i].Height != out[j].Height {
			return out[i].Height > out[j].Height
		}
		return out[i].Account < out[j].Account
	})
	return out, nil
}

func (w *witnesses) GetWitnessAtHeight(account string, bh *uint64) (*Witness, error) {
	ctx := context.Background()

	findOptions := options.FindOne().SetSort(bson.D{{Key: "height", Value: -1}})
	findQuery := bson.M{
		"account": account,
	}

	if bh != nil {
		findQuery["height"] = bson.M{
			"$lt": *bh,
		}
	}

	findResult := w.FindOne(ctx, findQuery, findOptions)

	if findResult.Err() != nil {
		return nil, findResult.Err()
	}

	witness := Witness{}
	err := findResult.Decode(&witness)

	if err != nil {
		return nil, fmt.Errorf("%w: %w", db.ErrDecode, err)
	}

	return &witness, nil
}
