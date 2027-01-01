package main

import (
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"vsc-node/lib/btcvault"
)

// A deposit at a replaced vault: the bridge holds it until its money has been swept to the
// vault in use (account-mapping late_deposit.go) and credits it with a second map. The bot
// keeps such a deposit and maps it again until the bridge says it is processed. Each try is
// a dry run first, so waiting costs no RC. A bridge from before that rule credits it with
// the first map, and the first retry ends it.

// errNotSwept is the bridge's text for the map of a deposit it still holds.
const errNotSwept = "not swept yet"

// errMapNotSwept, errMapProcessed: a map's dry run got that answer, so it is not sent.
var (
	errMapNotSwept  = errors.New("the bridge holds the deposit until its vault is swept")
	errMapProcessed = errors.New("the deposit is already processed")
)

// lateDepositRetry is the wait between two maps of a held deposit; a sweep takes 30 to 60
// minutes.
const lateDepositRetry = 10 * time.Minute

type lateDeposit struct {
	Dep    detectedDeposit `json:"dep"`
	NextAt int64           `json:"next_at"` // unix seconds
}

func lateDepositKey(d detectedDeposit) string {
	return strconv.FormatUint(d.BlockHeight, 10) + "/" + depositKey(d)
}

// mapAfterSweep keeps dep to be mapped again. Caller must not hold cp.mu.
func (cp *Checkpoint) mapAfterSweep(dep detectedDeposit) {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	if cp.LateDeposits == nil {
		cp.LateDeposits = map[string]lateDeposit{}
	}
	dep.Held = true
	cp.LateDeposits[lateDepositKey(dep)] = lateDeposit{Dep: dep, NextAt: time.Now().Add(lateDepositRetry).Unix()}
}

// supersededVault reports whether vault is the address of a replaced generation.
func supersededVault(gens []vaultGen, vault string) bool {
	for _, g := range gens {
		if vault != "" && strings.EqualFold(g.Address, vault) {
			return g.Status != btcvault.VaultStatusActive && btcvault.IsFundHoldingStatus(g.Status)
		}
	}
	return false
}

// requeueLateDeposits parks the held deposits that are due, for mapWaitingDeposits. One
// whose generation is purged can not be mapped any more: it goes to the operator.
func requeueLateDeposits(cp *Checkpoint, cfg EVMBotConfig) {
	now := time.Now().Unix()
	var gone []detectedDeposit
	cp.mu.Lock()
	for k, l := range cp.LateDeposits {
		if vaultPurged(cfg.VaultGens, l.Dep.Vault) {
			gone = append(gone, l.Dep)
			delete(cp.LateDeposits, k)
			continue
		}
		if l.NextAt > now {
			continue
		}
		h, key := l.Dep.BlockHeight, depositKey(l.Dep)
		parked := false
		for _, d := range cp.WaitingDeposits[h] {
			parked = parked || depositKey(d) == key
		}
		if !parked {
			if cp.WaitingDeposits == nil {
				cp.WaitingDeposits = map[uint64][]detectedDeposit{}
			}
			cp.WaitingDeposits[h] = append(cp.WaitingDeposits[h], l.Dep)
		}
		// the block's "already submitted" mark of the first map would skip it
		kept := cp.BlockMapped[h][:0]
		for _, m := range cp.BlockMapped[h] {
			if m != key {
				kept = append(kept, m)
			}
		}
		if len(kept) > 0 {
			cp.BlockMapped[h] = kept
		} else {
			delete(cp.BlockMapped, h)
		}
		delete(cp.LateDeposits, k)
	}
	cp.mu.Unlock()
	for _, d := range gone {
		cp.deadLetterFinal(d.BlockHeight, d.TxHash, "", d.Vault, "held by the bridge, and its vault was closed before it was swept: recover it by hand")
	}
	if len(gone) > 0 {
		slog.Error("held deposits of a closed vault are left to the operator", "count", len(gone))
	}
}
