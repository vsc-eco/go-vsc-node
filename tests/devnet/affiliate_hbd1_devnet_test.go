//go:build evm_devnet

// AFFILIATE-HBD-1 (owner 12-18: "the affiliate fee has to work for everything
// ... every swap, on magi, off magi, between evm and btc ... charged only once
// on multihops"): the interface fee (beneficiary / ref_bps) on every route, on
// one devnet with the DEX3 pools (BTC/HBD, ETH/HBD, HBD/USDC). The router takes
// it once per swap at the swap's HBD point (Chainflip's model): off an HBD
// input before the pool, off the HBD between two hops, or by the pool's
// referral off an HBD output. So the beneficiary only ever receives HBD, never
// BTC, ETH or USDC, and a swap that does not run pays nothing.
//
// Needs the BOTH inputs (BTC_MAPPING_WASM_PATH, the EVM artifacts with
// EVM_MAGI_DEPOSIT_V2_HEX) and DEX_WASM / DEX_ROUTER_WASM, all from the
// AFFILIATE-HBD-1 branches.
//
// Run: go test -tags evm_devnet -run TestAffiliateHBD1 ./tests/devnet/ -timeout 240m -v
package devnet

import (
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	ethCrypto "github.com/ethereum/go-ethereum/crypto"
)

const afBenef = "hive:altera.app" // holds nothing else on this devnet

var afFeeLog = regexp.MustCompile(`afee\|t=hive:altera\.app\|a=hbd\|f=(\d+)`)

// afHbd is account's HBD on Magi (milli-HBD).
func (x *dex3) afHbd(account string) int64 {
	bal, err := x.b.d.GetAccountBalance(x.b.ctx, 1, account)
	if err != nil || bal == nil {
		return 0
	}
	return bal.Hbd
}

// afTxOutputs is every contract's result for txid (router, pools, mapping
// contract), joined. Each contract has its own output: vfCallResult reads only
// the first one found, which for a swap is often a pool's, not the router's.
func afTxOutputs(x *dex3, txid string) string {
	d, ctx := x.b.d, x.b.ctx
	var o struct {
		FindContractOutput []struct {
			Id string `json:"id"`
		} `json:"findContractOutput"`
	}
	var parts []string
	_ = pollUntil(ctx, 2*time.Minute, func() bool {
		if err := d.gqlQuery(ctx, 1, `query($id:String!){findContractOutput(filterOptions:{byInput:$id}){id}}`,
			map[string]any{"id": txid}, &o); err != nil || len(o.FindContractOutput) == 0 {
			return false
		}
		parts = parts[:0]
		for _, out := range o.FindContractOutput {
			var g struct {
				GetDagByCID string `json:"getDagByCID"`
			}
			if err := d.gqlQuery(ctx, 1, `query($c:String!){getDagByCID(cidString:$c)}`, map[string]any{"c": out.Id}, &g); err != nil {
				return false
			}
			var dag struct {
				Inputs  []string         `json:"inputs"`
				Results []map[string]any `json:"results"`
			}
			if err := json.Unmarshal([]byte(g.GetDagByCID), &dag); err != nil {
				return false
			}
			for i, in := range dag.Inputs {
				if in == txid && i < len(dag.Results) {
					b, _ := json.Marshal(dag.Results[i])
					parts = append(parts, string(b))
				}
			}
		}
		return true
	})
	if len(parts) == 0 {
		return "no contract output found"
	}
	return strings.Join(parts, " ")
}

// afSettled is account's HBD change since before, read once the ledger shows
// the transaction: a balance read right after the call can still show the
// block before it (the first devnet run read each route's fee one route
// late). With want > 0 it waits for the change, then reads again a few blocks
// later so a second (double) charge would still be counted; with want == 0 it
// waits those blocks and reads.
func (x *dex3) afSettled(account string, before int64, wantChange bool) int64 {
	if wantChange {
		start := devnetNow()
		for devnetSince(start) < 3*time.Minute && x.afHbd(account) == before {
			devnetSleep(3 * time.Second)
		}
	}
	devnetSleep(15 * time.Second)
	return x.afHbd(account) - before
}

// afFees reads the router's afee logs out of every contract output of a
// transaction.
func afFees(x *dex3, txid string) (fees []int64, raw string) {
	raw = afTxOutputs(x, txid)
	for _, m := range afFeeLog.FindAllStringSubmatch(raw, -1) {
		f, _ := strconv.ParseInt(m[1], 10, 64)
		fees = append(fees, f)
	}
	return fees, raw
}

// afSwapLogAo is the ao= (amount out) of the pool swap log whose output asset
// is out, from a contract output (pool log: swap|in=..|out=..|ai=..|ao=..|to=..).
func afSwapLogAo(raw, out string) int64 {
	m := regexp.MustCompile(`swap\|in=[a-z0-9]+\|out=` + out + `\|ai=\d+\|ao=(\d+)`).FindStringSubmatch(raw)
	if m == nil {
		return -1
	}
	v, _ := strconv.ParseInt(m[1], 10, 64)
	return v
}

func fs0(fs []int64) int64 {
	if len(fs) == 0 {
		return 0
	}
	return fs[0]
}

// afCall is dex3.call returning the transaction id.
func (x *dex3) afCall(contract, action, payload string, intents []map[string]interface{}, rc int) string {
	t, b := x.b.t, x.b
	id, err := b.d.CallContractWithIntents(b.ctx, 1, contract, action, payload, intents, rc)
	if err != nil {
		t.Fatalf("%s.%s: %v", contract, action, err)
	}
	if ok, msg := b.e.outResult(b.ctx, id); !ok {
		t.Fatalf("%s.%s refused: %s (payload %s)", contract, action, msg, payload)
	}
	return id
}

// afOnlyHbd: the beneficiary holds no BTC, ETH or USDC (a fee taken in the
// output asset, or charged twice by the pool, would land there).
func (x *dex3) afOnlyHbd(check prCheck, step string) {
	e := x.b.e
	check(x.sats(afBenef) == 0, "%s: no BTC on the beneficiary (%d sats)", step, x.sats(afBenef))
	for _, a := range []string{"eth", "usdc"} {
		v := strings.SplitN(e.stateStr("a-"+afBenef+"-"+a), "|", 2)[0]
		check(v == "" || v == "0", "%s: no %s on the beneficiary (%q)", step, a, v)
	}
}

func TestAffiliateHBD1_FeeOnEveryRoute(t *testing.T) {
	x := newBothEnvDEX3(t, 230*time.Minute)
	x.setup()
	prFundReserve(t, x)
	b := x.b
	d, ctx, cid, e := b.d, b.ctx, b.v.cid, b.e
	x.call(cid, "registerRouter", fmt.Sprintf(`{"router_contract":"%s"}`, x.router), nil, 0)
	fails := 0
	check := func(ok bool, format string, a ...any) {
		if !ok {
			fails++
			t.Errorf("AF FAIL: "+format, a...)
		} else {
			t.Logf("AF ok: "+format, a...)
		}
	}
	prS0WireRouter(t, x, check)
	fee := func(v int64) int64 { return v * 25 / 10000 }
	feeJSON := `,"beneficiary":"` + afBenef + `","ref_bps":25`

	// R1 on Magi, HBD -> BTC: the HBD input pays before the pool, exactly
	// floor(2000 * 25 / 10000) = 5 milli-HBD, in the router's afee log.
	before := x.afHbd(afBenef)
	id := x.afCall(x.router, "execute", `{"type":"swap","version":"1.0.0","asset_in":"hbd","asset_out":"btc","amount_in":"2000","min_amount_out":"1","recipient":"`+dex3Trader+`"`+feeJSON+`}`, hbdAllow(2000), 50_000)
	fs, raw := afFees(x, id)
	got := x.afSettled(afBenef, before, true)
	check(len(fs) == 1 && fs[0] == 5 && got == 5, "R1 Magi HBD->BTC: fee %v in the log, beneficiary +%d milli-HBD, want one fee of 5 (%s)", fs, got, raw)

	// R2 on Magi, BTC -> HBD: the HBD output pays by the pool's referral, no
	// router afee log; fee = floor(gross * 25 / 10000) of the pool's output.
	// Paid to a fresh account: a node account also receives validator HBD.
	before = x.afHbd(afBenef)
	id = x.afCall(x.router, "execute", `{"type":"swap","version":"1.0.0","asset_in":"btc","asset_out":"hbd","amount_in":"20000","min_amount_out":"1","recipient":"hive:af-out"`+feeJSON+`}`, nil, 50_000)
	fs, _ = afFees(x, id)
	got = x.afSettled(afBenef, before, true)
	out := x.afSettled("hive:af-out", 0, true)
	check(len(fs) == 0 && got > 0 && got == fee(out+got), "R2 Magi BTC->HBD: beneficiary +%d milli-HBD on %d out (want floor((out+fee)*25/10000) = %d, no router fee log %v)", got, out, fee(out+got), fs)

	// R3 on Magi, BTC -> ETH (two hops): once, in HBD between the hops.
	before = x.afHbd(afBenef)
	id = x.afCall(x.router, "execute", `{"type":"swap","version":"1.0.0","asset_in":"btc","asset_out":"eth","amount_in":"20000","min_amount_out":"1","recipient":"`+dex3Trader+`"`+feeJSON+`}`, nil, 50_000)
	fs, raw = afFees(x, id)
	got = x.afSettled(afBenef, before, true)
	hop1 := afSwapLogAo(raw, "hbd")
	if hop1 < 0 { // the pools' logs are not in the router's output: the fee log and the balance
		t.Logf("R3: no pool swap log in the output, checked by the fee log only: %s", raw)
		hop1 = fs0(fs) * 10000 / 25
	}
	check(len(fs) == 1 && got == fs[0] && got > 0 && fs[0] == fee(hop1), "R3 Magi BTC->ETH two hops: fee %v, beneficiary +%d, hop 1 gave %d HBD (want one fee of %d)", fs, got, hop1, fee(hop1))
	x.afOnlyHbd(check, "R1-R3")

	// R4 from Bitcoin, BTC -> HBD paid on Hive: the pool's referral, once.
	before = x.afHbd(afBenef)
	l1Before := gwL1Hbd(t, d, strings.TrimPrefix(ssPayee, "hive:"))
	ssDeposit(t, x, "swap_to=hive%3Amagi.test2&swap_asset_out=hbd&destination_chain=HIVE&min_amount_out=1&refund_to=hive%3Amagi.test3&beneficiary=hive%3Aaltera.app&ref_bps=25", 100_000)
	paid := int64(0)
	for i := 0; i < 60 && paid == 0; i++ {
		devnetSleep(10 * time.Second)
		paid = gwL1Hbd(t, d, strings.TrimPrefix(ssPayee, "hive:")) - l1Before
	}
	got = x.afSettled(afBenef, before, true)
	check(paid > 0 && got > 0 && got == fee(paid+got), "R4 Bitcoin BTC->HBD on Hive: paid %d, beneficiary +%d (want %d)", paid, got, fee(paid+got))

	// R5 from Bitcoin, BTC -> USDC kept on Magi (two hops): once, in HBD.
	before = x.afHbd(afBenef)
	ssDeposit(t, x, "swap_to=hive%3Amagi.test2&swap_asset_out=usdc&destination_chain=MAGI&min_amount_out=1&refund_to=hive%3Amagi.test3&beneficiary=hive%3Aaltera.app&ref_bps=25", 50_000)
	werr := b.botPoll(5*time.Minute, func() bool { return x.afHbd(afBenef) > before })
	fs, raw = afFees(x, ssLastMapTx)
	got = x.afSettled(afBenef, before, true)
	hop1 = afSwapLogAo(raw, "hbd")
	if len(fs) == 0 || hop1 < 0 {
		// The router runs inside the map call: its logs may not be in the
		// map's output. Then the balance: HBD only, more than nothing.
		t.Logf("R5: router/pool logs not in the map output (%v, hop1 %d): %s", fs, hop1, raw)
		check(werr == nil && got > 0, "R5 Bitcoin BTC->USDC two hops: beneficiary +%d milli-HBD", got)
	} else {
		check(len(fs) == 1 && got == fs[0] && fs[0] == fee(hop1), "R5 Bitcoin BTC->USDC two hops: fee %v, beneficiary +%d, hop 1 %d HBD (want %d)", fs, got, hop1, fee(hop1))
	}
	x.afOnlyHbd(check, "R4-R5")

	// R6 a fee the router would refuse, from Bitcoin: held at the map, no fee.
	before = x.afHbd(afBenef)
	hold0 := x.sats(ssHold)
	ssDeposit(t, x, "swap_to=hive%3Amagi.test2&swap_asset_out=hbd&destination_chain=HIVE&min_amount_out=1&beneficiary=hive%3Aaltera.app&ref_bps=1001", 40_000)
	held := x.ssWaitSats(ssHold, hold0+40_000, 3*time.Minute)
	check(held && x.afSettled(afBenef, before, false) == 0, "R6 Bitcoin ref_bps 1001: held whole (%d sats), no fee (+%d)", x.sats(ssHold)-hold0, x.afHbd(afBenef)-before)

	// R7 from Bitcoin, a swap that cannot meet its minimum: no fee.
	before = x.afHbd(afBenef)
	hold0 = x.sats(ssHold)
	ssDeposit(t, x, "swap_to=hive%3Amagi.test2&swap_asset_out=hbd&destination_chain=HIVE&min_amount_out=999999999999&beneficiary=hive%3Aaltera.app&ref_bps=25", 40_000)
	held = x.ssWaitSats(ssHold, hold0+40_000, 3*time.Minute)
	check(held && x.afSettled(afBenef, before, false) == 0, "R7 Bitcoin failed swap: held whole (%d sats), no fee (+%d)", x.sats(ssHold)-hold0, x.afHbd(afBenef)-before)

	// R8 from Ethereum, ETH -> BTC paid on Bitcoin (two hops), short keys:
	// the fee in HBD between the hops, the BTC to a legacy regtest address.
	ethKey := mustKey(t)
	ethAddr := ethCrypto.PubkeyToAddress(ethKey.PublicKey)
	if err := b.anvil.SetBalance(ctx, ethAddr, bbEth(1)); err != nil {
		t.Fatal(err)
	}
	btcTo, err := d.bitcoinCli(ctx, "getnewaddress", "", "legacy")
	if err != nil {
		t.Fatal(err)
	}
	btcTo = strings.TrimSpace(btcTo)
	before = x.afHbd(afBenef)
	spends := txSpendIds(t, d, ctx, cid)
	if rc, err := sendValue(ctx, b.anvil, ethKey, b.vault0, new(big.Int).Div(bbEth(1), big.NewInt(50)),
		[]byte("swap_to="+btcTo+"&asset_out=btc&destination_chain=BTC&min_amount_out=1&b="+afBenef+"&r=25"), 120_000); err != nil || rc.Status != 1 {
		t.Fatalf("ETH -> BTC deposit: %v", err)
	}
	werr = b.botPoll(30*time.Minute, func() bool { return x.afHbd(afBenef) > before })
	got = x.afSettled(afBenef, before, true)
	check(werr == nil && got > 0, "R8 Ethereum ETH->BTC: beneficiary +%d milli-HBD", got)
	x.afOnlyHbd(check, "R8")
	if werr == nil {
		if st := x.btcCompletePending(spends, b.btcKeyID(0)); st == "" {
			check(false, "R8 the BTC payout never confirmed")
		} else {
			rcv, _ := d.bitcoinCli(ctx, "getreceivedbyaddress", btcTo, "0")
			check(strings.TrimSpace(rcv) != "0.00000000", "R8 BTC arrived at %s on Bitcoin (%s)", btcTo, strings.TrimSpace(rcv))
		}
	}

	// R9 from Ethereum, USDC -> HBD to an EVM account on Magi through
	// MagiDepositV2: an instruction over v1's 128 bytes, the fee by the pool's
	// referral on the HBD output. The bot attests v2 first (depositAddressV2).
	dc2 := DeployMagiDepositV2(t, ctx, b.anvil, b.usdcOwner, b.vault0)
	if err := b.botPoll(20*time.Minute, func() bool { return e.stateStr("dca2-0") != "" }); err != nil {
		check(false, "R9 the bot never attested MagiDepositV2 %s", dc2.Hex())
	}
	uKey := mustKey(t)
	uAddr := ethCrypto.PubkeyToAddress(uKey.PublicKey)
	uDID := evmDID(uAddr)
	if err := b.anvil.SetBalance(ctx, uAddr, bbEth(1)); err != nil {
		t.Fatal(err)
	}
	if rc, err := b.anvil.SendTx(ctx, b.usdcOwner, &b.usdc, usdcCall("mint(address,uint256)", uAddr, bbUSD(3)), 100_000); err != nil || rc.Status != 1 {
		t.Fatalf("mint: %v", err)
	}
	instr := "swap_to=" + uDID + "&asset_out=hbd&destination_chain=MAGI&min_amount_out=1&beneficiary=" + afBenef + "&ref_bps=25"
	check(len(instr) > 128, "R9 instruction %d bytes (over v1's 128)", len(instr))
	before = x.afHbd(afBenef)
	DepositTokenTo(t, ctx, b.anvil, uKey, b.usdc, dc2, bbUSD(3), instr)
	werr = b.botPoll(30*time.Minute, func() bool { return x.afHbd(uDID) > 0 })
	got = x.afSettled(afBenef, before, true)
	out = x.afSettled(uDID, 0, true)
	check(werr == nil && got > 0 && got == fee(out+got), "R9 USDC via MagiDepositV2 -> HBD: %s got %d, beneficiary +%d (want %d)", uDID, out, got, fee(out+got))

	// R10 from Ethereum, a swap that cannot meet its minimum: owed home, no fee.
	fKey := mustKey(t)
	fAddr := ethCrypto.PubkeyToAddress(fKey.PublicKey)
	if err := b.anvil.SetBalance(ctx, fAddr, bbEth(1)); err != nil {
		t.Fatal(err)
	}
	before = x.afHbd(afBenef)
	if rc, err := sendValue(ctx, b.anvil, fKey, b.vault0, new(big.Int).Div(bbEth(1), big.NewInt(50)),
		[]byte("swap_to=hive:magi.test2&asset_out=hbd&destination_chain=MAGI&min_amount_out=999999999999&b="+afBenef+"&r=25"), 120_000); err != nil || rc.Status != 1 {
		t.Fatalf("failing ETH deposit: %v", err)
	}
	fDID := evmDID(fAddr)
	fAfter := b.l1Balance(fAddr)
	werr = b.botPoll(30*time.Minute, func() bool { return e.stateStr("oh-eth-"+fDID) != "" || b.l1Balance(fAddr).Cmp(fAfter) > 0 })
	noFee := x.afSettled(afBenef, before, false)
	check(werr == nil && noFee == 0, "R10 Ethereum failed swap: owed home (%q), no fee (+%d)", e.stateStr("oh-eth-"+fDID), noFee)

	x.afOnlyHbd(check, "end")
	// Nothing stays on the router.
	for _, k := range []string{"a-contract:" + x.router + "-eth", "a-contract:" + x.router + "-usdc"} {
		v := strings.SplitN(e.stateStr(k), "|", 2)[0]
		check(v == "" || v == "0", "router holds %s = %q", k, v)
	}
	check(x.sats("contract:"+x.router) == 0 && x.afHbd("contract:"+x.router) == 0, "router holds %d sats, %d milli-HBD", x.sats("contract:"+x.router), x.afHbd("contract:"+x.router))
	j, _ := json.Marshal(map[string]int64{"beneficiary_hbd": x.afHbd(afBenef)})
	if fails == 0 {
		t.Logf("CASE AFFILIATE-HBD-1 PASS: R1-R10 %s", j)
	} else {
		t.Logf("CASE AFFILIATE-HBD-1 FAIL: %d checks failed %s\n%s", fails, j, strings.Join(b.notes, "\n"))
	}
}
