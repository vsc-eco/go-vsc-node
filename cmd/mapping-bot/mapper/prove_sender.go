package mapper

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	contractinterface "vsc-node/cmd/mapping-bot/contract-interface"
	"vsc-node/cmd/mapping-bot/database"
	"vsc-node/modules/common/params"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// SENDER-REFUND-1 (owner 11-21): a deposit swap that does not complete goes back
// to the address that SENT it, which nobody types. The contract learns it from
// proveSender: the transaction the deposit's first input spends, proven against
// a stored header (THORChain's bifrost reads the same output). The bot sends it
// before its map, so the contract can refund there and pay a swap out on
// Ethereum knowing where a payout that comes back returns; and again after a
// map someone else made first without it, which left the deposit held. Every
// step is best effort: when the proof cannot be made (the previous transaction
// is too large for a call, or older than the contract's header window) the map
// still goes, and the deposit is held for the owner's manual refund.

// senderProofs queues deposits that were mapped without a sender proof.
//
// A proof can fail for a reason that passes: the Bitcoin
// source or the node did not answer, the contract is paused, or the deposit was paid to a
// replaced vault and its coin is not swept yet. A deposit stays until the
// contract holds nothing of it any more, and is asked about more and more seldom.
type senderProofs struct {
	mu   sync.Mutex
	txs  map[string]*wire.MsgTx
	late map[string]lateProof
}

// lateProof is what is known of a queued deposit, by its txid.
type lateProof struct {
	plain bool // no swap: it is only looked at whether it is held
	tries int  // proofs that failed
	waits int  // times its coin was not swept yet
	due   time.Time
	why   string
	in    *MappingInputData // the map that credited or held it
}

const (
	// maxSenderProofs bounds the queue.
	maxSenderProofs = 10_000
	// heldAlarmTries: from this many failed proofs on (more than an hour) a held deposit is
	// a /health issue.
	heldAlarmTries = 3
)

func (s *senderProofs) add(tx *wire.MsgTx) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.txs == nil {
		s.txs = map[string]*wire.MsgTx{}
	}
	if len(s.txs) < maxSenderProofs {
		s.txs[tx.TxID()] = tx
	} else {
		delete(s.late, tx.TxID())
		slog.Error("too many deposits wait for a sender proof; this one is not kept, look at it by hand", "btcTxId", tx.TxID())
	}
}

// addMapped queues a deposit just mapped, to see whether the contract holds it.
func (s *senderProofs) addMapped(tx *wire.MsgTx, in *MappingInputData, swap bool) {
	s.mu.Lock()
	id := tx.TxID()
	l := lateProof{plain: !swap}
	if _, there := s.txs[id]; there {
		l = s.late[id]
	}
	if l.in != nil && in != nil { // one payment, two deposits mapped apart: the second map is for both
		both := *in
		both.Instructions = slices.Compact(slices.Sorted(slices.Values(slices.Concat(l.in.Instructions, in.Instructions))))
		in = &both
	}
	l.in = in
	note(&s.late, id, l)
	s.mu.Unlock()
	s.add(tx)
}

func (s *senderProofs) lateOf(id string) lateProof {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.late[id]
}

func (s *senderProofs) forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.late, id)
}

// failed puts a deposit whose proof failed back for a later try.
func (s *senderProofs) failed(tx *wire.MsgTx, err error) {
	id := tx.TxID()
	l := s.lateOf(id)
	l.why = err.Error()
	switch {
	case strings.Contains(l.why, "not swept yet"): // only a matter of time
		l.waits++ // each try asks the Bitcoin source for a whole block, so not every hour
		l.due = time.Now().Add(mapRetryBackoff(l.waits))
	case errors.Is(err, errSenderProofTooLarge): // never: until somebody releases it
		l.tries, l.due = heldAlarmTries, time.Now().Add(24*time.Hour)
	default:
		if l.tries++; l.tries > 1 { // the second try is the next block's
			l.due = time.Now().Add(mapRetryBackoff(l.tries - 1))
		}
	}
	s.mu.Lock()
	note(&s.late, id, l)
	s.mu.Unlock()
	s.add(tx)
}

// HeldDeposits lists, for /health, the held deposits whose sender could not be proven
// (a coin older than the headers the contract keeps, or a too large payment). Only
// a person can release those.
func (b *Bot) HeldDeposits() []string {
	s := &b.pendingSenders
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for id, l := range s.late {
		if l.tries >= heldAlarmTries {
			out = append(out, fmt.Sprintf("deposit %s is held and its sender could not be proven (%s): release it by hand (releaseHold)", id, l.why))
		}
	}
	sort.Strings(out)
	if n := len(out); n > 20 {
		out = append(out[:20:20], fmt.Sprintf("and %d more held deposits", n-20))
	}
	return out
}

func (s *senderProofs) take() []*wire.MsgTx {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*wire.MsgTx, 0, len(s.txs))
	for id, tx := range s.txs {
		out = append(out, tx)
		delete(s.txs, id)
	}
	return out
}

// isSwapInstruction reports whether an instruction is a deposit swap.
func isSwapInstruction(instruction string) bool {
	q, err := url.ParseQuery(instruction) // as the contract reads it: swap%5Fto is one too
	return err == nil && q.Has("swap_to")
}

type proveSenderPayload struct {
	DepositTxB64 string               `json:"deposit_tx_b64"`
	Sender       *VerificationRequest `json:"sender"`
}

var errSenderProofTooLarge = errors.New("the sender proof is larger than a contract call allows")

// buildProveSenderPayload proves deposit's sender: the previous transaction of
// its first input, with its merkle proof. It also returns that output's address.
func (b *Bot) buildProveSenderPayload(deposit *wire.MsgTx) (json.RawMessage, string, error) {
	if len(deposit.TxIn) == 0 {
		return nil, "", errors.New("deposit has no inputs")
	}
	in := deposit.TxIn[0].PreviousOutPoint
	details, err := b.Chain.Client.GetTxDetails(in.Hash.String())
	if err != nil {
		return nil, "", fmt.Errorf("previous tx %s: %w", in.Hash, err)
	}
	if !details.Confirmed {
		return nil, "", fmt.Errorf("previous tx %s is not confirmed", in.Hash)
	}
	rawBlock, err := b.Chain.Client.GetRawBlock(details.BlockHash)
	if err != nil {
		return nil, "", fmt.Errorf("block %s: %w", details.BlockHash, err)
	}
	var block wire.MsgBlock
	if err := block.Deserialize(bytes.NewReader(rawBlock)); err != nil {
		return nil, "", fmt.Errorf("block %s: %w", details.BlockHash, err)
	}
	idx := int(details.TxIndex)
	if idx >= len(block.Transactions) || block.Transactions[idx].TxHash() != in.Hash {
		return nil, "", fmt.Errorf("previous tx %s is not at index %d of block %s", in.Hash, idx, details.BlockHash)
	}
	prev := block.Transactions[idx]
	if int(in.Index) >= len(prev.TxOut) {
		return nil, "", fmt.Errorf("previous tx %s has no output %d", in.Hash, in.Index)
	}
	proof, err := generateMerkleProof(&block, idx)
	if err != nil {
		return nil, "", err
	}
	var prevBuf, depBuf bytes.Buffer
	if err := prev.SerializeNoWitness(&prevBuf); err != nil {
		return nil, "", err
	}
	if err := deposit.SerializeNoWitness(&depBuf); err != nil {
		return nil, "", err
	}
	p := proveSenderPayload{
		DepositTxB64: base64.StdEncoding.EncodeToString(depBuf.Bytes()),
		Sender: &VerificationRequest{
			BlockHeight:    details.BlockHeight,
			RawTxB64:       base64.StdEncoding.EncodeToString(prevBuf.Bytes()),
			MerkleProofHex: proof,
			TxIndex:        uint64(idx),
		},
	}
	if payloadNodeSize(p) > params.MAX_CONTRACT_PAYLOAD_SIZE {
		return nil, "", errSenderProofTooLarge
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, "", err
	}
	sender := ""
	if _, addrs, _, err := txscript.ExtractPkScriptAddrs(prev.TxOut[in.Index].PkScript, b.ChainParams); err == nil && len(addrs) == 1 {
		sender = addrs[0].EncodeAddress()
	}
	return raw, sender, nil
}

// proveSender submits deposit's sender proof and watches the sending address
// for its refund. Errors are logged by the caller; nothing depends on it.
// errProveSenderRcReserve: the proof was not sent because the bot's RC is below
// its reserve (row 96d); the caller keeps the deposit for a later block.
var errProveSenderRcReserve = errors.New("sender proof waits for RC")

func (b *Bot) proveSender(ctx context.Context, deposit *wire.MsgTx) error {
	payload, sender, err := b.buildProveSenderPayload(deposit)
	if err != nil {
		return err
	}
	// Dry run first: a proof the contract refuses (a vault-owned output, a header
	// outside its window) is not broadcast and costs no RC.
	if sim, err := b.gql().SimulateContractCall(ctx, b.botEthDID.String(), b.BotConfig.ContractId(), "proveSender", string(payload), simulateRcCap); err == nil && !sim.Success && sim.Err != "gas_limit_hit" {
		return fmt.Errorf("the contract refuses the sender proof: %s %s", sim.Err, sim.ErrMsg)
	}
	// PROVESENDER-RC-GRIEF-1 (row 96d): any swap deposit makes the bot pay for
	// up to two sender proofs, so crafted deposits could spend the RC that
	// confirmSpend and the rotation steps need. Like the EVM keeper
	// (sendHomeRcReserve), the proof waits while the bot holds less than its
	// reserve; it is retried on a later block (the refund stays held, never lost).
	if available, known, rcErr := b.gql().FetchAccountRC(ctx, b.botEthDID.String()); rcErr == nil && known && available < int64(aboveCapReserve) {
		return fmt.Errorf("%w: the bot holds %d RC, below its %d reserve", errProveSenderRcReserve, available, aboveCapReserve)
	}
	if _, err := b.callWithRetry(ctx, payload, "proveSender", broadcastRetryAttempts); err != nil {
		return err
	}
	if sender != "" {
		b.watchRefundAddress(sender)
	}
	b.L.Info("deposit sender proven", "btcTxId", deposit.TxID(), "sender", sender)
	return nil
}

// heldFor reports what the contract holds outputs of a deposit for: its sender's proof
// ("sph-<txid>:<vout>"), or, paid to a replaced vault, the sweep of its coin ("rh-" alone,
// no "sph-"): after that the same map again credits it.
func (b *Bot) heldFor(ctx context.Context, txid string, outs int) (sender, sweep bool, err error) {
	keys := make([]string, 0, 2*outs)
	for i := range outs {
		op := txid + ":" + strconv.Itoa(i)
		keys = append(keys, contractinterface.SenderPendingPrefix+op, contractinterface.RefundHoldPrefix+op)
	}
	st, err := b.fetchStateHex(ctx, keys)
	if err != nil {
		return false, false, err
	}
	for i := 0; i < len(keys); i += 2 {
		if len(st[keys[i]]) > 0 {
			sender = true
		} else if len(st[keys[i+1]]) > 0 {
			sweep = true
		}
	}
	return sender, sweep, nil
}

// proveHeldSenders proves the senders of swap deposits mapped (by anyone)
// without one, whose refunds are held until then.
//
// On a time budget, like sendHomeRefunds: a call the node loses
// has no final status, and the block loop waits for this pass.
// What is left waits for the next block.
func (b *Bot) proveHeldSenders(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, sendHomePassBudget)
	defer cancel()
	if !b.provesSenders() {
		return
	}
	txs := b.pendingSenders.take()
	late := make(map[*wire.MsgTx]lateProof, len(txs))
	for _, tx := range txs {
		late[tx] = b.pendingSenders.lateOf(tx.TxID())
	}
	sort.Slice(txs, func(i, j int) bool { return late[txs[i]].tries < late[txs[j]].tries }) // hopeless ones last
	for _, tx := range txs {
		if ctx.Err() != nil || time.Now().Before(late[tx].due) {
			b.pendingSenders.add(tx)
			continue
		}
		held, sweep, err := b.heldFor(ctx, tx.TxID(), len(tx.TxOut))
		if in := late[tx].in; err == nil && sweep && in != nil { // RetryFailedMaps maps it again
			id := database.MapWaits + tx.TxID()
			if _, gerr := b.failedTxDB().GetOne(ctx, id); gerr != nil { // on record already: its hour goes on, also across restarts
				var payload json.RawMessage
				if payload, err = json.Marshal(in); err == nil {
					err = b.recordFailedTx(ctx, id, "map", payload)
				}
			}
		}
		if err != nil {
			b.L.Warn("could not look after a deposit the contract may hold; tried again at the next block", "btcTxId", tx.TxID(), "err", err)
			b.pendingSenders.add(tx)
			continue
		}
		if !held { // proven already: a refund goes to the sender
			if l := late[tx]; !l.plain || l.why != "" { // a plain one was never held
				_, sender, err := b.buildProveSenderPayload(tx)
				if err != nil && !errors.Is(err, errSenderProofTooLarge) {
					b.L.Warn("the sender of a credited deposit cannot be read; tried again at the next block", "btcTxId", tx.TxID(), "err", err)
					b.pendingSenders.add(tx)
					continue
				}
				if sender != "" {
					b.watchRefundAddress(sender)
				}
			}
			b.pendingSenders.forget(tx.TxID())
			continue
		}
		if err := b.proveSender(ctx, tx); err != nil {
			if errors.Is(err, errProveSenderRcReserve) || ctx.Err() != nil {
				b.L.Warn("a held deposit's sender proof waits for a later block: the bot's RC is below its reserve, or this pass ran out of time", "btcTxId", tx.TxID(), "err", err)
				b.pendingSenders.add(tx)
				continue
			}
			b.L.Error("a held deposit's sender could not be proven; tried again later, or release it by hand",
				"btcTxId", tx.TxID(), "err", err)
			b.pendingSenders.failed(tx, err)
			continue
		}
		b.pendingSenders.forget(tx.TxID())
	}
}

// proveSenderBeforeMap proves a swap deposit's sender just before its map, so
// the contract refunds there (and can pay the swap out on Ethereum). Best effort.
func (b *Bot) proveSenderBeforeMap(ctx context.Context, in *MappingInputData) {
	// Only the BTC mapping contract has proveSender (the LTC/DASH/DOGE/BCH ones
	// are not on mainnet and refund only to hive: or hold).
	if !b.provesSenders() {
		return
	}
	swap := false
	for _, instr := range in.Instructions {
		if isSwapInstruction(instr) {
			swap = true
		}
	}
	if !swap || in.TxData == nil {
		return
	}
	tx, err := decodeMapTx(in.TxData)
	if err != nil {
		b.L.Warn("could not read a deposit for its sender proof; mapping it without one", "err", err)
		return
	}
	if err := b.proveSender(ctx, tx); err != nil {
		b.L.Warn("deposit sender not proven; a refund of it is held until it is (or for a manual refund)",
			"btcTxId", tx.TxID(), "err", err)
		b.pendingSenders.add(tx)
	}
}

// mapped notes what may still be to do for a deposit that was just credited: its address
// was used, a failed swap's refund goes home, and what the contract held (a swap without a
// proven sender, a payment to a replaced vault) needs its sender proven.
func (b *Bot) mapped(ctx context.Context, in *MappingInputData) {
	b.recordDeposits(ctx, in.Instructions)
	b.watchRefunds(in.Instructions)
	if in.TxData == nil || AddressRefundParams(b.Chain) == nil {
		return
	}
	if tx, err := decodeMapTx(in.TxData); err == nil {
		b.pendingSenders.addMapped(tx, in, false)
	}
}

// decodeMapTx is the deposit transaction of a map proof (hex or base64).
func decodeMapTx(td *VerificationRequest) (*wire.MsgTx, error) {
	var raw []byte
	var err error
	if td.RawTxB64 != "" {
		raw, err = base64.StdEncoding.DecodeString(td.RawTxB64)
	} else {
		raw, err = hex.DecodeString(td.RawTxHex)
	}
	if err != nil {
		return nil, err
	}
	var tx wire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(raw)); err != nil {
		return nil, err
	}
	return &tx, nil
}

// senderProofProbe caches whether the deployed contract takes proveSender.
type senderProofProbe struct {
	mu      sync.Mutex
	ok      bool
	checked time.Time
}

// senderProbeEvery is how often a contract without proveSender is asked again.
const senderProbeEvery = 10 * time.Minute

// provesSenders reports whether this bot's contract takes sender proofs: the
// BTC chain, and the deployed contract has proveSender (a dry run with no
// proof answers "proveSender needs ..."; a contract from before it has no
// such action). Until then the old instruction rules stay (refund_to needed),
// so a bot deployed before the contract cannot relax them.
func (b *Bot) provesSenders() bool {
	if b.Chain == nil || !strings.EqualFold(b.Chain.Name, "btc") {
		return false
	}
	p := &b.senderProbe
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ok || (!p.checked.IsZero() && time.Since(p.checked) < senderProbeEvery) {
		return p.ok
	}
	p.checked = time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	sim, err := b.gql().SimulateContractCall(ctx, b.botEthDID.String(), b.BotConfig.ContractId(), "proveSender", "{}", simulateRcCap)
	p.ok = err == nil && strings.Contains(sim.ErrMsg, "proveSender needs")
	if !p.ok {
		b.L.Info("BTC contract has no proveSender yet: refund_to stays required", "err", err, "reason", sim.ErrMsg)
	}
	return p.ok
}

// ProvesSenders is provesSenders for the HTTP server's instruction check.
func (b *Bot) ProvesSenders() bool { return b.provesSenders() }
