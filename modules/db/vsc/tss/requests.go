package tss_db

import (
	"context"
	"fmt"
	"time"
	"vsc-node/modules/db"
	"vsc-node/modules/db/vsc"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type tssRequests struct {
	*db.Collection
}

// FindRequests implements TssRequests.
// To get all msgHex associated with keyID, pass in nil for msgHex, or empty slice.
// Returns only the matching hex, if no matching element, nil value is returned.
func (tssReq *tssRequests) FindRequests(
	keyID string,
	msgHex []string,
) ([]TssRequest, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	filter := bson.D{{Key: "key_id", Value: keyID}}

	if len(msgHex) != 0 {
		filter = append(filter, bson.E{
			Key:   "msg",
			Value: bson.M{"$in": msgHex},
		})
	}

	result, err := tssReq.Find(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("failed query: %w", err)
	}

	var tssRequest []TssRequest
	if err := result.All(ctx, &tssRequest); err != nil {
		return nil, fmt.Errorf("failed to decode to result: %w", err)
	}

	if len(tssRequest) == 0 {
		return nil, nil
	}

	return tssRequest, nil
}

func (tssReqs *tssRequests) SetSignedRequest(req TssRequest) error {
	ctx := context.Background()
	singleResult := tssReqs.FindOne(ctx, bson.M{
		"key_id": req.KeyId,
		"msg":    req.Msg,
	})

	if singleResult.Err() == nil {
		return nil
	}

	// ReturnDocument(After) so an upsert-INSERT returns the newly-inserted doc rather
	// than the (nonexistent) pre-image — otherwise FindOneAndUpdate reports
	// mongo.ErrNoDocuments on every successful first enqueue, producing a spurious
	// "failed to enqueue" WARN even though the write succeeded (devnet-found LOW,
	// misleading during BRK-2 vault check-sig enqueues). An UPDATE of an existing doc
	// still returns nil either way.
	updateOptions := options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After)
	singeResult := tssReqs.FindOneAndUpdate(context.Background(), bson.M{
		"key_id": req.KeyId,
		"msg":    req.Msg,
	}, bson.M{
		// only a new row: after a failed read above, a finished one must not reopen
		"$setOnInsert": bson.M{
			"status": "unsigned",
		},
	}, updateOptions)
	return singeResult.Err()
}

func (tssReqs *tssRequests) FindUnsignedRequests(blockHeight uint64) ([]TssRequest, error) {
	ctx := context.Background()

	// Revive "failed" requests (from the removed block-age expiry, or from
	// deprecated-key filtering when a key is later renewed) — but only for keys
	// that are currently active. Requests whose key is still deprecated/retired
	// stay "failed" so selection skips them without re-checking every tick.
	activeKeysColl := tssReqs.Database().Collection("tss_keys")
	activeCur, keyErr := activeKeysColl.Find(ctx, bson.M{"status": TssKeyActive},
		options.Find().SetProjection(bson.M{"id": 1}))
	if keyErr == nil {
		var activeKeyIds []string
		for activeCur.Next(ctx) {
			var k struct {
				Id string `bson:"id"`
			}
			if activeCur.Decode(&k) == nil {
				activeKeyIds = append(activeKeyIds, k.Id)
			}
		}
		activeCur.Close(ctx)
		if len(activeKeyIds) > 0 {
			tssReqs.UpdateMany(ctx, bson.M{
				"status": "failed",
				"key_id": bson.M{"$in": activeKeyIds},
			}, bson.M{
				"$set": bson.M{"status": "unsigned"},
			})
		}
	}

	requests := make([]TssRequest, 0)
	findResult, err := tssReqs.Find(ctx, bson.M{
		"status": "unsigned",
	})

	if err != nil {
		return nil, err
	}

	for findResult.Next(ctx) {
		var req TssRequest
		findResult.Decode(&req)
		requests = append(requests, req)
	}
	return requests, nil
}

func (tssReqs *tssRequests) UpdateRequest(req TssRequest) error {
	ctx := context.Background()
	singleResult := tssReqs.FindOne(ctx, bson.M{
		"key_id": req.KeyId,
		"msg":    req.Msg,
	})

	//If there is no signing request then don't update
	if singleResult.Err() == mongo.ErrNoDocuments {
		return nil
	}

	filter := bson.M{"key_id": req.KeyId, "msg": req.Msg}
	if req.Status != SignComplete {
		// A refusal never replaces a finished signature: the other nodes hold the
		// request as done, so nobody would sign it again for this one.
		filter["status"] = bson.M{"$ne": SignComplete}
	}
	res := tssReqs.FindOneAndUpdate(context.Background(), filter, bson.M{
		"$set": bson.M{
			"sig":    req.Sig,
			"status": req.Status,
		},
	})
	if res.Err() == mongo.ErrNoDocuments {
		return nil
	}

	return res.Err()
}

func NewRequests(d *vsc.VscDb) TssRequests {
	return &tssRequests{db.NewCollection(d.DbInstance, "tss_requests")}
}

// review2 HIGH #27: tss_requests is queried by key_id with only the _id index.
func (e *tssRequests) Init() error {
	if err := e.Collection.Init(); err != nil {
		return err
	}
	return e.CreateIndexIfNotExist(mongo.IndexModel{
		Keys: bson.D{{Key: "key_id", Value: 1}},
	})
}
