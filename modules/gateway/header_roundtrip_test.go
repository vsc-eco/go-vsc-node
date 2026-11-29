package gateway

// The vsc.actions header is the ONLY signal that turns a paid action
// "complete" (see params.GatewaySettlementParityHeight): an encoder/decoder
// mismatch between the gateway that writes it and the state engine that reads
// it back would leave every listed withdrawal "pending" on every node and pay
// it again each action tick (row 1b route (b), GATEWAY-REPAY-AFTER-REVERT-1).
// These tests pin the gateway's encoder to the ingest's decoder.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"testing"

	"vsc-node/lib/test_utils"
	systemconfig "vsc-node/modules/common/system-config"
	ledgerDb "vsc-node/modules/db/vsc/ledger"
	stateEngine "vsc-node/modules/state-processing"
)

// A batch of every action type the gateway settles, in the shapes the ledger
// actually writes (unstake records carry asset "hbd_savings"), goes through
// executeActions and then through the exact ingest decoder: the ops list must
// come back whole and the header must settle, with parity off and on.
func TestActionHeader_RoundTripsThroughIngest(t *testing.T) {
	const bh = uint64(40)
	mk := func() map[string]ledgerDb.ActionRecord {
		a := map[string]ledgerDb.ActionRecord{}
		for i := 0; i < 30; i++ {
			id := fmt.Sprintf("bafyreig%02dwithdraw", i)
			a[id] = ledgerDb.ActionRecord{Id: id, Status: "pending", Amount: int64(1000 + i), Asset: "hbd", To: "hive:bob", Memo: `m "quoted" ünïcode`, Type: "withdraw", BlockHeight: uint64(1 + i)}
		}
		for i := 0; i < 12; i++ {
			id := fmt.Sprintf("bafyreig%02dstake", i)
			a[id] = ledgerDb.ActionRecord{Id: id, Status: "pending", Amount: int64(500 + i), Asset: "hbd", To: "hive:alice", Type: "stake", BlockHeight: uint64(2 + i)}
		}
		for i := 0; i < 12; i++ {
			id := fmt.Sprintf("bafyreig%02dunstake", i)
			a[id] = ledgerDb.ActionRecord{Id: id, Status: "pending", Amount: int64(300 + i), Asset: "hbd_savings", To: "hive:carol", Type: "unstake", BlockHeight: uint64(3 + i)}
		}
		return a
	}
	for _, parityHeight := range []uint64{0, bh} {
		creator := &countingCreator{}
		ms := &MultiSig{
			sconf:         parityConf{SystemConfig: systemconfig.MocknetConfig(), height: parityHeight},
			ledgerActions: &test_utils.MockActionsDb{Actions: mk()},
			hiveCreator:   creator,
		}
		if _, err := ms.executeActions(bh); err != nil {
			t.Fatalf("parity=%d: executeActions: %v", parityHeight, err)
		}
		var written ChainAction
		if err := json.Unmarshal([]byte(creator.headerJSON), &written); err != nil {
			t.Fatalf("parity=%d: header %q is not JSON: %v", parityHeight, creator.headerJSON, err)
		}
		if len(written.Ops) != 54 {
			t.Fatalf("parity=%d: header lists %d ops, want all 54", parityHeight, len(written.Ops))
		}
		// Unstake records are "hbd_savings" and the clearing loop selects "hbd",
		// so no bit is set and the bitmap is "" in either base64 alphabet: that is
		// why moving the encoder to RawURLEncoding changed no header on chain. If
		// this starts failing, clearing selects real unstakes: an old binary
		// (RawStdEncoding) and a new one would then build different batch bytes.
		if written.ClearedOps != "" {
			t.Fatalf("parity=%d: cleared_ops %q is no longer empty for the ledger's real unstake shape; re-check mixed-fleet batch parity before shipping", parityHeight, written.ClearedOps)
		}
		for _, parity := range []bool{false, true} {
			got, settle, err := stateEngine.SettleActionHeader([]byte(creator.headerJSON), parity)
			if err != nil || !settle {
				t.Fatalf("parity=%d ingest parity=%v: the gateway's own header does not settle (settle=%v err=%v): every listed payout would be paid again", parityHeight, parity, settle, err)
			}
			if !slices.Equal(got.Ops, written.Ops) {
				t.Fatalf("parity=%d: ingest read ops %v, gateway wrote %v", parityHeight, got.Ops, written.Ops)
			}
			if got.ClearedOps != written.ClearedOps {
				t.Fatalf("parity=%d: cleared_ops changed in transit: %q -> %q", parityHeight, written.ClearedOps, got.ClearedOps)
			}
			if _, err := base64.RawURLEncoding.DecodeString(got.ClearedOps); err != nil {
				t.Fatalf("parity=%d: cleared_ops %q does not decode under the ingest's alphabet: %v", parityHeight, got.ClearedOps, err)
			}
		}
	}
}

// The cleared_ops bitmap must decode, bit for bit, under the alphabet
// IndexActions uses (base64.RawURLEncoding). Under the old RawStdEncoding this
// fails from n = 8 adjacent set bits ("/w"), and a partial decode moves bits.
func TestActionHeader_ClearedOpsUsesTheIngestAlphabet(t *testing.T) {
	ops := make([]string, 100)
	for i := range ops {
		ops[i] = fmt.Sprintf("op%03d", i)
	}
	check := func(name string, cleared []string) {
		t.Helper()
		enc := encodeClearedOps(ops, cleared)
		raw, err := base64.RawURLEncoding.DecodeString(enc) // ledger-system IndexActions
		if err != nil {
			t.Fatalf("%s: %q does not decode under the ingest alphabet: %v", name, enc, err)
		}
		bs := new(big.Int).SetBytes(raw)
		for idx, id := range ops {
			want := uint(0)
			if slices.Contains(cleared, id) {
				want = 1
			}
			if bs.Bit(idx) != want {
				t.Fatalf("%s: op %d read as cleared=%d, written %d", name, idx, bs.Bit(idx), want)
			}
		}
	}
	check("none", nil)
	for n := 1; n <= len(ops); n++ {
		check(fmt.Sprintf("first %d", n), ops[:n])
		check(fmt.Sprintf("last %d", n), ops[len(ops)-n:])
	}
	every3 := []string{}
	for i := 0; i < len(ops); i += 3 {
		every3 = append(every3, ops[i])
	}
	check("every third", every3)
}
