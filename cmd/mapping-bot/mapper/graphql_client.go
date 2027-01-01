package mapper

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	contractinterface "vsc-node/cmd/mapping-bot/contract-interface"
	"vsc-node/cmd/mapping-bot/database"
	"vsc-node/lib/btcvault"
	"vsc-node/lib/utils"

	graphql "github.com/hasura/go-graphql-client"
)

// review2 LOW #117 (sweep, milo review follow-up): main.go gave the
// mempool.space client a 30s timeout, but the GraphQL peer-node path
// still used http.DefaultClient (no timeout) here and in init.go's
// graphql.NewClient — an unresponsive node could hang the bot
// forever. Shared timeout client mirrors the 30s used in main.go.
var gqlHTTPClient = utils.NewHTTPClient(30 * time.Second) // I-35: HTTP/2 health checks

// ---------------------------------------------------------------------------
// Fallback helpers
// ---------------------------------------------------------------------------

// I-39 (EVM bot devnet 11-05; the BTC bot walks its endpoints the same way): a
// GraphQL endpoint cut off from its Magi peers keeps answering from a frozen
// state, and a walk that fails over only on an error reads it as truth. A
// cut-off node's last processed Hive block stops (devnet experiment: frozen 3
// min while the others moved on, caught up 20 s after the heal), so the
// endpoints are ranked by it every gqlRankEvery: one more than gqlStaleBlocks
// behind the best is walked last (still a last resort); one whose head query
// fails is walked after those that answer.
const gqlStaleBlocks = 10 // Hive blocks, ~30 s

var gqlRankEvery = 30 * time.Second

// gqlStandsStill: a head that has not moved for this long stands still. Good nodes
// stop for a look or two on mainnet (30.12), so one look without a new block is not it.
const gqlStandsStill = 5 * time.Minute

// gqlOrder is the walk order over n endpoints: ranked, or as configured (and
// always as configured for a single-endpoint override).
func (b *Bot) gqlOrder(n int) []int {
	if p := b.gqlRank.Load(); p != nil && len(*p) == n {
		return *p
	}
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// RankGqlByHead re-ranks the GraphQL endpoints by their last processed Hive
// block, at most once per gqlRankEvery (I-39).
func (b *Bot) RankGqlByHead(ctx context.Context) {
	if b.GqlURL != "" || b.GqlClient != nil || len(b.gqlURLs) < 2 {
		return
	}
	b.gqlRankMu.Lock()
	if !b.gqlRankedAt.IsZero() && time.Since(b.gqlRankedAt) < gqlRankEvery {
		b.gqlRankMu.Unlock()
		return
	}
	b.gqlRankedAt = time.Now()
	b.gqlRankMu.Unlock()
	heads := make([]uint64, len(b.gqlURLs))
	known := make([]bool, len(b.gqlURLs))
	var wg sync.WaitGroup
	for i, u := range b.gqlURLs {
		wg.Add(1)
		go func(i int, u string) {
			defer wg.Done()
			if h, err := gqlHeadOf(ctx, u); err == nil {
				heads[i], known[i] = h, true
			}
		}(i, u)
	}
	wg.Wait()
	b.gqlRankMu.Lock()
	if len(b.gqlHeads) != len(heads) {
		b.gqlHeads, b.gqlMovedAt = make([]uint64, len(heads)), make([]time.Time, len(heads))
	}
	runs := make([]bool, len(heads))
	for i, h := range heads {
		if h == 0 {
			continue
		}
		if h > b.gqlHeads[i] {
			b.gqlMovedAt[i] = time.Now()
		}
		b.gqlHeads[i] = h
		runs[i] = time.Since(b.gqlMovedAt[i]) < gqlStandsStill
	}
	b.gqlRankMu.Unlock()
	best := believedHead(heads, runs)
	var fresh, silent, stale []int
	var staleURLs []string
	for i := range b.gqlURLs {
		switch {
		case !known[i]:
			silent = append(silent, i)
		case heads[i]+gqlStaleBlocks < best || heads[i] > best+gqlStaleBlocks:
			stale = append(stale, i)
			staleURLs = append(staleURLs, b.gqlURLs[i])
		default:
			fresh = append(fresh, i)
		}
	}
	out := append(append(append([]int{}, fresh...), silent...), stale...)
	prev := b.gqlOrder(len(b.gqlURLs))
	b.gqlRank.Store(&out)
	b.gqlCurrent.Store(int64(len(fresh)))
	b.gqlBehind.Store(int64(len(stale)))
	if fmt.Sprint(prev) != fmt.Sprint(out) && b.L != nil {
		if len(stale) > 0 {
			b.L.Warn("I-39: a GraphQL endpoint is behind the others, or far ahead of them; it is read last until they agree", "endpoints", staleURLs, "best_block", best)
		} else {
			b.L.Info("I-39: every GraphQL endpoint is current again", "best_block", best)
		}
	}
}

// believedHead is the head the endpoints are measured by: the highest one told
// (0 = not told), or the one two others agree on while they still run (I-39).
func believedHead(heads []uint64, runs []bool) uint64 {
	by := make([]int, len(heads))
	for i := range by {
		by[i] = i
	}
	slices.SortFunc(by, func(x, y int) int { return cmp.Compare(heads[y], heads[x]) })
	if len(by) >= 3 && heads[by[0]] > heads[by[1]]+gqlStaleBlocks &&
		heads[by[1]] <= heads[by[2]]+gqlStaleBlocks && runs[by[1]] && runs[by[2]] {
		return heads[by[1]]
	}
	return heads[by[0]]
}

var errNodesDisagree = errors.New("the nodes do not agree")

// oneNode in a context: only this endpoint of the list is asked.
type oneNode struct{}

// gqlWalk is the order over n endpoints for one question.
func (b *Bot) gqlWalk(ctx context.Context, n int) []int {
	if i, ok := ctx.Value(oneNode{}).(int); ok && i < n {
		return []int{i}
	}
	return b.gqlOrder(n)
}

// twoAgree asks every current endpoint and takes what two of them say alike, as Altera
// does before it shows a deposit address. id names an answer. Current nodes that all say
// something different are an error. When only one answers, its answer counts.
//
// behindToo: those behind are asked as well, and one of them may be the second to say
// what a current one says.
func twoAgree[T any](ctx context.Context, b *Bot, behindToo bool, read func(context.Context) (v T, id string, err error)) (T, error) {
	nodes := b.gqlOrder(len(b.gqlURLs))
	current := len(nodes)
	if n, late := int(b.gqlCurrent.Load()), int(b.gqlBehind.Load()); n > 0 && n+late <= len(nodes) {
		current = n
		if !behindToo {
			late = 0
		}
		nodes = append(slices.Clone(nodes[:n]), nodes[len(nodes)-late:]...)
	}
	type answer struct {
		v       T
		id      string
		err     error
		current bool
	}
	said, inFront := map[string]int{}, map[string]bool{}
	var one answer
	if b.GqlURL == "" && b.GqlClient == nil && len(nodes) > 1 {
		ch := make(chan answer, len(nodes))
		for at, i := range nodes {
			go func() {
				c, cancel := context.WithTimeout(context.WithValue(ctx, oneNode{}, i), 10*time.Second)
				defer cancel()
				a := answer{current: at < current}
				a.v, a.id, a.err = read(c)
				ch <- a
			}()
		}
		for range nodes {
			a := <-ch
			if a.err != nil {
				continue
			}
			said[a.id]++
			inFront[a.id] = inFront[a.id] || a.current
			if said[a.id] >= 2 && inFront[a.id] {
				return a.v, nil
			}
			one = a
		}
	}
	switch len(said) {
	case 0: // one endpoint, or none of the current ones answered: the walk decides
		v, _, err := read(ctx)
		return v, err
	case 1:
		return one.v, nil
	}
	var none T
	return none, fmt.Errorf("%w: %d different answers", errNodesDisagree, len(said))
}

// agreedOrFirst is twoAgree for what must not wait: when no two nodes say the same (they
// can be a block apart) the first in the walk decides.
func agreedOrFirst[T any](ctx context.Context, b *Bot, what string, id func(T) string, read func(context.Context) (T, error)) (T, error) {
	v, err := twoAgree(ctx, b, false, func(ctx context.Context) (T, string, error) {
		v, err := read(ctx)
		return v, id(v), err
	})
	if errors.Is(err, errNodesDisagree) {
		b.L.Warn("the nodes do not agree; going by the first one", "on", what, "err", err)
		return read(ctx)
	}
	return v, err
}

// gqlHeadOf is an endpoint's last processed Hive block (localNodeInfo).
func gqlHeadOf(ctx context.Context, url string) (uint64, error) {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, url, strings.NewReader(`{"query":"{ localNodeInfo { last_processed_block } }"}`))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := gqlHTTPClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	var out struct {
		Data struct {
			LocalNodeInfo *struct {
				LastProcessedBlock uint64 `json:"last_processed_block"`
			} `json:"localNodeInfo"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil || out.Data.LocalNodeInfo == nil {
		return 0, fmt.Errorf("no localNodeInfo from %s", url)
	}
	return out.Data.LocalNodeInfo.LastProcessedBlock, nil
}

// gqlHTTPPost sends bodyBytes as a JSON POST to each configured URL in order,
// stopping at the first URL that answers the question. The decode func is called
// with that response and its result is returned directly. Network errors, non-2xx
// HTTP responses, unreadable answers and GraphQL errors trigger fallback to the
// next URL.
func (b *Bot) gqlHTTPPost(ctx context.Context, bodyBytes []byte, decode func(*http.Response) error) error {
	urls := b.gqlURLs
	if b.GqlURL != "" {
		urls = []string{b.GqlURL}
	}
	var lastErr error
	var refused []string
	for i, idx := range b.gqlWalk(ctx, len(urls)) { // I-39: freshest endpoints first
		url := urls[idx]
		if i > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(bodyBytes))
		if err != nil {
			// Bad URL — non-retriable.
			return fmt.Errorf("build request for %s: %w", url, err)
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := gqlHTTPClient.Do(req)
		if err != nil {
			lastErr = err
			continue // network error — try next URL
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
			continue // server error — try next URL
		}
		// A node that cannot read its store, or an error page in front of it,
		// answers with status 200 too. The next one is asked. When all refuse, all their
		// reasons are returned: the callers look for the node's words in them.
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		var told struct {
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		if err == nil {
			err = json.Unmarshal(body, &told)
		}
		if err == nil && len(told.Errors) == 0 {
			resp.Body = io.NopCloser(bytes.NewReader(body))
			return decode(resp)
		}
		if err == nil {
			refused = append(refused, "graphql error: "+told.Errors[0].Message)
			continue
		}
		lastErr = fmt.Errorf("unreadable answer from %s: %w", url, err)
	}
	if len(refused) > 0 {
		return errors.New(strings.Join(refused, "; "))
	}
	if lastErr != nil {
		return lastErr
	}
	return errors.New("no GraphQL endpoints configured")
}

// gqlClientDo calls fn with each configured graphql.Client in order, stopping
// at the first success. Only errors from fn trigger fallback to the next client.
// fn should create a fresh query struct on each invocation to avoid partial-state
// issues across retries. The inter-endpoint backoff respects ctx cancellation
// so callers that give up don't block for the full 500 ms per remaining client.
func (b *Bot) gqlClientDo(ctx context.Context, fn func(*graphql.Client) error) error {
	clients := b.gqlClients
	if b.GqlClient != nil {
		clients = []*graphql.Client{b.GqlClient}
	}
	var lastErr error
	for i, idx := range b.gqlWalk(ctx, len(clients)) { // I-39: freshest endpoints first
		client := clients[idx]
		if i > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
		if err := fn(client); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	if lastErr != nil {
		return lastErr
	}
	if len(clients) == 0 {
		return errors.New("no GraphQL clients configured")
	}
	return nil
}

// ---------------------------------------------------------------------------
// Contract state queries (hasura graphql-client based)
// ---------------------------------------------------------------------------

type GetContractStateQuery struct {
	GetStateByKeys json.RawMessage `graphql:"getStateByKeys(contractId: $contractId, keys: $keys, encoding: $encoding)"`
}

func (b *Bot) fetchMultipleTxSpendKeys(
	ctx context.Context,
	registry []string,
) (map[string]*contractinterface.SigningData, error) {
	keys := make([]string, len(registry))
	for i, txId := range registry {
		keys[i] = contractinterface.TxSpendsPrefix + txId
	}

	// Paged (fetchStateHex): the node takes 100 keys at a time.
	st, err := b.fetchStateHex(ctx, keys)
	if err != nil {
		return nil, err
	}

	txSpends := make(map[string]*contractinterface.SigningData, len(registry))
	for i, txId := range registry {
		// A payout whose row is left out or unreadable stays on the list,
		// with nothing to sign: it is still open, and the others go on.
		var spend contractinterface.SigningData
		if _, err := spend.UnmarshalMsg(st[keys[i]]); err != nil {
			log.Printf("tx spend %s is listed, but its row is missing or cannot be read: %v", txId, err)
			spend = contractinterface.SigningData{}
		}
		txSpends[txId] = &spend
	}

	return txSpends, nil
}

// returns a map of transaction Ids to unsigned data that was submitted to be signed
func (b *Bot) FetchTxSpends(ctx context.Context) (map[string]*contractinterface.SigningData, error) {
	vars := map[string]interface{}{
		"contractId": b.BotConfig.ContractId(),
		"keys":       []string{contractinterface.TxSpendsRegistryKey},
		"encoding":   "hex",
	}

	var result json.RawMessage
	err := b.gqlClientDo(ctx, func(client *graphql.Client) error {
		var q GetContractStateQuery
		if err := client.Query(ctx, &q, vars, graphql.OperationName("GetContractState")); err != nil {
			return err
		}
		result = q.GetStateByKeys
		return nil
	})
	if err != nil {
		return nil, err
	}

	var stateMap map[string]json.RawMessage
	if err := json.Unmarshal(result, &stateMap); err != nil {
		return nil, err
	}

	var txSpendsRegistry contractinterface.TxSpendsRegistry
	if txSpendsData, exists := stateMap[contractinterface.TxSpendsRegistryKey]; exists &&
		string(txSpendsData) != `"null"` {
		var tmp string
		if err := json.Unmarshal(txSpendsData, &tmp); err != nil {
			return nil, err
		}
		decoded, err := hex.DecodeString(tmp)
		if err != nil {
			return nil, fmt.Errorf("error decoding tx spends registry hex: %w", err)
		}
		txSpendsRegistry, err = contractinterface.UnmarshalTxSpendsRegistry(decoded)
		if err != nil {
			return nil, err
		}
	}

	if len(txSpendsRegistry) > 0 {
		return b.fetchMultipleTxSpendKeys(ctx, txSpendsRegistry)
	}
	return make(map[string]*contractinterface.SigningData), nil
}

// ObservedSet is the set of (txid, vout) outputs the contract has already
// observed for a given block height. Keys are "<txidHex>:<vout>" where
// txidHex is the display/reversed form returned by wire.MsgTx.TxID().
type ObservedSet map[string]struct{}

// Has reports whether the given (txid, vout) was observed. txId must be the
// display/reversed hex form (same as wire.MsgTx.TxID()).
func (o ObservedSet) Has(txId string, vout int) bool {
	if o == nil {
		return false
	}
	_, ok := o[fmt.Sprintf("%s:%d", txId, vout)]
	return ok
}

// FetchObservedAtHeight loads the observed-outputs blob for a single block
// height from contract state and returns the parsed set.
//
// Storage format (see external contract spec):
//   - key:   "o-<blockHeight>" where blockHeight is a base-10 ASCII decimal
//   - value: raw binary blob whose length is a multiple of 34 bytes. Each
//     34-byte entry is 32 bytes of raw txid (display/reversed byte order,
//     matching hex.DecodeString(MsgTx.TxID())) followed by 2 bytes of vout
//     as uint16 big-endian.
//
// An absent or empty key returns an empty set with no error. Note that blocks
// older than MaxBlockRetention (1080 blocks) are pruned — a missing key for an
// old height means "pruned," not "never observed."
//
// Read from two nodes (agreedOrFirst).
func (b *Bot) FetchObservedAtHeight(ctx context.Context, blockHeight uint64) (ObservedSet, error) {
	return agreedOrFirst(ctx, b, "credited deposits", func(s ObservedSet) string { return fmt.Sprint(s) },
		func(ctx context.Context) (ObservedSet, error) { return b.observedAtHeightOf(ctx, blockHeight) })
}

func (b *Bot) observedAtHeightOf(ctx context.Context, blockHeight uint64) (ObservedSet, error) {
	key := contractinterface.ObservedPrefix + strconv.FormatUint(blockHeight, 10)

	vars := map[string]interface{}{
		"contractId": b.BotConfig.ContractId(),
		"keys":       []string{key},
		"encoding":   "hex",
	}

	var result json.RawMessage
	err := b.gqlClientDo(ctx, func(client *graphql.Client) error {
		var q GetContractStateQuery
		if err := client.Query(ctx, &q, vars, graphql.OperationName("GetContractState")); err != nil {
			return err
		}
		result = q.GetStateByKeys
		return nil
	})
	if err != nil {
		return nil, err
	}

	var stateMap map[string]json.RawMessage
	if err := json.Unmarshal(result, &stateMap); err != nil {
		return nil, err
	}

	raw, ok := stateMap[key]
	if !ok || string(raw) == "null" {
		return ObservedSet{}, nil
	}
	var hexStr string
	if err := json.Unmarshal(raw, &hexStr); err != nil {
		return nil, fmt.Errorf("decoding observed blob for height %d: %w", blockHeight, err)
	}
	if hexStr == "" {
		return ObservedSet{}, nil
	}
	blob, err := hex.DecodeString(hexStr)
	if err != nil {
		return nil, fmt.Errorf("decoding observed hex for height %d: %w", blockHeight, err)
	}
	if len(blob)%34 != 0 {
		return nil, fmt.Errorf("observed blob for height %d has invalid length %d (not a multiple of 34)", blockHeight, len(blob))
	}

	set := make(ObservedSet, len(blob)/34)
	for off := 0; off < len(blob); off += 34 {
		txidHex := hex.EncodeToString(blob[off : off+32])
		vout := binary.BigEndian.Uint16(blob[off+32 : off+34])
		set[fmt.Sprintf("%s:%d", txidHex, vout)] = struct{}{}
	}
	return set, nil
}

// signatureKeyIds lists the TSS key ids whose sign requests can carry a vault
// spend: the legacy "main" key (generation 0, and every non-vault mapping
// contract) plus the key of every generation the registry still holds short of
// PURGED. An unmap is signed by the ACTIVE generation and a migration sweep by
// the RETIRING one, so after the first rotation most spends are signed by a
// "mainv<N>" key, which a "main"-only query never sees.
func signatureKeyIds(contractId string, vaults []btcvault.Vault) []string {
	ids := []string{contractId + "-" + btcvault.VaultKeyName(0)}
	seen := map[string]bool{ids[0]: true}
	for _, v := range vaults {
		if v.Status == btcvault.VaultStatusPurged {
			continue
		}
		id := contractId + "-" + btcvault.VaultKeyName(v.Generation)
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids
}

func (b *Bot) FetchSignatures(
	ctx context.Context, msgHex []string,
) (map[string]database.SignatureUpdate, error) {
	// A registry we cannot read fails the cycle rather than silently falling back
	// to "main" only: the next cycle retries, a wrong key set would stall spends.
	vaults, err := b.FetchVaultRegistry(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read the vault registry for signature key ids: %w", err)
	}

	type tssRow struct {
		Msg    string `graphql:"msg"`
		Sig    string `graphql:"sig"`
		Status string `graphql:"status"`
	}

	out := make(map[string]database.SignatureUpdate)
	for _, keyId := range signatureKeyIds(b.BotConfig.ContractId(), vaults) {
		vars := map[string]interface{}{
			"keyId":  keyId,
			"msgHex": msgHex,
		}
		var rows []tssRow
		err := b.gqlClientDo(ctx, func(client *graphql.Client) error {
			var q struct {
				Tss []tssRow `graphql:"getTssRequests(keyId: $keyId, msgHex: $msgHex)"`
			}
			if err := client.Query(ctx, &q, vars, graphql.OperationName("GetTssRequests")); err != nil {
				return err
			}
			rows = q.Tss
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("failed graphql query for %s: %w", keyId, err)
		}

		for _, tss := range rows {
			if tss.Status != "complete" {
				continue
			}
			buf, err := hex.DecodeString(tss.Sig)
			if err != nil {
				return nil, fmt.Errorf(
					"failed to decode signature [signature:%s]: %w",
					tss.Sig, err,
				)
			}
			out[tss.Msg] = database.SignatureUpdate{Bytes: buf, IsBackup: false}
		}
	}

	return out, nil
}

// ---------------------------------------------------------------------------
// Raw HTTP GraphQL queries
// ---------------------------------------------------------------------------

// FetchTransactionStatus queries the VSC node for a transaction's current status.
func (b *Bot) FetchTransactionStatus(ctx context.Context, txId string) (string, error) {
	reqBody, err := json.Marshal(map[string]any{
		"query": `query FindTransaction($filterOptions: TransactionFilter) {
			findTransaction(filterOptions: $filterOptions) {
				status
			}
		}`,
		"variables": map[string]any{
			"filterOptions": map[string]any{
				"byId": txId,
			},
		},
	})
	if err != nil {
		return "", fmt.Errorf("failed to marshal graphql request: %w", err)
	}

	var result struct {
		Data struct {
			FindTransaction []struct {
				Status string `json:"status"`
			} `json:"findTransaction"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	err = b.gqlHTTPPost(ctx, reqBody, func(resp *http.Response) error {
		return json.NewDecoder(resp.Body).Decode(&result)
	})
	if err != nil {
		return "", fmt.Errorf("failed to query transaction status: %w", err)
	}
	if len(result.Errors) > 0 {
		return "", fmt.Errorf("graphql error: %s", result.Errors[0].Message)
	}
	if len(result.Data.FindTransaction) == 0 {
		return "", fmt.Errorf("transaction %s not found", txId)
	}
	return result.Data.FindTransaction[0].Status, nil
}

// FetchTransactionError reads the error message of a transaction's result in
// the contract outputs that hold it (modules/db/vsc/contracts
// ContractOutputResults errMsg); "" when none carries one (BOT-SLOT-BUDGET-1).
func (b *Bot) FetchTransactionError(ctx context.Context, txId string) (string, error) {
	post := func(query string, vars map[string]any, out any) error {
		reqBody, err := json.Marshal(map[string]any{"query": query, "variables": vars})
		if err != nil {
			return err
		}
		var res struct {
			Data   json.RawMessage `json:"data"`
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		if err := b.gqlHTTPPost(ctx, reqBody, func(resp *http.Response) error {
			return json.NewDecoder(resp.Body).Decode(&res)
		}); err != nil {
			return err
		}
		if len(res.Errors) > 0 {
			return fmt.Errorf("graphql error: %s", res.Errors[0].Message)
		}
		return json.Unmarshal(res.Data, out)
	}
	var tx struct {
		FindTransaction []struct {
			Output []struct {
				ID string `json:"id"`
			} `json:"output"`
		} `json:"findTransaction"`
	}
	if err := post(`query FindTransaction($filterOptions: TransactionFilter) { findTransaction(filterOptions: $filterOptions) { output { id } } }`,
		map[string]any{"filterOptions": map[string]any{"byId": txId}}, &tx); err != nil {
		return "", err
	}
	if len(tx.FindTransaction) == 0 {
		return "", fmt.Errorf("transaction %s not found", txId)
	}
	for _, o := range tx.FindTransaction[0].Output {
		var dag struct {
			GetDagByCID string `json:"getDagByCID"`
		}
		if err := post(`query($c: String!) { getDagByCID(cidString: $c) }`, map[string]any{"c": o.ID}, &dag); err != nil {
			return "", err
		}
		var out struct {
			Inputs  []string `json:"inputs"`
			Results []struct {
				ErrMsg string `json:"errMsg"`
			} `json:"results"`
		}
		if err := json.Unmarshal([]byte(dag.GetDagByCID), &out); err != nil {
			return "", fmt.Errorf("decode output %s: %w", o.ID, err)
		}
		for i, in := range out.Inputs {
			if in == txId && i < len(out.Results) && out.Results[i].ErrMsg != "" {
				return out.Results[i].ErrMsg, nil
			}
		}
	}
	return "", nil
}

// FetchAccountNonce queries the VSC node for the next unused nonce of a given
// account (did:* or hive:*). Used as the nonce header on L2-submitted txs.
func (b *Bot) FetchAccountNonce(ctx context.Context, account string) (uint64, error) {
	reqBody, err := json.Marshal(map[string]any{
		"query": `query($a: String!){ getAccountNonce(account: $a){ nonce } }`,
		"variables": map[string]any{
			"a": account,
		},
	})
	if err != nil {
		return 0, fmt.Errorf("marshal request: %w", err)
	}

	var result struct {
		Data struct {
			GetAccountNonce struct {
				Nonce uint64 `json:"nonce"`
			} `json:"getAccountNonce"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	err = b.gqlHTTPPost(ctx, reqBody, func(resp *http.Response) error {
		return json.NewDecoder(resp.Body).Decode(&result)
	})
	if err != nil {
		return 0, fmt.Errorf("fetch nonce: %w", err)
	}
	if len(result.Errors) > 0 {
		return 0, fmt.Errorf("graphql error: %s", result.Errors[0].Message)
	}
	return result.Data.GetAccountNonce.Nonce, nil
}

// SubmitTransactionV1 submits a signed VSC L2 transaction via the node's
// submitTransactionV1 mutation and returns the resulting CID tx ID.
func (b *Bot) SubmitTransactionV1(ctx context.Context, txB64, sigB64 string) (string, error) {
	reqBody, err := json.Marshal(map[string]any{
		"query": `query($tx: String!, $sig: String!){ submitTransactionV1(tx: $tx, sig: $sig){ id } }`,
		"variables": map[string]any{
			"tx":  txB64,
			"sig": sigB64,
		},
	})
	if err != nil {
		return "", fmt.Errorf("marshal request: %w", err)
	}

	var result struct {
		Data struct {
			SubmitTransactionV1 struct {
				ID *string `json:"id"`
			} `json:"submitTransactionV1"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	err = b.gqlHTTPPost(ctx, reqBody, func(resp *http.Response) error {
		return json.NewDecoder(resp.Body).Decode(&result)
	})
	if err != nil {
		return "", fmt.Errorf("submit tx: %w", err)
	}
	if len(result.Errors) > 0 {
		return "", fmt.Errorf("graphql error: %s", result.Errors[0].Message)
	}
	if result.Data.SubmitTransactionV1.ID == nil {
		return "", fmt.Errorf("submitTransactionV1 returned nil id")
	}
	return *result.Data.SubmitTransactionV1.ID, nil
}

// FetchPublicKeys returns the keys new deposit addresses are derived from: the
// ACTIVE generation's when the contract has a vault registry, else the legacy
// single key pair.
//
// BOT-ADDR-1 (testnet 2026-10-06): this read only the legacy "pubkey"/"backupkey"
// state, which a rotation does not move: three weeks after gen 1 took over, the
// bot still handed users gen 0's (DRAINING) address. Deposits there must be swept
// again, sit under the key the rotation retires, and are refused once that
// generation is purged.
//
// Read from two nodes (twoAgree).
func (b *Bot) FetchPublicKeys(ctx context.Context) (primaryKeyHex []byte, backupKeyHex []byte, err error) {
	pair, err := twoAgree(ctx, b, true, func(ctx context.Context) ([2][]byte, string, error) {
		p, k, err := b.publicKeysOf(ctx)
		return [2][]byte{p, k}, hex.EncodeToString(p) + ":" + hex.EncodeToString(k), err
	})
	return pair[0], pair[1], err
}

func (b *Bot) publicKeysOf(ctx context.Context) (primaryKeyHex []byte, backupKeyHex []byte, err error) {
	st, err := b.fetchStateHex(ctx, []string{contractinterface.VaultRegistryKey, contractinterface.VaultActiveGenKey})
	if err != nil {
		return nil, nil, err
	}
	if raw := st[contractinterface.VaultRegistryKey]; len(raw) == 0 && registryMissingAfterRotation(st[contractinterface.VaultActiveGenKey]) {
		// C1: generation > 0 active with no registry is a broken read (a rotation
		// always leaves registry entries). The legacy slots hold gen 0's retired
		// keys, so an address derived from them would direct deposits to a
		// generation the contract may no longer credit. Generation 0 with an empty
		// registry is the normal pre-fold state and keeps the legacy keys.
		return nil, nil, fmt.Errorf("vault registry missing while generation %d is active", btcvaultActive(st[contractinterface.VaultActiveGenKey]))
	} else if len(raw) > 0 {
		vaults, err := btcvault.UnmarshalVaultRegistry(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("undecodable vault registry: %w", err)
		}
		active, ok := btcvault.ReadUint32BE(st[contractinterface.VaultActiveGenKey])
		if !ok {
			return nil, nil, fmt.Errorf("vault registry present but no active generation (va)")
		}
		for _, v := range vaults {
			if v.Generation == active {
				if v.Status != btcvault.VaultStatusActive {
					return nil, nil, fmt.Errorf("generation %d is %d, not active", active, v.Status)
				}
				return v.Primary, v.Backup, nil
			}
		}
		return nil, nil, fmt.Errorf("active generation %d is not in the vault registry", active)
	}
	return b.fetchLegacyPublicKeys(ctx)
}

// fetchLegacyPublicKeys reads the single pre-rotation key pair ("pubkey"/"backupkey").
func (b *Bot) fetchLegacyPublicKeys(ctx context.Context) (primaryKeyHex []byte, backupKeyHex []byte, err error) {
	vars := map[string]interface{}{
		"contractId": b.BotConfig.ContractId(),
		"keys":       []string{contractinterface.PrimaryPublicKeyStateKey, contractinterface.BackupPublicKeyStateKey},
		"encoding":   "hex",
	}

	var result json.RawMessage
	err = b.gqlClientDo(ctx, func(client *graphql.Client) error {
		var q GetContractStateQuery
		if err := client.Query(ctx, &q, vars, graphql.OperationName("GetContractState")); err != nil {
			return err
		}
		result = q.GetStateByKeys
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	var stateMap map[string]json.RawMessage
	if err = json.Unmarshal(result, &stateMap); err != nil {
		return nil, nil, err
	}

	primaryRaw, err := unmarshalRawBytes(stateMap[contractinterface.PrimaryPublicKeyStateKey])
	if err != nil || len(primaryRaw) == 0 {
		return nil, nil, fmt.Errorf("primary public key not found in contract state")
	}

	backupRaw, _ := unmarshalRawBytes(stateMap[contractinterface.BackupPublicKeyStateKey])

	return primaryRaw, backupRaw, nil
}

// unmarshalRawBytes decodes a JSON value that is a hex-encoded byte string.
// Returns nil for null/missing values.
func unmarshalRawBytes(raw json.RawMessage) ([]byte, error) {
	if len(raw) == 0 || string(raw) == "null" || string(raw) == `"null"` {
		return nil, nil
	}

	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}

	return hex.DecodeString(s)
}

// gets last height recorded in contract state
//
// Read from two nodes (agreedOrFirst).
func (b *Bot) FetchLastHeight(ctx context.Context) (string, error) {
	return agreedOrFirst(ctx, b, "the contract's height", func(h string) string { return h }, b.lastHeightOf)
}

func (b *Bot) lastHeightOf(ctx context.Context) (string, error) {
	vars := map[string]interface{}{
		"contractId": b.BotConfig.ContractId(),
		"keys":       []string{contractinterface.LastHeightKey},
		"encoding":   "hex",
	}

	var result json.RawMessage
	err := b.gqlClientDo(ctx, func(client *graphql.Client) error {
		var q GetContractStateQuery
		if err := client.Query(ctx, &q, vars, graphql.OperationName("GetContractState")); err != nil {
			return err
		}
		result = q.GetStateByKeys
		return nil
	})
	if err != nil {
		return "", err
	}

	var stateMap map[string]json.RawMessage
	if err := json.Unmarshal(result, &stateMap); err != nil {
		return "", err
	}

	var tmp string
	if err := json.Unmarshal(stateMap[contractinterface.LastHeightKey], &tmp); err != nil {
		return "", err
	}
	decoded, err := hex.DecodeString(tmp)
	if err != nil {
		return "", fmt.Errorf("error decoding last height hex: %w", err)
	}
	return string(decoded), nil
}

// SimulateContractCall dry-runs one contract call through simulateContractCalls.
func (b *Bot) SimulateContractCall(ctx context.Context, caller, contractId, action, payload string, rcLimit uint64) (SimulatedCall, error) {
	reqBody, err := json.Marshal(map[string]any{
		"query": `query($i: SimulateContractCallsInput!){ simulateContractCalls(input: $i){ success err err_msg ret rc_used } }`,
		"variables": map[string]any{"i": map[string]any{
			"tx_id":          fmt.Sprintf("bot-dryrun-%d", time.Now().UnixNano()),
			"required_auths": []string{caller},
			"calls": []map[string]any{{
				"contract_id": contractId, "action": action, "payload": payload, "rc_limit": rcLimit,
			}},
		}},
	})
	if err != nil {
		return SimulatedCall{}, fmt.Errorf("marshal request: %w", err)
	}
	var result struct {
		Data struct {
			Sim []struct {
				Success bool    `json:"success"`
				Err     *string `json:"err"`
				ErrMsg  *string `json:"err_msg"`
				Ret     *string `json:"ret"`
				RcUsed  int64   `json:"rc_used"`
			} `json:"simulateContractCalls"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	err = b.gqlHTTPPost(ctx, reqBody, func(resp *http.Response) error {
		return json.NewDecoder(resp.Body).Decode(&result)
	})
	if err != nil {
		return SimulatedCall{}, fmt.Errorf("simulate %s: %w", action, err)
	}
	if len(result.Errors) > 0 {
		return SimulatedCall{}, fmt.Errorf("simulate %s: graphql error: %s", action, result.Errors[0].Message)
	}
	if len(result.Data.Sim) != 1 {
		return SimulatedCall{}, fmt.Errorf("simulate %s: expected 1 result, got %d", action, len(result.Data.Sim))
	}
	r := result.Data.Sim[0]
	out := SimulatedCall{Success: r.Success, RcUsed: r.RcUsed}
	if r.Err != nil {
		out.Err = *r.Err
	}
	if r.ErrMsg != nil {
		out.ErrMsg = *r.ErrMsg
	}
	if r.Ret != nil {
		out.Ret = *r.Ret
	}
	return out, nil
}

// FetchLatestKeyCommitmentType reads the newest keygen/reshare commitment the node
// holds for keyId (findTssCommitments pages newest first) and returns its type.
func (b *Bot) FetchLatestKeyCommitmentType(ctx context.Context, keyId string) (string, bool, error) {
	reqBody, err := json.Marshal(map[string]any{
		"query":     `query($k: String!){ findTssCommitments(filterOptions: {byKeyId: $k, byTypes: ["keygen", "reshare"], limit: 1}){ type } }`,
		"variables": map[string]any{"k": keyId},
	})
	if err != nil {
		return "", false, fmt.Errorf("marshal request: %w", err)
	}

	var result struct {
		Data struct {
			FindTssCommitments []struct {
				Type string `json:"type"`
			} `json:"findTssCommitments"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	err = b.gqlHTTPPost(ctx, reqBody, func(resp *http.Response) error {
		return json.NewDecoder(resp.Body).Decode(&result)
	})
	if err != nil {
		return "", false, fmt.Errorf("fetch key commitments: %w", err)
	}
	if len(result.Errors) > 0 {
		return "", false, fmt.Errorf("graphql error: %s", result.Errors[0].Message)
	}
	if len(result.Data.FindTssCommitments) == 0 {
		return "", false, nil
	}
	return result.Data.FindTssCommitments[0].Type, true, nil
}

// FetchAccountRC returns an account's currently available resource credits.
//
// VR2-04: a rotation cycle costs roughly 28,000 RC across map, topUpFeeReserve,
// migrateVault and confirmSpend, and the bot had no pre-flight at all — so a
// low-RC operator stalled a rotation MID-CYCLE, leaving a generation half-swept
// with an in-flight spend and no way to finish it from the same account. A
// testnet confirmSpend aborted at RC 83 exactly this way.
//
// Returns available RC and whether the node answered. A node that cannot report
// RC is reported as unknown rather than as zero: refusing to act on a failed
// query would turn a monitoring outage into a rotation outage.
func (b *Bot) FetchAccountRC(ctx context.Context, account string) (int64, bool, error) {
	reqBody, err := json.Marshal(map[string]any{
		"query":     `query($a: String!){ getAccountRC(account: $a){ amount } }`,
		"variables": map[string]any{"a": account},
	})
	if err != nil {
		return 0, false, fmt.Errorf("marshal request: %w", err)
	}

	var result struct {
		Data struct {
			GetAccountRC *struct {
				Amount int64 `json:"amount"`
			} `json:"getAccountRC"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	err = b.gqlHTTPPost(ctx, reqBody, func(resp *http.Response) error {
		return json.NewDecoder(resp.Body).Decode(&result)
	})
	if err != nil {
		return 0, false, fmt.Errorf("fetch account RC: %w", err)
	}
	if len(result.Errors) > 0 {
		return 0, false, fmt.Errorf("graphql error: %s", result.Errors[0].Message)
	}
	if result.Data.GetAccountRC == nil {
		return 0, false, nil // node has no RC record for this account
	}
	return result.Data.GetAccountRC.Amount, true, nil
}
