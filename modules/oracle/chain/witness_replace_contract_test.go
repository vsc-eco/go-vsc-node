package chain

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ipfs/boxo/ipld/merkledag"
	uio "github.com/ipfs/boxo/ipld/unixfs/io"
)

// The replace path took the contract ID from the peer and never compared it with
// this node's contract, while the add path did (chain_witness.go, "Verify the
// contract ID matches our local config"). A peer could deploy a contract with a
// junk header at its stored tip and have the witnesses sign an oracle
// replaceBlocks against it: an RC-free, slot-budget-free oracle transaction that
// takes the oracle's next nonce.

// replaceTestRelay is a chain whose canonical header differs from the one the
// contract stores, so the witness's own reorg walk-back finds a reorg.
type replaceTestRelay struct{ *rangeTestRelay }

func (r replaceTestRelay) GetCanonicalBlockHeader(uint64) (string, error) {
	return strings.Repeat("bb", 80), nil
}
func (r replaceTestRelay) Clone() chainRelay { return r }

// withReorgedTip gives every contract the witness reads ("fixedOutputState"
// serves one state for any ID) a stored height h and a header at h that is not
// the chain's.
func withReorgedTip(t *testing.T, c *ChainOracle, h uint64) {
	t.Helper()
	da, err := rangeTestSharedDA()
	if err != nil {
		t.Fatalf("datalayer: %v", err)
	}
	ctx := context.Background()
	height := merkledag.NewRawNode([]byte("1000"))
	junk := merkledag.NewRawNode([]byte(strings.Repeat("\xaa", 80)))
	root := uio.NewDirectory(da.DagServ)
	for key, node := range map[string]*merkledag.RawNode{lastHeightStateKey: height, "b-1000": junk} {
		if err := da.DagServ.Add(ctx, node); err != nil {
			t.Fatal(err)
		}
		if err := root.AddChild(ctx, key, node); err != nil {
			t.Fatal(err)
		}
	}
	rootNode, err := root.GetNode()
	if err != nil {
		t.Fatal(err)
	}
	if err := da.DagServ.Add(ctx, rootNode); err != nil {
		t.Fatal(err)
	}
	c.contractState = &fixedOutputState{stateMerkle: rootNode.Cid().String()}
	c.da = da
	if got, err := c.getContractBlockHeight("any"); err != nil || got != h {
		t.Fatalf("contract height setup: got %d err %v, want %d", got, err, h)
	}
}

func replaceAsk(c *ChainOracle, contractId string) (*chainRelayResponse, error) {
	req, _ := json.Marshal(chainRelayRequest{ContractId: contractId, NetId: "vsc-mainnet", Nonce: 7})
	return witnessChainData(c, &chainOracleMessage{
		MessageType: signatureRequest,
		SessionID:   "BTC-1000-replace",
		Payload:     req,
	})
}

func TestWitnessReplaceSignsOnlyItsOwnContract(t *testing.T) {
	c := rangeTestWitness(t, &rangeTestRelay{})
	c.chainRelayers["BTC"] = replaceTestRelay{&rangeTestRelay{}}
	withReorgedTip(t, c, 1000)

	// Control: the node's own contract with a reorged tip is signed, so the
	// refusal below is the contract check and not a harness failure.
	if resp, err := replaceAsk(c, "vsc1btcmap"); !signed(resp, err) {
		t.Fatalf("own contract with a reorged tip not signed: %v", err)
	}

	resp, err := replaceAsk(c, "vsc1attackercontract")
	if signed(resp, err) {
		t.Fatal("witness signed an oracle replaceBlocks for a contract that is not its own")
	}
	if err == nil || !strings.Contains(err.Error(), "contract ID mismatch") {
		t.Fatalf("want a contract ID mismatch refusal, got %v", err)
	}
}
