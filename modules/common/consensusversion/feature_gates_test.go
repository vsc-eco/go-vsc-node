package consensusversion

import "testing"

// TestV0_3_0Gates pins the v0.3.0 governance batch activation: every v0.3.0
// feature is inert at/below 0.2.0 and active at/above 0.3.0, all keyed off the
// single V0_3_0 line so the governance ops and the 7-day pending window flip
// together. non_consensus is ignored (coordination is on major.consensus only).
func TestV0_3_0Gates(t *testing.T) {
	below := []Version{
		{Major: 0, Consensus: 0},
		{Major: 0, Consensus: 1},
		{Major: 0, Consensus: 2, NonConsensus: 9}, // 0.2.x is still below the line
	}
	// Coordination is componentwise on major.consensus (MeetsConsensusMin), so
	// "above" means same major with consensus >= 3 (a major bump resets consensus
	// and is a separate coordination — not exercised here).
	atOrAbove := []Version{
		{Major: 0, Consensus: 3},
		{Major: 0, Consensus: 3, NonConsensus: 7}, // non_consensus ignored
		{Major: 0, Consensus: 4},
		{Major: 0, Consensus: 9},
	}

	for _, v := range below {
		if Version0_3_0Active(v) {
			t.Errorf("Version0_3_0Active(%s) = true, want false (below the line)", v.Format())
		}
		if GovernanceActionsActive(v) {
			t.Errorf("GovernanceActionsActive(%s) = true, want false", v.Format())
		}
		if SafetySlashBurnDelay7dActive(v) {
			t.Errorf("SafetySlashBurnDelay7dActive(%s) = true, want false", v.Format())
		}
	}
	for _, v := range atOrAbove {
		if !Version0_3_0Active(v) {
			t.Errorf("Version0_3_0Active(%s) = false, want true (at/above the line)", v.Format())
		}
		if !GovernanceActionsActive(v) {
			t.Errorf("GovernanceActionsActive(%s) = false, want true", v.Format())
		}
		if !SafetySlashBurnDelay7dActive(v) {
			t.Errorf("SafetySlashBurnDelay7dActive(%s) = false, want true", v.Format())
		}
	}

	// v0.3.0 features stay active at/above the later 0.4.0 line (MeetsConsensusMin
	// is monotone), so a 0.4.0-running binary still honors the governance batch.
	if !GovernanceActionsActive(V0_4_0) || !SafetySlashBurnDelay7dActive(V0_4_0) {
		t.Errorf("v0.3.0 gates must remain active at the 0.4.0 line")
	}
}

// TestV0_4_0Gates pins the v0.4.0 safety/correctness batch activation: every
// v0.4.0 feature is inert at/below 0.3.0 and active at/above 0.4.0, all keyed off
// the single V0_4_0 line so the GV4-3 election guard and the F14 unstake_hbd
// direction fix flip together. non_consensus is ignored.
func TestV0_4_0Gates(t *testing.T) {
	below := []Version{
		{Major: 0, Consensus: 0},
		{Major: 0, Consensus: 3},
		{Major: 0, Consensus: 3, NonConsensus: 9}, // 0.3.x is still below the line
	}
	atOrAbove := []Version{
		{Major: 0, Consensus: 4},
		{Major: 0, Consensus: 4, NonConsensus: 7}, // non_consensus ignored
		{Major: 0, Consensus: 9},
	}

	for _, v := range below {
		if Version0_4_0Active(v) {
			t.Errorf("Version0_4_0Active(%s) = true, want false (below the line)", v.Format())
		}
		if MinMembersGuardActive(v) {
			t.Errorf("MinMembersGuardActive(%s) = true, want false", v.Format())
		}
		if UnstakeHbdDirectionFixActive(v) {
			t.Errorf("UnstakeHbdDirectionFixActive(%s) = true, want false", v.Format())
		}
	}
	for _, v := range atOrAbove {
		if !Version0_4_0Active(v) {
			t.Errorf("Version0_4_0Active(%s) = false, want true (at/above the line)", v.Format())
		}
		if !MinMembersGuardActive(v) {
			t.Errorf("MinMembersGuardActive(%s) = false, want true", v.Format())
		}
		if !UnstakeHbdDirectionFixActive(v) {
			t.Errorf("UnstakeHbdDirectionFixActive(%s) = false, want true", v.Format())
		}
	}

	// v0.4.0 features stay active at/above the later 0.5.0 line (MeetsConsensusMin
	// is monotone), so a 0.5.0-running binary still honors the safety batch.
	if !MinMembersGuardActive(V0_5_0) || !UnstakeHbdDirectionFixActive(V0_5_0) {
		t.Errorf("v0.4.0 gates must remain active at the 0.5.0 line")
	}
}

// TestV0_5_0Gates pins the v0.5.0 consensus-delegation batch activation: every
// v0.5.0 feature is inert at/below 0.4.0 and active at/above 0.5.0, keyed off the
// single V0_5_0 line. non_consensus is ignored.
func TestV0_5_0Gates(t *testing.T) {
	below := []Version{
		{Major: 0, Consensus: 0},
		{Major: 0, Consensus: 4},
		{Major: 0, Consensus: 4, NonConsensus: 9}, // 0.4.x is still below the line
	}
	atOrAbove := []Version{
		{Major: 0, Consensus: 5},
		{Major: 0, Consensus: 5, NonConsensus: 7}, // non_consensus ignored
		{Major: 0, Consensus: 9},
	}

	for _, v := range below {
		if Version0_5_0Active(v) {
			t.Errorf("Version0_5_0Active(%s) = true, want false (below the line)", v.Format())
		}
		if DelegatedStakeActive(v) {
			t.Errorf("DelegatedStakeActive(%s) = true, want false", v.Format())
		}
	}
	for _, v := range atOrAbove {
		if !Version0_5_0Active(v) {
			t.Errorf("Version0_5_0Active(%s) = false, want true (at/above the line)", v.Format())
		}
		if !DelegatedStakeActive(v) {
			t.Errorf("DelegatedStakeActive(%s) = false, want true", v.Format())
		}
	}

	// The shipped binary must be able to honor the v0.5.0 batch, so the floor can
	// rise to it. This is a >= check, not equality: RunningVersion tracks the
	// HIGHEST shipped batch, which is now 0.7.0 (POA). The exact-equality tripwire
	// — "the binary runs the version it implements" — lives with that highest
	// batch, in poa_gates_test.go (TestRunningVersionImplementsPoa).
	if !RunningVersion().MeetsConsensusMin(V0_5_0) {
		t.Errorf("RunningVersion() = %s, want >= %s (the shipped binary must honor the v0.5.0 gates)",
			RunningVersion().Format(), V0_5_0.Format())
	}
}

// TestSettlementAttestationQuorumActiveOnlyAtOrAboveTheLine: below 0.14.0 the
// strict rule stands, so a node replaying the epochs mainnet settled under it
// re-derives the same reward reductions; at and above it, a block that closed
// at the leader's bar stops docking its absentees (REWARD-ATTEST-1).
func TestSettlementAttestationQuorumActiveOnlyAtOrAboveTheLine(t *testing.T) {
	for _, tc := range []struct {
		active Version
		want   bool
	}{
		{Version{Major: 0, Consensus: 0}, false},
		{Version{Major: 0, Consensus: 12}, false}, // the line mainnet is on today
		{Version{Major: 0, Consensus: 13}, false}, // the EVM bridge line
		{Version{Major: 0, Consensus: 14}, true},
		{Version{Major: 0, Consensus: 15}, true},
		{Version{Major: 1, Consensus: 14}, true},
	} {
		if got := SettlementAttestationQuorumActive(tc.active); got != tc.want {
			t.Errorf("SettlementAttestationQuorumActive(%s) = %v, want %v", tc.active.Format(), got, tc.want)
		}
	}
}

// The 0.16.0 rules come with the 0.16.0 line and not before; the 0.15.0 price
// and charge cap are on from 0.15.0 and stay on above it.
func TestConsensusBoundsOnTheV0_16_0Line(t *testing.T) {
	for _, tc := range []struct {
		v              Version
		want15, want16 bool
	}{
		{Version{}, false, false},
		{Version{Consensus: 14}, false, false},
		{Version{Consensus: 14, NonConsensus: 9}, false, false},
		{V0_15_0, true, false},
		{Version{Consensus: 15, NonConsensus: 9}, true, false},
		{V0_16_0, true, true},
		{Version{Consensus: 17}, true, true},
	} {
		for name, gate := range map[string]func(Version) bool{
			"WriteIoPriceCutActive":       WriteIoPriceCutActive,
			"RcChargeCappedAtLimitActive": RcChargeCappedAtLimitActive,
		} {
			if got := gate(tc.v); got != tc.want15 {
				t.Fatalf("%s(%s) = %v, want %v", name, tc.v.Format(), got, tc.want15)
			}
		}
		for name, gate := range map[string]func(Version) bool{
			"SlotObjectSizeBoundActive":        SlotObjectSizeBoundActive,
			"BlockL2TxCapActive":               BlockL2TxCapActive,
			"FailedTxPublishesNoResultsActive": FailedTxPublishesNoResultsActive,
			"TssKeyAllowlistNestedActive":      TssKeyAllowlistNestedActive,
		} {
			if got := gate(tc.v); got != tc.want16 {
				t.Fatalf("%s(%s) = %v, want %v", name, tc.v.Format(), got, tc.want16)
			}
		}
	}
}

// Below 0.18.0 the flat failure charge is applied whatever the payer holds, so
// a node replaying settled history freezes the RC the chain froze; at and above
// it, a payer that cannot cover a charge is not charged and its RC record is
// left alone (RC-TREADMILL-1).
func TestUnaffordableRcNotChargedActiveOnlyAtOrAboveTheLine(t *testing.T) {
	for _, tc := range []struct {
		active Version
		want   bool
	}{
		{Version{}, false},                        // no election stored yet (fresh genesis)
		{Version{Major: 0, Consensus: 14}, false}, // the line mainnet is on today
		{Version{Major: 0, Consensus: 15}, false}, // the storage write price
		{Version{Major: 0, Consensus: 17}, false}, // DEPOSIT-REFUND-1
		{Version{Major: 0, Consensus: 18}, true},
		{Version{Major: 0, Consensus: 19}, true},
		{Version{Major: 1, Consensus: 18}, true},
	} {
		if got := UnaffordableRcNotChargedActive(tc.active); got != tc.want {
			t.Errorf("UnaffordableRcNotChargedActive(%s) = %v, want %v", tc.active.Format(), got, tc.want)
		}
	}
}
