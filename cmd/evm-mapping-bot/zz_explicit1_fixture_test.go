//go:build evm_realwasm

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"strings"
	"testing"

	"vsc-node/lib/test_utils"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	ethCrypto "github.com/ethereum/go-ethereum/crypto"
)

// EXPLICIT-1 (account-mapping, owner 12-02): a deposit is credited only where its
// depositor's own instructions name an account. A token deposit names one only
// through MagiDeposit.depositToken(token, amount, recipient), so a test user is
// funded with USDC exactly the way Altera funds a user: one depositToken whose
// recipient is the user's own did:pkh. The MagiDeposit must be attested first
// (I-28).
//
// rwFundUSDCExplicit maps that deposit at L1 block `block` and returns the
// user's identity. The receipt holds the paying Transfer (log 0, user -> vault)
// and the Deposit log (log 1, from the vault's MagiDeposit).
func rwFundUSDCExplicit(t *testing.T, ct *test_utils.ContractTest, vault common.Address, amount *big.Int, block uint64) string {
	t.Helper()
	dc := common.HexToAddress(depositContractAddress(vault.Hex()))
	userKey, _ := ethCrypto.GenerateKey()
	user := ethCrypto.PubkeyToAddress(userKey.PublicKey)
	did := rwDID(user)
	usdc := common.HexToAddress(rwUSDC)
	transferSig := ethCrypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))
	depositSig := ethCrypto.Keccak256Hash([]byte("Deposit(address,address,uint256,string)"))
	data, err := abiStringArgs(amount, did)
	if err != nil {
		t.Fatal(err)
	}
	chain := &fakeChain{}
	chain.addTx(t, userKey, &types.DynamicFeeTx{GasTipCap: big.NewInt(1e9), GasFeeCap: big.NewInt(30e9), Gas: 200_000, To: &dc},
		&types.Log{Address: usdc, Topics: []common.Hash{transferSig, common.BytesToHash(user.Bytes()), common.BytesToHash(vault.Bytes())}, Data: common.LeftPadBytes(amount.Bytes(), 32)},
		&types.Log{Address: dc, Topics: []common.Hash{depositSig, common.BytesToHash(user.Bytes()), common.BytesToHash(usdc.Bytes())}, Data: data},
	)
	rwHeaderAt(ct, block, chain, rwBlockTime)
	bp, err := fetchBlockProofs(context.Background(), chain.rpc(t), block, false)
	if err != nil {
		t.Fatal(err)
	}
	_, nodes, err := bp.receiptProof(0)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := json.Marshal(map[string]any{"tx_data": map[string]any{"block_height": block, "tx_index": 0, "log_index": 1,
		"deposit_type": "contract", "receipt_proof": base64.StdEncoding.EncodeToString(joinNodes(nodes))}})
	if r := rwCall(ct, rwRelayer, "map", p); !r.Success {
		t.Fatalf("explicit USDC deposit (MagiDeposit.depositToken to %s): %s: %s", did, r.Err, r.ErrMsg)
	}
	// Credited less the proving fee, if one is set (DEPOSIT-PROOFFEE-1).
	want := new(big.Int).Set(amount)
	if pf, ok := new(big.Int).SetString(ct.StateGet(rwBridge, "pf-usdc"), 10); ok {
		want.Sub(want, pf)
	}
	if got := ct.StateGet(rwBridge, "a-"+did+"-usdc"); got != want.String() {
		t.Fatalf("explicit USDC deposit: %s holds %q, want %s", did, got, want)
	}
	return did
}

// EXPLICIT-1 on the real wasm: a plain ETH transfer (a CEX withdrawal looks like
// this) is mapped and owed home to its sender, never credited, and listed as a
// refund (maprefund, r=noinstr), not as a credit.
func TestRealWasm_EXPLICIT1_PlainETHIsOwedHome(t *testing.T) {
	ct := rwContract(t)
	_, vault := rwVaultKey(t, ct)
	userKey, _ := ethCrypto.GenerateKey()
	c := &fakeChain{}
	tx := c.addTx(t, userKey, &types.DynamicFeeTx{
		GasTipCap: big.NewInt(1e9), GasFeeCap: big.NewInt(30e9), Gas: 21000, To: &vault, Value: big.NewInt(1e18),
	})
	rwHeader(ct, c)
	ct.StateSet(rwBridge, "rl-"+rwRelayer, "1")
	dep := detectedDeposit{BlockHeight: 101, TxIndex: 0, LogIndex: -1, TxHash: tx.Hash().Hex(), DepositType: "eth"}
	r := rwCall(ct, rwRelayer, "map", buildMapPayloadFromRPC(context.Background(), c.rpc(t), dep, dep.BlockHeight))
	if !r.Success {
		t.Fatalf("map: %s: %s", r.Err, r.ErrMsg)
	}
	did := rwDID(ethCrypto.PubkeyToAddress(userKey.PublicKey))
	if got := ct.StateGet(rwBridge, "a-"+did+"-eth"); got != "" {
		t.Fatalf("sender's Magi balance %q, want nothing", got)
	}
	if got := ct.StateGet(rwBridge, "oh-eth-"+did); got != "1000000000000000000" {
		t.Fatalf("owed home %q, want 1 ETH", got)
	}
	refund := false
	for _, l := range r.Logs[rwBridge].Logs {
		if len(l) > 10 && l[:10] == "maprefund|" && len(l) > 9 && l[len(l)-9:] == "r=noinstr" {
			refund = true
		}
		if len(l) > 4 && l[:4] == "map|" {
			t.Fatalf("a credit line for a deposit credited to nobody: %q", l)
		}
	}
	if !refund {
		t.Fatalf("no maprefund|...|r=noinstr line in %v", r.Logs[rwBridge].Logs)
	}
	t.Logf("plain ETH map on the real wasm: %d RC", r.RcUsed)
}

// EXPLICIT-1: the bot's keeper can send a plain deposit's owed refund home:
// sendHome owed=1 by the registered relayer, the payload a raw query string as
// send_home.go sends it.
func TestRealWasm_EXPLICIT1_OwedPlainDepositGoesHome(t *testing.T) {
	ct := rwContract(t)
	_, vault := rwVaultKey(t, ct)
	userKey, _ := ethCrypto.GenerateKey()
	c := &fakeChain{}
	tx := c.addTx(t, userKey, &types.DynamicFeeTx{
		GasTipCap: big.NewInt(1e9), GasFeeCap: big.NewInt(30e9), Gas: 21000, To: &vault, Value: big.NewInt(1e18),
	})
	rwHeader(ct, c)
	ct.StateSet(rwBridge, "rl-"+rwRelayer, "1")
	dep := detectedDeposit{BlockHeight: 101, TxIndex: 0, LogIndex: -1, TxHash: tx.Hash().Hex(), DepositType: "eth"}
	if r := rwCall(ct, rwRelayer, "map", buildMapPayloadFromRPC(context.Background(), c.rpc(t), dep, dep.BlockHeight)); !r.Success {
		t.Fatalf("map: %s: %s", r.Err, r.ErrMsg)
	}
	addr := ethCrypto.PubkeyToAddress(userKey.PublicKey)
	did := rwDID(addr)
	t.Logf("ohl after the map: %q", ct.StateGet(rwBridge, "ohl"))
	payload := "address=" + strings.ToLower(addr.Hex()) + "&asset=eth&owed=1"
	// A send is issued only against a fresh pricing header (as rwUnmapUSDC).
	rwHeaderAt(ct, 102, &fakeChain{}, rwBlockTime)
	r0 := rwCall(ct, rwRelayer, "sendHome", []byte(payload))
	t.Logf("fresh header, NO gas reserve: success=%v ret=%q %s %s", r0.Success, r0.Ret, r0.Err, r0.ErrMsg)
	if r0.Success {
		t.Fatalf("NOTE: issued with no reserve (payout reserve gap 0?): %q", r0.Ret)
	}
	// The gas reserve fronts a payout-style send's signed maximum (PAYOUT-1); a
	// live bridge keeps one (to_reserve top-ups). Funded as the other fixtures do.
	ct.StateSet(rwBridge, "gr", "100000000000000000")
	ct.StateSet(rwBridge, "s-eth", "1100000000000000000|1000000000000000000|0|0")
	r := rwCallLimit(ct, rwRelayer, "sendHome", []byte(payload), 60_000)
	t.Logf("sendHome owed=1 by the relayer: success=%v ret=%q err=%s %s; owed now %q, np %q, RC %d", r.Success, r.Ret, r.Err, r.ErrMsg, ct.StateGet(rwBridge, "oh-eth-"+did), ct.StateGet(rwBridge, "np"), r.RcUsed)
	if !r.Success {
		t.Fatalf("the keeper's sendHome owed=1 was refused: %s: %s", r.Err, r.ErrMsg)
	}
}
