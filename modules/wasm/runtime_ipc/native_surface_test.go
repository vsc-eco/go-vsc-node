package wasm_runtime

import (
	"os"
	"regexp"
	"testing"
)

// NATIVE surface tripwire (master rows 5 / 5c, H1 + NATIVE-P2P-KEYSHARE-REACH-1).
//
// WasmEdge 0.13.4 runs inside the key-holding node process. Its known memory
// bug CVE-2025-69261 (GHSA-89fm-8mr7-gg4m: MemoryInstance::getSpan truncates
// sizeof(T)*Count to 32 bits before the bounds check) is reachable only
// through WASI host calls (the advisory's PoC is wasi poll_oneoff). Magi
// registers no WASI: the VM gets exactly the "sdk" and "env" import modules,
// whose host functions read guest memory through Memory.GetData(offset, len)
// with a 32-bit offset+length bound check. This test fails the build the day
// someone registers WASI or another host module, so that change is made on
// purpose, with the VM upgraded first (fix: WasmEdge >= 0.16.0-alpha.3 or the
// 37cc9fa1 patch) and the native-surface gate re-run.
func TestNoWasiAndOnlySdkEnvImports(t *testing.T) {
	src, err := os.ReadFile("wasm.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []*regexp.Regexp{
		regexp.MustCompile(`(?i)wasi`),
		regexp.MustCompile(`HostRegistration`),
		regexp.MustCompile(`NewWasiModule|InitWasi|WasiModule`),
	} {
		// The only allowed mention is in comments of forbidden_entrypoint.go,
		// which is a different file; wasm.go must not mention WASI at all.
		if loc := bad.FindIndex(src); loc != nil {
			t.Fatalf("wasm.go mentions %q at byte %d: registering WASI (or a host registration) re-opens CVE-2025-69261 on WasmEdge 0.13.4", src[loc[0]:loc[1]], loc[0])
		}
	}
	re := regexp.MustCompile(`registerImportV2\([^,]+,[^,]+,[^,]+,[^,]+,\s*"([^"]+)"`)
	mods := map[string]bool{}
	for _, m := range re.FindAllSubmatch(src, -1) {
		mods[string(m[1])] = true
	}
	if len(mods) != 2 || !mods["sdk"] || !mods["env"] {
		t.Fatalf("import modules registered = %v, want exactly sdk and env", mods)
	}
}
