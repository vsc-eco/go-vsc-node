package state_engine

import (
	"errors"
	"fmt"
	"testing"

	"vsc-node/modules/db/vsc/elections"
	"vsc-node/modules/db/vsc/hive_blocks"
)

// SCHEDULE-SEED-READERR-1 (row 27), transient half: node B's read of the
// round-start block fails ONCE, then succeeds. Fixed: B retries and computes
// the same schedule as A. Unfixed: B falls back to the "VSC.NETWORK" seed and
// disagrees on most slots. (A block that is simply not stored, ErrNoDocuments,
// keeps the default seed on purpose; that source is closed by the H18
// streamer contiguity check.)
type flakyHiveBlocks struct {
	hive_blocks.HiveBlocks
	fails int
}

func (f *flakyHiveBlocks) GetBlock(n uint64) (hive_blocks.HiveBlock, error) {
	if f.fails > 0 {
		f.fails--
		return hive_blocks.HiveBlock{}, errors.New("transient mongo error")
	}
	return hive_blocks.HiveBlock{BlockNumber: n, BlockID: fmt.Sprintf("0000%08x-real-hive-block-id", n)}, nil
}

func TestFailStop_ScheduleSeedTransientRead(t *testing.T) {
	round := 4 * CONSENSUS_SPECS.ScheduleLength
	e := elections.ElectionResult{
		ElectionCommonInfo: elections.ElectionCommonInfo{Epoch: 1},
		ElectionDataInfo:   elections.ElectionDataInfo{Members: schedMembers("alice", "bob", "carol", "dave", "erin", "frank", "gina", "hank")},
	}
	e.BlockHeight = round - 100
	nodeA := &StateEngine{electionDb: &schedElectionDb{rows: []elections.ElectionResult{e}}, hiveBlocks: &flakyHiveBlocks{}}
	nodeB := &StateEngine{electionDb: &schedElectionDb{rows: []elections.ElectionResult{e}}, hiveBlocks: &flakyHiveBlocks{fails: 1}}
	schedA, _ := nodeA.computeSchedule(round)
	schedB, _ := nodeB.computeSchedule(round)
	differ := 0
	for s := round; s < round+CONSENSUS_SPECS.ScheduleLength; s += CONSENSUS_SPECS.SlotLength {
		if schedSlotAccount(t, schedA, s) != schedSlotAccount(t, schedB, s) {
			differ++
		}
	}
	if differ != 0 {
		t.Fatalf("one transient read fault gave node B a different producer for %d slots of the round", differ)
	}
}
