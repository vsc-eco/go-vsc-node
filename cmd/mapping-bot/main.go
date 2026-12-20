package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"vsc-node/cmd/mapping-bot/chain"
	"vsc-node/cmd/mapping-bot/database"
	"vsc-node/cmd/mapping-bot/mapper"
	"vsc-node/lib/utils"
	"vsc-node/modules/aggregate"
	systemconfig "vsc-node/modules/common/system-config"
	"vsc-node/modules/db"
)

// releaseBlockLease releases the lease with a fresh short-lived context so it
// doesn't inherit an already-expired deadline from the main-loop context.
// unusedInstructionRetention: how long an instruction that has never received a
// deposit is watched after its last request. Renewed by every request; an
// instruction with a deposit is never dropped.
const unusedInstructionRetention = 30 * 24 * time.Hour

func releaseBlockLease(bot *mapper.Bot, blockHeight uint64, instanceID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := bot.Db.State.ReleaseBlockLease(ctx, blockHeight, instanceID); err != nil {
		bot.L.Warn("failed to release block lease", "height", blockHeight, "err", err)
	}
}

// standbyHolds reports whether a standby instance should leave this block to the
// primary for now (BOT-STANDBY-1).
//
// A standby stays delay blocks behind the chain tip, so a healthy primary maps each
// deposit first. The standby then finds the output already observed in contract
// state (mapper.ParseBlock) and submits nothing at all - no duplicate call, no
// wasted RC. It spends RC only on what the primary actually missed, which is the
// point of a backup.
//
// delay 0 (an ordinary bot) never holds. An unreadable chain tip holds: a standby
// that cannot see the tip cannot tell whether it is racing ahead of the primary,
// and it can do nothing with the block either way.
//
// The caller must still run the withdrawal side while holding. HandleUnmap and
// HandleConfirmations are driven by contract state rather than by block height,
// both are safe to duplicate, and a caught-up standby holds on nearly every cycle
// - so skipping them here would mean a standby never processed a withdrawal at all.
func standbyHolds(bot *mapper.Bot, delay, blockHeight uint64, lastLog *time.Time) bool {
	if delay == 0 {
		return false
	}
	tipHeight, err := bot.Chain.Client.GetTipHeight()
	if err != nil {
		bot.L.Error("standby: could not read the chain tip; holding this block", "err", err)
		return true
	}
	if blockHeight+delay <= tipHeight {
		return false
	}
	if time.Since(*lastLog) > time.Minute {
		bot.L.Info("standby: holding this block back until the primary has had its turn",
			"blockHeight", blockHeight, "tipHeight", tipHeight, "delayBlocks", delay)
		*lastLog = time.Now()
	}
	return true
}

// sleepOrStop waits d, or less if a shutdown signal arrives.
func sleepOrStop(stop context.Context, d time.Duration) {
	select {
	case <-stop.Done():
	case <-time.After(d):
	}
}

func main() {
	args, err := parseArgs()
	if err != nil {
		slog.Error("failed to parse args", "err", err)
		os.Exit(1)
	}

	if args.debug {
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
			Level: slog.LevelDebug,
		})))
	}

	sysConfig := systemconfig.FromNetwork(args.network)
	if args.sysconfigPath != "" {
		// L8-03 (FULL-PRUNED 2026-07-09): a -sysconfig override rewrites ConsensusParams/
		// OracleParams, which the node repo requires to be network-baked and identical on
		// every node (params.go:118-129). Restrict it to devnet/mocknet — the SAME guard as
		// cmd/vsc-node/main.go — so a production -sysconfig can't silently misdirect this
		// privileged oracle binary (its BTC L1 endpoint / target contract id).
		if args.network != "devnet" && args.network != "mocknet" {
			fmt.Println("Error: sysconfig overrides only allowed on devnet/mocknet, not", args.network)
			os.Exit(1)
		}
		if err := sysConfig.LoadOverrides(args.sysconfigPath); err != nil {
			fmt.Println("Error loading sysconfig overrides:", err)
			os.Exit(1)
		}
	}
	mappingBotConfig := mapper.NewMappingBotConfig(args.dataDir)
	dbConfig := db.NewDbConfig(args.dataDir)

	configs := aggregate.New([]aggregate.Plugin{
		mappingBotConfig,
		dbConfig,
	})

	if err := configs.Init(); err != nil {
		slog.Error("failed to init configs", "err", err)
		os.Exit(1)
	}

	// DB name set below after chain resolution

	if args.isInit {
		slog.Info("config initialized", "path", args.dataDir)
		return
	}

	// CLI port override
	if args.port > 0 {
		mappingBotConfig.SetHttpPort(uint16(args.port))
	}

	contractId := mappingBotConfig.ContractId()
	if contractId == "" || contractId == "ADD_MAPPING_CONTRACT_ID" {
		slog.Error("ContractId must be set", "path", args.dataDir)
		os.Exit(1)
	}

	// Resolve chain configuration from CLI flags
	// review2 LOW #117: http.DefaultClient has no timeout, so every
	// mempool.space call could hang forever on an unresponsive endpoint.
	httpClient := utils.NewHTTPClient(30 * time.Second) // I-35: HTTP/2 health checks
	chainCfg, err := chain.Resolve(args.chainName, args.chainNetwork, httpClient)
	if err != nil {
		slog.Error("unsupported chain", "err", err)
		os.Exit(1)
	}
	if args.chainAPI != "" {
		mc, ok := chainCfg.Client.(*chain.MempoolSpaceClient)
		if !ok {
			slog.Error("-chain-api is set but this chain's client is not an Esplora client", "chain", args.chainName)
			os.Exit(1)
		}
		mc.SetBaseURLs(strings.Split(args.chainAPI, ","))
		slog.Info("chain API endpoints (B7 failover)", "count", len(mc.BaseURLs()))
	}

	// Use chain-specific default DB name if not overridden
	if dbConfig.GetDbName() == db.DefaultDbName || dbConfig.GetDbName() == "btc-mapping-bot" {
		dbConfig.SetDbName(chainCfg.DefaultDbName)
	}

	slog.Debug(
		"params",
		"vsc network", sysConfig.NetId(),
		"hive chain id", sysConfig.HiveChainId(),
		"chain", chainCfg.Name,
		"chain network", args.chainNetwork,
		"contract id", mappingBotConfig.ContractId(),
		"connected graphql", mappingBotConfig.Get().ConnectedGraphQLAddrs,
	)

	db, err := database.New(context.Background(), dbConfig.Get().DbURI, dbConfig.GetDbName())
	if err != nil {
		slog.Error("failed to create datastore", "err", err)
		os.Exit(1)
	}
	defer db.Close(context.Background())
	lastClear := time.Now()
	hostname, _ := os.Hostname()
	instanceID := fmt.Sprintf("%s-%d", hostname, os.Getpid())

	bot, err := mapper.NewBot(db, chainCfg, mappingBotConfig, sysConfig)
	if err != nil {
		slog.Error("could not initialize new bot", "err", err.Error())
		os.Exit(1)
	}

	// BOT-ADDR-2: fold every instruction the address mappings know into the durable
	// instruction store (idempotent), so an upgraded bot keeps watching them all.
	backfillCtx, backfillCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	if n, err := db.Instructions.BackfillFromAddresses(backfillCtx, db.Addresses); err != nil {
		bot.L.Error("could not backfill deposit instructions from the address mappings", "err", err)
	} else {
		bot.L.Info("deposit instructions backfilled from the address mappings", "instructions", n)
	}
	backfillCancel()

	httpCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mapBotHttpServer(httpCtx, db.Addresses, bot)
	// BOT-PEER-SYNC-1: pull the sibling instances' deposit instructions, starting
	// now. An instance that was down (or is new) cannot derive an address for an
	// instruction it never saw, so until this first pass finishes a standby
	// watches only what was requested through itself.
	go bot.RunPeerSync(httpCtx)

	// BOT-LEASE-1 (testnet 2026-10-06): a stop used to kill the bot mid-cycle with
	// the block lease held, so the next start sat idle and silent for up to
	// 2 x BlockInterval (20 minutes on BTC). Stop between cycles instead: every
	// cycle releases its lease before the loop comes round again.
	stop, stopCancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopCancel()
	var lastLeaseWaitLog time.Time
	var lastStandbyLog time.Time
	var blocks rawBlockCache // I-42

	var wg sync.WaitGroup
	for {
		if stop.Err() != nil {
			bot.L.Info("shutdown signal received; stopping between cycles with no block lease held")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		bot.RankGqlByHead(ctx) // I-39: a GraphQL endpoint far behind is read last

		// Periodic cleanup (every 24h)
		if time.Since(lastClear).Hours() > 24 {
			_, err := db.Addresses.DeleteOlderThan(ctx, 24*30*time.Hour)
			if err != nil {
				bot.L.Error("error deleting expired addresses", "err", err)
			}
			// BOT-ADDR-2: the watched set is the instruction store. Only an
			// instruction that never received a deposit and was not requested for
			// unusedInstructionRetention is dropped (a bound on what the public
			// request endpoint can make the bot watch); one that saw a deposit stays.
			if n, err := db.Instructions.DeleteStale(ctx, unusedInstructionRetention); err != nil {
				bot.L.Error("error deleting stale deposit instructions", "err", err)
			} else if n > 0 {
				bot.L.Info("deleted unused deposit instructions", "count", n)
				bot.ResetDepositIndex()
			}
			// Clean up txs stuck in "sent" state for > 7 days (likely failed broadcasts)
			_, err = db.State.DeleteOldSentTransactions(ctx, 7*24*time.Hour)
			if err != nil {
				bot.L.Error("error deleting old sent transactions", "err", err)
			}
			// BOT-PENDING-STALE-1: the per-cycle reconcile (mapper.reconcilePending)
			// drops a pending spend as soon as the contract stops listing it. This is
			// the backstop for one whose txid the contract never listed again while
			// the spend set was unreadable — otherwise it counts towards
			// /health pendingUnsigned forever.
			if n, err := db.State.DeleteOldPendingTransactions(ctx, 7*24*time.Hour); err != nil {
				bot.L.Error("error deleting old pending transactions", "err", err)
			} else if n > 0 {
				bot.L.Info("deleted pending spends older than 7 days", "count", n)
			}
			lastClear = time.Now()
		}

		blockHeight, err := bot.Db.State.GetBlockHeight(ctx)
		if err != nil {
			bot.L.Error("error fetching block height from db", "err", err)
			cancel()
			continue
		}

		if blockHeight == 0 {
			startHeight, err := bot.Chain.Client.GetTipHeight()
			if err != nil {
				bot.L.Error("error fetching tip height", "err", err)
				sleepOrStop(stop, chainCfg.SleepInterval)
				cancel()
				continue
			}
			bot.L.Info("no stored block height, starting from tip", "height", startHeight)

			if err := bot.Db.State.SetBlockHeight(ctx, startHeight); err != nil {
				bot.L.Error("error seeding block height", "err", err)
				sleepOrStop(stop, chainCfg.SleepInterval)
				cancel()
				continue
			}
			blockHeight = startHeight
		}

		leaseAcquired, err := bot.Db.State.TryAcquireBlockLease(ctx, blockHeight, instanceID, 2*chainCfg.BlockInterval)
		if err != nil {
			bot.L.Error("error acquiring block lease", "height", blockHeight, "err", err)
			cancel()
			sleepOrStop(stop, chainCfg.SleepInterval)
			continue
		}
		if !leaseAcquired {
			// Another bot instance is processing this height right now (or a
			// previous instance stopped without releasing it; the lease expires).
			if time.Since(lastLeaseWaitLog) > time.Minute {
				bot.L.Info("waiting for another instance's block lease", "height", blockHeight)
				lastLeaseWaitLog = time.Now()
			}
			cancel()
			sleepOrStop(stop, 2*time.Second)
			continue
		}

		// BOT-STANDBY-1 (see standbyHolds): leave this block to the primary for now,
		// but run exactly what the at-head branch below runs first - a caught-up
		// standby is in here nearly every cycle, and the withdrawal side must not
		// stop with it.
		if standbyHolds(bot, mappingBotConfig.StandbyDelayBlocks(), blockHeight, &lastStandbyLog) {
			bot.HandleUnmap()
			bot.HandleConfirmations()
			bot.HandleVaultRotation()
			bot.RetryFailedMaps()
			bot.WarnKeyExpiry()
			releaseBlockLease(bot, blockHeight, instanceID)
			sleepOrStop(stop, chainCfg.SleepInterval)
			cancel()
			continue
		}

		hash, status, err := bot.Chain.Client.GetBlockHashAtHeight(blockHeight)
		if status == http.StatusNotFound {
			bot.L.Info("no new block")
			// At head — still run unmap/confirmations, then sleep before checking again
			bot.HandleUnmap()
			bot.HandleConfirmations()
			bot.HandleVaultRotation()
			bot.RetryFailedMaps() // BOT-DEADLETTER-PURGE-STUCK-1
			bot.WarnKeyExpiry()   // B8: D7 key-expiry alarm
			releaseBlockLease(bot, blockHeight, instanceID)
			sleepOrStop(stop, chainCfg.SleepInterval)
			cancel()
			continue
		} else if err != nil {
			bot.L.Error("error fetching block hash", "height", blockHeight, "err", err)
			releaseBlockLease(bot, blockHeight, instanceID)
			sleepOrStop(stop, chainCfg.SleepInterval)
			cancel()
			continue
		}
		blockBytes, err := blocks.get(hash, bot.Chain.Client.GetRawBlock) // I-42: not again while it waits for depth
		if err != nil {
			bot.L.Error("error fetching raw block", "hash", hash, "err", err)
			releaseBlockLease(bot, blockHeight, instanceID)
			sleepOrStop(stop, chainCfg.SleepInterval)
			cancel()
			continue
		}

		// Run map and unmap concurrently, but wait for both to finish before
		// advancing to the next block.
		var mapped bool
		wg.Add(2)
		go func() {
			defer wg.Done()
			mapped = bot.HandleMap(blockBytes, blockHeight)
		}()
		go func() {
			defer wg.Done()
			bot.HandleUnmap()
			bot.HandleConfirmations()
			// Drive the vault-rotation lifecycle (build the next migration tranche /
			// write off an un-sweepable residual / advance retire→purge). Runs after
			// confirmations so a sweep that just settled is seen as settled. No-op on a
			// contract with no vault registry, and internally rate-limited.
			bot.HandleVaultRotation()
			bot.RetryFailedMaps() // BOT-DEADLETTER-PURGE-STUCK-1
			bot.WarnKeyExpiry()   // B8: D7 key-expiry alarm
		}()
		wg.Wait()
		releaseBlockLease(bot, blockHeight, instanceID)

		cancel()
		// If the block wasn't processed (e.g., not yet in the contract), sleep before retrying.
		if !mapped {
			sleepOrStop(stop, chainCfg.SleepInterval)
		}
	}
}
