package systemconfig

import (
	"encoding/json"
	"fmt"
	"os"
	"vsc-node/modules/common/params"
)

type SystemConfig interface {
	OnMainnet() bool
	OnTestnet() bool
	OnDevnet() bool
	OnMocknet() bool
	BootstrapPeers() []string
	PubSubTopicPrefix() string
	NetId() string
	HiveChainId() string
	GatewayWallet() string
	StartHeight() uint64
	ConsensusParams() params.ConsensusParams
	// ContractUpdateTimelockBlocks is the network's contract-update timelock in
	// Hive L1 blocks (3s/block). 0 means updates activate immediately. Network-
	// baked and NOT overridable via -sysconfig: a consensus rule every node must
	// share so no single operator can shorten it.
	ContractUpdateTimelockBlocks() uint64
	// RcHiveFreeAmount is the network's free-RC allowance for Hive accounts.
	// Network-baked and NOT overridable via -sysconfig: it feeds consensus-critical
	// RC accounting (the WASM gas budget and the PullBalance HBD-exclusion), so two
	// nodes that disagree on it compute different contract results, different block
	// CIDs, and stall the fleet (VR2-17, devnet-proven). Every node must share it.
	RcHiveFreeAmount() int64
	OracleParams() params.OracleParams
	TssParams() params.TssParams
	PendulumPoolWhitelistAt(blockHeight uint64) []string
	PendulumCollateralPoolsAt(blockHeight uint64) []string
	// PendulumPoolBuildsAt returns the pool builds whose contracts may call the
	// pendulum at a Hive L1 height without being listed by id (consensus 0.21.0).
	PendulumPoolBuildsAt(blockHeight uint64) []PendulumPoolBuild
	// TssKeyContractAllowlistAt returns the contracts permitted to create TSS
	// keys at a Hive L1 height. EMPTY MEANS UNRESTRICTED -- see the accessor.
	TssKeyContractAllowlistAt(blockHeight uint64) []string
	// StablePoolAt returns the StableSwap listing of a pool contract in force
	// at a Hive L1 height, if it has one.
	StablePoolAt(contractID string, blockHeight uint64) (StablePool, bool)
	LoadOverrides(path string) error
}

// StablePool lists one pool contract whose swaps price on the StableSwap
// curve (pendulum StableSwapActive, 0.13.0) instead of the constant product.
// It is how "only that pool" is enforced: the curve applies to a contract id
// listed here, at or after FromHeight, for exactly this asset pair, and only
// when the pool contract itself was initialized stable with the same
// amplification and decimals. Consensus input: append-only, network-baked on
// mainnet and testnet (an operator's -sysconfig cannot change it, like the
// EVM bridge map, A21); devnet takes it from -sysconfig for tests.
//
// A stays fixed for the pool's life. Changing A on live reserves moves the
// price at once (Curve ramps it over days); a different A is a new pool.
type StablePool struct {
	ID string `json:"id"`
	// FromHeight is the Hive L1 block at which the listing takes effect. Zero
	// means immediately (devnet).
	FromHeight uint64 `json:"fromHeight"`
	// Amp is the amplification coefficient A, 1..10000.
	Amp int64 `json:"amp"`
	// The pair, lowercase as the pool stores it, and each asset's decimals
	// (HBD 3, USDC 6).
	Asset0    string `json:"asset0"`
	Decimals0 uint8  `json:"decimals0"`
	Asset1    string `json:"asset1"`
	Decimals1 uint8  `json:"decimals1"`
}

// PendulumPoolAddition stages one pool into the pendulum at a coordinated
// height. Append-only: entries are never edited or removed, so replay at any
// past height reproduces the list that was in force then.
//
// Collateral is the important field, and it defaults to the safe value. Two
// separate privileges hide behind "whitelisted":
//
//   - the SWAP gate — may this pool call pendulum_apply_swap_fees at all.
//     Without it every swap through the pool aborts.
//   - COLLATERAL — does the pool's HBD reserve enter P (V = 2P, s = V/E),
//     which sets the LP/node fee split on EVERY pool.
//
// A community pool needs the first to trade and must not get the second:
// P reads the pool's own self-reported `r0`, so a pool whose owner can ship a
// code update (after the contract-update timelock) could report an inflated
// reserve, drive s toward the cliff, and move fees away from LPs on the DAO
// pools. docs/incentive-pendulum.md ("Pool eligibility policy") already limits
// V/P/s to `hive:vsc.dao`-owned pools for exactly this reason; the planned
// relaxation is a DAO-voted (runtime, code_hash) allowlist, not a bare ID.
type PendulumPoolAddition struct {
	ID string
	// FromHeight is the Hive L1 block at which the addition takes effect.
	// Zero means immediately (testnet/devnet).
	FromHeight uint64
	// Collateral admits the pool into the geometry as well as the swap gate.
	// Leave false unless the pool is DAO-owned and its code is trusted.
	Collateral bool
}

// TssKeyContractAddition is an append-only, height-staged entry for the TSS key
// allowlist (KEY-SPAM-1 / 18j). Widening the allowlist is a consensus change --
// it decides which create_key transactions succeed -- so a new contract cannot
// just be appended to the base list: nodes would start enforcing the wider list
// as each one took the build, and two nodes disagreeing about whether a
// create_key is valid is a fork. An addition carries the height at which every
// node starts honouring it, so the widening happens at one agreed block.
type TssKeyContractAddition struct {
	ID string
	// FromHeight is the Hive L1 block at which the addition takes effect.
	// Zero means immediately (testnet/devnet, where the list is unrestricted
	// anyway).
	FromHeight uint64
}

type config struct {
	network         string
	bootstrapPeers  []string
	netId           string
	hiveChainId     string
	gatewayWallet   string
	startHeight     uint64
	consensusParams params.ConsensusParams
	// Network-baked contract-update timelock length (Hive L1 blocks). Deliberately
	// absent from SysConfigOverrides so it cannot be changed per-operator.
	contractUpdateTimelockBlocks uint64
	oracleParams                 params.OracleParams
	tssParams                    params.TssParams
	// pendulumPoolWhitelist is the base list: pools that both swap AND count
	// as collateral. Today that means the DAO-owned pools only.
	pendulumPoolWhitelist []string

	// tssKeyContractAllowlist is the set of contracts allowed to create TSS
	// keys (KEY-SPAM-1 / 18j). Empty = unrestricted; see
	// TssKeyContractAllowlistAt for why that is the default on test networks.
	tssKeyContractAllowlist []string

	// tssKeyContractAllowlistAdditions widens the list above at an agreed
	// height. APPEND-ONLY: removing or re-dating an entry that has already
	// activated changes what a replay of that history decides. Adding the EVM
	// bridge's contract on mainnet goes here, with a FromHeight far enough out
	// that every node is on the build before it binds -- not into the base list.
	tssKeyContractAllowlistAdditions []TssKeyContractAddition
	// pendulumPoolAdditions stages further pools in at a height, each choosing
	// whether it also counts as collateral. Append-only.
	pendulumPoolAdditions []PendulumPoolAddition
	// pendulumWhitelistOverridden records that an operator supplied the list
	// via -sysconfig. An explicit override is honoured at every height: the
	// staged rollout exists to keep default-configured nodes in step, not to
	// second-guess an operator who set the value deliberately.
	pendulumWhitelistOverridden bool
	// Network-baked free-RC allowance for Hive accounts. Deliberately absent from
	// SysConfigOverrides so it cannot be changed per-operator (VR2-17).
	rcHiveFreeAmount int64
	// evmBridgesBaked: the EVM bridge map (OracleParams.EvmBridgeContracts and
	// EvmBridgeFromHeight) is this network's, set here, and an operator's
	// override of it is ignored (A21). It is a consensus input from 0.13.0
	// (custody, bond lock, the rolling vault's signing rules), and a per-operator
	// map gave nodes different answers. A bridge ships in a build, with a height
	// the chain has not reached.
	evmBridgesBaked bool
	// stablePools: the StableSwap listings (StablePool). Append-only.
	stablePools []StablePool
	// stablePoolsBaked: the list is this network's and an override is ignored
	// (mainnet, testnet), as evmBridgesBaked.
	stablePoolsBaked bool
	// pendulumPoolBuilds: the approved pool builds (PendulumPoolBuild).
	// Append-only, and a later build needs a FromHeight the chain has not reached.
	pendulumPoolBuilds []PendulumPoolBuild
	// pendulumPoolBuildsBaked: as stablePoolsBaked.
	pendulumPoolBuildsBaked bool
}

// poolBuildA5F184F is the pool build of dex-contracts a5f184f (tinygo 0.39.0),
// which ETH:HBD and HBD:USDC run on mainnet and the 3-pool campaign on testnet.
// Its owner can claim the pool's own fee bucket and nothing else: init runs
// once, migrate is spent by it, and no call moves the reserves or the LP book.
var poolBuildA5F184F = PendulumPoolBuild{Runtime: "go", Code: "bafkreicbojeeyvadnmwpubrucxilf2drx77a3ra2u2ptxcsl3d2q2posw4"}

func (c *config) OnMainnet() bool {
	return c.network == "mainnet"
}

func (c *config) OnTestnet() bool {
	return c.network == "testnet"
}

func (c *config) OnDevnet() bool {
	return c.network == "devnet"
}

func (c *config) OnMocknet() bool {
	return c.network == "mocknet"
}

func (c *config) BootstrapPeers() []string {
	return c.bootstrapPeers
}

func (c *config) PubSubTopicPrefix() string {
	return "/vsc/" + c.network
}

func (c *config) NetId() string {
	return c.netId
}

func (c *config) HiveChainId() string {
	return c.hiveChainId
}

func (c *config) GatewayWallet() string {
	return c.gatewayWallet
}
func (c *config) ConsensusParams() params.ConsensusParams {
	return c.consensusParams
}

func (c *config) ContractUpdateTimelockBlocks() uint64 {
	return c.contractUpdateTimelockBlocks
}

func (c *config) RcHiveFreeAmount() int64 {
	return c.rcHiveFreeAmount
}

func (c *config) OracleParams() params.OracleParams {
	return c.oracleParams
}

func (c *config) TssParams() params.TssParams {
	return c.tssParams
}

// poolsAt builds the base list plus every addition active at blockHeight,
// keeping only those matching `want` (all, or collateral-bearing). Deduped so
// a pool listed twice cannot be counted twice in P.
//
// An explicit operator override replaces the whole thing at every height: the
// staged rollout exists to keep default-configured nodes in step, not to
// second-guess an operator who set the value deliberately. An override grants
// both privileges, matching the pre-split behaviour devnet harnesses rely on.
func (c *config) poolsAt(blockHeight uint64, collateralOnly bool) []string {
	if c.pendulumWhitelistOverridden {
		if len(c.pendulumPoolWhitelist) == 0 {
			return nil
		}
		out := make([]string, len(c.pendulumPoolWhitelist))
		copy(out, c.pendulumPoolWhitelist)
		return out
	}

	size := len(c.pendulumPoolWhitelist) + len(c.pendulumPoolAdditions)
	seen := make(map[string]struct{}, size)
	out := make([]string, 0, size)
	add := func(id string) {
		if id == "" {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	// The base list is DAO-owned and carries both privileges.
	for _, id := range c.pendulumPoolWhitelist {
		add(id)
	}
	for _, a := range c.pendulumPoolAdditions {
		if a.FromHeight != 0 && blockHeight < a.FromHeight {
			continue
		}
		if collateralOnly && !a.Collateral {
			continue
		}
		add(a.ID)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// PendulumPoolBuild is one reviewed pool build. Any contract that runs it may
// call the pendulum, whoever deployed it (consensus 0.21.0,
// consensusversion.PoolBuildGateActive), so a new pool of a reviewed build needs
// no node release; a new build does.
//
// A build is the runtime AND the code: the deployer names the runtime, and the
// same module run under another one reads its strings differently.
//
// It never makes a pool collateral. The pendulum geometry trusts a pool's
// self-reported reserve, which a pool anyone can own must not feed
// (PendulumCollateralPoolsAt reads only the id lists).
type PendulumPoolBuild struct {
	Runtime string `json:"runtime"`
	Code    string `json:"code"`
	// FromHeight is the Hive L1 block from which the build is approved. Zero
	// means from the activation of consensus 0.21.0.
	FromHeight uint64 `json:"fromHeight,omitempty"`
}

// PendulumPoolBuildsAt returns the approved pool builds in force at blockHeight.
func (c *config) PendulumPoolBuildsAt(blockHeight uint64) []PendulumPoolBuild {
	var out []PendulumPoolBuild
	for _, b := range c.pendulumPoolBuilds {
		if b.Runtime == "" || b.Code == "" || (b.FromHeight != 0 && blockHeight < b.FromHeight) {
			continue
		}
		out = append(out, b)
	}
	return out
}

// PendulumPoolWhitelistAt returns the pools allowed to CALL the pendulum at a
// given Hive L1 height — the swap gate. A pool missing from this list aborts
// every swap through it with "contract not whitelisted".
//
// Height-parameterised on purpose: this is consensus input, so every node must
// agree on which list applies to a given block and additions land at a
// coordinated height rather than whenever each operator upgrades. Taking the
// height as an argument means a caller cannot accidentally read an ungated
// list — there is no height-less accessor to reach for.
func (c *config) PendulumPoolWhitelistAt(blockHeight uint64) []string {
	return c.poolsAt(blockHeight, false)
}

// TssKeyContractAllowlistAt returns the contracts permitted to call
// tss.create_key at a given Hive L1 height (KEY-SPAM-1 / 18j).
//
// THE PROBLEM. create_key validated only that the key name was alphanumeric and
// the type was eddsa/ecdsa, for 1,000,000 gas. Any contract could mint
// unlimited keys, every "created" key becomes a keygen at each rotate block
// with no cap and no expiry, and each keygen waits for pre-parameters while
// holding tssMgr.lock -- so N junk keys hold that lock for about N minutes and
// every reshare and sign tick in the meantime is dropped. Cheap, permissionless,
// and it degrades the custody layer rather than one contract.
//
// EMPTY MEANS UNRESTRICTED, deliberately. Mainnet lists the one contract that
// actually owns keys; testnet and devnet run many contracts that legitimately
// create keys (testnet alone has 24), and an allowlist there would be a
// maintenance burden with no funds behind it. The cost of this default is that
// forgetting to populate a new funded network leaves it open, so the mainnet
// entry is set in code rather than left to an operator override.
//
// Height-parameterised for the same reason as PendulumPoolWhitelistAt: this is
// consensus input, so there is deliberately no height-less accessor to reach
// for. The base list is static per network and widened by
// tssKeyContractAllowlistAdditions, each taking effect at its own FromHeight.
//
// The height was previously ACCEPTED AND IGNORED, which is worse than not
// having it: it reads as staged at the call site while a wider list would in
// fact bind the moment a node took the build, and nodes disagreeing about
// whether a create_key is valid is a fork. Reported by lordbutterfly reviewing
// #289, who needs the EVM bridge added to mainnet's list -- that is an addition
// with a FromHeight, never an edit to the base list.
func (c *config) TssKeyContractAllowlistAt(blockHeight uint64) []string {
	out := make([]string, 0, len(c.tssKeyContractAllowlist)+len(c.tssKeyContractAllowlistAdditions))
	seen := make(map[string]struct{}, cap(out))
	add := func(id string) {
		if id == "" {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	for _, id := range c.tssKeyContractAllowlist {
		add(id)
	}
	for _, a := range c.tssKeyContractAllowlistAdditions {
		if blockHeight < a.FromHeight {
			continue
		}
		add(a.ID)
	}
	if len(out) == 0 {
		// nil, not an empty slice: callers read "no entries" as UNRESTRICTED
		// (filterScheduledKeys, TssCreateKey), and the two must not diverge on
		// which empty they got.
		return nil
	}
	return out
}

// PendulumCollateralPoolsAt returns the pools whose HBD reserve enters the
// pendulum GEOMETRY at a given height — P, and thus V = 2P and s = V/E, which
// set the LP/node fee split across every pool.
//
// Always a subset of PendulumPoolWhitelistAt. Deliberately narrower: P reads a
// pool's self-reported `r0`, so admitting a pool here trusts its code not to
// lie about its reserve. That is safe for DAO-owned pools running reviewed
// code and not for a community pool whose owner can ship an update — see
// docs/incentive-pendulum.md ("Pool eligibility policy"), which restricts
// V/P/s to `hive:vsc.dao` pools until a DAO-voted code-hash allowlist exists.
func (c *config) PendulumCollateralPoolsAt(blockHeight uint64) []string {
	return c.poolsAt(blockHeight, true)
}

// StablePoolAt returns the newest StableSwap listing of contractID whose
// FromHeight has been reached at blockHeight.
func (c *config) StablePoolAt(contractID string, blockHeight uint64) (StablePool, bool) {
	var found StablePool
	ok := false
	for _, p := range c.stablePools {
		if p.ID == "" || p.ID != contractID {
			continue
		}
		if p.FromHeight != 0 && blockHeight < p.FromHeight {
			continue
		}
		found, ok = p, true
	}
	return found, ok
}

// SysConfigOverrides is the JSON shape for the -sysconfig override file.
// Only fields present in the JSON are applied; the rest keep their
// network defaults.
type SysConfigOverrides struct {
	BootstrapPeers          []string                `json:"bootstrapPeers,omitempty"`
	NetId                   string                  `json:"netId,omitempty"`
	HiveChainId             string                  `json:"hiveChainId,omitempty"`
	GatewayWallet           string                  `json:"gatewayWallet,omitempty"`
	StartHeight             *uint64                 `json:"startHeight,omitempty"`
	ConsensusParams         *params.ConsensusParams `json:"consensusParams,omitempty"`
	OracleParams            *params.OracleParams    `json:"oracleParams,omitempty"`
	TssParams               *params.TssParams       `json:"tssParams,omitempty"`
	PendulumPoolWhitelist   *[]string               `json:"pendulumPoolWhitelist,omitempty"`
	TssKeyContractAllowlist *[]string               `json:"tssKeyContractAllowlist,omitempty"`
	StablePools             *[]StablePool           `json:"stablePools,omitempty"`
	PendulumPoolBuilds      *[]PendulumPoolBuild    `json:"pendulumPoolBuilds,omitempty"`
}

func (c *config) LoadOverrides(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading sysconfig overrides: %w", err)
	}
	// Unmarshal into raw messages so we can apply each section
	// directly onto the existing config, preserving defaults for
	// fields not present in the JSON.
	var raw struct {
		BootstrapPeers          []string        `json:"bootstrapPeers,omitempty"`
		NetId                   string          `json:"netId,omitempty"`
		HiveChainId             string          `json:"hiveChainId,omitempty"`
		GatewayWallet           string          `json:"gatewayWallet,omitempty"`
		StartHeight             *uint64         `json:"startHeight,omitempty"`
		ConsensusParams         json.RawMessage `json:"consensusParams,omitempty"`
		OracleParams            json.RawMessage `json:"oracleParams,omitempty"`
		TssParams               json.RawMessage `json:"tssParams,omitempty"`
		PendulumPoolWhitelist   *[]string       `json:"pendulumPoolWhitelist,omitempty"`
		TssKeyContractAllowlist *[]string       `json:"tssKeyContractAllowlist,omitempty"`
		StablePools             *[]StablePool   `json:"stablePools,omitempty"`

		PendulumPoolBuilds *[]PendulumPoolBuild `json:"pendulumPoolBuilds,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("parsing sysconfig overrides: %w", err)
	}
	if raw.BootstrapPeers != nil {
		c.bootstrapPeers = raw.BootstrapPeers
	}
	if raw.NetId != "" {
		c.netId = raw.NetId
	}
	if raw.HiveChainId != "" {
		c.hiveChainId = raw.HiveChainId
	}
	if raw.GatewayWallet != "" {
		c.gatewayWallet = raw.GatewayWallet
	}
	if raw.StartHeight != nil {
		c.startHeight = *raw.StartHeight
	}
	if raw.ConsensusParams != nil {
		if err := json.Unmarshal(raw.ConsensusParams, &c.consensusParams); err != nil {
			return fmt.Errorf("applying consensus overrides: %w", err)
		}
	}
	if raw.OracleParams != nil {
		bridges, from := c.oracleParams.EvmBridgeContracts, c.oracleParams.EvmBridgeFromHeight
		c.oracleParams.EvmBridgeContracts, c.oracleParams.EvmBridgeFromHeight = copyMap(bridges), copyMap(from)
		if err := json.Unmarshal(raw.OracleParams, &c.oracleParams); err != nil {
			return fmt.Errorf("applying oracle overrides: %w", err)
		}
		if c.evmBridgesBaked && (!sameMap(bridges, c.oracleParams.EvmBridgeContracts) || !sameMap(from, c.oracleParams.EvmBridgeFromHeight)) {
			fmt.Fprintf(os.Stderr, "sysconfig: the EVM bridge map is part of the %s build; the override of evmBridgeContracts/evmBridgeFromHeight is ignored (A21)\n", c.network)
			c.oracleParams.EvmBridgeContracts, c.oracleParams.EvmBridgeFromHeight = bridges, from
		}
	}
	if raw.TssParams != nil {
		if err := json.Unmarshal(raw.TssParams, &c.tssParams); err != nil {
			return fmt.Errorf("applying tss overrides: %w", err)
		}
	}
	if raw.PendulumPoolWhitelist != nil {
		c.pendulumPoolWhitelist = append([]string(nil), (*raw.PendulumPoolWhitelist)...)
		// Deliberate operator choice — drop any staged expansion so the value
		// applies as written at every height, rather than being replaced by V2
		// once the activation height passes.
		c.pendulumWhitelistOverridden = true
	}
	if raw.TssKeyContractAllowlist != nil {
		c.tssKeyContractAllowlist = append([]string(nil), (*raw.TssKeyContractAllowlist)...)
	}
	if raw.StablePools != nil {
		if c.stablePoolsBaked {
			fmt.Fprintf(os.Stderr, "sysconfig: the stable pool list is part of the %s build; the override of stablePools is ignored\n", c.network)
		} else {
			c.stablePools = append([]StablePool(nil), (*raw.StablePools)...)
		}
	}
	if raw.PendulumPoolBuilds != nil {
		if c.pendulumPoolBuildsBaked {
			fmt.Fprintf(os.Stderr, "sysconfig: the approved pool builds are part of the %s build; the override of pendulumPoolBuilds is ignored\n", c.network)
		} else {
			c.pendulumPoolBuilds = append([]PendulumPoolBuild(nil), (*raw.PendulumPoolBuilds)...)
		}
	}
	return nil
}

func copyMap[V comparable](m map[string]V) map[string]V {
	if m == nil {
		return nil
	}
	out := make(map[string]V, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func sameMap[V comparable](a, b map[string]V) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func (c *config) StartHeight() uint64 {
	return c.startHeight
}

func MainnetConfig() SystemConfig {
	conf := &config{
		bootstrapPeers: MAINNET_BOOTSTRAP,
		network:        "mainnet",
		netId:          "vsc-mainnet",
		// A21: the EVM bridge ships here (oracleParams EvmBridgeContracts +
		// EvmBridgeFromHeight), never per operator.
		evmBridgesBaked: true,
		// No stable pool listed yet: a listing names the deployed pool's
		// contract id and ships in a node release with a FromHeight.
		stablePoolsBaked: true,
		hiveChainId:      "beeab0de00000000000000000000000000000000000000000000000000000000",
		gatewayWallet:    "vsc.gateway",
		startHeight:      94601000,
		// 48h timelock on contract updates (see params.CONTRACT_UPDATE_TIMELOCK_BLOCKS).
		contractUpdateTimelockBlocks: params.CONTRACT_UPDATE_TIMELOCK_BLOCKS,
		rcHiveFreeAmount:             params.RC_HIVE_FREE_AMOUNT,
		consensusParams: params.ConsensusParams{
			MinStake:                       params.CONSENSUS_MINIMUM,
			MinMembers:                     8, // H-5: must be >= the gateway floor (8, gateway/multisig.go) — a valid 7-member election otherwise silently wedges keyRotation forever
			MinSpSigners:                   6,
			MinRcLimit:                     params.MINIMUM_RC_LIMIT,
			TssIndexHeight:                 params.TSS_INDEX_HEIGHT,
			ElectionInterval:               params.ELECTION_INTERVAL,
			ElectionDupeFixEpoch:           1406,
			ConsensusVersionFloorEpoch:     1713,
			ConsensusVersionFloorMajor:     0,
			ConsensusVersionFloorConsensus: 3,
			PendulumSeedEpoch:              1622,
			EvmAddressChecksumHeight:       106_907_500,
			// Bond inclusion window (CP-2): 86,400 Hive blocks = 3 days @ 3s.
			// Activation height 0 = INERT (no behavior change) until an operator
			// pins a future epoch-boundary height (>=3d lead) for rollout.
			BondInclusionWindowBlocks:     86_400,
			BondInclusionActivationHeight: 107454300,
			// M1.3 vault-rotation-v2 (BTC TSS reshare→fresh-keygen). 0 = INERT, the
			// safe default. HARD GO-LIVE GATE (see params.go doc): do NOT pin until
			// the contract emits fresh-keyId "create" ops + old→new sweep + old-share
			// destruction are built & devnet-proven, else BTC reshare gate-offs with
			// no keygen replacement and the vault freezes as the committee churns.
			// Same cutover discipline as BondInclusionActivationHeight above.
			VaultRotationV2ActivationHeight: 0,
			BondInclusionSampleCount:        8,
			// PENDULUM-SLIP-PARITY: from this Hive L1 block the pendulum charges
			// THORChain's swap fee (max(full slip fee, protocol tier), no 1% total-fee
			// clamp). COMPILE-TIME CONSENSUS VALUE, NO VERSION GATE: every mainnet
			// witness must run it before the height, or the fleet splits at the first
			// swap after it. 112,096,000 is ~Sun 2026-11-29 21:30 CET (head 112,008,791
			// at 2026-11-26 20:50 CET, 3 s blocks).
			// DEPLOY ORDER (params.go): the router with the round-trip return floor
			// (dex-contracts 3c27336) must be active at or before this height and the
			// EVM bridge update (account-mapping 2d17950) at or after it, so no held
			// return is ever written under the old fee rule. Broadcast the router
			// update before height-57,600 and the bridge update after it.
			PendulumSlipParityHeight: 112_096_000,
			// Gateway settlement parity (A/B/C in params.go). 0 = INERT.
			// Pin a FUTURE height only once the fleet is upgraded: it changes
			// both what a vsc.actions header contains and how it is read.
			GatewaySettlementParityHeight: 0,
			// F6 churn cap (blocktrades Sybil mitigation, Build Map §5c): admit at
			// most N NEW members per election so a coordinated cohort maturing on
			// one boundary enters GRADUATED (a few seats/epoch), never an atomic
			// majority flip. Set to 1 (most conservative — governance-TUNABLE; a
			// ~16-node committee still onboards ≥1 established node per ~5-min
			// election). NOT LIVE YET (L8-02, FULL-PRUNED 2026-07-09):
			// EffectiveMaxNewMembers gates on TWO preconditions — bondActive
			// (satisfied: BondInclusionActivationHeight 107454300 above is passed) AND
			// MaxNewMembersActivationHeight > 0. The latter is 0 below, so
			// EffectiveMaxNewMembers returns 0 and the cap is DEAD CODE today; it
			// activates only once governance pins the activation height. (The earlier
			// "LIVE now" comment here was wrong — it accounted only for bondActive.)
			// DEPLOY CONSTRAINT: compile-time consensus param, no version gate — ALL
			// nodes must run this value at the same election or they compute
			// divergent member sets. Coordinate the upgrade (testnet/devnet/mocknet
			// stay 0 to preserve the churn-heavy regression harness).
			MaxNewMembersPerElection: 1,
			// Gated behind an activation height (pruned-methodology, 4-lens): the cap
			// VALUE is 1 but the cap is INERT until governance pins a FUTURE
			// MaxNewMembersActivationHeight, so the 0→1 cutover is an atomic single-
			// block flip on every node — a bare value would split old/new-binary nodes
			// mid-rolling-upgrade into divergent election member sets (a determinism
			// break in the election mechanism). 0 = disabled now; pin a future
			// epoch-boundary height with lead time to activate.
			MaxNewMembersActivationHeight: 0,
			// Established-member exception (operator requirement): the stake an
			// account was already ratified for stays exempt from the window
			// through the per-network absence grace set on the next line, even if
			// it drops out. Only meaningful when the bond gate is active. (mainnet
			// 403,200 ≈ 2 weeks @ 3s.)
			BondInclusionEstablishedGraceBlocks: 403_200,
			// Principal (HIVE_CONSENSUS bond) safety slashing schedule — a list of
			// [Start, End) height windows in which slashing debits the bond (see
			// params.SafetySlashActive). Empty = never; a final window with End == 0
			// is open-ended. Activated at 107454300 alongside the v0.2.0 batch.
			//
			// TO DISABLE (emergency wrongful-slash stop): close this window by
			// setting End to a height H STRICTLY ABOVE current chain head, with every
			// witness upgraded before Hive reaches H, e.g. {Start: 107454300, End: H}.
			// TO REACTIVATE later (committee stable): APPEND a new open-ended window
			// above head — never edit the closed one, its bounds are frozen history:
			//   {Start: 107454300, End: H}, {Start: R, End: 0}  // R > H, above head.
			SafetySlashWindows: []params.HeightWindow{
				{Start: 107454300, End: 107565100},
			},

			// POA admission batch (consensus 0.7.0). Inert until the election
			// version floor reaches 0.7.0 — these values are only read once
			// consensusversion.Version0_7_0Active is true, so shipping them is a
			// no-op on the live chain. ~3 days each at 3s/block: the admit-vote
			// window is the operator-specified deliberation period, and the exit
			// halt must exceed (BTC theft-detection latency + slash-execution
			// time) — SPV detection is minutes, so 3 days is ample margin.
			PoaAdmitVoteWindowBlocks:    86400,
			PoaExitHaltBlocks:           86400,
			PoaMaxNewMembersPerElection: 1,
		},
		oracleParams: params.OracleParams{
			ChainContracts: map[string]string{
				"BTC": "vsc1BdrQ6EtbQ64rq2PkPd21x4MaLnVRcJj85d",
				// "DASH": "vsc1...", // deploy dash-mapping-contract and add contract ID
				// "LTC":  "vsc1...", // deploy ltc-mapping-contract and add contract ID
			},
			// Ethereum headers come from the ZK header verifier (proofs submitted
			// straight to it), never from the oracle's BLS relay. ETH has no
			// ChainContracts entry, so the relay skips it anyway; listed as on
			// testnet. zk-header-verifier main c9d720f, deployed 2026-11-19 by
			// hive:vsc.dao (zk_header_verifier_mainnet).
			ZKVerifierChains: map[string]string{
				"ETH": "vsc1BhQyZEM73tdE9oafqkwzjD6uSoPLriN68z",
			},
			// The EVM bridge: account-mapping main 7a1ea97 (evm-mapping-contract,
			// production build), deployed 2026-11-19 by hive:vsc.dao
			// (evm_mapping_mainnet), inited chain 1 with the verifier above.
			EvmBridgeContracts:  map[string]string{"ETH": "vsc1BqoXD32CWWx9UBfh18TnN7Es85RBut2Uhr"},
			EvmBridgeFromHeight: map[string]uint64{"ETH": params.EVM_MAINNET_HEIGHT},
			// Unused (params.OracleParams.BtcL1BaseURL): the N4 solvency watch
			// reads each witness's own bitcoind, as the council asked.
			BtcL1BaseURL: "https://mempool.space/api",
		},
		// Any pool of this build may trade from consensus 0.21.0: swap gate only,
		// never collateral. Append-only.
		pendulumPoolBuilds:      []PendulumPoolBuild{poolBuildA5F184F},
		pendulumPoolBuildsBaked: true,

		tssParams: params.DefaultTssParams,
		// Seeded with the deployed pool contract IDs; operators can override via
		// -sysconfig pendulumPoolWhitelist. Listed pools bypass the DAO-owner
		// check in PendulumBolt.
		//
		// A pool missing from this list aborts EVERY swap through it with
		// "contract not whitelisted": the pendulum runs on each swap and checks
		// the calling pool contract against it. Registering a pool with the DEX
		// router (register_token / register_pool) is a separate gate and does
		// not imply this one, so an onboarded pool has to be added here too.
		// Labelled by pair — the bare IDs are unreadable.
		//
		// NEVER edit this slice in place to onboard a pool. It is summed into the
		// pendulum geometry, so a change applies the moment each operator
		// upgrades and diverges the chain across the rollout window. Append to
		// pendulumPoolAdditions with a FromHeight instead.
		//
		// Both entries are `hive:vsc.dao`-owned and run the same reviewed pool
		// code, which is what makes them safe as COLLATERAL: P trusts a pool's
		// self-reported reserve.
		pendulumPoolWhitelist: []string{
			"vsc1BoaniA5HW56GuQy6pVdoZfMcVaaDfnC8kp", // HBD:HIVE   (vsc.dao)
			"vsc1BVb95YKRHAEy24XgRSaW4L6d9vB88AdwjM", // BTC:HBD    (vsc.dao)
		},
		// 18j: the ONLY contract that owns TSS keys on mainnet (the BTC mapping
		// contract, updated in place for vault v2). Set in code, not left to an
		// operator override, because an empty list means UNRESTRICTED and a
		// funded network must not depend on remembering to populate it.
		// Enforced only once consensus 0.14.0 is active
		// (consensusversion.TssKeyAllowlistActive), so this is inert today.
		// Widening it later is an append to tssKeyContractAllowlistAdditions
		// with a FromHeight, never an edit here.
		tssKeyContractAllowlist: []string{
			"vsc1BdrQ6EtbQ64rq2PkPd21x4MaLnVRcJj85d", // BTC mapping contract
		},
		// Append-only. The EVM bridge's vault is its "primary" TSS key.
		tssKeyContractAllowlistAdditions: []TssKeyContractAddition{
			{ID: "vsc1BqoXD32CWWx9UBfh18TnN7Es85RBut2Uhr", FromHeight: params.EVM_MAINNET_HEIGHT}, // EVM bridge (ETH)
		},
		// Append-only. Collateral stays false for community pools: they may
		// trade, but their reserve must not enter P.
		pendulumPoolAdditions: []PendulumPoolAddition{
			{
				// HBD:LASSECASH — owner hive:lassecashdapps, own code
				// bafkreiezp5u…, token issuer hive:lassecashmagi. Swap-only:
				// admitting it as collateral would let an owner-shipped code
				// update report an inflated r0, push s toward the cliff and
				// move fees away from LPs on the two DAO pools.
				ID:         "vsc1BrBFAwZ3Mr8L4ijRqT9RPEPvhK9FWDaYSr",
				FromHeight: params.PENDULUM_WHITELIST_V2_HEIGHT,
				Collateral: false,
			},
			{
				// HBD:STARPRO: deployed by hive:vsc.dao from dex-contracts
				// e7033a7 (code bafkreiezp5u..., the same build as HBD:LASSECASH),
				// ownership handed to hive:risingstargame through the
				// contract-update timelock; token
				// vsc1Bfaa2m3GHWL1baZ9AdDjgXQr2MHXMvoTgA issued by
				// hive:risingstargame. Swap-only for the same reason as
				// LASSECASH: its owner can ship a code update, so its r0 must
				// not enter P.
				ID:         "vsc1BirUSGK2jm1zDQgVmuUysJ8UFKnTrnGXQf",
				FromHeight: params.PENDULUM_WHITELIST_V3_HEIGHT,
				Collateral: false,
			},
			{
				// ETH:HBD (eth_hbd_lp): deployed 2026-11-19 by hive:vsc.dao from
				// dex-contracts a5f184f (code bafkreicbojeey..., the testnet
				// ETH:HBD pool's code), owner hive:vsc.dao. Collateral like the
				// two DAO pools (owner decision 2026-11-19).
				ID:         "vsc1BfKKwFx6uHWMyiaXyjcT8cvMRRfXTvXd6z",
				FromHeight: params.EVM_MAINNET_HEIGHT,
				Collateral: true,
			},
			{
				// HBD:USDC (usdc_hbd_lp): same deploy, code and owner as ETH:HBD;
				// a constant-product pool, not StableSwap. Collateral (owner
				// decision 2026-11-19).
				ID:         "vsc1Bo8BqNty9d4s1BuadHSJ1Lc3G4fAyzwHpr",
				FromHeight: params.EVM_MAINNET_HEIGHT,
				Collateral: true,
			},
			{
				// 3SP:HBD (3sp_hbd_lp): deployed 2026-11-29 at Hive
				// 112,097,445 by hive:mantequilla-soft, code
				// bafkreiblm45dr…, token 3SP
				// vsc1BjSH1ed6mATyc9gCeJSuHW9PERd2x1Bv7p (3Speak Points,
				// issuer hive:mantequilla-soft). Registered on the router
				// (register_token 3sp, register_pool 3sp-hbd) and seeded
				// 500,000 points / 50,000 milli-HBD at fee_bps 100.
				// Swap-only for the same reason as LASSECASH and STARPRO:
				// the owner can ship a code update through the
				// contract-update timelock, so its self-reported r0 must
				// not enter P.
				ID:         "vsc1BkV3SLaP3TF4ujTLAjaNUafcmSfPFT5wjk",
				FromHeight: params.PENDULUM_WHITELIST_V4_HEIGHT,
				Collateral: false,
			},
		},
	}
	return conf
}

func TestnetConfig() SystemConfig {
	conf := &config{
		bootstrapPeers: TESTNET_BOOTSTRAP,
		network:        "testnet",
		netId:          "vsc-testnet",
		// A21: the EVM bridge ships here (oracleParams EvmBridgeContracts +
		// EvmBridgeFromHeight), never per operator.
		evmBridgesBaked: true,
		// No stable pool listed yet: a listing names the deployed pool's
		// contract id and ships in a node release with a FromHeight.
		stablePoolsBaked: true,
		hiveChainId:      "18dcf0a285365fc58b71f18b3d3fec954aa0c141c44e4e5cb4cf777b9eab274e",
		gatewayWallet:    "vsc.gateway",
		startHeight:      2,
		// Short (~90s) timelock so the mechanism is testable on testnet.
		contractUpdateTimelockBlocks: params.CONTRACT_UPDATE_TIMELOCK_BLOCKS_TESTNET,
		rcHiveFreeAmount:             params.RC_HIVE_FREE_AMOUNT,
		consensusParams: params.ConsensusParams{
			MinStake:                       params.CONSENSUS_MINIMUM,
			MinMembers:                     3,
			MinSpSigners:                   3,
			MinRcLimit:                     params.MINIMUM_RC_LIMIT,
			TssIndexHeight:                 1409500,
			ElectionInterval:               3600,
			ElectionDupeFixEpoch:           268,
			ConsensusVersionFloorEpoch:     765,
			ConsensusVersionFloorMajor:     0,
			ConsensusVersionFloorConsensus: 3,
			// Last pre-rollout testnet epoch. Seeds latestSettledEpoch=515 on
			// upgrade so the first post-rollout election (epoch 516) can fire;
			// epoch 515's settlement is skipped as stale and its bucket HBD
			// rolls into 516's settlement.
			PendulumSeedEpoch: 554,
			// Set to a future testnet height before rollout (same reindex-
			// divergence rule as mainnet). 0 = disabled until then.
			EvmAddressChecksumHeight: 3467200,
			// v0.2.0 release activation: now driven by the chain-active consensus
			// version reaching 0.2.0 (the ConsensusVersionFloor* below), NOT a
			// dedicated height. The floor is 0.2.0 from epoch 662, so the whole
			// v0.2.0 batch is in force on testnet today (head is well past epoch 662).
			//
			// The election-build gate (WitnessKeyStrictActive) keys on the PRIOR
			// election's version, so it stays dormant for epoch 662 (prev = epoch 661
			// = 0.1.0) and bites from epoch 663 — automatically giving witnesses a
			// full epoch to re-announce gateway_key_pop, the same protection the old
			// 3_852_000 height was hand-positioned to provide (FIX election-stall
			// 2026-06-11), now without a magic number.
			//
			// REINDEX NOTE: testnet already activated v0.2.0 via the old 3_852_000
			// height. The version gate re-derives activation from the floor, which
			// differs from the height in the historical gap [epoch-662 anchor,
			// 3_852_000] — a reindex from genesis can diverge there if any
			// contract-update / gateway-rotation landed in that window. Forward
			// operation is unaffected (both say "active" now); confirm before relying
			// on a full-genesis testnet reindex.
			// Bond inclusion window (CP-2): 7,200 blocks (~6h) for faster testnet
			// iteration. Activation 0 = inert until pinned.
			BondInclusionWindowBlocks:     7_200,
			BondInclusionActivationHeight: 3_870_000,
			// M1.3 vault-rotation-v2: 0 = inert (see mainnet + params.go go-live gate).
			VaultRotationV2ActivationHeight: 0,
			// PENDULUM-SLIP-PARITY (00-README-ORDER-AND-SLIP-FEE-ACTIVATION.md,
			// go-vsc-node #309): from this Hive L1 height the swap fee is
			// THORChain's rule -- max(full slip fee x^2*Y/(x+X)^2, the 8 bps x m
			// protocol tier), with NO total-fee clamp. Large swaps pay materially
			// MORE than before, small ones slightly less.
			//
			// TESTNET FIRST. Pinned 2026-11-22 at 8,674,000 (~7 days out), then
			// brought forward 2026-11-26 to 8,582,000 (~11.5 h out from the L1 head
			// at ~8,568,195) once every testnet witness ran #327: lowering is safe
			// only while every witness takes this release BEFORE 8,582,000, so it
			// is checked per witness (witnessNodes git_commit) ahead of the height.
			//
			// COMPILE-TIME CONSENSUS VALUE, NO VERSION GATE: a fleet split across
			// this height computes different swap fees and DIVERGES. Do not move
			// it once the chain is near it, and do not ship a release that
			// changes it to nodes that already passed it.
			//
			// PRECONDITIONS (params.go DEPLOY ORDER), all met on testnet before
			// the height: deposit swaps must carry min_amount_out -- the BTC
			// mapping contract that refunds to the sender (utxo-mapping #44) and
			// Altera's DEPOSIT_SWAP_REFUNDS_ACTIVE (live since 2026-11-17) -- and
			// Altera's swapCalc must quote the same rule (SLIP_FEE_RULE, shipped
			// as 'both' so a quote holds under EITHER rule across the height;
			// move it to 'on' only after the height has passed).
			PendulumSlipParityHeight: 8_582_000,
			// Gateway settlement parity (A/B/C in params.go). 0 = INERT.
			// Pin a FUTURE height only once the fleet is upgraded: it changes
			// both what a vsc.actions header contains and how it is read.
			GatewaySettlementParityHeight: 0,
			BondInclusionSampleCount:      8,
			// F6 churn cap: 0 = disabled (no per-election new-member cap). Pin
			// together with the bond activation height to bound atomic cohort
			// entry once the gate is live.
			MaxNewMembersPerElection: 0,
			// Established-member exception (operator requirement): the stake an
			// account was already ratified for stays exempt from the window
			// through the per-network absence grace set on the next line, even if
			// it drops out. Only meaningful when the bond gate is active. (mainnet
			// 403,200 ≈ 2 weeks @ 3s.)
			BondInclusionEstablishedGraceBlocks: 33_600,
			// Principal (HIVE_CONSENSUS bond) safety slashing schedule (see
			// params.SafetySlashActive). Active from 3_870_000 onward to soak
			// slashing before mainnet. Same above-head / frozen-past rules as
			// mainnet apply when closing or appending windows.
			SafetySlashWindows: []params.HeightWindow{
				{Start: 3_870_000, End: 4_769_770},
			},

			// POA admission batch (consensus 0.7.0), scaled to testnet's 3600-block
			// election interval so an admission and an exit-halt each span a couple
			// of elections rather than mainnet's ~12. Inert until the floor reaches
			// 0.7.0.
			PoaAdmitVoteWindowBlocks:    7200,
			PoaExitHaltBlocks:           7200,
			PoaMaxNewMembersPerElection: 1,
		},
		oracleParams: params.OracleParams{
			ChainContracts: map[string]string{
				"BTC": "vsc1BkWohDf5fPcwn7V9B9ar6TyiWc3A2ZGJ4t",
				// "DASH": "vsc1...", // deploy dash-mapping-contract and add contract ID
				// "LTC":  "vsc1...", // deploy ltc-mapping-contract and add contract ID
			},
			ZKVerifierChains: map[string]string{
				"ETH": "vsc1BUdUnJymESf3bBuZmunPQxZumfTMF4TDRW",
			},
			// The Sepolia bridge (account-mapping a68320d, deployed 2026-10-31
			// at Hive block 7,817,502). Its rules apply only once 0.13.0 is
			// chain-active (EvmVaultRotationActive), so the height can be the
			// deploy height.
			EvmBridgeContracts:  map[string]string{"ETH": "vsc1Bo8h3TMFAYX5rkgCeauXFywZGiMbUftQL2"},
			EvmBridgeFromHeight: map[string]uint64{"ETH": 7_817_502},
			// BTC keysign solvency SIGNAL: testnet esplora endpoint.
			BtcL1BaseURL: "https://mempool.space/testnet/api",
		},
		// Any pool of this build may trade from consensus 0.21.0: swap gate only,
		// never collateral. Append-only.
		pendulumPoolBuilds:      []PendulumPoolBuild{poolBuildA5F184F},
		pendulumPoolBuildsBaked: true,

		tssParams: params.DefaultTssParams,
		// Populate with deployed pool contract IDs once they exist; operators
		// can override via -sysconfig pendulumPoolWhitelist. Listed pools bypass
		// the DAO-owner check in PendulumBolt.
		pendulumPoolWhitelist: []string{
			"vsc1BbGEc5XXqptJj7dC6AkToRZb4tJ6vi44Rn",
			"vsc1BYVWLFJRb13GuGZd721LoJ4suxnZZghLV7",
		},
		// The testnet 3-pool campaign (2026-11-12): swaps between BTC, ETH and USDC
		// through HBD with both bridges live, on the pool and router code that goes to
		// mainnet (dex-contracts main 2ae12d3; router vsc1BZMfSUB3tBAUf1vvvte5861EnSKR54jWmu).
		// Owner hive:magi.contracts. Append-only and height-staged like mainnet's
		// additions; swap-only until TESTNET_PENDULUM_EVM_COLLATERAL_HEIGHT, from which
		// ETH:HBD and HBD:USDC also count in the pendulum geometry (P), as on mainnet.
		pendulumPoolAdditions: []PendulumPoolAddition{
			{ID: "vsc1Bmx2u1SiWvionujSpfhGxKffn9nkvwHLsG", FromHeight: params.TESTNET_PENDULUM_3POOL_HEIGHT}, // BTC:HBD
			{ID: "vsc1Bh7AaQF7iti8PZz7wg3QMbaTM62eh1GCW8", FromHeight: params.TESTNET_PENDULUM_3POOL_HEIGHT}, // ETH:HBD
			{ID: "vsc1BUoRhmA6px3mgfmdXbgd6nmU5NqL2shcDe", FromHeight: params.TESTNET_PENDULUM_3POOL_HEIGHT}, // HBD:USDC
			// Mainnet parity: mainnet's ETH:HBD and HBD:USDC count as collateral
			// (Collateral: true from EVM_MAINNET_HEIGHT), so testnet's do too from their
			// own height. A re-listing: the entries above keep the swap gate from
			// TESTNET_PENDULUM_3POOL_HEIGHT (poolsAt keeps the first entry of an id), and
			// these two only admit the pools to the geometry (the collateral list skips a
			// non-collateral entry, so the first collateral entry of the id is the one it takes).
			{ID: "vsc1Bh7AaQF7iti8PZz7wg3QMbaTM62eh1GCW8", FromHeight: params.TESTNET_PENDULUM_EVM_COLLATERAL_HEIGHT, Collateral: true}, // ETH:HBD
			{ID: "vsc1BUoRhmA6px3mgfmdXbgd6nmU5NqL2shcDe", FromHeight: params.TESTNET_PENDULUM_EVM_COLLATERAL_HEIGHT, Collateral: true}, // HBD:USDC
		},
	}
	return conf
}

func DevnetConfig() SystemConfig {
	conf := &config{
		network:       "devnet",
		netId:         "vsc-devnet",
		hiveChainId:   "18dcf0a285365fc58b71f18b3d3fec954aa0c141c44e4e5cb4cf777b9eab274e",
		gatewayWallet: "vsc.gateway",
		startHeight:   2,
		// Short (~90s) timelock so the mechanism is testable on devnet.
		contractUpdateTimelockBlocks: params.CONTRACT_UPDATE_TIMELOCK_BLOCKS_TESTNET,
		rcHiveFreeAmount:             params.RC_HIVE_FREE_AMOUNT,
		consensusParams: params.ConsensusParams{
			MinStake:                      1000,
			MinMembers:                    3,
			MinSpSigners:                  3,
			MinRcLimit:                    params.MINIMUM_RC_LIMIT,
			TssIndexHeight:                0,
			ElectionInterval:              40,
			ElectionDupeFixEpoch:          0,
			ConsensusVersionActivationNum: 4,
			ConsensusVersionActivationDen: 5,
			// Short version-proposal windows so devnet integration tests exercise
			// adoption + expiry without waiting weeks of (fast) epochs.
			VersionProposalExpiryEpochs:   6,
			VersionProposalFastFailEpochs: 3,
			// Ephemeral network (fresh per run): pin the consensus-version floor to
			// 0.3.0 from epoch 1 so the whole v0.2.0 AND v0.3.0 batches are active
			// from genesis and exercised by devnet/regression tests (the governance
			// slash_restore / reserve_payout / reserve_vote ops and the 7-day
			// pending window all gate on 0.3.0). No reindex concern — devnet is fresh
			// per run and every node runs the current 0.3.0 binary, so the floor
			// never excludes a witness.
			ConsensusVersionFloorEpoch:     1,
			ConsensusVersionFloorMajor:     0,
			ConsensusVersionFloorConsensus: 3,
			// Bond inclusion window (CP-2): tiny 80-block window for fast devnet
			// tests. Activation 0 = inert; devnet test harness pins a low height
			// to exercise the gate.
			BondInclusionWindowBlocks:     80,
			BondInclusionActivationHeight: 0,
			// M1.3 vault-rotation-v2: 0 = inert (see mainnet + params.go go-live gate).
			VaultRotationV2ActivationHeight: 0,
			// Gateway settlement parity (A/B/C in params.go). 0 = INERT.
			// Pin a FUTURE height only once the fleet is upgraded: it changes
			// both what a vsc.actions header contains and how it is read.
			GatewaySettlementParityHeight: 0,
			BondInclusionSampleCount:      8,
			// F6 churn cap: 0 = disabled (no per-election new-member cap). Pin
			// together with the bond activation height to bound atomic cohort
			// entry once the gate is live.
			MaxNewMembersPerElection: 0,
			// Established-member exception (operator requirement): the stake an
			// account was already ratified for stays exempt from the window
			// through the per-network absence grace set on the next line, even if
			// it drops out. Only meaningful when the bond gate is active. (mainnet
			// 403,200 ≈ 2 weeks @ 3s.)
			BondInclusionEstablishedGraceBlocks: 400,
			// Principal safety slashing ACTIVE from genesis on this ephemeral net
			// (its own schedule, matching the 0.2.0 floor pin above) so the devnet
			// double-sign integration
			// test (tests/devnet/malicious_doublesign_test.go) can observe a real
			// bond slash. Honest nodes never equivocate / propose invalid blocks,
			// so no slash fires in normal runs; internal unit tests still pin their
			// own schedule via an sconf override.
			SafetySlashWindows: []params.HeightWindow{
				{Start: 1, End: 0},
			},

			// POA admission batch (consensus 0.7.0), scaled to devnet's 40-block
			// election interval: 120 blocks = 3 elections, so a devnet test can
			// actually observe a window open, a vote cross it, and an exit-halt
			// expire inside one run.
			PoaAdmitVoteWindowBlocks:    120,
			PoaExitHaltBlocks:           120,
			PoaMaxNewMembersPerElection: 1,
		},
		tssParams: params.DevnetTssParams,
		// Devnet operators set via -sysconfig pendulumPoolWhitelist on each node.
		pendulumPoolWhitelist: nil,
	}
	return conf
}

func MocknetConfig() SystemConfig {
	conf := &config{
		network:       "mocknet",
		netId:         "vsc-mocknet",
		hiveChainId:   "123456789abcdef000000000000000000000000000000000000000000000000",
		gatewayWallet: "vsc.mocknet",
		startHeight:   0,
		// Disabled (0): the in-process e2e harness updates then immediately
		// executes a contract and relies on updates taking effect at once.
		contractUpdateTimelockBlocks: 0,
		rcHiveFreeAmount:             params.RC_HIVE_FREE_AMOUNT,
		consensusParams: params.ConsensusParams{
			MinStake:                      1,
			MinMembers:                    3,
			MinSpSigners:                  3,
			MinRcLimit:                    1,
			TssIndexHeight:                0,
			ElectionInterval:              1000,
			ElectionDupeFixEpoch:          0,
			ConsensusVersionActivationNum: 4,
			ConsensusVersionActivationDen: 5,
			// Mocknet leaves the consensus-version floor UNPINNED (no 0.2.0 floor).
			// The in-process e2e harness wires v0.2.0 features it exercises directly
			// (e.g. ContractTest.TryCatchActive → WithTryCatch), not via the chain
			// version, and mocknet disables the contract-update timelock
			// (contractUpdateTimelockBlocks: 0). Pinning the floor here would also
			// make the version-floor filter exclude the version-less witness fixtures
			// several election-proposer unit tests build. (Replaces the old
			// Version0_2_0Height=1.)
			BondInclusionWindowBlocks:     80,
			BondInclusionActivationHeight: 0,
			// M1.3 vault-rotation-v2: 0 = inert (see mainnet + params.go go-live gate).
			VaultRotationV2ActivationHeight: 0,
			// Gateway settlement parity (A/B/C in params.go). 0 = INERT.
			// Pin a FUTURE height only once the fleet is upgraded: it changes
			// both what a vsc.actions header contains and how it is read.
			GatewaySettlementParityHeight: 0,
			BondInclusionSampleCount:      8,
			// F6 churn cap: 0 = disabled (no per-election new-member cap). Pin
			// together with the bond activation height to bound atomic cohort
			// entry once the gate is live.
			MaxNewMembersPerElection: 0,
			// Established-member exception (operator requirement): the stake an
			// account was already ratified for stays exempt from the window
			// through the per-network absence grace set on the next line, even if
			// it drops out. Only meaningful when the bond gate is active. (mainnet
			// 403,200 ≈ 2 weeks @ 3s.)
			BondInclusionEstablishedGraceBlocks: 400,
			// Principal safety slashing. Empty = INERT; the in-process e2e harness
			// and internal unit tests pin their own schedule via an sconf override.
			SafetySlashWindows: nil,

			// POA admission batch (consensus 0.7.0). Short windows so in-process
			// unit tests can drive a full admit -> seat -> exit -> release cycle
			// without minutes of simulated height.
			PoaAdmitVoteWindowBlocks:    120,
			PoaExitHaltBlocks:           120,
			PoaMaxNewMembersPerElection: 1,
		},
		tssParams: params.MocknetTssParams,
	}
	return conf
}

func FromNetwork(network string) SystemConfig {
	switch network {
	case "mainnet":
		return MainnetConfig()
	case "testnet":
		return TestnetConfig()
	case "devnet":
		return DevnetConfig()
	case "mocknet":
		return MocknetConfig()
	default:
		panic(fmt.Errorf("invalid network"))
	}
}
