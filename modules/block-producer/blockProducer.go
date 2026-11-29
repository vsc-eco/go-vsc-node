package blockproducer

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"vsc-node/lib/datalayer"
	"vsc-node/lib/dids"
	"vsc-node/lib/hive"
	"vsc-node/lib/vsclog"
	a "vsc-node/modules/aggregate"
	"vsc-node/modules/common"
	"vsc-node/modules/common/consensusversion"
	"vsc-node/modules/common/params"
	systemconfig "vsc-node/modules/common/system-config"
	"vsc-node/modules/db/vsc/contracts"
	"vsc-node/modules/db/vsc/elections"
	"vsc-node/modules/db/vsc/nonces"
	"vsc-node/modules/db/vsc/transactions"
	vscBlocks "vsc-node/modules/db/vsc/vsc_blocks"
	blockconsumer "vsc-node/modules/hive/block-consumer"
	safetyslash "vsc-node/modules/incentive-pendulum/safety_slash"
	ledgerSystem "vsc-node/modules/ledger-system"
	libp2p "vsc-node/modules/p2p"
	"vsc-node/modules/p2p/admission"
	rcSystem "vsc-node/modules/rc-system"
	stateEngine "vsc-node/modules/state-processing"
	transactionpool "vsc-node/modules/transaction-pool"

	"github.com/chebyrash/promise"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multicodec"
	blsu "github.com/protolambda/bls12-381-util"
	"github.com/vsc-eco/hivego"
)

var CONSENSUS_SPECS = common.CONSENSUS_SPECS

// dsOnceFired is TEST-ONLY (devnet): when VSC_DOUBLE_SIGN_ONCE=1 the malicious
// node double-signs exactly ONE slot, then behaves — exercises the bounded
// single-incident slash. Package-level so it persists across ProduceBlock calls.
var dsOnceFired atomic.Bool

var vlog = vsclog.Module("bp")

type BlockProducer struct {
	a.Plugin

	config       common.IdentityConfig
	sconf        systemconfig.SystemConfig
	StateEngine  *stateEngine.StateEngine
	VscBlocks    vscBlocks.VscBlocks
	hiveConsumer *blockconsumer.HiveConsumer
	HiveCreator  hive.HiveTransactionCreator
	Datalayer    *datalayer.DataLayer
	TxDb         transactions.Transactions
	rcSystem     *rcSystem.RcSystem
	nonceDb      nonces.Nonces

	p2p     *libp2p.P2PServer
	service libp2p.PubSubService[p2pMessage]

	sigMu        sync.RWMutex
	sigChannels  map[uint64]chan sigMsg
	blockSigning *signingInfo
	bh           atomic.Uint64

	electionsDb elections.Elections

	// memberPeers binds pubsub authors to election accounts for the block
	// topic's flood guard (p2p.go ValidateMessage). Rebuilt on BlockTick.
	memberPeers admission.PeerAccounts
	// memberPeersAt is the height memberPeers was last rebuilt at.
	memberPeersAt atomic.Uint64
	// memberPeersMark is StateEngine.ElectionsStoredMark at that rebuild.
	memberPeersMark atomic.Uint64
	// producing: a produceAfterProcessed run is in flight.
	producing atomic.Bool

	// startupHead is the chain head observed at the first BlockTick of this
	// process (0 until set). It is the crash/replay floor for block production:
	// this process only produces slots strictly above it. A previous process
	// could only have attempted slots <= its head at crash <= startupHead (Hive
	// head is monotonic), so refusing slots <= startupHead guarantees a restart
	// never re-composes (with a changed mempool, hence a different CID) a slot it
	// may already have broadcast — which the on-chain double-sign detector would
	// slash. Replayed slots are simply handed off to the next leader. In-memory
	// only: re-derived every start, and BlockTick is synchronous so no lock is
	// needed.
	startupHead uint64

	// strikes: pool transactions this node's unsigned proposals carried
	// (LOAD-GOSSIP-1, proposal_strikes.go).
	strikes proposalStrikes

	// PendingGovOps is the witness-local pool that governance (the gateway
	// multisig via an L1 vsc.safety_slash_reverse op) / RPC
	// handlers populate with vsc.safety_slash_reverse payloads. Drained
	// during GenerateBlock for slots this node leads. Defaults to an empty
	// MemoryPendingGovernanceOps in New(); deployments may swap in a
	// persistent implementation later without changing the caller
	// surface. Safe for concurrent submission and drain.
	PendingGovOps safetyslash.PendingGovernanceOps

	_started bool
}

type signingInfo struct {
	cid        cid.Cid
	slotHeight uint64
	circuit    *dids.PartialBlsCircuit
}

func (bp *BlockProducer) BlockTick(bh uint64, headHeight *uint64) {
	if !bp._started {
		return
	}
	bp.bh.Store(bh)
	bp.refreshMemberPeers(bh)
	if headHeight == nil {
		vlog.Warn("HeadHeight is nil")
		return
	}
	if bh < *headHeight-40 {
		return
	}

	// Crash/replay double-sign guard: only produce slots this process first
	// reached live. See liveProductionAllowed.
	if !bp.liveProductionAllowed(bh, *headHeight) {
		return
	}

	slotInfo := stateEngine.CalculateSlotInfo(bh)

	schedule := bp.StateEngine.GetSchedule(slotInfo.StartHeight)

	//Select current slot as per consensus algorithm
	var witnessSlot *stateEngine.WitnessSlot
	for _, slot := range schedule {
		if slot.SlotHeight == slotInfo.StartHeight {
			witnessSlot = &slot
			break
		}
	}

	if witnessSlot != nil {
		if witnessSlot.Account == bp.config.Get().HiveUsername && bh%CONSENSUS_SPECS.SlotLength == 0 {
			bp.produceAfterProcessed(witnessSlot.SlotHeight)
		}
	}
}

// liveProductionAllowed records the chain head seen at the first valid tick of
// this process and reports whether bh is a slot first reached live this run
// (bh > startupHead). Because Hive head is monotonic, any slot a previous
// process could have attempted is <= the head at its crash <= startupHead, so
// refusing bh <= startupHead guarantees a restart never re-composes (and thus
// double-signs) a slot it may already have broadcast — the slot is handed off to
// the next leader instead. ProduceBlock is the only broadcaster and is reachable
// only from BlockTick, which is synchronous, so no lock is needed and this guard
// fully covers the (only) re-production path: restart/replay.
func (bp *BlockProducer) liveProductionAllowed(bh uint64, headHeight uint64) bool {
	if bp.startupHead == 0 && headHeight > 0 {
		bp.startupHead = headHeight
	}
	return bp.startupHead != 0 && bh > bp.startupHead
}

// noteUnsignedProposal gives the pool transactions of this node's proposal for
// slotHeight a strike (LOAD-GOSSIP-1) when the proposal was not signed while
// the chain is producing.
func (bp *BlockProducer) noteUnsignedProposal(slotHeight uint64, txIds []string) {
	if len(txIds) == 0 || !bp.chainProducedRecently(slotHeight) {
		return
	}
	bp.strikes.unsigned(txIds)
	vlog.Warn("this node's proposal was not signed: its pool transactions get a strike (peers may not have them)",
		"slotHeight", slotHeight, "transactions", len(txIds))
}

// chainProducedRecently reports whether a block was produced within
// proposalStrikeRecentSlots slots before slotHeight: others' proposals are
// being signed, so an unsigned one of ours says something about what it
// carried. Unknown counts as no.
func (bp *BlockProducer) chainProducedRecently(slotHeight uint64) bool {
	if bp.VscBlocks == nil {
		return false
	}
	prev, err := bp.VscBlocks.GetBlockByHeight(slotHeight)
	if err != nil || prev == nil || prev.SlotHeight < 0 {
		return false
	}
	return slotWithin(uint64(prev.SlotHeight), slotHeight, proposalStrikeRecentSlots*common.CONSENSUS_SPECS.SlotLength)
}

// slotWithin reports whether last is at most span below slot (and not above).
func slotWithin(last, slot, span uint64) bool {
	return last <= slot && slot-last <= span
}

type generateBlockParams struct {
	Transactions []vscBlocks.VscBlockTx
	PopulateTxs  bool
}

// This function should generate a deterministically generated block
// In the future we should apply protocol versioning to this
// GenerateBlock returns the derived header, the input tx ids, and the
// per-component CIDs that produced the header. The components are diagnostics
// only — they are never signed and never gate accept/reject — but they let a
// CID mismatch name the component that diverged instead of printing two opaque
// header CIDs. See HandleBlockMsg.
func (bp *BlockProducer) GenerateBlock(
	slotHeight uint64,
	options ...generateBlockParams,
) (*vscBlocks.VscHeader, []string, *blockComponents, error) {
	prevBlock, err := bp.VscBlocks.GetBlockByHeight(slotHeight)
	daSession := datalayer.NewSession(bp.Datalayer)

	var prevBlockId *string
	var prevRange [2]int
	if prevBlock != nil {
		prevBlockId = &prevBlock.BlockContent
		prevRange = [2]int{prevBlock.EndBlock, int(slotHeight)}
	} else {
		prevBlockId = nil
		prevRange = [2]int{0, int(slotHeight)}
	}

	offchainTxs := []vscBlocks.VscBlockTx{}
	outTxs := []string{}
	outCids := []cid.Cid{}
	if len(options) > 0 && options[0].PopulateTxs {
		vlog.Trace("Populating transactions")
		offchainTxs = bp.generateTransactions(slotHeight)

	} else if len(options) > 0 && len(options[0].Transactions) > 0 {
		offchainTxs = options[0].Transactions
	}
	for _, tx := range offchainTxs {
		outTxs = append(outTxs, tx.Id)
	}

	oplog := bp.MakeOplog(slotHeight, daSession)

	if oplog != nil {
		offchainTxs = append(offchainTxs, *oplog)
	}

	//Make contract outputs
	contractOutputs := bp.MakeOutputs(daSession)
	if len(contractOutputs) > 0 {
		offchainTxs = append(offchainTxs, contractOutputs...)
	}

	// Pendulum settlement moved out of the block-tx path. It now rides
	// inside the IPFS body that the election header references, applied
	// atomically with the election by TxElectionResult.ExecuteTx. See
	// modules/election-proposer/election-proposer.go: GenerateFullElection
	// and modules/state-processing/system_txs.go: TxElectionResult.ExecuteTx.

	// Governance chain-ops: drain the witness-local pool of pending
	// vsc.safety_slash_reverse payloads. Unlike pendulum settlement
	// these are NOT deterministically re-derivable from on-chain state —
	// governance submits them out-of-band (the gateway-multisig L1 op).
	// Different leaders see
	// different pools, so each proposal carries the leader's local view;
	// the apply path re-validates each payload against canonical ledger
	// state at apply time, so stale or malformed entries are silently
	// dropped. The 2/3 BLS aggregate over the carrying block is the
	// consensus auth gate.
	if reverses := bp.MakeSafetySlashReverses(daSession); len(reverses) > 0 {
		offchainTxs = append(offchainTxs, reverses...)
	}

	vlog.Debug("GenerateBlock", "slotHeight", slotHeight, "txCount", len(offchainTxs))
	for i, tx := range offchainTxs {
		vlog.Trace("GenerateBlock tx", "index", i, "type", tx.Type, "id", tx.Id)
	}
	if oplog != nil {
		vlog.Trace("GenerateBlock oplog", "CID", oplog.Id)
	} else {
		vlog.Trace("GenerateBlock oplog=nil")
	}
	for i, co := range contractOutputs {
		vlog.Trace("GenerateBlock output", "index", i, "id", co.Id)
	}

	for _, tx := range offchainTxs {
		outCids = append(outCids, cid.MustParse(tx.Id))
	}

	// rcMap := bp.MakeRcMap()

	// if len(offchainTxs) == 0 {
	// 	return nil, nil, errors.New("no transactions to include")
	// }

	mr, err := MerklizeCids(outCids)

	if err != nil {
		return nil, nil, nil, err
	}

	blockData := vscBlocks.VscBlock{
		Headers: struct {
			Prevb *string "refmt:\"prevb\""
		}{
			Prevb: prevBlockId,
		},
		Transactions: offchainTxs,
		MerkleRoot:   &mr,
	}

	blockCid, err := bp.Datalayer.PutObject(blockData)

	if err != nil {
		return nil, nil, nil, err
	}

	blockHeader := vscBlocks.VscHeader{
		Type:    "vsc-bh",
		Version: "0.1",
		Headers: struct {
			Br    [2]int  "refmt:\"br\""
			Prevb *string "refmt:\"prevb\""
		}{
			Br:    prevRange,
			Prevb: prevBlockId,
		},
		MerkleRoot: &mr,
		Block:      *blockCid,
	}

	daSession.Commit()

	// Diagnostics only — see blockComponents. Assembled from the exact values
	// that produced blockHeader above, so a mismatch can be attributed to a
	// component rather than to the header CID as a whole.
	comps := &blockComponents{
		Br:         prevRange,
		MerkleRoot: mr,
		BlockCid:   blockCid.String(),
	}
	if prevBlockId != nil {
		comps.Prevb = *prevBlockId
	}
	if oplog != nil {
		comps.Oplog = oplog.Id
	}
	for _, co := range contractOutputs {
		comps.Outputs = append(comps.Outputs, co.Id)
	}
	for _, tx := range offchainTxs {
		comps.Leaves = append(comps.Leaves, tx.Id)
	}

	vlog.Verbose(
		"GenerateBlock",
		"merkleRoot",
		mr,
		"blockCid",
		blockCid.String(),
		"prevBlock",
		prevBlockId,
		"range",
		prevRange,
	)

	return &blockHeader, outTxs, comps, nil
}

func (bp *BlockProducer) generateTransactions(slotHeight uint64) []vscBlocks.VscBlockTx {
	txs := make([]vscBlocks.VscBlockTx, 0)
	//Get transactions here!

	prefilteredTxs, _ := bp.TxDb.FindUnconfirmedTransactions(slotHeight)
	// LOAD-GOSSIP-1: leave out what this node's last proposals carried without
	// getting signed (proposal_strikes.go).
	prefilteredTxs, leftOut := bp.strikes.leaveOut(prefilteredTxs)
	if leftOut > 0 {
		vlog.Warn("leaving out pool transactions that this node's proposals carried without getting them signed; each is proposed again after its wait",
			"count", leftOut, "slotHeight", slotHeight)
	}

	vlog.Debug("generateTransactions", "prefilteredCount", len(prefilteredTxs), "slotHeight", slotHeight)
	txRecords := make([]transactions.TransactionRecord, 0)

	nonceMap := make(map[string]int64, len(prefilteredTxs))

	for _, txRecord := range prefilteredTxs {
		keyId := transactionpool.HashKeyAuths(txRecord.RequiredAuths)
		if nonceMap[keyId] == 0 {
			nonceRecord, _ := bp.nonceDb.GetNonce(keyId)
			nonceMap[keyId] = int64(nonceRecord.Nonce)
		}
		if txRecord.Nonce >= nonceMap[keyId] && txRecord.RcLimit >= bp.sconf.ConsensusParams().MinRcLimit {
			txRecords = append(txRecords, txRecord)
		} else {
			vlog.Debug("tx filtered out", "id", txRecord.Id, "txNonce", txRecord.Nonce, "dbNonce", nonceMap[keyId], "rcLimit", txRecord.RcLimit, "minRc", bp.sconf.ConsensusParams().MinRcLimit)
		}
	}

	if len(txRecords) == 0 {
		vlog.Debug("no transactions passed nonce/rc filter")
		return []vscBlocks.VscBlockTx{}
	}

	//Sequence transactions

	preOrder := make([]transactions.TransactionRecord, len(txRecords))
	copy(preOrder, txRecords)

	ids := make([]string, 0)

	for _, txRecord := range txRecords {
		ids = append(ids, txRecord.Id)
	}

	vlog.Verbose("txRecords", "records", txRecords)
	vlog.Verbose("transaction ids", "ids", ids)
	seedStr := []byte(transactionpool.HashKeyAuths(ids))

	data := binary.BigEndian.Uint64(seedStr[:])
	rando := rand.New(rand.NewSource(int64(data)))
	rando.Shuffle(len(preOrder), func(i, j int) {
		preOrder[i], preOrder[j] = preOrder[j], preOrder[i]
	})

	txMap := make(map[string][]transactions.TransactionRecord)

	for _, txRecord := range txRecords {
		keyId := transactionpool.HashKeyAuths(txRecord.RequiredAuths)
		if txMap[keyId] == nil {
			txMap[keyId] = []transactions.TransactionRecord{}
		}
		txMap[keyId] = append(txMap[keyId], txRecord)
	}

	for k, _ := range txMap {
		slices.SortFunc(txMap[k], func(i, j transactions.TransactionRecord) int {
			return int(i.Nonce) - int(j.Nonce)
		})
	}

	ledgerSession := ledgerSystem.NewSession(&ledgerSystem.LedgerState{
		Oplog:           make([]ledgerSystem.OpLogEvent, 0),
		VirtualLedger:   make(map[string][]ledgerSystem.LedgerUpdate),
		GatewayBalances: make(map[string]uint64),

		BlockHeight: slotHeight,
		LedgerDb:    bp.StateEngine.LedgerState.LedgerDb,
		ActionDb:    bp.StateEngine.LedgerState.ActionDb,
		BalanceDb:   bp.StateEngine.LedgerState.BalanceDb,
	})
	rcSession := bp.rcSystem.NewSession(ledgerSession)

	// From consensus 0.16.0 a block carries at most params.MAX_BLOCK_L2_TXS
	// wallet transactions; the rest wait for the next block.
	txCap := 0
	if consensusversion.BlockL2TxCapActive(bp.StateEngine.ActiveConsensusVersion(slotHeight)) {
		txCap = params.MAX_BLOCK_L2_TXS
	}
	sequencedTxs := make([]transactions.TransactionRecord, 0)
	for _, preRecord := range preOrder {
		if txCap > 0 && len(sequencedTxs) >= txCap {
			vlog.Debug("block transaction cap reached", "cap", txCap, "left_in_pool", len(preOrder)-len(sequencedTxs))
			break
		}
		keyId := transactionpool.HashKeyAuths(preRecord.RequiredAuths)
		payer := preRecord.RequiredAuths[0]

		tx := txMap[keyId][0]

		// Drop txs whose declared RcLimit cannot cover the worst-case
		// cost of their ops. Mirrors the ingestion-layer check in
		// transaction-pool.IngestTx so a byzantine peer can't bypass it.
		if staticMax := transactionpool.StaticMaxRcCostFromRecord(tx.Ops); staticMax > tx.RcLimit {
			vlog.Debug("tx dropped - rc_limit insufficient for ops",
				"id", tx.Id, "rcLimit", tx.RcLimit, "staticMax", staticMax)
			continue
		}

		didConsume, _ := rcSession.Consume(payer, slotHeight, int64(tx.RcLimit))

		if didConsume {
			if nonceMap[keyId] == tx.Nonce {
				txMap[keyId] = txMap[keyId][1:]
				nonceMap[keyId]++
				sequencedTxs = append(sequencedTxs, tx)
				vlog.Debug("tx sequenced", "id", tx.Id, "nonce", tx.Nonce)
			} else {
				vlog.Debug("tx nonce mismatch", "id", tx.Id, "txNonce", tx.Nonce, "expected", nonceMap[keyId])
			}
		} else {
			vlog.Debug("tx RC consume failed", "id", tx.Id, "payer", payer, "rcLimit", tx.RcLimit)
		}
	}

	vlog.Debug("generateTransactions result", "sequenced", len(sequencedTxs), "filtered", len(txRecords))

	for _, txRecord := range sequencedTxs {
		op := txRecord.Ops[0].Type
		txs = append(txs, vscBlocks.VscBlockTx{
			Id:   txRecord.Id,
			Op:   &op,
			Type: int(common.BlockTypeTransaction),
		})
	}

	return txs
}

func (bp *BlockProducer) sortTransactions(slotHeight uint64) []transactions.TransactionRecord {

	return nil
}

func (bp *BlockProducer) ProduceBlock(bh uint64) {
	//For right now we will just produce a blank
	//This will allow us to test the e2e parsing

	vlog.Trace("ProduceBlock", "bh", bp.bh.Load())
	// NOTE: a dead busy-wait used to live here:
	//   stTime := bp.bh.Load() + 1
	//   for i := 0; i < 5; i++ { if bh == stTime { break }; time.Sleep(1s) }
	// Since BlockTick stores bp.bh = bh before calling ProduceBlock, stTime was
	// always bh+1, so `bh == stTime` (bh == bh+1) was never true and all 5
	// sleeps always ran — an unconditional ~5s delay that ate into the BLS
	// signature collection window. BlockTick only fires after the Hive block is
	// processed by the state engine, so state is already current; the wait
	// served no purpose. Removed so GenerateBlock runs immediately.
	// CORRECTION (SLOT-OUTPUT-SKEW-1, 11-28): ticks fire BEFORE
	// StateEngine.ProcessBlock (hive/block-consumer/consumer.go), so state was
	// NOT current: a Magi op in the slot-height L1 block was executed on every
	// co-signer (they wait for processed >= slot) but not yet here, and every
	// co-signer refused the block. BlockTick now hands production to
	// produceAfterProcessed, which waits for the slot height to be processed.

	genBlock, transactions, comps, err := bp.GenerateBlock(bh, generateBlockParams{
		PopulateTxs: true,
	})

	if err != nil {
		vlog.Error("Error generating block", "err", err)
		return
	}

	cid, _ := bp.Datalayer.HashObject(genBlock)

	vlog.Debug("ProduceBlock PRODUCER", "headerCid", cid.String(), "slotHeight", bh,
		"components", comps.summary())

	// TEST-ONLY (devnet) malicious DOUBLE-BLOCK-SIGN injection. When this node ==
	// VSC_DOUBLE_SIGN_ACCOUNT (harness-set; never mainnet), broadcast TWO
	// vsc.produce_block ops for THIS slot with different block refs → the on-chain
	// detector (safetyslash.EvidenceVSCDoubleBlockSign) fires → 10% bond slash →
	// residual to the keyless insurance reserve. Returns early. Hard-gated off mainnet.
	if !bp.sconf.OnMainnet() && os.Getenv("VSC_DOUBLE_SIGN_ACCOUNT") != "" &&
		bp.config.Config.Get().HiveUsername == os.Getenv("VSC_DOUBLE_SIGN_ACCOUNT") &&
		!(os.Getenv("VSC_DOUBLE_SIGN_ONCE") == "1" && !dsOnceFired.CompareAndSwap(false, true)) {
		altCid, _ := bp.Datalayer.HashObject(map[string]interface{}{"__ds_alt": bh})
		for i, ref := range []string{genBlock.Block.String(), altCid.String()} {
			signedBlock := map[string]interface{}{
				"__t":         genBlock.Type,
				"__v":         genBlock.Version,
				"headers":     genBlock.Headers,
				"merkle_root": genBlock.MerkleRoot,
				"block":       ref,
			}
			hdr := map[string]interface{}{"net_id": bp.sconf.NetId(), "signed_block": signedBlock}
			bb, _ := json.Marshal(hdr)
			op := bp.HiveCreator.CustomJson(
				[]string{bp.config.Config.Get().HiveUsername},
				[]string{},
				"vsc.produce_block",
				string(bb),
			)
			tx := bp.HiveCreator.MakeTransaction([]hivego.HiveOperation{op})
			bp.HiveCreator.PopulateSigningProps(&tx, nil)
			sig, _ := bp.HiveCreator.Sign(tx)
			tx.AddSig(sig)
			did, derr := bp.HiveCreator.Broadcast(tx)
			fmt.Println("MALICIOUS DOUBLE-SIGN: competing block", i, "ref", ref, "slot", bh, "id", did, "err", derr)
		}
		return
	}

	electionResult, err := bp.electionsDb.GetElectionByHeight(bh)

	if err != nil {
		vlog.Error("Error generating block", "err", err)
		return
	}

	circuit, err := dids.NewBlsCircuitGenerator(electionResult.MemberKeys()).Generate(*cid)

	go func() {
		// 4 ms
		time.Sleep(4 * time.Millisecond)
		bp.service.Send(p2pMessage{
			Type:       "block",
			SlotHeight: bh,
			Data: map[string]interface{}{
				"producer":     bp.config.Config.Get().HiveUsername,
				"transactions": transactions,
				"block_cid":    cid.String(),
				// Additive diagnostics: peers on older code ignore this key,
				// and HandleBlockMsg tolerates its absence. Never signed,
				// never gates accept/reject.
				"components": comps.toMap(),
			},
		})
	}()

	sigChan := make(chan sigMsg, len(electionResult.Members))
	bp.sigMu.Lock()
	bp.sigChannels[bh] = sigChan
	bp.sigMu.Unlock()
	defer func() {
		bp.sigMu.Lock()
		delete(bp.sigChannels, bh)
		bp.blockSigning = nil
		bp.sigMu.Unlock()
	}()

	bp.sigMu.Lock()
	bp.blockSigning = &signingInfo{
		cid:        *cid,
		slotHeight: bh,
		circuit:    &circuit,
	}
	bp.sigMu.Unlock()

	signedWeight, err := bp.waitForSigs(context.Background(), &electionResult)

	if err != nil {
		vlog.Error("Error waiting for signatures", "err", err)
		bp.noteUnsignedProposal(bh, transactions)
		return
	}

	if !(signedWeight > (electionResult.TotalWeight * 2 / 3)) {
		vlog.Warn("not enough signatures", "signedW", signedWeight, "totalW", electionResult.TotalWeight*2/3)
		bp.noteUnsignedProposal(bh, transactions)
		return
	}
	bp.strikes.signed(transactions)

	finalCircuit, _ := circuit.Finalize()

	serialized, _ := finalCircuit.Serialize()

	// signedBlock["signature"] = serialized

	signedBlock := map[string]interface{}{
		"__t":         genBlock.Type,
		"__v":         genBlock.Version,
		"headers":     genBlock.Headers,
		"merkle_root": genBlock.MerkleRoot,
		"block":       genBlock.Block.String(),
		"signature":   serialized,
	}

	blockHeader := map[string]interface{}{
		"net_id":       bp.sconf.NetId(),
		"signed_block": signedBlock,
	}
	bbytes, _ := json.Marshal(blockHeader)

	op := bp.HiveCreator.CustomJson(
		[]string{bp.config.Config.Get().HiveUsername},
		[]string{},
		"vsc.produce_block",
		string(bbytes),
	)

	tx := bp.HiveCreator.MakeTransaction([]hivego.HiveOperation{op})

	bp.HiveCreator.PopulateSigningProps(&tx, nil)

	sig, _ := bp.HiveCreator.Sign(tx)

	tx.AddSig(sig)

	id, err := bp.HiveCreator.Broadcast(tx)

	vlog.Info("Block produced", "id", id, "err", err)
}

func (bp *BlockProducer) HandleBlockMsg(msg p2pMessage) (string, error) {
	if reflect.TypeOf(msg.Data["producer"]) != reflect.TypeOf("") {
		return "", errors.New("invalid input data")
	}

	if msg.SlotHeight+common.CONSENSUS_SPECS.SlotLength < bp.bh.Load() {
		return "", errors.New("invalid slot height (1)")
	}

	if msg.SlotHeight > bp.bh.Load() {
		if math.MaxUint64-bp.bh.Load() < 20 {
			return "", fmt.Errorf("block height impossibly high")
		}
		// Reject messages too far in the future to prevent DoS via large SlotHeight
		if msg.SlotHeight > bp.bh.Load()+20 {
			return "", fmt.Errorf("slot height %d too far ahead of current %d", msg.SlotHeight, bp.bh.Load())
		}
		// Local node is out of sync perhaps — wait briefly with bounded timeout
		timeout := time.After(10 * time.Second)
		for msg.SlotHeight > bp.bh.Load() {
			select {
			case <-timeout:
				return "", fmt.Errorf(
					"timed out waiting for slot height %d (current: %d)",
					msg.SlotHeight,
					bp.bh.Load(),
				)
			case <-time.After(1 * time.Second):
				// re-check bp.bh
			}
		}
	} else if msg.SlotHeight-common.CONSENSUS_SPECS.SlotLength > bp.bh.Load() {
		return "", errors.New("invalid slot height (2)")
	}

	producer := msg.Data["producer"].(string)

	slot := bp.getSlot(msg.SlotHeight)

	if slot == nil {
		return "", errors.New("no slot found for height")
	}

	if producer != slot.Account {
		return "", errors.New("invalid producer")
	}

	blsPrivKey := blsu.SecretKey{}
	var arr [32]byte
	blsPrivSeedHex := bp.config.Get().BlsPrivKeySeed
	blsPrivSeed, err := hex.DecodeString(blsPrivSeedHex)
	if err != nil {
		return "", fmt.Errorf("failed to decode bls priv seed: %w", err)
	}
	if len(blsPrivSeed) != 32 {
		return "", fmt.Errorf("bls priv seed must be 32 bytes")
	}

	copy(arr[:], blsPrivSeed)
	if err = blsPrivKey.Deserialize(&arr); err != nil {
		return "", fmt.Errorf("failed to deserialize bls priv key: %w", err)
	}

	// Producer receiving its own message: use cached CID, skip GenerateBlock
	bp.sigMu.RLock()
	signing := bp.blockSigning
	bp.sigMu.RUnlock()
	if producer == bp.config.Get().HiveUsername && signing != nil {
		sig := blsu.Sign(&blsPrivKey, signing.cid.Bytes())
		sigBytes := sig.Serialize()
		return base64.RawURLEncoding.EncodeToString(sigBytes[:]), nil
	}

	// Remote signer: validate transactions exist locally
	txRaw, ok := msg.Data["transactions"].([]interface{})
	if !ok {
		return "", errors.New("invalid or missing transactions field")
	}
	txStrs := []string{}
	for _, v := range txRaw {
		s, ok := v.(string)
		if !ok {
			return "", errors.New("invalid transaction entry type")
		}
		txStrs = append(txStrs, s)
	}

	// From consensus 0.16.0 a block may carry at most params.MAX_BLOCK_L2_TXS
	// wallet transactions: every one adds an entry to the block and to its
	// ledger record, and a block too big to fetch stops every node that did
	// not sign it. An honest producer takes no more
	// (generateTransactions); a signer does not sign a block that has more.
	if len(txStrs) > params.MAX_BLOCK_L2_TXS && consensusversion.BlockL2TxCapActive(bp.StateEngine.ActiveConsensusVersion(msg.SlotHeight)) {
		return "", fmt.Errorf("block carries %d wallet transactions, over the %d limit", len(txStrs), params.MAX_BLOCK_L2_TXS)
	}

	blockTxs := []vscBlocks.VscBlockTx{}
	for _, txStr := range txStrs {
		txRecord := bp.TxDb.GetTransaction(txStr)
		if txRecord == nil {
			return "", errors.New("invalid transaction")
		}
		// F22 fix: Ops[0] previously indexed an empty slice → index-out-of-range
		// panic (recovered in the pubsub goroutine, so non-fatal, but it aborts
		// block-msg handling). A tx with zero ops is invalid — reject it cleanly,
		// the same way a nil txRecord is handled above. (Exposed once F4 made an
		// unknown-op tx resolve to zero ops instead of a chain-halting nil.)
		if len(txRecord.Ops) == 0 {
			return "", errors.New("transaction has no ops")
		}
		op := txRecord.Ops[0].Type
		blockTxs = append(blockTxs, vscBlocks.VscBlockTx{
			Id:   txRecord.Id,
			Op:   &op,
			Type: int(common.BlockTypeTransaction),
		})
	}

	// Wait for the state engine to have processed through msg.SlotHeight
	// before re-deriving. The `bp.bh >= msg.SlotHeight` check above
	// confirms the producer-side tick saw this slot, but the tick fires
	// before StateEngine.ProcessBlock runs — so without this barrier the
	// re-derive below can read pre-flush state and produce a CID that
	// diverges from peers whose state engines have caught up. On timeout
	// the signer's vote is excluded from the BLS aggregate (treated like
	// any other transient signer outage).
	waitCtx, waitCancel := context.WithTimeout(context.Background(), composeStateWaitTimeout)
	if err := bp.StateEngine.WaitForProcessedHeight(waitCtx, msg.SlotHeight); err != nil {
		waitCancel()
		return "", fmt.Errorf("state engine not caught up to slot %d (lastProcessed=%d): %w",
			msg.SlotHeight, bp.StateEngine.LastProcessedHeight(), err)
	}
	waitCancel()

	// A block may only list transactions that are still pending. This runs after
	// the state engine has caught up to the slot, so a transaction that an earlier
	// block already included or settled is never seen with a stale pending status.
	// An honest producer only picks pending entries, so a repeat can only come from
	// a faulty or malicious producer, and refusing to sign keeps it short of 2/3.
	for _, txStr := range txStrs {
		rec, err := bp.TxDb.GetTransactionErr(txStr)
		if err != nil {
			return "", fmt.Errorf("refusing to sign: reading transaction %s failed: %w", txStr, err)
		}
		if rec != nil && rec.Status != transactions.TransactionStatusUnconfirmed {
			return "", fmt.Errorf("refusing to sign: transaction %s was already handled", txStr)
		}
		// The compose rule above (txRecord.Nonce >= the account nonce), read the
		// same way: an honest producer never lists a transaction whose nonce is
		// below its signers' account nonce, so one here is stale.
		if rec != nil && len(rec.RequiredAuths) > 0 {
			nonceRecord, _ := bp.nonceDb.GetNonce(transactionpool.HashKeyAuths(rec.RequiredAuths))
			if rec.Nonce < int64(nonceRecord.Nonce) {
				return "", fmt.Errorf("refusing to sign: transaction %s nonce %d is below its account nonce %d", txStr, rec.Nonce, nonceRecord.Nonce)
			}
		}
	}

	// Independently derive block (including oplog + contract outputs)
	blockHeader, _, localComps, err := bp.GenerateBlock(msg.SlotHeight, generateBlockParams{
		Transactions: blockTxs,
	})

	if err != nil {
		return "", err
	}

	localCid, err := bp.Datalayer.HashObject(blockHeader)
	if err != nil {
		return "", err
	}

	vlog.Debug("HandleBlockMsg SIGNER", "headerCid", localCid.String(), "slotHeight", msg.SlotHeight)

	// Compare locally derived CID with producer's CID
	producerCidStr, ok := msg.Data["block_cid"].(string)
	if !ok || producerCidStr == "" {
		return "", errors.New("missing block_cid in message")
	}
	if localCid.String() != producerCidStr {
		// Name the component that diverged. Without this the operator sees two
		// opaque header CIDs and has to reconstruct both blocks by hand to find
		// out which input differed.
		remoteComps := parseComponents(msg.Data["components"])
		divergent := localComps.Diff(remoteComps)
		divergentStr := strings.Join(divergent, ",")
		if remoteComps == nil {
			divergentStr = "<producer sent no component detail>"
		} else if len(divergent) == 0 {
			// Every compared component agrees yet the header CIDs differ, so
			// the divergence is in a header field that is not covered above
			// (or in the CBOR encoding itself).
			divergentStr = "<none — header-level divergence>"
		}
		vlog.Error("CID MISMATCH",
			"divergent", divergentStr,
			"slotHeight", msg.SlotHeight,
			"producer", producer,
			"localCid", localCid.String(),
			"producerCid", producerCidStr,
			"localComponents", localComps.summary(),
			"producerComponents", remoteComps.summary(),
			"localOutputs", joinCids(localComps.Outputs),
			"producerOutputs", joinCids(remoteComps.outputs()),
			"localTxList", joinCids(localComps.Leaves),
			"producerTxList", joinCids(remoteComps.leaves()),
		)
		return "", fmt.Errorf("block CID mismatch: divergent=%s local=%s producer=%s",
			divergentStr, localCid.String(), producerCidStr)
	}

	// CIDs match — sign
	sig := blsu.Sign(&blsPrivKey, localCid.Bytes())
	sigBytes := sig.Serialize()
	sigStr := base64.RawURLEncoding.EncodeToString(sigBytes[:])

	return sigStr, nil
}

// Busy reports whether this node is collecting signatures for, or broadcasting,
// an L2 block. blockSigning is cleared by the producer's deferred cleanup, after
// the broadcast. Read-only; used by the devnet block pacemaker.
func (bp *BlockProducer) Busy() bool {
	bp.sigMu.RLock()
	defer bp.sigMu.RUnlock()
	return bp.blockSigning != nil
}

func (bp *BlockProducer) waitForSigs(ctx context.Context, election *elections.ElectionResult) (uint64, error) {
	bp.sigMu.RLock()
	signing := bp.blockSigning
	bp.sigMu.RUnlock()
	if signing == nil {
		return 0, errors.New("no block signing info")
	}

	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	// B13: fold weight through the canonical primitive, and account for a signature
	// by the KEY that verified it rather than by the account label that carried it.
	//
	// The `account` field is self-declared in an unauthenticated JSON body
	// (block-producer/p2p.go), and gossipsub's StrictSign authenticates the libp2p
	// PEER, not the claimed account. So a seat whose BLS key duplicates an honest
	// witness's needed no private key and no cooperation: it watched the honest
	// broadcast, re-emitted the identical signature bytes under its own label, and
	// AddAndVerify passed — it checks the cryptography, not who sent it. The same
	// signature was then credited twice under two account labels. Free-riding at
	// zero marginal cost.
	//
	// Keying on the DID closes that, and folding through dids.FoldSignedWeight
	// means the leader measures quorum exactly the way the chain does when it
	// validates the block: duplicate seats collapse to one, first occurrence
	// winning, in the numerator and the denominator alike. Leaving the phantom seat
	// in the denominator would make the leader wait for weight that cannot exist.
	//
	// This is the leader's local decision to broadcast, not a replayed rule — the
	// on-chain check is TxProposeBlock.ValidateDetailed — so it needs no version
	// gate. The produced block is unaffected either way: the circuit stores by DID,
	// so a replayed duplicate was never in the aggregate, only in this counter.
	memberKeys := make([]string, len(election.Members))
	accountSeat := make(map[string]dids.BlsDID, len(election.Members))
	for i, m := range election.Members {
		memberKeys[i] = m.Key
		accountSeat[m.Account] = dids.BlsDID(m.Key)
	}

	_, weightTotal, _ := dids.FoldSignedWeight(memberKeys, election.Weights, nil)

	bp.sigMu.RLock()
	sigChan := bp.sigChannels[signing.slotHeight]
	bp.sigMu.RUnlock()

	signedWeight := uint64(0)
	var included []dids.BlsDID
	signedDIDs := make(map[dids.BlsDID]bool)
	for !leaderSigsComplete(signedWeight, weightTotal, election.TotalWeight) {
		select {
		case <-ctx.Done():
			vlog.Trace("Ending wait for sig (timeout)")
			return signedWeight, nil
		case msg := <-sigChan:
			if msg.Type == "sig" {
				sig := msg.Msg
				sigStr, ok := sig.Data["sig"].(string)
				if !ok {
					continue
				}
				account, ok := sig.Data["account"].(string)
				if !ok {
					continue
				}
				// The account only selects which seat is being claimed; from here
				// on the key is the identity.
				member, seated := accountSeat[account]
				if !seated || signedDIDs[member] {
					continue
				}

				circuit := *signing.circuit

				added, err := circuit.AddAndVerify(member, sigStr)
				if err != nil {
					vlog.Warn("sig verification error", "account", account, "err", err)
				} else if !added {
					vlog.Warn("sig rejected", "account", account)
				} else {
					signedDIDs[member] = true
					included = append(included, member)
					signedWeight, _, _ = dids.FoldSignedWeight(memberKeys, election.Weights, included)
					vlog.Trace("sig accepted", "account", account, "totalSigned", signedWeight)
				}
			}
		}
	}
	vlog.Trace("Done waittt")
	return signedWeight, nil
}

// leaderSigsComplete reports whether the leader can stop collecting block
// signatures. The rule itself now lives in dids.LeaderSigsComplete, because it
// is no longer leader-local: pendulum settlement replays the same bar to decide
// whether a block's absentees are evidence of anything (REWARD-ATTEST-1), so
// the leader and the scorer have to read it from one place or they drift and
// settlement stops matching the blocks it scores. Kept as a named wrapper so
// the stop condition still reads by intent at its call site in waitForSigs.
func leaderSigsComplete(signed, foldedTotal, electionTotal uint64) bool {
	return dids.LeaderSigsComplete(signed, foldedTotal, electionTotal)
}

func (bp *BlockProducer) canProduce(height uint64) bool {
	// txRecords, _ := bp.TxDb.FindUnconfirmedTransactions(height)
	txRecords := bp.generateTransactions(height)

	if len(txRecords) > 0 {
		return true
	}

	if len(bp.StateEngine.LedgerState.Oplog) > 0 {
		return true
	}

	if len(bp.StateEngine.TxOutIds) > 0 {
		return true
	}

	return false
}

func (bp *BlockProducer) MakeOplog(bh uint64, session *datalayer.Session) *vscBlocks.VscBlockTx {
	// note: oplog is required, otherwise the StateEngine won't Flush()
	compileResult := bp.StateEngine.LedgerState.Compile(bh)
	opLog := make([]ledgerSystem.OpLogEvent, 0)

	if compileResult != nil {
		opLog = compileResult.OpLog
	}

	vlog.Verbose(
		"MakeOplog",
		"bh",
		bh,
		"oplogLen",
		len(opLog),
		"txOutIds",
		len(bp.StateEngine.TxOutIds),
		"rawOplogLen",
		len(bp.StateEngine.LedgerState.Oplog),
	)
	for i, op := range opLog {
		vlog.Trace(
			"MakeOplog oplog entry",
			"index",
			i,
			"id",
			op.Id,
			"type",
			op.Type,
			"from",
			op.From,
			"to",
			op.To,
			"amount",
			op.Amount,
			"bh",
			op.BlockHeight,
		)
	}
	for _, txId := range bp.StateEngine.TxOutIds {
		output := bp.StateEngine.TxOutput[txId]
		vlog.Trace("MakeOplog txOut", "id", txId, "ok", output.Ok, "ledgerIds", output.LedgerIds)
	}

	outputs := make([]stateEngine.OplogOutputEntry, 0)
	for _, txId := range bp.StateEngine.TxOutIds {
		output := bp.StateEngine.TxOutput[txId]
		// fmt.Println("Making oplog", output)

		LedgerIdx := make([]int, 0)
		for _, opId := range output.LedgerIds {
			idx := slices.IndexFunc(opLog, func(i ledgerSystem.OpLogEvent) bool {
				return i.Id == opId
			})
			LedgerIdx = append(LedgerIdx, idx)
		}

		outputs = append(outputs, stateEngine.OplogOutputEntry{
			Id:        txId,
			Ok:        output.Ok,
			LedgerIdx: LedgerIdx,
		})
	}

	//CLEAN Oplog
	oplogData := map[string]interface{}{
		"__t":     "vsc-oplog",
		"__v":     "0.1",
		"ledger":  opLog,
		"outputs": outputs,
	}

	// outputJson, _ := json.Marshal(oplogData)

	// fmt.Println("outputJson", string(outputJson))

	cborBytes, _ := common.EncodeDagCbor(oplogData)

	cid, _ := common.HashBytes(cborBytes, multicodec.DagCbor)

	session.Put(cborBytes, cid)

	return &vscBlocks.VscBlockTx{
		Id:   cid.String(),
		Type: int(common.BlockTypeOplog),
	}
}

// composeStateWaitTimeout bounds how long the signer-side re-derive in
// HandleBlockMsg will wait for this node's state engine to finish
// processing through the compose slotHeight before re-deriving the block.
// Bounded well below Hive's slot cadence (~30s) so a stuck state engine
// surfaces as a missed-this-slot rather than blocking block production
// indefinitely.
//
// Pendulum settlement is no longer composed here — it rides inside the
// election body and is applied by TxElectionResult.ExecuteTx — but the
// wait is still required for deterministic re-derivation of the oplog
// and contract outputs that MakeOplog/MakeOutputs read from the SE's
// in-memory accumulators.
const composeStateWaitTimeout = 2 * time.Second

// producerStateWaitTimeout bounds how long the producer waits for its own
// state engine to process the slot height (produceAfterProcessed). Longer than
// the co-signers' composeStateWaitTimeout because the producer starts waiting
// at the tick, before the slot-boundary ExecuteBatch runs; well inside the
// 30 s slot.
const producerStateWaitTimeout = 10 * time.Second

func (bp *BlockProducer) MakeOutputs(session *datalayer.Session) []vscBlocks.VscBlockTx {

	vlog.Verbose(
		"MakeOutputs",
		"tempOutputs",
		len(bp.StateEngine.TempOutputs),
		"contractResults",
		len(bp.StateEngine.ContractResults),
	)

	contractOutputs := make([]vscBlocks.VscBlockTx, 0)

	// Sort contract IDs for deterministic output ordering across nodes.
	// Go map iteration order is non-deterministic; without sorting, different
	// nodes produce different block CIDs for identical state changes.
	contractIds := make([]string, 0, len(bp.StateEngine.TempOutputs))
	for contractId := range bp.StateEngine.TempOutputs {
		contractIds = append(contractIds, contractId)
	}
	sort.Strings(contractIds)

	for _, contractId := range contractIds {
		output := bp.StateEngine.TempOutputs[contractId]
		vlog.Trace(
			"MakeOutputs contract",
			"contract",
			contractId,
			"baseCid",
			output.Cid,
			"cacheKeys",
			len(output.Cache),
			"deletions",
			len(output.Deletions),
			"results",
			len(bp.StateEngine.ContractResults[contractId]),
		)

		// Load or create DataBin. Directories use BasicDirectory for small entry
		// counts and auto-upgrade to HAMT at 256+ entries. Deterministic CIDs are
		// ensured by materializeGetNode, which forces all HAMT children into memory
		// before serialization so Shard.Node() takes a uniform code path.
		var db datalayer.DataBin
		if output.Cid == "" {
			db = datalayer.NewDataBin(bp.Datalayer)
		} else {
			cidz := cid.MustParse(output.Cid)
			db = datalayer.NewDataBinFromCid(bp.Datalayer, cidz)
		}

		// Apply deletions in sorted order for deterministic CIDs
		delKeys := make([]string, 0, len(output.Deletions))
		for key := range output.Deletions {
			delKeys = append(delKeys, key)
		}
		sort.Strings(delKeys)
		for _, key := range delKeys {
			db.Delete(key)
		}

		// Apply cache diffs in sorted order for deterministic CIDs
		cacheKeys := make([]string, 0, len(output.Cache))
		for key := range output.Cache {
			cacheKeys = append(cacheKeys, key)
		}
		sort.Strings(cacheKeys)
		setKeys := make([]string, 0, len(cacheKeys))
		setCids := make([]cid.Cid, 0, len(cacheKeys))
		values := make([][]byte, 0, len(cacheKeys))
		for _, key := range cacheKeys {
			value := output.Cache[key]
			if output.Deletions[key] {
				continue
			}
			cidz, err := common.HashBytes(value, multicodec.Raw)
			if err != nil {
				continue
			}
			session.Put(value, cidz)
			setKeys = append(setKeys, key)
			setCids = append(setCids, cidz)
			values = append(values, value)
		}
		// Every value in one write, before the directory reads them back (Set
		// loads each value's node). One PutRaw per value was one transaction
		// each, and a contract that wrote many values held the slot for one
		// disk flush per value. The same blocks either way.
		//Required to prevent self blocking due to datalayer accessing the DS.
		//Temp fix, long term create a "databin" session that uses the underlying datalayer session
		if _, err := bp.Datalayer.PutRawMany(values); err != nil {
			vlog.Error("MakeOutputs PutRawMany ERROR", "contract", contractId, "values", len(values), "err", err)
		}
		for i, key := range setKeys {
			if err := db.Set(key, setCids[i]); err != nil {
				vlog.Error("MakeOutputs SET ERROR", "key", key, "err", err)
			}
		}
		savedCid := db.Save()

		if len(bp.StateEngine.ContractResults[contractId]) == 0 {
			continue
		}

		// results := make([]struct {
		// 	Ret string `json:"ret" bson:"ret"`
		// 	Ok  bool   `json:"ok" bson:"ok"`
		// }, 0)
		results := make([]contracts.ContractOutputResult, 0)

		inputIds := make([]string, 0)

		for _, v := range bp.StateEngine.ContractResults[contractId] {
			var ret string
			if utf8.ValidString(v.Ret) {
				ret = v.Ret
			} else {
				ret = base64.RawStdEncoding.EncodeToString([]byte(v.Ret))
			}

			results = append(results, contracts.ContractOutputResult{
				Ret:    ret,
				Ok:     v.Success,
				Err:    v.Err,
				ErrMsg: v.ErrMsg,
				Logs:   v.Logs,
				TssOps: v.TssOps,
			})
			inputIds = append(inputIds, v.TxId)
		}

		outputObj := map[string]interface{}{
			"__t":          "vsc-output",
			"__v":          "0.1",
			"contract_id":  contractId,
			"metadata":     output.Metadata,
			"state_merkle": savedCid.String(),
			"inputs":       inputIds,
			"results":      results,
		}

		dagBytes, _ := common.EncodeDagCbor(outputObj)

		outputId, _ := cid.Prefix{
			Version:  1,
			Codec:    uint64(multicodec.DagCbor),
			MhType:   uint64(multicodec.Sha2_256),
			MhLength: -1,
		}.Sum(dagBytes)

		session.Put(dagBytes, outputId)

		contractOutputs = append(contractOutputs, vscBlocks.VscBlockTx{
			Id:   outputId.String(),
			Type: int(common.BlockTypeOutput),
		})
	}

	slices.SortFunc(contractOutputs, func(a, b vscBlocks.VscBlockTx) int {
		return strings.Compare(a.Id, b.Id)
	})

	return contractOutputs
}

func (bp *BlockProducer) MakeRcMap(session *datalayer.Session) *vscBlocks.VscBlockTx {
	rcMap := bp.StateEngine.RcMap

	var exists bool
	for key := range rcMap {
		if key != "" {
			exists = true
			continue
		}
	}

	if !exists {
		return nil
	}

	//CLEAN Oplog
	oplogData := map[string]interface{}{
		"__t":    "vsc-rc",
		"__v":    "0.1",
		"rc_map": rcMap,
	}

	cborBytes, _ := common.EncodeDagCbor(oplogData)

	cid, _ := common.HashBytes(cborBytes, multicodec.DagCbor)

	session.Put(cborBytes, cid)

	return &vscBlocks.VscBlockTx{
		Id:   cid.String(),
		Type: int(common.BlockTypeRcUpdate),
	}
}

func (bp *BlockProducer) getSlot(bh uint64) *stateEngine.WitnessSlot {
	schedule := bp.StateEngine.GetSchedule(bh)

	for _, slot := range schedule {
		if slot.SlotHeight == bh {
			return &slot
		}
	}

	return nil
}

func (bp *BlockProducer) Init() error {
	bp.hiveConsumer.RegisterBlockTick("block-producer", bp.BlockTick, false)
	return nil
}

func (bp *BlockProducer) Start() *promise.Promise[any] {
	return promise.New(func(resolve func(any), reject func(error)) {
		err := bp.startP2P()
		bp._started = true
		if err != nil {
			reject(err)
			return
		}
		<-bp.service.Context().Done()
		resolve(nil)
	})
}

func (bp *BlockProducer) Stop() error {
	return bp.stopP2P()
}

func New(
	p2p *libp2p.P2PServer,
	hiveConsumer *blockconsumer.HiveConsumer,
	se *stateEngine.StateEngine,
	conf common.IdentityConfig,
	sconf systemconfig.SystemConfig,
	hiveCreator hive.HiveTransactionCreator,
	da *datalayer.DataLayer,
	electionsDb elections.Elections,
	vscBlocks vscBlocks.VscBlocks,
	txDb transactions.Transactions,
	rcSystem *rcSystem.RcSystem,
	nonceDb nonces.Nonces,
) *BlockProducer {
	bp := &BlockProducer{
		sigChannels:  make(map[uint64]chan sigMsg),
		StateEngine:  se,
		hiveConsumer: hiveConsumer,
		config:       conf,
		sconf:        sconf,
		HiveCreator:  hiveCreator,
		p2p:          p2p,
		Datalayer:    da,
		electionsDb:  electionsDb,
		VscBlocks:    vscBlocks,
		TxDb:         txDb,
		rcSystem:     rcSystem,
		nonceDb:      nonceDb,
		// Default to an empty in-memory pool. Production deployments
		// can replace this field after construction (e.g. with a
		// persistent pool fed by an RPC handler) without touching the
		// New() signature.
		PendingGovOps: safetyslash.NewMemoryPendingGovernanceOps(),
	}
	// Wire the governance pool as the state engine's slash-reverse sink, so an
	// L1-observed vsc.safety_slash_reverse (the Polkadot-style wrongful-slash
	// cancellation, posted by the gateway governance multisig) is queued here for inclusion in a
	// block this node leads. The state engine sees L1 ops; the producer owns the
	// pool — this is the only place both are in hand.
	if se != nil {
		se.SetSlashReverseSink(bp.PendingGovOps)
	}
	return bp
}

// refreshMemberPeers rebuilds the block topic's author map on the first tick,
// every 10 blocks, and at once when a new election is stored, so a member's
// re-announced peer id is picked up within 30 s and a new committee is known
// from its first block. It holds the current and the previous committee. A
// read error keeps the previous map.
func (bp *BlockProducer) refreshMemberPeers(bh uint64) {
	if bp.StateEngine == nil {
		return
	}
	last := bp.memberPeersAt.Load()
	mark := bp.StateEngine.ElectionsStoredMark()
	if last != 0 && bh < last+10 && mark == bp.memberPeersMark.Load() {
		return
	}
	bp.memberPeersMark.Store(mark)
	m, err := bp.StateEngine.ElectionMemberPeers(bh)
	if err != nil {
		vlog.Verbose("block topic member map not refreshed", "bh", bh, "err", err)
		return
	}
	bp.memberPeers.Store(m)
	bp.memberPeersAt.Store(bh)
}

// produceAfterProcessed runs ProduceBlock(slot) once the state engine has
// processed the slot-height L1 block, off the sync tick goroutine (the tick
// runs before StateEngine.ProcessBlock for the same block, so waiting inside
// it would deadlock). Co-signers re-derive the block under exactly this
// condition (HandleBlockMsg -> WaitForProcessedHeight), so producer and
// co-signers now compose from the same state. Until the slot's block lands the
// state engine runs no per-block ExecuteBatch and the oplog is height-scoped,
// so state processed past the slot does not leak into it. At most one
// production runs at a time; the goroutine is counted in the consumer's
// in-flight work (devnet pacemaker).
func (bp *BlockProducer) produceAfterProcessed(slot uint64) {
	if !bp.producing.CompareAndSwap(false, true) {
		vlog.Warn("block production for the previous slot still running; skipping this one", "slot", slot)
		return
	}
	run := func() {
		defer bp.producing.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), producerStateWaitTimeout)
		err := bp.StateEngine.WaitForProcessedHeight(ctx, slot)
		cancel()
		if err != nil {
			vlog.Error("not producing: the state engine did not process the slot height in time",
				"slot", slot, "lastProcessed", bp.StateEngine.LastProcessedHeight(), "err", err)
			return
		}
		bp.ProduceBlock(slot)
	}
	if bp.hiveConsumer != nil {
		bp.hiveConsumer.Go(run)
	} else {
		go run()
	}
}
