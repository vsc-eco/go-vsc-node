// Package guard is the consensus 0.19.0 wasm admission check (row 5c,
// NATIVE-P2P-KEYSHARE-REACH-1).
//
// A contract's code is attacker-chosen: anyone can deploy a module for the
// contract fee, and every node then hands it to WasmEdge 0.13.4 (C++) inside
// the process that holds the TSS key shares and the BLS key. Check runs first,
// in pure Go, and admits only what Magi's compilers emit:
//
//   - a structural pass with hard size limits (each about five times the
//     largest value among the 95 codes live or queued on mainnet, 11-30);
//   - imports only from the host modules "sdk" and "env": functions, plus a
//     memory from "env" (AssemblyScript imports env.memory). Names are not
//     checked here: an unknown name already fails instantiation, as today;
//   - one memory at most, never shared or 64-bit; one table at most;
//   - validation by wazero (pure Go) with only the core features mainnet
//     contracts use: MVP, mutable globals, sign-extension, non-trapping
//     float-to-int and bulk memory. SIMD, threads/atomics, reference types,
//     multi-value, tail calls, exceptions and every later proposal are refused.
//
// The verdict is a pure function of the code bytes and of this package (and
// its pinned wazero version), so every node reaches the same one. A refusal's
// text is one of the fixed reasons below and never carries a wazero error
// message, which could change between wazero versions: the text lands in the
// contract output and so in the block. Changing a limit, the feature set or
// the wazero version changes which calls fail, so it needs a new consensus
// line.
package guard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"vsc-node/lib/lru"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// Limits. Mainnet maxima (11-30) in brackets.
const (
	MaxModuleBytes        = 4 << 20   // [832,308, BTC bridge]
	MaxTypes              = 1_000     // [95]
	MaxImports            = 1_000     // [~40]
	MaxFunctions          = 10_000    // [1,235]
	MaxTables             = 1         // [1]
	MaxTableElems         = 10_000    // [216]
	MaxMemories           = 1         // [1]
	MaxMemoryInitialPages = 256       // [5] (16 MiB; growth stays bounded by the runtime)
	MaxGlobals            = 1_000     // [38]
	MaxExports            = 1_000     // [79]
	MaxElemSegments       = 1_000     // [1]
	MaxDataSegments       = 5_000     // [497]
	MaxDataBytes          = 4 << 20   // [194,299]
	MaxCodeBodyBytes      = 512 << 10 // [58,516]
	MaxLocalsPerFunc      = 50_000    // [1,544]
	MaxCustomBytes        = 1 << 20   // [71,198]
)

// AllowedFeatures is the wasm core feature set a module may use.
const AllowedFeatures = api.CoreFeaturesV1 | // MVP + mutable globals
	api.CoreFeatureSignExtensionOps |
	api.CoreFeatureNonTrappingFloatToIntConversion |
	api.CoreFeatureBulkMemoryOperations

// Refusal reasons. Fixed strings: they reach the block.
const (
	ReasonNotWasm   = "not a wasm module"
	ReasonMalformed = "malformed module"
	ReasonImport    = "import not admitted"
	ReasonMemory    = "memory not admitted"
	ReasonTable     = "table not admitted"
	ReasonValidator = "module not admitted by the validator"
)

// Refused is the error Check returns for a module it does not admit.
type Refused struct{ Reason string }

func (r *Refused) Error() string { return "wasm admission refused: " + r.Reason }

// verdicts caches the reason per code hash ("" = admitted). A module is checked
// once per process until evicted.
var verdicts = lru.New[string, string](4096)

// Check admits or refuses a contract module. nil = admitted.
func Check(code []byte) error {
	sum := sha256.Sum256(code)
	key := hex.EncodeToString(sum[:])
	if reason, ok := verdicts.Get(key); ok {
		if reason == "" {
			return nil
		}
		return &Refused{reason}
	}
	reason := check(code)
	verdicts.Put(key, reason)
	if reason == "" {
		return nil
	}
	return &Refused{reason}
}

func check(code []byte) string {
	if len(code) > MaxModuleBytes {
		return "limit exceeded: module size"
	}
	if r := structure(code); r != "" {
		return r
	}
	return validate(code)
}

func validate(code []byte) (reason string) {
	defer func() {
		if recover() != nil {
			reason = ReasonValidator
		}
	}()
	ctx := context.Background()
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigInterpreter().WithCoreFeatures(AllowedFeatures))
	defer rt.Close(ctx)
	cm, err := rt.CompileModule(ctx, code)
	if err != nil {
		return ReasonValidator
	}
	_ = cm.Close(ctx)
	return ""
}

// reader is a bounds-checked cursor; any overrun sets bad.
type reader struct {
	b   []byte
	i   int
	bad bool
}

func (r *reader) byte1() byte {
	if r.bad || r.i >= len(r.b) {
		r.bad = true
		return 0
	}
	x := r.b[r.i]
	r.i++
	return x
}

func (r *reader) u32() uint64 {
	var v uint64
	for shift := uint(0); ; shift += 7 {
		if shift > 28 {
			r.bad = true
			return 0
		}
		x := r.byte1()
		if r.bad {
			return 0
		}
		v |= uint64(x&0x7f) << shift
		if x < 0x80 {
			return v
		}
	}
}

func (r *reader) skip(n uint64) {
	if r.bad || n > uint64(len(r.b)-r.i) {
		r.bad = true
		return
	}
	r.i += int(n)
}

func (r *reader) name() string {
	n := r.u32()
	if r.bad || n > uint64(len(r.b)-r.i) {
		r.bad = true
		return ""
	}
	s := string(r.b[r.i : r.i+int(n)])
	r.i += int(n)
	return s
}

// limits reads a limits/flags pair and returns flags and the initial size.
func (r *reader) limits() (byte, uint64) {
	flags := r.byte1()
	min := r.u32()
	if flags&1 == 1 {
		r.u32()
	}
	return flags, min
}

// structure decodes the whole module: every section, every vector, every
// instruction. Every vector length is bounded by the bytes left in its
// enclosing section (each element takes at least one byte), so no later decoder
// is ever handed a declared count larger than the data behind it (a 79-byte
// element section declaring 2^28 entries made wazero allocate 6.3 GB before this
// rule: fuzz 11-30). Instructions outside AllowedFeatures are refused here by
// opcode; wazero then only type-checks a module whose sizes are already bounded.
func structure(code []byte) string {
	if len(code) < 8 || string(code[:4]) != "\x00asm" || code[4] != 1 || code[5] != 0 || code[6] != 0 || code[7] != 0 {
		return ReasonNotWasm
	}
	d := &decoder{}
	r := &reader{b: code, i: 8}
	for r.i < len(r.b) {
		id := r.byte1()
		size := r.u32()
		if r.bad || size > uint64(len(r.b)-r.i) {
			return ReasonMalformed
		}
		s := &reader{b: r.b[r.i : r.i+int(size)]}
		r.i += int(size)
		if reason := d.section(id, size, s); reason != "" {
			return reason
		}
		if s.bad || s.i != len(s.b) {
			return ReasonMalformed
		}
		if d.mems > MaxMemories {
			return ReasonMemory
		}
	}
	if r.bad {
		return ReasonMalformed
	}
	return ""
}

const (
	ReasonType        = "type not admitted"
	ReasonInstruction = "instruction not admitted"
	ReasonSegment     = "segment not admitted"
)

type decoder struct {
	custom, mems, tables uint64
}

// count reads a vector length and refuses one larger than the bytes left or
// than max.
func (r *reader) count(max uint64) (uint64, bool) {
	n := r.u32()
	if r.bad || n > uint64(len(r.b)-r.i) || n > max {
		r.bad = true
		return 0, false
	}
	return n, true
}

// sleb skips a signed LEB128 of at most maxBytes bytes.
func (r *reader) sleb(maxBytes int) {
	for k := 0; k < maxBytes; k++ {
		x := r.byte1()
		if r.bad || x < 0x80 {
			return
		}
	}
	r.bad = true
}

func numType(t byte) bool { return t == 0x7f || t == 0x7e || t == 0x7d || t == 0x7c }

// constExpr reads an MVP constant expression up to its end.
func (r *reader) constExpr() string {
	switch r.byte1() {
	case 0x41:
		r.sleb(5)
	case 0x42:
		r.sleb(10)
	case 0x43:
		r.skip(4)
	case 0x44:
		r.skip(8)
	case 0x23:
		r.u32()
	default:
		return ReasonInstruction
	}
	if r.byte1() != 0x0b {
		return ReasonInstruction
	}
	return ""
}

func (d *decoder) section(id byte, size uint64, s *reader) string {
	switch id {
	case 0: // custom: name + opaque bytes
		d.custom += size
		if d.custom > MaxCustomBytes {
			return "limit exceeded: custom sections"
		}
		s.name()
		s.i = len(s.b)
	case 1: // type
		n, ok := s.count(MaxTypes)
		if !ok {
			return "limit exceeded: types"
		}
		for k := uint64(0); k < n && !s.bad; k++ {
			if s.byte1() != 0x60 {
				return ReasonType
			}
			np, _ := s.count(uint64(len(s.b)))
			for j := uint64(0); j < np && !s.bad; j++ {
				if !numType(s.byte1()) {
					return ReasonType
				}
			}
			nr, _ := s.count(1) // multi-value is not admitted
			if s.bad {
				return ReasonType
			}
			for j := uint64(0); j < nr; j++ {
				if !numType(s.byte1()) {
					return ReasonType
				}
			}
		}
	case 2: // import
		n, ok := s.count(MaxImports)
		if !ok {
			return "limit exceeded: imports"
		}
		for k := uint64(0); k < n && !s.bad; k++ {
			mod := s.name()
			s.name()
			kind := s.byte1()
			switch {
			case kind == 0 && (mod == "sdk" || mod == "env"):
				s.u32()
			case kind == 2 && mod == "env":
				d.mems++
				flags, min := s.limits()
				if flags > 1 {
					return ReasonMemory
				}
				if min > MaxMemoryInitialPages {
					return "limit exceeded: memory pages"
				}
			default:
				return ReasonImport
			}
		}
	case 3: // function
		n, ok := s.count(MaxFunctions)
		if !ok {
			return "limit exceeded: functions"
		}
		for k := uint64(0); k < n && !s.bad; k++ {
			s.u32()
		}
	case 4: // table
		n, ok := s.count(MaxTables)
		if !ok {
			return "limit exceeded: tables"
		}
		d.tables += n
		if d.tables > MaxTables {
			return "limit exceeded: tables"
		}
		for k := uint64(0); k < n && !s.bad; k++ {
			if s.byte1() != 0x70 { // funcref only; externref is reference types
				return ReasonTable
			}
			flags, min := s.limits()
			if flags > 1 {
				return ReasonTable
			}
			if min > MaxTableElems {
				return "limit exceeded: table size"
			}
		}
	case 5: // memory
		n, ok := s.count(MaxMemories)
		if !ok {
			return ReasonMemory
		}
		d.mems += n
		for k := uint64(0); k < n && !s.bad; k++ {
			flags, min := s.limits()
			if flags > 1 {
				return ReasonMemory
			}
			if min > MaxMemoryInitialPages {
				return "limit exceeded: memory pages"
			}
		}
	case 6: // global
		n, ok := s.count(MaxGlobals)
		if !ok {
			return "limit exceeded: globals"
		}
		for k := uint64(0); k < n && !s.bad; k++ {
			if !numType(s.byte1()) {
				return ReasonType
			}
			if m := s.byte1(); m > 1 {
				return ReasonType
			}
			if r := s.constExpr(); r != "" {
				return r
			}
		}
	case 7: // export
		n, ok := s.count(MaxExports)
		if !ok {
			return "limit exceeded: exports"
		}
		for k := uint64(0); k < n && !s.bad; k++ {
			s.name()
			if s.byte1() > 3 {
				return ReasonMalformed
			}
			s.u32()
		}
	case 8: // start
		s.u32()
	case 9: // element: funcref index vectors only (flags 0, 1, 2)
		n, ok := s.count(MaxElemSegments)
		if !ok {
			return "limit exceeded: element segments"
		}
		var total uint64
		for k := uint64(0); k < n && !s.bad; k++ {
			flags := s.u32()
			switch flags {
			case 0:
				if r := s.constExpr(); r != "" {
					return r
				}
			case 1:
				if s.byte1() != 0x00 {
					return ReasonSegment
				}
			case 2:
				s.u32()
				if r := s.constExpr(); r != "" {
					return r
				}
				if s.byte1() != 0x00 {
					return ReasonSegment
				}
			default:
				return ReasonSegment
			}
			m, ok := s.count(MaxTableElems)
			if !ok {
				return "limit exceeded: table size"
			}
			total += m
			if total > MaxTableElems {
				return "limit exceeded: table size"
			}
			for j := uint64(0); j < m && !s.bad; j++ {
				s.u32()
			}
		}
	case 10: // code
		n, ok := s.count(MaxFunctions)
		if !ok {
			return "limit exceeded: functions"
		}
		for k := uint64(0); k < n && !s.bad; k++ {
			bs := s.u32()
			if bs > MaxCodeBodyBytes {
				return "limit exceeded: function body"
			}
			if s.bad || bs > uint64(len(s.b)-s.i) {
				return ReasonMalformed
			}
			body := &reader{b: s.b[s.i : s.i+int(bs)]}
			s.i += int(bs)
			if r := body.function(); r != "" {
				return r
			}
		}
	case 11: // data
		if size > MaxDataBytes {
			return "limit exceeded: data"
		}
		n, ok := s.count(MaxDataSegments)
		if !ok {
			return "limit exceeded: data segments"
		}
		for k := uint64(0); k < n && !s.bad; k++ {
			switch s.u32() {
			case 0:
				if r := s.constExpr(); r != "" {
					return r
				}
			case 1:
			case 2:
				s.u32()
				if r := s.constExpr(); r != "" {
					return r
				}
			default:
				return ReasonSegment
			}
			m, _ := s.count(uint64(len(s.b)))
			s.skip(m)
		}
	case 12: // data count
		s.u32()
	default: // tag (13, exceptions) and anything unknown
		return ReasonMalformed
	}
	return ""
}

// function decodes one code body: local declarations, then instructions up to
// the body's end. Only MVP, sign-extension, non-trapping float-to-int and bulk
// memory instructions are admitted.
func (r *reader) function() string {
	decls, ok := r.count(uint64(len(r.b)))
	if !ok {
		return ReasonMalformed
	}
	var locals uint64
	for d := uint64(0); d < decls && !r.bad; d++ {
		locals += r.u32()
		if !numType(r.byte1()) {
			return ReasonType
		}
		if locals > MaxLocalsPerFunc {
			return "limit exceeded: locals"
		}
	}
	for !r.bad && r.i < len(r.b) {
		op := r.byte1()
		switch {
		case op <= 0x01, op == 0x05, op == 0x0b, op == 0x0f, op == 0x1a, op == 0x1b,
			op >= 0x45 && op <= 0xc4:
			// no immediate
		case op >= 0x02 && op <= 0x04: // block, loop, if: empty or one value type
			bt := r.byte1()
			if bt != 0x40 && !numType(bt) {
				return ReasonInstruction
			}
		case op == 0x0c, op == 0x0d, op == 0x10, op >= 0x20 && op <= 0x24:
			r.u32()
		case op == 0x0e: // br_table
			m, ok := r.count(uint64(len(r.b)))
			if !ok {
				return ReasonMalformed
			}
			for j := uint64(0); j <= m && !r.bad; j++ {
				r.u32()
			}
		case op == 0x11: // call_indirect typeidx table
			r.u32()
			if r.byte1() != 0x00 {
				return ReasonInstruction
			}
		case op >= 0x28 && op <= 0x3e: // memarg
			r.u32()
			r.u32()
		case op == 0x3f, op == 0x40:
			if r.byte1() != 0x00 {
				return ReasonInstruction
			}
		case op == 0x41:
			r.sleb(5)
		case op == 0x42:
			r.sleb(10)
		case op == 0x43:
			r.skip(4)
		case op == 0x44:
			r.skip(8)
		case op == 0xfc:
			switch sub := r.u32(); {
			case sub <= 7: // trunc_sat
			case sub == 8: // memory.init
				r.u32()
				if r.byte1() != 0x00 {
					return ReasonInstruction
				}
			case sub == 9, sub == 13: // data.drop, elem.drop
				r.u32()
			case sub == 10: // memory.copy
				if r.byte1() != 0x00 || r.byte1() != 0x00 {
					return ReasonInstruction
				}
			case sub == 11: // memory.fill
				if r.byte1() != 0x00 {
					return ReasonInstruction
				}
			case sub == 12, sub == 14: // table.init, table.copy
				r.u32()
				r.u32()
			default:
				return ReasonInstruction
			}
		default: // SIMD 0xfd, atomics 0xfe, exceptions, tail calls, reference types, ...
			return ReasonInstruction
		}
	}
	if r.bad {
		return ReasonMalformed
	}
	return ""
}
