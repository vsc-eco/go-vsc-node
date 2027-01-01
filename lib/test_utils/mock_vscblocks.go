package test_utils

import (
	"fmt"
	"vsc-node/modules/aggregate"
	vscBlocks "vsc-node/modules/db/vsc/vsc_blocks"

	"go.mongodb.org/mongo-driver/mongo"
)

type MockVscBlocksDb struct {
	aggregate.Plugin
	Blocks []vscBlocks.VscHeaderRecord
}

func (m *MockVscBlocksDb) StoreHeader(header vscBlocks.VscHeaderRecord) error {
	for i, b := range m.Blocks { // as the collection: one row per id, one per slot
		if b.Id == header.Id {
			m.Blocks[i] = header
			return nil
		}
		if b.SlotHeight == header.SlotHeight {
			return mongo.CommandError{Code: 11000, Message: "E11000 duplicate key: slot_height"}
		}
	}
	m.Blocks = append(m.Blocks, header)
	return nil
}

func (m *MockVscBlocksDb) GetBlockByHeight(height uint64) (*vscBlocks.VscHeaderRecord, error) {
	for _, b := range m.Blocks {
		if uint64(b.SlotHeight) == height {
			return &b, nil
		}
	}
	return nil, fmt.Errorf("block not found at height %d", height)
}

func (m *MockVscBlocksDb) GetBlockById(id string) (*vscBlocks.VscHeaderRecord, error) {
	for _, b := range m.Blocks {
		if b.Id == id {
			return &b, nil
		}
	}
	return nil, fmt.Errorf("block not found: %s", id)
}

func (m *MockVscBlocksDb) GetBlocksByElection(epoch uint64) ([]vscBlocks.VscHeaderRecord, error) {
	var results []vscBlocks.VscHeaderRecord
	for _, b := range m.Blocks {
		if b.Epoch == epoch {
			results = append(results, b)
		}
	}
	return results, nil
}

func (m *MockVscBlocksDb) GetBlocksInSlotRange(fromSlot uint64, toSlot uint64) ([]vscBlocks.VscHeaderRecord, error) {
	if toSlot < fromSlot {
		return nil, nil
	}
	var results []vscBlocks.VscHeaderRecord
	for _, b := range m.Blocks {
		s := uint64(b.SlotHeight)
		if s >= fromSlot && s <= toSlot {
			results = append(results, b)
		}
	}
	return results, nil
}
