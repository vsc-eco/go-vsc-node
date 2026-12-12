package hive

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"time"

	"github.com/vsc-eco/hivego"
)

type globalProps struct {
	HeadBlockNumber int    `json:"head_block_number"`
	HeadBlockId     string `json:"head_block_id"`
	Time            string `json:"time"`
}

type HiveTransactionCreator interface {
	CustomJson(requiredAuths []string, requiredPostingAuths []string, id string, json string) hivego.HiveOperation
	Transfer(from string, to string, amount string, asset string, memo string) hivego.HiveOperation
	TransferToSavings(from string, to string, amount string, asset string, memo string) hivego.HiveOperation
	TransferFromSavings(
		from string,
		to string,
		amount string,
		asset string,
		memo string,
		requestId int,
	) hivego.HiveOperation

	UpdateAccount(
		username string,
		owner *hivego.Auths,
		active *hivego.Auths,
		posting *hivego.Auths,
		jsonMetadata string,
		memoKey string,
	) hivego.HiveOperation

	MakeTransaction(ops []hivego.HiveOperation) hivego.HiveTransaction

	//Use prior to signing
	PopulateSigningProps(tx *hivego.HiveTransaction, bh []int) error
	Sign(tx hivego.HiveTransaction) (string, error)
	Broadcast(tx hivego.HiveTransaction) (string, error)
}

type TransactionBroadcaster struct {
	Client  *hivego.HiveRpcNode
	KeyPair func() (*hivego.KeyPair, error)
}

func (t *TransactionBroadcaster) Broadcast(tx hivego.HiveTransaction) (string, error) {
	if t == nil || t.Client == nil {
		return "", errors.New("hive broadcaster client is nil")
	}
	// err := t.PopulateSigningProps(&tx)

	// if err != nil {
	// 	return "", err
	// }

	return t.Client.BroadcastRaw(tx)
}

// populateAttempts bounds the tries of PopulateSigningProps. The Hive client
// pools keep-alive connections and does not retry a POST, so a call made on a
// connection the API server has just closed as idle fails at once ("the server
// closed connection before returning the first response byte"); the next try
// gets a live connection. Without the expiration the transaction cannot be
// signed, so one such failure used to drop the whole broadcast.
// getBlock is Client.GetBlock with a panic inside hivego turned into an
// error. hivego (pin 508b8c39) slices the block ID of a get_block reply
// without a length check, and a real API answers a block it does not have yet
// with an empty result (api.hive.blog, 12-03); the gateway leader asks for its
// own just-processed height, so one API backend a block behind crashed the
// node (HIVE-API-MALFORMED-REPLY-CRASH-1).
func getBlock(c *hivego.HiveRpcNode, n int) (b hivego.Block, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("hive get_block %d: malformed reply: %v", n, r)
		}
	}()
	return c.GetBlock(n)
}

// RefBlockPrefix is a transaction's ref_block_prefix: bytes 4..8 of the
// reference block's ID, little-endian. A Hive block ID is 20 bytes; anything
// else (a malformed or empty API reply, e.g. GetBlock returning no block with
// a nil error) is refused with an error instead of panicking on the slice
// (HIVE-API-MALFORMED-REPLY-CRASH-1 site B: one bad API reply crashed the
// node, the callers run in goroutines without recover).
func RefBlockPrefix(blockID string) (uint32, error) {
	b, err := hex.DecodeString(blockID)
	if err != nil {
		return 0, fmt.Errorf("reference block id %q: %w", blockID, err)
	}
	if len(b) != 20 {
		return 0, fmt.Errorf("reference block id %q is %d bytes, a Hive block id is 20", blockID, len(b))
	}
	return binary.LittleEndian.Uint32(b[4:8]), nil
}

const populateAttempts = 3

func (t *TransactionBroadcaster) PopulateSigningProps(tx *hivego.HiveTransaction, bh []int) error {
	if t == nil || t.Client == nil {
		return errors.New("hive broadcaster client is nil")
	}
	var err error
	for attempt := 0; attempt < populateAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(200 * time.Millisecond)
		}
		if err = t.populateSigningProps(tx, bh); err == nil {
			return nil
		}
	}
	return err
}

func (t *TransactionBroadcaster) populateSigningProps(tx *hivego.HiveTransaction, bh []int) error {
	if len(bh) > 0 {
		bha := bh[0]
		hBlock, err := getBlock(t.Client, bha)

		if err != nil {
			return err
		}
		// HIVEGO-GETBLOCK-NO-HEIGHT-CHECK-1: hivego accepts a get_block reply for
		// another height; TaPoS from the wrong block makes the leader's and the
		// co-signers' txids differ or the tx born expired, so the round fails.
		if hBlock.BlockNumber != bha {
			return fmt.Errorf("hive get_block %d: the API answered block %d", bha, hBlock.BlockNumber)
		}

		refBlockNum := uint16(hBlock.BlockNumber & 0xffff)
		refBlockPrefix, err := RefBlockPrefix(hBlock.BlockID)
		if err != nil {
			return err
		}

		exp, err := time.Parse("2006-01-02T15:04:05", hBlock.Timestamp)
		if err != nil {
			return err
		}
		exp = exp.Add(30 * time.Second)
		expStr := exp.Format("2006-01-02T15:04:05")

		tx.Expiration = expStr
		tx.RefBlockNum = refBlockNum
		tx.RefBlockPrefix = refBlockPrefix
	} else {
		byteProps, err := t.Client.GetDynamicGlobalProps()
		if err != nil {
			return err
		}

		var props globalProps
		err = json.Unmarshal(byteProps, &props)
		if err != nil {
			return err
		}

		refBlockNum := uint16(props.HeadBlockNumber & 0xffff)
		refBlockPrefix, err := RefBlockPrefix(props.HeadBlockId)
		if err != nil {
			return err
		}

		exp, err := time.Parse("2006-01-02T15:04:05", props.Time)
		if err != nil {
			return err
		}
		exp = exp.Add(30 * time.Second)
		expStr := exp.Format("2006-01-02T15:04:05")

		tx.Expiration = expStr
		tx.RefBlockNum = refBlockNum
		tx.RefBlockPrefix = refBlockPrefix

	}

	return nil
}

type TransactionCrafter struct {
}

func (t *TransactionCrafter) CustomJson(
	requiredAuths []string,
	requiredPostingAuths []string,
	id string,
	json string,
) hivego.HiveOperation {
	op := hivego.CustomJsonOperation{
		RequiredAuths:        requiredAuths,
		RequiredPostingAuths: requiredPostingAuths,
		Id:                   id,
		Json:                 json,
	}
	return op
}

func (t *TransactionCrafter) Transfer(
	from string,
	to string,
	amount string,
	asset string,
	memo string,
) hivego.HiveOperation {
	op := hivego.TransferOperation{
		From:   from,
		To:     to,
		Amount: amount + " " + asset,
		Memo:   memo,
	}
	return op
}

func (t *TransactionCrafter) UpdateAccount(
	username string,
	owner *hivego.Auths,
	active *hivego.Auths,
	posting *hivego.Auths,
	jsonMetadata string,
	memoKey string,
) hivego.HiveOperation {
	op := hivego.AccountUpdateOperation{
		Account:      username,
		Owner:        owner,
		Active:       active,
		Posting:      posting,
		MemoKey:      memoKey,
		JsonMetadata: jsonMetadata,
	}
	return op
}

func (t *TransactionCrafter) TransferToSavings(
	from string,
	to string,
	amount string,
	asset string,
	memo string,
) hivego.HiveOperation {
	op := hivego.TransferToSavings{
		From:   from,
		To:     to,
		Amount: amount + " " + asset,
		Memo:   memo,
	}
	return op
}

func (t *TransactionCrafter) TransferFromSavings(
	from string,
	to string,
	amount string,
	asset string,
	memo string,
	requestId int,
) hivego.HiveOperation {
	// Hive's request_id is a uint32 on the wire; the pinned hivego models it as
	// int (RequestId int). Live callers pass int(bh) (block height), always in
	// [0, MaxUint32]. Keep the range guard (a negative/oversized id would be a
	// caller bug) and assign the int directly to match the pinned hivego type.
	// (Base-commit 937ae771 cast to uint32 against a different hivego version —
	// a build break vs the go.mod-pinned dep; this matches the pin.)
	// hivego.TransferFromSavings.RequestId is uint32 (Hive L1 wire type). Live
	// callers pass int(bh) (block height) which is always in [0, MaxUint32].
	// Guard against an out-of-range value silently wrapping the request id.
	if requestId < 0 || requestId > math.MaxUint32 {
		panic("hive: TransferFromSavings requestId out of uint32 range")
	}
	op := hivego.TransferFromSavings{
		From:      from,
		To:        to,
		Amount:    amount + " " + asset,
		Memo:      memo,
		RequestId: requestId,
	}
	return op
}

func (t *TransactionCrafter) CancelTransferFromSavings(from string, requestId int) hivego.HiveOperation {
	if requestId < 0 || requestId > math.MaxUint32 {
		panic("hive: CancelTransferFromSavings requestId out of uint32 range")
	}
	op := hivego.CancelTransferFromSavings{
		From:      from,
		RequestId: requestId,
	}
	return op
}

func (t *TransactionBroadcaster) Sign(tx hivego.HiveTransaction) (string, error) {
	if t == nil || t.Client == nil {
		return "", errors.New("hive broadcaster client is nil")
	}
	kp, err := t.KeyPair()
	if err != nil {
		return "", err
	}
	return tx.Sign(*kp, t.Client.ChainID)
}

func (t *TransactionCrafter) MakeTransaction(ops []hivego.HiveOperation) hivego.HiveTransaction {
	tx := hivego.HiveTransaction{
		Operations: ops,
		Signatures: []string{},
	}
	return tx
}

type LiveTransactionCreator struct {
	TransactionBroadcaster
	TransactionCrafter
}

type MockTransactionBroadcaster struct {
	Callback func(tx hivego.HiveTransaction) error
	KeyPair  *hivego.KeyPair
}

func (mtb *MockTransactionBroadcaster) Broadcast(tx hivego.HiveTransaction) (string, error) {
	if mtb.Callback != nil {
		err := mtb.Callback(tx)

		if err != nil {
			return "", nil
		}
	}

	return tx.GenerateTrxId()
}

func (mtb *MockTransactionBroadcaster) Sign(tx hivego.HiveTransaction) (string, error) {
	return tx.Sign(*mtb.KeyPair)
}

func (mtb *MockTransactionBroadcaster) PopulateSigningProps(tx *hivego.HiveTransaction, bh []int) error {
	tx.Expiration = "2030-01-01T00:00:01"
	var a = rand.Uint32()

	tx.RefBlockNum = uint16(a % 32767)
	return nil
}

type MockTransactionCreator struct {
	MockTransactionBroadcaster
	TransactionCrafter
}

var _ HiveTransactionCreator = &LiveTransactionCreator{}
