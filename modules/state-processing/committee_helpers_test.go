package state_engine_test

import (
	"testing"

	"vsc-node/modules/db/vsc/elections"
)

func posterCommittee(t *testing.T, version uint64) ([]kgMember, elections.ElectionResult) {
	ms := kgMembers(t, 4)
	members := make([]elections.ElectionMember, len(ms))
	for i, m := range ms {
		members[i] = elections.ElectionMember{Account: "w" + string(rune('1'+i)), Key: m.did.String()}
	}
	return ms, elections.ElectionResult{ElectionCommonInfo: elections.ElectionCommonInfo{Epoch: 5},
		ElectionDataInfo: elections.ElectionDataInfo{Members: members, Weights: []uint64{1, 1, 1, 1}, ProtocolVersion: version}}
}
