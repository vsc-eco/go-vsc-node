package gqlgen

import (
	"context"
	"errors"
	"testing"

	"vsc-node/modules/db/vsc/hive_blocks"
	stateEngine "vsc-node/modules/state-processing"
)

type recordingHiveBlocks struct {
	hive_blocks.HiveBlocks
	highest uint64
	asked   []uint64
}

func (r *recordingHiveBlocks) GetHighestBlock() (uint64, error) { return r.highest, nil }
func (r *recordingHiveBlocks) GetBlock(h uint64) (hive_blocks.HiveBlock, error) {
	r.asked = append(r.asked, h)
	return hive_blocks.HiveBlock{}, errors.New("stop here")
}

// H26 (row 53): the dry run's block context is the newest PROCESSED block (the
// state its sessions read), not the newest stored one.
func TestSimulateUsesProcessedBlock(t *testing.T) {
	in := SimulateContractCallsInput{
		Calls:         []SimulateContractCallInput{{ContractID: "vscX", Action: "noop", Payload: "", RcLimit: 100}},
		RequiredAuths: []string{"hive:alice"},
	}
	hb := &recordingHiveBlocks{highest: 120}
	se := &stateEngine.StateEngine{}
	se.SetLastProcessedHeightForTest(100)
	r := &queryResolver{Resolver: &Resolver{HiveBlocks: hb, StateEngine: se}}
	_, _ = r.simulateContractCallsOn(context.Background(), in, nil)
	if len(hb.asked) == 0 || hb.asked[0] != 100 {
		t.Fatalf("dry run read block %v, want the processed block 100 (stored head 120)", hb.asked)
	}
	// Nothing processed yet (start-up): the newest stored block, as before.
	hb2 := &recordingHiveBlocks{highest: 120}
	r2 := &queryResolver{Resolver: &Resolver{HiveBlocks: hb2, StateEngine: &stateEngine.StateEngine{}}}
	_, _ = r2.simulateContractCallsOn(context.Background(), in, nil)
	if len(hb2.asked) == 0 || hb2.asked[0] != 120 {
		t.Fatalf("start-up dry run read block %v, want the stored head 120", hb2.asked)
	}
}
