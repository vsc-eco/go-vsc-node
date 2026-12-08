//go:build evm_devnet

package devnet

// EXPLICIT-1 PATHS (account-mapping fix/evm-explicit-instructions-1202, owner
// 12-02: "use old ones and make up new ones"). Every way an Ethereum deposit can
// carry instructions, on the real router and pools (DEX3: ETH/HBD, HBD/USDC),
// with the gas reserve funded as on mainnet. Each deposit is credited to the
// account its depositor named, swapped inside the map (never deposit-then-swap),
// or sent home on Ethereum by the bot's keeper; none ever lands on its sender's
// own Magi account (owner 12-02), and a swap that does not run never lands on a
// Magi balance either, deposit_to or not (R2, owner 11-21).
//
//	E1  MagiDeposit.deposit, short-key swap ETH -> HBD on Magi      swapped
//	E2  MagiDeposit.depositToken, short-key swap USDC -> HBD        swapped
//	E3  plain ETH, calldata swap with long keys, chain MAGI         swapped
//	E4  calldata swap with no destination_chain                     sent home
//	E5  calldata swap settling on BTC                               sent home
//	E6  calldata swap with min_amount_out=0                         sent home
//	E7  deposit_to + a swap the router refuses (R2)                 sent home, deposit_to NOT credited
//	E8  MagiDeposit.deposit with an unusable recipient              sent home
//	E9  MagiDeposit.deposit to a Magi account                       credited to it
//	E10 MagiDeposit.depositToken with an unusable recipient         sent home in USDC

import (
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	ethcommon "github.com/ethereum/go-ethereum/common"
	ethCrypto "github.com/ethereum/go-ethereum/crypto"
)

type x1pUser struct {
	name    string
	key     *ecdsa.PrivateKey
	addr    ethcommon.Address
	did     string
	ethAt   *big.Int // L1 ETH right after the deposit
	usdcAt  *big.Int // L1 USDC right after the deposit (USDC cases)
	outcome string   // "swap", "home", "credit"
	usdc    bool
}

func TestEVMExplicit1_EveryInstructionPath(t *testing.T) {
	x := newBothEnvDEX3(t, 230*time.Minute)
	x.setup()
	prFundReserve(t, x)
	b := x.b
	ctx, e := b.ctx, b.e
	fails := 0
	check := func(ok bool, format string, a ...any) {
		if !ok {
			fails++
			t.Errorf("X1P FAIL: "+format, a...)
		} else {
			t.Logf("X1P ok: "+format, a...)
		}
	}
	prS0WireRouter(t, x, check) // the router on the EVM bridge, as mainnet (timelocked)
	usdcOn := b.usdc != (ethcommon.Address{})
	dc := DeployMagiDeposit(t, ctx, b.anvil, b.usdcOwner, b.vault0)

	const recv, depTo, named = "hive:magi.test2", "hive:magi.test3", "hive:magi.test4"
	hbd := func(acct string) int64 {
		r, err := b.d.GetAccountBalance(ctx, 1, acct)
		if err != nil || r == nil {
			return -1
		}
		return r.Hbd
	}
	hbdBefore := hbd(recv)
	if hbdBefore < 0 {
		t.Fatalf("cannot read %s's HBD balance", recv)
	}
	depToBefore, namedBefore := e.stateStr("a-"+depTo+"-eth"), e.stateStr("a-"+named+"-eth")
	small := new(big.Int).Div(bbEth(1), big.NewInt(100)) // 0.01 ETH
	usd := func(n int64) *big.Int { return big.NewInt(n * 1_000_000) }

	var users []*x1pUser
	newUser := func(name, outcome string, usdc bool) *x1pUser {
		k := mustKey(t)
		a := ethCrypto.PubkeyToAddress(k.PublicKey)
		if err := b.anvil.SetBalance(ctx, a, bbEth(1)); err != nil {
			t.Fatal(err)
		}
		if usdc {
			if rc, err := b.anvil.SendTx(ctx, b.usdcOwner, &b.usdc, usdcCall("mint(address,uint256)", a, usd(5)), 100_000); err != nil || rc.Status != 1 {
				t.Fatalf("%s: mint: %v", name, err)
			}
		}
		u := &x1pUser{name: name, key: k, addr: a, did: evmDID(a), outcome: outcome, usdc: usdc}
		users = append(users, u)
		return u
	}
	sent := func(u *x1pUser) {
		u.ethAt = b.l1Balance(u.addr)
		if u.usdc {
			u.usdcAt = b.usdcAt(u.addr)
		}
	}
	viaMagiDeposit := func(u *x1pUser, recipient string) {
		rc, err := sendValue(ctx, b.anvil, u.key, dc, small, depositCalldata("deposit(string)", nil, recipient), 300_000)
		if err != nil || rc.Status != 1 {
			t.Fatalf("%s: MagiDeposit.deposit: %v", u.name, err)
		}
		sent(u)
	}
	viaCalldata := func(u *x1pUser, data string) {
		rc, err := sendValue(ctx, b.anvil, u.key, b.vault0, small, []byte(data), 100_000)
		if err != nil || rc.Status != 1 {
			t.Fatalf("%s: ETH with calldata: %v", u.name, err)
		}
		sent(u)
	}
	viaDepositToken := func(u *x1pUser, recipient string) {
		DepositTokenTo(t, ctx, b.anvil, u.key, b.usdc, dc, usd(5), recipient)
		sent(u)
	}

	viaMagiDeposit(newUser("E1 MagiDeposit ETH short-key swap", "swap", false), "s="+recv+"&a=hbd&c=MAGI&m=1")
	if usdcOn {
		viaDepositToken(newUser("E2 MagiDeposit USDC short-key swap", "swap", true), "s="+recv+"&a=hbd&c=MAGI&m=1")
	}
	viaCalldata(newUser("E3 calldata swap, long keys", "swap", false), "swap_to="+recv+"&asset_out=hbd&destination_chain=MAGI&min_amount_out=1")
	viaCalldata(newUser("E4 swap with no destination_chain", "home", false), "swap_to="+recv+"&asset_out=hbd&min_amount_out=1")
	viaCalldata(newUser("E5 swap settling on BTC", "home", false), "swap_to="+recv+"&asset_out=hbd&destination_chain=BTC&min_amount_out=1")
	viaCalldata(newUser("E6 swap with min_amount_out=0", "home", false), "swap_to="+recv+"&asset_out=hbd&destination_chain=MAGI&min_amount_out=0")
	viaCalldata(newUser("E7 deposit_to + a swap the router refuses (R2)", "home", false),
		"deposit_to="+depTo+"&swap_to="+recv+"&asset_out=hbd&destination_chain=MAGI&min_amount_out=999999999999")
	viaMagiDeposit(newUser("E8 MagiDeposit with an unusable recipient", "home", false), "hello")
	viaMagiDeposit(newUser("E9 MagiDeposit to a Magi account", "credit", false), named)
	if usdcOn {
		viaDepositToken(newUser("E10 MagiDeposit USDC with an unusable recipient", "home", true), "hello")
	}
	_ = b.anvil.Mine(ctx, 70) // past finality for the header the bot plants

	// Never credited to a sender's own Magi account, at any point we look.
	seen := map[string]string{}
	watch := func() {
		for _, u := range users {
			for _, as := range []string{"eth", "usdc"} {
				if v := e.stateStr("a-" + u.did + "-" + as); v != "" && seen[u.name] == "" {
					seen[u.name] = as + "=" + v
				}
			}
		}
	}
	back := func(u *x1pUser) bool {
		if u.usdc {
			return b.usdcAt(u.addr).Cmp(u.usdcAt) > 0
		}
		return b.l1Balance(u.addr).Cmp(u.ethAt) > 0
	}
	start := devnetNow()
	err := b.botPoll(45*time.Minute, func() bool {
		watch()
		for _, u := range users {
			if u.outcome == "home" && !back(u) {
				return false
			}
		}
		if e.stateStr("a-"+named+"-eth") == namedBefore {
			return false
		}
		return hbd(recv) > hbdBefore
	})
	check(err == nil, "every deposit settled within 45 min (%s)", devnetSince(start).Round(time.Second))
	// The refunds' gas settles after finality: nothing may reach a sender then either.
	_ = b.anvil.Mine(ctx, 70)
	_ = b.botPoll(20*time.Minute, func() bool { watch(); return e.stateStr("gsl") == "" && e.stateStr("ohl") == "" })
	watch()

	for _, u := range users {
		check(seen[u.name] == "", "%s: never credited to the sender's own Magi account (saw %q)", u.name, seen[u.name])
		owed := e.stateStr("oh-eth-"+u.did) + e.stateStr("oh-usdc-"+u.did)
		switch u.outcome {
		case "home":
			got := new(big.Int)
			if u.usdc {
				got.Sub(b.usdcAt(u.addr), u.usdcAt)
				check(got.Cmp(usd(4)) > 0, "%s: %s USDC units sent home on Ethereum by the keeper (of 5000000)", u.name, got)
			} else {
				got.Sub(b.l1Balance(u.addr), u.ethAt)
				check(got.Cmp(new(big.Int).Div(new(big.Int).Mul(small, big.NewInt(9)), big.NewInt(10))) > 0,
					"%s: %s wei sent home on Ethereum by the keeper (of %s)", u.name, got, small)
			}
			check(owed == "", "%s: nothing still owed home (%q)", u.name, owed)
		case "swap":
			check(!back(u) && owed == "", "%s: swapped in the map, nothing sent back or owed (owed %q)", u.name, owed)
		case "credit":
			check(owed == "", "%s: nothing owed home (%q)", u.name, owed)
		}
	}
	check(hbd(recv) > hbdBefore, "E1-E3: %s received %d mHBD from the swaps on Magi", recv, hbd(recv)-hbdBefore)
	check(e.stateStr("a-"+depTo+"-eth") == depToBefore, "E7 (R2): the deposit_to account %s was not credited (%q -> %q)", depTo, depToBefore, e.stateStr("a-"+depTo+"-eth"))
	nb, _ := new(big.Int).SetString(strings.SplitN(namedBefore+"|", "|", 2)[0]+"0", 10)
	nb.Div(nb, big.NewInt(10))
	na, _ := new(big.Int).SetString(strings.SplitN(e.stateStr("a-"+named+"-eth")+"|", "|", 2)[0]+"0", 10)
	na.Div(na, big.NewInt(10))
	check(new(big.Int).Sub(na, nb).Cmp(small) == 0, "E9: %s credited exactly %s wei (got %s)", named, small, new(big.Int).Sub(na, nb))
	for _, k := range []string{"a-contract:" + x.router + "-eth", "a-contract:" + x.router + "-usdc", "a-contract:" + e.amID + "-eth",
		"a-contract:" + e.amID + "-usdc", "a-system:owed-home-eth", "a-system:owed-home-usdc"} {
		v := strings.SplitN(e.stateStr(k), "|", 2)[0]
		check(v == "" || v == "0", "nothing left on %s (%q)", k, v)
	}
	check(e.stateStr("ohl") == "", "owed-home list empty at the end (%q)", e.stateStr("ohl"))
	if fails == 0 {
		t.Logf("VERDICT X1P-PASS: %d deposits, every instruction path credited, swapped in the map, or sent home on Ethereum; none on a sender's own Magi account; R2 held", len(users))
	} else {
		t.Fatalf("VERDICT X1P-FAIL: %d checks failed\n%s", fails, fmt.Sprint(b.notes))
	}
}
