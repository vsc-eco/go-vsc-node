package mapper

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"vsc-node/cmd/mapping-bot/database"
	"vsc-node/modules/common/params"

	"github.com/btcsuite/btcd/wire"
)

// pausedSeen latches the paused state the map loop last reported, so a pause is
// logged once, not every block.
var (
	pausedMu   sync.Mutex
	pausedSeen bool
)

// notePaused records the contract's pause flag and reports whether it just became
// paused (true only on the transition, for a single warning).
func notePaused(paused bool) bool {
	pausedMu.Lock()
	defer pausedMu.Unlock()
	was := pausedSeen
	pausedSeen = paused
	return paused && !was
}

// dropHeightDiff is set per-chain via ChainConfig.DropHeightDiff

// HandleMap processes a single block for mapping transactions.
// Returns true if the block was processed, false if skipped (e.g., contract not ready).
func (b *Bot) HandleMap(
	blockBytes []byte,
	blockHeight uint64,
) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	lastContractHeightStr, err := b.gql().FetchLastHeight(ctx)
	if err != nil {
		b.L.Error("error fetching contract's last block height", "err", err)
		return false
	}
	lastContractHeight, err := strconv.ParseUint(lastContractHeightStr, 10, 32)
	if err != nil {
		b.L.Error("response received for last contract height is not an integer", "value", lastContractHeightStr)
		return false
	}

	if lastContractHeight < b.contractHeightNeededToAct(blockHeight) {
		b.L.Info("delaying processing, block not yet deep enough in the contract",
			"blockHeight", blockHeight, "contractHeight", lastContractHeight,
			"confirmationsRequired", b.Chain.ConfirmationsRequired,
			"standbyDelayBlocks", b.standbyDelay())
		return false
	}

	// BOT-PAUSE-1: while the owner has paused the contract, every map is refused on
	// chain, and a map refused on chain is final for its proof (recorded for /retry,
	// block advanced below), so a deposit seen during a pause would stay uncredited
	// until an operator retried it by hand. Hold the block instead and map it after
	// the unpause. A flag that cannot be read holds the block too, like the height
	// read above.
	if paused, err := b.gql().FetchPaused(ctx); err != nil {
		b.L.Error("cannot read the contract's pause flag; block kept for retry", "err", err, "blockHeight", blockHeight)
		return false
	} else if paused {
		if notePaused(true) {
			b.L.Warn("contract is paused: deposits are held and mapped after the unpause", "blockHeight", blockHeight)
		}
		return false
	}
	notePaused(false)

	foundTxs, err := b.ParseBlock(ctx, blockBytes, blockHeight)
	if err != nil {
		b.L.Error("error parsing block", "err", err)
		return false
	}

	jsonMessages := make([]json.RawMessage, len(foundTxs))
	for i, tx := range foundTxs {
		jsonBytes, err := json.Marshal(tx)
		if err != nil {
			b.L.Error("could not marshal transaction", "blockHeight", tx.TxData.BlockHeight, "txIndex", tx.TxData.TxIndex)
			return false
		}
		jsonMessages[i] = json.RawMessage(jsonBytes)
	}
	// BOT-MAP-SKIP-1 (testnet 2026-10-06): a map that failed before landing (RC
	// pre-flight, network, node) used to be logged and the block skipped for good,
	// so that deposit was never credited. Keep the block and retry it next cycle.
	// A map the contract REFUSED on chain (ErrTxFailed) is final for this proof and
	// already recorded for /retry, so it does not hold the block. Re-sending a map
	// that did land is refused by the contract (the deposit is already observed).
	//
	// One pre-landing refusal is final too: the node takes no L2 tx above its size
	// limit (transaction-pool MAX_TX_SIZE, 16,384 bytes), and a map carries the whole
	// deposit tx, so a deposit inside a large Bitcoin tx (an exchange's batched
	// withdrawal) can never be mapped. Holding its block would stall every later
	// deposit behind it; it is recorded for the operator instead.
	//
	// While a block is held for one deposit, one that was refused for
	// good is not sent again; and a map the bot cannot pay
	// just now, though it could an ordinary one, waits on record (RetryFailedMaps), not
	// in front of everybody else's deposits.
	retryBlock := false
	for i, tx := range jsonMessages {
		if b.mapDone[string(tx)] {
			continue
		}
		// MAP-SIZE-1: a map over the node's contract-payload cap even in the compact
		// form fails on chain; record it for the operator, as an oversize L2 tx, and
		// do not hold the block or spend RC on it.
		if n := mapPayloadNodeSize(foundTxs[i]); n > params.MAX_CONTRACT_PAYLOAD_SIZE {
			btcTxId := txIDFromTxData(foundTxs[i].TxData)
			b.L.Error("deposit tx is too large for a map call even without its witness; recorded for the operator",
				"btcTxId", btcTxId, "blockHeight", blockHeight, "payloadBytes", n, "limit", params.MAX_CONTRACT_PAYLOAD_SIZE)
			b.recordFailedTx(ctx, database.MapTooLarge+btcTxId, "map", tx)
			continue
		}
		b.proveSenderBeforeMap(ctx, foundTxs[i])
		if _, err := b.callWithRetry(ctx, tx, "map", broadcastRetryAttempts); err == nil {
			b.mapped(ctx, foundTxs[i])
		} else {
			b.L.Error("map call failed", "err", err)
			switch {
			case errors.Is(err, ErrTxFailed):
				if b.mapDone == nil {
					b.mapDone = map[string]bool{}
				}
				b.mapDone[string(tx)] = true
			case errors.Is(err, errRcShortForMap):
				if rerr := b.failedTxDB().RecordFailed(ctx, database.MapWaits+txIDFromTxData(foundTxs[i].TxData), "map", tx); rerr != nil {
					b.L.Error("could not put a waiting map on record; block kept for retry", "err", rerr)
					retryBlock = true
				}
			case isTooBigForPool(err):
				btcTxId := txIDFromTxData(foundTxs[i].TxData)
				b.L.Error("deposit tx is too large for a map call and cannot be credited; recorded for the operator",
					"btcTxId", btcTxId, "blockHeight", blockHeight, "error", err)
				b.recordFailedTx(ctx, database.MapTooLarge+btcTxId, "map", tx)
			default:
				retryBlock = true
			}
		}
	}
	if retryBlock {
		b.L.Warn("a map did not land for a transient reason; block kept for retry", "blockHeight", blockHeight)
		return false
	}

	advanced, err := b.stateDB().AdvanceBlockHeightIfCurrent(ctx, blockHeight, blockHeight+1)
	if err != nil {
		b.L.Error("error advancing last block height", "err", err, "blockHeight", blockHeight)
		return false
	}
	if !advanced {
		// Another bot instance likely advanced the height first.
		b.L.Info("block height already advanced by another instance", "blockHeight", blockHeight)
	}

	b.setLastBlock(blockHeight)
	b.mapDone = nil
	// After the cursor moved, on its own budget: the senders of swap deposits
	// mapped without one (prove_sender.go), then refunds to Bitcoin addresses go
	// back on Bitcoin (send_home.go).
	b.proveHeldSenders(context.Background())
	b.sendHomeRefunds(context.Background())
	return true
}

// historyLook marks the context of a look through an address's history.
type historyLook struct{}

// HandleExistingTxs checks for existing txs for newly registered addresses.
// This is a best-effort scan — the main loop's block-by-block processing
// is the primary detection mechanism. The lookback window is chain-specific
// (b.Chain.HistoricalTxLookback). looked: everything could be read.
func (b *Bot) HandleExistingTxs(chainAddress string) (looked bool) {
	b.L.Debug("checking existing txs for new address", "address", chainAddress)
	look := context.WithValue(context.Background(), historyLook{}, true)
	ctx, cancel := context.WithTimeout(look, 5*time.Minute)
	defer cancel()

	tipHeight, err := b.Chain.Client.GetTipHeight()
	if err != nil {
		b.L.Error("failed to fetch chain tip height for historical tx scan", "err", err)
		return false
	}
	lookback := b.Chain.HistoricalTxLookback
	var minHeight uint64
	if tipHeight >= lookback {
		minHeight = tipHeight - lookback
	}

	entries, err := b.Chain.Client.GetAddressTxs(chainAddress)
	if err != nil {
		b.L.Error("failed to fetch address tx history", "address", chainAddress, "err", err)
		return false
	}
	looked = true
	if len(entries) == 0 {
		return
	}

	// BOT-MAP-DEPTH-1, in the one map path that never had it. HandleMap waits for
	// the contract to hold a deposit's block deeply enough and the confirmSpend
	// pass does the same, but this scan mapped the moment it found a deposit. The
	// contract measures depth as tip - minedHeight and refuses anything shallower,
	// and a refused map is charged, so a standby that pulls instructions from a
	// peer could burn RC on every deposit only a block or two old (testnet
	// 2026-12-20: 2,930 RC on a deposit mined in the chain tip itself).
	//
	// Skipping a shallow block is safe: it is at or above the bot's own height,
	// because the main loop only advances past a block it mapped and that required
	// this same depth, so the main loop still reaches it. Below the prune floor
	// the header is gone for good and no map can ever verify it (the alarm in
	// failed_map_retry.go says so), and there the skip saves a guaranteed failure.
	//
	// A read that fails gates nothing, as everywhere else here: a historical
	// deposit behind the bot's height has no second path to being credited, and
	// losing it would be worse than paying for one refused map.
	var contractHeight uint64
	depthKnown := false
	if hs, herr := b.gql().FetchLastHeight(ctx); herr != nil {
		b.L.Warn("historical tx scan: contract height unreadable; mapping without the depth gate", "err", herr)
	} else if h, perr := strconv.ParseUint(hs, 10, 64); perr != nil {
		b.L.Warn("historical tx scan: contract height is not a number; mapping without the depth gate", "value", hs)
	} else {
		contractHeight, depthKnown = h, true
	}
	pruneFloor, pruneFloorSet, pferr := b.gql().FetchPruneFloor(ctx)
	if pferr != nil {
		pruneFloorSet = false
		b.L.Warn("historical tx scan: contract prune floor unreadable; no block is judged unprovable", "err", pferr)
	}

	blockTxIDs := make(map[string]map[string]uint64)
	for _, entry := range entries {
		if !entry.Confirmed {
			continue
		}

		details, err := b.Chain.Client.GetTxDetails(entry.TxID)
		if err != nil {
			b.L.Warn("failed to fetch tx confirmation details", "txid", entry.TxID, "err", err)
			looked = false
			continue
		}
		if !details.Confirmed || details.BlockHash == "" {
			continue
		}
		if details.BlockHeight < minHeight {
			continue
		}
		if _, ok := blockTxIDs[details.BlockHash]; !ok {
			blockTxIDs[details.BlockHash] = make(map[string]uint64)
		}
		blockTxIDs[details.BlockHash][entry.TxID] = details.BlockHeight
	}

	for blockHash, wantedTxIDs := range blockTxIDs {
		ctx, cancel := context.WithTimeout(look, 5*time.Minute) // each block its own
		defer cancel()
		var blockHeight uint64
		for _, h := range wantedTxIDs {
			blockHeight = h
			break
		}
		if depositUnprovable(blockHeight, pruneFloor, pruneFloorSet) {
			b.L.Warn("historical tx scan: block is below the contract's prune floor, so no map for it can be verified; skipped",
				"blockHash", blockHash, "blockHeight", blockHeight, "pruneFloor", pruneFloor)
			continue
		}
		if depthKnown && contractHeight < b.contractHeightNeededToAct(blockHeight) {
			b.L.Info("historical tx scan: block not yet deep enough in the contract; left to the main loop",
				"blockHeight", blockHeight, "contractHeight", contractHeight,
				"confirmationsRequired", b.Chain.ConfirmationsRequired,
				"standbyDelayBlocks", b.standbyDelay())
			continue
		}
		blockBytes, err := b.Chain.Client.GetRawBlock(blockHash)
		if err != nil {
			b.L.Warn("failed to fetch raw block for historical tx scan", "blockHash", blockHash, "err", err)
			looked = false
			continue
		}
		foundTxs, err := b.ParseBlock(ctx, blockBytes, blockHeight)
		if err != nil {
			b.L.Warn("failed to parse historical block", "blockHash", blockHash, "height", blockHeight, "err", err)
			looked = false
			continue
		}

		// Only map historical txs that were present in the address history.
		for _, tx := range foundTxs {
			txID := txIDFromTxData(tx.TxData)
			if _, ok := wantedTxIDs[txID]; !ok {
				continue
			}

			jsonBytes, err := json.Marshal(tx)
			if err != nil {
				b.L.Warn("could not marshal historical transaction", "err", err)
				continue
			}
			err = errors.New(errContractPausedText)
			if paused, _ := b.gql().FetchPaused(ctx); !paused { // in a pause a map is refused and paid for: it waits on record
				b.proveSenderBeforeMap(ctx, tx)
				_, err = b.callWithRetry(ctx, json.RawMessage(jsonBytes), "map", broadcastRetryAttempts)
			}
			if err != nil {
				b.L.Error("historical map call failed", "err", err)
				if !errors.Is(err, ErrTxFailed) { // no block brings it again, so it waits on record
					id := database.MapWaits + txID
					if isTooBigForPool(err) {
						id = database.MapTooLarge + txID
					}
					rctx, rcancel := context.WithTimeout(context.Background(), 30*time.Second)
					_ = b.recordFailedTx(rctx, id, "map", jsonBytes)
					rcancel()
				}
			} else {
				b.mapped(ctx, tx)
			}
		}
	}
	b.sendHomeRefunds(context.Background())
	return looked
}

func txIDFromRawTxHex(rawTxHex string) string {
	rawTx, err := hex.DecodeString(rawTxHex)
	if err != nil {
		return ""
	}
	return txIDFromRawTx(rawTx)
}

// txIDFromTxData is the deposit's txid from either encoding (MAP-SIZE-1).
func txIDFromTxData(td *VerificationRequest) string {
	if td == nil {
		return ""
	}
	if td.RawTxB64 != "" {
		rawTx, err := base64.StdEncoding.DecodeString(td.RawTxB64)
		if err != nil {
			return ""
		}
		return txIDFromRawTx(rawTx)
	}
	return txIDFromRawTxHex(td.RawTxHex)
}

func txIDFromRawTx(rawTx []byte) string {
	var tx wire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(rawTx)); err != nil {
		return ""
	}
	return tx.TxID()
}

// isTooBigForPool reports an L2 tx above the transaction-pool size limit, from EITHER
// source (P2): the bot's own pre-flight (errTxTooLarge, caught before submit) or the
// node's refusal (transaction-pool.go: "transaction size too big N > MAX_TX_SIZE").
// An oversize map deposit (e.g. inside an exchange's batched withdrawal) can never be
// credited, so the map handler must recognise both and record it for the operator rather
// than hold the deposit's block forever.
func isTooBigForPool(err error) bool {
	return err != nil && (errors.Is(err, errTxTooLarge) || strings.Contains(err.Error(), "transaction size too big"))
}

// contractHeightNeededFor is the contract header height at which a deposit or
// spend mined in block h is deep enough for the contract to act on it.
//
// BOT-MAP-DEPTH-1 (testnet 2026-10-06): the bot mapped a block as soon as the
// contract held it (depth 0), the v2 contract refused the deposit as "not
// confirmed deeply enough yet", and the bot moved on to the next block anyway,
// so the deposit was never credited. Waiting for the depth makes the one attempt
// the bot makes per block land. Same rule for confirmSpend (BOT-CONF-1).
//
// The contract measures depth as tip - minedHeight (requireConfirmationDepth), so
// it acts once tip >= minedHeight + MinConfirmations. Waiting one block less was
// refused on testnet ("block 5156755 sits 1 below a tip of 5156756, and 2 is
// required") and cost a failed call per spend.
func (b *Bot) contractHeightNeededFor(h uint64) uint64 {
	if b.Chain == nil {
		return h
	}
	return h + b.Chain.ConfirmationsRequired
}

// standbyDelay is this instance's StandbyDelayBlocks, 0 when unconfigured.
func (b *Bot) standbyDelay() uint64 {
	if b.BotConfig == nil {
		return 0
	}
	return b.BotConfig.StandbyDelayBlocks()
}

// contractHeightNeededToAct is contractHeightNeededFor plus this instance's
// StandbyDelayBlocks: the contract height at which THIS bot acts on block h.
//
// BOT-STANDBY-2: the delay used to be counted from the CHAIN TIP, in main.go,
// while every action waits on the CONTRACT height. The contract's headers come
// from the chain, so its height can never exceed the tip: once
// contractHeight >= h + ConfirmationsRequired the tip is already past
// h + ConfirmationsRequired too, and any delay at or below ConfirmationsRequired
// (4 on mainnet, 2 on testnet - and the README recommended 1) was satisfied
// before the depth gate ever opened. The standby then acted in the same moment as
// the primary and paid RC racing it. Measured on testnet 2026-12-20: a standby
// configured with StandbyDelayBlocks 1 logged ZERO holds and 165 depth waits.
//
// Counting the delay in contract depth instead makes the order deterministic: the
// primary acts at h + ConfirmationsRequired, a standby at 1 acts a full block
// later, by which time it finds the deposit observed (ParseBlock) or the spend
// settled and submits nothing at all. Two standbys want different numbers (1, 2).
//
// The vault-rotation driver keeps the plain depth: those ops are owner-only, so
// at most one instance can run them and there is no race to lose.
func (b *Bot) contractHeightNeededToAct(h uint64) uint64 {
	needed := b.contractHeightNeededFor(h)
	if b.BotConfig == nil {
		return needed
	}
	return needed + b.BotConfig.StandbyDelayBlocks()
}
