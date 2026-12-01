package systemconfig

import (
	"os"
	"path/filepath"
	"testing"

	"vsc-node/modules/common/params"
)

func TestPendulumPoolWhitelist_AccessorReturnsCopy(t *testing.T) {
	c := &config{pendulumPoolWhitelist: []string{"vsc1A", "vsc1B"}}
	got := c.PendulumPoolWhitelistAt(0)
	got[0] = "MUTATED"
	if c.pendulumPoolWhitelist[0] != "vsc1A" {
		t.Fatal("accessor must return a copy; internal slice was mutated")
	}
}

func TestLoadOverrides_PendulumPoolWhitelist(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sysconfig.json")
	const body = `{"pendulumPoolWhitelist":["vsc1Pool1","vsc1Pool2"]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	c := &config{}
	if err := c.LoadOverrides(path); err != nil {
		t.Fatalf("load: %v", err)
	}
	got := c.PendulumPoolWhitelistAt(0)
	if len(got) != 2 || got[0] != "vsc1Pool1" || got[1] != "vsc1Pool2" {
		t.Fatalf("unexpected whitelist: %v", got)
	}
}

func TestLoadOverrides_PendulumPoolWhitelist_EmptyArrayReplacesDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sysconfig.json")
	if err := os.WriteFile(path, []byte(`{"pendulumPoolWhitelist":[]}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	c := &config{pendulumPoolWhitelist: []string{"vsc1Default"}}
	if err := c.LoadOverrides(path); err != nil {
		t.Fatalf("load: %v", err)
	}
	if w := c.PendulumPoolWhitelistAt(0); len(w) != 0 {
		t.Fatalf("expected explicit empty array to clear default; got %v", w)
	}
}

func TestLoadOverrides_PendulumPoolWhitelist_AbsentKeyKeepsDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sysconfig.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	c := &config{pendulumPoolWhitelist: []string{"vsc1Default"}}
	if err := c.LoadOverrides(path); err != nil {
		t.Fatalf("load: %v", err)
	}
	got := c.PendulumPoolWhitelistAt(0)
	if len(got) != 1 || got[0] != "vsc1Default" {
		t.Fatalf("absent key must preserve default; got %v", got)
	}
}

// ─── Staged additions: swap gate vs collateral ───────────────────────────────
//
// "Whitelisted" hides two separate privileges:
//
//   swap       — may the pool call the pendulum at all (else every swap aborts)
//   collateral — does its HBD reserve enter P, hence V = 2P and s = V/E, which
//                set the LP/node fee split on EVERY pool
//
// A community pool needs the first and must not get the second: P trusts a
// pool's self-reported r0, so an owner who can ship a code update could report
// an inflated reserve and move fees away from LPs on the DAO pools.
// docs/incentive-pendulum.md restricts V/P/s to hive:vsc.dao pools for exactly
// this reason. These tests pin that the two lists cannot drift back together.

func stagedConfig() *config {
	return &config{
		pendulumPoolWhitelist: []string{"vsc1Dao1", "vsc1Dao2"},
		pendulumPoolAdditions: []PendulumPoolAddition{
			{ID: "vsc1Community", FromHeight: 1000, Collateral: false},
			{ID: "vsc1DaoLater", FromHeight: 2000, Collateral: true},
		},
	}
}

// mainnetCollateralAt is the mainnet collateral set at a height: the two DAO
// pools, plus the DAO-owned ETH:HBD and HBD:USDC pools from
// EVM_MAINNET_HEIGHT (owner decision 2026-11-19). Community pools never.
func mainnetCollateralAt(h uint64) []string {
	s := []string{"vsc1BoaniA5HW56GuQy6pVdoZfMcVaaDfnC8kp", "vsc1BVb95YKRHAEy24XgRSaW4L6d9vB88AdwjM"}
	if h >= params.EVM_MAINNET_HEIGHT {
		s = append(s, "vsc1BfKKwFx6uHWMyiaXyjcT8cvMRRfXTvXd6z", "vsc1Bo8BqNty9d4s1BuadHSJ1Lc3G4fAyzwHpr")
	}
	return s
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for _, x := range b {
		if !has(a, x) {
			return false
		}
	}
	return true
}

func has(list []string, id string) bool {
	for _, v := range list {
		if v == id {
			return true
		}
	}
	return false
}

func TestPendulumPools_AdditionInactiveBeforeItsHeight(t *testing.T) {
	c := stagedConfig()
	for _, h := range []uint64{0, 1, 999} {
		if has(c.PendulumPoolWhitelistAt(h), "vsc1Community") {
			t.Fatalf("height %d: addition must not be live before FromHeight", h)
		}
	}
}

func TestPendulumPools_SwapOnlyPoolSwapsButNeverCounts(t *testing.T) {
	c := stagedConfig()
	for _, h := range []uint64{1000, 1001, 1 << 40} {
		if !has(c.PendulumPoolWhitelistAt(h), "vsc1Community") {
			t.Fatalf("height %d: swap-only pool must be able to swap", h)
		}
		if has(c.PendulumCollateralPoolsAt(h), "vsc1Community") {
			t.Fatalf("height %d: swap-only pool must NEVER enter collateral", h)
		}
	}
}

func TestPendulumPools_CollateralAdditionEntersBothAtItsHeight(t *testing.T) {
	c := stagedConfig()
	if has(c.PendulumCollateralPoolsAt(1999), "vsc1DaoLater") {
		t.Fatal("collateral addition must not be live before FromHeight")
	}
	if !has(c.PendulumCollateralPoolsAt(2000), "vsc1DaoLater") {
		t.Fatal("collateral addition must be live at FromHeight")
	}
	if !has(c.PendulumPoolWhitelistAt(2000), "vsc1DaoLater") {
		t.Fatal("anything that counts as collateral must also be allowed to swap")
	}
}

// The invariant that matters: you can never end up backing the fee split with
// a pool that isn't even allowed to trade.
func TestPendulumPools_CollateralIsAlwaysASubsetOfSwap(t *testing.T) {
	c := stagedConfig()
	for _, h := range []uint64{0, 999, 1000, 1999, 2000, 1 << 40} {
		swap := c.PendulumPoolWhitelistAt(h)
		for _, id := range c.PendulumCollateralPoolsAt(h) {
			if !has(swap, id) {
				t.Fatalf("height %d: %s counts as collateral but cannot swap", h, id)
			}
		}
	}
}

func TestPendulumPools_BaseListCarriesBothPrivileges(t *testing.T) {
	c := stagedConfig()
	for _, id := range []string{"vsc1Dao1", "vsc1Dao2"} {
		if !has(c.PendulumPoolWhitelistAt(0), id) || !has(c.PendulumCollateralPoolsAt(0), id) {
			t.Fatalf("%s: base list must swap and count from genesis", id)
		}
	}
}

func TestPendulumPools_ZeroFromHeightIsImmediate(t *testing.T) {
	c := &config{pendulumPoolAdditions: []PendulumPoolAddition{{ID: "vsc1Now", Collateral: true}}}
	if !has(c.PendulumCollateralPoolsAt(0), "vsc1Now") {
		t.Fatal("FromHeight 0 means immediate — testnet/devnet rely on this")
	}
}

// A pool named in both the base list and an addition must not be summed twice
// into P.
func TestPendulumPools_DeduplicatesAcrossBaseAndAdditions(t *testing.T) {
	c := &config{
		pendulumPoolWhitelist: []string{"vsc1Dup"},
		pendulumPoolAdditions: []PendulumPoolAddition{{ID: "vsc1Dup", Collateral: true}},
	}
	if got := c.PendulumCollateralPoolsAt(0); len(got) != 1 {
		t.Fatalf("expected one entry, got %v — P would double-count", got)
	}
	if got := c.PendulumPoolWhitelistAt(0); len(got) != 1 {
		t.Fatalf("expected one entry, got %v", got)
	}
}

func TestPendulumPools_OperatorOverrideBeatsAdditions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sysconfig.json")
	if err := os.WriteFile(path, []byte(`{"pendulumPoolWhitelist":["vsc1Only"]}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	c := stagedConfig()
	if err := c.LoadOverrides(path); err != nil {
		t.Fatalf("load: %v", err)
	}
	for _, h := range []uint64{0, 1000, 2000, 1 << 40} {
		swap, coll := c.PendulumPoolWhitelistAt(h), c.PendulumCollateralPoolsAt(h)
		if len(swap) != 1 || swap[0] != "vsc1Only" {
			t.Fatalf("height %d: override must win for swap, got %v", h, swap)
		}
		// An override grants both privileges — the pre-split behaviour the
		// devnet harness (setPendulumWhitelistAndRestart) depends on.
		if len(coll) != 1 || coll[0] != "vsc1Only" {
			t.Fatalf("height %d: override must win for collateral, got %v", h, coll)
		}
	}
}

func TestPendulumPools_AccessorsReturnCopies(t *testing.T) {
	c := stagedConfig()
	c.PendulumPoolWhitelistAt(0)[0] = "MUTATED"
	c.PendulumCollateralPoolsAt(0)[0] = "MUTATED"
	if c.pendulumPoolWhitelist[0] != "vsc1Dao1" {
		t.Fatal("accessors must copy; internal slice was mutated")
	}
}

// Mainnet: LASSECASH trades from the height but never enters the collateral
// set, so P — and therefore the fee split on HBD:HIVE and BTC:HBD — does not
// move at its activation. The collateral set is the DAO pools only
// (mainnetCollateralAt).
func TestMainnetConfig_LassecashIsSwapOnly(t *testing.T) {
	c := MainnetConfig().(*config)
	const lasse = "vsc1BrBFAwZ3Mr8L4ijRqT9RPEPvhK9FWDaYSr"
	h := params.PENDULUM_WHITELIST_V2_HEIGHT
	if h == 0 {
		t.Fatal("mainnet addition must be gated on an activation height")
	}

	if has(c.PendulumPoolWhitelistAt(h-1), lasse) {
		t.Fatal("LASSECASH must not swap before the activation height")
	}
	if !has(c.PendulumPoolWhitelistAt(h), lasse) {
		t.Fatal("LASSECASH must swap from the activation height")
	}
	for _, at := range []uint64{h - 1, h, 1 << 40} {
		if has(c.PendulumCollateralPoolsAt(at), lasse) {
			t.Fatalf("height %d: LASSECASH must never count as collateral", at)
		}
		coll := c.PendulumCollateralPoolsAt(at)
		if want := mainnetCollateralAt(at); !sameStringSet(coll, want) {
			t.Fatalf("height %d: collateral set must be %v, got %v", at, want, coll)
		}
	}
}

// Mainnet: STARPRO trades from its own height, LASSECASH keeps trading, and
// neither ever enters the collateral set (the DAO pools only, mainnetCollateralAt).
func TestMainnetConfig_StarproIsSwapOnly(t *testing.T) {
	c := MainnetConfig().(*config)
	const (
		starpro = "vsc1BirUSGK2jm1zDQgVmuUysJ8UFKnTrnGXQf"
		lasse   = "vsc1BrBFAwZ3Mr8L4ijRqT9RPEPvhK9FWDaYSr"
	)
	h := params.PENDULUM_WHITELIST_V3_HEIGHT
	if h == 0 {
		t.Fatal("mainnet addition must be gated on an activation height")
	}
	if h <= params.PENDULUM_WHITELIST_V2_HEIGHT {
		t.Fatalf("V3 height %d must come after V2 height %d", h, params.PENDULUM_WHITELIST_V2_HEIGHT)
	}

	if has(c.PendulumPoolWhitelistAt(h-1), starpro) {
		t.Fatal("STARPRO must not swap before the activation height")
	}
	if !has(c.PendulumPoolWhitelistAt(h), starpro) {
		t.Fatal("STARPRO must swap from the activation height")
	}
	for _, at := range []uint64{h - 1, h, 1 << 40} {
		if !has(c.PendulumPoolWhitelistAt(at), lasse) {
			t.Fatalf("height %d: LASSECASH must keep swapping", at)
		}
		coll := c.PendulumCollateralPoolsAt(at)
		if has(coll, starpro) {
			t.Fatalf("height %d: STARPRO must never count as collateral", at)
		}
		if want := mainnetCollateralAt(at); !sameStringSet(coll, want) {
			t.Fatalf("height %d: collateral set must be %v, got %v", at, want, coll)
		}
	}
	if got := len(c.PendulumPoolWhitelistAt(h)); got != 6 {
		t.Fatalf("swap gate at the V3 height must hold the two DAO pools, LASSECASH, ETH:HBD, HBD:USDC and STARPRO, got %d", got)
	}
}

// Mainnet: 3SP:HBD trades from its own height, the pools already admitted keep
// trading, and it never enters the collateral set (mainnetCollateralAt).
func TestMainnetConfig_3spIsSwapOnly(t *testing.T) {
	c := MainnetConfig().(*config)
	const (
		sp      = "vsc1BkV3SLaP3TF4ujTLAjaNUafcmSfPFT5wjk"
		starpro = "vsc1BirUSGK2jm1zDQgVmuUysJ8UFKnTrnGXQf"
		lasse   = "vsc1BrBFAwZ3Mr8L4ijRqT9RPEPvhK9FWDaYSr"
	)
	h := params.PENDULUM_WHITELIST_V4_HEIGHT
	if h == 0 {
		t.Fatal("mainnet addition must be gated on an activation height")
	}
	if h <= params.PENDULUM_WHITELIST_V3_HEIGHT {
		t.Fatalf("V4 height %d must come after V3 height %d", h, params.PENDULUM_WHITELIST_V3_HEIGHT)
	}

	if has(c.PendulumPoolWhitelistAt(h-1), sp) {
		t.Fatal("3SP must not swap before the activation height")
	}
	if !has(c.PendulumPoolWhitelistAt(h), sp) {
		t.Fatal("3SP must swap from the activation height")
	}
	for _, at := range []uint64{h - 1, h, 1 << 40} {
		for _, p := range []string{lasse, starpro} {
			if !has(c.PendulumPoolWhitelistAt(at), p) {
				t.Fatalf("height %d: %s must keep swapping", at, p)
			}
		}
		coll := c.PendulumCollateralPoolsAt(at)
		if has(coll, sp) {
			t.Fatalf("height %d: 3SP must never count as collateral", at)
		}
		if want := mainnetCollateralAt(at); !sameStringSet(coll, want) {
			t.Fatalf("height %d: collateral set must be %v, got %v", at, want, coll)
		}
	}
	if got := len(c.PendulumPoolWhitelistAt(h)); got != 7 {
		t.Fatalf("swap gate at the V4 height must hold the two DAO pools, LASSECASH, ETH:HBD, HBD:USDC, STARPRO and 3SP, got %d", got)
	}
}

func TestTestnetConfig_ThreePoolsSwapFromTheirHeight_EvmPoolsCountFromTheirs(t *testing.T) {
	c := TestnetConfig().(*config)
	h := params.TESTNET_PENDULUM_3POOL_HEIGHT
	hc := params.TESTNET_PENDULUM_EVM_COLLATERAL_HEIGHT
	if h == 0 || hc <= h {
		t.Fatal("the testnet 3-pool addition and the EVM collateral re-listing must be gated on heights, the second after the first")
	}
	btc := "vsc1Bmx2u1SiWvionujSpfhGxKffn9nkvwHLsG" // BTC:HBD
	evm := []string{
		"vsc1Bh7AaQF7iti8PZz7wg3QMbaTM62eh1GCW8", // ETH:HBD
		"vsc1BUoRhmA6px3mgfmdXbgd6nmU5NqL2shcDe", // HBD:USDC
	}
	pools := append([]string{btc}, evm...)
	base := []string{"vsc1BbGEc5XXqptJj7dC6AkToRZb4tJ6vi44Rn", "vsc1BYVWLFJRb13GuGZd721LoJ4suxnZZghLV7"}
	for _, p := range pools {
		if has(c.PendulumPoolWhitelistAt(h-1), p) {
			t.Fatalf("%s must not swap before height %d", p, h)
		}
		if !has(c.PendulumPoolWhitelistAt(h), p) {
			t.Fatalf("%s must swap from height %d", p, h)
		}
	}
	for _, at := range []uint64{0, h - 1, h, hc - 1, hc, 1 << 40} {
		swap, coll := c.PendulumPoolWhitelistAt(at), c.PendulumCollateralPoolsAt(at)
		for _, b := range base {
			if !has(swap, b) || !has(coll, b) {
				t.Fatalf("height %d: the base pool %s must keep both privileges (swap %v, collateral %v)", at, b, swap, coll)
			}
		}
		want := 2
		if at >= hc {
			want = 4
		}
		if len(coll) != want {
			t.Fatalf("height %d: collateral must be %d pools, got %v", at, want, coll)
		}
		for _, e := range evm {
			if has(coll, e) != (at >= hc) {
				t.Fatalf("height %d: %s collateral = %v, want %v", at, e, has(coll, e), at >= hc)
			}
		}
		if has(coll, btc) {
			t.Fatalf("height %d: the second BTC:HBD pool must never count as collateral", at)
		}
		if at >= h && len(swap) != 5 {
			t.Fatalf("height %d: the swap gate must hold the 2 base + 3 campaign pools once each, got %v", at, swap)
		}
	}
}
