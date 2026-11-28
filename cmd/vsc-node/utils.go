package main

import (
	"strings"
	"vsc-node/modules/hive/streamer"

	"github.com/vsc-eco/hivego"
)

var MAINNET_CLAIM_START = uint64(95900000)
var filter = func(op hivego.Operation, blockParams *streamer.BlockParams) bool {
	if op.Type == "custom_json" {
		// STREAMER-FILTER-PANIC-1 / STREAMER-BARE-ASSERT-1 (rows 75, 119): a
		// provider answer whose field is not a string used to panic the whole
		// ingest (magid exits, the same block re-panics after restart). Hive's
		// schema makes these strings, so only a lying or broken API sends
		// anything else; such an op is simply not ours.
		if id, ok := op.Value["id"].(string); ok && strings.HasPrefix(id, "vsc.") {
			return true
		}
	}
	if op.Type == "account_update" || op.Type == "account_update2" {
		return true
	}

	// feed_publish + witness_set_properties feed the incentive pendulum's
	// sole-HIVE oracle (FeedTracker): feed_publish carries the HIVE/HBD price,
	// witness_set_properties carries hbd_interest_rate. The FeedTracker gates
	// these to active witnesses internally, so no per-account check here.
	if op.Type == "feed_publish" || op.Type == "witness_set_properties" {
		return true
	}

	if op.Type == "transfer" || op.Type == "transfer_to_savings" || op.Type == "transfer_from_savings" {
		to, _ := op.Value["to"].(string)
		from, _ := op.Value["from"].(string)
		if strings.HasPrefix(to, "vsc.") {
			if blockParams.BlockHeight > MAINNET_CLAIM_START {
				if op.Type == "transfer_to_savings" || op.Type == "transfer_from_savings" {
					blockParams.NeedsVirtualOps = true
				}
			}
			return true
		}

		if strings.HasPrefix(from, "vsc.") {
			if blockParams.BlockHeight > MAINNET_CLAIM_START {
				if op.Type == "transfer_to_savings" || op.Type == "transfer_from_savings" {
					blockParams.NeedsVirtualOps = true
				}
			}
			return true
		}
	}

	return false
}

// streamerProviders builds one hivego client per DISTINCT Hive API URL (H4).
// A URL listed twice, or with a different case or trailing slash, is one
// provider: two entries for one server would confirm each other.
func streamerProviders(uris []string, chainId string) []streamer.BlockClient {
	seen := map[string]bool{}
	out := make([]streamer.BlockClient, 0, len(uris))
	for _, u := range uris {
		key := strings.TrimRight(strings.ToLower(strings.TrimSpace(u)), "/")
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		c := hivego.NewHiveRpc([]string{u})
		c.ChainID = chainId
		out = append(out, c)
	}
	return out
}
