package streamer

import (
	"testing"

	"github.com/vsc-eco/hivego"
)

// C0-L4 (R1b lead, 11-30): the cross-check compared block ids, transaction ids
// and Magi operations, but not the header fields the node stores from the
// FIRST copy: Timestamp (a Magi tx's timestamp, which contracts read as
// block.timestamp) and Witness (the HBD price-feed tracker). A provider that
// serves the honest block with a forged timestamp or witness passed the check.
type hdrAPI struct {
	vopsAPI
	liar bool
}

func (p *hdrAPI) GetBlockRange(start, count int) ([]hivego.Block, error) {
	out := []hivego.Block{}
	for i := 0; i < count; i++ {
		b := vopsSavingsBlock(start + i)
		b.Timestamp, b.Witness, b.TransactionMerkleRoot = "2026-11-30T20:00:00", "honestwitness", "aa"
		if p.liar {
			b.Timestamp, b.Witness = "2099-01-01T00:00:00", "mallory"
		}
		out = append(out, b)
	}
	return out, nil
}

func TestH4_ForgedHeaderNeedsASecondProvider(t *testing.T) {
	liar := &hdrAPI{liar: true}
	s, _ := newVopsStreamer(liar)
	s.SetProviders([]BlockClient{liar, &hdrAPI{}, &hdrAPI{}})

	// The liar serves the first copy; an honest provider is asked to confirm.
	s.firstIdx = 0
	blocks, err := s.fetchBlockBatch(1001, 1)
	if err != nil || s.servedBy != 1 || blocks[0].Witness != "mallory" {
		t.Fatalf("setup: first copy not from the liar (servedBy %d, err %v)", s.servedBy, err)
	}
	if ok, _ := s.crossCheckBatch(1001, blocks); ok {
		t.Fatalf("a block with a forged timestamp %q and witness %q, served by one provider, was accepted", blocks[0].Timestamp, blocks[0].Witness)
	}

	// Control: an honest first copy is still confirmed.
	s.firstIdx = 1
	blocks, err = s.fetchBlockBatch(1001, 1)
	if err != nil || blocks[0].Witness != "honestwitness" {
		t.Fatalf("setup: first copy not honest (%v)", err)
	}
	if ok, _ := s.crossCheckBatch(1001, blocks); !ok {
		t.Fatal("an honest block was refused")
	}
}
