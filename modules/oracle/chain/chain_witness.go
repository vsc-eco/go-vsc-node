package chain

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
)

// witnessChainData independently verifies chain data and returns a BLS signature.
// The witness fetches the same blocks from its own RPC, builds the identical
// transaction, and signs the resulting CID with its BLS key.
func witnessChainData(c *ChainOracle, msg *chainOracleMessage) (*chainRelayResponse, error) {
	// Parse the request payload
	var request chainRelayRequest
	if err := json.Unmarshal(msg.Payload, &request); err != nil {
		return nil, fmt.Errorf("failed to parse relay request: %w", err)
	}

	// Check if this is a replaceBlock session
	if isReplaceSession(msg.SessionID) {
		return witnessReplaceBlock(c, msg.SessionID, &request)
	}

	// Parse the session ID to get symbol, start, end blocks
	chainSymbol, _, startBlock, endBlock, err := parseChainSessionID(msg.SessionID)
	if err != nil {
		return nil, fmt.Errorf("invalid session id: %w", err)
	}

	// the range is peer-controlled and sizes the relayer's make()/RPC loop; a
	// producer never relays more than maxRelayBlocks per session, so refuse
	// anything else before fetching.
	if startBlock == 0 || endBlock < startBlock || endBlock-startBlock >= maxRelayBlocks || endBlock > math.MaxInt64 {
		return nil, fmt.Errorf("invalid block range %d-%d", startBlock, endBlock)
	}

	// Look up the local chain relayer for this symbol
	chain, ok := c.chainRelayers[strings.ToUpper(chainSymbol)]
	if !ok {
		return nil, errInvalidChainSymbol
	}

	// Verify the contract ID matches our local config
	localContractId := chain.ContractId()
	if localContractId == "" {
		return nil, fmt.Errorf("no contract ID configured locally for %s", chainSymbol)
	}
	if localContractId != request.ContractId {
		return nil, fmt.Errorf(
			"contract ID mismatch for %s: local=%s, request=%s",
			chainSymbol, localContractId, request.ContractId,
		)
	}

	// ORACLE-WITNESS-ANY-RANGE-1: sign only a range that follows what the
	// contract already holds. The producer starts at the contract height + 1
	// (fetchChainStatus); a range at or below it is old, and signing it lets
	// any peer spend every witness's RPC fetches and an oracle nonce on a
	// transaction the contract refuses. The read is local and non-blocking; if
	// it fails, or the contract has no height yet, sign as before: the
	// contract itself refuses a range that does not link to its last header.
	if contractHeight, err := c.getContractBlockHeight(request.ContractId); err == nil && contractHeight > 0 && startBlock <= contractHeight {
		return nil, fmt.Errorf("range %d-%d already relayed: the contract holds %s up to %d", startBlock, endBlock, chainSymbol, contractHeight)
	}

	// ORACLE-WITNESS-TIP-MARGIN-1: sign only blocks this witness's own node
	// counts as valid (tip minus the chain's validity threshold, the same
	// height the producer relays up to). ChainData below is capped at endBlock,
	// so without this a peer's range up to the tip was signed at 0
	// confirmations; with autoReorg off (mainnet BTC) an orphaned tip header
	// would then stop the relay. A witness whose node is a block behind
	// refuses; the round is retried at the next relay tick.
	latest, err := chain.GetLatestValidHeight()
	if err != nil {
		return nil, fmt.Errorf("failed to read this witness's valid %s height: %w", chainSymbol, err)
	}
	if endBlock > latest.blockHeight {
		return nil, fmt.Errorf("range %d-%d passes this witness's valid %s height %d", startBlock, endBlock, chainSymbol, latest.blockHeight)
	}

	// Independently fetch the same blocks from our own RPC, exactly the range
	// the producer submitted.
	count := (endBlock - startBlock) + 1
	chainDataStart := time.Now()
	blocks, err := chain.ChainData(c.ctx, startBlock, count, endBlock)
	c.logger.Debug("witness chain data fetch",
		"symbol", chainSymbol,
		"blocks", count,
		"duration", time.Since(chainDataStart),
		"err", err,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch chain data for verification: %w", err)
	}

	if len(blocks) == 0 {
		return nil, fmt.Errorf("no blocks returned for %s %d-%d", chainSymbol, startBlock, endBlock)
	}

	// Build the exact same transaction payload the producer built
	payload, err := makeTransactionPayload(blocks)
	if err != nil {
		return nil, fmt.Errorf("failed to build transaction payload: %w", err)
	}

	payloadJson, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal payload: %w", err)
	}

	tx := makeTransaction(request.ContractId, string(payloadJson), "addBlocks", chainSymbol, request.NetId, request.Nonce)

	// Hash the transaction to get the CID (must match what the producer computed)
	signableBlock, err := tx.ToSignableBlock()
	if err != nil {
		return nil, fmt.Errorf("failed to create signable block: %w", err)
	}

	txCid := signableBlock.Cid()

	// Sign the CID with our BLS key
	blsProvider, err := c.conf.BlsProvider()
	if err != nil {
		return nil, fmt.Errorf("failed to get BLS provider: %w", err)
	}

	sig, err := blsProvider.Sign(txCid)
	if err != nil {
		return nil, fmt.Errorf("failed to sign chain data: %w", err)
	}

	blsDid, err := c.conf.BlsDID()
	if err != nil {
		return nil, fmt.Errorf("failed to get BLS DID: %w", err)
	}

	// Record that we witnessed this range so we don't re-produce it
	// if we become the next block producer.
	witnessKey := fmt.Sprintf("%s:%d-%d", strings.ToUpper(chainSymbol), startBlock, endBlock)
	c.markWitnessed(witnessKey)

	c.logger.Debug("signed chain relay data",
		"symbol", chainSymbol,
		"blocks", fmt.Sprintf("%d-%d", startBlock, endBlock),
		"cid", txCid.String(),
	)

	return &chainRelayResponse{
		Signature: sig,
		Account:   c.conf.Get().HiveUsername,
		BlsDid:    blsDid.String(),
	}, nil
}

// isReplaceSession checks if a session ID is for a replaceBlock operation.
func isReplaceSession(sessionID string) bool {
	return strings.HasSuffix(sessionID, "-replace")
}

// witnessReplaceBlock verifies and signs a replaceBlocks transaction.
// The witness independently fetches the canonical block headers from its own
// RPC (walking back to find the reorg depth) and builds the same replaceBlocks
// transaction to sign.
func witnessReplaceBlock(c *ChainOracle, sessionID string, request *chainRelayRequest) (*chainRelayResponse, error) {
	// Session ID format: "SYMBOL-hiveHeight-replace"
	parts := strings.Split(sessionID, "-")
	if len(parts) < 3 {
		return nil, fmt.Errorf("invalid replace session ID: %s", sessionID)
	}
	chainSymbol := parts[0]

	chain, ok := c.chainRelayers[strings.ToUpper(chainSymbol)]
	if !ok {
		return nil, errInvalidChainSymbol
	}

	// The same contract check as the add path: the contract ID comes from the
	// peer, and without it any peer could have the witnesses sign an oracle
	// replaceBlocks (RC-free, outside the slot budget) against a contract it
	// deployed with a junk header at its stored tip.
	localContractId := chain.ContractId()
	if localContractId == "" {
		return nil, fmt.Errorf("no contract ID configured locally for %s", chainSymbol)
	}
	if localContractId != request.ContractId {
		return nil, fmt.Errorf(
			"contract ID mismatch for %s: local=%s, request=%s",
			chainSymbol, localContractId, request.ContractId,
		)
	}

	// Get the contract height to know which blocks to replace
	contractHeight, err := c.getContractBlockHeight(request.ContractId)
	if err != nil {
		return nil, fmt.Errorf("failed to get contract height: %w", err)
	}

	// Perform the same reorg detection walk-back as the producer
	reorgDetected, concatenatedHex, depth, err := c.checkForReorg(chain, request.ContractId, contractHeight)
	if err != nil {
		return nil, fmt.Errorf("failed to check for reorg: %w", err)
	}
	if !reorgDetected {
		return nil, fmt.Errorf("witness does not detect reorg at height %d", contractHeight)
	}

	// Build the same replaceBlocks transaction.
	// Payload is concatenated hex — SerializeVSC handles JSON encoding.
	tx := makeTransaction(request.ContractId, concatenatedHex, "replaceBlocks", chainSymbol, request.NetId, request.Nonce)

	signableBlock, err := tx.ToSignableBlock()
	if err != nil {
		return nil, fmt.Errorf("failed to create signable block: %w", err)
	}

	txCid := signableBlock.Cid()

	blsProvider, err := c.conf.BlsProvider()
	if err != nil {
		return nil, fmt.Errorf("failed to get BLS provider: %w", err)
	}

	sig, err := blsProvider.Sign(txCid)
	if err != nil {
		return nil, fmt.Errorf("failed to sign: %w", err)
	}

	blsDid, err := c.conf.BlsDID()
	if err != nil {
		return nil, fmt.Errorf("failed to get BLS DID: %w", err)
	}

	c.logger.Info("signed replaceBlocks data",
		"symbol", chainSymbol,
		"contractHeight", contractHeight,
		"depth", depth,
		"cid", txCid.String(),
	)

	return &chainRelayResponse{
		Signature: sig,
		Account:   c.conf.Get().HiveUsername,
		BlsDid:    blsDid.String(),
	}, nil
}
