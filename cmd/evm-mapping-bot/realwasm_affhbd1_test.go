//go:build evm_realwasm

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	ethCrypto "github.com/ethereum/go-ethereum/crypto"
	gethrlp "github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/holiman/uint256"
)

// AFFILIATE-HBD-1 on the real bridge wasm: the bot's MagiDepositV2 address and
// its attestation payload ({"version":2}) are the bridge's; once attested,
// depositAddressV2 names it (depositAddress still names v1), and a token
// deposit through it whose instruction is longer than v1's 128 bytes (a
// did:pkh recipient plus the interface fee) is mapped. Needs a bridge wasm with
// MagiDepositV2 (EVM_MAPPING_WASM); the live one refuses version 2.
func TestRealWasm_AFFHBD1_MagiDepositV2(t *testing.T) {
	c, _ := rwUSDCBridge(t) // v1 attested for gen 0
	if r := rwCall(c.ct, "hive:anyone", "depositAddressV2", []byte(`{}`)); !r.Success || r.Ret != "" {
		t.Fatalf("depositAddressV2 before its attestation: %v %q %s, want \"\"", r.Success, r.Ret, r.ErrMsg)
	}
	dc := common.HexToAddress(depositContractAddressV2(c.vault.Hex()))

	// attest v2 as attestDepositContracts does: a proof of v2's account, version 2
	tr := trie.NewEmpty(triedb.NewDatabase(rawdb.NewMemoryDatabase(), nil))
	put := func(a common.Address, codeHash []byte) {
		enc, _ := gethrlp.EncodeToBytes(&types.StateAccount{Nonce: 1, Balance: uint256.NewInt(0), Root: types.EmptyRootHash, CodeHash: codeHash})
		tr.MustUpdate(ethCrypto.Keccak256(a.Bytes()), enc)
	}
	for i := 1; i <= 40; i++ {
		put(common.BigToAddress(big.NewInt(int64(i*7919))), types.EmptyCodeHash.Bytes())
	}
	put(dc, ethCrypto.Keccak256([]byte("MagiDepositV2 runtime")))
	var proof proofList
	if err := tr.Prove(ethCrypto.Keccak256(dc.Bytes()), &proof); err != nil {
		t.Fatal(err)
	}
	prevH := c.ct.StateGet(rwVerifier, "h")
	rwHeaderState(c.ct, 98, tr.Hash(), &fakeChain{}, 1_700_000_000)
	acct := base64.StdEncoding.EncodeToString(bytes.Join(proof, nil))
	// the v1 slot cannot be taken with v2's proof
	p1, _ := json.Marshal(map[string]any{"gen": 0, "block_height": 98, "account_proof": acct})
	if r := rwCallLimit(c.ct, "hive:anyone", "attestDepositContract", p1, 1_000_000); r.Success && !strings.Contains(r.Ret, "already") {
		t.Fatalf("v2's proof attested as v1: %q", r.Ret)
	}
	p2, _ := json.Marshal(map[string]any{"gen": 0, "block_height": 98, "account_proof": acct, "version": 2})
	r := rwCallLimit(c.ct, "hive:anyone", "attestDepositContract", p2, 1_000_000)
	if !r.Success {
		t.Fatalf("attestDepositContract version 2: %s %s", r.Err, r.ErrMsg)
	}
	t.Logf("attestDepositContract v2: %q, %d RC", r.Ret, r.RcUsed)
	c.ct.StateSet(rwVerifier, "h", prevH)
	if got := c.ct.StateGet(rwBridge, depositV2AttestedKey(0)); got == "" {
		t.Fatalf("the bridge did not record %s", depositV2AttestedKey(0))
	}
	r = rwCall(c.ct, "hive:anyone", "depositAddressV2", []byte(`{}`))
	if !r.Success || !strings.EqualFold(r.Ret, dc.Hex()) {
		t.Fatalf("depositAddressV2 = %v %q, want the bot's %s", r.Success, r.Ret, dc.Hex())
	}
	if r := rwCall(c.ct, "hive:anyone", "depositAddress", []byte(`{}`)); !strings.EqualFold(r.Ret, depositContractAddress(c.vault.Hex())) {
		t.Fatalf("depositAddress moved off v1: %q", r.Ret)
	}

	// a 150+-byte recipient through v2 is mapped (credit, no swap: no pool here)
	userKey, _ := ethCrypto.GenerateKey()
	user := ethCrypto.PubkeyToAddress(userKey.PublicKey)
	recipient := rwDID(user)
	long := recipient + "&b=hive:altera.app&r=25&x=" + strings.Repeat("y", 140-len(recipient))
	if len(long) <= 128 || len(long) > 256 {
		t.Fatalf("instruction %d bytes", len(long))
	}
	usdc := common.HexToAddress(rwUSDC)
	transferSig := ethCrypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))
	depositSig := ethCrypto.Keccak256Hash([]byte("Deposit(address,address,uint256,string)"))
	data, _ := abiStringArgs(big.NewInt(9_000_000), long)
	chain := &fakeChain{}
	chain.addTx(t, userKey, &types.DynamicFeeTx{GasTipCap: big.NewInt(1e9), GasFeeCap: big.NewInt(30e9), Gas: 200_000, To: &dc},
		&types.Log{Address: usdc, Topics: []common.Hash{transferSig, common.BytesToHash(user.Bytes()), common.BytesToHash(c.vault.Bytes())}, Data: common.LeftPadBytes(big.NewInt(9_000_000).Bytes(), 32)},
		&types.Log{Address: dc, Topics: []common.Hash{depositSig, common.BytesToHash(user.Bytes()), common.BytesToHash(usdc.Bytes())}, Data: data},
	)
	rwHeaderAt(c.ct, 106, chain, rwBlockTime)
	bp, err := fetchBlockProofs(context.Background(), chain.rpc(t), 106, false)
	if err != nil {
		t.Fatal(err)
	}
	_, nodes, err := bp.receiptProof(0)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := json.Marshal(map[string]any{"tx_data": map[string]any{"block_height": 106, "tx_index": 0, "log_index": 1,
		"deposit_type": "contract", "receipt_proof": base64.StdEncoding.EncodeToString(joinNodes(nodes))}})
	r = rwCall(c.ct, rwRelayer, "map", p)
	t.Logf("map v2 deposit (%d-byte instruction): success=%v %d RC %s %s", len(long), r.Success, r.RcUsed, r.Err, r.ErrMsg)
	if !r.Success {
		t.Fatalf("v2 deposit with a %d-byte instruction not mapped", len(long))
	}
}
