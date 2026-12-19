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
- The chain API answered HTTP 429 and the bot is pausing it (`"chain API rate-limited (HTTP 429), paused until ..."`)

**Chain API pace.** When the chain API answers 429 the bot does not ask that endpoint again until the pause ends: the endpoint's `Retry-After` if it sends one (at most 1 hour), otherwise 1 minute, doubling on each 429 in a row up to 15 minutes. With a second endpoint in `-chain-api` it uses that one meanwhile. A broadcast Bitcoin transaction's status is read once per Bitcoin block, not on every loop.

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
| `BackupWaitBlocks`      | uint     | `0`                                              | `0` for the main bot. A backup bot on the same contract sets `1`, see [Running a Backup Bot](#running-a-backup-bot). Maximum `144`. |
| `BotEthPrivKey`         | string   | auto-generated on first run                       | secp256k1 key used to sign every VSC L2 transaction (`did:pkh:eip155` caller). Persisted to `config.json` — see note below. |

> **Upgrade note**: Earlier versions used a singular `ConnectedGraphQLAddr` string. On upgrade, either rename the field to `ConnectedGraphQLAddrs` and wrap the value in a list, or delete the config file and re-init.

> **Private key handling**: `BotEthPrivKey` is written to `config.json` in plaintext. Restrict filesystem permissions on the data directory so only the bot process can read it, and back up the key before deleting the file — losing it means abandoning any RCs funded on the derived DID.

### L2 Signing Key Setup (first run)

All contract calls go through the VSC L2 transaction pool, signed with
`BotEthPrivKey` under a `did:pkh:eip155` caller. On first run the bot
generates a fresh key, logs the derived DID at `slog.Warn` level, and
persists the key to `config.json`.

The derived DID needs a small HBD balance on VSC L2 to pay for RCs — DIDs
have no free allotment. 1 HBD gives 1,000 RC, and the bot sends nothing while
it holds less than `RcLimit` (10,000), so the DID needs **at least 10 HBD**;
30 to 50 HBD leaves room for several calls in a row. Transfer it on VSC L2 to
the logged DID before the bot can submit `map`/`confirmSpend` transactions. Spent
RC comes back over 5 days. Top up when the balance drops.

### Other Config Files

The bot also loads this standard VSC config file from the data directory:

- **DB config** (`dbConfig.json`): MongoDB connection string.

(The mapping bot no longer requires `identityConfig.json` or `hiveConfig.json`
— those were needed when contract calls were broadcast via Hive custom_json.)

## Running a Backup Bot

Two bots can run on the same contract without risk to funds: a deposit is
credited once and a withdrawal is paid once. But with the same settings both send
the same call at the same moment, and both pay RC for it.

Set `BackupWaitBlocks` to `1` in the backup's `config.json`. It then acts one
block after the main bot, finds the work done and sends nothing. If the main bot
is down, the backup does the work, about one block (8 to 25 minutes) later.

- Every bot gets its own number: the main bot `0`, the first backup `1`, a second
  backup `2`, and so on. Two bots with the same number pay twice: two backups at
  `1` both step in at the same moment when the main bot is down.
- Each bot has its own `BotEthPrivKey` and its own MongoDB. Never copy another
  bot's `config.json`: two bots on one key send clashing transactions.
- If a bot drives the vault rotation (the contract owner's), it must be the one
  at `0`. A backup never retires a vault.
- A bot only watches deposit instructions registered with it (`POST /`). A
  backup covers a user's deposits only if they are registered with it too.

With a wait of 1, about 1 call in 8 is still sent twice, because two Bitcoin
blocks sometimes reach the contract close together. A wait of 2 brings that to
about 1 in 70, and the backup then takes over later (about 18 minutes).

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
