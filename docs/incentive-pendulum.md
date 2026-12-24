# Incentive pendulum (Magi)

**Primary documentation:** [docs/pendulum/README.md](pendulum/README.md) (scope file, math PDF, implementation gaps, **test coverage**).

This document describes the **Magi incentive pendulum** implementation on branch **`pendulum`**: closed-form economics from the March 2026 PDF (“The Incentive Pendulum — Formalized Mathematics”), plus the **sole HIVE oracle** design (witness participation + moving average). **HBD is treated as \$1** for accounting. **No other protocol oracles** are used for pool assets; CLP pools price assets via **open-market** reserves and swap math.

> **The implementation supersedes `Magi.pdf`.** The equilibrium target moved from \(s=0.5\) to **\(s=1.0\)** (so total-stake : liquidity \(T/V = 1.5\), keeping \(E=\tfrac23 T\)). Consequences: the hard cliff is now **\(s \ge 3\)** (\(V \ge 3E\)); the equilibrium split is **60/40** node/LP; the yield ratio is **\(2s^2/(3-s)\)**; the §9 protocol-fee redirect **direction is corrected** (starved liquidity → LPs, excess → nodes); and the collateral bands are **derived from `s_eq` + yield-ratio thresholds** (see [`params.go`](../modules/incentive-pendulum/params.go)) rather than hardcoded. The PDF describes the prior \(s=0.5\) model and is kept for historical reference.

## Code layout

| Path | Purpose |
|------|---------|
| [`modules/incentive-pendulum/params.go`](../modules/incentive-pendulum/params.go) | **Source of truth**: equilibrium `TargetSBps` + yield-ratio band thresholds; derives the cliff \(c\) and every band/redirect s-edge by inverting \(2s^2/(c-s)\) |
| [`modules/incentive-pendulum/pendulum_int.go`](../modules/incentive-pendulum/pendulum_int.go) | \(s=V/E\), \(w=P/V\), closed-form split of \(R\) and yields (PDF §6); hard cliff \(s \ge c\) (\(V \ge cE\)) |
| [`modules/incentive-pendulum/fees_int.go`](../modules/incentive-pendulum/fees_int.go) | CLP fee \(x^2Y/(x+X)^2\), pendulum fee fraction (PDF §3), stabilizer \(m(s,r)\) centered on `s_eq` (§5), protocol redirect helper (§9) |
| [`modules/incentive-pendulum/collateral_int.go`](../modules/incentive-pendulum/collateral_int.go) | Collateral bands (curve-derived level sets), `EffectiveBondHBDInt` (stake × sole oracle × fraction) |
| [`modules/incentive-pendulum/slashing.go`](../modules/incentive-pendulum/slashing.go) | Oracle participation slashing schedule (signature deficit + missing feed update + equivocation, capped) |
| [`modules/incentive-pendulum/dexfeed.go`](../modules/incentive-pendulum/dexfeed.go) | **Bolt-on DEX/LP feed**: pool aggregation (`SumPendulumVault`), `QuoteSwapFees`, `PendulumBolt` + `NetworkSnapshot` / `BoltEvaluation` |
| [`modules/incentive-pendulum/oracle/window.go`](../modules/incentive-pendulum/oracle/window.go) | Rolling window of per-block witness signers (default width **100**) |
| [`modules/incentive-pendulum/oracle/feed.go`](../modules/incentive-pendulum/oracle/feed.go) | Feed trust rule (\(\ge 4\) signatures in window + price update), **simple mean** of trusted HIVE-in-HBD quotes |
| [`modules/incentive-pendulum/oracle/properties.go`](../modules/incentive-pendulum/oracle/properties.go) | Running trusted witness group (cap **20**) and automatic HBD APR selection via witness-property **mode** |
| [`modules/incentive-pendulum/oracle/movingavg.go`](../modules/incentive-pendulum/oracle/movingavg.go) | Ring buffer **MA** over last N trusted tick prices |

Run tests:

```bash
go test ./modules/incentive-pendulum/... -count=1
go test ./modules/incentive-pendulum -fuzz=FuzzSplitConservesR -fuzztime=10s   # optional conservation fuzz
```

## Bolt-on integration (DEX / LP)

1. **Per swap**: call `QuoteSwapFees` (or `PendulumBolt.QuoteSwap`) with CLP depths \(X,Y\), input \(x\), **global** \(s=V/E\), and whether the trade **exacerbates** imbalance vs corrective (PDF `push`). Returns user charge, CLP accrual to \(R\), stabilizer surplus, and collateral flags.
2. **Per block / tick**: build `NetworkSnapshot` (total HIVE stake, **sole** `HivePriceHBD` from oracle+MA, \(T\), pool HBD depths + owner metadata). `PendulumBolt.Evaluate` now defaults to **DAO-owner-only** pool aggregation (`owner == hive:vsc.dao`, normalized), then computes `BoltEvaluation` for settlement/dashboards/collateral.
3. **Collateralization**: `CollateralFromSV` / `CollateralReport` encode ideal / safe / warning / cliff bands so policy can throttle or surface risk without embedding DEX logic inside consensus core.

DEX routers keep using **open-market** reserves for asset prices; the pendulum only supplies **fee policy**, **\(s\)**, **split math**, and **HIVE→HBD** for bond valuation.

## Economics (summary)

- **Inputs** (same unit as HBD minors with HBD = \$1): \(E\) effective bond, \(T\) total effective bond, \(V\) vault liquidity, \(P\) pooled HBD, \(R\) CLP fees to distribute, \(u = T/E = 1.5\).
- **\(s = V/E\)**, **\(w = P/V\)** (if \(V=0\), \(w=0\)); **equilibrium at \(s = 1.0\)** (\(V = E\), equal node/LP yields).
- **\(s \ge c\)** (cliff, \(c=3\)): all \(R\) to nodes; `poolYield = 0` (generalized PDF §6.1).
- **\(s < c\)**: `denom = u s + w(c-s)`; `finalNodeShare`, `finalPoolShare`, `nodeYield`, `poolYield` per generalized PDF §6.2; yield ratio \(2s^2/(c-s)\).
- **Fees**: protocol 8 bps + CLP; stabilizer multiplies total fee; pendulum pool receives the CLP layer per PDF §2–§3.

## Sole HIVE oracle

1. Each block, record which **witnesses signed** the block.
2. Keep the last **100** blocks; count signatures per witness.
3. On tick (`block_height % 100 == 0`), a witness contributes to the aggregate **only if** they **updated their HIVE price feed** in the same **100**-block window and **`signatures_in_last_100 >= 4`**. This is driven in-process by [`oracle/FeedTracker`](../modules/incentive-pendulum/oracle/tracker.go) from [`StateEngine.ProcessBlock`](../modules/state-processing/state_engine.go) (Hive L1 `witness` + tx ops); read snapshots via `StateEngine.PendulumFeedTracker().LastTick()`.
4. **Aggregate** = simple arithmetic mean of trusted quotes (HIVE priced in HBD). **Do not** extend this machinery to other assets.
5. Build a **running witness group** from trusted feed participants (rank by signatures, cap at **20**), ingest their witness properties, and set HBD APR to the **mode** (`hbd_interest_rate`) from that group.

### Contract wasm API (`system.get_env` / `system.get_env_key`)

On each `vsc.call_contract` execution (and GraphQL contract simulation), the host merges the latest pendulum tick snapshot into the JSON env:

| Key | Meaning |
|-----|--------|
| `pendulum.hbd_interest_rate_bps` | Mode HBD rate from trusted top-20 feed witnesses (same integer units as Hive `hbd_interest_rate` in witness props; hundredths of a percent, i.e. 2000 ≈ 20% APR) |
| `pendulum.hbd_interest_rate_ok` | Whether a mode was computable from current props |
| `pendulum.trusted_hive_mean_hbd` | Trusted mean HIVE price in HBD at last tick |
| `pendulum.trusted_hive_mean_ok` | Whether the mean was defined |
| `pendulum.hive_ma_hbd` | Moving average of trusted means over recent ticks |
| `pendulum.hive_ma_ok` | Whether the MA is defined |
| `pendulum.tick_block_height` | Hive block height of the last tick (`height % 100 == 0`) |
| `pendulum.trusted_witness_group` | JSON array of witness account names (top trusted by signature count, cap 20) |
| `pendulum.witness_slash_bps` | JSON object `{witness: bps}` from tick evidence (signature deficit + missing feed update, capped) |

## Pool eligibility policy

### Current (implemented)

- Global pendulum \(V,P,s\) includes only pools owned by DAO account (`hive:vsc.dao`, normalized) when evaluating `NetworkSnapshot.Pools`.
- This is a conservative trust boundary while the broader reserve-ingestion and settlement path is finalized.

### Who may charge the swap fee (from consensus `0.21.0`)

- A pool may call `system.pendulum_apply_swap_fees` if its ID is listed, or if the `(runtime, code)` it runs is an approved pool build (`SystemConfig.PendulumPoolBuildsAt`). Anyone can deploy such a pool.
- This is the swap gate only. A pool let in by its build never enters the global \(V,P,s\): the geometry trusts a pool's self-reported reserve, so it keeps to the listed IDs above.
- See [`pendulum/contract-api.md`](pendulum/contract-api.md) for the gate and for `contracts.info`, which lets a contract check another one.

### Planned upgrade (DAO-governed user-pool enablement)

- Introduce a DAO-voted **code-hash allowlist** keyed by `(runtime, code_hash)`.
- Allow user pools into global pendulum only when:
  - pool auth/update path is valid, and
  - the pool contract’s `(runtime, code_hash)` is active in DAO allowlist.
- Keep deterministic exclusion reasons for observability/audit (`owner_mismatch`, `hash_not_approved`, `stale_update`, ...).

## Not yet wired on-chain

The following remain **out of scope** for full product integration:

- Custom JSON ops (`vsc.clp_swap`, `vsc.witness_hive_price`) and state DB migrations
- Pendulum reserve ledger bucket and epoch settlement wiring in [`state_engine.go`](../modules/state-processing/state_engine.go) (economics split / \(R\) — distinct from the sole-HIVE + APR **feed tracker** now updated each Hive block)
- GraphQL fields for \(s\), \(u\), \(w\), oracle MA, and explorer surfaces
- Streaming swaps and protocol-fee redirect settlement

## References

- On-disk spec copy (workspace root): `Magi.pdf` / `Magi_extracted.txt` (parent folder when working from a full tree).
- Product scope note: HackMD “MAGI INCENTIVE PENDULUM SCOPE” (bounded min/max splits there **differ** from the PDF; this code follows the **generalized** closed-form rules, including **0% LP** at \(s \ge c\) with \(c=3\)).
