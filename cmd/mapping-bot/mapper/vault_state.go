package mapper

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	contractinterface "vsc-node/cmd/mapping-bot/contract-interface"
	"vsc-node/lib/btcvault"

	"github.com/hasura/go-graphql-client"
)

// maxStateKeysPerQuery is the node's getStateByKeys cap: the resolver refuses a request
// of more than 100 keys (modules/gql/gqlgen/schema.resolvers.go). fetchStateHex pages at
// this size.
const maxStateKeysPerQuery = 100

// fetchStateHex reads raw contract state keys and returns the decoded bytes for
// each key that exists. Missing keys are simply absent from the result.
//
// A1-A4: the node refuses a getStateByKeys of more than maxStateKeysPerQuery keys, so the
// request is PAGED. A single rotation can carry more than 100 pending spends or UTXOs; an
// unpaged request would be refused whole, so the confirmSpend driver would send nothing and
// the rotation driver would go blind the moment the count crossed 100. A request of 100 or
// fewer keys makes exactly one query, byte-identical to before.
//
// Paging trades single-snapshot consistency for liveness: pages are separate queries, so a
// >100-key read can straddle a state change (a page read before it, a later page after). The
// bot re-reads every cycle and acts only on what it sees, so a straddled read self-heals on
// the next pass; no caller needs all keys to be from one atomic snapshot.
func (b *Bot) fetchStateHex(ctx context.Context, keys []string) (map[string][]byte, error) {
	if len(keys) == 0 {
		return map[string][]byte{}, nil
	}
	out := make(map[string][]byte, len(keys))
	for start := 0; start < len(keys); start += maxStateKeysPerQuery {
		end := start + maxStateKeysPerQuery
		if end > len(keys) {
			end = len(keys)
		}
		vars := map[string]interface{}{
			"contractId": b.BotConfig.ContractId(),
			"keys":       keys[start:end],
			"encoding":   "hex",
		}

		var result json.RawMessage
		err := b.gqlClientDo(ctx, func(client *graphql.Client) error {
			var q GetContractStateQuery
			if err := client.Query(ctx, &q, vars, graphql.OperationName("GetContractState")); err != nil {
				return err
			}
			result = q.GetStateByKeys
			return nil
		})
		if err != nil {
			return nil, err
		}

		var stateMap map[string]json.RawMessage
		if err := json.Unmarshal(result, &stateMap); err != nil {
			return nil, err
		}

		for k, raw := range stateMap {
			var s string
			if err := json.Unmarshal(raw, &s); err != nil || s == "" {
				continue // key absent (null) or empty
			}
			decoded, err := hex.DecodeString(s)
			if err != nil {
				return nil, fmt.Errorf("decoding state key %s: %w", k, err)
			}
			out[k] = decoded
		}
	}
	return out, nil
}

// FetchPruneFloor reads the contract's prune floor ("pf", a decimal string): the
// lowest BTC height whose header it still holds. Not set = nothing pruned yet.
func (b *Bot) FetchPruneFloor(ctx context.Context) (uint64, bool, error) {
	st, err := b.fetchStateHex(ctx, []string{contractinterface.PruneFloorKey})
	if err != nil {
		return 0, false, err
	}
	raw, ok := st[contractinterface.PruneFloorKey]
	if !ok || len(raw) == 0 {
		return 0, false, nil
	}
	v, err := strconv.ParseUint(string(raw), 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("invalid prune floor %q: %w", raw, err)
	}
	return v, true, nil
}

// FetchPaused reports whether the contract refuses every call: the owner has paused it,
// or a theft was proven (checkNotPaused).
func (b *Bot) FetchPaused(ctx context.Context) (bool, error) {
	st, err := b.fetchStateHex(ctx, []string{contractinterface.PausedKey, contractinterface.TheftHaltKey})
	if err != nil {
		return false, err
	}
	return string(st[contractinterface.PausedKey]) == "1" || string(st[contractinterface.TheftHaltKey]) == "1", nil
}

// BridgeStopped reports whether the owner has paused the contract or the contract itself
// has stopped the vault after a theft. Unreadable, or not told in three seconds (mainnet
// 30.12: 1 s at most), means no: as before, nobody is refused.
func (b *Bot) BridgeStopped(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	st, err := b.fetchStateHex(ctx, []string{contractinterface.PausedKey, contractinterface.TheftHaltKey})
	return err == nil && (string(st[contractinterface.PausedKey]) == "1" || string(st[contractinterface.TheftHaltKey]) == "1")
}

// FetchAbandonedSweep reports whether the contract holds an abandoned-sweep record
// for txId ("sa-<txid>").
func (b *Bot) FetchAbandonedSweep(ctx context.Context, txId string) (bool, error) {
	key := contractinterface.AbandonedSweepPrefix + txId
	st, err := b.fetchStateHex(ctx, []string{key})
	if err != nil {
		return false, err
	}
	return len(st[key]) > 0, nil
}

// FetchRefundable reads the contract's refund record for a Bitcoin address
// ("rf-<address>", decimal sats). Absent or unreadable as a number is 0.
func (b *Bot) FetchRefundable(ctx context.Context, btcAddr string) (int64, error) {
	key := contractinterface.RefundablePrefix + btcAddr
	st, err := b.fetchStateHex(ctx, []string{key})
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(string(st[key]), 10, 64)
	if err != nil || n < 0 {
		return 0, nil
	}
	return n, nil
}

// FetchVaultRegistry reads the vault-generation registry ("v"). An absent or
// empty registry is NOT an error: a non-vault mapping contract (dash/ltc/...) and
// a pre-rotation BTC deploy both legitimately have none, and the rotation driver
// must no-op on them rather than log-spam.
func (b *Bot) FetchVaultRegistry(ctx context.Context) ([]btcvault.Vault, error) {
	st, err := b.fetchStateHex(ctx, []string{contractinterface.VaultRegistryKey})
	if err != nil {
		return nil, err
	}
	raw, ok := st[contractinterface.VaultRegistryKey]
	if !ok || len(raw) == 0 {
		return nil, nil
	}
	vaults, err := btcvault.UnmarshalVaultRegistry(raw)
	if err != nil {
		// Fail CLOSED, exactly like the node's signing gate: a registry we cannot
		// decode must never be treated as "no superseded generation" (that would
		// silently skip the drain).
		return nil, fmt.Errorf("undecodable vault registry: %w", err)
	}
	return vaults, nil
}

// FetchGenUtxoCounts returns, per generation, how many UTXOs the contract's
// registry still attributes to it. A generation with zero UTXOs is drained —
// this is the same predicate the contract's own fund-gate uses to allow
// retireVault to advance a generation (fundedGenerations()).
func (b *Bot) FetchGenUtxoCounts(ctx context.Context) (map[uint32]int, error) {
	st, err := b.fetchStateHex(ctx, []string{contractinterface.UtxoRegistryKey})
	if err != nil {
		return nil, err
	}
	reg := st[contractinterface.UtxoRegistryKey]
	if len(reg) == 0 {
		return map[uint32]int{}, nil
	}

	// The registry is packed 8-byte entries: id (uint16 BE) + amount (6 bytes BE).
	const entrySize = 8
	if len(reg)%entrySize != 0 {
		return nil, fmt.Errorf("utxo registry length %d is not a multiple of %d", len(reg), entrySize)
	}
	keys := make([]string, 0, len(reg)/entrySize)
	for off := 0; off+entrySize <= len(reg); off += entrySize {
		id := uint32(reg[off])<<8 | uint32(reg[off+1])
		keys = append(keys, contractinterface.UtxoPrefix+fmt.Sprintf("%x", id))
	}

	// One batched read for every UTXO object — not one query per UTXO.
	objs, err := b.fetchStateHex(ctx, keys)
	if err != nil {
		return nil, err
	}

	counts := make(map[uint32]int)
	for _, k := range keys {
		raw, ok := objs[k]
		if !ok {
			continue
		}
		gen, err := utxoRecordGeneration(raw)
		if err != nil {
			// Fail closed, like the contract: a record we cannot read must not
			// make a generation look drained.
			return nil, fmt.Errorf("utxo %s: %w", k, err)
		}
		counts[gen]++
	}
	return counts, nil
}

// utxoRecordGeneration mirrors the contract's UnmarshalUtxo: txid(32) vout(4)
// amount(8) pkLen pk tagLen tag, then either nothing (a record written before
// generations existed: generation 0) or exactly 4 bytes of generation.
//
// BOT-LEGACY-1 (testnet 2026-10-06): the bot read the generation from the last 4
// bytes of every record. A pre-generation record ends in its script and a zero
// tag length, so its 13 legacy coins on the shared testnet vault were counted
// under generation 0xb95d6900 and gen 0 looked drained while it still held them.
// On mainnet every coin predates generations, so the bot would never have built
// a single migration tranche there.
func utxoRecordGeneration(raw []byte) (uint32, error) {
	const head = 32 + 4 + 8
	if len(raw) < head+2 {
		return 0, fmt.Errorf("utxo record too short (%d bytes)", len(raw))
	}
	off := head
	pkLen := int(raw[off])
	off += 1 + pkLen
	if off >= len(raw) {
		return 0, fmt.Errorf("utxo record truncated (pkscript)")
	}
	tagLen := int(raw[off])
	off += 1 + tagLen
	switch rem := len(raw) - off; rem {
	case 0:
		return 0, nil
	case 4:
		return binary.BigEndian.Uint32(raw[off:]), nil
	default:
		return 0, fmt.Errorf("utxo record has a malformed generation tail (%d bytes)", rem)
	}
}

// InFlightSweepTxIds returns the pending-spend txids that are migration sweeps
// (an "ms-<txid>" record is still present, i.e. not yet settled). The driver
// serialises on a non-empty result: building a second tranche while one is
// unconfirmed would draw down the fee reserve twice and race the same generation.
// It also drives the stuck-sweep re-drive off this set.
func (b *Bot) InFlightSweepTxIds(ctx context.Context, pendingTxIds []string) ([]string, error) {
	if len(pendingTxIds) == 0 {
		return nil, nil
	}
	keys := make([]string, len(pendingTxIds))
	keyToTx := make(map[string]string, len(pendingTxIds))
	for i, txId := range pendingTxIds {
		keys[i] = contractinterface.MigrationSweepPrefix + txId
		keyToTx[keys[i]] = txId
	}
	st, err := b.fetchStateHex(ctx, keys)
	if err != nil {
		return nil, err
	}
	sweeps := make([]string, 0, len(st))
	for k := range st {
		sweeps = append(sweeps, keyToTx[k])
	}
	return sweeps, nil
}

// sweepAlreadyRedriven reports whether the in-flight sweep txId belongs to a spend
// group, i.e. it or its original has been re-driven at least once. The group is
// keyed by the smallest input id of the sweep record ("ms-<txid>": fee u64,
// successor gen u32, build height u32, n u16, n input ids u16, successor address).
func (b *Bot) sweepAlreadyRedriven(ctx context.Context, txId string) (bool, error) {
	raw, err := b.sweepGroupRaw(ctx, txId)
	if err != nil {
		return false, err
	}
	return len(raw) > 0, nil
}

// sweepGroupRaw returns the raw spend-group object of the in-flight sweep txId,
// or nil when the sweep has never been re-driven (no group yet).
func (b *Bot) sweepGroupRaw(ctx context.Context, txId string) ([]byte, error) {
	st, err := b.fetchStateHex(ctx, []string{contractinterface.MigrationSweepPrefix + txId, contractinterface.PendingUnmapPrefix + txId})
	if err != nil {
		return nil, err
	}
	rec, ok := st[contractinterface.MigrationSweepPrefix+txId]
	if !ok { // a withdrawal's record ("us-") has its input ids at the same place
		rec, ok = st[contractinterface.PendingUnmapPrefix+txId]
	}
	if !ok {
		return nil, fmt.Errorf("no sweep record for %s", txId)
	}
	const head = 8 + 4 + 4
	if len(rec) < head+2 {
		return nil, fmt.Errorf("sweep record too short (%d bytes)", len(rec))
	}
	n := int(binary.BigEndian.Uint16(rec[head:]))
	if n == 0 || len(rec) < head+2+2*n {
		return nil, fmt.Errorf("sweep record has a malformed input list")
	}
	min := binary.BigEndian.Uint16(rec[head+2:])
	for i := 1; i < n; i++ {
		if id := binary.BigEndian.Uint16(rec[head+2+2*i:]); id < min {
			min = id
		}
	}
	key := contractinterface.SpendGroupPrefix + strconv.FormatUint(uint64(min), 10)
	g, err := b.fetchStateHex(ctx, []string{key})
	if err != nil {
		return nil, err
	}
	return g[key], nil
}

// sweepSuperseded reports whether the in-flight sweep txId has already been
// replaced by a re-drive, i.e. its spend group has a newer member. The group
// ("g-<min input id>": highest fee u64, k u16, k txids as 64-char hex) lists
// members in the order the contract appended them, so the last one is the
// newest replacement.
func (b *Bot) sweepSuperseded(ctx context.Context, txId string) (bool, error) {
	raw, err := b.sweepGroupRaw(ctx, txId)
	if err != nil || len(raw) == 0 {
		return false, err
	}
	const head, txidLen = 8 + 2, 64
	if len(raw) < head {
		return false, fmt.Errorf("spend group too short (%d bytes)", len(raw))
	}
	k := int(binary.BigEndian.Uint16(raw[8:]))
	if k == 0 || len(raw) != head+k*txidLen {
		return false, fmt.Errorf("spend group has a malformed member list")
	}
	newest := string(raw[head+(k-1)*txidLen:])
	return newest != txId, nil
}

// FetchContractHeight reads the contract's committed last BTC height ("h"). The
// stuck-sweep re-drive clock is measured against this, mirroring the contract's
// own staleness gate (which compares its LastHeight to the sweep's BuildHeight).
func (b *Bot) FetchContractHeight(ctx context.Context) (uint64, error) {
	s, err := b.gql().FetchLastHeight(ctx)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(s, 10, 64)
}

// FetchFeeSupply reads the contract's fee reserve (the third int64 of the packed
// supply record at "s").
//
// VR2-05: topUpFeeReserve is the ONLY path into FeeSupply, and migrateVault
// refuses outright when the reserve cannot cover a sweep's miner fee. That
// refusal is correct — it protects user principal from being eroded to pay fees —
// but an operator starting a rotation against an empty reserve only discovers it
// when the sweep is already refused, with the generation now retiring and no way
// forward until the reserve is funded. The testnet vault sat at FeeSupply=0 with
// ten stale pending spends for exactly this reason.
//
// rate is the contract's base fee rate (sat/vB), the fourth.
func (b *Bot) FetchFeeSupply(ctx context.Context) (fee, rate int64, known bool, err error) {
	st, err := b.fetchStateHex(ctx, []string{contractinterface.SupplyKey})
	if err != nil {
		return 0, 0, false, err
	}
	raw, ok := st[contractinterface.SupplyKey]
	if !ok || len(raw) < 32 {
		return 0, 0, false, nil // no supply record yet: unknown, not zero
	}
	// Packed as four big-endian int64s: active, user, fee, baseFeeRate.
	return int64(binary.BigEndian.Uint64(raw[16:24])), int64(binary.BigEndian.Uint64(raw[24:32])), true, nil
}
