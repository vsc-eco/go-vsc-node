package state_engine

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"vsc-node/lib/failstop"

	"go.mongodb.org/mongo-driver/mongo"
)

// devnet 11-28: at genesis the schedule-seed read asked for block
// StartHeight-1 = MaxUint64; the driver cannot encode it (mongo.MarshalError,
// the same on every node) and the fail-stop retry halted every node forever.
// An encode error is deterministic: no retry, and reads treat it as a miss.
func TestEncodeErrorIsNotRetried(t *testing.T) {
	enc := fmt.Errorf("failed to get block: %w", mongo.MarshalError{Value: map[string]any{}, Err: errors.New("18446744073709551615 overflows int64")})
	if !isDeterministicReadMiss(enc) || !failstop.IsDeterministicMiss(enc) {
		t.Fatal("an encode error is not classed as a deterministic miss")
	}
	if isDeterministicReadMiss(errors.New("connection reset")) {
		t.Fatal("a transient error was classed as deterministic")
	}
	for name, run := range map[string]func(func() error){
		"blockingRetry":  func(f func() error) { blockingRetry("test", f) },
		"failstop.Retry": func(f func() error) { failstop.Retry("test", f) },
	} {
		done := make(chan int)
		go func() {
			calls := 0
			run(func() error { calls++; return enc })
			done <- calls
		}()
		select {
		case calls := <-done:
			if calls != 1 {
				t.Fatalf("%s retried an encode error %d times", name, calls)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s is still retrying an encode error (halts every node)", name)
		}
	}
}
