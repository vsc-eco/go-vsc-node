package state_engine

import (
	"errors"
	"testing"
	"time"

	"vsc-node/modules/common/consensusversion"
	"vsc-node/modules/db/vsc/elections"

	"go.mongodb.org/mongo-driver/mongo"
)

// An election store whose reads fail with a transient error (a Mongo blip).
type blipElections struct{ elections.Elections }

func (blipElections) GetElectionByHeight(uint64) (elections.ElectionResult, error) {
	return elections.ElectionResult{}, errors.New("connection reset by peer")
}

// An election store with no election below any height (fresh genesis).
type emptyElections struct{ elections.Elections }

func (emptyElections) GetElectionByHeight(uint64) (elections.ElectionResult, error) {
	return elections.ElectionResult{}, mongo.ErrNoDocuments
}

func within(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s blocked on a database blip (still waiting after %v)", what, d)
	}
}

// API paths read the consensus version without blocking: the display read
// fails open, the one-attempt read returns the blip as an error, and both answer
// at once. ActiveConsensusVersion (the chain path) is the one that blocks.
func TestApiVersionReadsNeverBlock(t *testing.T) {
	se := &StateEngine{electionDb: blipElections{}}
	within(t, 2*time.Second, "DisplayActiveConsensusVersion", func() {
		if v := se.DisplayActiveConsensusVersion(100); v != (consensusversion.Version{}) {
			t.Errorf("display read on a blip = %v, want the zero version (fail open)", v)
		}
	})
	within(t, 2*time.Second, "ActiveConsensusVersionOnce", func() {
		if _, err := se.ActiveConsensusVersionOnce(100); err == nil {
			t.Error("one-attempt read on a blip returned no error")
		}
	})
	empty := &StateEngine{electionDb: emptyElections{}}
	if v, err := empty.ActiveConsensusVersionOnce(100); err != nil || v != (consensusversion.Version{}) {
		t.Errorf("one-attempt read with no election yet = %v, %v; want the zero version and no error (as the chain path)", v, err)
	}
}
