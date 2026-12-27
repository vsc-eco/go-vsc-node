package main

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"
)

// A verifier that was just set up, or started again, stands at a block it has no
// header for. The bridge prices withdrawals from that header, so they wait: the bot
// must ask for a proof, not take "no header" for a fresh one (testnet 27.12).
func TestNeeds_AWithdrawalWaitsOnAVerifierWithoutAHeader(t *testing.T) {
	header := func(age time.Duration) string {
		b := make([]byte, 137)
		binary.BigEndian.PutUint64(b[121:129], uint64(time.Now().Add(-age).Unix()))
		return string(b)
	}
	for _, c := range []struct {
		name, header, tail, pending string
		tip                         uint64
		want                        bool
	}{
		{"queued, no header", "", "66", "9", 1050, true},
		{"in flight, no header", "", "64", "10", 1050, true},
		{"nothing waits, no header", "", "64", "9", 1050, false},
		{"queued, fresh header", header(time.Minute), "66", "9", 1050, false},
		{"queued, old header", header(2 * time.Hour), "66", "9", 1050, true},
		{"queued, the height was not read", "", "66", "9", 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			l2 := newFakeL2()
			for k, v := range map[string]string{"zkverifier": "vsc1verifier", "wqh": "64", "wqt": c.tail, "n": "9", "np": c.pending} {
				l2.set("vsc1bridge", k, v)
			}
			l2.set("vsc1verifier", "b-0", "") // the fake has one, a verifier does not
			l2.set("vsc1verifier", "b-1050", c.header)
			sub := &l2Submitter{gql: l2.gql(t)}
			want, reasons := needsReasons(t, sub, &Checkpoint{HeaderNeeds: map[uint64]int64{}}, EVMBotConfig{ContractID: "vsc1bridge"}, c.tip)
			if want != c.want || want && (len(reasons) != 1 || !strings.Contains(reasons[0], "withdrawals waiting")) {
				t.Fatalf("want_proof %v %q, want %v", want, reasons, c.want)
			}
		})
	}
}

// The same for a key change: its operations are priced from that header as well.
func TestNeeds_AKeyChangeWaitsOnAVerifierWithoutAHeader(t *testing.T) {
	reset := func() {
		sweepStaleHeader.Lock()
		sweepStaleHeader.at = nil
		sweepStaleHeader.Unlock()
	}
	reset()
	t.Cleanup(reset)
	noteSweepStaleHeader("migrateVault", errors.New("refused in dry run: migrateVault contract_not_initialized: no block headers available"))
	if !sweepStaleHeaderWants(time.Now()) {
		t.Fatal("no proof is asked for, and the key change would stand still")
	}
	noteSweepStaleHeader("migrateVault", nil)
	if sweepStaleHeaderWants(time.Now()) {
		t.Fatal("it went through and a proof is still asked for")
	}
}
