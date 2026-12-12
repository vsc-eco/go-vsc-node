//go:build evm_realwasm

package main

import (
	"context"
	"encoding/json"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	ethCrypto "github.com/ethereum/go-ethereum/crypto"
)

// SUBST-PROVE-1 + C6 + master 54 end to end on the bridge wasm (row 4; the devnet's R4 arm
// cannot show it: anvil impersonation gives the copy no vault signature).
// Nonce 0's 1 ETH withdrawal was signed at 21,000 gas and a 40 gwei cap. The
// vault key holder's copy (same nonce, recipient, value; a 1,000 gwei tip)
// mines instead, or a copy to another address. The bot's scan notes it, the bot proves it with its own
// payload builder, and the bridge sets the theft halt; the bot's own copy, had
// it mined, settles the withdrawal (control).
func TestRealWasm_SUBSTPROVE1_ASubstitutedCopyHaltsTheBridge(t *testing.T) {
	to := common.HexToAddress("0x00000000000000000000000000000000000000e2")
	for _, arm := range []struct {
		name          string
		tip, cap      int64
		to            common.Address
		wantHalt      bool
		wantConfirmed bool
	}{
		{"the key holder's copy (C6: a 1,000 gwei tip)", 1000e9, 1100e9, to, true, false},
		{"the key holder's copy to another address (master 54)", 2e9, 40e9, common.HexToAddress("0x00000000000000000000000000000000000000e3"), true, false},
		{"the bridge's own version (control)", 2e9, 40e9, to, false, true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			ct := rwContract(t)
			vaultKey, _ := ethCrypto.GenerateKey()
			vault := ethCrypto.PubkeyToAddress(vaultKey.PublicKey)
			c := &fakeChain{}
			armTo := arm.to
			mined := c.addTx(t, vaultKey, &types.DynamicFeeTx{Nonce: 0, GasTipCap: big.NewInt(arm.tip), GasFeeCap: big.NewInt(arm.cap), Gas: 21_000, To: &armTo, Value: big.NewInt(1e18)})
			rwHeader(ct, c)
			prepaid := new(big.Int).Mul(big.NewInt(21_000), big.NewInt(40e9))
			raw, _ := json.Marshal(map[string]any{
				"nonce": 0, "amount": big.NewInt(1e18), "from": "hive:alice", "to": to.Hex(), "asset": "eth",
				"unsigned_tx_hex": "02ee", "block_height": 100, "vault_at_queue": vault.Hex(),
				"gas_cost": prepaid, "gas_limit": 21_000, "smg": 21_000, "smc": 40e9,
			})
			ct.StateSet(rwBridge, "d-0", string(raw))
			ct.StateSet(rwBridge, "np", "1")
			ps := parsePendingSpend(0, string(raw))
			if ps == nil {
				t.Fatal("bot refused the stored PendingSpend")
			}

			// The bot's scan notes the vault's transaction at nonce 0.
			res, err := scanBlock(c.rpc(t), 101, []string{vault.Hex()}, map[string]string{})
			if err != nil {
				t.Fatal(err)
			}
			cp := &Checkpoint{SentWithdrawals: map[string]SentTx{}}
			cp.mu.Lock()
			cp.noteVaultTxsLocked(res.VaultTxs)
			cp.mu.Unlock()
			h, ok := cp.minedVaultTxAt(spendVault(ps, ""), 0)
			if !ok || !strings.EqualFold(h, mined.Hash().Hex()) {
				t.Fatalf("scan record %q %v, want the mined %s", h, ok, mined.Hash().Hex())
			}

			payload, err := buildConfirmSpendPayload(context.Background(), c.rpc(t), h, 101, 0, ps)
			if err != nil {
				t.Fatal(err)
			}
			r := rwCall(ct, rwRelayer, "confirmSpend", payload)
			if !r.Success {
				t.Fatalf("confirmSpend: %s: %s", r.Err, r.ErrMsg)
			}
			th, n := ct.StateGet(rwBridge, "th"), ct.StateGet(rwBridge, "n")
			t.Logf("confirmSpend RC %d: th=%q n=%q", r.RcUsed, th, n)
			if (th == "1") != arm.wantHalt || (n == "1") != arm.wantConfirmed {
				t.Fatalf("th=%q n=%q, want halt %v, settled %v", th, n, arm.wantHalt, arm.wantConfirmed)
			}
		})
	}
}
