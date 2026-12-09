package gateway

import (
	"testing"
	"time"

	systemconfig "vsc-node/modules/common/system-config"

	"github.com/vsc-eco/hivego"
)

// HIVE-API-MALFORMED-REPLY-CRASH-1: a malformed get_accounts reply panics
// inside hivego (CustomTime); a key_auths entry of the wrong shape panicked in
// getThreshold. Both are errors now, and a leader round that panics anyway
// does not take the node down.

type panicAcctClient struct{}

func (panicAcctClient) GetAccount(_ []string) ([]hivego.AccountData, error) {
	panic("runtime error: slice bounds out of range [:2] with length 1") // as hivego CustomTime
}

type keyAuthsClient struct{ auths [][]interface{} }

func (c keyAuthsClient) GetAccount(_ []string) ([]hivego.AccountData, error) {
	a := hivego.AccountData{}
	a.Owner.WeightThreshold = 2
	a.Owner.KeyAuths = c.auths
	return []hivego.AccountData{a}, nil
}

func TestGetThresholdMalformedReplyIsAnError(t *testing.T) {
	cases := map[string]hiveAccountClient{
		"hivego panics":   panicAcctClient{},
		"empty entry":     keyAuthsClient{[][]interface{}{{}}},
		"key not string":  keyAuthsClient{[][]interface{}{{123, float64(1)}}},
		"weight a string": keyAuthsClient{[][]interface{}{{"STM1", "1"}}},
	}
	for name, c := range cases {
		ms := &MultiSig{sconf: systemconfig.MocknetConfig(), accountClient: c, msgChan: make(map[string]chan *p2pMessage)}
		if _, _, _, err := ms.getThreshold(); err == nil {
			t.Errorf("%s: getThreshold returned no error", name)
		}
	}
	ms := &MultiSig{sconf: systemconfig.MocknetConfig(), accountClient: keyAuthsClient{[][]interface{}{{"STM1", float64(1)}, {"STM2", float64(1)}}}}
	th, keys, w, err := ms.getThreshold()
	if err != nil || th != 2 || len(keys) != 2 || w[1] != 1 {
		t.Fatalf("a well-formed owner authority: %d %v %v %v", th, keys, w, err)
	}
}

func TestLeaderRoundPanicDoesNotExit(t *testing.T) {
	ms := &MultiSig{}
	ms.goLeading(func() { panic("hivego: malformed reply") })
	for end := time.Now().Add(2 * time.Second); ms.InFlight() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the panicked round is still counted in flight")
		}
	}
}
