package contract_execution_context_test

// TSSKEY-READERR-1 (master row 35): a transient TssKeys read error must not
// change the TSS host calls' answers on that node (fail-stop retry), and the
// deterministic "not found" answers must stay byte-identical.

import (
	"errors"
	"testing"
	"time"

	blockservice "github.com/ipfs/boxo/blockservice"
	blockstore "github.com/ipfs/boxo/blockstore"
	"github.com/ipfs/boxo/exchange/offline"
	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/go-datastore"
	dsync "github.com/ipfs/go-datastore/sync"
	"vsc-node/lib/datalayer"

	"vsc-node/lib/test_utils"
	contract_execution_context "vsc-node/modules/contract/execution-context"
	contract_session "vsc-node/modules/contract/session"
	"vsc-node/modules/db/vsc/contracts"
	tss_db "vsc-node/modules/db/vsc/tss"
)

type flakyTssKeys struct {
	*test_utils.MockTssKeysDb
	failNext int
}

func (f *flakyTssKeys) FindKey(id string) (tss_db.TssKey, error) {
	if f.failNext > 0 {
		f.failNext--
		return tss_db.TssKey{}, errors.New("transient mongo error")
	}
	return f.MockTssKeysDb.FindKey(id)
}

func TestTssHostCallsSurviveTransientKeyReadError(t *testing.T) {
	const contractId = "vsc1Vault"
	active := tss_db.TssKey{Id: contractId + "-main", Status: tss_db.TssKeyActive, PublicKey: "02aa", Algo: "ecdsa", ExpiryEpoch: 9}
	ctxFor := func(fails int) contract_execution_context.ContractExecutionContext {
		keys := &flakyTssKeys{MockTssKeysDb: &test_utils.MockTssKeysDb{Keys: map[string]tss_db.TssKey{active.Id: active}}, failNext: fails}
		return contract_execution_context.New(contract_execution_context.Environment{ContractId: contractId}, 1000, 100000, 100000, nil,
			contract_session.NewCallSession(tsskeyOfflineDA(), nil, &test_utils.MockContractStateDb{Outputs: map[string]contracts.ContractOutput{}}, keys, &test_utils.MockTssCommitmentsDb{Commitments: map[string]tss_db.TssCommitment{}}, 0, nil), 0)
	}
	str := func(okv string, err error) string {
		if err != nil {
			return "ERR:" + err.Error()
		}
		return okv
	}
	calls := map[string]func(c contract_execution_context.ContractExecutionContext) string{
		"get main": func(c contract_execution_context.ContractExecutionContext) string {
			r := c.TssGetKey("main")
			if r.IsErr() {
				return str("", r.UnwrapErr())
			}
			return r.Unwrap()
		},
		"sign main": func(c contract_execution_context.ContractExecutionContext) string {
			r := c.TssKeySign("main", "00")
			if r.IsErr() {
				return str("", r.UnwrapErr())
			}
			return r.Unwrap()
		},
		"create main": func(c contract_execution_context.ContractExecutionContext) string {
			r := c.TssCreateKey("main", "ecdsa", 10)
			if r.IsErr() {
				return str("", r.UnwrapErr())
			}
			return r.Unwrap()
		},
		"renew main": func(c contract_execution_context.ContractExecutionContext) string {
			r := c.TssRenewKey("main", 5)
			if r.IsErr() {
				return str("", r.UnwrapErr())
			}
			return r.Unwrap()
		},
		"get absent": func(c contract_execution_context.ContractExecutionContext) string {
			r := c.TssGetKey("absent")
			if r.IsErr() {
				return str("", r.UnwrapErr())
			}
			return r.Unwrap()
		},
		"sign absent": func(c contract_execution_context.ContractExecutionContext) string {
			r := c.TssKeySign("absent", "00")
			if r.IsErr() {
				return str("", r.UnwrapErr())
			}
			return r.Unwrap()
		},
		"create new": func(c contract_execution_context.ContractExecutionContext) string {
			r := c.TssCreateKey("fresh", "ecdsa", 10)
			if r.IsErr() {
				return str("", r.UnwrapErr())
			}
			return r.Unwrap()
		},
		"renew absent": func(c contract_execution_context.ContractExecutionContext) string {
			r := c.TssRenewKey("absent", 5)
			if r.IsErr() {
				return str("", r.UnwrapErr())
			}
			return r.Unwrap()
		},
	}
	want := map[string]string{
		"get main": "active,02aa,ecdsa", "sign main": "ok", "create main": "already_exists", "renew main": "renewed",
		"get absent": "", "sign absent": "fail", "create new": "created", "renew absent": "ERR:key not found",
	}
	for name, f := range calls {
		healthy := f(ctxFor(0))
		faulted := f(ctxFor(2))
		if healthy != want[name] {
			t.Errorf("%s on a healthy node = %q, want %q (healthy answers must not change)", name, healthy, want[name])
		}
		if faulted != healthy {
			t.Errorf("%s with 2 transient read faults = %q, healthy node = %q (TSSKEY-READERR-1)", name, faulted, healthy)
		}
	}
}

// tsskeyOfflineDA: in-memory datalayer, built exactly as gql/gqlgen/state_read_test.go:54-55,101 does.
func tsskeyOfflineDA() *datalayer.DataLayer {
	bs := blockstore.NewBlockstore(dsync.MutexWrap(datastore.NewMapDatastore()))
	return datalayer.NewOffline(merkledag.NewDAGService(blockservice.New(bs, offline.Exchange(bs))))
}

// Mainnet-conditions check (owner rule 11-28): in a DRY RUN the same transient
// key read must not block for the length of a DB outage; it fails once and is
// recorded on the session (the GQL preview then reports "database unavailable").
func TestTssHostCallsFailFastInDryRun(t *testing.T) {
	const contractId = "vsc1Vault"
	active := tss_db.TssKey{Id: contractId + "-main", Status: tss_db.TssKeyActive, PublicKey: "02aa", Algo: "ecdsa"}
	keys := &flakyTssKeys{MockTssKeysDb: &test_utils.MockTssKeysDb{Keys: map[string]tss_db.TssKey{active.Id: active}}, failNext: 1000}
	cs := contract_session.NewCallSession(tsskeyOfflineDA(), nil, &test_utils.MockContractStateDb{Outputs: map[string]contracts.ContractOutput{}}, keys, &test_utils.MockTssCommitmentsDb{Commitments: map[string]tss_db.TssCommitment{}}, 0, nil)
	cs.SetFailFast()
	c := contract_execution_context.New(contract_execution_context.Environment{ContractId: contractId}, 1000, 100000, 100000, nil, cs, 0)
	done := make(chan struct{})
	go func() {
		c.TssGetKey("main")
		c.TssKeySign("main", "00")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("a dry run blocked on a transient TSS key read (would hang every preview during a DB outage)")
	}
	if cs.DbErr() == nil {
		t.Fatal("the dry run's transient DB error was not recorded (the preview would be reported as an answer)")
	}
}
