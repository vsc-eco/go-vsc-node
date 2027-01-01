package transactionpool

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"vsc-node/lib/datalayer"
	"vsc-node/lib/dids"
	"vsc-node/lib/vsclog"
	"vsc-node/modules/common"
	"vsc-node/modules/common/common_types"
	"vsc-node/modules/db/vsc/elections"
	"vsc-node/modules/db/vsc/hive_blocks"
	"vsc-node/modules/db/vsc/nonces"
	"vsc-node/modules/db/vsc/transactions"
	libp2p "vsc-node/modules/p2p"
	rcSystem "vsc-node/modules/rc-system"

	"github.com/chebyrash/promise"
	blocks "github.com/ipfs/go-block-format"
	"github.com/ipfs/go-cid"
	cbornode "github.com/ipfs/go-ipld-cbor"
	"github.com/multiformats/go-multicodec"
	"github.com/multiformats/go-multihash"
	"go.mongodb.org/mongo-driver/mongo"
)

var log = vsclog.Module("txpool")

// TxProcessingGate is implemented by StateEngine to block offchain txs during recovery suspension.
type TxProcessingGate interface {
	ProcessingSuspendedForPool() bool
}

type TransactionPool struct {
	TxDb       transactions.Transactions
	nonceDb    nonces.Nonces
	rcs        *rcSystem.RcSystem
	hiveBlocks hive_blocks.HiveBlocks
	p2p        *libp2p.P2PServer
	service    libp2p.PubSubService[p2pMessage]
	datalayer  *datalayer.DataLayer
	// electionDataInfo elections.ElectionDataInfo
	electionDb elections.Elections

	conf common.IdentityConfig

	processingGate TxProcessingGate

	// netId is this node's network (vsc-mainnet, vsc-testnet, ...); "" skips
	// the check (A18).
	netId string

	// announcer delivers the transactions this node takes on its API to the
	// peers: in nonce order, paced, and again while pending (LOAD-GOSSIP-1,
	// announce.go). nil in a pool built by hand: announced at once, as before.
	announcer *announcer
}

type IngestOptions struct {
	Broadcast bool
}

var MAX_TX_SIZE = 16384

// maxCborCost is the memory, in bytes, that decoding a transaction, its signature or
// one payload may take, and maxCborCostSum all of them together. The largest of
// 6,509 wallet transactions on mainnet (November and December 2026) takes 112 KB,
// a message filled with 68 contract calls 9.5 MB in all.
const (
	maxCborCost    = 4 << 20
	maxCborCostSum = 3 * maxCborCost
)

// cborCost is about the memory the decoder would take for b, and over maxCborCostSum
// if that is more than maxCborCost or b is cut off. It is an estimate by the number
// of values, lists and maps and the length of their paths; only the item headers
// are read here.
func cborCost(b []byte) int {
	cost := 0
	var item func(path int) int // the length of a text, 0 for anything else, -1: refuse
	item = func(path int) int {
		if cost += 4096 + path; cost > maxCborCost || len(b) == 0 {
			return -1
		}
		major, n := b[0]>>5, uint64(b[0]&31)
		b = b[1:]
		if n > 27 { // indefinite length: not DAG-CBOR
			return -1
		}
		if n > 23 {
			size := 1 << (n - 24)
			if len(b) < size {
				return -1
			}
			n = 0
			for _, x := range b[:size] {
				n = n<<8 | uint64(x)
			}
			b = b[size:]
		}
		switch major {
		case 2, 3: // bytes, text
			if n > uint64(len(b)) {
				return -1
			}
			b = b[n:]
			return int(n)
		case 4, 5: // list, map
			cost += 6144
			for ; n > 0; n-- {
				key := 0
				if major == 5 {
					key = item(path)
				}
				if key < 0 || item(path+key+2) < 0 {
					return -1
				}
			}
		case 6: // tag
			return item(path)
		}
		return 0
	}
	if item(0) < 0 {
		return maxCborCostSum + 1
	}
	return cost
}

// Ingests and verifies a transaction
func (tp *TransactionPool) IngestTx(sTx SerializedVSCTransaction, options ...IngestOptions) (*cid.Cid, error) {
	if tp.processingGate != nil && tp.processingGate.ProcessingSuspendedForPool() {
		return nil, errors.New("vsc transaction processing suspended until recovery multisig posts vsc.recovery_require_version")
	}
	if sTx.Sig == nil {
		return nil, errors.New("no signature provided")
	}

	prefix := cid.Prefix{
		Version:  1,
		Codec:    uint64(multicodec.DagCbor),
		MhType:   uint64(multihash.SHA2_256),
		MhLength: -1,
	}

	if len(sTx.Tx) > MAX_TX_SIZE {
		return nil, fmt.Errorf("transaction size too big %d > %d", len(sTx.Tx), MAX_TX_SIZE)
	}

	cost := cborCost(sTx.Tx) + cborCost(sTx.Sig)
	if len(sTx.Sig) > MAX_TX_SIZE || cost > maxCborCostSum {
		return nil, errors.New("the transaction or its signature is too long or too costly to decode")
	}

	cidz, err := prefix.Sum(sTx.Tx)
	if err != nil {
		return nil, err
	}

	sigPack := SignaturePackage{}

	err = common.DecodeCbor(sTx.Sig, &sigPack)
	if err != nil {
		return nil, err
	}

	txShell := VSCTransactionShell{}
	if err := common.DecodeCbor(sTx.Tx, &txShell); err != nil {
		return nil, err
	}
	// A18: a transaction signed for another network (a testnet did:pkh
	// transaction replayed here; the EIP-712 domain carries no chain id) was
	// admitted, and its execution refused only its effect: its nonce and 100 RC
	// were spent, stalling the account's real transactions. It is refused here,
	// before anything is spent.
	if tp.netId != "" && txShell.Headers.NetId != tp.netId {
		return nil, fmt.Errorf("transaction is for network %q, this node runs %q", txShell.Headers.NetId, tp.netId)
	}

	ops := make([]VSCTransactionSignOp, 0, len(txShell.Tx))

	for _, op := range txShell.Tx {
		if cost += cborCost(op.Payload); cost > maxCborCostSum {
			return nil, errors.New("a payload is too costly to decode")
		}
		payload := make(map[string]interface{})
		if err := cbornode.DecodeInto(op.Payload, &payload); err != nil {
			return nil, err
		}

		block, _ := cbornode.Decode(op.Payload, uint64(multihash.SHA2_256), -1)

		jsonBytes, _ := block.MarshalJSON()

		ops = append(ops, VSCTransactionSignOp{
			Type:    op.Type,
			Payload: string(jsonBytes),
		})
	}

	txSignStruct := VSCTransactionSignStruct{
		Type:    txShell.Type,
		Version: txShell.Version,
		Headers: txShell.Headers,
		Tx:      ops,
	}

	bytes, err := common.EncodeDagCbor(txSignStruct)
	cidz1, _ := cid.Prefix{
		Version:  1,
		Codec:    uint64(multicodec.DagCbor),
		MhType:   uint64(multihash.SHA2_256),
		MhLength: -1,
	}.Sum(bytes)
	blk, _ := blocks.NewBlockWithCid(bytes, cidz1)

	if err != nil {
		return nil, err
	}

	if len(txShell.Headers.RequiredAuths) == 0 {
		return nil, errors.New("transaction must have at least one required auth")
	}

	hashAuths := HashKeyAuths(txShell.Headers.RequiredAuths)
	nonceRecord, err := tp.nonceDb.GetNonce(hashAuths)

	if err != mongo.ErrNoDocuments && err != nil {
		return nil, fmt.Errorf("failed to get nonce: %w", err)
	}

	nonce := nonceRecord.Nonce

	if err := nonceWindowError(txShell.Headers.Nonce, nonce); err != nil {
		return nil, err
	}

	// Reject if nonce - 1 has not been confirmed (via nonce DB) and does not
	// exist as UNCONFIRMED in the transaction pool.  This prevents gaps in the
	// nonce sequence.
	if txShell.Headers.Nonce > nonce {
		prevExists, err := tp.TxDb.HasUnconfirmedWithNonce(txShell.Headers.RequiredAuths, txShell.Headers.Nonce-1)
		if err != nil {
			return nil, fmt.Errorf("failed to check previous nonce: %w", err)
		}
		if !prevExists {
			return nil, fmt.Errorf("missing previous nonce %d in transaction pool", txShell.Headers.Nonce-1)
		}
	}

	electionData, err := tp.electionDb.GetElectionByHeight(math.MaxInt64 - 1)
	// M-11: fail-closed on a real election-committee read error instead of
	// silently overwriting err below and verifying against an empty committee.
	// Defense-in-depth + explicit intent: makeDIDs already rejects an empty
	// committee ("no election member provided"), so this is not a live bypass
	// today, but the explicit check is robust if makeDIDs is ever relaxed.
	// ErrNoDocuments (genesis / no election yet) is tolerated — makeDIDs gives
	// the accurate rejection and the RC path stays enforced for non-VSC txs.
	if err != nil && err != mongo.ErrNoDocuments {
		return nil, fmt.Errorf("election committee read failed for tx verification: %w", err)
	}

	// make DIDs + verify signatures
	didBuf, hasVscDID, err := makeDIDs(
		electionData.Members,
		electionData.Weights,
		txShell.Headers.RequiredAuths,
		sigPack.Sigs,
		electionData.VoteKeys(),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to parse DIDs: %w", err)
	}

	verified, err := common.VerifySignatures(didBuf, blk, sigPack.Sigs)
	if err != nil {
		return nil, err
	}

	if !verified {
		return nil, errors.New("missing required auth")
	}

	latestBlk, err := tp.hiveBlocks.GetHighestBlock()

	if err != nil {
		return nil, fmt.Errorf("failed to get latest block: %w", err)
	}

	// if transaction is signed by VSC DID, then ignore RCs
	if !hasVscDID {
		rcsAvailable := tp.rcs.GetAvailableRCs(txShell.Headers.RequiredAuths[0], latestBlk)

		//Note: RcLimit is user defined input
		if uint64(rcsAvailable) < txShell.Headers.RcLimit || txShell.Headers.RcLimit == 0 {
			return nil, fmt.Errorf("not enough RCS available: %d < %d", rcsAvailable, txShell.Headers.RcLimit)
		}

		// Reject multi-op txs whose declared RcLimit cannot cover the
		// worst-case cost of their ops. See StaticMaxRcCost.
		if staticMax := StaticMaxRcCost(txShell.Tx); staticMax > txShell.Headers.RcLimit {
			return nil, fmt.Errorf("rc_limit insufficient for declared ops: %d < %d", txShell.Headers.RcLimit, staticMax)
		}
	}

	//VALIDATION COMPLETE

	// 18r: bytes first, then the index. If PutRaw fails after indexTx has
	// succeeded, this node is left advertising a tx whose bytes it does not
	// have -- the same state that made the gossip path stall the apply path.
	// Bytes without an index are harmless by comparison.
	_, err = tp.datalayer.PutRaw(sTx.Tx, common_types.PutRawOptions{
		Codec: multicodec.DagCbor,
	})
	if err != nil {
		return nil, err
	}
	err = tp.indexTx(cidz.String(), txShell)
	if err != nil {
		return nil, err
	}

	if len(options) == 0 || options[0].Broadcast {
		// LOAD-GOSSIP-1: through the announce queue (announce.go), which also
		// announces it again while it is pending. The transaction is in this
		// node's pool either way, so a publish that fails later is not an API
		// error any more.
		if tp.announcer == nil || !tp.announcer.add(cidz.String(), hashAuths, txShell.Headers.Nonce, sTx) {
			err = tp.Broadcast(cidz.String(), sTx)
			log.Verbose("broadcasting transaction", "cid", cidz.String(), "err", err)
			if err != nil {
				return nil, err
			}
		}
	}

	return &cidz, nil
}

// stillPending reports whether id is still unconfirmed in this node's pool, and
// whether that could be read.
func (tp *TransactionPool) stillPending(id string) (isPending bool, known bool) {
	rec, err := tp.TxDb.GetTransactionErr(id)
	if err != nil {
		return false, false
	}
	return rec != nil && rec.Status == transactions.TransactionStatusUnconfirmed, true
}

func (tp *TransactionPool) Broadcast(id string, serializedTx SerializedVSCTransaction) error {
	b64tx := base64.StdEncoding.EncodeToString(serializedTx.Tx)
	b64sig := base64.StdEncoding.EncodeToString(serializedTx.Sig)

	return tp.service.Send(p2pMessage{
		Type: "announce_tx",
		Data: map[string]interface{}{
			"id":  id,
			"tx":  b64tx,
			"sig": b64sig,
		},
	})
}

func (tp *TransactionPool) ReceiveTx(p2pMsg p2pMessage) {

	if p2pMsg.Type != "announce_tx" {
		return
	}

	formattedData := struct {
		Tx  string `json:"tx"`
		Sig string `json:"sig"`
	}{}

	bmh, _ := json.Marshal(p2pMsg.Data)
	err := json.Unmarshal(bmh, &formattedData)

	if err != nil {
		return
	}

	decodedTx, _ := base64.StdEncoding.DecodeString(formattedData.Tx)
	decodedSig, _ := base64.StdEncoding.DecodeString(formattedData.Sig)

	cost := cborCost(decodedTx) + cborCost(decodedSig)
	if len(decodedTx) > MAX_TX_SIZE || len(decodedSig) > MAX_TX_SIZE || cost > maxCborCostSum {
		return
	}

	prefix := cid.Prefix{
		Version:  1,
		Codec:    uint64(multicodec.DagCbor),
		MhType:   uint64(multihash.SHA2_256),
		MhLength: -1,
	}

	cidz, _ := prefix.Sum(decodedTx)

	txShell := VSCTransactionShell{}

	if err := common.DecodeCbor(decodedTx, &txShell); err != nil {
		return
	}

	if len(txShell.Headers.RequiredAuths) == 0 {
		return
	}

	ops := make([]VSCTransactionSignOp, 0, len(txShell.Tx))

	for _, op := range txShell.Tx {
		if cost += cborCost(op.Payload); cost > maxCborCostSum {
			return
		}
		payload := make(map[string]interface{})
		if err := cbornode.DecodeInto(op.Payload, &payload); err != nil {
			return
		}

		block, _ := cbornode.Decode(op.Payload, uint64(multihash.SHA2_256), -1)

		jsonBytes, _ := block.MarshalJSON()

		ops = append(ops, VSCTransactionSignOp{
			Type:    op.Type,
			Payload: string(jsonBytes),
		})
	}

	txSignStruct := VSCTransactionSignStruct{
		Type:    txShell.Type,
		Version: txShell.Version,
		Headers: txShell.Headers,
		Tx:      ops,
	}

	bytes, err := common.EncodeDagCbor(txSignStruct)
	cidz1, _ := cid.Prefix{
		Version:  1,
		Codec:    uint64(multicodec.DagCbor),
		MhType:   uint64(multihash.SHA2_256),
		MhLength: -1,
	}.Sum(bytes)
	blk, _ := blocks.NewBlockWithCid(bytes, cidz1)

	sigPack := SignaturePackage{}

	sigNode, err := cbornode.Decode(decodedSig, multihash.SHA2_256, -1)
	sigJson, _ := sigNode.MarshalJSON()

	json.Unmarshal(sigJson, &sigPack)

	electionData, err := tp.electionDb.GetElectionByHeight(math.MaxInt64 - 1)
	// M-11: fail-closed on a real election-committee read error (see IngestTx).
	// ReceiveTx is a fire-and-forget p2p handler — match its existing
	// silent-return-on-error convention. ErrNoDocuments (genesis) tolerated.
	if err != nil && err != mongo.ErrNoDocuments {
		return
	}
	// The network check of IngestTx, from the first committee of 0.22.0 on.
	if tp.netId != "" && txShell.Headers.NetId != tp.netId && electionData.VoteKeys() != nil {
		return
	}

	didBuf, hasVscDID, err := makeDIDs(
		electionData.Members,
		electionData.Weights,
		txShell.Headers.RequiredAuths,
		sigPack.Sigs,
		electionData.VoteKeys(),
	)
	if err != nil {
		return
	}

	verified, err := common.VerifySignatures(didBuf, blk, sigPack.Sigs)

	latestBlk, err := tp.hiveBlocks.GetHighestBlock()

	if err != nil {
		return
	}

	// if transaction is signed by VSC DID, then ignore RCs
	if !hasVscDID {
		rcsAvailable := tp.rcs.GetAvailableRCs(txShell.Headers.RequiredAuths[0], latestBlk)

		//Note: RcLimit is user defined input
		if uint64(rcsAvailable) < txShell.Headers.RcLimit || txShell.Headers.RcLimit == 0 {
			return
		}
	}

	if err != nil {
		return
	}

	if verified {
		hashAuths := HashKeyAuths(txShell.Headers.RequiredAuths)
		nonceRecord, nonceErr := tp.nonceDb.GetNonce(hashAuths)
		if nonceErr != nil && nonceErr != mongo.ErrNoDocuments {
			return
		}
		confirmedNonce := nonceRecord.Nonce

		// NEW-EDGE-2 (F05 parity): the same window IngestTx applies, including
		// the 100-nonce cap gossip did not have (see nonceWindowError).
		if nonceWindowError(txShell.Headers.Nonce, confirmedNonce) != nil {
			return
		}

		if txShell.Headers.Nonce > confirmedNonce {
			prevExists, err := tp.TxDb.HasUnconfirmedWithNonce(txShell.Headers.RequiredAuths, txShell.Headers.Nonce-1)
			if err != nil || !prevExists {
				return
			}
		}

		// 18r: store the raw tx bytes BEFORE indexing it.
		//
		// This path (gossip) used to call indexTx only, while the submit path
		// calls indexTx AND PutRaw. So on every node except the original
		// submitter, a tx existed in Mongo as UNCONFIRMED with no bytes behind
		// its CID in the datalayer. That is invisible until the tx is anchored
		// in a block: the apply path then resolves the CID through
		// getDagOrBlock, which (correctly) blocks rather than skip an op, and
		// if no remaining peer still holds the bytes it blocks forever. One
		// submitter going away after broadcasting was enough to stall the
		// chain, and the bytes it alone held could not be recovered.
		//
		// decodedTx here is byte-identical to the submitter's sTx.Tx -- cidz is
		// prefix.Sum(decodedTx) and Broadcast ships base64(sTx.Tx) -- so this
		// stores exactly the block the apply path will ask for, under exactly
		// the CID it will ask for.
		//
		// Ordered PutRaw-then-indexTx deliberately: bytes without an index are
		// harmless, an index without bytes is the bug above. Placed after
		// signature/nonce verification, so an unverified peer cannot use this
		// to write into our datastore.
		if _, err := tp.datalayer.PutRaw(decodedTx, common_types.PutRawOptions{
			Codec: multicodec.DagCbor,
		}); err != nil {
			log.Error("received tx: failed to store raw tx bytes, not indexing it",
				"cid", cidz.String(), "err", err)
			return
		}

		// The error was previously discarded here. A failed index means we hold
		// the bytes but will not include the tx -- worth a log, and it keeps
		// this path consistent with SubmitTx, which surfaces it.
		if err := tp.indexTx(cidz.String(), txShell); err != nil {
			log.Error("received tx: failed to index",
				"cid", cidz.String(), "err", err)
			return
		}
	}
}

func (tp *TransactionPool) indexTx(txId string, txShell VSCTransactionShell) error {
	if len(txShell.Tx) == 0 {
		return errors.New("transaction has no operations")
	}

	opTypesM := make(map[string]bool, 0)
	ops := make([]transactions.TransactionOperation, 0)
	for idx, op := range txShell.Tx {
		opTypesM[op.Type] = true

		opData := make(map[string]interface{})
		err := cbornode.DecodeInto(op.Payload, &opData)

		if err != nil {
			return err
		}

		ops = append(ops, transactions.TransactionOperation{
			Type: op.Type,
			Idx:  int64(idx),
			Data: opData,
		})
	}

	opTypes := make([]string, 0, len(opTypesM))
	for opType := range opTypesM {
		opTypes = append(opTypes, opType)
	}

	return tp.TxDb.Ingest(transactions.IngestTransactionUpdate{
		Id:            txId,
		Status:        "UNCONFIRMED",
		RequiredAuths: txShell.Headers.RequiredAuths,
		Type:          "vsc",
		Version:       txShell.Version,
		Nonce:         txShell.Headers.Nonce,
		OpTypes:       opTypes,
		Ops:           ops,
		RcLimit:       txShell.Headers.RcLimit,
	})
}

func (tp *TransactionPool) Init() error {
	return nil
}

func (tp *TransactionPool) Start() *promise.Promise[any] {
	return promise.New(func(resolve func(any), reject func(error)) {
		err := tp.startP2P()
		if err != nil {
			reject(err)
			return
		}
		if tp.announcer != nil {
			go tp.announcer.run(tp.service.Context())
		}

		<-tp.service.Context().Done()
		resolve(nil)
	})
}

func (tp *TransactionPool) Stop() error {
	return tp.stopP2P()
}

func New(p2p *libp2p.P2PServer, txDb transactions.Transactions, nonceDb nonces.Nonces, electionDb elections.Elections, hiveBlocks hive_blocks.HiveBlocks, da *datalayer.DataLayer, conf common.IdentityConfig, rcSystem *rcSystem.RcSystem, gate TxProcessingGate, netId string) *TransactionPool {
	tp := &TransactionPool{
		TxDb:           txDb,
		nonceDb:        nonceDb,
		p2p:            p2p,
		datalayer:      da,
		conf:           conf,
		hiveBlocks:     hiveBlocks,
		rcs:            rcSystem,
		electionDb:     electionDb,
		processingGate: gate,
		netId:          netId,
	}
	tp.announcer = newAnnouncer(tp.Broadcast, tp.stillPending)
	return tp
}

// MakeDIDs parses the requiredAuths into DIDs.
// Returns slice of parsed DIDs and a bool for if any of the signatures were
// signed by a VSC DID
func makeDIDs(
	electionMembers []elections.ElectionMember,
	electionMemberWeights []uint64,
	requiredAuths []string,
	signatures []common.Sig,
	votes dids.VoteKeys,
) ([]dids.DID, bool, error) {
	if len(electionMembers) == 0 {
		return nil, false, errors.New("no election member provided")
	}

	if len(electionMembers) != len(electionMemberWeights) {
		return nil, false, errors.New("invalid number of member weights provided")
	}

	// collecting member BlsDID
	var (
		electionMemberDIDs = make([]dids.BlsDID, len(electionMembers))
		err                error
	)

	for i, member := range electionMembers {
		electionMemberDIDs[i], err = dids.ParseBlsDID(member.Key)

		if err != nil {
			return nil, false, fmt.Errorf(
				"failed to parse election member DID: Account [%s], Key [%s], err [%w]",
				member.Account, member.Key, err,
			)
		}
	}

	// make network DID
	var (
		threshold      = uint64(0)
		signedByVscDID = false
		didBuf         = make([]dids.DID, len(requiredAuths))
	)

	// get threshold
	for _, w := range electionMemberWeights {
		threshold += w
	}
	// ceil(2/3) of the election weight (W - floor(W/3)), the bar every other
	// quorum uses (dids.QuorumMet, BlsQuorumMet). floor(2/3) let one seat fewer
	// sign a did:vsc transaction (an oracle relay) under equal POA seat weights:
	// 11 of 17 instead of 12. Honest relays are unaffected: the oracle collects
	// more than floor(2/3), which is always at least ceil(2/3).
	threshold = threshold - threshold/3

	for i, authKID := range requiredAuths {
		isVscDID := strings.HasPrefix(authKID, dids.VscDIDPrefix)

		if !isVscDID {
			didBuf[i], err = dids.Parse(authKID)
			if err != nil {
				return nil, signedByVscDID, fmt.Errorf("failed to parse DID: %w", err)
			}
			continue
		}

		// has VSC DID
		signedByVscDID = true

		// matching authKID with sig.Kid
		sigIndex := slices.IndexFunc(signatures, func(s common.Sig) bool { return authKID == s.Kid })
		notFound := sigIndex == -1
		if notFound {
			return nil, signedByVscDID, errors.New("valid signature not found")
		}

		sig := &signatures[sigIndex]

		if len(sig.Bv) == 0 {
			return nil, signedByVscDID, errors.New("signature's bitvector not found")
		}

		didBuf[i], err = dids.NewVscDID(
			electionMemberDIDs,
			electionMemberWeights,
			sig.Bv,
			threshold,
			votes,
		)

		if err != nil {
			return nil, signedByVscDID, fmt.Errorf("failed to parse VSC DID: %w", err)
		}
	}

	return didBuf, signedByVscDID, nil
}

// maxPendingNonceAhead is how far past an account's confirmed nonce the pool
// takes a transaction, by submission and by gossip alike.
const maxPendingNonceAhead = 100

// nonceWindowError is the pool's nonce window, shared by IngestTx (submitted)
// and ReceiveTx (gossiped). NEW-EDGE-2: gossip used to skip the upper bound, so
// one funded key could fill every node's pool with an unbounded pending chain
// (pending txs reserve no RC, and the producer scans the whole pool every slot:
// measured 11-10 at ~0.2 ms a tx, 100k = 20 s of a 30 s slot). Pool admission
// is local, so no consensus gate.
func nonceWindowError(nonce, confirmed uint64) error {
	if nonce < confirmed && confirmed != 0 {
		return fmt.Errorf("nonce too low: %d < %d", nonce, confirmed)
	}
	if nonce > confirmed+maxPendingNonceAhead {
		return fmt.Errorf("nonce incrementing too fast: %d > %d", nonce, confirmed+maxPendingNonceAhead)
	}
	return nil
}
