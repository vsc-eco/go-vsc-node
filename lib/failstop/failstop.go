// Package failstop is the shared fail-stop retry for consensus DB reads and
// writes in packages that have no helper of their own (state-processing and
// ledger-system each keep their own blockingRetry, with identical semantics).
//
// Rule (THORChain: a store error halts the block; Magi design 10a): a read or
// write on a consensus path that fails for a LOCAL reason (timeout,
// connection, server error) is retried until it succeeds, halting this node's
// slot meanwhile, instead of being read as "absent" / dropped, which makes the
// node silently diverge from its peers. A DETERMINISTIC miss (the document is
// not there, or does not decode — identical on every node) is not an error.
package failstop

import (
	"errors"
	"time"

	"vsc-node/modules/db"

	"go.mongodb.org/mongo-driver/mongo"

	"vsc-node/lib/vsclog"
)

var log = vsclog.Module("failstop")

// IsDeterministicMiss reports a result that is the same on every node with
// the same chain state: no document, or a document that does not decode.
func IsDeterministicMiss(err error) bool {
	return errors.Is(err, mongo.ErrNoDocuments) || errors.Is(err, db.ErrDecode) || IsEncodeError(err)
}

// IsEncodeError: the driver could not encode the query or document
// (mongo.MarshalError, e.g. a value that overflows int64). Produced client-side
// from the value alone, so it is the same on every node and a retry can never
// succeed (see state-processing isEncodeError).
func IsEncodeError(err error) bool {
	var me mongo.MarshalError
	return err != nil && errors.As(err, &me)
}

// Retry runs fn until it returns nil, backing off from 100 ms to 30 s and
// logging every failure.
func Retry(what string, fn func() error) {
	const (
		baseDelay = 100 * time.Millisecond
		maxDelay  = 30 * time.Second
	)
	delay := baseDelay
	for attempt := 1; ; attempt++ {
		err := fn()
		if IsEncodeError(err) {
			log.Error("DB op cannot be encoded (same on every node); not retrying", "op", what, "err", err)
			return
		}
		if err == nil {
			if attempt > 1 {
				log.Error("DB read recovered; resuming", "op", what, "attempts", attempt)
			}
			return
		}
		log.Error("DB read failed; halting until DB recovers (fail-stop)",
			"op", what, "attempt", attempt, "retryIn", delay.String(), "err", err)
		time.Sleep(delay)
		if delay < maxDelay {
			if delay *= 2; delay > maxDelay {
				delay = maxDelay
			}
		}
	}
}
