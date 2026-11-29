package tss

import (
	"encoding/hex"
	"encoding/json"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
)

// rollAt is the bridge's d-{nonce} record after rollWithdrawal: the unsigned tx
// is a 0-value transfer (optionally with value / calldata, for the negatives)
// from vault to `to` at nonce n.
func rollAt(chain, n uint64, vault string, to common.Address, value int64, data []byte) ([]byte, []byte) {
	b, _ := rlp.EncodeToBytes(evmUnsignedTx{ChainID: new(big.Int).SetUint64(chain), Nonce: n, GasTipCap: big.NewInt(4e9),
		GasFeeCap: big.NewInt(9e9), Gas: 21000, To: &to, Value: big.NewInt(value), Data: data})
	unsigned := append([]byte{0x02}, b...)
	raw, _ := json.Marshal(map[string]any{"nonce": n, "unsigned_tx_hex": hex.EncodeToString(unsigned), "vault_at_queue": vault, "rolled": true})
	return raw, crypto.Keccak256(unsigned)
}

// Row 46d (NEW-TSS-5): under the EVM keysign halt a superseded generation's
// pre-cut-over withdrawal is held; only its roll (0-value self-transfer at the
// same nonce, which pays nothing and refunds the withdrawer when it mines) is
// still signed, so the nonce clears and the sweep behind it can mine.
func TestEvmHaltHoldsOldGenWithdrawalButSignsItsRoll(t *testing.T) {
	gen0 := "0x7e5f4552091a69125d5dfcb7b8c2659029395bdf"
	self := common.HexToAddress(gen0)
	other := common.HexToAddress("0x00000000000000000000000000000000000000e2")
	cases := []struct {
		name  string
		to    common.Address
		value int64
		data  []byte
		want  scopeVerdict
	}{
		{"the roll: 0-value self-transfer, no calldata", self, 0, nil, scopeOwnRoll},
		{"0-value to someone else (not a roll)", other, 0, nil, scopeOwnWithdrawal},
		{"self-transfer with calldata (not a roll)", self, 0, []byte{0xa9, 0x05, 0x9c, 0xbb}, scopeOwnWithdrawal},
		{"self-transfer with value (not a roll)", self, 5, nil, scopeOwnWithdrawal},
	}
	for _, c := range cases {
		w := rotatedWorld()
		w.state["wnc-0"] = []byte("5")
		rec, sh := rollAt(1, 4, gen0, c.to, c.value, c.data)
		w.state["d-4"] = rec
		got := w.deps().evaluate(key(0), sh)
		if got != c.want {
			t.Fatalf("%s: verdict %v want %v", c.name, got, c.want)
		}
		held := evmSignGateDecision(got, true)
		if held != (c.want != scopeOwnRoll) {
			t.Fatalf("%s: under the halt held=%v", c.name, held)
		}
		if evmSignGateDecision(got, false) {
			t.Fatalf("%s: refused without a halt", c.name)
		}
	}
	// The ordinary withdrawal record (1 ETH out) is held under the halt.
	w := rotatedWorld()
	w.state["wnc-0"] = []byte("5")
	rec, sh := spendAt(1, 4, gen0)
	w.state["d-4"] = rec
	if v := w.deps().evaluate(key(0), sh); v != scopeOwnWithdrawal || !evmSignGateDecision(v, true) {
		t.Fatalf("1 ETH pre-cut-over withdrawal under the halt: verdict %v, held %v", v, evmSignGateDecision(v, true))
	}
}
