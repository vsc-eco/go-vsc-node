//go:build evm_devnet

// EXPLICIT-1 (account-mapping, owner 12-02): the EVM bridge credits a deposit
// only where the depositor's own signed instructions name the account; a plain
// ETH send or a plain ERC-20 transfer to the vault is owed home and sent back on
// Ethereum, never credited (THORChain refunds an inbound with no memo). So a test
// that needs a funded user funds it the way Altera does:
//   - ETH: a transfer to the vault whose calldata is deposit_to=<did> (SendETHTo);
//   - a token: approve + MagiDeposit.depositToken(token, amount, <did>), the
//     MagiDeposit deployed through the CREATE2 proxy (DeployMagiDeposit).
// A test of the plain path itself (a CEX withdrawal) keeps SendETH / transfer.

package devnet

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	ethCrypto "github.com/ethereum/go-ethereum/crypto"
)

// SendETHTo is SendETH with the explicit instruction deposit_to=<recipient> in
// the calldata, so the bridge credits recipient. Same returns as SendETH.
func (a *Anvil) SendETHTo(ctx context.Context, key *ecdsa.PrivateKey, to ethcommon.Address, valueWei *big.Int, recipient string) (ethcommon.Hash, uint64, error) {
	from := cryptoPubkeyAddr(key)
	nonce, err := a.cli.PendingNonceAt(ctx, from)
	if err != nil {
		return ethcommon.Hash{}, 0, fmt.Errorf("nonce: %w", err)
	}
	tx := ethtypes.NewTx(&ethtypes.DynamicFeeTx{
		ChainID:   a.ChainID,
		Nonce:     nonce,
		GasTipCap: big.NewInt(1_000_000_000),
		GasFeeCap: big.NewInt(20_000_000_000),
		Gas:       80_000, // calldata costs gas above the bare 21,000
		To:        &to,
		Value:     valueWei,
		Data:      []byte("deposit_to=" + recipient),
	})
	signed, err := ethtypes.SignTx(tx, ethtypes.LatestSignerForChainID(a.ChainID), key)
	if err != nil {
		return ethcommon.Hash{}, 0, fmt.Errorf("sign: %w", err)
	}
	if err := a.cli.SendTransaction(ctx, signed); err != nil {
		return ethcommon.Hash{}, 0, fmt.Errorf("send: %w", err)
	}
	rcpt, err := a.waitReceipt(ctx, signed.Hash(), 30*time.Second)
	if err != nil {
		return ethcommon.Hash{}, 0, err
	}
	if rcpt.Status != 1 {
		return ethcommon.Hash{}, 0, fmt.Errorf("deposit_to transfer reverted")
	}
	return signed.Hash(), rcpt.BlockNumber.Uint64(), nil
}

// DeployMagiDeposit deploys the MagiDeposit for vault through the CREATE2 proxy
// (payer pays the gas) and returns its address, the one the bot derives and
// attests. A second call for the same vault is a no-op returning the address.
func DeployMagiDeposit(t *testing.T, ctx context.Context, a *Anvil, payer *ecdsa.PrivateKey, vault ethcommon.Address) ethcommon.Address {
	t.Helper()
	return deployDepositContract(t, ctx, a, payer, vault, "EVM_MAGI_DEPOSIT_HEX")
}

// DeployMagiDepositV2 is DeployMagiDeposit for MagiDepositV2 (AFFILIATE-HBD-1:
// a 256-byte recipient), whose creation code is EVM_MAGI_DEPOSIT_V2_HEX.
func DeployMagiDepositV2(t *testing.T, ctx context.Context, a *Anvil, payer *ecdsa.PrivateKey, vault ethcommon.Address) ethcommon.Address {
	t.Helper()
	return deployDepositContract(t, ctx, a, payer, vault, "EVM_MAGI_DEPOSIT_V2_HEX")
}

func deployDepositContract(t *testing.T, ctx context.Context, a *Anvil, payer *ecdsa.PrivateKey, vault ethcommon.Address, codeEnv string) ethcommon.Address {
	t.Helper()
	creationHex, err := os.ReadFile(evmArtifact(t, codeEnv))
	if err != nil {
		t.Fatal(err)
	}
	initCode := append(ethcommon.FromHex(strings.TrimSpace(string(creationHex))), ethcommon.LeftPadBytes(vault.Bytes(), 32)...)
	dc := ethCrypto.CreateAddress2(create2Deployer, [32]byte{}, ethCrypto.Keccak256(initCode))
	if code, err := a.cli.CodeAt(ctx, dc, nil); err == nil && len(code) > 0 {
		return dc
	}
	if rc, err := a.SendTx(ctx, payer, &create2Deployer, append(make([]byte, 32), initCode...), 1_000_000); err != nil || rc.Status != 1 {
		t.Fatalf("deploy MagiDeposit through the CREATE2 proxy: %v %+v", err, rc)
	}
	if code, err := a.cli.CodeAt(ctx, dc, nil); err != nil || len(code) == 0 {
		t.Fatalf("no MagiDeposit code at %s: %v", dc.Hex(), err)
	}
	return dc
}

// DepositTokenTo approves the MagiDeposit dc for amount of token and calls
// depositToken(token, amount, recipient); returns the depositToken receipt.
func DepositTokenTo(t *testing.T, ctx context.Context, a *Anvil, key *ecdsa.PrivateKey, token, dc ethcommon.Address, amount *big.Int, recipient string) *ethtypes.Receipt {
	t.Helper()
	if rc, err := a.SendTx(ctx, key, &token, usdcCall("approve(address,uint256)", dc, amount), 100_000); err != nil || rc.Status != 1 {
		t.Fatalf("approve %s for the MagiDeposit: %v", token.Hex(), err)
	}
	rc, err := a.SendTx(ctx, key, &dc, depositCalldata("depositToken(address,uint256,string)", [][]byte{token.Bytes(), amount.Bytes()}, recipient), 300_000)
	if err != nil || rc.Status != 1 {
		t.Fatalf("MagiDeposit.depositToken: %v %+v", err, rc)
	}
	return rc
}
