package gateway

import (
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	ledgerDb "vsc-node/modules/db/vsc/ledger"

	"github.com/vsc-eco/hivego"
)

// What Hive accepts in a payout transfer (NEW-GW-2). A batch holding one
// transfer Hive refuses is refused whole, so executeActions checks each
// withdrawal against these before it goes into a batch.
const (
	// hiveMaxMemoSize: mainnet HIVE_MAX_MEMO_SIZE (2048); hived takes a memo of
	// at most 2047 bytes ("String is too large. Size: 2048, Max: 2047").
	hiveMaxMemoSize = 2048
	// maxBatchTransferBytes bounds the transfers in one payout transaction.
	// Mainnet refuses a transaction over 64 KiB (HIVE_MAX_TRANSACTION_SIZE and
	// the witnesses' maximum_block_size are both 65536); the rest of it is the
	// vsc.actions header (custom_json data at most 8 KiB) and the signatures, so
	// 48 KiB leaves room for both. A testnet hived may take larger transactions.
	maxBatchTransferBytes = 48 * 1024
)

// isValidHiveAccountName is hived's account-name rule, as measured on a real
// hived (2026-11-10): 3 to 16 characters in dot-separated segments of at least
// 3, each starting with a letter, ending with a letter or digit, holding only
// letters, digits and hyphens ("a--bc" passes; "ab.cde", "abc.de", "abc-.def"
// are refused). Magi's HIVE_REGEX admits 2-character segments, so a destination
// it admits can still be one Hive refuses. Never stricter than hived: a name it
// accepts is looked up, so an existing account is always paid.
func isValidHiveAccountName(name string) bool {
	if len(name) < 3 || len(name) > 16 {
		return false
	}
	for _, seg := range strings.Split(name, ".") {
		if len(seg) < 3 || seg[0] < 'a' || seg[0] > 'z' {
			return false
		}
		if last := seg[len(seg)-1]; !(last >= 'a' && last <= 'z' || last >= '0' && last <= '9') {
			return false
		}
		for i := 1; i < len(seg)-1; i++ {
			if c := seg[i]; !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// hiveTransferUnpayable says why Hive would refuse a transfer to to with memo,
// or "" when it would accept it. exists holds the destinations Hive returned;
// it is nil when the lookup could not be made, and then existence is not
// checked (the batch is what it was before this check existed).
func hiveTransferUnpayable(to, memo string, exists map[string]bool) string {
	switch {
	case !isValidHiveAccountName(to):
		return "the destination is not a valid Hive account name"
	case len(memo) >= hiveMaxMemoSize:
		return "the memo is " + strconv.Itoa(len(memo)) + " bytes; Hive takes at most " + strconv.Itoa(hiveMaxMemoSize-1)
	case !utf8.ValidString(memo):
		return "the memo is not valid UTF-8"
	case exists != nil && !exists[to]:
		return "the destination account does not exist on Hive"
	}
	return ""
}

// hiveDestinationsExist looks up, in one call, every Hive account the pending
// withdrawals pay. It returns nil when the lookup cannot be made (no client, an
// RPC error): the existence check is then skipped and the batch is built as it
// was before the check, so a node whose Hive API is down signs payouts exactly
// as it did, and a failed lookup never settles a payable withdrawal as unpaid.
func (ms *MultiSig) hiveDestinationsExist(actions []ledgerDb.ActionRecord) map[string]bool {
	var names []string
	seen := map[string]bool{}
	for _, a := range actions {
		if a.Type != "withdraw" {
			continue
		}
		net, to, _ := strings.Cut(a.To, ":")
		if net != "hive" || seen[to] || !isValidHiveAccountName(to) {
			continue
		}
		seen[to] = true
		names = append(names, to)
	}
	exists := make(map[string]bool, len(names))
	if len(names) == 0 || ms.accountClient == nil {
		return nil
	}
	// CONSEQUENCE GATE (11-10, F04 v2 "MUST NOT SHIP AS WRITTEN"): every
	// cosigner rebuilds the batch with its OWN lookup, and hivego's client has
	// no timeout, so an unbounded call here would put a per-node, possibly
	// hung network call into the all-cosigner agreement on every payout batch.
	// Bounded: at most one lookup in flight per process and destLookupTimeout
	// per call; a timeout, an error or a lookup already in flight all fall back
	// to the batch as it was built before this check (existence not checked).
	if !destLookupInFlight.CompareAndSwap(false, true) {
		log.Warn("withdrawal destination lookup still in flight; building this batch without the existence check")
		return nil
	}
	type lookup struct {
		accounts []hivego.AccountData
		err      error
	}
	done := make(chan lookup, 1)
	go func() {
		defer destLookupInFlight.Store(false)
		a, err := ms.accountClient.GetAccount(names)
		done <- lookup{a, err}
	}()
	var r lookup
	select {
	case r = <-done:
	case <-time.After(destLookupTimeout):
		log.Warn("withdrawal destination lookup on Hive timed out; building this batch without the existence check", "timeout", destLookupTimeout)
		return nil
	}
	if r.err != nil {
		log.Warn("withdrawal destination lookup on Hive failed; building this batch without the existence check", "err", r.err)
		return nil
	}
	for _, acc := range r.accounts {
		exists[acc.Name] = true
	}
	return exists
}

// destLookupTimeout bounds one destination lookup (see hiveDestinationsExist).
var destLookupTimeout = 3 * time.Second

// destLookupInFlight: at most one destination lookup per process; a hung one
// makes later batches skip the check until it returns.
var destLookupInFlight atomic.Bool

// hiveTransferOpSize is a transfer operation's size in Hive's binary encoding:
// the operation tag, from, to, the asset (8-byte amount, precision, 7-byte
// symbol) and the memo, strings length-prefixed with a varint.
func hiveTransferOpSize(from, to, memo string) int {
	return 1 + uvarintLen(len(from)) + len(from) + uvarintLen(len(to)) + len(to) + 16 + uvarintLen(len(memo)) + len(memo)
}

func uvarintLen(n int) int {
	l := 1
	for n >= 0x80 {
		n >>= 7
		l++
	}
	return l
}
