package wasm_runtime

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"unicode/utf16"
	"vsc-node/lib/utils"
	a "vsc-node/modules/aggregate"
	"vsc-node/modules/db/vsc/contracts"
	wasm_context "vsc-node/modules/wasm/context"
	"vsc-node/modules/wasm/guard"
	wasm_runtime "vsc-node/modules/wasm/runtime"
	"vsc-node/modules/wasm/sdk"
	sdkTypes "vsc-node/modules/wasm/sdk/types"
	wasm_types "vsc-node/modules/wasm/types"

	"github.com/JustinKnueppel/go-result"
	"github.com/chebyrash/promise"
	"github.com/second-state/WasmEdge-go/wasmedge"
	// bindgen "github.com/second-state/wasmedge-bindgen/host/go"
)

type Wasm struct {
}

var _ a.Plugin = &Wasm{}

type WasmResultStruct = wasm_types.WasmResultStruct

type WasmResult = wasm_types.WasmResult

func New() *Wasm {
	return &Wasm{}
}

func (w *Wasm) Init() error {
	err := setup()
	if err != nil {
		return err
	}
	wasmedge.SetLogOff()
	return nil
}

func (w *Wasm) Start() *promise.Promise[any] {
	return utils.PromiseResolve[any](nil)
}

func (w *Wasm) Stop() error {
	return nil
}

func modCleanup(mod *wasmedge.Module) {
	for _, f := range mod.ListFunction() {
		mod.FindFunction(f).Release()
	}
	for _, g := range mod.ListGlobal() {
		mod.FindGlobal(g).Release()
	}
	mod.Release()
}

func resultToWasmEdgeResult(
	runtime wasm_runtime.Runtime,
	vm *wasmedge.VM,
	memory *wasmedge.Memory,
	res result.Result[string],
) ([]interface{}, wasmedge.Result) {
	return result.MapOrElse(
			result.AndThen(
				res,
				func(t string) result.Result[int32] {
					return allocString(runtime, vm, memory, t)
				}),
			func(err error) []interface{} {
				errStr := err.Error()
				return []any{wasmedge.NewExternRef(&errStr)}
			},
			func(t int32) []interface{} {
				return []any{t}
			},
		),
		result.MapOr(
			res,
			wasmedge.Result_Fail,
			func(string) wasmedge.Result {
				return wasmedge.Result_Success
			},
		)
}

const ASSEMBLY_SCRIPT_STRING_ID = uint32(2)

func assemblyScriptAllocString(vm *wasmedge.VM, memory *wasmedge.Memory, t string) result.Result[int32] {
	// mod := vm.GetRegisteredModule("contract")
	return result.AndThen(
		resultWrap(encodeUtf16(t, binary.LittleEndian)),
		func(b []byte) result.Result[int32] {
			return result.AndThen(
				resultWrap(vm.ExecuteRegistered("contract", "__new", int32(2*len(t)), ASSEMBLY_SCRIPT_STRING_ID)),
				func(res []any) result.Result[int32] {
					if len(res) != 1 {
						return result.Err[int32](fmt.Errorf("invalid result when allocating memory for string"))
					}
					ptr, ok := res[0].(int32)
					if !ok {
						return result.Err[int32](fmt.Errorf("invalid result type when allocating memory for string"))
					}
					if memory == nil {
						mod := vm.GetRegisteredModule("env")
						memory = mod.FindMemory("memory")
					}
					return result.Map(
						resultWrap(memory.GetData(uint(ptr), uint(len(b)))),
						func(data []byte) int32 {
							copy(data, b)
							return ptr
						},
					)
				},
			)
		},
	)
}

// assumes value at address `ptr` is a valid AssemblyScript string
// meaning the header value `rtId` is 2
// https://www.assemblyscript.org/runtime.html#header-layout
// https://www.assemblyscript.org/runtime.html#class-layout
func assemblyScriptReadString(memory *wasmedge.Memory, ptr int32) result.Result[string] {
	return result.AndThen(
		result.AndThen(
			resultWrap(memory.GetData(uint(ptr)-4, 4)),
			func(sizeBytes []byte) result.Result[[]byte] {
				// FIXME assuming little endian for now
				size := binary.LittleEndian.Uint32(sizeBytes)
				return resultWrap(memory.GetData(uint(ptr), uint(size)))
			},
		),
		func(b []byte) result.Result[string] {
			// ble, _ := decodeUtf16(b, binary.LittleEndian)
			// fmt.Println("AssemblyScript Go:", b, string(b), ble)
			return result.Map(
				resultWrap(decodeUtf16(b, binary.LittleEndian)),
				func(s string) string {
					size := len(b) / 2
					return s[:size]
				},
			)
		},
	)
}

type dataType uint32

const (
	objectDataType dataType = 0
	bufferDataType dataType = 1
	stringDataType dataType = 2
)

func assemblyScriptTypeOf(memory *wasmedge.Memory, ptr int32) result.Result[dataType] {

	return result.AndThen(
		resultWrap(memory.GetData(uint(ptr)-8, 4)),
		func(dataTypeBytes []byte) result.Result[dataType] {
			// FIXME assuming little endian for now
			DataType := dataType(binary.LittleEndian.Uint32(dataTypeBytes))
			switch DataType {
			case objectDataType:
				// fmt.Fprintln(os.Stderr, "object datatype")
				return result.Ok(objectDataType)
			case bufferDataType:
				// fmt.Fprintln(os.Stderr, "buffer datatype")
				return result.Ok(bufferDataType)
			case stringDataType:
				// fmt.Fprintln(os.Stderr, "string datatype")
				return result.Ok(stringDataType)
			default:
				return result.Err[dataType](fmt.Errorf("unknown assemblyscript data type: rtId=%d", DataType))
			}
		},
	)
}

func parseAllocResult(res []any) result.Result[int32] {
	if len(res) != 1 {
		return result.Err[int32](fmt.Errorf("invalid result when allocating memory for string"))
	}
	ptr, ok := res[0].(int32)
	if !ok {
		return result.Err[int32](fmt.Errorf("invalid result type when allocating memory for string"))
	}
	return result.Ok(ptr)
}

func goAllocString(vm *wasmedge.VM, memory *wasmedge.Memory, t string) result.Result[int32] {
	// mod := vm.GetRegisteredModule("contract")
	b := []byte(t)
	// fmt.Fprintln(os.Stderr, "alloc string", t)
	return result.AndThen(
		result.AndThen(
			resultJoin(
				resultWrap(vm.ExecuteRegistered("contract", "alloc", int32(2*4))),
				resultWrap(vm.ExecuteRegistered("contract", "alloc", int32(len(b)))),
			),
			func(res [][]any) result.Result[[]int32] {
				// fmt.Fprintln(os.Stderr, "allocated string", t)
				return resultJoin(
					parseAllocResult(res[0]),
					parseAllocResult(res[1]),
				)
			},
		),
		func(res []int32) result.Result[int32] {
			// fmt.Fprintln(os.Stderr, "parsed alloc string res", t)
			doublePtr := res[0]
			ptr := res[1]
			if memory == nil {
				// mod := vm.GetRegisteredModule("env")
				// memory = mod.FindMemory("memory")
				mod := vm.GetRegisteredModule("contract")
				memory = mod.FindMemory(mod.ListMemory()[0])
			}
			return result.Map(
				resultJoin(
					result.Map(
						resultWrap(memory.GetData(uint(ptr), uint(len(b)))),
						func(data []byte) int32 {
							// fmt.Fprintln(os.Stderr, "set string data", t)
							copy(data, b)
							return ptr
						},
					),
					result.Map(
						resultWrap(memory.GetData(uint(doublePtr), uint(8))),
						func(data []byte) int32 {
							// fmt.Fprintln(os.Stderr, "set string pointers", t)
							// FIXME assuming little endian for now
							binary.LittleEndian.PutUint32(data[:4], uint32(ptr))
							binary.LittleEndian.PutUint32(data[4:], uint32(len(t)))
							return doublePtr
						},
					),
				),
				func(res []int32) int32 {
					// fmt.Fprintln(os.Stderr, "alloc string complete", t)
					return res[1]
				},
			)
		},
	)
}

func goReadString(memory *wasmedge.Memory, ptr int32) result.Result[string] {
	return result.Map(
		result.AndThen(
			resultWrap(memory.GetData(uint(ptr), 8)),
			func(ptrAndsizeBytes []byte) result.Result[[]byte] {
				ptrBytes := ptrAndsizeBytes[:4]
				sizeBytes := ptrAndsizeBytes[4:]

				// FIXME assuming little endian for now
				size := binary.LittleEndian.Uint32(sizeBytes)
				ptr := binary.LittleEndian.Uint32(ptrBytes)

				memoryBytes, err := memory.GetData(uint(ptr), uint(size))

				return resultWrap(memoryBytes, err)
			},
		),
		func(b []byte) string {
			return string(b)
		},
	)
}

func decodeUtf16(b []byte, order binary.ByteOrder) (string, error) {
	ints := make([]uint16, len(b)/2)
	if err := binary.Read(bytes.NewReader(b), order, &ints); err != nil {
		return "", err
	}
	return string(utf16.Decode(ints)), nil
}

func encodeUtf16(b string, order binary.ByteOrder) ([]byte, error) {
	ints := utf16.Encode([]rune(b))
	buf := new(bytes.Buffer)
	if err := binary.Write(buf, order, &ints); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func readString(runtime wasm_runtime.Runtime, memory *wasmedge.Memory, ptr int32) result.Result[string] {
	return wasm_runtime.Execute(runtime, wasm_runtime.RuntimeAction[result.Result[string]]{
		AssemblyScript: func() result.Result[string] {
			return assemblyScriptReadString(memory, ptr)
		},
		Go: func() result.Result[string] {
			return goReadString(memory, ptr)
		},
	})
}

func allocString(
	runtime wasm_runtime.Runtime,
	vm *wasmedge.VM,
	memory *wasmedge.Memory,
	t string,
) result.Result[int32] {
	return wasm_runtime.Execute(runtime, wasm_runtime.RuntimeAction[result.Result[int32]]{
		AssemblyScript: func() result.Result[int32] {
			return assemblyScriptAllocString(vm, memory, t)
		},
		Go: func() result.Result[int32] {
			return goAllocString(vm, memory, t)
		},
	})
}

func registerImportV2(
	ctx context.Context,
	runtime wasm_runtime.Runtime,
	vm *wasmedge.VM,
	gas *uint,
	modname string,
	funcs []sdkTypes.SdkType,
	retChan chan wasm_types.WasmResultStruct,
	importGm *wasmImportGasMeter,
) *wasmedge.Module {
	mod := wasmedge.NewModule(modname)

	for _, f := range funcs {
		fnType := wasmedge.NewFunctionType(f.Type.Parameters, f.Type.Result)
		defer fnType.Release()
		fn := wasmedge.NewFunction(
			fnType,
			func(data interface{}, callframe *wasmedge.CallingFrame, params []interface{}) ([]interface{}, wasmedge.Result) {
				// fmt.Fprintln(os.Stderr, "fn name:", f.Name)
				memory := callframe.GetMemoryByIndex(0)

				if f.Name == "abort" {
					// abort(msg?: string | null, fileName?: string | null, lineNumber?: i32, columnNumber?: i32)
					msgPtr := params[0].(int32)
					filePtr := params[1].(int32)
					line := params[2].(int32)
					column := params[3].(int32)
					msg := readString(runtime, memory, msgPtr).UnwrapOr("no message")
					file := readString(runtime, memory, filePtr).UnwrapOr("unknown-file")
					errStr := fmt.Sprintf("msg: %s\nfile: %s:%d:%d", msg, file, line, column)

					retChan <- wasm_types.WasmResultStruct{
						Error:     &errStr,
						ErrorCode: contracts.RUNTIME_ABORT,
						Gas:       vm.GetStatistics().GetTotalCost() + importGm.GetGasUsed(),
					}

					return []any{}, wasmedge.Result_Fail
				}

				if f.Name == "revert" {
					msgPtr := params[0].(int32)
					symbolPtr := params[1].(int32)

					msg := readString(runtime, memory, msgPtr).UnwrapOr("no message")
					symbol := readString(runtime, memory, symbolPtr).UnwrapOr("no symbol")

					retChan <- wasm_types.WasmResultStruct{
						Error:     &msg,
						ErrorCode: symbol,
						Gas:       vm.GetStatistics().GetTotalCost() + importGm.GetGasUsed(),
					}

					return []any{}, wasmedge.Result_Fail
				}

				parsed := resultJoin(utils.Map(params, func(arg any) result.Result[any] {
					ptr := arg.(int32)

					assemblyScriptTypeOf(memory, ptr).Inspect(func(dt dataType) {
						//fmt.Fprintln(os.Stderr, "data type:", dt)
					}).InspectErr(func(err error) {
						// fmt.Fprintln(os.Stderr, "err:", err)
					})
					// the following assumes that the argument is a string
					return result.Map(
						readString(runtime, memory, ptr),
						func(str string) any {
							return str
						},
					)
				})...)
				if parsed.IsErr() {
					return []any{}, wasmedge.Result_Fail
				}
				args := parsed.Unwrap()

				// pass current gas usage into the execution context
				eCtx := ctx.Value(wasm_context.WasmExecCtxKey).(wasm_context.ExecContextValue)
				eCtx.SetGasUsage(vm.GetStatistics().GetTotalCost() + importGm.GetGasUsed())
				if eCtx.TxComputeBudgetActive() {
					// A nested call started by this host call gets what is left.
					eCtx.SetInstrUsage(vm.GetStatistics().GetTotalCost())
				}

				res := executeImport(ctx, f.Name, args)

				wasmRes, err := resultToWasmEdgeResult(
					runtime,
					vm,
					memory,
					result.Map(
						result.AndThen(
							res,
							func(pm wasm_types.WasmResultStruct) result.Result[wasm_types.WasmResultStruct] {

								if pm.Error != nil {
									err := errors.New(*pm.Error)

									retChan <- wasm_types.WasmResultStruct{
										Error:     pm.Error,
										ErrorCode: pm.ErrorCode,
										Gas:       vm.GetStatistics().GetTotalCost() + importGm.GetGasUsed() + pm.Gas,
									}
									return result.Err[wasm_types.WasmResultStruct](err)
								}
								return result.Ok(pm)
							},
						),
						func(res wasm_types.WasmResultStruct) string {
							importGm.Consume(res.Gas)
							if uint(res.Gas) > *gas {
								*gas = 0
							} else {
								*gas -= uint(res.Gas)
							}
							// 0.19.0 (row 4): never past what is left of the call tree's
							// instruction budget, which a nested call just drew from.
							lim := *gas
							if bc, ok := ctx.Value(wasm_context.WasmExecCtxKey).(wasm_context.ExecContextValue); ok && bc.TxComputeBudgetActive() {
								if l := bc.InstrLimit(); l < lim {
									lim = l
								}
							}
							vm.GetStatistics().SetCostLimit(lim)
							return res.Result
						},
					),
				)

				if len(f.Type.Result) == 0 {
					return []any{}, err
				}

				return wasmRes, err
			},
			nil,
			f.Cost,
		)
		mod.AddFunction(f.Name, fn)
	}
	if modname == "env" {
		memory := wasmedge.NewMemory(wasmedge.NewMemoryType(wasmedge.NewLimit(1)))
		mod.AddMemory("memory", memory)
	}

	vm.GetExecutor().RegisterImport(vm.GetStore(), mod)
	return mod
}

func executeImport(ctx context.Context, name string, args []any) result.Result[wasm_types.WasmResultStruct] {
	fn, ok := sdk.Resolve(name)
	if !ok {
		return result.Err[wasm_types.WasmResultStruct](fmt.Errorf("vm requested non-existing function: %s", name))
	}
	// fmt.Fprintln(os.Stderr, s.Function, s.Argument, fn)
	res := result.MapOrElse(
		reflect.ValueOf(fn).Call(
			append(
				[]reflect.Value{reflect.ValueOf(ctx)},
				utils.Map(
					args,
					func(arg any) reflect.Value {
						return reflect.ValueOf(arg)
					},
				)...,
			),
		)[0].Interface().(sdk.SdkResult),
		func(err error) *wasm_types.WasmResultStruct {
			// SDK errors should be joined with contracts.ContractOutputError symbol
			// Optionally a 3rd item indicating gas consumed of the failing SDK call
			var joinedErr interface{ Unwrap() []error }
			wasJoined := errors.As(err, &joinedErr)
			if wasJoined {
				unjoined := joinedErr.Unwrap()
				if len(unjoined) > 1 {
					symb := unjoined[0].Error()
					msg := unjoined[1].Error()
					gas := uint(0)
					if len(unjoined) > 2 {
						if g, parseErr := strconv.ParseUint(unjoined[2].Error(), 10, 64); parseErr == nil {
							gas = uint(g)
						}
					}
					return &wasm_types.WasmResultStruct{
						Error:     &msg,
						ErrorCode: symb,
						Gas:       gas,
					}
				}
			}
			str := err.Error()
			return &wasm_types.WasmResultStruct{
				Error:     &str,
				ErrorCode: contracts.UNK_ERROR, // error symbols not joined somewhere if it ever reaches here
			}
		},
		func(res sdk.SdkResultStruct) *wasm_types.WasmResultStruct {
			return &wasm_types.WasmResultStruct{
				Result: res.Result,
				Gas:    res.Gas,
			}
		},
	)
	return result.Ok(*res)
}

func (w *Wasm) Execute(
	ctx context.Context,
	gas uint,
	entrypoint string,
	args string,
	runtime wasm_runtime.Runtime,
) wasm_types.WasmResultStruct {
	// Pentest finding F30: reject vsc.call invocations that target a
	// language-runtime / dispatch-shim export (alloc, _initialize,
	// __new, ...). The unfiltered path let any account spam those
	// for ~3.1M gas per call against every deployed Go contract.
	if isForbiddenEntrypoint(entrypoint) {
		errStr := fmt.Errorf("entrypoint %q is reserved by the runtime", entrypoint).Error()
		return wasm_types.WasmResultStruct{
			Error:     &errStr,
			ErrorCode: contracts.WASM_FUNC_NOT_FND,
			Gas:       0,
		}
	}

	conf := wasmedge.NewConfigure()
	defer conf.Release()
	conf.SetStatisticsCostMeasuring(true)
	conf.SetStatisticsInstructionCounting(true)
	conf.SetStatisticsTimeMeasuring(true)

	vm := wasmedge.NewVMWithConfig(conf)
	// 0.19.0 (row 4): the VM stops at the call tree's remaining instruction
	// budget when that is below the gas the payer's RC bought.
	budgetCtx, _ := ctx.Value(wasm_context.WasmExecCtxKey).(wasm_context.ExecContextValue)
	costLimit := gas
	if budgetCtx != nil && budgetCtx.TxComputeBudgetActive() {
		if l := budgetCtx.InstrLimit(); l < costLimit {
			costLimit = l
		}
	}
	vm.GetStatistics().SetCostLimit(costLimit)
	defer vm.Release()
	defer func() {
		// The caller of a nested call deducts this VM's final cost (row 4).
		if budgetCtx != nil && budgetCtx.TxComputeBudgetActive() {
			budgetCtx.SetInstrUsage(vm.GetStatistics().GetTotalCost())
		}
	}()

	type initResult struct {
		mods []*wasmedge.Module
	}

	strCode := ctx.Value(wasm_context.WasmExecCodeCtxKey).(string)

	code, _ := hex.DecodeString(strCode)

	// 0.19.0 (row 5c): the module passes the pure-Go admission guard before
	// WasmEdge (C++, in the process that holds the TSS shares) parses any of
	// it. The refusal text is one of the guard's fixed reasons, so every node
	// writes the same contract output; below 0.19.0 nothing changes.
	if eCtx, ok := ctx.Value(wasm_context.WasmExecCtxKey).(wasm_context.ExecContextValue); ok && eCtx.WasmAdmissionGuardActive() {
		if gerr := guard.Check(code); gerr != nil {
			errStr := gerr.Error()
			return wasm_types.WasmResultStruct{
				Error:     &errStr,
				ErrorCode: contracts.WASM_GUARD_REFUSED,
				Gas:       vm.GetStatistics().GetTotalCost(),
			}
		}
	}

	retChan := make(chan wasm_types.WasmResultStruct, 1)
	importGm := NewImportGasMeter()

	//Register imports
	mods := make([]*wasmedge.Module, 0)
	// 0.21.0: contracts.info is registered only where the chain has it.
	contractInfo := budgetCtx != nil && budgetCtx.ContractInfoActive()
	mods = append(mods, registerImportV2(ctx, runtime, vm, &gas, "sdk", sdkTypes.Available(contractInfo), retChan, importGm))
	mods = append(mods, registerImportV2(ctx, runtime, vm, &gas, "env", []sdkTypes.SdkType{
		{
			Name: "abort",
			Type: sdkTypes.VmType{
				Parameters: []wasmedge.ValType{
					wasmedge.ValType_I32,
					wasmedge.ValType_I32,
					wasmedge.ValType_I32,
					wasmedge.ValType_I32,
				},
			},
		},
		{
			Name: "revert",
			Type: sdkTypes.VmType{
				Parameters: []wasmedge.ValType{wasmedge.ValType_I32, wasmedge.ValType_I32},
			},
		},
	}, retChan, importGm))

	init := initResult{
		mods: mods,
	}

	defer func() {
		for _, mod := range init.mods {
			modCleanup(mod)
		}
	}()

	// Parsed bytecode is cached by code hash; only the first call to a given
	// contract pays the load/parse cost. Instances are still created per VM.
	// acquire() returns nil only if the entry was evicted mid-lookup, in which
	// case it is reloaded (getOrLoadBytecode skips dead entries).
	var ast *wasmedge.AST
	var bc *cachedBytecode
	var err error
	for attempts := 0; attempts < 8; attempts++ {
		bc, err = getOrLoadBytecode(code)
		if err != nil {
			// Same text as the 0.3.0 build, whose RegisterWasmBuffer fails with the
			// identical loader error: the text lands in the contract output and so in
			// the block, and a different string on upgraded nodes splits a mixed fleet.
			errStr := fmt.Errorf("failed to register wasm buffer: %w", err).Error()
			return wasm_types.WasmResultStruct{
				Error:     &errStr,
				ErrorCode: contracts.WASM_INIT_ERROR,
				Gas:       vm.GetStatistics().GetTotalCost(),
			}
		}
		if ast = bc.acquire(); ast != nil {
			break
		}
	}
	if ast == nil {
		// The cache entry kept being evicted: register from the raw bytes, as the
		// 0.3.0 build always did, rather than fail a call its peers execute.
		err = vm.RegisterWasmBuffer("contract", code)
	} else {
		err = vm.RegisterAST("contract", ast)
		bc.release()
	}

	if err != nil {
		// Same text and gas as the 0.3.0 build's RegisterWasmBuffer (instantiation
		// errors such as "cost limit exceeded" are identical on both paths).
		errStr := fmt.Errorf("failed to register wasm buffer: %w", err).Error()
		return wasm_types.WasmResultStruct{
			Error:     &errStr,
			ErrorCode: contracts.WASM_INIT_ERROR,
			Gas:       vm.GetStatistics().GetTotalCost(),
		}
	}

	wasm_runtime.Execute(runtime, wasm_runtime.RuntimeAction[result.Result[[]any]]{
		Go: func() result.Result[[]any] {
			return resultWrap(vm.ExecuteRegistered("contract", "_initialize"))
		},
	})

	argsAlloc := allocString(runtime, vm, nil, args)

	if argsAlloc.IsErr() {
		errStr := fmt.Errorf("failed to allocate string: %w", argsAlloc.UnwrapErr()).Error()
		return wasm_types.WasmResultStruct{
			Error:     &errStr,
			ErrorCode: errorStrToSymbol(argsAlloc.UnwrapErr().Error()),
			Gas:       vm.GetStatistics().GetTotalCost() + importGm.GetGasUsed(),
		}
	}
	callResult := resultWrap(vm.ExecuteRegistered("contract", entrypoint, argsAlloc.Unwrap()))

	if callResult.IsErr() {
		errStr := callResult.UnwrapErr().Error()
		if len(retChan) > 0 {
			retVal := <-retChan
			return wasm_types.WasmResultStruct{
				Error:     retVal.Error,
				ErrorCode: retVal.ErrorCode,
				Gas:       retVal.Gas,
			}
		}

		return wasm_types.WasmResultStruct{
			Error:     &errStr,
			ErrorCode: errorStrToSymbol(errStr),
			Gas:       vm.GetStatistics().GetTotalCost() + importGm.GetGasUsed(),
		}
	}
	res := callResult.Unwrap()
	if len(res) != 1 {
		errStr := fmt.Errorf("not exactly 1 return value").Error()
		return wasm_types.WasmResultStruct{
			Error:     &errStr,
			ErrorCode: contracts.WASM_RET_ERROR,
			Gas:       vm.GetStatistics().GetTotalCost() + importGm.GetGasUsed(),
		}
	}

	var resultStr result.Result[string]
	switch v := res[0].(type) {
	case int32:
		mod := vm.GetRegisteredModule("contract")
		memoryList := mod.ListMemory()
		if len(memoryList) == 0 {
			mod = vm.GetRegisteredModule("env")
			memoryList = []string{"memory"}
		}
		memory := mod.FindMemory(memoryList[0])
		resultStr = readString(runtime, memory, v)
	}

	totalGasCost := vm.GetStatistics().GetTotalCost() + importGm.GetGasUsed()

	return wasm_types.WasmResultStruct{
		Error:  nil,
		Result: resultStr.Unwrap(),
		Gas:    totalGasCost,
	}
}

// Gas meter for wasm imports (i.e. SDK)
type wasmImportGasMeter struct {
	gasUsed uint
}

func NewImportGasMeter() *wasmImportGasMeter {
	return &wasmImportGasMeter{gasUsed: 0}
}

func (gm *wasmImportGasMeter) Consume(gas uint) {
	gm.gasUsed += gas
}

func (gm *wasmImportGasMeter) GetGasUsed() uint {
	return gm.gasUsed
}

var ErrResultTypeCast = fmt.Errorf("type cast")

func resultWrapTypeCast[T any](val any) result.Result[T] {
	res, ok := val.(T)
	if !ok {
		return result.Err[T](ErrResultTypeCast)
	}
	return result.Ok(res)
}

func resultWrap[T any](res T, err error) result.Result[T] {
	if err != nil {
		return result.Err[T](err)
	}
	return result.Ok(res)
}

func resultJoin[T any](results ...result.Result[T]) (res result.Result[[]T]) {
	for _, r := range results {
		if r.IsOk() {
			res = result.Ok(append(res.Unwrap(), r.Unwrap()))
		} else {
			return result.Map(r, func(T) []T {
				return nil
			})
		}
	}
	return res
}

// parse any error thrown without return channels received into error symbol
func errorStrToSymbol(err string) contracts.ContractOutputError {
	if err == "wasm function not found" {
		return contracts.WASM_FUNC_NOT_FND
	} else if err == "cost limit exceeded" {
		return contracts.GAS_LIMIT_HIT
	} else {
		return contracts.RUNTIME_ERROR
	}
}
