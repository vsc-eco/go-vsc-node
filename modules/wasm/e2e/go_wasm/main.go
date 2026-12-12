package main

import (
	"encoding/hex"
	"strconv"
	"strings"
	"vsc-node/modules/wasm/e2e/go_wasm/sdk"

	"github.com/CosmWasm/tinyjson"
)

func main() {

}

//Reference test functions

// - Set & Get Object
// - get_env

//go:wasmexport test1
func TestStatePut(arg *string) *string {
	sdk.Log("hit 1")
	env := sdk.GetEnv()
	sdk.Log("Contract ID:" + env.ContractId)

	sdk.StateSetObject("hello", "world")
	sdk.StateSetObject("key-1", "value-1")

	value := sdk.StateGetObject("hello")

	if *value != "world" {
		sdk.Abort("invalid state access")
	}

	sdk.EphemStateSetObject("tempkey", "tempvalue")
	tempVal := sdk.EphemStateGetObject("", "tempkey")
	if *tempVal != "tempvalue" {
		sdk.Abort("invalid ephem state access")
	}

	sdk.Log("hello world")

	bytes, _ := tinyjson.Marshal(env)

	ret := "env: " + string(bytes)
	return &ret
}

// - Access Saved State
// - Delete a saved key
// - Verify non-existence of ephemeral state
//
//go:wasmexport test2
func TestStateGetModify(arg *string) *string {
	ret := "success"

	sdk.Log("step 1")
	value := sdk.StateGetObject("key-1")

	sdk.Log("step 2")
	if *value != "value-1" {
		sdk.Abort("invalid state access")
	}
	sdk.Log("step 3")
	sdk.StateDeleteObject("key-1")

	value = sdk.StateGetObject("key-1")

	sdk.Log("step 4 data:" + *value)
	if *value != "" {
		sdk.Abort("invalid state access")
	}

	tempVal := sdk.EphemStateGetObject("", "tempkey")
	if *tempVal == "tempvalue" {
		sdk.Abort("ephem state should be empty at start of new tx")
	}

	return &ret
}

// - Draw user balance to contract
// - Verify pulled balance
// - Verify ephemeral state
// - Runs after test1 and createKey
//
//go:wasmexport test3
func TestTokenDraw(arg *string) *string {
	env := sdk.GetEnv()

	sdk.Log("test3: step 1")
	sdk.HiveDraw(10, sdk.AssetHive)
	sdk.Log("test3: step 2")
	bal := sdk.GetBalance(sdk.Address("contract:"+env.ContractId), sdk.AssetHive)
	sdk.Log("test3: step 3" + strconv.Itoa(int(bal)))
	if bal != 10 {
		sdk.Abort("incorrect balance pull")
	}

	sdk.Log("test3: step 4")
	balStr := strconv.FormatInt(bal, 10)
	ret := "bal: " + balStr

	tempVal := sdk.EphemStateGetObject("", "tempkey")
	if *tempVal != "tempvalue" {
		sdk.Abort("incorrect ephem state access")
	}

	return &ret
}

//go:wasmexport test4
func TestTokenSend(arg *string) *string {
	env := sdk.GetEnv()

	bal := sdk.GetBalance(sdk.Address("contract:"+env.ContractId), sdk.AssetHive)

	if bal != 10 {
		sdk.Abort("incorrect balance pull")
	}

	balStr := strconv.FormatInt(bal, 10)
	ret := "bal: " + balStr

	sdk.HiveTransfer(env.Sender.Address, 10, sdk.AssetHive)

	return &ret
}

//go:wasmexport test5
func TestMultiSend(arg *string) *string {

	sdk.HiveDraw(10, sdk.AssetHive)

	to := sdk.Address("hive:vaultec")
	sdk.HiveTransfer(to, 10, sdk.AssetHive)

	ret := "success"
	return &ret
}

// - Contract read
// - Contract call
// - Contract read
// TODO: Must be implemented
//
//go:wasmexport test6
func TestContractOps(arg *string) *string {
	ret := "hello world"

	return &ret
}

// - Contract call (reversion)
// TODO: Must be implemented
//
//go:wasmexport test7
func TestContractOps2(arg *string) *string {
	ret := "hello world"

	return &ret
}

//go:wasmexport setString
func SetString(a *string) *string {
	params := strings.Split((*a), ",")
	if len(params) < 2 {
		sdk.Abort("invalid payload")
	}
	sdk.StateSetObject(params[0], params[1])
	return a
}

// setBlob stores a value of a given size: the payload is "key:size" and the
// value is that many bytes. It has no comma, so it can be the payload of
// contractCall (which splits on commas) to store from a nested call.
//
//go:wasmexport setBlob
func SetBlob(a *string) *string {
	params := strings.Split((*a), ":")
	if len(params) < 2 {
		sdk.Abort("invalid payload")
	}
	size, err := strconv.Atoi(params[1])
	if err != nil || size < 0 {
		sdk.Abort("invalid size")
	}
	sdk.StateSetObject(params[0], strings.Repeat("x", size))
	return a
}

// relayBlob calls setBlob on another contract: the payload is
// "contractId:key:size". Called through contractCall it stores from a contract
// two calls deep.
//
//go:wasmexport relayBlob
func RelayBlob(a *string) *string {
	params := strings.SplitN((*a), ":", 2)
	if len(params) < 2 {
		sdk.Abort("invalid payload")
	}
	return sdk.ContractCall(params[0], "setBlob", params[1], nil)
}

// logBlob writes one log line of the given size: the payload is the size.
//
//go:wasmexport logBlob
func LogBlob(a *string) *string {
	size, err := strconv.Atoi(*a)
	if err != nil || size < 0 {
		sdk.Abort("invalid size")
	}
	sdk.Log(strings.Repeat("L", size))
	return a
}

// retBlob returns a value of the given size: the payload is the size.
//
//go:wasmexport retBlob
func RetBlob(a *string) *string {
	size, err := strconv.Atoi(*a)
	if err != nil || size < 0 {
		sdk.Abort("invalid size")
	}
	out := strings.Repeat("R", size)
	return &out
}

// manyKeys stores count keys, each with a value of the given size: the payload
// is "prefix:count:size". The keys are prefix0, prefix1, ...
//
//go:wasmexport manyKeys
func ManyKeys(a *string) *string {
	params := strings.Split((*a), ":")
	if len(params) < 3 {
		sdk.Abort("invalid payload")
	}
	count, err := strconv.Atoi(params[1])
	if err != nil || count < 0 {
		sdk.Abort("invalid count")
	}
	size, err := strconv.Atoi(params[2])
	if err != nil || size < 0 {
		sdk.Abort("invalid size")
	}
	value := strings.Repeat("x", size)
	for i := 0; i < count; i++ {
		sdk.StateSetObject(params[0]+strconv.Itoa(i), value)
	}
	return a
}

// noop does nothing and returns its payload.
//
//go:wasmexport noop
func Noop(a *string) *string {
	return a
}

//go:wasmexport getString
func GetString(a *string) *string {
	return sdk.StateGetObject(*a)
}

//go:wasmexport clearString
func ClearString(a *string) *string {
	sdk.StateDeleteObject(*a)
	return nil
}

//go:wasmexport getEphemStr
func EphemGetStr(a *string) *string {
	params := strings.Split((*a), ",")
	if len(params) < 2 {
		return sdk.EphemStateGetObject("", params[0])
	} else {
		return sdk.EphemStateGetObject(params[0], params[1])
	}
}

//go:wasmexport setEphemStr
func EphemSetStr(a *string) *string {
	params := strings.Split((*a), ",")
	if len(params) < 2 {
		sdk.Abort("invalid payload")
	}
	sdk.EphemStateSetObject(params[0], params[1])
	return a
}

//go:wasmexport clearEphemStr
func EphemClearStr(a *string) *string {
	sdk.EphemStateDeleteObject(*a)
	return nil
}

//go:wasmexport dumpEnv
func DumpEnv(a *string) *string {
	env := sdk.GetEnv()
	envJson, err := tinyjson.Marshal(env)
	if err != nil {
		sdk.Abort("failed to stringify env vars")
	}
	ret := string(envJson)
	sdk.Log("Dump completed")
	return &ret
}

//go:wasmexport dumpEnvKey
func DumpEnvKey(a *string) *string {
	return sdk.GetEnvKey(*a)
}

//go:wasmexport getHiveBalance
func GetHiveBalance(a *string) *string {
	ret := strconv.FormatInt(sdk.GetBalance(sdk.Address(*a), sdk.AssetHive), 10)
	return &ret
}

//go:wasmexport getHbdBalance
func GetHbdBalance(a *string) *string {
	ret := strconv.FormatInt(sdk.GetBalance(sdk.Address(*a), sdk.AssetHbd), 10)
	return &ret
}

//go:wasmexport getHiveConsBalance
func GetHiveConsBalance(a *string) *string {
	ret := strconv.FormatInt(sdk.GetBalance(sdk.Address(*a), sdk.AssetHiveCons), 10)
	return &ret
}

//go:wasmexport drawHive
func DrawHive(a *string) *string {
	amt, err := strconv.ParseInt(*a, 10, 64)
	if err != nil {
		sdk.Abort("invalid amount")
	}
	sdk.HiveDraw(amt, sdk.AssetHive)
	return nil
}

//go:wasmexport drawHbd
func DrawHbd(a *string) *string {
	amt, err := strconv.ParseInt(*a, 10, 64)
	if err != nil {
		sdk.Abort("invalid amount")
	}
	sdk.HiveDraw(amt, sdk.AssetHbd)
	return nil
}

// manyTransfers draws count milli-HBD from the caller (the call's
// transfer.allow intent) and sends it back one milli-HBD at a time, count
// ledger operations: the payload is "count".
//
//go:wasmexport manyTransfers
func ManyTransfers(a *string) *string {
	count, err := strconv.Atoi(*a)
	if err != nil || count <= 0 {
		sdk.Abort("invalid count")
	}
	sdk.HiveDraw(int64(count), sdk.AssetHbd)
	to := sdk.GetEnv().Sender.Address
	for i := 0; i < count; i++ {
		sdk.HiveTransfer(to, 1, sdk.AssetHbd)
	}
	return nil
}

// relayCall calls another contract: the payload is "contractId,action,payload".
//
//go:wasmexport relayCall
func RelayCall(a *string) *string {
	params := strings.SplitN((*a), ",", 3)
	if len(params) < 3 {
		sdk.Abort("invalid payload")
	}
	return sdk.ContractCall(params[0], params[1], params[2], nil)
}

// spin burns instruction cost: the payload is an iteration count (0 = until a
// limit stops it). Test-only, for the 0.19.0 compute budget (row 4).
//
//go:wasmexport spin
func Spin(a *string) *string {
	n, _ := strconv.ParseUint(*a, 10, 64)
	x := uint64(1)
	for i := uint64(0); n == 0 || i < n; i++ {
		x = x*6364136223846793005 + 1442695040888963407
	}
	out := strconv.FormatUint(x, 10)
	return &out
}

// hostLoop repeats one host call count times (0 = until the gas runs out):
// the payload is "op,count". Test-only, to measure node time per RC of each
// host call against plain instructions (techcoderx 12-01: a call that runs long
// on few RC is underpriced).
//
//go:wasmexport hostLoop
func HostLoop(a *string) *string {
	params := strings.SplitN(*a, ",", 2)
	if len(params) < 2 {
		sdk.Abort("invalid payload")
	}
	n, _ := strconv.Atoi(params[1])
	if params[0] == "get" || params[0] == "set" {
		sdk.StateSetObject("k", "v")
	}
	for i := 0; n == 0 || i < n; i++ {
		switch params[0] {
		case "nop":
		case "ephemset":
			sdk.EphemStateSetObject("k", "v")
		case "ephemrm":
			sdk.EphemStateDeleteObject("k")
		case "get":
			sdk.StateGetObject("k")
		case "getmiss":
			sdk.StateGetObject("miss" + strconv.Itoa(i))
		case "set":
			sdk.StateSetObject("k", "v")
		case "setnew":
			sdk.StateSetObject("n"+strconv.Itoa(i), "v")
		case "del":
			sdk.StateDeleteObject("miss" + strconv.Itoa(i))
		case "log":
			sdk.Log("x")
		case "env":
			sdk.GetEnv()
		case "bal":
			sdk.GetBalance(sdk.Address("hive:alice"), sdk.AssetHbd)
		case "ephem":
			sdk.EphemStateGetObject("vscbudgetb", "k")
		case "xget":
			sdk.ContractStateGet("vscbudgetb", "k")
		case "tssget":
			sdk.TssGetKey("nokey")
		default:
			sdk.Abort("unknown op")
		}
	}
	out := params[0]
	return &out
}

// relayLoop calls another contract count times: the payload is
// "contractId,action,payload,count". Test-only, for the 0.19.0 compute budget:
// a loop of nested calls must not multiply a call's node time.
//
//go:wasmexport relayLoop
func RelayLoop(a *string) *string {
	params := strings.SplitN((*a), ",", 4)
	if len(params) < 4 {
		sdk.Abort("invalid payload")
	}
	count, err := strconv.Atoi(params[3])
	if err != nil {
		sdk.Abort("invalid count")
	}
	for i := 0; i < count; i++ {
		sdk.ContractCall(params[0], params[1], params[2], nil)
	}
	out := strconv.Itoa(count)
	return &out
}

//go:wasmexport transferHive
func TransferHive(a *string) *string {
	params := strings.Split((*a), ",")
	if len(params) < 2 {
		sdk.Abort("invalid payload")
	}
	amt, err := strconv.ParseInt(params[1], 10, 64)
	if err != nil {
		sdk.Abort("invalid amount")
	}
	sdk.HiveTransfer(sdk.Address(params[0]), amt, sdk.AssetHive)
	return nil
}

//go:wasmexport transferHbd
func TransferHbd(a *string) *string {
	params := strings.Split((*a), ",")
	if len(params) < 2 {
		sdk.Abort("invalid payload")
	}
	amt, err := strconv.ParseInt(params[1], 10, 64)
	if err != nil {
		sdk.Abort("invalid amount")
	}
	sdk.HiveTransfer(sdk.Address(params[0]), amt, sdk.AssetHbd)
	return nil
}

//go:wasmexport withdrawHive
func WithdrawHive(a *string) *string {
	params := strings.Split((*a), ",")
	if len(params) < 2 {
		sdk.Abort("invalid payload")
	}
	amt, err := strconv.ParseInt(params[1], 10, 64)
	if err != nil {
		sdk.Abort("invalid amount")
	}
	sdk.HiveWithdraw(sdk.Address(params[0]), amt, sdk.AssetHive)
	return nil
}

//go:wasmexport withdrawHbd
func WithdrawHbd(a *string) *string {
	params := strings.Split((*a), ",")
	if len(params) < 2 {
		sdk.Abort("invalid payload")
	}
	amt, err := strconv.ParseInt(params[1], 10, 64)
	if err != nil {
		sdk.Abort("invalid amount")
	}
	sdk.HiveWithdraw(sdk.Address(params[0]), amt, sdk.AssetHbd)
	return nil
}

//go:wasmexport abortMe
func AbortMe(a *string) *string {
	sdk.Abort(*a)
	ret := "Task failed successfully"
	return &ret
}

//go:wasmexport revertMe
func RevertMe(a *string) *string {
	sdk.Revert(*a, "symbol_here")
	ret := "Task failed successfully"
	return &ret
}

// setThenAbort writes a state key then aborts. Used to prove a try-call rolls
// back the callee's state when it fails. Payload: "key,value".
//
//go:wasmexport setThenAbort
func SetThenAbort(a *string) *string {
	params := strings.Split(*a, ",")
	if len(params) < 2 {
		sdk.Abort("invalid payload")
	}
	sdk.StateSetObject(params[0], params[1])
	sdk.Abort("intentional abort after write")
	return a
}

// tryThenSet does a try/catch call to a callee, then writes its OWN state marker
// to prove it kept running after a caught failure. It returns the raw try
// outcome JSON for the test to assert on. Payload (";"-separated, so the call
// payload may contain commas): "calleeId;method;callPayload;markerKey;markerVal".
//
//go:wasmexport tryThenSet
func TryThenSet(a *string) *string {
	parts := strings.Split(*a, ";")
	if len(parts) < 5 {
		sdk.Abort("invalid payload")
	}
	outcome := sdk.TryContractCall(parts[0], parts[1], parts[2])
	sdk.StateSetObject(parts[3], parts[4])
	return outcome
}

//go:wasmexport contractGetString
func ContractGetString(a *string) *string {
	params := strings.Split((*a), ",")
	if len(params) < 2 {
		sdk.Revert("invalid payload", "invalid_payload")
	}
	return sdk.ContractStateGet(params[0], params[1])
}

//go:wasmexport contractCall
func ContractCall(a *string) *string {
	params := strings.Split((*a), ",")
	if len(params) < 3 {
		sdk.Revert("invalid payload", "invalid_payload")
	}
	return sdk.ContractCall(params[0], params[1], params[2], &sdk.ContractCallOptions{
		Intents: []sdk.Intent{
			{
				Type: "transfer.allow",
				Args: map[string]string{
					"token": "hive",
					"limit": "1.000",
				},
			},
			{
				Type: "transfer.allow",
				Args: map[string]string{
					"token": "hbd",
					"limit": "1.000",
				},
			},
		},
	})
}

//go:wasmexport infiniteRecursion
func InfRecursion(a *string) *string {
	contractId := sdk.GetEnvKey("contract.id")
	return sdk.ContractCall(*contractId, "infiniteRecursion", "a", nil)
}

//go:wasmexport gasUnderflow
func GasUnderflow(a *string) *string {
	// Step 1: Small write — should succeed within gas budget
	sdk.Log("step1: small write")
	sdk.StateSetObject("poc-small", "ok")

	// Step 2: Large write — 200 bytes key+value to trigger underflow
	// Gas cost = 200 * 19 * 100,000 = 380,000,000
	// With rc_limit=1000, budget = 100,000,000 — this exceeds it
	bigKey := "poc-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	bigVal := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	sdk.Log("step2: large write to trigger underflow")
	sdk.StateSetObject(bigKey, bigVal)

	// Step 3: If we get here, gas underflow happened — we should be out of gas but aren't
	sdk.Log("step3: post-underflow — should NOT reach here if gas is enforced")
	sdk.StateSetObject("poc-proof1", "still-running")
	sdk.StateSetObject("poc-proof2", "gas-is-infinite")
	sdk.StateSetObject("poc-proof3", "unlimited-writes")

	// Step 4: Do 20 more writes to prove unlimited execution
	for i := 0; i < 20; i++ {
		key := "poc-spam-" + strconv.Itoa(i)
		sdk.StateSetObject(key, "should-be-blocked")
	}

	sdk.Log("step4: completed 20+ writes after gas should have been exhausted")
	ret := "EXPLOIT_SUCCESS"
	return &ret
}

// systemCallCrash triggers a panic in the host by calling system.call with a
// function name whose arity doesn't match the hard-coded type assertion in
// sdk.go line 209: f.(func(context.Context, any) SdkResult).
// hive.transfer is func(ctx, any, any, any) SdkResult — 3 value args, not 1.
//
//go:wasmexport systemCallCrash
func SystemCallCrash(a *string) *string {
	sdk.Log("systemCallCrash: calling system.call with hive.transfer")
	// The second arg is a JSON object; system.call parses .arg0 out of it.
	// The target function (hive.transfer) has 3 value params, but system.call
	// will try to assert it as func(context.Context, any) SdkResult — panic.
	result := sdk.SystemCall("hive.transfer", `{"arg0":"anything"}`)
	// If we reach here, the panic was somehow caught or the bug is fixed
	ret := "NO_CRASH"
	if result != nil {
		ret = "NO_CRASH:" + *result
	}
	return &ret
}

//go:wasmexport createKey
func CreateKey(a *string) *string {
	status := sdk.TssCreateKey("main", "eddsa")

	return &status
}

//go:wasmexport getKey
func GetKey(a *string) *string {
	ret := "result="

	keyData := sdk.TssGetKey("main")

	ret = ret + keyData
	return &ret
}

//go:wasmexport signKey
func SignKey(a *string) *string {
	msg, _ := hex.DecodeString("89d7d1a68f8edd0cc1f961dce816422055d1ab69a0623954b834c95c1cdd7ed0")

	sdk.TssSignKey("main", msg)

	ret := ""
	return &ret
}
