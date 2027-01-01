package gateway

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"vsc-node/lib/hive"
	"vsc-node/lib/utils"
	"vsc-node/lib/vsclog"
	a "vsc-node/modules/aggregate"
	"vsc-node/modules/common"
	"vsc-node/modules/common/consensusversion"
	systemconfig "vsc-node/modules/common/system-config"
	"vsc-node/modules/db/vsc/elections"
	ledgerDb "vsc-node/modules/db/vsc/ledger"
	"vsc-node/modules/db/vsc/witnesses"
	blockconsumer "vsc-node/modules/hive/block-consumer"
	libp2p "vsc-node/modules/p2p"
	"vsc-node/modules/p2p/admission"
	stateEngine "vsc-node/modules/state-processing"

	"github.com/chebyrash/promise"
	"github.com/vsc-eco/hivego"
)

var log = vsclog.Module("gateway")

// VSC On chain gateway wallet
// hiveAccountClient is the slice of *hivego.HiveRpcNode that getThreshold
// needs. Extracted to an interface (review2 HIGH #80) so the
// getThreshold-error path is unit-testable; *hivego.HiveRpcNode satisfies it,
// so wiring is behaviour-neutral. (hiveClient stays a concrete pointer for
// p2p.go's hiveClient.ChainID field access.)
type hiveAccountClient interface {
	GetAccount(accountNames []string) ([]hivego.AccountData, error)
}

// getAccounts is GetAccount with a panic inside hivego turned into an error:
// hivego's account parsing (CustomTime, account.go:97-99) panics on a
// malformed time field from an API, still unfixed upstream
// (HIVE-API-MALFORMED-REPLY-CRASH-1 site A).
func getAccounts(c hiveAccountClient, names []string) (a []hivego.AccountData, err error) {
	defer func() {
		if r := recover(); r != nil {
			a, err = nil, fmt.Errorf("hive get_accounts %v: malformed reply: %v", names, r)
		}
	}()
	return c.GetAccount(names)
}

type MultiSig struct {
	sconf         systemconfig.SystemConfig
	identity      common.IdentityConfig
	ledgerActions ledgerDb.BridgeActions
	hiveCreator   hive.HiveTransactionCreator
	hiveClient    *hivego.HiveRpcNode
	accountClient hiveAccountClient
	electionDb    elections.Elections
	witnessDb     witnesses.Witnesses
	balanceDb     ledgerDb.Balances
	hiveConsumer  *blockconsumer.HiveConsumer

	service libp2p.PubSubService[p2pMessage]
	p2p     *libp2p.P2PServer
	se      *stateEngine.StateEngine
	msgChan map[string]chan *p2pMessage
	// msgMu guards every access to msgChan. The map is read by the pubsub
	// dispatch goroutine (p2p.go HandleMessage) while the Tick* goroutines
	// (TickKeyRotation/TickActions/TickSyncFr) concurrently create and delete
	// entries. Without this lock the Go runtime aborts the process with
	// "fatal error: concurrent map writes".
	msgMu sync.Mutex

	bh uint64

	electionPeerIDs atomic.Pointer[map[string]bool]
	// witnessPeerIDs: peer ids of every registered witness (NEW-GW-5 gate on
	// sign_response; see p2p.go ValidateMessage). Rebuilt every ACTION_INTERVAL.
	witnessPeerIDs atomic.Pointer[map[string]bool]
	// sigRespSeen admits one sign_response per author per txId (NEW-GW-5).
	sigRespSeen       *admission.Seen
	lastElectionEpoch uint64

	// leading counts the rotation / actions / fr-sync rounds this node is leading
	// (signature collection, then broadcast). It backs the devnet block
	// pacemaker's quiescence probe (InFlight) and carries no consensus state.
	leading atomic.Int64
}

// goLeading runs a leader round on its own goroutine, counted in InFlight until
// it returns.
func (ms *MultiSig) goLeading(round func()) {
	ms.leading.Add(1)
	go func() {
		defer ms.leading.Add(-1)
		// A panic in a round must not exit the node (HIVE-API-MALFORMED-REPLY-
		// CRASH-1: a malformed Hive API reply panicked inside hivego here). The
		// round holds no lock across calls that can panic; the next interval
		// starts a fresh round.
		utils.RecoverGoroutine("gateway leader round", round)
	}()
}

// InFlight is how many rounds this node is leading. Read-only; used by the
// devnet block pacemaker.
func (ms *MultiSig) InFlight() int64 {
	return ms.leading.Load()
}

func (ms *MultiSig) Init() error {
	ms.hiveConsumer.RegisterBlockTick("multisig.tick", ms.BlockTick, false)

	// One-time rollout heal: the legacy "processing" intermediate state was
	// removed (it caused the cosigner split-brain — a cosigner that marked a
	// batch "processing" was stranded forever if the leader's broadcast failed).
	// Re-queue any actions left "processing" by the old code so they settle.
	// Safe: a landed payout is "complete" (atomic vsc.actions header), so a
	// "processing" action never settled and cannot be double-paid. Idempotent —
	// nothing writes "processing" anymore, so this is a no-op after rollout.
	if reverted, err := ms.ledgerActions.RevertProcessingToPending(); err != nil {
		log.Error("Multisig: failed to revert stranded 'processing' actions", "err", err)
	} else if len(reverted) > 0 {
		log.Info("Multisig: rollout heal — re-queued stranded 'processing' actions", "count", len(reverted))
		for _, a := range reverted {
			log.Info("requeued action", "id", a.Id, "to", a.To, "amount", a.Amount, "asset", a.Asset, "type", a.Type, "block", a.BlockHeight)
		}
	}
	return nil
}

// setMsgChan creates a buffered collection channel for txId, registers it, and
// returns it. All msgChan mutations go through these helpers so the lock
// discipline lives in one place.
func (ms *MultiSig) setMsgChan(txId string) chan *p2pMessage {
	size := 16
	if allowed := ms.witnessPeerIDs.Load(); allowed != nil {
		size = max(size, len(*allowed)) // each of them may answer once
	}
	ch := make(chan *p2pMessage, size)
	ms.msgMu.Lock()
	ms.msgChan[txId] = ch
	ms.msgMu.Unlock()
	return ch
}

// getMsgChan returns the channel for txId, or nil if none is registered.
func (ms *MultiSig) getMsgChan(txId string) chan *p2pMessage {
	ms.msgMu.Lock()
	defer ms.msgMu.Unlock()
	return ms.msgChan[txId]
}

// deleteMsgChan unregisters the channel for txId.
func (ms *MultiSig) deleteMsgChan(txId string) {
	ms.msgMu.Lock()
	delete(ms.msgChan, txId)
	ms.msgMu.Unlock()
	sigRespSeen.Forget(txId)
}

func (ms *MultiSig) Start() *promise.Promise[any] {
	ms.startP2P()
	return utils.PromiseResolve[any](nil)
}

func (ms *MultiSig) Stop() error {
	ms.stopP2P()
	return nil
}

var ROTATION_INTERVAL = uint64(20 * 60) //One hour of Hive blocks
var ACTION_INTERVAL = uint64(20)        // One minute of Hive blocks
var SYNC_INTERVAL = uint64(7200)        // Every 6 hours

// Canonical mainnet intervals. The VSC_GATEWAY_*_INTERVAL env overrides applied
// in init() are devnet-only; on mainnet these are enforced regardless.
const (
	mainnetRotationInterval = uint64(20 * 60)
	mainnetActionInterval   = uint64(20)
	mainnetSyncInterval     = uint64(7200)
)

// enforceMainnetIntervals forces the canonical rotation/action/sync intervals on
// mainnet, overriding any VSC_GATEWAY_*_INTERVAL value that init() picked up
// from the environment. review7 C11-c: these intervals gate deterministic ticks
// (bh % INTERVAL), so a mainnet node running a divergent interval — set
// accidentally or maliciously by anyone with env access — would fork. The
// overrides remain available off-mainnet for e2e tests.
func enforceMainnetIntervals(onMainnet bool) {
	if !onMainnet {
		return
	}
	if ROTATION_INTERVAL != mainnetRotationInterval ||
		ACTION_INTERVAL != mainnetActionInterval ||
		SYNC_INTERVAL != mainnetSyncInterval {
		log.Warn("ignoring VSC_GATEWAY_*_INTERVAL override on mainnet — forcing canonical intervals",
			"rotationWas", ROTATION_INTERVAL, "actionWas", ACTION_INTERVAL, "syncWas", SYNC_INTERVAL)
		ROTATION_INTERVAL = mainnetRotationInterval
		ACTION_INTERVAL = mainnetActionInterval
		SYNC_INTERVAL = mainnetSyncInterval
	}
}

// Devnet-only env-var overrides so e2e tests can drive rotation/action
// ticks on the order of seconds instead of an hour. Honoured only when
// set to a positive value; production binaries leave the defaults alone.
// Documented under tests/devnet/README.md.
func init() {
	if v := os.Getenv("VSC_GATEWAY_ROTATION_INTERVAL"); v != "" {
		if n, err := strconv.ParseUint(v, 10, 64); err == nil && n > 0 {
			ROTATION_INTERVAL = n
		}
	}
	if v := os.Getenv("VSC_GATEWAY_ACTION_INTERVAL"); v != "" {
		if n, err := strconv.ParseUint(v, 10, 64); err == nil && n > 0 {
			ACTION_INTERVAL = n
		}
	}
	if v := os.Getenv("VSC_GATEWAY_SYNC_INTERVAL"); v != "" {
		if n, err := strconv.ParseUint(v, 10, 64); err == nil && n > 0 {
			SYNC_INTERVAL = n
		}
	}
}

func (ms *MultiSig) BlockTick(bh uint64, headHeight *uint64) {
	ms.bh = bh
	if headHeight == nil {
		return
	}
	// review2 LOW #112: *headHeight-20 underflows to ~1.8e19 when the head
	// is below block 20 (fresh chain), making this skip every early block.
	// bh+20 < *headHeight is the same predicate without the underflow.
	if bh+20 < *headHeight {
		return
	}

	if ms.electionPeerIDs.Load() == nil || bh%ACTION_INTERVAL == 0 {
		// Rebuilt every ACTION_INTERVAL, not only when the epoch changes, so a
		// member whose node re-announced a new peer id mid-epoch is admitted
		// again within a minute (sign_request AND, since NEW-GW-5,
		// sign_response depend on this map). A witness read error keeps the
		// previous map rather than storing one with that member missing.
		election, err := ms.electionDb.GetElectionByHeight(bh)
		if err == nil {
			peerIDs := make(map[string]bool, len(election.Members))
			readErr := false
			for _, member := range election.Members {
				w, werr := ms.witnessDb.GetWitnessAtHeight(member.Account, &bh)
				if werr != nil {
					readErr = true
					break
				}
				if w != nil && w.PeerId != "" {
					peerIDs[w.PeerId] = true
				}
			}
			if !readErr && (len(peerIDs) > 0 || ms.electionPeerIDs.Load() == nil) {
				ms.electionPeerIDs.Store(&peerIDs)
				ms.lastElectionEpoch = election.Epoch
			}
		}
		if all, werr := ms.witnessDb.GetWitnessesAtBlockHeight(bh); werr == nil && len(all) > 0 {
			wp := make(map[string]bool, len(all))
			for _, w := range all {
				if w.PeerId != "" {
					wp[w.PeerId] = true
				}
			}
			ms.witnessPeerIDs.Store(&wp)
		}
	}

	if bh%ROTATION_INTERVAL == 0 || bh%ACTION_INTERVAL == 0 {

		schedule := ms.se.GetSchedule(bh)
		slotInfo := stateEngine.CalculateSlotInfo(bh)

		var witnessSlot stateEngine.WitnessSlot
		for _, slot := range schedule {
			if slotInfo.EndHeight == slot.SlotHeight {
				witnessSlot = slot
				break
			}
		}

		if witnessSlot.Account != ms.identity.Get().HiveUsername {
			return
		}

		if bh%ROTATION_INTERVAL == 0 {
			log.Debug("running key rotation", "bh", bh)
			ms.goLeading(func() { ms.TickKeyRotation(bh) })
		}
		if bh%ACTION_INTERVAL == 0 {
			log.Debug("running actions", "bh", bh)
			ms.goLeading(func() { ms.TickActions(bh) })
		}
		if bh%SYNC_INTERVAL == 0 {
			ms.goLeading(func() { ms.TickSyncFr(bh) })
		}
	}
}

func (ms *MultiSig) TickKeyRotation(bh uint64) {
	signPkg, err := ms.keyRotation(bh)

	if err != nil {
		// H-5: surface rotation failures (e.g. "not enough keys" when the
		// committee is below the gateway floor of 8) instead of the previous
		// silent bare return that hid an indefinitely-wedged gateway rotation
		// with no log, metric, or chain event.
		log.Warn("gateway key rotation skipped", "bh", bh, "err", err)
		return
	}

	ms.setMsgChan(signPkg.TxId)
	signReq := signRequest{
		TxId:        signPkg.TxId,
		BlockHeight: bh,
	}

	sigJson, _ := json.Marshal(signReq)

	ms.service.Send(p2pMessage{
		Type: "sign_request",
		Op:   "key_rotation",
		Data: string(sigJson),
	})

	threshold, _, _, thErr := ms.getThreshold()
	if thErr != nil || threshold <= 0 {
		// review2 HIGH #80: never proceed with threshold==0 — it makes the
		// later `weight == threshold` gate trivially true and broadcasts an
		// under-signed transaction.
		log.Error("keyRotation getThreshold failed, aborting", "err", thErr, "threshold", threshold)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	signatures, weight, err := ms.waitForSigs(ctx, signPkg.Tx, signPkg.TxId)
	ms.deleteMsgChan(signPkg.TxId)

	if err != nil {
		return
	}

	tx := signPkg.Tx
	for _, sig := range signatures {
		tx.AddSig(sig)
	}

	if weightMeetsThreshold(weight, threshold) {
		rotationId, err := ms.hiveCreator.Broadcast(tx)

		log.Verbose("rotation broadcast", "txId", rotationId, "err", err)
	}
}

func (ms *MultiSig) TickActions(bh uint64) {
	signPkg, err := ms.executeActions(bh)

	if err != nil {
		log.Verbose("TickActions: executeActions error", "err", err)
		return
	}
	log.Verbose("TickActions: collected actions", "txId", signPkg.TxId)

	ms.setMsgChan(signPkg.TxId)
	signReq := signRequest{
		TxId:        signPkg.TxId,
		BlockHeight: bh,
	}

	sigJson, _ := json.Marshal(signReq)

	go func() {
		time.Sleep(5 * time.Millisecond)
		ms.service.Send(p2pMessage{
			Type: "sign_request",
			Op:   "execute_actions",
			Data: string(sigJson),
		})
	}()

	threshold, _, _, thErr := ms.getThreshold()
	if thErr != nil || threshold <= 0 {
		// review2 HIGH #80: see keyRotation — abort instead of broadcasting
		// an under-signed actions transaction.
		log.Error("TickActions getThreshold failed, aborting", "err", thErr, "threshold", threshold)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	signatures, weight, err := ms.waitForSigs(ctx, signPkg.Tx, signPkg.TxId)
	ms.deleteMsgChan(signPkg.TxId)

	log.Verbose("TickActions: collected signatures", "count", len(signatures), "weight", weight, "err", err)
	if err != nil {
		return
	}

	tx := signPkg.Tx
	for _, sig := range signatures {
		tx.AddSig(sig)
	}

	if weightMeetsThreshold(weight, threshold) {
		rotationId, err := ms.hiveCreator.Broadcast(tx)

		log.Debug("actions broadcast", "txId", rotationId, "err", err)
	}
}

func (ms *MultiSig) TickSyncFr(bh uint64) {

	signPkg, err := ms.syncBalance(bh)

	if err != nil {
		log.Verbose("TickSyncFr: syncBalance error", "err", err)
		return
	}

	ms.setMsgChan(signPkg.TxId)
	signReq := signRequest{
		TxId:        signPkg.TxId,
		BlockHeight: bh,
	}

	sigJson, _ := json.Marshal(signReq)

	go func() {
		time.Sleep(5 * time.Millisecond)
		ms.service.Send(p2pMessage{
			Type: "sign_request",
			Op:   "fr_sync",
			Data: string(sigJson),
		})
	}()

	threshold, _, _, thErr := ms.getThreshold()
	if thErr != nil || threshold <= 0 {
		// review2 HIGH #80: see keyRotation — abort instead of broadcasting
		// an under-signed fr_sync transaction.
		log.Error("TickSyncFr getThreshold failed, aborting", "err", thErr, "threshold", threshold)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	signatures, weight, err := ms.waitForSigs(ctx, signPkg.Tx, signPkg.TxId)
	ms.deleteMsgChan(signPkg.TxId)

	if err != nil {
		return
	}

	tx := signPkg.Tx
	for _, sig := range signatures {
		tx.AddSig(sig)
	}

	if weightMeetsThreshold(weight, threshold) {
		rotationId, err := ms.hiveCreator.Broadcast(tx)

		log.Debug("sync_fr broadcast", "txId", rotationId, "err", err)
	}
}

func (ms *MultiSig) keyRotation(bh uint64) (signingPackage, error) {
	if bh%ACTION_INTERVAL != 0 {
		return signingPackage{}, errors.New("invalid slot")
	}
	electionResult, err := ms.electionDb.GetElectionByHeight(bh)

	if err != nil {
		return signingPackage{}, err
	}

	// Collect (account, gatewayKey, stake) for every eligible elected member.
	// stake is the on-chain election weight; it drives the proportional
	// multisig share assigned below. All three inputs are on-chain/deterministic.
	type gwMember struct {
		account string
		key     string
		stake   uint64
	}
	eligible := make([]gwMember, 0, len(electionResult.Members))
	for idx, member := range electionResult.Members {
		witnessData, _ := ms.witnessDb.GetWitnessAtHeight(member.Account, &bh)
		if witnessData == nil {
			log.Verbose("no witness data", "account", member.Account, "bh", bh)
			continue
		}
		if witnessData.GatewayKey == "" {
			continue
		}
		// FUZZ-1: skip witnesses whose announced gateway_key would panic the
		// hivego serializer (DecodePublicKey slices decoded[-4:] on short
		// inputs). Without this guard a single malicious witness can crash
		// every elected witness on the next rotation tick.
		if err := safeValidateGatewayKey(witnessData.GatewayKey); err != nil {
			log.Warn("skipping witness with malformed gateway_key",
				"account", member.Account, "bh", bh, "err", err)
			continue
		}
		eligible = append(eligible, gwMember{
			account: member.Account,
			key:     witnessData.GatewayKey,
			stake:   electionResult.Weights[idx],
		})
	}

	// Keep the highest-stake signers when more than MAX_GATEWAY_KEYS witnesses
	// are eligible. Sort by stake DESC, tiebreaking on the globally-unique
	// account name so every node selects the identical set in the identical
	// order (determinism). review2 MEDIUM #57: compare the uint64 stakes
	// directly — int(uint64) truncates stakes >= 2^63 and int-subtraction
	// overflows, which would rank the largest stakers as the smallest.
	slices.SortFunc(eligible, func(a, b gwMember) int {
		return cmp.Or(
			cmp.Compare(b.stake, a.stake),
			cmp.Compare(a.account, b.account),
		)
	})
	// Dedup by gateway pubkey before the cap + weight assignment (ported from the
	// bond-window commit). If two elected witnesses announced the SAME gateway_key
	// (no uniqueness gate at the announce path — sibling of audit H-6's BLS-key
	// collision), an account_update carrying a duplicate key_auths entry is
	// rejected by Hive (wedging the rotation) and the duplicate would double-count
	// in the stake weighting below. Keep the first occurrence in the deterministic
	// descending-stake order so every cosigner drops the identical duplicate.
	if len(eligible) > 1 {
		seen := make(map[string]struct{}, len(eligible))
		deduped := eligible[:0]
		for _, m := range eligible {
			if _, dup := seen[m.key]; dup {
				continue
			}
			seen[m.key] = struct{}{}
			deduped = append(deduped, m)
		}
		eligible = deduped
	}
	if len(eligible) > MAX_GATEWAY_KEYS {
		eligible = eligible[:MAX_GATEWAY_KEYS]
	}
	if len(eligible) < MIN_GATEWAY_KEYS {
		return signingPackage{}, errors.New("not enough keys")
	}

	// Assign each signer a uint16 multisig weight proportional to its stake.
	stakes := make([]uint64, len(eligible))
	accounts := make([]string, len(eligible))
	for i, m := range eligible {
		stakes[i] = m.stake
		accounts[i] = m.account
	}
	assignedWeights := gatewayKeyWeights(stakes, accounts, GATEWAY_WEIGHT_SCALE,
		consensusversion.GatewayEqualWeightsActive(elections.ResultVersion(electionResult)))

	gatewayKeys := make([][2]interface{}, len(eligible))
	totalWeight := 0
	for i, m := range eligible {
		gatewayKeys[i] = [2]interface{}{m.key, assignedWeights[i]}
		totalWeight += assignedWeights[i]
	}

	// CP-4 (audit A3-2): removal of the vsc.dao OWNER backstop is gated on the
	// v0.2.0 activation (GatewayDecentralizationActive) — gateway decentralization
	// ships as part of the coordinated v0.2.0 batch rather than a standalone height.
	// At/after activation the OWNER auth is the committee keys ONLY and posting
	// carries only vsc.network — only the elected committee (2/3-of-stake
	// supermajority) can re-key or move custody, with no single-account backstop.
	// BELOW activation (and on any network where v0.2.0 is unpinned) the vsc.dao
	// backstop is RETAINED exactly as base 937ae771: owner carries vsc.dao at
	// weight == threshold and posting carries vsc.dao + vsc.network.
	//
	// *** HIGHEST-RISK once active ***: with no vsc.dao backstop, a committee that
	// wedges below threshold has no on-chain recovery. Do NOT raise the consensus
	// floor to 0.2.0 on mainnet until CP-1 (floor-advance readiness, gateway/TSS
	// handover ordering, the floor guard) is devnet-proven under heavy churn.
	//
	// Determinism (Constraint 3): decentralizeOwner is a pure function of the
	// chain-active consensus version at bh (ResultVersion of the election at bh,
	// already loaded above) + the compile-time line, so every cosigner builds the
	// identical account_update.
	decentralizeOwner := consensusversion.GatewayDecentralizationActive(elections.ResultVersion(electionResult))

	var eb [2]interface{}
	eb[0] = "vsc.network"
	eb[1] = 1

	// review2 HIGH #29: ceil(2N/3), not floor — floor let a sub-2/3 set of
	// gateway signers move funds. totalWeight is the SUM of the assigned
	// stake-proportional weights, not the key count.
	weightThreshold := gatewayWeightThreshold(totalWeight)

	// Build owner + posting AccountAuths per the v0.2.0 decentralization gate
	// (audit A3-2). Active → committee keys only (vsc.dao dropped from owner;
	// posting carries only vsc.network). Inactive (default / v0.2.0 unpinned) →
	// retain the vsc.dao backstop exactly as base 937ae771: owner vsc.dao@threshold
	// (can meet the owner threshold alone) + posting vsc.dao@1 + vsc.network@1.
	var ownerAccountAuths [][2]any
	var postingAccountAuths [][2]any
	if decentralizeOwner {
		ownerAccountAuths = [][2]any{}
		postingAccountAuths = [][2]any{eb}
	} else {
		var o [2]interface{}
		o[0] = "vsc.dao"
		o[1] = weightThreshold // backstop: vsc.dao can meet the owner threshold alone
		var e [2]interface{}
		e[0] = "vsc.dao"
		e[1] = 1
		ownerAccountAuths = [][2]any{o}
		postingAccountAuths = [][2]any{e, eb}
	}

	jsonMetadata := map[string]interface{}{
		"msg":                 "Gateway wallet for the VSC Network",
		"website":             "https://vsc.network",
		"epoch":               electionResult.Epoch,
		"last_block_rotation": bh,
	}

	jsonBytes, _ := json.Marshal(jsonMetadata)

	rotationTx := ms.hiveCreator.UpdateAccount(ms.sconf.GatewayWallet(), &hivego.Auths{
		WeightThreshold: weightThreshold,
		KeyAuths:        gatewayKeys,
		AccountAuths:    ownerAccountAuths,
	}, &hivego.Auths{
		WeightThreshold: weightThreshold,
		KeyAuths:        gatewayKeys,
		AccountAuths:    [][2]any{},
	}, &hivego.Auths{
		WeightThreshold: 1,
		AccountAuths:    postingAccountAuths,
		KeyAuths:        [][2]any{},
	}, string(jsonBytes), "STM8buQNWovTcX7H8yLdYNx82xDddQE9R5MzQDNg4mocScnXTGSkE")

	tx := ms.hiveCreator.MakeTransaction([]hivego.HiveOperation{rotationTx})
	err = ms.hiveCreator.PopulateSigningProps(&tx, []int{int(bh)})

	if err != nil {
		log.Warn("Error populating signing props", "err", err)
		return signingPackage{}, err
	}

	txId, _ := tx.GenerateTrxId()

	return signingPackage{
		Ops:  []hivego.HiveOperation{rotationTx},
		Tx:   tx,
		TxId: txId,
	}, nil
}

// settlementParity reports whether the gateway settlement-parity rules are in
// force at this Hive block. 0 = INERT, so the batch is built exactly as before
// until an operator pins a future height. Deterministic in bh, so every
// cosigner that rebuilds the batch for the same bh reaches the same answer --
// which is required, since they sign only on a matching txid.
func (ms *MultiSig) settlementParity(bh uint64) bool {
	if ms == nil || ms.sconf == nil {
		return false
	}
	h := ms.sconf.ConsensusParams().GatewaySettlementParityHeight
	return h > 0 && bh >= h
}

// withdrawRefundActive resolves WithdrawRefundActive from the election in force
// at bh, the same source GatewayEqualWeightsActive uses. A read error reads as
// inactive: that node then builds the pre-0.17 batch and simply does not match
// its peers that tick (it does not co-sign; nothing is paid twice).
func (ms *MultiSig) withdrawRefundActive(bh uint64) bool {
	if ms == nil || ms.electionDb == nil {
		return false
	}
	election, err := ms.electionDb.GetElectionByHeight(bh)
	if err != nil {
		return false
	}
	return consensusversion.WithdrawRefundActive(elections.ResultVersion(election))
}

// dustLastActive resolves GatewayDustLastActive from the election in force at
// bh. A read error reads as inactive: that node builds the old batch and only
// fails to match its peers that tick.
func (ms *MultiSig) dustLastActive(bh uint64) bool {
	if ms == nil || ms.electionDb == nil {
		return false
	}
	election, err := ms.electionDb.GetElectionByHeight(bh)
	if err != nil {
		return false
	}
	return consensusversion.GatewayDustLastActive(elections.ResultVersion(election))
}

func (ms *MultiSig) executeActions(bh uint64) (signingPackage, error) {
	if bh%ACTION_INTERVAL != 0 {
		return signingPackage{}, errors.New("invalid slot")
	}
	actionFilter := []string{
		"withdraw", "stake", "unstake",
	}
	// 0.20.0 (GatewayDustLastActive, GATEWAY-DUST-STARVE-1): Hive withdrawals
	// below 1.000 come after every other pending action, so dust can never
	// delay a real payout; it is still paid when the batch has room.
	var actions []ledgerDb.ActionRecord
	var err error
	if ms.dustLastActive(bh) {
		actions, err = ms.ledgerActions.GetPendingActionsDustLast(bh, ledgerDb.GatewayDustBelow, actionFilter...)
	} else {
		actions, err = ms.ledgerActions.GetPendingActions(bh, actionFilter...)
	}

	// fmt.Println("Tick actions", actions, err)
	if err != nil {
		return signingPackage{}, err
	}
	if len(actions) == 0 {
		return signingPackage{}, errors.New("no actions to process")
	}
	// review7 C11-a: bound the per-batch action count so a flood of queued
	// actions cannot make this build an unbounded ops slice / oversized L1
	// multisig tx. GetPendingActions is already SetLimit-bounded at the DB
	// layer (C11-b); this is the in-memory backstop, and uses the same
	// deterministic cap so every cosigner reproduces the identical batch. The
	// remainder is processed on subsequent ticks (sorted by block_height, id).
	if len(actions) > ledgerDb.MaxGatewayActionBatch {
		actions = actions[:ledgerDb.MaxGatewayActionBatch]
	}

	ops := []hivego.HiveOperation{}
	stakeBal := uint64(0)
	unstakeBal := uint64(0)
	stakeTxCount := 0
	unstakeTxCount := 0
	executedOps := make([]string, 0)

	// C (gated): executedOps becomes the vsc.actions header's ops list, and
	// settlement marks every id in it "complete". The id used to be appended
	// BEFORE the skip guards below, so a withdrawal the gateway deliberately did
	// NOT pay still settled as paid -- and because the user's L2 debit already
	// happened at withdrawal time, that is value gone with nothing left pending
	// and nothing to retry. The opposite failure to the double-pay, same cause:
	// the header did not say what actually happened.
	//
	// Strictly consensus-affecting, hence the height gate: it changes the
	// header's CONTENTS, and executedOps POSITIONS are the bit indexes of the
	// ClearedOps bitmap below (bs.SetBit(&bs, idx, 1)), so a mixed fleet would
	// compute different cleared sets, different txids, and payouts would stall
	// until it converged. 0 = INERT everywhere today; see
	// params.ConsensusParams.GatewaySettlementParityHeight.
	//
	// Latent, not live: the only non-"hive:" destination ledgerSession.Withdraw
	// will mint is eth:/did:pkh: for assets eth and usdc, which are not
	// core-ledger assets (ledger/types.go: hive, hive_consensus, hbd,
	// hbd_savings), so GetBalance returns 0 and the withdrawal is refused for
	// insufficient balance before any action exists. It arms itself the moment
	// anything credits eth or usdc in the core ledger.
	settlementParity := ms.settlementParity(bh)

	// NEW-GW-2 (F04, row 11): Hive applies a transaction all or nothing, so one
	// transfer it refuses (a destination that does not exist or that Hive's
	// name rule rejects, a memo over its limit) failed the WHOLE batch, and
	// because the same oldest actions are selected every tick, every later
	// payout with it (devnet-proven 11-10: one 0.001 HBD withdrawal froze all
	// Hive payouts). Each withdrawal is now checked against what Hive accepts.
	// One that can NEVER be paid is settled in the header without a transfer
	// (its amount stays in the gateway wallet; the WARN names it for a manual
	// refund), so it can never hold the queue. That is today's settlement of a
	// skipped withdrawal, so it needs no gate, and on a batch with nothing
	// unpayable the header and the transfers are byte-identical to before.
	destinationExists := ms.hiveDestinationsExist(actions)
	transferBytes := 0
	deferWithdrawals := false
	// settleUnpaid lists a withdrawal that will never be paid. Pre-parity every
	// id is already listed (appended at the top of the loop, as before).
	settleUnpaid := func(id string) {
		if settlementParity {
			executedOps = append(executedOps, id)
		}
	}
	// 0.17.0 (WithdrawRefundActive; row 11 funds policy + #329 C, owner 11-28):
	// a withdrawal Hive can never pay is REFUNDED to its sender instead: listed
	// under refunded_ops, never in ops, and credited back at ingest. Below the
	// line nothing here changes.
	refundActive := ms.withdrawRefundActive(bh)
	refundedOps := make([]string, 0)
	refund := func(id string) bool {
		if !refundActive {
			return false
		}
		refundedOps = append(refundedOps, id)
		return true
	}

	for _, action := range actions {
		// ops = append(ops, ms.createWithdrawOps(action)...)

		if !settlementParity {
			executedOps = append(executedOps, action.Id)
		}
		if action.Type == "withdraw" {
			// A destination with no ":" used to panic on splitTo[1] and take
			// the whole gateway tick (and this node's block processing) down.
			// Unreachable today -- every destination Withdraw mints is prefixed
			// -- and ungated because a node that panics produces nothing, so
			// refusing to panic cannot diverge from a node that never did.
			net, to, hasNet := strings.Cut(action.To, ":")
			if !hasNet {
				log.Error("skipping withdraw action: destination has no network prefix",
					"action", action.Id, "to", action.To, "refunded", refund(action.Id))
				continue
			}

			//Safety protection against bad inputs if other protections fail
			if net != "hive" {
				// #329 C, kept as its author designed and tested it: under parity
				// this action is NOT settled, stays pending and is reported by
				// reconcilePendingActions. Open review point PR329-C-QUEUE (11-28):
				// each such action holds one of the oldest-100 batch slots every
				// tick, and 100 of them would freeze every payout; latent until
				// eth/usdc are credited in the core ledger.
				refunded := refund(action.Id)
				log.Error("skipping withdraw action: destination is not a hive account; it will NOT be paid",
					"action", action.Id, "to", action.To, "settled", !settlementParity && !refunded, "refunded", refunded)
				continue
			}
			amt := action.Amount

			amtStr, err := common.FormatAssetAmount(amt, action.Asset)
			if err != nil {
				log.Warn(
					"skipping withdraw action: cannot format amount",
					"action",
					action.Id,
					"asset",
					action.Asset,
					"err",
					err,
					"refunded",
					refund(action.Id),
				)
				continue
			}
			if why := hiveTransferUnpayable(to, action.Memo, destinationExists); why != "" {
				if refund(action.Id) {
					log.Warn("withdrawal cannot be paid on Hive: refunded to its sender",
						"action", action.Id, "to", to, "amount", amtStr, "asset", action.Asset, "reason", why)
				} else {
					log.Warn("withdrawal cannot be paid on Hive: settled without a transfer, its amount stays in the gateway wallet",
						"action", action.Id, "to", to, "amount", amtStr, "asset", action.Asset, "reason", why)
					settleUnpaid(action.Id)
				}
				continue
			}
			// Size budget (parity only): a withdrawal that does not fit this
			// batch waits for the next tick, in order, and is NOT listed, so it
			// is not settled unpaid (#329 C's purpose). Pre-parity every id is
			// already listed, so deferring there would settle it unpaid; the
			// pre-parity batch is built as before.
			if settlementParity {
				size := hiveTransferOpSize(ms.sconf.GatewayWallet(), to, action.Memo)
				if deferWithdrawals || transferBytes+size > maxBatchTransferBytes {
					deferWithdrawals = true
					continue
				}
				transferBytes += size
			}
			op := ms.hiveCreator.Transfer(
				ms.sconf.GatewayWallet(),
				to,
				amtStr,
				ms.toHiveAssetName(action.Asset),
				action.Memo,
			)

			ops = append(ops, op)
			if settlementParity {
				executedOps = append(executedOps, action.Id)
			}
		}

		if action.Type == "stake" {
			stakeBal += uint64(action.Amount)
			stakeTxCount += 1
			if settlementParity {
				executedOps = append(executedOps, action.Id)
			}
		}
		if action.Type == "unstake" {
			unstakeBal += uint64(action.Amount)
			unstakeTxCount += 1
			if settlementParity {
				executedOps = append(executedOps, action.Id)
			}
		}
	}

	if stakeBal > unstakeBal {
		//Must stake
		mustStakeBal := int64(stakeBal - unstakeBal)

		amtStr, err := common.FormatAssetAmount(mustStakeBal, "hbd")
		if err != nil {
			return signingPackage{}, fmt.Errorf("format stake amount: %w", err)
		}

		op := ms.hiveCreator.TransferToSavings(
			ms.sconf.GatewayWallet(),
			ms.sconf.GatewayWallet(),
			amtStr,
			ms.toHiveAssetName("hbd"),
			"Staking "+amtStr+" HBD from "+strconv.Itoa(stakeTxCount)+" transactions",
		)

		ops = append(ops, op)
	} else if unstakeBal > stakeBal {
		//Must unstake
		mustUnstakeBal := int64(unstakeBal - stakeBal)

		amtStr, err := common.FormatAssetAmount(mustUnstakeBal, "hbd")
		if err != nil {
			return signingPackage{}, fmt.Errorf("format unstake amount: %w", err)
		}

		op := ms.hiveCreator.TransferFromSavings(ms.sconf.GatewayWallet(), ms.sconf.GatewayWallet(), amtStr, ms.toHiveAssetName("hbd"), "Unstaking "+amtStr+" HBD from "+strconv.Itoa(unstakeTxCount)+" transactions", int(bh))

		ops = append(ops, op)
	}

	//Stake Ops of any category
	unstakeOps := make([]ledgerDb.ActionRecord, 0)

	for _, action := range actions {
		if action.Type == "unstake" && action.Asset == "hbd" {
			unstakeOps = append(unstakeOps, action)
		}
	}

	slices.SortFunc(
		unstakeOps,
		func(a ledgerDb.ActionRecord, b ledgerDb.ActionRecord) int {
			// audit GV-L7: int(a)-int(b) overflows / inverts sign for large int64
			// amounts → non-transitive order. Compare the int64 amounts directly.
			return cmp.Compare(a.Amount, b.Amount)
		},
	)

	clearedOps := make([]string, 0)

	clearedBal := uint64(0)
	for _, action := range unstakeOps {
		clearedBal += uint64(action.Amount)

		if clearedBal > unstakeBal {
			break
		}
		clearedOps = append(clearedOps, action.Id)
	}

	// A refunded withdrawal is never also settled as paid. Pre-parity every id
	// was listed at the top of the loop, so take the refunded ones out here,
	// before the cleared_ops bit positions are computed.
	if len(refundedOps) > 0 {
		kept := executedOps[:0:0]
		for _, id := range executedOps {
			if !slices.Contains(refundedOps, id) {
				kept = append(kept, id)
			}
		}
		executedOps = kept
	}

	b64Bytes := encodeClearedOps(executedOps, clearedOps)

	actionHeader := ChainAction{
		Ops:         executedOps,
		ClearedOps:  b64Bytes,
		RefundedOps: refundedOps,
	}

	log.Verbose("ChainAction.ClearedOps", "b64", b64Bytes)

	headerBytes, _ := json.Marshal(actionHeader)
	headerStr := string(headerBytes)

	headerOp := ms.hiveCreator.CustomJson([]string{ms.sconf.GatewayWallet()}, []string{}, "vsc.actions", headerStr)

	ops = append([]hivego.HiveOperation{headerOp}, ops...)
	tx := ms.hiveCreator.MakeTransaction(ops)

	ms.hiveCreator.PopulateSigningProps(&tx, []int{int(bh)})

	txId, _ := tx.GenerateTrxId()

	// executeActions is intentionally PURE — it builds the deterministic batch
	// but does not mutate action state. It is called by both the leader
	// (TickActions) and every cosigner (p2p HandleMessage on a sign_request),
	// so a per-node status mutation here was the cosigner split-brain bug: a
	// cosigner marked the batch "processing" in its own DB and, if the leader's
	// broadcast then failed, was left with actions stuck "processing" forever
	// (never re-selected, never completed). Re-selection safety instead comes
	// from L1 settlement (status -> "complete" on the re-ingested vsc.actions
	// header) plus the ACTION_INTERVAL (20 blocks) > tx-expiry (~10 blocks)
	// timing — a re-selected action's prior attempt is, by the next tick, either
	// already settled (and excluded) or permanently expired.

	//Do signing

	return signingPackage{
		Ops:  ops,
		Tx:   tx,
		TxId: txId,
	}, nil
}

// Sync balances between liquid and staked HBD
func (ms *MultiSig) syncBalance(bh uint64) (signingPackage, error) {
	if bh%ACTION_INTERVAL != 0 {
		return signingPackage{}, errors.New("invalid slot")
	}
	//system:sync_balance is the tag that is used to track the system balance
	//Note: when interest is claimed it goes to a separate account
	//This account is considered a "virtual" account.
	balRecord, _ := ms.balanceDb.GetBalanceRecord("system:fr_balance", bh)

	if balRecord != nil {
		// audit GV-L6: guard the bh-SYNC_INTERVAL subtract — on a fresh chain
		// (bh < SYNC_INTERVAL) it underflows to ~MaxUint64, making the freshness
		// check always false and bypassing the "no sync to process" guard.
		if bh < SYNC_INTERVAL || balRecord.BlockHeight > bh-SYNC_INTERVAL {
			return signingPackage{}, errors.New("no sync to process")
		}
	}

	stakedBal := int64(0)
	if balRecord != nil {
		stakedBal = balRecord.HBD_SAVINGS
	}

	totalHbd := int64(0)
	balList := make(map[string]int64, 0)
	balRecords, err := ms.balanceDb.GetAll(bh)
	if err != nil {
		return signingPackage{}, errors.New("balance enumeration failed")
	}
	topBalances := make([]int64, 0)
	for _, record := range balRecords {
		//Don't include any system balances
		if !strings.HasPrefix(record.Account, "system:") {
			totalHbd += int64(record.HBD)
			balList[record.Account] = record.HBD

			topBalances = append(topBalances, int64(record.HBD))

			// fmt.Println("syncBalance - appending", record.Account, record.HBD)
		}
	}
	sort.Slice(topBalances, func(i, j int) bool {
		return topBalances[i] > topBalances[j]
	})

	if len(topBalances) < 6 {

		return signingPackage{}, errors.New("no sync to process")
	}

	totalBal := int64(0)
	for _, bal := range topBalances {
		totalBal = totalBal + bal
	}

	//1/3 of the majority accounts
	stakeAmt := totalBal / 3

	var hbdToStake int64
	var hbdToUnstake int64
	if stakeAmt > stakedBal {
		hbdToStake = stakeAmt - stakedBal
	} else if stakeAmt < stakedBal {
		hbdToUnstake = stakedBal - stakeAmt
	}

	//100.000 HBD to the minimum amount to unstake
	//Or stakedBal is under 150 HBD
	//Adjust minimums as necessary
	var ops []hivego.HiveOperation
	if (hbdToStake > 100_000 || stakedBal < 150_000) && hbdToStake != 0 {
		stakeAmtStr, err := common.FormatAssetAmount(hbdToStake, "hbd")
		if err != nil {
			return signingPackage{}, fmt.Errorf("format stake amount: %w", err)
		}
		op := ms.hiveCreator.TransferToSavings(
			ms.sconf.GatewayWallet(),
			ms.sconf.GatewayWallet(),
			stakeAmtStr,
			ms.toHiveAssetName("hbd"),
			"Staking "+stakeAmtStr+" HBD",
		)

		ops = append(ops, op)
	} else if (hbdToUnstake > 10_000 || stakedBal < 10_000) && hbdToUnstake != 0 {
		unstakeAmtStr, err := common.FormatAssetAmount(hbdToUnstake, "hbd")
		if err != nil {
			return signingPackage{}, fmt.Errorf("format unstake amount: %w", err)
		}
		op := ms.hiveCreator.TransferFromSavings(ms.sconf.GatewayWallet(), ms.sconf.GatewayWallet(), unstakeAmtStr, ms.toHiveAssetName("hbd"), "Unstaking "+unstakeAmtStr+" HBD", int(bh+1))

		ops = append(ops, op)
	}

	if len(ops) > 0 {
		header := map[string]interface{}{
			"stake_amt":   hbdToStake,
			"unstake_amt": hbdToUnstake,
		}

		headerBytes, _ := json.Marshal(header)

		headerOp := ms.hiveCreator.CustomJson(
			[]string{ms.sconf.GatewayWallet()},
			[]string{},
			"vsc.fr_sync",
			string(headerBytes),
		)

		ops = append([]hivego.HiveOperation{headerOp}, ops...)

		tx := ms.hiveCreator.MakeTransaction(ops)

		ms.hiveCreator.PopulateSigningProps(&tx, []int{int(bh)})

		txId, _ := tx.GenerateTrxId()

		return signingPackage{
			Ops:  ops,
			Tx:   tx,
			TxId: txId,
		}, nil
		// return ops
	}

	return signingPackage{}, errors.New("no sync to process")
}

// Automatic function to claim HBD interest
func (ms *MultiSig) ClaimHBDInterest() {

}

func (ms *MultiSig) getThreshold() (int, []string, []int, error) {
	accountData, err := getAccounts(ms.accountClient, []string{ms.sconf.GatewayWallet()})

	if err != nil {
		return 0, nil, nil, err
	}
	if len(accountData) == 0 {
		return 0, nil, nil, errors.New("account not found")
	}
	gatewayAccount := accountData[0]

	publicKeys := make([]string, 0)
	weights := make([]int, 0)
	for _, key := range gatewayAccount.Owner.KeyAuths {
		// HIVE-API-MALFORMED-REPLY-CRASH-1: a malformed key_auths entry from an
		// API is an error, never a panic.
		if len(key) < 2 {
			return 0, nil, nil, fmt.Errorf("gateway owner key_auths entry %v: want [key, weight]", key)
		}
		pub, ok1 := key[0].(string)
		w, ok2 := key[1].(float64)
		if !ok1 || !ok2 {
			return 0, nil, nil, fmt.Errorf("gateway owner key_auths entry %v: want [string, number]", key)
		}
		publicKeys = append(publicKeys, pub)
		weights = append(weights, int(w))
	}

	return gatewayAccount.Owner.WeightThreshold, publicKeys, weights, nil
}

func (ms *MultiSig) waitForSigs(
	ctx context.Context,
	tx hivego.HiveTransaction,
	hivetxId string,
) ([]string, uint64, error) {
	threshold, publicList, weights, thErr := ms.getThreshold()
	if thErr != nil || threshold <= 0 {
		// review2 HIGH #80: with threshold==0 the collection loop
		// `for threshold > signedWeight` exits immediately and returns 0
		// signatures, which the callers then treat as "fully signed".
		return nil, 0, fmt.Errorf("getThreshold failed: %w (threshold=%d)", thErr, threshold)
	}
	txId, err := tx.GenerateTrxId()
	if err != nil {
		return nil, 0, err
	}
	// Capture the channel once, locally. The collector goroutine below reads
	// from this local — never from msgChan — so it cannot block forever on a
	// nil read after the caller deletes the map entry on return (the leak this
	// guards against).
	ch := ms.getMsgChan(txId)
	if ch == nil {
		return nil, 0, errors.New("no channel for txId")
	}

	txBytes, err := hivego.SerializeTx(tx)

	if err != nil {
		return nil, 0, err
	}
	txHash, err := hivego.HashTxForSig(txBytes, ms.sconf.HiveChainId())
	if err != nil {
		return nil, 0, err
	}

	type collectResult struct {
		sigs   []string
		weight uint64
	}
	// Buffered so the collector can always hand back its result and exit, even
	// if the parent already returned via ctx timeout — no goroutine leak.
	resCh := make(chan collectResult, 1)

	go func() {
		signedWeight := uint64(0)
		sigs := make([]string, 0)
		// H3 (RV re-verify): backstop recover. This collector goroutine processes
		// `sign_response` messages that ANY peer can send (ValidateMessage only
		// gates `sign_request`), and a panic here has no parent recover — it would
		// crash the whole node. The R-zero guard in RecoverPublicKey closes the
		// known nil-panic; this recover ensures any future panic in the signer
		// path degrades to a dropped collection round (best-effort result handed
		// back so waitForSigs does not block) instead of taking down the process.
		defer func() {
			if r := recover(); r != nil {
				log.Error("waitForSigs collector recovered from panic (dropping this collection round)", "err", r)
				select {
				case resCh <- collectResult{sigs, signedWeight}:
				default:
				}
			}
		}()
		// S1: dedup on the recovered signer pubkey, not on the raw signature
		// string. ECDSA sigs are malleable — a single signer can submit (r,s)
		// and (r,N-s,v^1) which differ as strings but recover the same pubkey;
		// without this map the signer's weight is counted twice. RecoverPublicKey
		// additionally rejects high-S sigs so the malleated form never reaches
		// here, but we still key dedup on pubkey for defense in depth.
		signedByPubKey := make(map[string]struct{})
		for uint64(threshold) > signedWeight {
			select {
			case <-ctx.Done():
				// Timed out / cancelled: hand back what we have and exit.
				resCh <- collectResult{sigs, signedWeight}
				return
			case msg := <-ch:
				if msg == nil {
					continue
				}
				if msg.Type == "sign_response" {
					sigRes := signResponse{}
					err := json.Unmarshal([]byte(msg.Data), &sigRes)

					if err != nil {
						continue
					}
					for _, sig := range []string{sigRes.Sig, sigRes.NextSig} {
						pubKey, err := RecoverPublicKey(sig, txHash)
						if err != nil {
							continue
						}
						idx := slices.Index(publicList, pubKey)
						if idx != -1 {
							if _, already := signedByPubKey[pubKey]; !already {
								signedByPubKey[pubKey] = struct{}{}
								sigs = append(sigs, sig)
								signedWeight = signedWeight + uint64(weights[idx])
							}
							break // one key per node: a second one would be more than Hive needs
						}
					}
				}
			}
		}

		resCh <- collectResult{sigs, signedWeight}
	}()

	// sigs/signedWeight are owned exclusively by the collector goroutine and
	// only ever read here after it sends them on resCh — so there is no
	// concurrent read/write of the slice or counter.
	select {
	case <-ctx.Done():
		res := <-resCh
		log.Verbose("waitForSigs: collect timeout", "weight", res.weight)
		return res.sigs, res.weight, nil
	case res := <-resCh:
		log.Verbose("waitForSigs: collected needed sigs", "weight", res.weight)
		return res.sigs, res.weight, nil
	}
}

func (ms *MultiSig) waitCheckBh(INTERVAL uint64, blockHeight uint64) error {
	if blockHeight%INTERVAL != 0 {
		return errors.New("invalid interval")
	}

	if blockHeight > ms.bh {
		// GW-STALE-SIGN-1: too far ahead of what THIS node has processed.
		// This used to return nil (accept), so a co-signer whose processed
		// height trailed the Hive head by more than 10 blocks rebuilt the
		// batch from state in which an already-mined batch was still
		// "pending" and signed a second, different valid payout of the same
		// withdrawals (fresh ref block, fresh expiry). Refuse instead: the
		// requester retries at the next interval, by which time this node
		// has caught up. Within 10 blocks we still wait for the height to
		// be processed, below.
		if blockHeight > ms.bh+10 {
			return errors.New("too far into future")
		}

		var clear bool
		for i := 0; i < 20; i++ {
			if ms.bh == blockHeight {
				clear = true
				break
			}
			time.Sleep(time.Second)
		}
		if !clear {
			return errors.New("timeout waiting for block height")
		}
		// review2 LOW #113: ms.bh-10 underflows to ~1.8e19 when the node
		// is below block 10, rejecting every early block as "too far into
		// past". blockHeight+10 < ms.bh is the same check without underflow.
	} else if blockHeight+10 < ms.bh {
		return errors.New("too far into past")
	}

	return nil
}

// signResponse signs tx with both of this node's gateway keys. The wallet lists
// the keys of its last rotation, so until the one after this node's new key was
// announced only the old key counts; the collector takes the one listed.
func (ms *MultiSig) signResponse(tx hivego.HiveTransaction, txId string) (signResponse, error) {
	old, next, err := ms.identity.GatewayKeys()
	if err != nil {
		log.Error("failed to derive the gateway keys", "err", err)
		return signResponse{}, err
	}
	sig, err := tx.Sign(*old, ms.hiveClient.ChainID)
	if err != nil {
		return signResponse{}, err
	}
	nextSig, err := tx.Sign(*next, ms.hiveClient.ChainID)
	return signResponse{TxId: txId, Sig: sig, NextSig: nextSig}, err
}

func (ms *MultiSig) toHiveAssetName(asset string) string {
	// TODO: transition to NAI format instead of strings
	if ms.sconf.OnTestnet() || ms.sconf.OnDevnet() {
		switch asset {
		case "hive":
			return "TESTS"
		case "hbd":
			return "TBD"
		default:
			return ""
		}
	} else {
		return strings.ToUpper(asset)
	}
}

var _ a.Plugin = &MultiSig{}

func New(
	sconf systemconfig.SystemConfig,
	witnessDb witnesses.Witnesses,
	electionDb elections.Elections,
	ledgerActions ledgerDb.BridgeActions,
	balanceDb ledgerDb.Balances,
	hiveCreator hive.HiveTransactionCreator,
	hiveConsumer *blockconsumer.HiveConsumer,
	p2p *libp2p.P2PServer,
	se *stateEngine.StateEngine,
	identityConfig common.IdentityConfig,
	hiveClient *hivego.HiveRpcNode,
) *MultiSig {
	// C11-c: a mainnet node must use the canonical consensus intervals,
	// regardless of any VSC_GATEWAY_*_INTERVAL env value.
	enforceMainnetIntervals(sconf.OnMainnet())
	return &MultiSig{
		witnessDb:     witnessDb,
		electionDb:    electionDb,
		ledgerActions: ledgerActions,
		balanceDb:     balanceDb,
		hiveCreator:   hiveCreator,
		hiveConsumer:  hiveConsumer,
		p2p:           p2p,
		se:            se,
		identity:      identityConfig,
		sconf:         sconf,
		hiveClient:    hiveClient,
		accountClient: hiveClient,

		msgChan: make(map[string]chan *p2pMessage),
	}
}

// sigRespSeen admits one sign_response per author per txId to the collector
// (NEW-GW-5). Package-level: txIds are unique per batch, and a process runs
// one gateway.
var sigRespSeen = admission.NewSeen()

// encodeClearedOps is the vsc.actions header's cleared_ops bitmap: bit idx set
// when executedOps[idx] is a cleared (instant) unstake. The ingest decodes it
// with base64.RawURLEncoding (ledger-system IndexActions), so it must be
// encoded with the same alphabet. It used RawStdEncoding: from 8 adjacent set
// bits the bitmap contains '/' or '+', the URL decoder fails (its error is
// discarded) and returns no bytes or only a prefix, and a prefix shifts every
// bit to a lower position. Unreachable so far: unstake action records carry
// asset "hbd_savings" (ledger-system utils.go) while the clearing loop above
// selects asset "hbd", so no bit is ever set and the bitmap is "" in both
// alphabets. Same bytes on chain today; the trap is gone if clearing ever
// starts selecting. Pinned by header_roundtrip_test.go.
func encodeClearedOps(executedOps []string, clearedOps []string) string {
	bs := big.Int{}
	for idx, id := range executedOps {
		if slices.Contains(clearedOps, id) {
			bs.SetBit(&bs, idx, 1)
		}
	}
	return base64.RawURLEncoding.EncodeToString(bs.Bytes())
}
