package main

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"vsc-node/cmd/mapping-bot/database"
	"vsc-node/cmd/mapping-bot/mapper"
	"vsc-node/modules/gql/clientkey"

	"github.com/go-playground/validator/v10"
)

var requestValidator = validator.New(validator.WithRequiredStructEnabled())

// staleBlockMultiplier is how many block intervals without a processed block
// before health is degraded. 2x gives one missed block of headroom.
const staleBlockMultiplier = 2

// authorizedBearer reports whether the request's Authorization header carries
// the expected bearer API key. The comparison is constant-time to avoid
// leaking the key via timing side-channels. apiKey must be non-empty; an empty
// apiKey always returns false.
func authorizedBearer(authHeader, apiKey string) bool {
	if apiKey == "" {
		return false
	}
	expected := "Bearer " + apiKey
	return subtle.ConstantTimeCompare([]byte(authHeader), []byte(expected)) == 1
}

func mapBotHttpServer(
	ctx context.Context,
	addressStore *database.AddressStore,
	bot *mapper.Bot,
) {
	if addressStore == nil {
		fmt.Fprintf(os.Stderr, "datastore or mutext not providred\n")
		return
	}

	// Migration notice: /retry and authenticated /health moved from SignApiKey
	// to OpsApiKey. Flag operators who have only the old key set so they don't
	// discover the silent 403 / hidden-detail behavior via production.
	if bot.BotConfig.SignApiKey() != "" && bot.BotConfig.OpsApiKey() == "" {
		slog.Warn("OpsApiKey is not set — /retry will return 403 and /health will hide failed-tx detail. " +
			"Set OpsApiKey in config.json (separate from SignApiKey) to re-enable these.")
	}

	mux := http.NewServeMux()
	mux.Handle("GET /health", healthHandler(bot))
	mux.Handle("POST /sign", signHandler(ctx, bot))
	mux.Handle("POST /retry", retryHandler(ctx, bot))
	mux.Handle("GET /instructions", instructionsHandler(ctx, bot))
	mux.Handle("/", requestHandler(ctx, bot))
	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", bot.BotConfig.HttpPort()),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      6 * time.Minute,
		IdleTimeout:       120 * time.Second,
	}
	log.Fatal(srv.ListenAndServe())
}

type healthResponse struct {
	Status          string                 `json:"status"`
	BlockHeight     uint64                 `json:"blockHeight"`
	LastBlockAt     *string                `json:"lastBlockAt"`
	StaleSecs       *int64                 `json:"staleSecs,omitempty"`
	PendingSentTxs  int                    `json:"pendingSentTxs"`            // txs broadcast but not yet confirmed
	PendingUnsigned int                    `json:"pendingUnsigned,omitempty"` // txs awaiting TSS signatures
	FailedVscTxs    []database.FailedVscTx `json:"failedVscTxs,omitempty"`    // VSC txs that reached FAILED status
	Issues          []string               `json:"issues,omitempty"`          // specific problems detected
}

func healthHandler(bot *mapper.Bot) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		height, lastAt := bot.LastBlock()

		resp := healthResponse{BlockHeight: height}

		// Count sent-but-unconfirmed txs and pending-unsigned txs
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		sentIDs, err := bot.Db.State.GetSentTransactionIDs(ctx)
		if err == nil {
			resp.PendingSentTxs = len(sentIDs)
		}
		pendingHashes, err := bot.Db.State.GetAllPendingSigHashes(ctx)
		if err == nil && len(pendingHashes) > 0 {
			resp.PendingUnsigned = len(pendingHashes)
		}

		var issues []string

		if lastAt.IsZero() {
			resp.Status = "starting"
		} else {
			ts := lastAt.UTC().Format(time.RFC3339)
			resp.LastBlockAt = &ts
			stale := int64(time.Since(lastAt).Seconds())
			staleThreshold := time.Duration(staleBlockMultiplier) * bot.Chain.BlockInterval
			if time.Since(lastAt) > staleThreshold {
				issues = append(issues, fmt.Sprintf("block processing stale for %ds", stale))
				resp.StaleSecs = &stale
			}
		}

		// Flag sent txs only after 2 new blocks have been processed since broadcast,
		// giving the transaction reasonable time to confirm.
		if resp.PendingSentTxs > 0 {
			oldestHeight, err := bot.Db.State.GetOldestSentAtHeight(ctx)
			if err == nil && oldestHeight > 0 && height >= oldestHeight+2 {
				issues = append(
					issues,
					fmt.Sprintf("%d txs broadcast but unconfirmed after 2+ blocks", resp.PendingSentTxs),
				)
			}
		}

		// Flag unsigned txs only if they've been waiting longer than 20 minutes.
		// Pending signatures are normal during TSS signing rounds.
		if resp.PendingUnsigned > 0 {
			const staleSigThreshold = 20 * time.Minute
			oldestCreated, err := bot.Db.State.GetOldestPendingCreatedAt(ctx)
			if err == nil && !oldestCreated.IsZero() && time.Since(oldestCreated) > staleSigThreshold {
				issues = append(
					issues,
					fmt.Sprintf("%d sig hashes awaiting TSS signatures for >20m", resp.PendingUnsigned),
				)
			}
		}

		// Flag failed VSC transactions. Tx details are only returned when the
		// caller presents the OpsApiKey bearer token; otherwise the response
		// is trimmed to the count so unauthenticated monitoring still works.
		failedTxs, err := bot.Db.FailedTxs.GetAll(ctx)
		if err != nil {
			issues = append(issues, "failed to query failed VSC transactions: "+err.Error())
		} else if len(failedTxs) > 0 {
			if authorizedBearer(r.Header.Get("Authorization"), bot.BotConfig.OpsApiKey()) {
				resp.FailedVscTxs = failedTxs
			}
			issues = append(issues, fmt.Sprintf("%d VSC transaction(s) failed", len(failedTxs)))
		}

		// B8: the vault keys' expiry (D7), from the bot's last hourly check.
		issues = append(issues, bot.CachedKeyExpiryIssues()...)
		// BOT-DEADLETTER-PURGE-STUCK-1: failed maps near or past their purge.
		issues = append(issues, bot.PurgeAlarms()...)
		issues = append(issues, bot.HeldDeposits()...)

		if len(issues) > 0 {
			resp.Status = "unhealthy"
			resp.Issues = issues
			w.WriteHeader(http.StatusServiceUnavailable)
		} else if !lastAt.IsZero() {
			resp.Status = "ok"
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	}
}

type requestBody struct {
	Instruction string `json:"instruction,omitempty" validate:"required"`
}

// registerLimiter bounds address registrations: 20 per client and 600 across
// all clients per minute, far above a wallet's needs (one per deposit address).
var registerLimiter = clientkey.NewRateLimiter(20, 600, time.Minute, 4096)

func requestHandler(
	globalCtx context.Context,
	bot *mapper.Bot,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		// validate incoming request + parse for vsc address
		if r.Method != http.MethodPost {
			writeResponse(w, http.StatusMethodNotAllowed, "only POST allowed")
			return
		}
		// BOT-REGISTER-FLOOD-1 (H31, row 66): this endpoint is unauthenticated
		// by design (wallets register deposit addresses), and every request
		// inserts an address record the bot then watches; nothing bounded it.
		// A per-client limit (proxy-aware client IP, clientkey.Of) and a global
		// one keep one sender from filling the store.
		if !registerLimiter.Allow(clientkey.Of(r)) {
			writeResponse(w, http.StatusTooManyRequests, "too many requests")
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // 1 MiB
		var requestBody requestBody
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&requestBody); err != nil {
			writeResponse(w, http.StatusBadRequest, "invalid request body")
			writeError(err)
			return
		}
		var trailing json.RawMessage
		if err := dec.Decode(&trailing); err == nil || !errors.Is(err, io.EOF) {
			writeResponse(w, http.StatusBadRequest, "invalid request body")
			return
		}

		if err := requestValidator.Struct(&requestBody); err != nil {
			writeResponse(w, http.StatusBadRequest, "invalid request body")
			return
		}

		// Validate the instruction semantics before generating an address.
		mainnet := bot.SystemConfig != nil && bot.SystemConfig.OnMainnet()
		// A refund to an address on this chain needs the contract's sendHome, which
		// only the BTC contract has; the other chains take a hive: refund_to only.
		chainParams := mapper.AddressRefundParams(bot.Chain)
		if err := mapper.ValidateInstructionFor(requestBody.Instruction, mainnet, chainParams, bot.ProvesSenders()); err != nil {
			writeResponse(w, http.StatusBadRequest, err.Error())
			return
		}
		// A deposit swap cannot pay out on the chain it is paid from: the contract
		// would hold the deposit for a manual refund.
		if q, err := url.ParseQuery(requestBody.Instruction); err == nil && q.Has("swap_to") && bot.Chain != nil &&
			strings.EqualFold(strings.TrimSpace(q.Get("destination_chain")), bot.Chain.Name) {
			writeResponse(w, http.StatusBadRequest, "a deposit swap cannot pay out on "+strings.ToUpper(bot.Chain.Name))
			return
		}
		// A refund_to that is one of this bot's own deposit addresses would send a
		// failed swap's refund straight back into the vault, round after round.
		if q, err := url.ParseQuery(requestBody.Instruction); err == nil {
			if refundAddr := mapper.RefundChainAddress(q.Get("refund_to"), chainParams); refundAddr != "" {
				lookCtx, lookCancel := context.WithTimeout(globalCtx, 15*time.Second)
				_, lookErr := bot.Db.Addresses.GetInstruction(lookCtx, refundAddr)
				lookCancel()
				if lookErr == nil {
					writeResponse(w, http.StatusBadRequest, "refund_to is one of this bot's deposit addresses")
					return
				}
				if !errors.Is(lookErr, database.ErrAddrNotFound) {
					writeResponse(w, http.StatusInternalServerError, "could not check refund_to")
					writeError(lookErr)
					return
				}
			}
		}

		// fetch public keys from contract state
		ctx, cancel := context.WithTimeout(globalCtx, 15*time.Second)
		defer cancel()

		// A deposit made while the bridge is stopped waits until it runs again, so no
		// address is given out. THORChain gives out none for a halted chain either.
		if bot.BridgeStopped(ctx) {
			writeResponse(w, http.StatusServiceUnavailable, "The "+strings.ToUpper(bot.Chain.Name)+" bridge is stopped right now, so no deposit address is given out. Please try again later; do not pay to an older address meanwhile.")
			return
		}

		// primaryKeyHex := bot.BotConfig.PrimaryKey()
		// primaryKey, err := hex.DecodeString(primaryKeyHex)
		// if err != nil {
		// 	writeResponse(w, http.StatusBadRequest, "primary key invalid, please set in "+bot.BotConfig.FilePath())
		// 	return
		// }
		// backupKeyHex := bot.BotConfig.BackupKey()
		// backupKey, err := hex.DecodeString(backupKeyHex)
		// if err != nil {
		// 	writeResponse(w, http.StatusBadRequest, "backup key invalid, please set in "+bot.BotConfig.FilePath())
		// 	return
		// }
		primaryKey, backupKey, err := bot.FetchPublicKeys(ctx)
		if err != nil {
			writeResponse(w, http.StatusInternalServerError, "could not fetch public keys")
			writeError(err)
			return
		}

		// Generate deposit address using the chain-specific address generator
		btcAddr, _, err := bot.Chain.AddressGen.GenerateDepositAddress(
			hex.EncodeToString(primaryKey),
			hex.EncodeToString(backupKey),
			requestBody.Instruction,
		)
		if err != nil {
			writeResponse(w, http.StatusInternalServerError, "")
			writeError(err)
			return
		}

		// insert mapping
		ctx, cancel = context.WithTimeout(globalCtx, 15*time.Second)
		defer cancel()

		// BOT-ADDR-2: the instruction is the durable record the bot watches; the
		// address of every live vault generation is derived from it. Each request
		// renews it, so an instruction in use is never forgotten.
		instrCreated, err := bot.TouchInstruction(ctx, requestBody.Instruction)
		if err != nil {
			writeResponse(w, http.StatusInternalServerError, "")
			writeError(err)
			return
		}

		addrExists := false
		if err := bot.Db.Addresses.Insert(ctx, btcAddr, requestBody.Instruction); err != nil {
			if errors.Is(err, database.ErrAddrExists) {
				addrExists = true
				writeResponse(w, http.StatusOK, "address mapping exists: "+btcAddr+" -> "+requestBody.Instruction)
			} else {
				writeResponse(w, http.StatusInternalServerError, "")
				writeError(err)
			}
		} else {
			writeResponse(w, http.StatusCreated, "address mapping created: "+btcAddr+" -> "+requestBody.Instruction)
		}
		// BOT-PEER-SYNC-1: tell the standby instances about it now, so they watch
		// it without waiting for their next pull. Only when it is new HERE, which
		// is what stops a push bouncing between instances forever.
		if instrCreated {
			bot.PushInstructionToPeers(requestBody.Instruction)
		}

		if addrExists && !instrCreated {
			return // already watched: the main loop maps its deposits
		}

		// handle this error, also allows test scripts witout bot
		if bot != nil {
			bot.QueueExistingDeposits(requestBody.Instruction, btcAddr)
		} else {
			fmt.Fprintf(os.Stderr, "no mapper state passed to http server, skipping check for previous txs")
		}
	}
}

type signatureEntry struct {
	Index     int    `json:"index"     validate:"min=0"`
	Signature string `json:"signature" validate:"required"`
}

type signRequest struct {
	TxID       string           `json:"tx_id"      validate:"required"`
	Signatures []signatureEntry `json:"signatures" validate:"required,min=1,dive"`
}

// instructionsHandler serves GET /instructions for sibling instances
// (BOT-PEER-SYNC-1): the deposit instructions this bot watches, so a standby can
// catch up on everything it missed while it was down.
//
// Authenticated with PeerApiKey, never public and never OpsApiKey: the list names
// the VSC account behind every deposit address this bot has handed out. An empty
// PeerApiKey disables the endpoint, like /sign and /retry.
func instructionsHandler(
	globalCtx context.Context,
	bot *mapper.Bot,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		apiKey := bot.BotConfig.PeerApiKey()
		if apiKey == "" {
			writeResponse(w, http.StatusForbidden, "instruction sync is disabled: set PeerApiKey in config.json")
			return
		}
		if !authorizedBearer(r.Header.Get("Authorization"), apiKey) {
			writeResponse(w, http.StatusUnauthorized, "unauthorized")
			return
		}

		var since time.Time
		if raw := r.URL.Query().Get("since"); raw != "" {
			parsed, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				writeResponse(w, http.StatusBadRequest, "since must be an RFC3339 timestamp")
				return
			}
			since = parsed.UTC()
		}

		ctx, cancel := context.WithTimeout(globalCtx, 60*time.Second)
		defer cancel()
		resp, err := bot.ListInstructionsSince(ctx, since)
		if err != nil {
			writeResponse(w, http.StatusInternalServerError, "could not read the deposit instructions")
			writeError(err)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			writeError(err)
		}
	}
}

func signHandler(
	globalCtx context.Context,
	bot *mapper.Bot,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeResponse(w, http.StatusMethodNotAllowed, "only POST allowed")
			return
		}

		// Auth: require API key in Authorization header
		apiKey := bot.BotConfig.SignApiKey()
		if apiKey == "" {
			writeResponse(w, http.StatusForbidden, "/sign endpoint disabled — set SignApiKey in config")
			return
		}
		authHeader := r.Header.Get("Authorization")
		if !authorizedBearer(authHeader, apiKey) {
			writeResponse(w, http.StatusUnauthorized, "invalid or missing API key")
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // 1 MiB
		var req signRequest
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeResponse(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		var trailing json.RawMessage
		if err := dec.Decode(&trailing); err == nil || !errors.Is(err, io.EOF) {
			writeResponse(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if err := requestValidator.Struct(&req); err != nil {
			writeResponse(w, http.StatusBadRequest, "tx_id and at least one signature are required")
			return
		}

		ctx, cancel := context.WithTimeout(globalCtx, 15*time.Second)
		defer cancel()

		tx, err := bot.Db.State.GetPendingTransaction(ctx, req.TxID)
		if err != nil {
			writeResponse(w, http.StatusNotFound, fmt.Sprintf("pending transaction not found: %s", req.TxID))
			return
		}

		// Build a signatures map keyed by sighash for each provided index
		sigMap := make(map[string]database.SignatureUpdate)
		for _, entry := range req.Signatures {
			// Validate index bounds (including negative values)
			if entry.Index < 0 || entry.Index >= len(tx.Signatures) {
				writeResponse(
					w,
					http.StatusBadRequest,
					fmt.Sprintf("index %d out of range (0-%d)", entry.Index, len(tx.Signatures)-1),
				)
				return
			}
			sigBytes, err := hex.DecodeString(entry.Signature)
			if err != nil {
				writeResponse(w, http.StatusBadRequest,
					fmt.Sprintf("signature at index %d must be valid hex", entry.Index))
				return
			}
			// Validate ECDSA DER signature length (64-73 bytes)
			if len(sigBytes) < 64 || len(sigBytes) > 73 {
				writeResponse(
					w,
					http.StatusBadRequest,
					fmt.Sprintf(
						"signature at index %d has invalid length %d (expected 64-73 bytes)",
						entry.Index,
						len(sigBytes),
					),
				)
				return
			}
			slot := tx.Signatures[entry.Index]
			if _, fits := slot.Fit(sigBytes, true); !fits {
				writeResponse(w, http.StatusBadRequest,
					fmt.Sprintf("signature at index %d is not the backup key's for this input", entry.Index))
				return
			}
			sigMap[hex.EncodeToString(slot.SigHash)] = database.SignatureUpdate{Bytes: sigBytes, IsBackup: true}
		}

		fullySigned, err := bot.Db.State.UpdateSignatures(ctx, sigMap)
		if err != nil {
			writeResponse(w, http.StatusInternalServerError, "failed to update signatures")
			writeError(err)
			return
		}

		if len(fullySigned) > 0 {
			writeResponse(w, http.StatusOK,
				fmt.Sprintf("signature applied, transaction %s is now fully signed", req.TxID))
		} else {
			writeResponse(w, http.StatusOK,
				fmt.Sprintf("%d signature(s) applied, transaction %s still awaiting more signatures", len(sigMap), req.TxID))
		}
	}
}

type retryRequest struct {
	TxIds []string `json:"txIds" validate:"required,min=1,dive,required"`
}

func retryHandler(
	globalCtx context.Context,
	bot *mapper.Bot,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Auth: separate from /sign — uses OpsApiKey so this endpoint can be
		// exposed to a frontend without also handing out signing permission.
		apiKey := bot.BotConfig.OpsApiKey()
		if apiKey == "" {
			writeResponse(w, http.StatusForbidden, "/retry endpoint disabled — set OpsApiKey in config")
			return
		}
		authHeader := r.Header.Get("Authorization")
		if !authorizedBearer(authHeader, apiKey) {
			writeResponse(w, http.StatusUnauthorized, "invalid or missing API key")
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var req retryRequest
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeResponse(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		var trailing json.RawMessage
		if err := dec.Decode(&trailing); err == nil || !errors.Is(err, io.EOF) {
			writeResponse(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if err := requestValidator.Struct(&req); err != nil {
			writeResponse(w, http.StatusBadRequest, "txIds must be a non-empty list of strings")
			return
		}
		for _, txId := range req.TxIds {
			if !database.IsValidTxID(txId) {
				writeResponse(w, http.StatusBadRequest, "txIds contain invalid txId format")
				return
			}
		}

		ctx, cancel := context.WithTimeout(globalCtx, 5*time.Minute)
		defer cancel()

		type retryResult struct {
			TxId  string `json:"txId"`
			Error string `json:"error,omitempty"`
		}
		results := make([]retryResult, 0, len(req.TxIds))
		for _, txId := range req.TxIds {
			err := bot.RetryFailedTx(ctx, txId)
			res := retryResult{TxId: txId}
			if err != nil {
				res.Error = err.Error()
			}
			results = append(results, res)
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(results)
	}
}

func writeResponse(w http.ResponseWriter, statusCode int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(statusCode)

	if len(msg) == 0 {
		return
	}

	if _, err := w.Write([]byte(msg)); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write response: %s\n", err.Error())
		return
	}
}

func writeError(err error) {
	fmt.Fprintf(os.Stderr, "%s\n", err.Error())
}
