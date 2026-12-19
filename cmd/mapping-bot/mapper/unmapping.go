package mapper

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"vsc-node/cmd/mapping-bot/chain"
	contractinterface "vsc-node/cmd/mapping-bot/contract-interface"
	"vsc-node/cmd/mapping-bot/database"
	chainparams "vsc-node/modules/common/params"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// ConfirmSpendParams is the payload for the confirmSpend contract action.
type ConfirmSpendParams struct {
	TxData  *VerificationRequest `json:"tx_data"`
	Indices []uint32             `json:"indices"`
}

type HashMetadata struct {
	TxId  string
	Index uint32
}

type TxRawIdPair struct {
	RawTx string
	TxId  string
}

func (b *Bot) HandleUnmap() {
	b.L.Debug("handling unmap")

	ctx, cancel := context.WithTimeout(context.Background(), 55*time.Second)
	defer cancel()

	txSpends, err := b.gql().FetchTxSpends(ctx)
	spendsKnown := err == nil
	if err != nil {
		b.L.Debug("failed to fetch tx spends from contract", "error", err)
	} else {
		b.L.Debug("fetched tx spends from contract", "count", len(txSpends))
	}

	b.ProcessTxSpends(ctx, txSpends)
	finishedTxs, err := b.CheckSignagures(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error fetching signatures from the database: %s", err.Error())
		return
	}

	if len(finishedTxs) > 0 {
		txPairs := make([]*TxRawIdPair, len(finishedTxs))
		for i, signedData := range finishedTxs {
			txPair, err := attachSignatures(signedData)
			// can just log the error and continue, because it will just refetch from contract
			// state and try to compile it again
			if err != nil {
				fmt.Fprintf(os.Stderr, "error attaching signatures to transaction with id: %s\n", err.Error())
			}
			txPairs[i] = txPair
		}
		for _, tx := range txPairs {
			if tx == nil || !postDue(tx.TxId) {
				continue
			}
			// BOT-ABANDON-1: a spend the contract no longer lists (abandoned with
			// abandonSweep, or already settled) has nothing left to post. Without this,
			// an abandoned sweep stays pending in the bot DB and is re-posted every
			// postRetryInterval forever (testnet 2026-10-11, ebc108a8 / 286b0ec8).
			if _, live := txSpends[tx.TxId]; spendsKnown && !live {
				continue
			}
			b.L.Debug("request to be sent", "txId", tx.TxId, "rawTx", tx.RawTx)
			if err := b.postTxWithRetry(tx.RawTx, 3); err != nil {
				notePostFailed(tx.TxId)
				noteInputsMissing(tx.TxId, err)
				b.L.Warn("transaction failed to post after retries; next attempt in "+postRetryInterval.String(), "err", err, "txId", tx.TxId)
				continue
			}
			clearPostFailed(tx.TxId)
			height, _ := b.LastBlock()
			b.stateDB().MarkTransactionSent(ctx, tx.TxId, height)
		}
	}
}

// HandleConfirmations checks all sent transactions against the blockchain.
// When a tx is confirmed, it builds a merkle proof and calls the mapping
// contract's confirmSpend action with a ConfirmSpendParams payload.
func (b *Bot) HandleConfirmations() {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	sentTxs, err := b.stateDB().GetSentTransactions(ctx)
	if err != nil {
		b.L.Warn("failed to get sent transactions", "error", err)
		return
	}
	if len(sentTxs) == 0 {
		return
	}

	// These three reads gate every confirmSpend below: depth, already settled,
	// provable at all. A gate that could not be read has not passed. On testnet
	// 2026-10-06 a node restart made all three fail at once, the pass went ahead
	// and three spends mined below the prune floor were each refused on chain at
	// RC cost, leaving the bot short of what migrateVault needs. Skip the pass;
	// the next cycle reads again.
	lastContractHeightStr, err := b.gql().FetchLastHeight(ctx)
	if err != nil {
		b.L.Warn("skipping confirmSpend pass: contract height unreadable", "error", err)
		return
	}
	contractHeight, err := strconv.ParseUint(lastContractHeightStr, 10, 64)
	if err != nil {
		b.L.Warn("skipping confirmSpend pass: invalid contract height", "value", lastContractHeightStr)
		return
	}

	// A spend mined below the contract's prune floor can never be proven: its header
	// is gone, so confirmSpend fails on every cycle and burns RC until the 7-day
	// cleanup drops the tx. Skip it with one warning.
	pruneFloor, pruneFloorSet, err := b.gql().FetchPruneFloor(ctx)
	if err != nil {
		b.L.Warn("skipping confirmSpend pass: contract prune floor unreadable", "error", err)
		return
	}

	// The contract's pending spends: a sent tx missing from it has settled.
	pending, err := b.gql().FetchTxSpends(ctx)
	if err != nil {
		b.L.Warn("skipping confirmSpend pass: pending spends unreadable", "error", err)
		return
	}

	// BOT-API-PACE-1: a sent tx's Bitcoin status only changes when a block
	// arrives, so it is read once per tip, not on every pass (the testnet bot
	// read 10 stuck payouts every 10 seconds and got rate-limited). One tip
	// read replaces a read per tx.
	tip, tipErr := b.Chain.Client.GetTipHeight()
	if tipErr != nil {
		b.L.Debug("cannot read the Bitcoin tip; reusing the last status of each sent tx", "error", tipErr)
	}
	b.forgetTxChecks(sentTxs)

	for _, dbTx := range sentTxs {
		txId := dbTx.TxID

		details, err := b.txDetailsAt(txId, tip, tipErr == nil)
		if err != nil {
			b.L.Debug("failed to check tx details", "txId", txId, "error", err)
			continue
		}
		if !details.Confirmed {
			continue
		}

		// Wait until the confirmation block is as deep in the contract as the
		// contract requires, the same way HandleMap waits before mapping. A call
		// made earlier is refused and still costs RC (BOT-CONF-1). A backup bot
		// waits longer, so the main bot's call settles it first (actHeightFor).
		if contractHeight < b.actHeightFor(details.BlockHeight) {
			b.L.Info("delaying confirmSpend, block not yet deep enough in the contract",
				"txId", txId, "blockHeight", details.BlockHeight, "contractHeight", contractHeight)
			continue
		}

		// A spend the contract no longer lists as pending has settled (by this
		// bot's earlier call whose status poll timed out, or by another
		// submitter). Calling confirmSpend again only fails and costs RC: on
		// testnet 2026-10-06 the bot re-sent it every two minutes after the sweep
		// had settled. Record it confirmed and move on.
		if _, still := pending[txId]; !still {
			// BOT-ABANDON-2: a sweep written off with abandonSweep is off the pending
			// list too. If it confirms after all, confirmSpend settles it (pause-exempt):
			// its output is indexed to the successor and the written-off amount returns
			// to the fee reserve. Marking it confirmed here would leave those coins
			// unindexed for good.
			abandoned, aerr := b.gql().FetchAbandonedSweep(ctx, txId)
			if aerr != nil {
				b.L.Warn("cannot read the contract's abandoned-sweep record; retrying next pass", "txId", txId, "error", aerr)
				continue
			}
			if !abandoned {
				b.L.Info("spend already settled in the contract; marking it confirmed", "txId", txId)
				if err := b.stateDB().MarkTransactionConfirmed(ctx, txId); err != nil {
					b.L.Warn("failed to mark tx confirmed in DB", "txId", txId, "error", err)
				}
				continue
			}
			b.L.Info("an abandoned sweep confirmed after all; settling it", "txId", txId)
		}

		if pruneFloorSet && details.BlockHeight < pruneFloor {
			if warnUnprovableOnce(txId) {
				b.L.Warn("spend was mined below the contract's prune floor; it cannot be proven, so confirmSpend is skipped",
					"txId", txId, "blockHeight", details.BlockHeight, "pruneFloor", pruneFloor)
			}
			continue
		}

		b.L.Info("tx confirmed on chain, building proof for confirmSpend", "txId", txId)

		payload, err := b.buildConfirmSpendPayload(ctx, dbTx, details)
		if err != nil {
			b.L.Warn("failed to build confirmSpend payload", "txId", txId, "error", err)
			continue
		}

		if _, err := b.callWithRetry(ctx, payload, "confirmSpend", broadcastRetryAttempts); err != nil {
			b.L.Warn("confirmSpend failed", "txId", txId, "error", err)
			continue
		}

		if err := b.stateDB().MarkTransactionConfirmed(ctx, txId); err != nil {
			b.L.Warn("failed to mark tx confirmed in DB", "txId", txId, "error", err)
			continue
		}

		b.L.Info("tx confirmed and confirmSpend called", "txId", txId)
	}
}

// buildConfirmSpendPayload constructs the JSON-encoded ConfirmSpendParams for a confirmed BTC tx.
// It fetches the raw block, builds a merkle proof, and collects the input indices
// that were signed (i.e. the VSC-mapped UTXOs being spent).
func (b *Bot) buildConfirmSpendPayload(
	ctx context.Context,
	dbTx database.Transaction,
	details chain.TxConfirmationDetails,
) ([]byte, error) {
	rawBlock, err := b.Chain.Client.GetRawBlock(details.BlockHash)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch raw block %s: %w", details.BlockHash, err)
	}

	var msgBlock wire.MsgBlock
	if err := msgBlock.Deserialize(bytes.NewReader(rawBlock)); err != nil {
		return nil, fmt.Errorf("failed to deserialize block: %w", err)
	}

	merkleProofHex, err := generateMerkleProof(&msgBlock, int(details.TxIndex))
	if err != nil {
		return nil, fmt.Errorf("failed to generate merkle proof: %w", err)
	}

	rawTxHex := hex.EncodeToString(dbTx.RawTx)

	// C1: confirmSpend's indices are OUTPUT vouts, not input indices. The contract
	// (HandleConfirmSpend) promotes each unconfirmed change UTXO of this tx whose VOUT is in
	// the set; it never looks at inputs. The old code sent the signed INPUT indices, so a
	// spend whose change sits at a vout those indices do not cover (e.g. a 1-input unmap with
	// the recipient at vout 0 and change at vout 1 -> indices [0]) matched nothing and the
	// unmap could never settle. Send every output vout: the contract promotes only the vouts
	// that are genuinely this tx's unconfirmed, unreserved change and ignores the rest (a
	// recipient output has no vault UTXO to promote), so extra vouts are harmless. The vouts
	// come from the confirmed tx the Merkle proof above covers
	// (msgBlock.Transactions[details.TxIndex]) - the same tx as dbTx.RawTx, proof-bound to
	// this block position, and already deserialized and validated here.
	if int(details.TxIndex) >= len(msgBlock.Transactions) {
		return nil, fmt.Errorf("confirmSpend: tx index %d out of range (%d txs in block)", details.TxIndex, len(msgBlock.Transactions))
	}
	indices := confirmSpendOutputVouts(msgBlock.Transactions[details.TxIndex])

	params := ConfirmSpendParams{
		TxData: &VerificationRequest{
			BlockHeight:    details.BlockHeight,
			RawTxHex:       rawTxHex,
			MerkleProofHex: merkleProofHex,
			TxIndex:        uint64(details.TxIndex),
		},
		Indices: indices,
	}
	// MAP-SIZE-1: a sweep or a many-coin withdrawal passes the node's 8 KB cap in hex.
	confirmed := msgBlock.Transactions[details.TxIndex]
	fitTxData(params.TxData, confirmed, func() int { return payloadNodeSize(params) })
	if n := payloadNodeSize(params); n > chainparams.MAX_CONTRACT_PAYLOAD_SIZE {
		return nil, fmt.Errorf("confirmSpend for %s is %d bytes even in base64 without witnesses, over the node's %d-byte cap", confirmed.TxID(), n, chainparams.MAX_CONTRACT_PAYLOAD_SIZE)
	}
	return json.Marshal(params)
}

// confirmSpendOutputVouts returns [0, 1, ..., n-1] for the n outputs of tx. confirmSpend's
// indices are OUTPUT vouts (C1); the contract promotes only the vouts that are this tx's
// unconfirmed, unreserved change, so listing every output vout is correct and the rest are
// ignored.
func confirmSpendOutputVouts(tx *wire.MsgTx) []uint32 {
	vouts := make([]uint32, len(tx.TxOut))
	for i := range tx.TxOut {
		vouts[i] = uint32(i)
	}
	return vouts
}

func (b *Bot) ProcessTxSpends(
	ctx context.Context,
	incomingTxSpends map[string]*contractinterface.SigningData,
) {
	for txId, signingData := range incomingTxSpends {
		b.L.Debug("processing incoming tx spend", "txId", txId, "sigHashCount", len(signingData.UnsignedSigHashes))

		processed, err := b.stateDB().IsTransactionProcessed(ctx, txId)
		if err != nil {
			b.L.Debug("failed to check tx status", "txId", txId, "error", err)
			continue
		}
		if processed {
			b.L.Debug("tx spend already processed, skipping", "txId", txId)
			continue
		}

		err = b.stateDB().AddPendingTransaction(ctx, txId, signingData.Tx, signingData.UnsignedSigHashes)
		if err == database.ErrTxExists {
			b.L.Debug("tx spend already pending, skipping", "txId", txId)
		} else if err != nil {
			b.L.Debug("failed to add pending transaction", "txId", txId, "error", err)
		} else {
			b.L.Debug("added new pending transaction", "txId", txId)
		}
	}
}

func (b *Bot) CheckSignagures(
	ctx context.Context,
) ([]*database.Transaction, error) {
	// First, pick up any pending transactions that are already fully signed
	// but were never broadcast (e.g., due to a crash after the last signature was applied).
	alreadySigned, err := b.stateDB().GetFullySignedPendingTransactions(ctx)
	if err != nil {
		return nil, err
	}

	allHashes, err := b.stateDB().GetAllPendingSigHashes(ctx)
	if err != nil {
		return nil, err
	}

	newSignagutes, err := b.gql().FetchSignatures(ctx, allHashes)
	if err != nil {
		return nil, err
	}

	fullySignedTxs, err := b.stateDB().UpdateSignatures(ctx, newSignagutes)
	if err != nil {
		return nil, err
	}

	// Merge, deduplicating by TxID
	seen := make(map[string]struct{}, len(fullySignedTxs))
	for _, tx := range fullySignedTxs {
		seen[tx.TxID] = struct{}{}
	}
	for _, tx := range alreadySigned {
		if _, ok := seen[tx.TxID]; !ok {
			fullySignedTxs = append(fullySignedTxs, tx)
		}
	}

	return fullySignedTxs, nil
}

func attachSignatures(signedData *database.Transaction) (*TxRawIdPair, error) {
	var tx wire.MsgTx
	tx.Deserialize(bytes.NewReader(signedData.RawTx))

	for _, inputData := range signedData.Signatures {
		sig := signedData.Signatures[inputData.Index].Signature
		signature := make([]byte, len(sig)+1)
		copy(signature, sig)
		signature[len(sig)] = byte(txscript.SigHashAll)

		branchSelector := []byte{0x01} // primary key path (OP_IF)
		if inputData.IsBackup {
			branchSelector = []byte{} // backup key path (OP_ELSE)
		}
		witness := wire.TxWitness{
			signature[:],
			branchSelector,
			inputData.WitnessScript,
		}

		tx.TxIn[inputData.Index].Witness = witness
	}

	var buf bytes.Buffer
	// serialize is almost the same but with a different protocol version. Not sure if that
	// actually changes the result
	if err := tx.BtcEncode(&buf, wire.ProtocolVersion, wire.WitnessEncoding); err != nil {
		return nil, err
	}

	return &TxRawIdPair{
		RawTx: hex.EncodeToString(buf.Bytes()),
		TxId:  tx.TxID(),
	}, nil
}

// postRetryInterval spaces re-posts of a signed spend Bitcoin refused. A refusal
// that never clears (an input that does not exist, like the shared testnet vault's
// phantom legacy coin, or one already spent by a backup-key spend) was re-posted
// three times every cycle until the sweep was abandoned days later: thousands of
// requests to the same API the bot reads blocks and confirmations from.
const postRetryInterval = 5 * time.Minute

var (
	postFailMu   sync.Mutex
	postFailedAt = map[string]time.Time{}
	postNow      = time.Now
)

// postDue reports whether txId may be posted now: never refused, or refused at
// least postRetryInterval ago.
func postDue(txId string) bool {
	postFailMu.Lock()
	defer postFailMu.Unlock()
	at, ok := postFailedAt[txId]
	return !ok || postNow().Sub(at) >= postRetryInterval
}

func notePostFailed(txId string) {
	postFailMu.Lock()
	defer postFailMu.Unlock()
	postFailedAt[txId] = postNow()
}

func clearPostFailed(txId string) {
	postFailMu.Lock()
	defer postFailMu.Unlock()
	delete(postFailedAt, txId)
	delete(inputsMissing, txId)
}

// inputsMissing remembers spends Bitcoin refused because an input does not exist
// or is already spent. A fee bump cannot help those (BOT-REDRIVE-1).
var inputsMissing = map[string]bool{}

func noteInputsMissing(txId string, err error) {
	if err == nil || !strings.Contains(err.Error(), "missingorspent") {
		return
	}
	postFailMu.Lock()
	defer postFailMu.Unlock()
	inputsMissing[txId] = true
}

func refusedForMissingInputs(txId string) bool {
	postFailMu.Lock()
	defer postFailMu.Unlock()
	return inputsMissing[txId]
}

var (
	unprovableMu     sync.Mutex
	unprovableWarned = map[string]bool{}
)

// warnUnprovableOnce reports whether this is the first time txId was skipped as
// unprovable, so the operator gets one warning per tx rather than one per cycle.
// txCheck is a sent tx's Bitcoin status and the tip height it was read at.
type txCheck struct {
	tip     uint64
	details chain.TxConfirmationDetails
}

// txDetailsAt returns txId's Bitcoin status, read from the chain API at most
// once per tip height (BOT-API-PACE-1). A tx can only confirm, or move, when a
// block arrives, and confirmSpend waits for the contract's depth on top, so a
// status read earlier at the same tip is as good as a new one. When the tip
// could not be read, the last status read is reused, and a tx never read is
// read now.
func (b *Bot) txDetailsAt(txId string, tip uint64, tipKnown bool) (chain.TxConfirmationDetails, error) {
	b.txCheckMu.Lock()
	c, ok := b.txChecks[txId]
	b.txCheckMu.Unlock()
	if ok && (!tipKnown || c.tip == tip) {
		return c.details, nil
	}
	details, err := b.Chain.Client.GetTxDetails(txId)
	if err != nil {
		return details, err
	}
	if tipKnown {
		b.txCheckMu.Lock()
		if b.txChecks == nil {
			b.txChecks = make(map[string]txCheck)
		}
		b.txChecks[txId] = txCheck{tip: tip, details: details}
		b.txCheckMu.Unlock()
	}
	return details, nil
}

// forgetTxChecks drops the remembered status of txs that are no longer sent.
func (b *Bot) forgetTxChecks(sent []database.Transaction) {
	b.txCheckMu.Lock()
	defer b.txCheckMu.Unlock()
	if len(b.txChecks) == 0 {
		return
	}
	keep := make(map[string]bool, len(sent))
	for _, tx := range sent {
		keep[tx.TxID] = true
	}
	for id := range b.txChecks {
		if !keep[id] {
			delete(b.txChecks, id)
		}
	}
}

func warnUnprovableOnce(txId string) bool {
	unprovableMu.Lock()
	defer unprovableMu.Unlock()
	if unprovableWarned[txId] {
		return false
	}
	unprovableWarned[txId] = true
	return true
}
