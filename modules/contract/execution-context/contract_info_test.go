package contract_execution_context_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"vsc-node/lib/test_utils"
	"vsc-node/modules/common/params"
	contract_execution_context "vsc-node/modules/contract/execution-context"
	contract_session "vsc-node/modules/contract/session"
	"vsc-node/modules/db/vsc/contracts"
	pendulumwasm "vsc-node/modules/incentive-pendulum/wasm"
	wasm_context "vsc-node/modules/wasm/context"
	wasm_runtime "vsc-node/modules/wasm/runtime"

	"go.mongodb.org/mongo-driver/mongo"
)

// contracts.info (0.21.0) is what the router and the HE list contract judge a
// stranger's contract by, so these tests are the ways a stranger would try to
// look approved. They run on versionStore, an in-memory copy of the contracts
// collection's rules, and once more on a real MongoDB
// (contract_info_mongo_test.go), which is what keeps the copy honest.

const infoTimelock = 50

type versionStore struct {
	*test_utils.MockContractDb
	rows  []contracts.Contract
	reads int
	// failNext makes that many reads fail like a database that is down.
	failNext int
}

func (s *versionStore) down() bool {
	s.reads++
	if s.failNext > 0 {
		s.failNext--
		return true
	}
	return false
}

func (s *versionStore) RegisterContract(id string, c contracts.Contract) {
	c.Id = id
	c.ActivationHeight = max(c.ActivationHeight, c.CreationHeight)
	for i, r := range s.rows {
		if r.Id == id && r.CreationHeight == c.CreationHeight {
			// $set of the update's fields: a cancel mark stays.
			c.Cancelled, c.CancelledHeight = r.Cancelled, r.CancelledHeight
			s.rows[i] = c
			return
		}
	}
	s.rows = append(s.rows, c)
}

func (s *versionStore) CancelPendingUpdate(id string, head, at uint64, tx string, _ *string) (int, error) {
	n := 0
	for i := range s.rows {
		if r := &s.rows[i]; r.Id == id && r.ActivationHeight > head && !r.Cancelled {
			r.Cancelled, r.CancelledHeight, n = true, at, n+1
		}
	}
	return n, nil
}

func (s *versionStore) ContractById(id string, height uint64) (contracts.Contract, error) {
	if s.down() {
		return contracts.Contract{}, errors.New("connection refused")
	}
	best := -1
	for i, r := range s.rows {
		if r.Id != id || r.Cancelled || r.ActivationHeight > height {
			continue
		}
		if best < 0 || r.ActivationHeight > s.rows[best].ActivationHeight ||
			r.ActivationHeight == s.rows[best].ActivationHeight && r.CreationHeight > s.rows[best].CreationHeight {
			best = i
		}
	}
	if best < 0 {
		return contracts.Contract{}, mongo.ErrNoDocuments
	}
	return s.rows[best], nil
}

func (s *versionStore) ContractHistory(id string, height uint64, limit int) ([]contracts.ContractVersion, error) {
	if s.down() {
		return nil, errors.New("connection refused")
	}
	var out []contracts.ContractVersion
	for _, r := range s.rows {
		if r.Id == id && r.CreationHeight <= height {
			out = append(out, contracts.ContractVersion{Code: r.Code, Runtime: r.Runtime, CreationHeight: r.CreationHeight,
				ActivationHeight: r.ActivationHeight, Cancelled: r.Cancelled, CancelledHeight: r.CancelledHeight})
		}
	}
	slices.SortFunc(out, func(a, b contracts.ContractVersion) int { return int(a.CreationHeight) - int(b.CreationHeight) })
	return out[:min(len(out), limit)], nil
}

// infoStore is what a scenario needs of the collection.
type infoStore interface {
	RegisterContract(string, contracts.Contract)
	CancelPendingUpdate(string, uint64, uint64, string, *string) (int, error)
	ContractById(string, uint64) (contracts.Contract, error)
	ContractHistory(string, uint64, int) ([]contracts.ContractVersion, error)
}

type infoAnswer struct {
	Owner     string   `json:"owner"`
	Build     string   `json:"build"`
	AllBuilds []string `json:"all_builds"`
	Queued    bool     `json:"queued"`
	FeeGate   bool     `json:"fee_gate"`
	AllFeeOk  bool     `json:"all_fee_ok"`
}

const goodCode, badCode = "bafkGood", "bafkBad"

// infoContext runs as a contract at height, with goodCode under "go" (and
// extra) approved and the id vsc1Listed on the pool list.
func infoContext(db contracts.Contracts, height uint64, gate bool, extra ...string) (contract_execution_context.ContractExecutionContext, *contract_session.CallSession) {
	cfg := pendulumwasm.DefaultConfig()
	cfg.PoolBuildsAt = func(uint64) []wasm_context.ContractBuild {
		out := []wasm_context.ContractBuild{{Runtime: "go", Code: goodCode}}
		for _, code := range extra {
			out = append(out, wasm_context.ContractBuild{Runtime: "go", Code: code})
		}
		return out
	}
	applier := pendulumwasm.New(nil, func(uint64) []string { return []string{"vsc1Listed"} }, nil, cfg)
	cs := contract_session.NewCallSession(nil, db, nil, nil, nil, 0, nil)
	return contract_execution_context.New(contract_execution_context.Environment{ContractId: "vsc1Router", BlockHeight: height},
		1000, 100000, 100000, nil, cs, 0,
		contract_execution_context.WithPendulumApplier(applier),
		contract_execution_context.WithContractInfo(true),
		contract_execution_context.WithPoolBuildGate(gate)), cs
}

func readInfo(t *testing.T, db contracts.Contracts, id string, height uint64, extra ...string) (infoAnswer, string) {
	t.Helper()
	ctx, _ := infoContext(db, height, true, extra...)
	res := ctx.ContractInfo(id)
	if res.IsErr() {
		t.Fatalf("%s at %d: %v", id, height, res.UnwrapErr())
	}
	var a infoAnswer
	if raw := res.Unwrap(); raw != "" {
		if err := json.Unmarshal([]byte(raw), &a); err != nil {
			t.Fatalf("%s at %d: %q: %v", id, height, raw, err)
		}
	}
	return a, res.Unwrap()
}

func version(code string, height, activation uint64) contracts.Contract {
	return contracts.Contract{Code: code, Runtime: wasm_runtime.Go, Owner: "hive:issuer", Creator: "hive:issuer",
		TxId: fmt.Sprint("tx", height), CreationHeight: height, ActivationHeight: activation}
}

// update queues code at height behind the timelock, as TxUpdateContract does.
func update(code string, height uint64) contracts.Contract {
	return version(code, height, height+infoTimelock)
}

// runInfoScenarios is every case both stores must answer the same way.
func runInfoScenarios(t *testing.T, db interface {
	contracts.Contracts
	infoStore
}) {
	good, bad := "go:"+goodCode, "go:"+badCode
	expect := func(t *testing.T, id string, height uint64, want infoAnswer, extra ...string) {
		t.Helper()
		got, raw := readInfo(t, db, id, height, extra...)
		if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
			t.Errorf("%s at %d:\n got %+v\nwant %+v\n raw %s", id, height, got, want, raw)
		}
	}

	t.Run("a pool that always ran the approved build", func(t *testing.T) {
		db.RegisterContract("vsc1Clean", version(goodCode, 100, 100))
		if _, raw := readInfo(t, db, "vsc1Clean", 99); raw != "" {
			t.Errorf("before it was deployed: %q, want \"\"", raw)
		}
		expect(t, "vsc1Clean", 100, infoAnswer{"hive:issuer", good, []string{good}, false, true, true})
	})
	t.Run("A3: bad code first, approved code later", func(t *testing.T) {
		db.RegisterContract("vsc1Turncoat", version(badCode, 100, 100))
		db.RegisterContract("vsc1Turncoat", update(goodCode, 150))
		expect(t, "vsc1Turncoat", 149, infoAnswer{"hive:issuer", bad, []string{bad}, false, false, false})
		expect(t, "vsc1Turncoat", 150, infoAnswer{"hive:issuer", bad, []string{bad, good}, true, false, false})
		// It runs the approved build now, and may charge the fee, but the state
		// the bad build wrote is still there: never "all approved" again.
		expect(t, "vsc1Turncoat", 200, infoAnswer{"hive:issuer", good, []string{bad, good}, false, true, false})
		expect(t, "vsc1Turncoat", 1_000_000, infoAnswer{"hive:issuer", good, []string{bad, good}, false, true, false})
	})
	t.Run("A4: other code queued on a live pool", func(t *testing.T) {
		db.RegisterContract("vsc1Queued", version(goodCode, 100, 100))
		db.RegisterContract("vsc1Queued", update(badCode, 150))
		expect(t, "vsc1Queued", 149, infoAnswer{"hive:issuer", good, []string{good}, false, true, true})
		expect(t, "vsc1Queued", 150, infoAnswer{"hive:issuer", good, []string{good, bad}, true, true, false})
		expect(t, "vsc1Queued", 199, infoAnswer{"hive:issuer", good, []string{good, bad}, true, true, false})
		expect(t, "vsc1Queued", 200, infoAnswer{"hive:issuer", bad, []string{good, bad}, false, false, false})
	})
	t.Run("a queued update that was cancelled", func(t *testing.T) {
		db.RegisterContract("vsc1Cancel", version(goodCode, 100, 100))
		db.RegisterContract("vsc1Cancel", update(badCode, 150))
		if n, err := db.CancelPendingUpdate("vsc1Cancel", 170, 170, "txc", nil); n != 1 || err != nil {
			t.Fatalf("cancel: %d, %v", n, err)
		}
		// The slot holding a call at 169 can close after the cancel at 170 was
		// indexed; a node replaying the chain runs it before. Same answer.
		expect(t, "vsc1Cancel", 169, infoAnswer{"hive:issuer", good, []string{good, bad}, true, true, false})
		expect(t, "vsc1Cancel", 170, infoAnswer{"hive:issuer", good, []string{good}, false, true, true})
	})
	t.Run("approved code under another runtime", func(t *testing.T) {
		v := version(goodCode, 100, 100)
		v.Runtime = wasm_runtime.AssemblyScript
		db.RegisterContract("vsc1Runtime", v)
		expect(t, "vsc1Runtime", 100, infoAnswer{"hive:issuer", "assembly-script:" + goodCode, []string{"assembly-script:" + goodCode}, false, false, false})
		db.RegisterContract("vsc1Runtime", update(goodCode, 150))
		expect(t, "vsc1Runtime", 200, infoAnswer{"hive:issuer", good, []string{"assembly-script:" + goodCode, good}, false, true, false})
	})
	t.Run("a pool listed by id with its own code", func(t *testing.T) {
		db.RegisterContract("vsc1Listed", version(badCode, 100, 100))
		expect(t, "vsc1Listed", 100, infoAnswer{"hive:issuer", bad, []string{bad}, false, true, false})
	})
	t.Run("an owner change is not a new build", func(t *testing.T) {
		db.RegisterContract("vsc1Handover", version(goodCode, 100, 100))
		v := update(goodCode, 150)
		v.Owner = "hive:buyer"
		db.RegisterContract("vsc1Handover", v)
		expect(t, "vsc1Handover", 199, infoAnswer{"hive:issuer", good, []string{good}, true, true, true})
		expect(t, "vsc1Handover", 200, infoAnswer{"hive:buyer", good, []string{good}, false, true, true})
	})
	t.Run("two updates in one block: only the last exists", func(t *testing.T) {
		db.RegisterContract("vsc1Twice", version(goodCode, 100, 100))
		db.RegisterContract("vsc1Twice", update(badCode, 150))
		db.RegisterContract("vsc1Twice", update(goodCode, 150))
		expect(t, "vsc1Twice", 150, infoAnswer{"hive:issuer", good, []string{good}, true, true, true})
	})
	t.Run("a cancel, then another update, in the update's own block", func(t *testing.T) {
		db.RegisterContract("vsc1Same", version(goodCode, 100, 100))
		db.RegisterContract("vsc1Same", update(badCode, 150))
		if _, err := db.CancelPendingUpdate("vsc1Same", 150, 150, "txc", nil); err != nil {
			t.Fatal(err)
		}
		db.RegisterContract("vsc1Same", update(badCode, 150))
		// The row keeps its cancel mark, so the second update never runs either:
		// leaving it out of the answer is right.
		expect(t, "vsc1Same", 150, infoAnswer{"hive:issuer", good, []string{good}, false, true, true})
		expect(t, "vsc1Same", 200, infoAnswer{"hive:issuer", good, []string{good}, false, true, true})
	})
	t.Run("more builds than an answer lists", func(t *testing.T) {
		db.RegisterContract("vsc1Many", version(goodCode, 100, 100))
		var codes []string
		for i := 0; i < params.CONTRACT_INFO_MAX_BUILDS; i++ {
			codes = append(codes, fmt.Sprint("bafkOk", i))
			db.RegisterContract("vsc1Many", version(codes[i], uint64(101+i), uint64(101+i)))
		}
		// Every one of them is approved: the count alone must refuse it, and the
		// entry left in the list is one no approval list contains.
		last := uint64(100 + params.CONTRACT_INFO_MAX_BUILDS)
		if a, _ := readInfo(t, db, "vsc1Many", last-1, codes...); !a.AllFeeOk || len(a.AllBuilds) != params.CONTRACT_INFO_MAX_BUILDS {
			t.Errorf("at the limit: %+v, want all approved and %d builds", a, params.CONTRACT_INFO_MAX_BUILDS)
		}
		expect(t, "vsc1Many", last, infoAnswer{"hive:issuer", "go:" + codes[len(codes)-1], []string{"too_many"}, false, true, false}, codes...)
	})
	t.Run("more versions than one call reads", func(t *testing.T) {
		for i := 0; i <= params.CONTRACT_INFO_MAX_ROWS; i++ {
			db.RegisterContract("vsc1Rows", version(goodCode, uint64(100+i), uint64(100+i)))
		}
		last := uint64(100 + params.CONTRACT_INFO_MAX_ROWS)
		expect(t, "vsc1Rows", last-1, infoAnswer{"hive:issuer", good, []string{good}, false, true, true})
		expect(t, "vsc1Rows", last, infoAnswer{"hive:issuer", good, []string{"too_many"}, false, true, false})
	})
	t.Run("no such contract", func(t *testing.T) {
		if _, raw := readInfo(t, db, "vsc1Nobody", 1000); raw != "" {
			t.Errorf("got %q, want \"\"", raw)
		}
	})
}

func TestContractInfoAnswers(t *testing.T) {
	runInfoScenarios(t, &versionStore{MockContractDb: &test_utils.MockContractDb{}})
}

// The wire form is part of consensus: field order, "" for a list of none.
func TestContractInfoWireForm(t *testing.T) {
	db := &versionStore{MockContractDb: &test_utils.MockContractDb{}}
	db.RegisterContract("vsc1Clean", version(goodCode, 100, 100))
	const want = `{"owner":"hive:issuer","build":"go:bafkGood","all_builds":["go:bafkGood"],"queued":false,"fee_gate":true,"all_fee_ok":true}`
	if _, raw := readInfo(t, db, "vsc1Clean", 100); raw != want {
		t.Fatalf("got  %s\nwant %s", raw, want)
	}
}

// Without the 0.21.0 gate rule the build opens nothing; and with no applier
// nothing is approved (never a true answer by default).
func TestContractInfoFollowsTheGate(t *testing.T) {
	db := &versionStore{MockContractDb: &test_utils.MockContractDb{}}
	db.RegisterContract("vsc1Clean", version(goodCode, 100, 100))
	gateOff, _ := infoContext(db, 100, false)
	bare := contract_execution_context.New(contract_execution_context.Environment{BlockHeight: 100}, 0, 0, 0, nil,
		contract_session.NewCallSession(nil, db, nil, nil, nil, 0, nil), 0,
		contract_execution_context.WithContractInfo(true), contract_execution_context.WithPoolBuildGate(true))
	for name, ctx := range map[string]contract_execution_context.ContractExecutionContext{"gate off": gateOff, "no applier": bare} {
		if raw := ctx.ContractInfo("vsc1Clean").Unwrap(); !strings.Contains(raw, `"fee_gate":false,"all_fee_ok":false`) {
			t.Errorf("%s: %s", name, raw)
		}
	}
}

// Any contract chooses the string it asks about, and the read behind it blocks
// until the database answers. A string that is no contract id must be answered
// without a read, or one call could hang every node.
func TestContractInfoReadsNothingForAStringThatIsNoId(t *testing.T) {
	db := &versionStore{MockContractDb: &test_utils.MockContractDb{}, failNext: 1 << 30}
	for _, id := range []string{"", " ", "vsc1 x", "\xff\xfe", "vsc1\x00", "vsc1$ne", "contract:vsc1Clean", strings.Repeat("a", 65), strings.Repeat("a", 1<<20)} {
		ctx, _ := infoContext(db, 100, true)
		if res := ctx.ContractInfo(id); res.IsErr() || res.Unwrap() != "" {
			t.Errorf("%.20q: %v, want \"\"", id, res)
		}
	}
	if db.reads != 0 {
		t.Fatalf("%d database reads, want none", db.reads)
	}
}

// A database error is one node's problem and must not become an answer. On the
// chain path the call waits and answers like every other node; a dry run gives
// the error at once and marks the session, so the preview is not reported.
func TestContractInfoOnADatabaseError(t *testing.T) {
	db := &versionStore{MockContractDb: &test_utils.MockContractDb{}}
	db.RegisterContract("vsc1Clean", version(goodCode, 100, 100))
	_, want := readInfo(t, db, "vsc1Clean", 100)
	for _, id := range []string{"vsc1Clean", "vsc1Nobody"} {
		healthy, _ := infoContext(db, 100, true)
		wantRaw := healthy.ContractInfo(id).Unwrap()
		db.failNext = 2
		ctx, cs := infoContext(db, 100, true)
		if got := ctx.ContractInfo(id); got.IsErr() || got.Unwrap() != wantRaw || cs.DbErr() != nil {
			t.Errorf("%s after two failed reads: %v (session error %v), want %q", id, got, cs.DbErr(), wantRaw)
		}
		// Each of the two reads failing, in a dry run.
		for fail := 1; fail <= 2; fail++ {
			ctx, cs := infoContext(&failNth{versionStore: db, n: fail}, 100, true)
			cs.SetFailFast()
			if got := ctx.ContractInfo(id); !got.IsErr() || cs.DbErr() == nil {
				t.Errorf("%s, dry run, read %d fails: %v (session error %v), want an error on both", id, fail, got, cs.DbErr())
			}
		}
	}
	if want == "" {
		t.Fatal("setup: empty healthy answer")
	}
}

// failNth fails only the nth read.
type failNth struct {
	*versionStore
	n int
}

func (f *failNth) fail() bool { f.n--; return f.n == 0 }
func (f *failNth) ContractById(id string, h uint64) (contracts.Contract, error) {
	if f.fail() {
		return contracts.Contract{}, errors.New("connection refused")
	}
	return f.versionStore.ContractById(id, h)
}
func (f *failNth) ContractHistory(id string, h uint64, l int) ([]contracts.ContractVersion, error) {
	if f.fail() {
		return nil, errors.New("connection refused")
	}
	return f.versionStore.ContractHistory(id, h, l)
}

// The call has one price, charged by the host function (TestContractInfoPrice in
// modules/wasm/e2e). Only a string that is no contract id pays here, per byte: it
// can be of any length.
func TestContractInfoChargesOnlyMalformedIdsByTheirSize(t *testing.T) {
	db := &versionStore{MockContractDb: &test_utils.MockContractDb{}}
	db.RegisterContract("vsc1Clean", version(goodCode, 100, 100))
	ctx, _ := infoContext(db, 100, true)
	for _, id := range []string{"vsc1Clean", "vsc1Unknown"} {
		ctx.ContractInfo(id).Unwrap()
		if ctx.IOGas() != 0 {
			t.Fatalf("%s: charged %d gas on top of the flat price", id, ctx.IOGas())
		}
	}
	junk := strings.Repeat("a", 5000)
	if got := ctx.ContractInfo(junk).Unwrap(); got != "" || ctx.IOGas() != len(junk)*params.CYCLE_GAS_PER_RC {
		t.Fatalf("answer %q, charged %d gas, want %d", got, ctx.IOGas(), len(junk)*params.CYCLE_GAS_PER_RC)
	}
}
