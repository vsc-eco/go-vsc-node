package chain

// A witness signs a BTC header relay only for the range the producer itself
// would relay: the blocks right after the contract's stored height, up to this
// witness's own valid height (tip minus the validity threshold).
// ORACLE-WITNESS-ANY-RANGE-1 and ORACLE-WITNESS-TIP-MARGIN-1: any libp2p peer
// can send a signature request (message_handler.go has no sender check), so
// the range is the only thing the witness can judge.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	DataLayer "vsc-node/lib/datalayer"
	"vsc-node/lib/vsclog"
	"vsc-node/modules/aggregate"
	"vsc-node/modules/common"
	systemconfig "vsc-node/modules/common/system-config"
	"vsc-node/modules/db/vsc/contracts"
	"vsc-node/modules/db/vsc/witnesses"
	p2pInterface "vsc-node/modules/p2p"

	"github.com/ipfs/boxo/ipld/merkledag"
	uio "github.com/ipfs/boxo/ipld/unixfs/io"
)

type rangeTestBlock struct{ h uint64 }

func (b rangeTestBlock) Type() string        { return "BTC" }
func (b rangeTestBlock) BlockHeight() uint64 { return b.h }
func (b rangeTestBlock) Serialize() (string, error) {
	var raw [80]byte
	raw[0] = byte(b.h)
	raw[1] = byte(b.h >> 8)
	return hex.EncodeToString(raw[:]), nil
}

// rangeTestRelay is a bitcoind with tip `tip` and validity threshold
// `threshold` (2 on mainnet). Like the real ChainData it caps at the cutoff it
// is given and cannot serve a block above the tip.
type rangeTestRelay struct {
	tip, threshold uint64
	served         []uint64
}

func (r *rangeTestRelay) Init(systemconfig.SystemConfig) error           { return nil }
func (r *rangeTestRelay) Symbol() string                                 { return "BTC" }
func (r *rangeTestRelay) ContractId() string                             { return "vsc1btcmap" }
func (r *rangeTestRelay) SetContractId(string)                           {}
func (r *rangeTestRelay) Configure(string, string, string)               {}
func (r *rangeTestRelay) GetCanonicalBlockHeader(uint64) (string, error) { return "", nil }
func (r *rangeTestRelay) Clone() chainRelay                              { return r }
func (r *rangeTestRelay) AutoReorgDetection() bool                       { return false }
func (r *rangeTestRelay) GetLatestValidHeight() (chainState, error) {
	return chainState{blockHeight: r.tip - r.threshold}, nil
}
func (r *rangeTestRelay) ChainData(_ context.Context, start, count, cutoff uint64) ([]chainBlock, error) {
	if cutoff < start {
		return nil, fmt.Errorf("cutoff %d behind start %d", cutoff, start)
	}
	stop := start + count
	if stop > cutoff+1 {
		stop = cutoff + 1
	}
	out := []chainBlock{}
	r.served = r.served[:0]
	for h := start; h < stop; h++ {
		if h > r.tip {
			return nil, fmt.Errorf("block %d above tip %d", h, r.tip)
		}
		out = append(out, rangeTestBlock{h: h})
		r.served = append(r.served, h)
	}
	return out, nil
}

func rangeTestWitness(t *testing.T, relay *rangeTestRelay) *ChainOracle {
	t.Helper()
	conf := common.NewIdentityConfig(t.TempDir())
	if err := conf.Init(); err != nil {
		t.Fatalf("identity config init: %v", err)
	}
	return &ChainOracle{
		ctx:               context.Background(),
		logger:            vsclog.Module("witness-range-test"),
		chainRelayers:     map[string]chainRelay{"BTC": relay},
		conf:              conf,
		recentlyWitnessed: make(map[string]time.Time),
	}
}

func rangeTestAsk(c *ChainOracle, start, end, nonce uint64) (*chainRelayResponse, error) {
	req, _ := json.Marshal(chainRelayRequest{ContractId: "vsc1btcmap", NetId: "vsc-mainnet", Nonce: nonce})
	return witnessChainData(c, &chainOracleMessage{
		MessageType: signatureRequest,
		SessionID:   fmt.Sprintf("BTC-1000-%d-%d", start, end),
		Payload:     req,
	})
}

func signed(resp *chainRelayResponse, err error) bool {
	return err == nil && resp != nil && resp.Signature != ""
}

var (
	rangeTestDAOnce sync.Once
	rangeTestDA     *DataLayer.DataLayer
	rangeTestDAErr  error
)

// rangeTestSharedDA: the datalayer opens a fixed ./data/badger, so one per
// process.
func rangeTestSharedDA() (*DataLayer.DataLayer, error) {
	rangeTestDAOnce.Do(func() {
		dir, err := os.MkdirTemp("", "witness-range-da")
		if err != nil {
			rangeTestDAErr = err
			return
		}
		identityConfig, p2pConfig := common.NewIdentityConfig(dir), p2pInterface.NewConfig()
		p2p := p2pInterface.New(witnesses.NewEmptyWitnesses(), p2pConfig, identityConfig, systemconfig.MocknetConfig(), nil)
		da := DataLayer.New(p2p)
		agg := aggregate.New([]aggregate.Plugin{identityConfig, p2pConfig, p2p, da})
		if err := agg.Init(); err != nil {
			rangeTestDAErr = err
			return
		}
		if _, err := agg.Start().Await(context.Background()); err != nil {
			rangeTestDAErr = err
			return
		}
		rangeTestDA = da
	})
	return rangeTestDA, rangeTestDAErr
}

// withContractHeight gives the witness a contract whose stored BTC height
// ("h") is h, read through the real getContractBlockHeight path.
func withContractHeight(t *testing.T, c *ChainOracle, h uint64) {
	t.Helper()
	da, err := rangeTestSharedDA()
	if err != nil {
		t.Fatalf("datalayer: %v", err)
	}
	ctx := context.Background()
	val := merkledag.NewRawNode([]byte(fmt.Sprintf("%d", h)))
	if err := da.DagServ.Add(ctx, val); err != nil {
		t.Fatal(err)
	}
	root := uio.NewDirectory(da.DagServ)
	if err := root.AddChild(ctx, lastHeightStateKey, val); err != nil {
		t.Fatal(err)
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
	got, err := c.getContractBlockHeight("vsc1btcmap")
	if err != nil || got != h {
		t.Fatalf("contract height setup: got %d err %v, want %d", got, err, h)
	}
}

type failingOutputState struct{ contracts.ContractState }

func (failingOutputState) GetLastOutput(string, uint64) (contracts.ContractOutput, error) {
	return contracts.ContractOutput{}, errors.New("mongo down")
}

// The honest producer relays contract height + 1 up to tip - 2. A range up to
// the tip puts 0-confirmation headers into the contract; with autoReorg off
// (mainnet BTC) an orphaned one stops the relay.
func TestWitnessKeepsItsOwnTipMargin(t *testing.T) {
	relay := &rangeTestRelay{tip: 100, threshold: 2}
	c := rangeTestWitness(t, relay)
	withContractHeight(t, c, 94)

	if resp, err := rangeTestAsk(c, 95, 98, 7); !signed(resp, err) {
		t.Fatalf("honest range 95-98 (up to tip-2) must be signed, got %v %v", resp, err)
	}
	for _, end := range []uint64{99, 100} {
		if resp, err := rangeTestAsk(c, 95, end, 7); signed(resp, err) {
			t.Fatalf("range 95-%d passes the witness's valid height 98 and was signed (served %v)", end, relay.served)
		}
	}
}

// A witness whose bitcoind is a block behind the producer's refuses the
// producer's range; the round retries at the next relay tick.
func TestWitnessBehindTheProducerRefuses(t *testing.T) {
	relay := &rangeTestRelay{tip: 99, threshold: 2} // producer sees tip 100, relays to 98
	c := rangeTestWitness(t, relay)
	withContractHeight(t, c, 94)
	if resp, err := rangeTestAsk(c, 95, 98, 7); signed(resp, err) {
		t.Fatalf("witness with valid height 97 signed a range ending at 98")
	}
	relay.tip = 100 // its node catches up
	if resp, err := rangeTestAsk(c, 95, 98, 7); !signed(resp, err) {
		t.Fatalf("after catching up the witness must sign 95-98, got %v %v", resp, err)
	}
}

// An old range fails in addBlocks ("block sequence incorrect") but still
// consumes the oracle nonce and every witness's RPC fetches, at nonces the
// requester picks.
func TestWitnessSignsOnlyTheNextRange(t *testing.T) {
	relay := &rangeTestRelay{tip: 1000, threshold: 2}
	c := rangeTestWitness(t, relay)
	withContractHeight(t, c, 900)

	if resp, err := rangeTestAsk(c, 901, 950, 7); !signed(resp, err) {
		t.Fatalf("next range 901-950 must be signed, got %v %v", resp, err)
	}
	for _, r := range [][2]uint64{{1, 50}, {850, 899}, {900, 949}} {
		for _, nonce := range []uint64{7, 8} {
			relay.served = nil
			if resp, err := rangeTestAsk(c, r[0], r[1], nonce); signed(resp, err) {
				t.Fatalf("old range %d-%d (contract holds 900) signed at nonce %d", r[0], r[1], nonce)
			}
			if len(relay.served) != 0 {
				t.Fatalf("old range %d-%d still fetched %d blocks from this witness's node", r[0], r[1], len(relay.served))
			}
		}
	}
}

// The contract-height read is local and can fail; the witness then signs as
// before (the contract refuses a range that does not link), so a read error
// never stalls the relay. A fresh contract (no height yet) signs too.
func TestWitnessRangeCheckFailsOpen(t *testing.T) {
	relay := &rangeTestRelay{tip: 1000, threshold: 2}

	c := rangeTestWitness(t, relay)
	c.contractState = failingOutputState{}
	if resp, err := rangeTestAsk(c, 901, 950, 7); !signed(resp, err) {
		t.Fatalf("contract read error must not stop signing, got %v %v", resp, err)
	}

	fresh := rangeTestWitness(t, relay)
	fresh.contractState = &fixedOutputState{stateMerkle: ""}
	if resp, err := rangeTestAsk(fresh, 1, 50, 7); !signed(resp, err) {
		t.Fatalf("fresh contract (height 0) must sign its first range, got %v %v", resp, err)
	}
}
