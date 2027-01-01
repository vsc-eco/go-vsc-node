package main

// The 10-27 launch fixes, bot side:
//   RP-1  a fresh checkpoint starts at START_BLOCK or the verifier's tip, never block 1
//   RP-5  the L1 RPC must serve the chain the bridge is configured for
//   RP-6  a mined withdrawal left unconfirmed past CONFIRM_LAG_ALARM is an alarm
//   RP-7  MagiDeposit deposits (an explicit Magi recipient) are mapped
//   RP-9  the verifier stores headers on demand: the bot asks for the blocks it
//         needs (attestHistoryRoot + attestHeaders from EIP-2935 proofs fetched
//         at each newly finalized block; a block no root covers waits for a
//         new proof's root, or, when the RPC serves no recent state proofs or
//         the block is just below the tip, is linked down from the proven block
//         with submitHeaders) and tells the operator when a proof is needed
//         (NEEDS_FILE)
//   RP-11 every in-flight withdrawal is broadcast, confirmed in nonce order, and
//         queued ones are drained

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"vsc-node/modules/common/params"
)

// ---------------------------------------------------------------------------
// RP-7: MagiDeposit
// ---------------------------------------------------------------------------

// The bridge derives MagiDeposit's address for its vault from these exact bytes
// (account-mapping constants/deposit_code.go, l1-deposit); keccak256 pinned by
// TestMagiDepositCreationCodeHash on both sides.
const (
	magiDepositCreationCode     = "60a060405234801561000f575f5ffd5b506040516105b13803806105b183398101604081905261002e91610066565b6001600160a01b03811661005557604051636347e7c160e11b815260040160405180910390fd5b6001600160a01b0316608052610093565b5f60208284031215610076575f5ffd5b81516001600160a01b038116811461008c575f5ffd5b9392505050565b6080516104f96100b85f395f8181607c0152818161011a01526102ad01526104f95ff3fe608060405260043610610033575f3560e01c8063a10d096014610037578063a26e118614610058578063fbfa77cf1461006b575b5f5ffd5b348015610042575f5ffd5b506100566100513660046103f5565b6100ba565b005b610056610066366004610458565b610280565b348015610076575f5ffd5b5061009e7f000000000000000000000000000000000000000000000000000000000000000081565b6040516001600160a01b03909116815260200160405180910390f35b825f036100da57604051631f2a200560e01b815260040160405180910390fd5b6100e4828261037f565b836001600160a01b03163b5f0361010e5760405163022e258160e11b815260040160405180910390fd5b604080513360248201527f00000000000000000000000000000000000000000000000000000000000000006001600160a01b039081166044830152606480830187905283518084039091018152608490920183526020820180516001600160e01b03166323b872dd60e01b17905291515f928392908816916101909190610497565b5f604051808303815f865af19150503d805f81146101c9576040519150601f19603f3d011682016040523d82523d5f602084013e6101ce565b606091505b509150915081158061020b575080511580159061020b57508051602014158061020b57508080602001905181019061020691906104ad565b600114155b156102295760405163022e258160e11b815260040160405180910390fd5b856001600160a01b0316336001600160a01b03167fef519b7eb82aaf6ac376a6df2d793843ebfd593de5f1a0601d3cc6ab49ebb395878787604051610270939291906104c4565b60405180910390a3505050505050565b345f036102a057604051631f2a200560e01b815260040160405180910390fd5b6102aa828261037f565b5f7f00000000000000000000000000000000000000000000000000000000000000006001600160a01b0316346040515f6040518083038185875af1925050503d805f8114610313576040519150601f19603f3d011682016040523d82523d5f602084013e610318565b606091505b505090508061033a5760405163096dc0e160e01b815260040160405180910390fd5b6040515f9033907fef519b7eb82aaf6ac376a6df2d793843ebfd593de5f1a0601d3cc6ab49ebb39590610372903490889088906104c4565b60405180910390a3505050565b8080158061038d5750608081115b156103ab576040516333d1661360e11b815260040160405180910390fd5b505050565b5f5f83601f8401126103c0575f5ffd5b50813567ffffffffffffffff8111156103d7575f5ffd5b6020830191508360208285010111156103ee575f5ffd5b9250929050565b5f5f5f5f60608587031215610408575f5ffd5b84356001600160a01b038116811461041e575f5ffd5b935060208501359250604085013567ffffffffffffffff811115610440575f5ffd5b61044c878288016103b0565b95989497509550505050565b5f5f60208385031215610469575f5ffd5b823567ffffffffffffffff81111561047f575f5ffd5b61048b858286016103b0565b90969095509350505050565b5f82518060208501845e5f920191825250919050565b5f602082840312156104bd575f5ffd5b5051919050565b83815260406020820152816040820152818360608301375f818301606090810191909152601f909201601f191601019291505056"
	magiDepositCreationCodeHash = "14392c96a95bc649b2b82d231436c17e70a3fa11ee2000545193d00aa14b713b"
	create2DeployerHex          = "4e59b44847b379578588920ca78fbf26c0b4956c"
	depositEventSig             = "ef519b7eb82aaf6ac376a6df2d793843ebfd593de5f1a0601d3cc6ab49ebb395" // Deposit(address,address,uint256,string)
	maxDepositPairDistance      = 4

	// MagiDepositV2 (AFFILIATE-HBD-1): MagiDeposit with a 256-byte recipient,
	// so a swap instruction with the interface fee fits; its own CREATE2
	// address per vault, attested apart (account-mapping deposit_code.go,
	// l1-deposit MagiDepositV2.sol). Same Deposit event.
	magiDepositV2CreationCodeHash = "c727ea3c5ec544dc3ba14374e751036ed061ca7bb4122ba6417d4b4f0fc6e105"
)

const magiDepositV2CreationCode = "60a060405234801561000f575f5ffd5b506040516105b23803806105b283398101604081905261002e91610066565b6001600160a01b03811661005557604051636347e7c160e11b815260040160405180910390fd5b6001600160a01b0316608052610093565b5f60208284031215610076575f5ffd5b81516001600160a01b038116811461008c575f5ffd5b9392505050565b6080516104fa6100b85f395f8181607c0152818161011a01526102ad01526104fa5ff3fe608060405260043610610033575f3560e01c8063a10d096014610037578063a26e118614610058578063fbfa77cf1461006b575b5f5ffd5b348015610042575f5ffd5b506100566100513660046103f6565b6100ba565b005b610056610066366004610459565b610280565b348015610076575f5ffd5b5061009e7f000000000000000000000000000000000000000000000000000000000000000081565b6040516001600160a01b03909116815260200160405180910390f35b825f036100da57604051631f2a200560e01b815260040160405180910390fd5b6100e4828261037f565b836001600160a01b03163b5f0361010e5760405163022e258160e11b815260040160405180910390fd5b604080513360248201527f00000000000000000000000000000000000000000000000000000000000000006001600160a01b039081166044830152606480830187905283518084039091018152608490920183526020820180516001600160e01b03166323b872dd60e01b17905291515f928392908816916101909190610498565b5f604051808303815f865af19150503d805f81146101c9576040519150601f19603f3d011682016040523d82523d5f602084013e6101ce565b606091505b509150915081158061020b575080511580159061020b57508051602014158061020b57508080602001905181019061020691906104ae565b600114155b156102295760405163022e258160e11b815260040160405180910390fd5b856001600160a01b0316336001600160a01b03167fef519b7eb82aaf6ac376a6df2d793843ebfd593de5f1a0601d3cc6ab49ebb395878787604051610270939291906104c5565b60405180910390a3505050505050565b345f036102a057604051631f2a200560e01b815260040160405180910390fd5b6102aa828261037f565b5f7f00000000000000000000000000000000000000000000000000000000000000006001600160a01b0316346040515f6040518083038185875af1925050503d805f8114610313576040519150601f19603f3d011682016040523d82523d5f602084013e610318565b606091505b505090508061033a5760405163096dc0e160e01b815260040160405180910390fd5b6040515f9033907fef519b7eb82aaf6ac376a6df2d793843ebfd593de5f1a0601d3cc6ab49ebb39590610372903490889088906104c5565b60405180910390a3505050565b8080158061038e575061010081115b156103ac576040516333d1661360e11b815260040160405180910390fd5b505050565b5f5f83601f8401126103c1575f5ffd5b50813567ffffffffffffffff8111156103d8575f5ffd5b6020830191508360208285010111156103ef575f5ffd5b9250929050565b5f5f5f5f60608587031215610409575f5ffd5b84356001600160a01b038116811461041f575f5ffd5b935060208501359250604085013567ffffffffffffffff811115610441575f5ffd5b61044d878288016103b1565b95989497509550505050565b5f5f6020838503121561046a575f5ffd5b823567ffffffffffffffff811115610480575f5ffd5b61048c858286016103b1565b90969095509350505050565b5f82518060208501845e5f920191825250919050565b5f602082840312156104be575f5ffd5b5051919050565b83815260406020820152816040820152818360608301375f818301606090810191909152601f909201601f191601019291505056"

// depositContractAddress is the vault's MagiDeposit address (lowercase 0x hex):
// CREATE2 through the deterministic deployment proxy, salt 0, init code =
// creation code ++ abi.encode(vault).
func depositContractAddress(vault string) string {
	return depositContractAddressFor(vault, magiDepositCreationCode)
}

// depositContractAddressV2 is the vault's MagiDepositV2 address.
func depositContractAddressV2(vault string) string {
	return depositContractAddressFor(vault, magiDepositV2CreationCode)
}

// depositContracts are the vault's deposit contracts, v1 first ("" when the
// vault is not an address).
func depositContracts(vault string) []string {
	if depositContractAddress(vault) == "" {
		return nil
	}
	return []string{depositContractAddress(vault), depositContractAddressV2(vault)}
}

func depositContractAddressFor(vault, creationCode string) string {
	v, err := hex.DecodeString(strings.TrimPrefix(strings.ToLower(vault), "0x"))
	if err != nil || len(v) != 20 {
		return ""
	}
	code, _ := hex.DecodeString(creationCode)
	init := append(code, append(make([]byte, 12), v...)...)
	proxy, _ := hex.DecodeString(create2DeployerHex)
	buf := append([]byte{0xff}, proxy...)
	buf = append(buf, make([]byte, 32)...)
	buf = append(buf, keccak256(init)...)
	return "0x" + hex.EncodeToString(keccak256(buf)[12:])
}

type receiptLog struct {
	Address  string   `json:"address"`
	Topics   []string `json:"topics"`
	Data     string   `json:"data"`
	LogIndex string   `json:"logIndex"`
}

func topicAddr(t string) string {
	t = strings.ToLower(strings.TrimPrefix(t, "0x"))
	if len(t) != 64 || strings.TrimLeft(t[:24], "0") != "" {
		return ""
	}
	return "0x" + t[24:]
}

// pairedTransferIdx mirrors account-mapping's pairedTransfer: the per-receipt
// index of the Transfer that paid a token Deposit at i, or -1.
func pairedTransferIdx(logs []receiptLog, i int, sender, token, vault string, amount *big.Int) int {
	for j := i - 1; j >= 0 && j >= i-maxDepositPairDistance; j-- {
		l := logs[j]
		if !strings.EqualFold(l.Address, token) || len(l.Topics) < 3 || strings.ToLower(strings.TrimPrefix(l.Topics[0], "0x")) != TransferEventSig {
			continue
		}
		v := new(big.Int).SetBytes(hexToBytes(l.Data))
		if topicAddr(l.Topics[1]) == sender && topicAddr(l.Topics[2]) == vault && v.Cmp(amount) == 0 {
			return j
		}
		return -1
	}
	return -1
}

// scanContractDeposits returns block height's MagiDeposit deposits and the
// keys ("txhash#perReceiptIdx") of the token Transfers that paid them, which
// are not plain ERC-20 deposits (the bridge refuses them on that path).
func scanContractDeposits(rpc *ethRPC, height uint64, dc, vault string) ([]detectedDeposit, map[string]bool, error) {
	return scanContractDepositsCached(rpc, receiptCache{}, nil, height, []string{dc}, vault)
}

// scanContractDepositsCached is scanContractDeposits for the vault's deposit
// contracts dcs (MagiDeposit and MagiDepositV2) in one eth_getLogs, reading
// receipts through the block scan's cache (SCAN-AMPLIFY-1).
func scanContractDepositsCached(rpc *ethRPC, rcache receiptCache, receipts []receiptForProof, height uint64, dcs []string, vault string) ([]detectedDeposit, map[string]bool, error) {
	paid := map[string]bool{}
	addr, _ := json.Marshal(dcs)
	if len(dcs) == 1 {
		addr, _ = json.Marshal(dcs[0])
	}
	logsData, err := scanLogs(rpc, receipts, fmt.Sprintf(`{"fromBlock":"0x%x","toBlock":"0x%x","address":%s,"topics":["0x%s"]}`, height, height, addr, depositEventSig), height, dcs, depositEventSig, "")
	if err != nil {
		return nil, nil, fmt.Errorf("eth_getLogs MagiDeposit block %d: %w", height, err)
	}
	var logs []struct {
		TransactionIndex string `json:"transactionIndex"`
		TransactionHash  string `json:"transactionHash"`
		LogIndex         string `json:"logIndex"`
	}
	if err := json.Unmarshal(logsData, &logs); err != nil {
		return nil, nil, fmt.Errorf("parse MagiDeposit logs block %d: %w", height, err)
	}
	var deps []detectedDeposit
	for _, lg := range logs {
		if lg.LogIndex == "" {
			return nil, nil, fmt.Errorf("eth_getLogs returned a log with no logIndex, tx %s", lg.TransactionHash)
		}
		rData, err := rcache.get(rpc, lg.TransactionHash)
		if err != nil {
			return nil, nil, fmt.Errorf("receipt %s: %w", lg.TransactionHash, err)
		}
		var rc struct {
			Logs []receiptLog `json:"logs"`
		}
		if err := json.Unmarshal(rData, &rc); err != nil {
			return nil, nil, fmt.Errorf("decode receipt %s: %w", lg.TransactionHash, err)
		}
		idx := -1
		for i, l := range rc.Logs {
			if l.LogIndex == lg.LogIndex {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, nil, fmt.Errorf("MagiDeposit log %s not in receipt %s", lg.LogIndex, lg.TransactionHash)
		}
		l := rc.Logs[idx]
		dep := detectedDeposit{BlockHeight: height, TxIndex: int(hexToUint64(lg.TransactionIndex)), LogIndex: idx,
			TxHash: lg.TransactionHash, DepositType: "contract", Vault: strings.ToLower(vault)}
		if data := hexToBytes(l.Data); len(data) >= 32 {
			dep.Amount = new(big.Int).SetBytes(data[:32])
		}
		if len(l.Topics) == 3 {
			if token := topicAddr(l.Topics[2]); token != "" && token != "0x0000000000000000000000000000000000000000" && dep.Amount != nil {
				dep.TokenAddress = token
				if j := pairedTransferIdx(rc.Logs, idx, topicAddr(l.Topics[1]), token, strings.ToLower(vault), dep.Amount); j >= 0 {
					paid[strings.ToLower(lg.TransactionHash)+"#"+strconv.Itoa(j)] = true
				}
			}
		}
		deps = append(deps, dep)
	}
	return deps, paid, nil
}

// minETHDeposit mirrors the bridge's MinETHDeposit (account-mapping constants:
// MinETHWithdrawal / 10, 0.001 ETH; DUST-1); a real-wasm test pins the two.
var minETHDeposit = big.NewInt(1_000_000_000_000_000)

// tokenDepositMins reads the bridge's minimum deposit of each watched token: a
// tenth of its min_withdrawal, from its registry record t-{chain}-{address}
// ("symbol|decimals|min_withdrawal|...", an unset min_withdrawal being the
// bridge's default 10 USDC). nil when it cannot be read: tokens then go
// unfiltered and the bridge decides.
func tokenDepositMins(ctx context.Context, gql *vscGraphQL, cfg EVMBotConfig) map[string]*big.Int {
	if len(cfg.Tokens) == 0 {
		return nil
	}
	st, err := gql.fetchContractState(ctx, cfg.ContractID, []string{"chainid"})
	if err != nil {
		return nil
	}
	chain := st["chainid"]
	if chain == "" {
		chain = "1" // the bridge's chainId() when none is set
	}
	keyOf := map[string]string{}
	var keys []string
	for addr := range cfg.Tokens {
		k := "t-" + chain + "-" + strings.TrimPrefix(strings.ToLower(addr), "0x")
		keyOf[k] = strings.ToLower(addr)
		keys = append(keys, k)
	}
	recs, err := gql.fetchContractState(ctx, cfg.ContractID, keys)
	if err != nil {
		return nil
	}
	mins := map[string]*big.Int{}
	for k, addr := range keyOf {
		f := strings.Split(recs[k], "|")
		if len(f) < 2 {
			continue // not registered: the bridge refuses its deposits anyway
		}
		minW := int64(10_000_000)
		if len(f) >= 3 {
			if v, err := strconv.ParseInt(f[2], 10, 64); err == nil && v > 0 {
				minW = v
			}
		}
		mins[addr] = big.NewInt(minW / 10)
	}
	return mins
}

// creditable drops the deposits below the bridge's minimum for their asset
// (DUST-1). The bridge never credits one, as THORChain's observer drops an
// inbound under its dust threshold before it is observed: mapping it would
// only spend RC, its block's header and maybe a paid proof. A deposit whose
// amount or token floor is unknown is kept; the bridge decides.
func creditable(deps []detectedDeposit, tokenMins map[string]*big.Int) []detectedDeposit {
	kept := deps[:0:0]
	for _, d := range deps {
		min := minETHDeposit
		if d.TokenAddress != "" {
			min = tokenMins[strings.ToLower(d.TokenAddress)]
		}
		if !d.Held && d.Amount != nil && min != nil && d.Amount.Cmp(min) < 0 {
			slog.Info("DUST-1: deposit below the bridge's minimum, not credited and not mapped",
				"block", d.BlockHeight, "tx", d.TxHash, "type", d.DepositType, "token", d.TokenAddress, "amount", d.Amount, "min", min)
			continue
		}
		kept = append(kept, d)
	}
	return kept
}

// erc20MapPayload is an "erc20" map with a base64 receipt proof whose leaf is
// the receipt (ERC20-PAYLOAD-1).
func erc20MapPayload(dep detectedDeposit, proofNodes [][]byte) json.RawMessage {
	data, _ := json.Marshal(map[string]any{"tx_data": map[string]any{
		"block_height": dep.BlockHeight, "tx_index": dep.TxIndex, "log_index": dep.LogIndex,
		"deposit_type": "erc20", "token_address": dep.TokenAddress,
		"receipt_proof": base64.StdEncoding.EncodeToString(bytes.Join(proofNodes, nil)),
	}, "instructions": []string{}})
	return data
}

// contractMapPayload is a "contract" map: the receipt proof, base64, with the
// receipt as its leaf (not sent on its own).
func contractMapPayload(dep detectedDeposit, proofNodes [][]byte) json.RawMessage {
	data, _ := json.Marshal(map[string]any{"tx_data": map[string]any{
		"block_height": dep.BlockHeight, "tx_index": dep.TxIndex, "log_index": dep.LogIndex,
		"deposit_type": "contract", "receipt_proof": base64.StdEncoding.EncodeToString(bytes.Join(proofNodes, nil)),
	}})
	return data
}

// ---------------------------------------------------------------------------
// RP-9: headers on demand
// ---------------------------------------------------------------------------

const (
	historyContract    = "0x0000F90827F1C53a10cb7A02335B175320002935"
	historyServeWindow = uint64(8191)
	// chainFallbackMax: the most headers the bot links down by parent hash
	// (submitHeaders, ~3.4k RC each) for one block no EIP-2935 proof covers.
	chainFallbackMax = uint64(256)
	// linkNearMax: a needed block at most this far below the proven tip with
	// no attestation root is linked down at once (a few calls).
	linkNearMax    = uint64(32)
	maxAttestCache = 16
	// attestPerCall / linkPerCall: the most headers in one call (its rc_limit);
	// fewer go when the payload would pass the node's cap (packHeaders): real
	// Sepolia headers (Cancun..Glamsterdam fields) are ~1.4 KB of hex each, so
	// 6 of them made an 8,299-byte submitHeaders the node refuses (LINK-PAYLOAD-1).
	attestPerCall = 2
	linkPerCall   = 6
	// attestResendAfter / linkResendAfter: how long a submitted attestation
	// or link run may take to execute before it is sent again.
	attestResendAfter = 3 * time.Minute
	linkResendAfter   = 5 * time.Minute
)

// attestEntry holds EIP-2935 proofs fetched in the state of block F, for the
// blocks the bot needed then. They are submitted once F's header is stored (a
// proof landed at F).
type attestEntry struct {
	AccountProof []string                 `json:"account_proof"`
	Headers      map[uint64]attestedBlock `json:"headers"`
	FetchedAt    int64                    `json:"fetched_at"`
	Err          string                   `json:"err,omitempty"`
}

type attestedBlock struct {
	RLP          string   `json:"rlp"`
	StorageProof []string `json:"storage_proof"`
}

// verifierState reads keys of the ZK verifier wired into the bridge; binary
// keys (b-, hr-) go through verifierStateBin.
func verifierState(ctx context.Context, gql *vscGraphQL, contractID string, keys []string) (string, map[string]string, error) {
	return verifierStateEnc(ctx, gql, contractID, keys, false)
}

func verifierStateBin(ctx context.Context, gql *vscGraphQL, contractID string, keys []string) (string, map[string]string, error) {
	return verifierStateEnc(ctx, gql, contractID, keys, true)
}

func verifierStateEnc(ctx context.Context, gql *vscGraphQL, contractID string, keys []string, bin bool) (string, map[string]string, error) {
	st, err := gql.fetchContractState(ctx, contractID, []string{"zkverifier"})
	if err != nil {
		return "", nil, err
	}
	vid := st["zkverifier"]
	if vid == "" {
		return "", nil, fmt.Errorf("no verifier wired into the bridge")
	}
	if len(keys) == 0 {
		return vid, map[string]string{}, nil
	}
	if bin {
		vs, err := gql.fetchContractStateHex(ctx, vid, keys)
		return vid, vs, err
	}
	vs, err := gql.fetchContractState(ctx, vid, keys)
	return vid, vs, err
}

// headersStored reports which of blocks have a stored header on the verifier.
func headersStored(ctx context.Context, gql *vscGraphQL, contractID string, blocks []uint64) (map[uint64]bool, error) {
	keys := make([]string, len(blocks))
	for i, b := range blocks {
		keys[i] = "b-" + strconv.FormatUint(b, 10)
	}
	_, st, err := verifierStateBin(ctx, gql, contractID, keys)
	if err != nil {
		return nil, err
	}
	out := make(map[uint64]bool, len(blocks))
	for _, b := range blocks {
		out[b] = len(st["b-"+strconv.FormatUint(b, 10)]) >= 137
	}
	return out, nil
}

// noteHeaderNeed records that block x's header is needed (a deposit to map, a
// withdrawal to confirm).
func noteHeaderNeed(cp *Checkpoint, x uint64) {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	if cp.HeaderNeeds == nil {
		cp.HeaderNeeds = map[uint64]int64{}
	}
	if _, ok := cp.HeaderNeeds[x]; !ok {
		cp.HeaderNeeds[x] = time.Now().Unix()
		slog.Info("header needed", "block", x)
	}
}

// headerFields is every header field in RLP order, Prague through Glamsterdam
// (blockAccessListHash, slotNumber; live on Sepolia). Each is optional past
// baseFeePerGas; a header with a field not listed fails the hash check below.
var headerFields = []struct {
	name string
	num  bool
}{
	{"parentHash", false}, {"sha3Uncles", false}, {"miner", false}, {"stateRoot", false},
	{"transactionsRoot", false}, {"receiptsRoot", false}, {"logsBloom", false}, {"difficulty", true},
	{"number", true}, {"gasLimit", true}, {"gasUsed", true}, {"timestamp", true}, {"extraData", false},
	{"mixHash", false}, {"nonce", false}, {"baseFeePerGas", true}, {"withdrawalsRoot", false},
	{"blobGasUsed", true}, {"excessBlobGas", true}, {"parentBeaconBlockRoot", false}, {"requestsHash", false},
	{"blockAccessListHash", false}, {"slotNumber", true},
}

// headerRLP fetches block n's header and encodes it as RLP; the encoding must
// hash to the block hash the RPC reports.
func headerRLP(ctx context.Context, rpc *ethRPC, n uint64) ([]byte, error) {
	raw, err := callRetry(ctx, rpc, "eth_getBlockByNumber", fmt.Sprintf(`"0x%x", false`, n))
	if err != nil {
		return nil, err
	}
	var f map[string]any
	if err := json.Unmarshal(raw, &f); err != nil || f == nil {
		return nil, fmt.Errorf("block %d: bad JSON", n)
	}
	var items []byte
	for _, fd := range headerFields {
		v, ok := f[fd.name].(string)
		if !ok {
			continue
		}
		var b []byte
		if fd.num {
			// A quantity has no leading zeros, so its hex can be odd-length.
			q, ok := new(big.Int).SetString(strings.TrimPrefix(v, "0x"), 16)
			if !ok {
				return nil, fmt.Errorf("block %d: %s %q is not a quantity", n, fd.name, v)
			}
			b = q.Bytes() // minimal big-endian
		} else {
			b = hexToBytes(v)
		}
		items = append(items, rlpEncodeRaw(b)...)
	}
	out := encodeRLPList(items)
	if h, _ := f["hash"].(string); !strings.EqualFold("0x"+hex.EncodeToString(keccak256(out)), h) {
		return nil, fmt.Errorf("block %d: header RLP does not hash to %s (a header field this bot does not know?)", n, h)
	}
	return out, nil
}

// prefetchHistoryProofs fetches, in the state of finalized block F, the
// history contract's account proof and the storage proofs of the needed blocks
// in F's window. It must run while the RPC still serves F's state (geth: 128
// blocks), which is why it runs as soon as F is finalized.
// TICKSTALL-1: the needed blocks' headers are fetched proofFetchWorkers at a
// time within ctx (it runs again at every new F, so a serial fetch of a large
// backlog could outlast every tick); a header not fetched in time is left out
// and attested from a later root.
func prefetchHistoryProofs(ctx context.Context, rpc *ethRPC, f uint64, needs []uint64) *attestEntry {
	e := &attestEntry{Headers: map[uint64]attestedBlock{}, FetchedAt: time.Now().Unix()}
	var slots []string
	var xs []uint64
	for _, x := range needs {
		if x < f && f-x <= historyServeWindow && len(xs) < 1000 { // geth answers no more than 1,024 at once
			slots = append(slots, `"`+historySlotKey(x)+`"`)
			xs = append(xs, x)
		}
	}
	if len(xs) == 0 {
		return nil
	}
	raw, err := rpc.callCtx(ctx, "eth_getProof", fmt.Sprintf(`"%s", [%s], "0x%x"`, historyContract, strings.Join(slots, ","), f))
	if err != nil && !isRPCAnswer(err) {
		// I-18 (testnet 11-04, 07:00:03 and 3 more): one HTTP 429 or a
		// dropped connection here was cached as "this RPC cannot serve state
		// proofs" for the whole finalized block, and every need went to the
		// submitHeaders link-down (270,000 RC for 9 runs, the bot had 85,146:
		// the migration stalled on RC). No endpoint answered, so nothing is
		// known about the RPC: nothing is cached and the next tick asks again.
		slog.Warn("I-18: eth_getProof at a finalized block got no answer; asking again next tick (no link-down for it)",
			"block", f, "err", err)
		return nil
	}
	if err != nil {
		e.Err = err.Error()
		slog.Warn("RP-9: eth_getProof at a finalized block failed (the RPC must serve recent state); headers fall back to submitHeaders",
			"block", f, "err", err)
		return e
	}
	var p struct {
		AccountProof []string `json:"accountProof"`
		StorageProof []struct {
			Proof []string `json:"proof"`
		} `json:"storageProof"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || len(p.StorageProof) != len(xs) {
		e.Err = fmt.Sprintf("bad eth_getProof result: %v", err)
		return e
	}
	e.AccountProof = p.AccountProof
	rlps := make([][]byte, len(xs))
	_ = forEachParallel(ctx, len(xs), proofFetchWorkers, func(i int) error {
		rlp, err := headerRLP(ctx, rpc, xs[i])
		if err != nil {
			slog.Warn("RP-9: header RLP", "block", xs[i], "err", err)
			return nil
		}
		rlps[i] = rlp
		return nil
	})
	for i, x := range xs {
		if rlps[i] != nil {
			e.Headers[x] = attestedBlock{RLP: hex.EncodeToString(rlps[i]), StorageProof: p.StorageProof[i].Proof}
		}
	}
	return e
}

// historySlotKey is block x's EIP-2935 storage slot as eth_getProof takes a
// storage key: 32 bytes of hex. A shorter quantity ("0x20e") is refused by
// spec-strict clients (anvil: "odd number of digits", "invalid string length"),
// which left every attest on the submitHeaders fallback.
func historySlotKey(x uint64) string {
	return fmt.Sprintf("0x%064x", x%historyServeWindow)
}

func joinHexNodes(nodes []string) string {
	var all []byte
	for _, n := range nodes {
		all = append(all, hexToBytes(n)...)
	}
	return base64.StdEncoding.EncodeToString(all)
}

// handleHeaderNeeds stores the headers the bot needs and keeps NEEDS_FILE
// current for the operator.
func handleHeaderNeeds(ctx context.Context, rpc *ethRPC, gql *vscGraphQL, submitter *l2Submitter, cp *Checkpoint, cfg EVMBotConfig) {
	cp.mu.Lock()
	var needs []uint64
	for x := range cp.HeaderNeeds {
		needs = append(needs, x)
	}
	cp.mu.Unlock()
	sort.Slice(needs, func(i, j int) bool { return needs[i] < needs[j] })

	vid, vst, err := verifierState(ctx, gql, cfg.ContractID, []string{"h"})
	if err != nil {
		slog.Debug("verifier state", "err", err)
		return
	}
	tip, _ := strconv.ParseUint(vst["h"], 10, 64)
	wantRoot := false // a needed block below the tip waits for a new proof's root
	defer func() { writeNeedsFile(ctx, gql, cp, cfg, tip, wantRoot) }()
	if len(needs) == 0 {
		cp.mu.Lock()
		cp.AttestCache = nil
		cp.mu.Unlock()
		return
	}
	stored, err := headersStored(ctx, gql, cfg.ContractID, needs)
	if err != nil {
		return
	}
	var open []uint64
	cp.mu.Lock()
	for _, x := range needs {
		if stored[x] {
			delete(cp.HeaderNeeds, x)
		} else {
			open = append(open, x)
		}
	}
	cp.mu.Unlock()
	if len(open) == 0 {
		return
	}

	// Prefetch at the newest finalized block, once.
	fin, finErr := rpc.getFinalizedBlock()
	if f, err := fin, finErr; err == nil {
		cp.mu.Lock()
		_, have := cp.AttestCache[f]
		cp.mu.Unlock()
		if !have {
			if e := prefetchHistoryProofs(ctx, rpc, f, open); e != nil {
				cp.mu.Lock()
				cp.ProofWindow = 1
				if e.Err != "" {
					cp.ProofWindow = -1
				}
				if cp.AttestCache == nil {
					cp.AttestCache = map[uint64]*attestEntry{}
				}
				cp.AttestCache[f] = e
				for len(cp.AttestCache) > maxAttestCache {
					oldest := uint64(1<<63 - 1)
					for k := range cp.AttestCache {
						if k < oldest {
							oldest = k
						}
					}
					delete(cp.AttestCache, oldest)
				}
				cp.mu.Unlock()
			}
		}
	}

	// Submit the attestations whose root is stored now (a proof landed at F).
	cp.mu.Lock()
	var roots []uint64
	for f, e := range cp.AttestCache {
		if e != nil && e.Err == "" && f <= tip {
			roots = append(roots, f)
		}
	}
	cp.mu.Unlock()
	sort.Slice(roots, func(i, j int) bool { return roots[i] > roots[j] })
	covered := map[uint64]bool{}
	if len(roots) > 0 {
		rs, err := headersStored(ctx, gql, cfg.ContractID, roots)
		if err == nil {
			// I-45 (testnet 11-05 16:52): each needed header goes from one
			// root only, the newest that sends it, and the tick's calls stop
			// at the bot's RC. Every root used to get the whole open list, so
			// six cached roots attested 11 headers 37 times in 21 calls, each
			// declaring the rc_limit of fresh headers (~14.7k for two; a stored
			// header executes for little), and the calls RC could not cover
			// stayed pending and held every later nonce, the deposit maps
			// among them, for hours. A
			// root that sends nothing for its headers (payload cap, a refused
			// call, RC short for its own attestHistoryRoot) leaves them to the
			// next older root, as every root used to try them.
			var budget *int64 // nil: the bot's RC is unknown, no cap (as in linkDown)
			if rc, known, err := submitter.gql.fetchAccountRC(ctx, submitter.did.String()); err == nil && known {
				budget = &rc
			}
			claimed := map[uint64]bool{} // sent, or still pending, from a newer root
			for _, f := range roots {
				if !rs[f] {
					continue
				}
				var todo []uint64
				cp.mu.Lock()
				for _, x := range open {
					if _, ok := cp.AttestCache[f].Headers[x]; ok && !claimed[x] {
						todo = append(todo, x)
					}
				}
				for x := range cp.AttestCache[f].Headers {
					covered[x] = true
				}
				cp.mu.Unlock()
				if len(todo) > 0 && attestFromRoot(ctx, gql, submitter, cp, cfg, vid, f, todo, budget) {
					for _, x := range todo {
						claimed[x] = true
					}
				}
			}
		}
	}

	// A needed block below the tip with no attestation root: with an RPC that
	// serves recent state proofs, a new proof's root is prefetched and covers
	// it (cheap); without one, or when it is just below the tip, it is linked
	// down from the proven block by parent hash (~3.4k RC a header).
	cp.mu.Lock()
	window := cp.ProofWindow
	cp.mu.Unlock()
	for _, x := range open {
		if x >= tip || covered[x] {
			continue
		}
		// A10 (BI7): a new proof's root only helps a block within the
		// EIP-2935 window of the block it proves (the newest finalized one).
		// An older need wanted a proof on every tick, forever (~100+ paid
		// proofs a day), and skipped the RP-9 CRITICAL alarm below; it now
		// goes on to the link-down or the alarm.
		if window != -1 && tip-x > linkNearMax && (finErr != nil || fin < x+historyServeWindow) {
			wantRoot = true
			continue
		}
		if tip-x > chainFallbackMax {
			slog.Error("RP-9 CRITICAL: a needed header is outside every stored EIP-2935 window and too far below the tip to link down; attest it from an archive RPC",
				"block", x, "tip", tip)
			continue
		}
		// I-18 (testnet 11-04, 09:09): a near link-down the bot's RC cannot
		// pay went out one run per tick as RC refilled (~13 h for 90,000 RC)
		// while a proof, whose EIP-2935 root covers the block, was never asked
		// for. When a proof can cover it, ask for one instead.
		if window != -1 && (finErr != nil || fin < x+historyServeWindow) && !linkDownAffordable(ctx, submitter, vid, x, tip) {
			slog.Warn("I-18: linking the needed header down needs more RC than the bot has; asking for a proof instead", "block", x, "tip", tip)
			wantRoot = true
			break
		}
		cp.mu.Lock()
		recent := time.Since(time.Unix(cp.LinkSentAt, 0)) < linkResendAfter
		if !recent {
			cp.LinkSentAt = time.Now().Unix()
		}
		cp.mu.Unlock()
		if !recent {
			linkDown(ctx, rpc, submitter, vid, x, tip)
		}
		break // one run per tick
	}
}

// attestRcCeiling is the attestations' rc_limit when no dry run sizes it (as
// before I-20); attestRcFloor the least a sized one declares.
const (
	attestRcCeiling uint64 = 20_000
	attestRcFloor   uint64 = 1_000
)

// attestRC is an attestation's rc_limit: twice its dry run's rc_used, between
// attestRcFloor and attestRcCeiling (I-20, testnet 11-04 10:12-11:21). The
// node refuses a call whose rc_limit is above the RC the bot has, so the flat
// 20,000 held every attestation, and the deposit map waiting on it, while the
// bot had 13-20k RC, for an attestHeaders that uses ~3,700 RC a header (real
// wasm: 3,717 for one, 7,336 for two). An unavailable or
// refused dry run declares the ceiling, as before.
func attestRC(ctx context.Context, submitter *l2Submitter, vid, action string, payload []byte) uint64 {
	sim, err := submitter.gql.simulateContractCall(ctx, submitter.did.String(), vid, action, string(payload))
	if err != nil || !sim.Success || sim.RcUsed <= 0 {
		return attestRcCeiling
	}
	return min(max(uint64(sim.RcUsed)*2, attestRcFloor), attestRcCeiling)
}

// attestHeadersRC sizes an attestHeaders call by its dry run. When the root's
// history hash is not stored yet, attestHistoryRoot goes out in the same tick,
// so attestHeaders' own dry run would run before it, fail on the missing root
// and fall back to the ceiling: on testnet 11-05 every attestHeaders after a
// new proof declared 20,000, the limit I-20 was meant to size down (a bot with
// 13-20k RC is refused). Here it is dry-run together with attestHistoryRoot,
// on the state that call leaves. rootPayload is nil when the root is stored.
func attestHeadersRC(ctx context.Context, submitter *l2Submitter, vid string, rootPayload, payload []byte) uint64 {
	if rootPayload == nil {
		return attestRC(ctx, submitter, vid, "attestHeaders", payload)
	}
	sims, err := submitter.gql.simulateContractCalls(ctx, submitter.did.String(), vid, []l2Call{
		{Action: "attestHistoryRoot", Payload: rootPayload}, {Action: "attestHeaders", Payload: payload},
	})
	if err != nil || len(sims) != 2 || !sims[1].Success || sims[1].RcUsed <= 0 {
		return attestRcCeiling
	}
	return min(max(uint64(sims[1].RcUsed)*2, attestRcFloor), attestRcCeiling)
}

// takeRC takes rc from the tick's RC budget when the budget covers it (I-45).
// A nil budget (the bot's RC unknown) covers every call, as in linkDown.
func takeRC(budget *int64, rc uint64) bool {
	if budget == nil {
		return true
	}
	if *budget < int64(rc) {
		return false
	}
	*budget -= int64(rc)
	return true
}

// markAttestSent records an attestation attempt from root f (it is not sent
// again for attestResendAfter) and drops the marks of roots no longer cached.
func markAttestSent(cp *Checkpoint, f uint64) {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	if cp.AttestSentAt == nil {
		cp.AttestSentAt = map[uint64]int64{}
	}
	cp.AttestSentAt[f] = time.Now().Unix()
	for k := range cp.AttestSentAt {
		if _, ok := cp.AttestCache[k]; !ok {
			delete(cp.AttestSentAt, k)
		}
	}
}

// attestFromRoot submits attestHistoryRoot (if needed) and attestHeaders for
// the open needs cached at root f, as far as budget covers their rc_limits:
// the node admits each call against the bot's RC alone, so calls past it are
// accepted and then wait, holding every later nonce (I-45). The rest go on a
// later tick, as in linkDown (RP9-LINKDOWN-RESTART). It reports whether f
// holds these headers now: it sent some, or it tried within attestResendAfter
// (calls from then may still be pending; an attempt that sent nothing left
// them to the older roots in its own tick); false leaves them to an older root.
func attestFromRoot(ctx context.Context, gql *vscGraphQL, submitter *l2Submitter, cp *Checkpoint, cfg EVMBotConfig, vid string, f uint64, open []uint64, budget *int64) bool {
	cp.mu.Lock()
	e := cp.AttestCache[f]
	sentAt := cp.AttestSentAt[f]
	cp.mu.Unlock()
	if time.Since(time.Unix(sentAt, 0)) < attestResendAfter {
		return true // tried within attestResendAfter: what it sent may not have executed yet
	}
	var items []map[string]string
	for _, x := range open {
		if hb, ok := e.Headers[x]; ok {
			items = append(items, map[string]string{"rlp_hex": hb.RLP, "storage_proof": joinHexNodes(hb.StorageProof)})
		}
	}
	if len(items) == 0 {
		return false
	}
	fk := strconv.FormatUint(f, 10)
	st, err := gql.fetchContractStateHex(ctx, vid, []string{"hr-" + fk})
	if err != nil {
		return false
	}
	var rootPayload []byte // set: attestHistoryRoot goes out this tick, ahead of the headers
	var rootRC uint64
	if len(st["hr-"+fk]) != 32 {
		rootPayload, _ = json.Marshal(map[string]any{"block_number": f, "account_proof": joinHexNodes(e.AccountProof)})
		rootRC = attestRC(ctx, submitter, vid, "attestHistoryRoot", rootPayload)
	}
	wrap := func(hs []map[string]string) []byte {
		p, _ := json.Marshal(map[string]any{"root_block": f, "headers": hs})
		return p
	}
	n := packHeaders(items, attestPerCall, wrap)
	if n == 0 {
		markAttestSent(cp, f) // logged once per attestResendAfter, as before
		slog.Error("RP-9: one attested header is over the node's payload cap", "root", f, "bytes", len(wrap(items[:1])))
		return false
	}
	firstRC := attestHeadersRC(ctx, submitter, vid, rootPayload, wrap(items[:n]))
	if !takeRC(budget, rootRC+firstRC) {
		// Marked as an attempt: a root short of RC tries again after
		// attestResendAfter, as a refused call did before, not every tick (its
		// dry runs and this line, per cached root, for the hours RC refills).
		// It claims nothing, so an older root may still send them this tick.
		markAttestSent(cp, f)
		slog.Info("I-45: an attestation waits for the bot's RC; it goes when RC covers it", "root", f, "headers", len(items), "rc_needed", rootRC+firstRC, "rc_left", *budget)
		return false
	}
	markAttestSent(cp, f)
	if rootPayload != nil {
		if _, err := submitter.callContractL2(ctx, vid, "attestHistoryRoot", rootPayload, rootRC); err != nil {
			slog.Warn("RP-9: attestHistoryRoot", "root", f, "err", err)
			return false
		}
	}
	sent := 0
	for i := 0; i < len(items); {
		n := packHeaders(items[i:], attestPerCall, wrap)
		if n == 0 {
			slog.Error("RP-9: one attested header is over the node's payload cap", "root", f, "bytes", len(wrap(items[i:i+1])))
			return sent > 0
		}
		p := wrap(items[i : i+n])
		rc := firstRC
		if i > 0 {
			rc = attestHeadersRC(ctx, submitter, vid, rootPayload, p)
			if !takeRC(budget, rc) {
				slog.Info("I-45: the rest of this root's attestations wait for the bot's RC", "root", f, "attested", sent, "of", len(items))
				break
			}
		}
		if _, err := submitter.callContractL2(ctx, vid, "attestHeaders", p, rc); err != nil {
			slog.Warn("RP-9: attestHeaders", "root", f, "err", err)
			return sent > 0
		}
		sent += n
		i += n
	}
	slog.Info("RP-9: headers attested", "root", f, "count", sent)
	return sent > 0
}

// linkDownRC is the rc_limit of one submitHeaders call: the node requires that
// much available RC before it accepts the call (the call itself uses ~17.5k
// for a full run of linkPerCall headers).
const linkDownRC = 30_000

// linkDown stores blocks x .. tip-1 with submitHeaders, newest first (each call
// links to the parent hash the previous one stored).
//
// RP9-LINKDOWN-RESTART (testnet 10-31): it resumes below the headers a partial
// earlier run already stored (the verifier re-stores a stored header and charges
// for it again, so restarting at the tip re-paid the top runs forever), and it
// sends only the runs the bot's available RC covers this tick (all runs at once
// left the ones RC could not cover pending, holding every later bot nonce).
func linkDown(ctx context.Context, rpc *ethRPC, submitter *l2Submitter, vid string, x, tip uint64) {
	tip = linkedFloor(ctx, submitter.gql, vid, x, tip)
	if tip <= x {
		return // every needed header is stored already
	}
	budget := -1 // runs this tick; -1: RC unknown, no cap
	if rc, known, err := submitter.gql.fetchAccountRC(ctx, submitter.did.String()); err == nil && known {
		budget = int(rc / linkDownRC)
		if need := (int(tip-x) + linkPerCall - 1) / linkPerCall; need > budget {
			slog.Error("RP-9: linking these headers down needs more RC than the bot has; it goes on a run per tick as RC allows (fund the bot to finish sooner)",
				"block", x, "tip", tip, "runs", need, "rc_needed", need*linkDownRC, "rc_available", rc)
		}
		if budget == 0 {
			return
		}
	}
	slog.Warn("RP-9: no EIP-2935 attestation for a needed header; linking down from the proven tip", "block", x, "tip", tip, "headers", tip-x)
	// Oldest first: hs[i] is block x+i. Each call is the newest run not yet
	// stored that fits one payload, so its last header is the parent of the
	// header above it (already stored).
	hs := make([]map[string]string, tip-x)
	if err := forEachParallel(ctx, len(hs), proofFetchWorkers, func(i int) error {
		r, err := headerRLP(ctx, rpc, x+uint64(i))
		if err != nil {
			return fmt.Errorf("block %d: %w", x+uint64(i), err)
		}
		hs[i] = map[string]string{"rlp_hex": hex.EncodeToString(r)}
		return nil
	}); err != nil {
		slog.Warn("RP-9: header RLP for submitHeaders", "err", err)
		return
	}
	wrap := func(run []map[string]string) []byte {
		p, _ := json.Marshal(map[string]any{"headers": run})
		return p
	}
	for end := len(hs); end > 0; {
		n := packHeadersFromEnd(hs[:end], linkPerCall, wrap)
		if n == 0 {
			slog.Error("RP-9: one header is over the node's payload cap", "block", x+uint64(end)-1, "bytes", len(wrap(hs[end-1:end])))
			return
		}
		lo, top := x+uint64(end-n), x+uint64(end)-1
		if budget == 0 {
			slog.Info("RP-9: link-down paused for RC; it resumes from the stored headers next tick", "stored_down_to", top+1, "block", x)
			return
		}
		if _, err := submitter.callContractL2(ctx, vid, "submitHeaders", wrap(hs[end-n:end]), linkDownRC); err != nil {
			slog.Warn("RP-9: submitHeaders", "from", lo, "to", top, "err", err)
			return
		}
		if budget > 0 {
			budget--
		}
		end -= n
	}
}

// linkDownAffordable reports whether the bot's RC pays for linking x down from
// the stored run below tip in full (an unknown RC counts as affordable, as in
// linkDown).
func linkDownAffordable(ctx context.Context, submitter *l2Submitter, vid string, x, tip uint64) bool {
	top := linkedFloor(ctx, submitter.gql, vid, x, tip)
	if top <= x {
		return true
	}
	rc, known, err := submitter.gql.fetchAccountRC(ctx, submitter.did.String())
	if err != nil || !known {
		return true
	}
	runs := (int(top-x) + linkPerCall - 1) / linkPerCall
	return int64(runs)*int64(linkDownRC) <= rc
}

// linkedFloor is the lowest block of the stored run that reaches down from
// tip-1 (tip itself when tip-1 is not stored): a partial link-down left blocks
// [floor, tip) stored, so the next one only needs [x, floor). A failed read
// keeps tip (the old behaviour: link from the proven tip).
func linkedFloor(ctx context.Context, gql *vscGraphQL, vid string, x, tip uint64) uint64 {
	const batch = 64
	for tip > x {
		lo := x
		if tip-x > batch {
			lo = tip - batch
		}
		keys := make([]string, 0, tip-lo)
		for n := lo; n < tip; n++ {
			keys = append(keys, "b-"+strconv.FormatUint(n, 10))
		}
		st, err := gql.fetchContractStateHex(ctx, vid, keys)
		if err != nil {
			return tip
		}
		for n := tip; n > lo; n-- {
			if len(st["b-"+strconv.FormatUint(n-1, 10)]) < 137 {
				return n
			}
		}
		tip = lo
	}
	return tip
}

// packHeaders is how many items from the front fit one call: at most max, and
// wrap(items[:n]) within the node's contract-payload cap as the node counts it
// (nodePayloadSize; 0: not even one).
func packHeaders(items []map[string]string, max int, wrap func([]map[string]string) []byte) int {
	n := 0
	for n < len(items) && n < max && nodePayloadSize(wrap(items[:n+1])) <= params.MAX_CONTRACT_PAYLOAD_SIZE {
		n++
	}
	return n
}

// packHeadersFromEnd is packHeaders for a run taken from the end of items.
func packHeadersFromEnd(items []map[string]string, max int, wrap func([]map[string]string) []byte) int {
	n := 0
	for n < len(items) && n < max && nodePayloadSize(wrap(items[len(items)-n-1:])) <= params.MAX_CONTRACT_PAYLOAD_SIZE {
		n++
	}
	return n
}

// writeNeedsFile tells the operator (magi_operator, NEEDS_FILE) whether a proof
// is wanted: a needed header has no stored root above it, or withdrawals wait
// on a price older than pricingStaleAfter, or one is in flight while the tip
// header is old (the roll/expiry windows count proven L1 blocks).
//
// NEW-BOT-4: whether a proof is wanted (cp.WantProofSince, which /health's A10
// alarm reads) is tracked with or without NEEDS_FILE; the file is only written
// when it is set. It returned first, so with NEEDS_FILE unset a proof could be
// wanted for days with no alarm.
func writeNeedsFile(ctx context.Context, gql *vscGraphQL, cp *Checkpoint, cfg EVMBotConfig, tip uint64, wantRoot bool) {
	path := os.Getenv("NEEDS_FILE")
	cp.mu.Lock()
	var blocks []uint64
	for x := range cp.HeaderNeeds {
		blocks = append(blocks, x)
	}
	cp.mu.Unlock()
	sort.Slice(blocks, func(i, j int) bool { return blocks[i] < blocks[j] })
	reasons := []string{}
	for _, x := range blocks {
		if x >= tip {
			reasons = append(reasons, "header needed above the proven tip")
			break
		}
	}
	if wantRoot {
		reasons = append(reasons, "header needed below the tip with no attestation root (a new proof's root covers it)")
	}
	cp.mu.Lock()
	purgeAt := cp.PurgeWantTip
	cp.mu.Unlock()
	if purgeAt > tip {
		reasons = append(reasons, fmt.Sprintf("a purge waits for the stored L1 height to reach %d (I-38)", purgeAt))
	}
	cp.mu.Lock()
	attestAt := cp.DepositAttestWantTip
	cp.mu.Unlock()
	if attestAt > tip {
		reasons = append(reasons, fmt.Sprintf("a generation's MagiDeposit waits for the stored L1 height to reach %d to be attested (EVM-ATTEST-NEED-1)", attestAt))
	}
	if tip != 0 && vaultSpentAfter.Load() == tip {
		reasons = append(reasons, fmt.Sprintf("a vault sent a transaction after the stored L1 height %d: only a newer one shows whether the bridge authorized it", tip))
	}
	if st, err := gql.fetchContractState(ctx, cfg.ContractID, []string{"wqh", "wqt", "n", "np"}); err == nil {
		h, _ := strconv.ParseUint(st["wqh"], 10, 64)
		t, _ := strconv.ParseUint(st["wqt"], 10, 64)
		n, _ := strconv.ParseUint(st["n"], 10, 64)
		np, _ := strconv.ParseUint(st["np"], 10, 64)
		waiting := t > h || np > n
		if age := tipHeaderAge(ctx, gql, cfg, tip); age > pricingStaleAfter && waiting {
			reasons = append(reasons, fmt.Sprintf("withdrawals waiting (queued %d, in flight %d) on a %s-old tip header", t-h, np-n, age.Round(time.Minute)))
		} else if age == 0 && waiting && tip != 0 {
			// A new or restarted verifier has no header for the block it starts at.
			if have, err := headersStored(ctx, gql, cfg.ContractID, []uint64{tip}); err == nil && !have[tip] {
				reasons = append(reasons, fmt.Sprintf("withdrawals waiting (queued %d, in flight %d) and no header at the tip", t-h, np-n))
			}
		}
	}
	// EVM-HDRFEED-2: the rotation ops (migrateVault, redriveSweep, writeOffDust)
	// also need a fresh pricing header, but they are not in the withdrawal queue,
	// so the check above never covers them. noteSweepStaleHeader latched that one
	// was just refused on a stale header; request a proof so the rotation can
	// proceed (demand-driven, only while an op is actually blocked).
	if sweepStaleHeaderWants(time.Now()) {
		reasons = append(reasons, "a vault rotation op waits on a stale pricing header (EVM-HDRFEED-2)")
	}
	cp.mu.Lock()
	if len(reasons) == 0 {
		cp.WantProofSince, cp.WantBatchSince, cp.WantBatchTip = 0, 0, 0
	} else {
		now := time.Now().Unix()
		if cp.WantProofSince == 0 {
			cp.WantProofSince = now
		}
		// I-43 (testnet 11-05: 3 of 24 proofs proved at once): the operator batches
		// for its window from "since"; a need still open when a proof lands (its
		// block was above the proof's checkpoint) or one that arrived meanwhile
		// starts a new batch, rather than inheriting a clock that already ran out.
		if cp.WantBatchSince == 0 || tip > cp.WantBatchTip {
			cp.WantBatchSince, cp.WantBatchTip = now, tip
		}
	}
	since := cp.WantBatchSince
	cp.mu.Unlock()
	if path == "" {
		return
	}
	data, _ := json.Marshal(map[string]any{"want_proof": len(reasons) > 0, "since": since, "reasons": reasons,
		"blocks": blocks, "tip": tip, "updated": time.Now().Unix()})
	tmp := path + ".tmp"
	if os.WriteFile(tmp, data, 0o644) == nil {
		_ = os.Rename(tmp, path)
	}
}

// pricingStaleAfter: a little under the bridge's MaxPricingHeaderAge (1 h), so
// a proof lands before queued withdrawals stop being priced.
var pricingStaleAfter = 45 * time.Minute

// tipHeaderAge is how old the proven tip header is (its L1 timestamp).
func tipHeaderAge(ctx context.Context, gql *vscGraphQL, cfg EVMBotConfig, tip uint64) time.Duration {
	_, st, err := verifierStateBin(ctx, gql, cfg.ContractID, []string{"b-" + strconv.FormatUint(tip, 10)})
	b := []byte(st["b-"+strconv.FormatUint(tip, 10)])
	if err != nil || len(b) < 137 {
		return 0
	}
	ts := int64(new(big.Int).SetBytes(b[121:129]).Uint64())
	return time.Since(time.Unix(ts, 0))
}

// ---------------------------------------------------------------------------
// RP-11: drain the withdrawal queue
// ---------------------------------------------------------------------------

const maxInFlightWithdrawals = 8

// drainScanMax is the contract's MaxDrainScan: the most queued entries one
// drain issues or refunds. drainRefundRC is the RC a refund costs, with margin
// (1,235 measured on the real wasm).
const (
	drainScanMax  = 32
	drainRefundRC = 1_400
)

// lastDrainAt: drainWithdrawalQueue is sent at most once per drainEvery.
var (
	lastDrainAt time.Time
	drainEvery  = time.Minute
)

// drainSkipping: the last drain tick's dry run issued nothing (I-17); logged
// once per run of skipped drains.
var drainSkipping bool

// drainIsNoop dry-runs drainWithdrawalQueue and reports whether it would do
// nothing at all: ret "0", no logs or TSS ops, no deletion, and no key whose
// value would change. The node's state_diff lists every key the call touched,
// reads included (Previous is the call session's cache, null for a key it only
// read: a no-op drain on testnet listed chainid, v, va, vac-1, vn, wqh, wqt),
// so each listed key's Current is compared with the stored value. Any error,
// refusal or missing field is false: the drain is sent.
func drainIsNoop(ctx context.Context, g *vscGraphQL, caller, contract string, payload []byte) bool {
	data, err := g.query(ctx,
		`query($i: SimulateContractCallsInput!){ simulateContractCalls(input: $i){ success ret logs state_diff } }`,
		map[string]interface{}{"i": map[string]interface{}{
			"tx_id":          fmt.Sprintf("evm-bot-drain-%d", time.Now().UnixNano()),
			"required_auths": []string{caller},
			"calls":          []map[string]interface{}{{"contract_id": contract, "action": "drainWithdrawalQueue", "payload": string(payload), "rc_limit": simulateRcCap}},
		}})
	if err != nil {
		return false
	}
	var out struct {
		Sim []struct {
			Success bool    `json:"success"`
			Ret     *string `json:"ret"`
			Logs    map[string]struct {
				Logs   []json.RawMessage `json:"Logs"`
				TssOps []json.RawMessage `json:"TssOps"`
			} `json:"logs"`
			StateDiff map[string]struct {
				Deletions map[string]bool `json:"Deletions"`
				KeyDiff   map[string]struct {
					Current []byte `json:"Current"` // base64 in the answer
				} `json:"KeyDiff"`
			} `json:"state_diff"`
		} `json:"simulateContractCalls"`
	}
	if json.Unmarshal(data, &out) != nil || len(out.Sim) != 1 {
		return false
	}
	r := out.Sim[0]
	if !r.Success || r.Ret == nil || *r.Ret != "0" {
		return false
	}
	if _, ran := r.StateDiff[contract]; !ran {
		return false // no diff for the bridge: not a dry run this can read
	}
	for _, l := range r.Logs {
		if len(l.Logs) > 0 || len(l.TssOps) > 0 {
			return false
		}
	}
	for cid, d := range r.StateDiff {
		if len(d.Deletions) > 0 {
			return false
		}
		if len(d.KeyDiff) == 0 {
			continue
		}
		keys := make([]string, 0, len(d.KeyDiff))
		for k := range d.KeyDiff {
			keys = append(keys, k)
		}
		stored, err := g.fetchContractStateHex(ctx, cid, keys)
		if err != nil {
			return false
		}
		for k, v := range d.KeyDiff {
			if string(v.Current) != stored[k] {
				return false // a write
			}
		}
	}
	return true
}

// drainPricingMaxAge: the bridge prices an issue from the tip header only while
// it is under an hour old (MaxPricingHeaderAge); older, a drain does nothing.
var drainPricingMaxAge = 55 * time.Minute

// sentDrain is a drainWithdrawalQueue the bot sent and has no result for yet.
type sentDrain struct {
	tx               string
	queued, inFlight uint64 // read before the call
	at               time.Time
}

// sentDrains: callContractL2 only says the pool took a drain, so its result is
// logged when the chain has one. Logging success at the broadcast called 65
// drains in a row "drained" while the queue did not move (BB-1, 11-06).
var sentDrains []sentDrain

// reportDrains logs what each sent drain did, once the chain has answered.
func reportDrains(ctx context.Context, gql *vscGraphQL, contract string) {
	waiting := sentDrains[:0]
	for _, d := range sentDrains {
		if !reportDrain(ctx, gql, contract, d) {
			waiting = append(waiting, d)
		}
	}
	sentDrains = waiting
}

// reportDrain logs d's result. False: none yet, ask again next tick. A drain
// with no result after confirmVanishGrace is logged as that and dropped; the
// next drain tick decides afresh whether to send another.
func reportDrain(ctx context.Context, gql *vscGraphQL, contract string, d sentDrain) bool {
	status, err := gql.fetchTransactionStatus(ctx, d.tx)
	late := time.Since(d.at) > confirmVanishGrace
	switch {
	case err == nil && (status == "CONFIRMED" || status == "PROCESSED"):
		r, rerr := gql.fetchTransactionResult(ctx, d.tx, contract)
		if rerr != nil && !late {
			return false
		}
		refunded := 0
		for _, l := range r.Logs {
			if strings.HasPrefix(l, "unmapq|refund|") {
				refunded++
			}
		}
		attrs := []any{"tx", d.tx, "issued", r.Ret, "refunded", refunded, "queuedBefore", d.queued, "inFlightBefore", d.inFlight}
		switch {
		case r.Ret == "": // none recorded, or rerr: then r is zero
			slog.Warn("RP-11: drain landed; its result is unreadable", append(attrs, "err", rerr)...)
		case r.Ret == "0" && refunded == 0:
			slog.Info("RP-11: drain landed and moved no withdrawal", attrs...)
		default:
			slog.Info("RP-11: drain landed", attrs...)
		}
		return true
	case err == nil && status == "FAILED":
		msg, _ := gql.fetchTransactionError(ctx, d.tx)
		slog.Warn("RP-11: drain failed on chain", "tx", d.tx, "err", msg, "queuedBefore", d.queued, "inFlightBefore", d.inFlight)
		return true
	case late:
		slog.Warn("RP-11: drain has no result", "tx", d.tx, "status", status, "err", err, "sentAt", d.at)
		return true
	}
	return false
}

// drainIfQueued issues queued withdrawals into free slots
// (drainWithdrawalQueue; only that call issues queued ones, ~5k RC each).
func drainIfQueued(ctx context.Context, gql *vscGraphQL, submitter *l2Submitter, cfg EVMBotConfig) {
	reportDrains(ctx, gql, cfg.ContractID)
	if time.Since(lastDrainAt) < drainEvery {
		return
	}
	st, err := gql.fetchContractState(ctx, cfg.ContractID, []string{"wqh", "wqt", "n", "np", "wnh"})
	if err != nil {
		return
	}
	h, _ := strconv.ParseUint(st["wqh"], 10, 64)
	t, _ := strconv.ParseUint(st["wqt"], 10, 64)
	n, _ := strconv.ParseUint(st["n"], 10, 64)
	np, _ := strconv.ParseUint(st["np"], 10, 64)
	if t <= h || np-n >= maxInFlightWithdrawals {
		return
	}
	// I-17 (testnet 11-04 06:57-08:17): while a superseded generation's
	// withdrawals still hold the nonces (wnh set and one pending), the
	// bridge's drain issues nothing (issuableNow, queue.go), and the bot sent
	// one a minute anyway: ret "0", 551 RC, a Hive custom_json and another
	// chance at TX-GOSSIP-STALL each. With wnh set and none pending, the drain
	// is the call that hands the nonces to the active generation, so it goes.
	if _, err := strconv.ParseUint(st["wnh"], 10, 32); err == nil && np > n {
		return
	}
	max := maxInFlightWithdrawals - (np - n)
	if q := t - h; q < max {
		max = q
	}
	_, vst, err := verifierState(ctx, gql, cfg.ContractID, []string{"h"})
	if err != nil {
		return
	}
	tip, _ := strconv.ParseUint(vst["h"], 10, 64)
	if age := tipHeaderAge(ctx, gql, cfg, tip); age == 0 || age > drainPricingMaxAge {
		return // no fresh price: the operator is asked for a proof (NEEDS_FILE)
	}
	lastDrainAt = time.Now()
	p, _ := json.Marshal(map[string]any{"max": max})
	// I-17 (devnet E1 arm B, 11-05): from a rotation's cut-over until
	// confirmSweep moves the books, the active generation covers no queued
	// withdrawal (activeGenCovers, queue.go: queueWait) and every drain issued
	// nothing: 17 in 18 min, ~550 RC and a Hive custom_json each (testnet 11-04
	// 06:57-08:17: one every ~70 s). The wnh check above does not see this
	// hold. A drain whose dry run issues nothing, logs nothing and changes no
	// state is not sent; an issue, a refund, a recount step, or no usable dry
	// run goes as before. The next drain tick dry-runs again.
	if drainIsNoop(ctx, gql, submitter.did.String(), cfg.ContractID, p) {
		if !drainSkipping {
			slog.Info("I-17: drainWithdrawalQueue would issue nothing now (dry run); not sent until it would", "queued", t-h, "inFlight", np-n)
		}
		drainSkipping = true
		return
	}
	drainSkipping = false
	// QFREEZE-1: a drain also refunds the queued withdrawals the current price
	// cannot pay (at most the contract's MaxDrainScan per call), ~1,235 RC each
	// on the real wasm. Without room for them, a drain with one free slot (10k
	// RC) ran out, reverted, and refunded nothing.
	refunds := t - h
	if refunds > drainScanMax {
		refunds = drainScanMax
	}
	tx, err := submitter.callContractL2(ctx, cfg.ContractID, "drainWithdrawalQueue", p, 6_000*max+4_000+drainRefundRC*refunds)
	if err != nil {
		slog.Warn("RP-11: drainWithdrawalQueue", "err", err)
		return
	}
	sentDrains = append(sentDrains, sentDrain{tx: tx, queued: t - h, inFlight: np - n, at: time.Now()})
	slog.Info("RP-11: drainWithdrawalQueue sent", "tx", tx, "max", max, "queued", t-h, "inFlight", np-n)
}

// ---------------------------------------------------------------------------
// RP-1 / RP-5: startup
// ---------------------------------------------------------------------------

// startupRetryBase is the first wait before a startup read that failed is
// tried again; it doubles up to 30 s.
var startupRetryBase = time.Second

// retryStartup runs step until it succeeds, ctx ends or it fails for good
// (permanent). BOT-START-1: free RPCs refuse calls now and then (HTTP 429), and
// one refused read at startup used to stop the bot.
func retryStartup(ctx context.Context, what string, step func() (permanent bool, err error)) error {
	wait := startupRetryBase
	for {
		permanent, err := step()
		if err == nil || permanent {
			return err
		}
		slog.Warn("startup: "+what+" failed, trying again", "err", err, "in", wait)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
		if wait *= 2; wait > 30*time.Second {
			wait = 30 * time.Second
		}
	}
}

// checkChainID refuses an L1 RPC on another chain than the bridge's. A read
// that fails is tried again; a wrong chain stops the bot.
func checkChainID(ctx context.Context, rpc *ethRPC, gql *vscGraphQL, contractID string) error {
	return retryStartup(ctx, "the chain id check", func() (bool, error) {
		st, err := gql.fetchContractState(ctx, contractID, []string{"chainid"})
		if err != nil {
			return false, fmt.Errorf("read the bridge's chain id: %w", err)
		}
		want, _ := strconv.ParseUint(st["chainid"], 10, 64)
		if want == 0 {
			want = 1 // the bridge's chainId() when none is set
		}
		raw, err := rpc.call("eth_chainId", "")
		if err != nil {
			return false, fmt.Errorf("eth_chainId: %w", err)
		}
		var s string
		_ = json.Unmarshal(raw, &s)
		if got := hexToUint64(s); got != want {
			return true, fmt.Errorf("RP-5: the L1 RPC serves chain %d, the bridge is chain %d", got, want)
		}
		return false, nil
	})
}

// startBlock sets a fresh checkpoint's scan start: START_BLOCK, else the
// verifier's tip (deposits below it need START_BLOCK). It refuses to scan from
// block 1, which took ~36 days to catch up on mainnet.
func startBlock(ctx context.Context, gql *vscGraphQL, cp *Checkpoint, cfg EVMBotConfig) error {
	if cp.LastScannedBlock > 0 {
		return nil
	}
	if v := os.Getenv("START_BLOCK"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil || n == 0 {
			return fmt.Errorf("START_BLOCK %q is not a block number", v)
		}
		cp.LastScannedBlock = n - 1
		slog.Info("RP-1: new checkpoint starts at START_BLOCK", "block", n)
		return nil
	}
	// On mainnet a lost checkpoint must not silently skip the deposits made
	// before the tip: the operator sets START_BLOCK.
	if cfg.NetID == "vsc-mainnet" {
		return fmt.Errorf("RP-1: no checkpoint: set START_BLOCK to the first L1 block to scan (on mainnet the bot does not guess)")
	}
	var st map[string]string
	if err := retryStartup(ctx, "reading the verifier tip", func() (bool, error) {
		var err error
		if _, st, err = verifierState(ctx, gql, cfg.ContractID, []string{"h"}); err != nil {
			return false, fmt.Errorf("RP-1: no checkpoint and no START_BLOCK, and the verifier tip is unreadable: %w", err)
		}
		return false, nil
	}); err != nil {
		return err
	}
	h, _ := strconv.ParseUint(st["h"], 10, 64)
	if h == 0 {
		return fmt.Errorf("RP-1: no checkpoint, no START_BLOCK and no verifier tip; set START_BLOCK")
	}
	cp.LastScannedBlock = h
	slog.Warn("RP-1: new checkpoint starts at the verifier tip; set START_BLOCK to map deposits made before it", "block", h+1)
	return nil
}

// confirmLagAlarm: a withdrawal mined and final this long without a confirm is
// an alarm (RP-6: it holds the queue head; confirmSpend is permissionless, so
// anyone can settle it).
var confirmLagAlarm = func() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("CONFIRM_LAG_ALARM")); err == nil && d > 0 {
		return d
	}
	return 6 * time.Hour
}()
