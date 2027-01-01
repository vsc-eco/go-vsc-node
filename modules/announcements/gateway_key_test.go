package announcements

import (
	"errors"
	"testing"

	"vsc-node/lib/test_utils"
	"vsc-node/modules/common"
	"vsc-node/modules/db/vsc/elections"

	"github.com/vsc-eco/hivego"
)

type failingElections struct{ elections.Elections }

func (failingElections) GetElectionByHeight(uint64) (elections.ElectionResult, error) {
	return elections.ElectionResult{}, errors.New("database down")
}

// The new gateway key is announced once 0.22.0 is active on the chain, not when
// the node merely runs it.
func TestAnnouncedGatewayKey(t *testing.T) {
	id := common.NewIdentityConfig(t.TempDir())
	if err := id.Init(); err != nil {
		t.Fatal(err)
	}
	old, next, err := id.GatewayKeys()
	if err != nil {
		t.Fatal(err)
	}
	at := func(v uint64) elections.Elections {
		el := elections.ElectionResult{}
		el.ProtocolVersion = v
		return &test_utils.MockElectionDb{ElectionsByHeight: map[uint64]elections.ElectionResult{1: el}}
	}
	meta := func(kp *hivego.KeyPair) string {
		return `{"vsc_node":{"gateway_key":"` + *kp.GetPublicKeyString() + `"}}`
	}
	for _, c := range []struct {
		name string
		db   elections.Elections
		hive string // the account's metadata on Hive
		want string
	}{
		{"0.21 active", at(21), "", *old.GetPublicKeyString()},
		{"0.22 active", at(22), "", *next.GetPublicKeyString()},
		{"0.23 active", at(23), "", *next.GetPublicKeyString()},
		{"reindex, new key announced", at(21), meta(next), *next.GetPublicKeyString()},
		{"reindex, old key announced", at(21), meta(old), *old.GetPublicKeyString()},
		{"not readable, new key announced", failingElections{}, meta(next), *next.GetPublicKeyString()},
		{"election not readable", failingElections{}, "", *old.GetPublicKeyString()},
		{"no database", nil, "", *old.GetPublicKeyString()},
	} {
		a := &AnnouncementsManager{conf: id}
		if c.db != nil {
			a.SetElections(c.db)
		}
		kp, err := a.gatewayKey(c.hive)
		if err != nil {
			t.Fatal(err)
		}
		if *kp.GetPublicKeyString() != c.want {
			t.Errorf("%s: announces the wrong key", c.name)
		}
	}
}
