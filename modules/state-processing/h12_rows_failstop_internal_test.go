package state_engine

import (
	"errors"
	"testing"

	"vsc-node/modules/db/vsc/elections"
	ledgerDb "vsc-node/modules/db/vsc/ledger"

	"go.mongodb.org/mongo-driver/mongo"
)

type flakyElectionsH12 struct {
	elections.Elections
	fails int
	calls int
}

func (f *flakyElectionsH12) GetElectionByHeight(h uint64) (elections.ElectionResult, error) {
	f.calls++
	if f.fails > 0 {
		f.fails--
		return elections.ElectionResult{}, errors.New("transient mongo error")
	}
	if h < 10 {
		return elections.ElectionResult{}, mongo.ErrNoDocuments
	}
	return elections.ElectionResult{ElectionCommonInfo: elections.ElectionCommonInfo{Epoch: 7}}, nil
}

type flakyClaimsH12 struct {
	ledgerDb.InterestClaims
	claims []ledgerDb.ClaimRecord
	fails  int
}

func (f *flakyClaimsH12) GetLastClaimStrict(h uint64) (*ledgerDb.ClaimRecord, error) {
	if f.fails > 0 {
		f.fails--
		return nil, errors.New("transient mongo error")
	}
	var best *ledgerDb.ClaimRecord
	for i := range f.claims {
		if f.claims[i].BlockHeight < h && (best == nil || f.claims[i].BlockHeight > best.BlockHeight) {
			best = &f.claims[i]
		}
	}
	return best, nil
}

// Rows 42 / 45 / 48 (election reads) and 43 (claim read): a transient error no
// longer changes the answer on one node; a deterministic miss is unchanged.
func TestH12RowsFailStop(t *testing.T) {
	fe := &flakyElectionsH12{fails: 2}
	se := &StateEngine{electionDb: fe}
	r, err := se.electionAtHeightOrBlock(100, "test")
	if err != nil || r.Epoch != 7 || fe.calls != 3 {
		t.Fatalf("transient election read: epoch %d err %v calls %d (want 7, nil, 3)", r.Epoch, err, fe.calls)
	}
	if _, err := se.electionAtHeightOrBlock(5, "test"); !errors.Is(err, mongo.ErrNoDocuments) {
		t.Fatalf("deterministic miss: %v (want ErrNoDocuments, as before)", err)
	}
	fc := &flakyClaimsH12{claims: []ledgerDb.ClaimRecord{{BlockHeight: 50}}, fails: 2}
	se2 := &StateEngine{claimDb: fc}
	if c := se2.lastClaimOrBlock(100, "test"); c == nil || c.BlockHeight != 50 {
		t.Fatalf("transient claim read gave %v (it used to read as no claim)", c)
	}
	if c := se2.lastClaimOrBlock(10, "test"); c != nil {
		t.Fatalf("no claim below 10, got %v", c)
	}
}
