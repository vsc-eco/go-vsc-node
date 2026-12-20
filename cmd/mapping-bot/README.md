# VSC Mapping Bot

Multi-chain mapping bot that bridges UTXO blockchains (BTC, LTC, DASH, DOGE, BCH) and VSC by monitoring blocks for deposits to mapped addresses, then submitting corresponding mapping transactions to the VSC network as signed L2 transactions (`submitTransactionV1`) under a `did:pkh:eip155` caller.

## General Flow

1. **Startup**: Parse CLI flags (`-chain btc|ltc|dash|doge|bch`, `-chain-network mainnet|testnet|regtest`), load configs, connect to MongoDB.
2. **HTTP Server**: Start an HTTP server (default port 8000) to accept mapping registration, signing, and retry requests.
3. **Main Loop** (interval based on chain block time: 10min BTC/BCH, 2.5min LTC/DASH, 1min DOGE):
   - **Cleanup**: Delete address mappings older than 30 days, clean up txs stuck in "sent" for >7 days (runs once per 24h).
   - **HandleUnmap**: Fetch pending transaction spends from the contract, check for TSS signatures, and broadcast any fully-signed transactions (with retry, up to 3 attempts).
   - **HandleConfirmations**: Check sent txs against the blockchain, call `confirmSpend` on the contract to promote unconfirmed UTXOs (with retry).
   - **Block Processing**: Fetch the next block via the chain's API, parse it for transactions to mapped addresses, generate merkle proofs, and call the mapping contract (with retry).
   - **HandleExistingTxs**: Check for pre-existing transactions on any newly registered addresses, capped to roughly one week of chain history (per-chain `HistoricalTxLookback`).

### Architecture Diagram

```
                      ┌──────────────┐
  Users ──POST /──►   │  HTTP Server │──── GET /health ──► monitoring
                      └──────┬───────┘
                             │ registers mapping
                             ▼
                      ┌──────────────┐      ┌─────────────────┐
                      │   MongoDB    │◄────►│   Main Loop     │
                      └──────────────┘      └────┬───────┬────┘
                                                 │       │
                              ┌──────────────────┘       └──────────────────┐
                              ▼                                             ▼
                    ┌───────────────────┐                  ┌──────────────────────────┐
                    │  Chain API        │                  │ VSC Node (GraphQL)       │
                    │  (mempool.space)  │                  │ getStateByKeys,          │
                    │  blocks/txs/post  │                  │ getAccountNonce,         │
                    └───────────────────┘                  │ submitTransactionV1      │
                                                           │ (map / confirmSpend)     │
                                                           └──────────────────────────┘
```

All contract calls (`map`, `confirmSpend`) are signed with the bot's secp256k1
key and submitted through the VSC node's `submitTransactionV1` GraphQL query.
The bot does not talk to Hive directly.

## HTTP Server Endpoints

### `GET /health`

Health check endpoint for monitoring.

**Response** (JSON):

| Field             | Type     | Description                                                    |
| ----------------- | -------- | -------------------------------------------------------------- |
| `status`          | string   | `"starting"`, `"ok"`, or `"unhealthy"`                         |
| `blockHeight`     | number   | Last processed block height                                    |
| `lastBlockAt`     | string   | ISO 8601 timestamp of last processed block                     |
| `staleSecs`       | number   | Seconds since last block (only when stale)                     |
| `pendingSentTxs`  | number   | Transactions broadcast but not yet confirmed on chain          |
| `pendingUnsigned` | number   | Signature hashes awaiting TSS signatures                       |
| `failedVscTxs`    | object[] | VSC L2 transactions that reached `FAILED` status (most recent 100). Omitted unless the request includes `Authorization: Bearer <OpsApiKey>`. |
| `issues`          | string[] | Specific problems detected (only when `unhealthy`)             |

**Status codes**: `200` for `ok`/`starting`, `503` for `unhealthy`.

Transaction details in `failedVscTxs` are gated by `OpsApiKey` (the same token `/retry` uses, **not** the `SignApiKey` used by `/sign`). Unauthenticated callers still see the failed-tx count in `issues` (e.g. `"3 VSC transaction(s) failed"`), which is enough for liveness monitoring without exposing tx IDs or error text.

**Unhealthy conditions** (any triggers 503):
- Block processing stale (no new block for 2x chain block interval)
- Transactions broadcast but unconfirmed
- Signature hashes waiting on TSS
- One or more VSC transactions in the persisted failed store

---

### `POST /`

Register a new chain-to-VSC address mapping. Generates a P2WSH address that the bot will monitor for deposits.

**Request body** (JSON):

| Field         | Type   | Required | Description                       |
| ------------- | ------ | -------- | --------------------------------- |
| `instruction` | string | yes      | VSC address or instruction string |

**How it works**:

1. Fetches primary and backup public keys from the VSC contract via GraphQL.
2. Creates a SHA-256 hash of the instruction as a tag.
3. Generates a P2WSH address with a script containing:
   - **Primary path**: `OP_IF <primaryPubKey> OP_CHECKSIGVERIFY <tag>`
   - **Backup path**: `OP_ELSE <csvBlocks> OP_CHECKSEQUENCEVERIFY OP_DROP <backupPubKey> OP_CHECKSIG OP_ENDIF`
   - CSV timeout is 4320 blocks (~30 days) on mainnet, 2 blocks on testnet.
4. Stores the BTC address and instruction in MongoDB.
5. Checks the address for any pre-existing transactions within `HistoricalTxLookback`.

**Status codes**: `201` created, `409` mapping already exists, `400` invalid request, `500` server error.

---

### `POST /sign`

Submit backup signatures for pending transactions (used when the primary TSS signing path is unavailable). Requires `Authorization: Bearer <SignApiKey>`; disabled if `SignApiKey` is empty. `SignApiKey` is **separate from** `OpsApiKey` — signing permission must not be given to anything that only needs health or retry access.

**Request body** (JSON):

| Field                    | Type   | Required | Description                      |
| ------------------------ | ------ | -------- | -------------------------------- |
| `tx_id`                  | string | yes      | Transaction ID                   |
| `signatures`             | array  | yes      | Array of signature objects (>=1) |
| `signatures[].index`     | number | yes      | Input index to sign              |
| `signatures[].signature` | string | yes      | Hex-encoded signature            |

**How it works**:

1. Looks up the pending transaction by `tx_id`.
2. For each provided signature, marks the corresponding input as backup-signed.
3. Increments the transaction's `currentSignatures` counter.

**Status codes**: `200` signatures applied, `400` invalid request, `404` transaction not found, `500` server error.

---

### `POST /retry`

Re-submit persisted `FAILED` VSC transactions by their tx ID. Requires `Authorization: Bearer <OpsApiKey>`; disabled if `OpsApiKey` is empty. This uses a different token from `/sign` so a frontend can be granted retry (and authenticated `/health`) access without also gaining signing permission.

**Request body** (JSON):

| Field   | Type     | Required | Description                                      |
| ------- | -------- | -------- | ------------------------------------------------ |
| `txIds` | string[] | yes      | Non-empty list of VSC L2 tx CIDs to retry        |

Each ID is validated as an IPFS CID before being used. Two throttles apply:

- **Global**: only one retry request may proceed every 10 seconds. Requests arriving inside the window are rejected before any per-tx state is touched.
- **Per-tx**: the same tx may be retried at most once every 2 minutes.

**Response**: JSON array of `{txId, error?}`, one per requested ID.

**Status codes**: `200` always (per-tx errors surface in the response body), `400` invalid JSON or bad txId, `401` missing/invalid bearer token, `403` endpoint disabled.

### `GET /instructions`

List the deposit instructions this bot watches, so a standby instance can learn the
ones it never saw. Requires `Authorization: Bearer <PeerApiKey>`; disabled (403) if
`PeerApiKey` is empty.

**Query**: `since` — optional RFC3339 timestamp. Returns instructions requested, or
deposited to, at or after it. Omitted, returns every instruction.

**Response** (JSON):

| Field          | Type     | Description                                                      |
| -------------- | -------- | ---------------------------------------------------------------- |
| `instructions` | string[] | The deposit instructions this bot watches                          |
| `asOf`         | string   | This server's clock when it read them — use as the next `since`    |

Take `asOf` from the response rather than using your own clock, so the cursor
cannot drift between instances whose clocks disagree.

This list names the VSC account behind every deposit address the bot has ever
handed out. It is therefore gated on `PeerApiKey` and **not** on `OpsApiKey` — a
frontend or monitoring system that needs `/health` and `/retry` must not be able
to enumerate depositors.

**Status codes**: `200` ok, `400` unparseable `since`, `401` missing/invalid bearer
token, `403` endpoint disabled.

---

## Configuration

### CLI Flags

| Flag              | Default   | Description                                                     |
| ----------------- | --------- | --------------------------------------------------------------- |
| `-init`           | `false`   | Initialize config files and exit                                |
| `-debug`          | `false`   | Enable debug logging                                            |
| `-network`        | `mainnet` | VSC network: `mainnet`, `testnet`, or `devnet`                  |
| `-chain`          | `btc`     | Chain to monitor: `btc`, `ltc`, `dash`, `doge`, `bch`           |
| `-chain-network`  | `mainnet` | Chain network: `mainnet`, `testnet`, `regtest`                  |
| `-port`           | `0`       | HTTP port override (0 = use config file value, default 8000)    |
| `-data-dir`       | `data`    | Data directory for config files and storage                     |

### Mapping Bot Config (`config.json`)

Defined in `mapper/config.go`. Created on first run with `-init`.

| Field                   | Type     | Default                                          | Description                                                                                 |
| ----------------------- | -------- | ------------------------------------------------ | ------------------------------------------------------------------------------------------- |
| `ContractId`            | string   | `ADD_MAPPING_CONTRACT_ID`                        | The VSC contract ID for the chain's mapping contract. Must be set before running.           |
| `ConnectedGraphQLAddrs` | string[] | `["http://0.0.0.0:8080/api/v1/graphql"]`         | Ordered list of VSC node GraphQL endpoints. The first entry is primary; others are fallbacks tried in order with a 500ms pause between attempts. |
| `HttpPort`              | uint16   | `8000`                                           | Port the mapping bot's HTTP server listens on.                                              |
| `SignApiKey`            | string   | `""`                                             | Bearer token for `/sign` only. Grants backup Bitcoin-signing permission — keep separate from `OpsApiKey`. If empty, `/sign` returns 403. |
| `OpsApiKey`             | string   | `""`                                             | Bearer token for `/retry` and the authenticated view of `/health`. Safe to share with a frontend or monitoring system. If empty, `/retry` returns 403 and `/health` hides failed-tx details. |
| `RcLimit`               | uint     | `10000`                                          | Resource-credit limit attached to every submitted L2 transaction. Set higher if contract calls regularly exceed it. |
| `BotEthPrivKey`         | string   | auto-generated on first run                       | secp256k1 key used to sign every VSC L2 transaction (`did:pkh:eip155` caller). Persisted to `config.json` — see note below. |
| `Peers`                 | object[] | `[]`                                             | Sibling instances to sync deposit instructions with. Each entry is `{"Url": "https://...", "ApiKey": "<that peer's PeerApiKey>"}`. See **Standby instances**. |
| `PeerApiKey`            | string   | `""`                                             | Bearer token **this** bot requires on its own `GET /instructions`. Separate from `OpsApiKey`: it discloses every depositor's account. If empty, `GET /instructions` returns 403. |
| `PeerSyncIntervalSecs`  | uint     | `300`                                            | How often each peer's instructions are pulled. Pushes do not wait for it. |
| `StandbyDelayBlocks`    | uint     | `0`                                              | Act this many contract blocks **after** the confirmation depth, so a healthy primary handles each deposit and payout first. `0` = not a standby. Counted in contract depth, not chain tip. See **Standby instances**. |

> **Upgrade note**: Earlier versions used a singular `ConnectedGraphQLAddr` string. On upgrade, either rename the field to `ConnectedGraphQLAddrs` and wrap the value in a list, or delete the config file and re-init.

> **Private key handling**: `BotEthPrivKey` is written to `config.json` in plaintext. Restrict filesystem permissions on the data directory so only the bot process can read it, and back up the key before deleting the file — losing it means abandoning any RCs funded on the derived DID.

### L2 Signing Key Setup (first run)

All contract calls go through the VSC L2 transaction pool, signed with
`BotEthPrivKey` under a `did:pkh:eip155` caller. On first run the bot
generates a fresh key, logs the derived DID at `slog.Warn` level, and
persists the key to `config.json`.

The derived DID needs a small HBD balance on VSC L2 to pay for RCs — DIDs
have no free allotment. Transfer ~1 HBD on VSC L2 to the logged DID before
the bot can submit `map`/`confirmSpend` transactions. Top up when the
balance drops.

### Other Config Files

The bot also loads this standard VSC config file from the data directory:

- **DB config** (`dbConfig.json`): MongoDB connection string.

(The mapping bot no longer requires `identityConfig.json` or `hiveConfig.json`
— those were needed when contract calls were broadcast via Hive custom_json.)

## Standby instances

A second or third bot watching the same contract, so deposits are still mapped when
the primary crashes hard or its host goes away.

### Why a standby needs syncing to be any use

The contract credits a deposit by its **instruction**, and every deposit address is
derived from one. The P2WSH script commits only to `sha256(instruction)`, so an
instruction **cannot be recovered from the chain**. An instance that never saw the
request can never derive the address, never match the output, and never map the
deposit.

Each bot stores the instructions requested through its own `POST /`. So without
syncing, a standby watches only the addresses *it* handed out — it covers exactly
the deposits it is not needed for. The failure that matters is a deposit address
handed out days ago with BTC arriving while the primary is down, and an unsynced
standby does nothing about it.

`Peers` closes that, in two directions:

- **Push** — on every newly requested instruction, to each peer's ordinary public
  `POST /`. That is the same request a user makes, so no secret is shared to send
  one, and the peer derives the identical address. Best effort.
- **Pull** — on `PeerSyncIntervalSecs` and once at startup, from each peer's
  `GET /instructions`. This is the path that must be right: it is what lets an
  instance that was down catch up on everything it missed. It needs that peer's
  `PeerApiKey`.

A push is only sent for an instruction that was new to the sending bot, which is
what stops pushes bouncing between instances forever.

### Why duplicate work is already safe

Two bots mapping the same block do not double-credit and do not fight:

- `ParseBlock` skips any output the contract has already recorded as observed, so a
  bot whose peer already mapped a deposit submits **nothing** — not a rejected call,
  no call at all.
- The contract keeps a per-block-height list of observed `(txid, vout)` pairs and
  ignores a repeat, so even a dead heat credits once.
- `confirmSpend` is idempotent, and the bot skips a spend the contract no longer
  lists.
- A broadcast refused because the network already has that exact transaction counts
  as sent, not as a failure (`isAlreadyBroadcast`).

So the cost of a standby is RC on what it actually submits, and `StandbyDelayBlocks`
is what keeps that near zero while the primary is healthy.

### How the delay is counted

Every action waits for its Bitcoin block to be a given depth into the contract's
own header chain: `ConfirmationsRequired`, which is **4 on mainnet** and 2 on the
testnets. `StandbyDelayBlocks` is added **on top of that depth**, so a primary
(`0`) acts at `block + 4` and a standby at `1` acts at `block + 5` — a full block
later, by which time it finds the deposit already observed, or the spend already
settled, and submits nothing at all. Two standbys want different numbers (`1` and
`2`), so they do not race each other either.

The delay applies to deposits (`HandleMap` and the historical address scan) and to
payouts (`confirmSpend`). It deliberately does **not** apply to the vault-rotation
driver: those ops are owner-only, so at most one instance can run them and there
is no race to lose.

> Counting the delay against the **chain tip** instead does nothing, which is what
> this did before BOT-STANDBY-2. The contract's headers come from the chain, so its
> height can never exceed the tip: by the time `contractHeight >= block + 4` the tip
> is past `block + 4` as well, and any delay of 4 or less had already elapsed. A
> standby so configured logged zero holds and acted in the same moment as the
> primary, paying RC to race it.

### Setting one up

On the **primary**, add the standby as a peer and set a token for it to read:

```jsonc
{
  "PeerApiKey": "<long random string, this bot's own>",
  "Peers": [
    { "Url": "https://btc-standby.example.com", "ApiKey": "<the standby's PeerApiKey>" }
  ]
}
```

On the **standby**, mirror it and add the delay:

```jsonc
{
  "ContractId": "<the same contract id as the primary>",
  "PeerApiKey": "<long random string, this bot's own>",
  "Peers": [
    { "Url": "https://btc-primary.example.com", "ApiKey": "<the primary's PeerApiKey>" }
  ],
  "StandbyDelayBlocks": 1,
  "SignApiKey": ""
}
```

Checklist per operator:

1. **Its own MongoDB.** The block lease coordinates processes sharing one database;
   separate operators share nothing and do not need to.
2. **Its own `BotEthPrivKey`.** Generated on first run, with the derived DID logged
   at `WARN`. Fund that DID with HBD on VSC L2 — DIDs get no free RC allotment, so
   it cannot sit at zero. A standby with `StandbyDelayBlocks` set submits only what
   the primary missed, so it needs far less than a primary; watch the DID's balance
   rather than guessing.
3. **Leave `SignApiKey` empty** unless this operator holds the Bitcoin backup key.
   `/sign` grants backup-path signing and is the highest-privilege endpoint.
4. **Its own `PeerApiKey`**, different from `OpsApiKey` and from every other bot's.
5. **Its own chain API, and not the primary's.** This is the single most valuable
   thing a standby brings, ahead of the spare host.

   The 30-hour mainnet stall of 18-19 Dec 2026 was not a bot fault: mempool.space
   simply stopped answering that server (every request timing out, while
   blockstream.info answered in 0.3s from the same host), and it was the bot's only
   configured source. Deposits were mapped 7-13 hours late and one had to be
   submitted by hand. A standby pointed at the same API would have been just as
   blind; one pointed at a different API would have covered the whole window.

   So give each instance a different `-chain-api` ordering, and prefer sources the
   other operators are not using:

   ```bash
   # primary
   -chain-api https://blockstream.info/api,https://mempool.space/api
   # standby
   -chain-api https://<your-own-esplora>/api,https://blockstream.info/api
   ```

   Several operators pulling every raw block through one public API will also meet
   its rate limits, which is the same failure arriving more slowly.
6. **`ContractId` must match the primary exactly.** It is not a placeholder to
   invent: the only placeholder this bot writes is the literal string
   `ADD_MAPPING_CONTRACT_ID` from `-init`.

### `StandbyDelayBlocks`

Makes the instance wait this many contract blocks **past** `ConfirmationsRequired`
before it acts on a block. A healthy primary handles the deposit first; the standby
then finds the output already observed and submits nothing. It spends RC only on
what the primary actually missed.

`1` is the usual value: on BTC that is roughly one block time (~10 min) before the
standby covers a block the primary skipped. Raise it to trade failover latency for
RC; leave it `0` on the primary. Give a second standby `2`, so the two are ordered
behind each other as well as behind the primary.

The delay covers the withdrawal side too (`confirmSpend`), not just deposits. It
has to: `HandleConfirmations` is gated on the same contract depth, so without the
delay a standby paid for a payout the primary was already making. Only the
vault-rotation driver is exempt, because its ops are owner-only and cannot race.

### Checking it works

```bash
# From the standby's host: can it read the primary's instructions?
curl -s -H "Authorization: Bearer <primary PeerApiKey>" \
  https://btc-primary.example.com/instructions | jq '.instructions | length'

# The standby's own view should converge on the same count.
curl -s -H "Authorization: Bearer <standby PeerApiKey>" \
  https://btc-standby.example.com/instructions | jq '.instructions | length'
```

The standby's log reports `deposit-instruction sync with peer instances is on` at
start, then `pulled deposit instructions from a peer` with a `new` count whenever it
learns any. A peer it cannot reach is a `WARN`, and the cursor does not advance past
a failing peer, so that window is re-asked rather than lost.

## Running All Chains

Run one instance per chain, each with its own data directory and port:

```bash
# BTC on port 8000
./mapping-bot -chain btc -port 8000 -data-dir data/btc &

# LTC on port 8001
./mapping-bot -chain ltc -port 8001 -data-dir data/ltc &

# DASH on port 8002
./mapping-bot -chain dash -port 8002 -data-dir data/dash &

# DOGE on port 8003
./mapping-bot -chain doge -port 8003 -data-dir data/doge &

# BCH on port 8004
./mapping-bot -chain bch -port 8004 -data-dir data/bch &
```

Each instance gets its own MongoDB database (auto-named `btc-mapping-bot`, `ltc-mapping-bot`, etc.), config files, and health endpoint. Initialize configs first with `-init`:

```bash
for chain in btc ltc dash doge bch; do
  ./mapping-bot -chain $chain -data-dir data/$chain -init
done
# Then edit each data/<chain>/config.json to set ContractId
```
