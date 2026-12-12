package state_engine_test

import (
	"fmt"
	"testing"

	"vsc-node/modules/common/consensusversion"
	"vsc-node/modules/db/vsc/hive_blocks"
	stateEngine "vsc-node/modules/state-processing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vsc-eco/hivego"
)

// pumpPricesOnly feeds [from, to] like pumpHiveBlocks but alice publishes only
// her price (feed_publish), never witness_set_properties: what a node sees when
// alice's last properties publish is older than its warmup replay.
func pumpPricesOnly(t *testing.T, te *testEnv, from, to uint64, publishHeights ...uint64) {
	t.Helper()
	publish := make(map[uint64]bool, len(publishHeights))
	for _, h := range publishHeights {
		publish[h] = true
	}
	for bh := from; bh <= to; bh++ {
		block := hive_blocks.HiveBlock{BlockNumber: bh, BlockID: fmt.Sprintf("block-%d", bh), Witness: "alice", Timestamp: "2026-01-01T00:00:00"}
		if publish[bh] {
			block.Transactions = []hive_blocks.Tx{{Operations: []hivego.Operation{{
				Type: "feed_publish",
				Value: map[string]interface{}{"publisher": "alice",
					"exchange_rate": map[string]interface{}{"base": "0.25 HBD", "quote": "1.000 HIVE"}},
			}}}}
		}
		te.SE.ProcessBlock(block)
	}
}

// PENDULUM-WARMUP-APR-DIVERGE-1: the tracker keeps a witness's HBD APR from its
// last properties publish for as long as the node runs, so a long-running node
// (saw alice set 1500 bps) and a restarted one (its replay no longer reaches
// that publish) hand a contract different env values, and a contract that
// reads the key splits the block. From 0.20.0 both read 0 / false; every other
// key is untouched.
func TestPendulumEnvAt_AprIsTheSameOnEveryNodeFrom020(t *testing.T) {
	longRunning, restarted := newTestEnv(), newTestEnv()
	pumpHiveBlocks(t, longRunning, 1, 300, 1, 100, 200, 300)
	pumpPricesOnly(t, restarted, 1, 300, 1, 100, 200, 300)
	require.True(t, longRunning.SE.PendulumFeedTracker().Warmed())
	require.True(t, restarted.SE.PendulumFeedTracker().Warmed())
	a, b := longRunning.SE.PendulumOracleEnv(), restarted.SE.PendulumOracleEnv()
	require.NotNil(t, a)
	require.NotNil(t, b)

	v19 := consensusversion.Version{Major: 0, Consensus: 19}
	v20 := consensusversion.Version{Major: 0, Consensus: 20}

	// The bug at 0.19: the two nodes disagree on what a contract reads.
	a19, b19 := stateEngine.PendulumEnvAt(a, v19), stateEngine.PendulumEnvAt(b, v19)
	assert.Equal(t, 1500, a19["pendulum.hbd_interest_rate_bps"])
	assert.Equal(t, true, a19["pendulum.hbd_interest_rate_ok"])
	assert.Equal(t, 0, b19["pendulum.hbd_interest_rate_bps"])
	assert.Equal(t, false, b19["pendulum.hbd_interest_rate_ok"])
	assert.NotEqual(t, a19, b19, "0.19 reproduces the split")

	// From 0.20 they agree, and only the two APR keys changed.
	a20, b20 := stateEngine.PendulumEnvAt(a, v20), stateEngine.PendulumEnvAt(b, v20)
	assert.Equal(t, a20, b20, "every node reads the same pendulum env from 0.20")
	assert.Equal(t, 0, a20["pendulum.hbd_interest_rate_bps"])
	assert.Equal(t, false, a20["pendulum.hbd_interest_rate_ok"])
	for k, v := range a {
		if k != "pendulum.hbd_interest_rate_bps" && k != "pendulum.hbd_interest_rate_ok" {
			assert.Equal(t, v, a20[k], "key %s", k)
		}
	}
	// The tracker's own map is not modified (it is shared with later readers).
	assert.Equal(t, 1500, a["pendulum.hbd_interest_rate_bps"])
	// Before warmup there is no env, at any version.
	assert.Nil(t, stateEngine.PendulumEnvAt(nil, v20))
}
