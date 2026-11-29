package main

import (
	"errors"
	"testing"
)

// EVM-RC-ESCALATE-LOOSE-1 (row 93): only the node's exact rc_limit refusal
// escalates, to the amount it names; loose "rc"-substring errors do not.
func TestRcLimitNeeded(t *testing.T) {
	for _, c := range []struct {
		err  string
		need uint64
		ok   bool
	}{
		{"graphql: rc_limit insufficient for declared ops: 10000 < 23456", 23456, true},
		{"rc_limit insufficient for declared ops: 1 < 0", 0, false},
		{"insufficient balance in source account", 0, false},
		{"force-closed: circuit breaker limit", 0, false},
		{"429 Too Many Requests", 0, false},
		{"not enough RCS available: 100 < 10000", 0, false},
		{"mempool replacement underpriced", 0, false},
	} {
		need, ok := rcLimitNeeded(errors.New(c.err))
		if ok != c.ok || need != c.need {
			t.Errorf("%q: (%d, %v), want (%d, %v)", c.err, need, ok, c.need, c.ok)
		}
	}
	if _, ok := rcLimitNeeded(nil); ok {
		t.Error("nil error escalated")
	}
}
