package test_utils

import (
	"slices"
	"sort"
	"strings"
	"vsc-node/modules/aggregate"
	ledgerDb "vsc-node/modules/db/vsc/ledger"

	"go.mongodb.org/mongo-driver/mongo"
)

type MockBalanceDb struct {
	aggregate.Plugin
	BalanceRecords map[string][]ledgerDb.BalanceRecord
	GetAllErr      error
}

func (m *MockBalanceDb) GetBalanceRecord(account string, blockHeight uint64) (*ledgerDb.BalanceRecord, error) {
	if len(m.BalanceRecords[account]) == 0 {
		return nil, nil
	}
	// B8: the real query sorts block_height DESC and takes the max at or below
	// blockHeight. The mock previously kept the LAST matching slice element,
	// which only agrees when the caller happened to seed in ascending order —
	// a silent trap for any test that does not.
	var latestRecord ledgerDb.BalanceRecord
	found := false
	for _, record := range m.BalanceRecords[account] {
		if record.BlockHeight > blockHeight {
			continue
		}
		if !found || record.BlockHeight >= latestRecord.BlockHeight {
			latestRecord = record
			found = true
		}
	}
	if !found {
		return nil, nil
	}

	return &latestRecord, nil
}

func (m *MockBalanceDb) UpdateBalanceRecord(record ledgerDb.BalanceRecord) error {
	if _, exists := m.BalanceRecords[record.Account]; !exists {
		m.BalanceRecords[record.Account] = make([]ledgerDb.BalanceRecord, 0)
	}

	if len(m.BalanceRecords[record.Account]) > 0 && m.BalanceRecords[record.Account][len(m.BalanceRecords[record.Account])-1].BlockHeight == record.BlockHeight {
		m.BalanceRecords[record.Account][len(m.BalanceRecords[record.Account])-1] = record
	} else {
		m.BalanceRecords[record.Account] = append(m.BalanceRecords[record.Account], record)
	}

	return nil
}

// UpdateBalanceRecords mirrors UpdateBalanceRecord for the batched path.
func (m *MockBalanceDb) UpdateBalanceRecords(records []ledgerDb.BalanceRecord) error {
	for _, record := range records {
		if err := m.UpdateBalanceRecord(record); err != nil {
			return err
		}
	}
	return nil
}

func (m *MockBalanceDb) GetAll(blockHeight uint64) ([]ledgerDb.BalanceRecord, error) {
	if m.GetAllErr != nil {
		return nil, m.GetAllErr
	}
	out := make([]ledgerDb.BalanceRecord, 0)
	for _, records := range m.BalanceRecords {
		if len(records) > 0 {
			out = append(out, records[len(records)-1])
		}
	}
	return out, nil
}

type MockLedgerDb struct {
	aggregate.Plugin
	LedgerRecords map[string][]ledgerDb.LedgerRecord
	// StoreErrs lets a test inject transient write failures: each StoreLedger
	// call pops one entry off the front. Without it the fail-stop retry paths
	// (blockingRemediationWrite, storeLedgerOrFail, IndexActions) have zero
	// coverage, because this mock could never fail.
	StoreErrs []error
}

// StoreLedger upserts by Id within the per-owner slice — matching the
// production Mongo semantics where every consensus-relevant ledger write is
// keyed on a deterministic Id and a duplicate Id replaces (not appends) the
// existing row. This lets idempotency-by-design code (cancel/reverse, slash
// detectors) be exercised by mock-backed tests without false-positive
// double-counts.
func (m *MockLedgerDb) StoreLedger(ledgerRecords ...ledgerDb.LedgerRecord) error {
	for _, record := range ledgerRecords {
		// Pop per RECORD, not per call, and return immediately — production's
		// StoreLedger loops per record and returns on the first error, leaving
		// EARLIER records already written. Failing only at call granularity
		// could not reproduce that partial-batch write, which is exactly what
		// the guards in SafetySlashConsensusBond,
		// FinalizeMaturedSafetySlashBurns and ReservePayout exist to handle.
		if len(m.StoreErrs) > 0 {
			err := m.StoreErrs[0]
			m.StoreErrs = m.StoreErrs[1:]
			if err != nil {
				return err
			}
		}
		// B8: the real query is FindOneAndUpdate({"id": ...}) — keyed on id
		// ALONE, with no owner scope. A same-Id write from a different owner
		// therefore REPLACES the existing document in production. Scoping the
		// mock per-owner hid that, so a test could never observe a cross-owner
		// id collision. Search every owner, matching production.
		if record.Id != "" {
			replaced := false
			for owner, existing := range m.LedgerRecords {
				for i := range existing {
					if existing[i].Id == record.Id {
						if owner == record.Owner {
							existing[i] = record
						} else {
							// Production overwrites the document wholesale, which
							// moves it to the new owner.
							m.LedgerRecords[owner] = append(existing[:i], existing[i+1:]...)
							m.LedgerRecords[record.Owner] = append(m.LedgerRecords[record.Owner], record)
						}
						replaced = true
						break
					}
				}
				if replaced {
					break
				}
			}
			if replaced {
				continue
			}
		}
		m.LedgerRecords[record.Owner] = append(m.LedgerRecords[record.Owner], record)
	}
	return nil
}

// DeleteLegacyInterestRecords mirrors the production delete: drop interest rows
// at recordBlockHeight whose Id has no '#' (the old index-based scheme), leaving
// account-keyed rows intact.
func (m *MockLedgerDb) DeleteLegacyInterestRecords(recordBlockHeight uint64, owners []string) error {
	if len(owners) == 0 {
		return nil
	}
	scope := make(map[string]bool, len(owners))
	for _, o := range owners {
		scope[o] = true
	}
	for owner, records := range m.LedgerRecords {
		kept := make([]ledgerDb.LedgerRecord, 0, len(records))
		for _, r := range records {
			// Match the real query: scoped by the record's Owner field, not the
			// map key, so an account that gets no replacement row keeps its
			// legacy credit.
			if r.Type == "interest" && r.BlockHeight == recordBlockHeight &&
				!strings.Contains(r.Id, "#") && scope[r.Owner] {
				continue
			}
			kept = append(kept, r)
		}
		m.LedgerRecords[owner] = kept
	}
	return nil
}

func (m *MockLedgerDb) GetLedgerAfterHeight(account string, blockHeight uint64, asset string, limit *int64) (*[]ledgerDb.LedgerRecord, error) {
	das := m.LedgerRecords[account]
	filteredResults := make([]ledgerDb.LedgerRecord, 0)
	for _, record := range das {
		if record.BlockHeight >= blockHeight && record.Asset == asset {
			filteredResults = append(filteredResults, record)
		}
		if limit != nil && len(filteredResults) == int(*limit) {
			break
		}
	}
	return &filteredResults, nil
}

func (m *MockLedgerDb) GetLedgerRange(account string, start uint64, end uint64, asset string, options ...ledgerDb.LedgerOptions) (*[]ledgerDb.LedgerRecord, error) {
	das := m.LedgerRecords[account]
	opTypes := make([]string, 0)
	filteredResults := make([]ledgerDb.LedgerRecord, 0)
	for _, options := range options {
		if len(options.OpType) > 0 {
			opTypes = append(opTypes, options.OpType...)
		}
	}
	for _, record := range das {
		if (asset == "" || record.Asset == asset) && (len(opTypes) == 0 || slices.Contains(opTypes, record.Type)) {
			if record.BlockHeight >= start && record.BlockHeight <= end {
				filteredResults = append(filteredResults, record)
			}
		}
	}

	return &filteredResults, nil
}

// GraphQL use only, not implemented in mocks
func (m *MockLedgerDb) GetLedgersTsRange(account *string, txId *string, txTypes []string, asset *ledgerDb.Asset, fromBlock *uint64, toBlock *uint64, offset int, limit int) ([]ledgerDb.LedgerRecord, error) {
	return make([]ledgerDb.LedgerRecord, 0), nil
}

// GetLedgersByTxId returns the ledger records whose id is prefixed with the tx
// id (matching the production anchored-regex semantics, including the bare
// MakeTxId(txId, 0) record for opIdx 0 — no suffix separator is required).
func (m *MockLedgerDb) GetLedgersByTxId(txId string) ([]ledgerDb.LedgerRecord, error) {
	results := make([]ledgerDb.LedgerRecord, 0)
	for _, records := range m.LedgerRecords {
		for _, record := range records {
			if strings.HasPrefix(record.Id, txId) {
				results = append(results, record)
			}
		}
	}
	sort.SliceStable(results, func(i, j int) bool {
		return results[i].BlockHeight < results[j].BlockHeight
	})
	return results, nil
}

// GraphQL use only, not implemented in mocks
func (m *MockLedgerDb) GetRawLedgerRange(account *string, txId *string, txTypes []string, asset *ledgerDb.Asset, fromBlock *uint64, toBlock *uint64, offset int, limit int) ([]ledgerDb.LedgerRecord, error) {
	return make([]ledgerDb.LedgerRecord, 0), nil
}

func (m *MockLedgerDb) GetDistinctAccountsRange(startBlock, endBlock uint64) ([]string, error) {
	results := make([]string, 0)
	for acc, records := range m.LedgerRecords {
		exists := false
		for _, record := range records {
			if record.BlockHeight >= startBlock && record.BlockHeight <= endBlock {
				exists = true
				break
			}
		}
		if exists {
			results = append(results, acc)
		}
	}

	return results, nil
}

func (m *MockLedgerDb) GetLedgerRecordsByType(types []string, toBlock uint64) ([]ledgerDb.LedgerRecord, error) {
	results := make([]ledgerDb.LedgerRecord, 0)
	for _, records := range m.LedgerRecords {
		for _, record := range records {
			if record.BlockHeight > toBlock {
				continue
			}
			for _, t := range types {
				if record.Type == t {
					results = append(results, record)
					break
				}
			}
		}
	}
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].BlockHeight != results[j].BlockHeight {
			return results[i].BlockHeight < results[j].BlockHeight
		}
		return results[i].Id < results[j].Id
	})
	return results, nil
}

type MockInterestClaimsDb struct {
	aggregate.Plugin
	Claims []ledgerDb.ClaimRecord
}

func (ic *MockInterestClaimsDb) GetLastClaimStrict(blockHeight uint64) (*ledgerDb.ClaimRecord, error) {
	return ic.GetLastClaim(blockHeight), nil
}

func (ic *MockInterestClaimsDb) GetLastClaim(blockHeight uint64) *ledgerDb.ClaimRecord {
	// B8: the real implementation returns nil when nothing matches, and callers
	// branch on exactly that. The mock always returned a pointer to a zero
	// value, so the nil branch was unreachable in every mock-backed test.
	// Production sorts block_height DESC and takes the newest match. Keeping the
	// last matching SLICE element instead only agrees when a test seeds in
	// ascending order — the identical ordering trap already fixed for
	// MockBalanceDb.GetBalanceRecord.
	var result ledgerDb.ClaimRecord
	found := false
	for _, claim := range ic.Claims {
		if claim.BlockHeight >= blockHeight {
			continue
		}
		if !found || claim.BlockHeight > result.BlockHeight {
			result = claim
			found = true
		}
	}
	if !found {
		return nil
	}
	return &result
}

func (ic *MockInterestClaimsDb) SaveClaim(claim ledgerDb.ClaimRecord) {
	ic.Claims = append(ic.Claims, claim)
}

func (ic *MockInterestClaimsDb) FindClaims(fromBlock *uint64, toBlock *uint64, offset int, limit int) ([]ledgerDb.ClaimRecord, error) {
	return make([]ledgerDb.ClaimRecord, 0), nil
}

type MockActionsDb struct {
	aggregate.Plugin
	Actions map[string]ledgerDb.ActionRecord
	// GetErrs lets a test inject transient Get failures: each call pops one
	// error off the front. Exists so the IndexActions hardening (a DB fault
	// must never be mistaken for "action not found") can actually be
	// exercised — without it that path has no coverage at all.
	GetErrs []error
	// CompletedAt records, per action id, how many ledger records existed when
	// ExecuteComplete fired. It is how a test proves the credit was written
	// BEFORE the action was marked complete.
	CompletedAt map[string]int
	// LedgerRef, when set, is read to size CompletedAt.
	LedgerRef *MockLedgerDb
	// CompleteErrs injects transient ExecuteComplete failures, one per call,
	// popped off the front. An injected error mutates nothing, exactly as the
	// real UpdateMany failure does.
	CompleteErrs []error
	// RefundErrs injects ExecuteRefunded failures, one per call.
	RefundErrs []error
}

func (m *MockActionsDb) StoreAction(action ledgerDb.ActionRecord) error {
	m.Actions[action.Id] = action
	return nil
}

// ExecuteRefunded mirrors the real one: status "refunded" (RefundErrs injects
// failures the same way CompleteErrs does).
func (m *MockActionsDb) ExecuteRefunded(actionId *string, ids ...string) error {
	if len(m.RefundErrs) > 0 {
		err := m.RefundErrs[0]
		m.RefundErrs = m.RefundErrs[1:]
		if err != nil {
			return err
		}
	}
	for _, id := range ids {
		if action, ok := m.Actions[id]; ok {
			action.Status = "refunded"
			if actionId != nil {
				action.TxId = *actionId
			}
			m.Actions[id] = action
		}
	}
	return nil
}

// CompleteErrs lets a test inject transient ExecuteComplete failures: each call
// pops one error off the front. Without it the double-pay path -- a settlement
// write that fails, leaving a PAID action "pending" and re-selectable -- has no
// coverage at all, which is how it survived the 2026-05 incident.
func (m *MockActionsDb) ExecuteComplete(actionId *string, ids ...string) error {
	if len(m.CompleteErrs) > 0 {
		err := m.CompleteErrs[0]
		m.CompleteErrs = m.CompleteErrs[1:]
		if err != nil {
			// Inject the real failure shape: nothing is mutated.
			return err
		}
	}
	for _, id := range ids {
		if m.CompletedAt != nil {
			// Record only the FIRST completion for an id. A later call must not
			// be able to overwrite an earlier (premature) one, or an
			// ordering bug would mask itself.
			if _, seen := m.CompletedAt[id]; !seen {
				n := 0
				if m.LedgerRef != nil {
					for _, recs := range m.LedgerRef.LedgerRecords {
						n += len(recs)
					}
				}
				m.CompletedAt[id] = n
			}
		}
		action, exists := m.Actions[id]
		if exists {
			action.Status = "complete"
			if actionId != nil {
				action.TxId = *actionId
			}
			m.Actions[id] = action
		}
	}
	return nil
}

func (m *MockActionsDb) RevertProcessingToPending() ([]ledgerDb.ActionRecord, error) {
	reverted := make([]ledgerDb.ActionRecord, 0)
	for id, action := range m.Actions {
		if action.Status == "processing" {
			action.Status = "pending"
			m.Actions[id] = action
			reverted = append(reverted, action)
		}
	}
	return reverted, nil
}

func (m *MockActionsDb) Get(id string) (*ledgerDb.ActionRecord, error) {
	if len(m.GetErrs) > 0 {
		err := m.GetErrs[0]
		m.GetErrs = m.GetErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	d, exists := m.Actions[id]
	if !exists {
		// Production actionsDb.Get returns (nil, findResult.Err()), which for a
		// missing document is mongo.ErrNoDocuments — never (nil, nil). Returning
		// (nil, nil) left the IndexActions error-classification arm (fault vs
		// genuinely-absent) with zero coverage, the same mock/production
		// divergence class already fixed for MockInterestClaimsDb and
		// MockBalanceDb.
		return nil, mongo.ErrNoDocuments
	}
	return &d, nil
}

func (m *MockActionsDb) SetStatus(id string, status string) {
	action := m.Actions[id]
	action.Status = status
	m.Actions[id] = action
}

// Faithful in-memory mirror of actionsDb.GetPendingActions:
// status=="pending", block_height<=bh, type in t (when t non-empty),
// sorted by block_height then id.
// GetPendingActionsDustLast mirrors the real two-query order: non-dust
// first, then Hive withdrawals below dustBelow, each oldest first.
func (m *MockActionsDb) GetPendingActionsDustLast(bh uint64, dustBelow int64, t ...string) ([]ledgerDb.ActionRecord, error) {
	isDust := func(a ledgerDb.ActionRecord) bool {
		return a.Type == "withdraw" && (a.Asset == "hive" || a.Asset == "hbd") && a.Amount < dustBelow
	}
	var first, rest []ledgerDb.ActionRecord
	for _, action := range m.Actions {
		if action.Status != "pending" || action.BlockHeight > bh || (len(t) > 0 && !slices.Contains(t, action.Type)) {
			continue
		}
		if isDust(action) {
			rest = append(rest, action)
		} else {
			first = append(first, action)
		}
	}
	order := func(a, b ledgerDb.ActionRecord) int {
		if a.BlockHeight != b.BlockHeight {
			return int(a.BlockHeight) - int(b.BlockHeight)
		}
		return strings.Compare(a.Id, b.Id)
	}
	slices.SortFunc(first, order)
	slices.SortFunc(rest, order)
	out := append(first, rest...)
	if len(out) > ledgerDb.MaxGatewayActionBatch {
		out = out[:ledgerDb.MaxGatewayActionBatch]
	}
	return out, nil
}

func (m *MockActionsDb) GetPendingActions(bh uint64, t ...string) ([]ledgerDb.ActionRecord, error) {
	// B8: production sorts by (block_height, id) and applies
	// SetLimit(MaxGatewayActionBatch). The mock was unbounded and returned map
	// order, so the batch-size guard was never exercised and any test relying
	// on ordering was relying on Go's randomized map iteration.
	result := make([]ledgerDb.ActionRecord, 0)
	for _, action := range m.Actions {
		if action.Status != "pending" {
			continue
		}
		if action.BlockHeight > bh {
			continue
		}
		if len(t) > 0 && !slices.Contains(t, action.Type) {
			continue
		}
		result = append(result, action)
	}
	slices.SortFunc(result, func(a, b ledgerDb.ActionRecord) int {
		if a.BlockHeight != b.BlockHeight {
			return int(a.BlockHeight) - int(b.BlockHeight)
		}
		return strings.Compare(a.Id, b.Id)
	})
	if len(result) > ledgerDb.MaxGatewayActionBatch {
		result = result[:ledgerDb.MaxGatewayActionBatch]
	}
	return result, nil
}

// GetPendingActionsByEpoch mirrors the production query (ledger.go:
// {"status":"pending", "data.epoch": {"$lte": epoch}, "type": {"$in": t}}).
// It used to ignore status and match the epoch exactly
// (MOCK-PENDING-EPOCH-NOSTATUS-1, audit row 102), so a completed action was
// handed back again and tests could not see a re-pay / re-date.
func (m *MockActionsDb) GetPendingActionsByEpoch(epoch uint64, t ...string) ([]ledgerDb.ActionRecord, error) {
	result := make([]ledgerDb.ActionRecord, 0)
	for _, action := range m.Actions {
		if !slices.Contains(t, action.Type) || action.Params == nil || action.Status != "pending" {
			continue
		}
		var e uint64
		switch v := action.Params["epoch"].(type) {
		case uint64:
			e = v
		case int:
			e = uint64(v)
		case int64:
			e = uint64(v)
		case float64:
			e = uint64(v)
		default:
			continue
		}
		if e <= epoch {
			result = append(result, action)
		}
	}
	return result, nil
}

// GraphQL use only, not implemented in mocks
func (m *MockActionsDb) GetActionsRange(txId *string, actionId *string, account *string, byTypes []string, asset *ledgerDb.Asset, status *string, fromBlock *uint64, toBlock *uint64, offset int, limit int) ([]ledgerDb.ActionRecord, error) {
	return make([]ledgerDb.ActionRecord, 0), nil
}

func (m *MockActionsDb) GetAccountPendingConsensusUnstake(account string) (int64, error) {
	result := int64(0)
	for _, action := range m.Actions {
		if action.To == account && action.Type == "consensus_unstake" && action.Status == "pending" {
			result = result + action.Amount
		}
	}
	return result, nil
}

func (m *MockActionsDb) GetActionsByTxId(txId string) ([]ledgerDb.ActionRecord, error) {
	result := make([]ledgerDb.ActionRecord, 0)
	for id, action := range m.Actions {
		if strings.HasPrefix(id, txId) {
			result = append(result, action)
		}
	}
	return result, nil
}
