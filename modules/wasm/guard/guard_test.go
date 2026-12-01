package guard

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// --- tiny wasm encoder for hand-built modules ---

func leb(n uint64) []byte {
	var out []byte
	for {
		b := byte(n & 0x7f)
		n >>= 7
		if n != 0 {
			out = append(out, b|0x80)
			continue
		}
		return append(out, b)
	}
}

func sec(id byte, payload ...[]byte) []byte {
	p := bytes.Join(payload, nil)
	return append(append([]byte{id}, leb(uint64(len(p)))...), p...)
}

func vec(items ...[]byte) []byte {
	return append(leb(uint64(len(items))), bytes.Join(items, nil)...)
}

func str(s string) []byte { return append(leb(uint64(len(s))), s...) }

func module(sections ...[]byte) []byte {
	return append([]byte("\x00asm\x01\x00\x00\x00"), bytes.Join(sections, nil)...)
}

// fn builds a module with one function of type params->results whose body
// (without the trailing end) is given; extra sections go before the code.
func fn(results []byte, body []byte, extra ...[]byte) []byte {
	typ := sec(1, vec(append([]byte{0x60, 0x00}, vec(bytesToItems(results)...)...)))
	funcs := sec(3, vec([]byte{0x00}))
	b := append([]byte{0x00}, body...) // no locals
	b = append(b, 0x0b)
	code := sec(10, vec(append(leb(uint64(len(b))), b...)))
	all := [][]byte{typ}
	all = append(all, extra...)
	all = append(all, funcs)
	// memory (5) must come after function (3) and before code (10)
	return module(append(reorder(all), code)...)
}

func bytesToItems(b []byte) [][]byte {
	out := make([][]byte, len(b))
	for i := range b {
		out[i] = []byte{b[i]}
	}
	return out
}

// reorder sorts sections by id (all ids used here are distinct and in 1..9).
func reorder(s [][]byte) [][]byte {
	out := append([][]byte(nil), s...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j][0] < out[i][0] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

const i32 = 0x7f

var mem1 = sec(5, vec([]byte{0x00, 0x01})) // one memory, 1 page, no max

func reason(t *testing.T, code []byte) string {
	t.Helper()
	err := Check(code)
	if err == nil {
		return ""
	}
	r, ok := err.(*Refused)
	if !ok {
		t.Fatalf("Check returned %T, want *Refused", err)
	}
	return r.Reason
}

func TestAdmitsWhatMainnetUses(t *testing.T) {
	cases := map[string][]byte{
		"empty module":   module(),
		"sign-extension": fn([]byte{i32}, []byte{0x41, 0x01, 0xc0}),                          // i32.extend8_s
		"trunc_sat":      fn([]byte{i32}, []byte{0x43, 0, 0, 0, 0, 0xfc, 0x00}),              // i32.trunc_sat_f32_s
		"bulk memory":    fn(nil, []byte{0x41, 0, 0x41, 0, 0x41, 0, 0xfc, 0x0a, 0, 0}, mem1), // memory.copy
		"sdk import":     module(sec(1, vec([]byte{0x60, 0, 0})), sec(2, vec(append(append(str("sdk"), str("console.log")...), 0x00, 0x00)))),
		"env memory":     module(sec(2, vec(append(append(str("env"), str("memory")...), 0x02, 0x00, 0x01)))),
	}
	for name, code := range cases {
		if r := reason(t, code); r != "" {
			t.Errorf("%s: refused (%s), want admitted", name, r)
		}
	}
}

func TestRefuses(t *testing.T) {
	v128 := append([]byte{0xfd, 0x0c}, make([]byte, 16)...)
	big := make([]byte, MaxCodeBodyBytes+10)
	cases := []struct {
		name, want string
		code       []byte
	}{
		{"garbage", ReasonNotWasm, []byte("hello world, not wasm")},
		{"wrong version", ReasonNotWasm, []byte("\x00asm\x02\x00\x00\x00")},
		{"truncated section", ReasonMalformed, append(module(), 0x01, 0x10, 0x00)},
		{"unknown section id", ReasonMalformed, module(sec(42, []byte{0}))},
		{"SIMD", ReasonInstruction, fn(nil, append(v128, 0x1a))},
		{"multi-value", ReasonType, fn([]byte{i32, i32}, []byte{0x41, 1, 0x41, 2})},
		{"reference types", ReasonInstruction, fn(nil, []byte{0xd0, 0x70, 0x1a})},
		{"atomics", ReasonInstruction, fn(nil, []byte{0xfe, 0x03, 0x00})},
		{"tail call", ReasonInstruction, fn(nil, []byte{0x12, 0x00})},
		{"type mismatch (validator)", ReasonValidator, fn([]byte{i32}, []byte{0x42, 0x01})},
		// fuzz 11-30: 79 bytes declaring 2^28 element indices made wazero allocate 6.3 GB.
		{"element count bomb", "limit exceeded: element segments", []byte("\x00asm\x01\x00\x00\x00\t\a0\x01\x00\xff\xff\xff\x7f")},
		{"br_table count bomb", ReasonMalformed, fn(nil, []byte{0x0e, 0xff, 0xff, 0xff, 0x7f})},
		{"param count bomb", ReasonType, module(sec(1, vec([]byte{0x60, 0xff, 0xff, 0xff, 0x7f})))},
		{"shared memory (threads)", ReasonMemory, module(sec(5, vec([]byte{0x03, 0x01, 0x01})))},
		{"memory64", ReasonMemory, module(sec(5, vec([]byte{0x04, 0x01})))},
		{"two memories", ReasonMemory, module(sec(5, vec([]byte{0x00, 0x01}, []byte{0x00, 0x01})))},
		{"memory import plus memory", ReasonMemory, module(sec(2, vec(append(append(str("env"), str("memory")...), 0x02, 0x00, 0x01))), sec(5, vec([]byte{0x00, 0x01})))},
		{"memory too big", "limit exceeded: memory pages", module(sec(5, vec(append([]byte{0x00}, leb(MaxMemoryInitialPages+1)...))))},
		{"wasi import", ReasonImport, module(sec(1, vec([]byte{0x60, 0, 0})), sec(2, vec(append(append(str("wasi_snapshot_preview1"), str("fd_write")...), 0x00, 0x00))))},
		{"table import", ReasonImport, module(sec(2, vec(append(append(str("env"), str("table")...), 0x01, 0x70, 0x00, 0x01))))},
		{"global import", ReasonImport, module(sec(2, vec(append(append(str("env"), str("g")...), 0x03, i32, 0x00))))},
		{"sdk memory", ReasonImport, module(sec(2, vec(append(append(str("sdk"), str("memory")...), 0x02, 0x00, 0x01))))},
		{"two tables", "limit exceeded: tables", module(sec(4, vec([]byte{0x70, 0x00, 0x01}, []byte{0x70, 0x00, 0x01})))},
		{"table too big", "limit exceeded: table size", module(sec(4, vec(append([]byte{0x70, 0x00}, leb(MaxTableElems+1)...))))},
		{"custom section too big", "limit exceeded: custom sections", module(sec(0, str("x"), make([]byte, MaxCustomBytes)))},
		{"function body too big", "limit exceeded: function body", module(sec(1, vec([]byte{0x60, 0, 0})), sec(3, vec([]byte{0})), sec(10, vec(append(leb(uint64(len(big))), big...))))},
		{"too many locals", "limit exceeded: locals", module(sec(1, vec([]byte{0x60, 0, 0})), sec(3, vec([]byte{0})), sec(10, vec(func() []byte {
			b := append(vec(append(leb(MaxLocalsPerFunc+1), i32)), 0x0b)
			return append(leb(uint64(len(b))), b...)
		}())))},
		{"module too big", "limit exceeded: module size", append(module(), make([]byte, MaxModuleBytes)...)},
	}
	for _, c := range cases {
		if got := reason(t, c.code); got != c.want {
			t.Errorf("%s: reason %q, want %q", c.name, got, c.want)
		}
	}
}

// Same bytes, same verdict text, fresh or cached.
func TestVerdictIsDeterministic(t *testing.T) {
	code := fn(nil, append(append([]byte{0xfd, 0x0c}, make([]byte, 16)...), 0x1a))
	a := Check(code)
	b := Check(code)
	if a == nil || b == nil || a.Error() != b.Error() || check(code) != a.(*Refused).Reason {
		t.Fatalf("verdicts differ: %v / %v / %q", a, b, check(code))
	}
	if !strings.HasPrefix(a.Error(), "wasm admission refused: ") {
		t.Fatalf("unexpected text %q", a.Error())
	}
}

// TestMainnetCorpus runs the guard on every contract code live or queued on
// mainnet. Set MAGI_GUARD_CORPUS to the directory of CID-named modules
// (/mnt/o/MAGI-FULL-AUDIT-2026-11/GUARD-0.19/mainnet-code). Every file that
// starts with the wasm magic must be admitted.
func TestMainnetCorpus(t *testing.T) {
	dir := os.Getenv("MAGI_GUARD_CORPUS")
	if dir == "" {
		t.Skip("MAGI_GUARD_CORPUS not set (corpus binaries are not committed)")
	}
	files, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no corpus files in %s", dir)
	}
	admitted, notWasm := 0, 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		r := reason(t, b)
		switch {
		case !bytes.HasPrefix(b, []byte("\x00asm")):
			if r != ReasonNotWasm {
				t.Errorf("%s: not wasm but reason %q", filepath.Base(f), r)
			}
			notWasm++
		case r != "":
			t.Errorf("%s: REFUSED a mainnet module: %s", filepath.Base(f), r)
		default:
			admitted++
		}
	}
	t.Logf("corpus %d files: %d admitted, %d not wasm", len(files), admitted, notWasm)
}

func FuzzCheck(f *testing.F) {
	f.Add(module())
	f.Add(fn([]byte{i32}, []byte{0x41, 0x01, 0xc0}))
	f.Add(fn(nil, []byte{0x41, 0, 0x41, 0, 0x41, 0, 0xfc, 0x0a, 0, 0}, mem1))
	f.Add([]byte("\x00asm\x01\x00\x00\x00\x0a\xff\xff\xff\xff\x0f"))
	f.Fuzz(func(t *testing.T, b []byte) {
		r1 := check(b)
		r2 := check(b)
		if r1 != r2 {
			t.Fatalf("non-deterministic: %q vs %q", r1, r2)
		}
	})
}
