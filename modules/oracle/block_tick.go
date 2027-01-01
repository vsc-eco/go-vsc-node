package oracle

import (
	"slices"
	"vsc-node/lib/utils"
	"vsc-node/modules/common/params"
	"vsc-node/modules/db/vsc/elections"
	"vsc-node/modules/oracle/chain"
	"vsc-node/modules/oracle/p2p"
	stateEngine "vsc-node/modules/state-processing"
)

const blockHeightThreshold = 10

var (
	// _ BlockTickHandler = &price.PriceOracle{}
	_ BlockTickHandler = &chain.ChainOracle{}
)

type BlockTickHandler interface {
	HandleBlockTick(p2p.BlockTickSignal, p2p.OracleP2PSpec)
}

// refreshMemberPeers rebuilds the member map every 10 blocks and at once when a new
// election is stored, like the block topic's. A read error keeps the previous map.
func (o *Oracle) refreshMemberPeers(bh uint64) {
	mark := o.stateEngine.ElectionsStoredMark()
	if _, _, known := o.memberPeers.Lookup(""); known && bh%10 != 0 && mark == o.memberPeersMark.Load() {
		return
	}
	m, err := o.stateEngine.ElectionMemberPeers(bh)
	if err != nil {
		o.logger.Debug("oracle topic member map not refreshed", "bh", bh, "err", err)
		return
	}
	o.memberPeers.Store(m)
	o.memberPeersMark.Store(mark)
}

func (o *Oracle) blockTick(bh uint64, headHeight *uint64) {
	if headHeight == nil {
		return
	}

	if bh > *headHeight {
		return
	}

	blockDiff := *headHeight - bh
	if blockDiff > blockHeightThreshold {
		return
	}

	o.refreshMemberPeers(bh)

	slotInfo := stateEngine.CalculateSlotInfo(bh)
	schedule := o.stateEngine.GetSchedule(slotInfo.StartHeight)

	var witnessSlot *stateEngine.WitnessSlot
	for _, slot := range schedule {
		if slot.SlotHeight == slotInfo.StartHeight {
			witnessSlot = &slot
			break
		}
	}

	// get elected members — use bh (not headHeight) to match the schedule lookup above
	result, err := o.electionDb.GetElectionByHeight(bh)
	if err != nil {
		o.logger.Error("failed to get currently elected members", "err", err)
		return
	}

	members := result.ElectionDataInfo.Members
	memberAccounts := utils.Map(
		members,
		func(e elections.ElectionMember) string { return e.Account },
	)

	var (
		username = o.conf.Get().HiveUsername
		// isAvgPriceBroadcastTick = *headHeight%priceOracleBroadcastInterval == 0
		isChainRelayTick = bh%chainRelayInterval == 0
		isWitness        = slices.Contains(memberAccounts, username)
		isProducer       = witnessSlot != nil &&
			witnessSlot.Account == username
	)

	// N4: the BTC solvency watch checks at each checkpoint (solvency_watch.go).
	if isWitness && bh%params.BTC_SOLVENCY_CHECK_EVERY == 0 {
		o.startBtcSolvencyCheck(bh)
	}

	signal := p2p.BlockTickSignal{
		IsProducer:     isProducer,
		IsWitness:      isWitness,
		BlockHeight:    bh,
		ElectedMembers: members,
	}

	// if isAvgPriceBroadcastTick {
	// 	go o.priceOracle.HandleBlockTick(signal, o)
	// }

	if isChainRelayTick {
		o.chainRelays.Add(1)
		go func() {
			defer o.chainRelays.Add(-1)
			o.chainOracle.HandleBlockTick(signal, o)
		}()
	}
}
