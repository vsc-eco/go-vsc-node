package sdk_types

import (
	"reflect"
	"slices"
	"vsc-node/lib/vsclog"
	"vsc-node/modules/wasm/sdk"

	"github.com/second-state/WasmEdge-go/wasmedge"
)

var log = vsclog.Module("wasm-sdk")

var SdkTypes = generateSdkTypes()

// ContractInfoFunc is the one host function a contract does not always have.
const ContractInfoFunc = "contracts.info"

var sdkTypesBeforeContractInfo = slices.DeleteFunc(slices.Clone(SdkTypes), func(t SdkType) bool {
	return t.Name == ContractInfoFunc
})

// Available lists the host functions to register for one execution. A function
// added after launch must be absent below its consensus line, not present and
// failing: a module that imports it then fails to instantiate exactly as it does
// on a binary without it.
func Available(contractInfo bool) []SdkType {
	if contractInfo {
		return SdkTypes
	}
	return sdkTypesBeforeContractInfo
}

type SdkType struct {
	Name string
	Type VmType
	Cost uint
}

type VmType struct {
	Parameters []wasmedge.ValType
	Result     []wasmedge.ValType
}

func generateSdkTypes() []SdkType {
	res := make([]SdkType, 0)
	for ns, methods := range sdk.SdkNamespaces {
		for method, fn := range methods {
			name := ns + "." + method
			t := reflect.TypeOf(fn)
			res = append(res, SdkType{
				name,
				VmType{
					generateFunctionParameters(name, t),
					generateFunctionResult(name, t),
				},
				generateCost(name, t),
			})
		}
	}
	log.Trace("generated sdk types", "count", len(res))
	return res
}

// TODO: do automatic source code analysis on sdk.SdkModule to generate a cost map
func generateCost(name string, fn reflect.Type) uint {
	return 0
}

func generateFunctionResult(name string, fn reflect.Type) []wasmedge.ValType {
	// functions without a return
	switch name {
	case "console.log":
		fallthrough
	case "db.set_object":
		fallthrough
	case "db.rm_object":
		fallthrough
	case "hive.draw":
		fallthrough
	case "hive.transfer":
		fallthrough
	case "hive.withdraw":
		fallthrough
	case "contracts.read":
		fallthrough
	case "contracts.call":
		fallthrough
	default:
		// generate result type
	}
	c := fn.NumOut()
	res := make([]wasmedge.ValType, c)

	for i := range res {
		res[i] = goTypeToWasmType(fn.Out(i))
	}

	return res
}

func generateFunctionParameters(name string, fn reflect.Type) []wasmedge.ValType {
	c := fn.NumIn()
	res := make([]wasmedge.ValType, c-1)

	for i := range res {
		if name == "console.logNumber" {
			res[i] = wasmedge.ValType_F64
			continue
		}
		res[i] = goTypeToWasmType(fn.In(i + 1))
	}

	return res
}

// all go types map to wasm 32-bit pointers by default
func goTypeToWasmType(reflect.Type) wasmedge.ValType {
	return wasmedge.ValType_I32
}
