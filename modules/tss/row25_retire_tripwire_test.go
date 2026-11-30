package tss

import (
	"os"
	"strings"
	"testing"

	tss_db "vsc-node/modules/db/vsc/tss"
)

// Row 25 KEY-RETIRE-DELETE-FUNDED-1: the retired-key delete in BlockTick
// (tss.go, "Keystore cleanup: delete flatfs entries for newly retired keys")
// runs on a grace timer with NO fund check. A key whose vault still holds funds
// (a stalled migration) would lose its shares for good, turning a recoverable
// freeze into a permanent loss. It is safe today only because retirement is off.
//
// This test fails the build the day someone turns retirement on while that
// delete still has no fund check. To turn it on: first make the delete run only
// for a key whose bridge registry says its generation is purged (BTC
// resolveVaultView / EVM registry "v"), then update this test to check for that.
func TestKeyRetirementStaysOffWithoutFundCheck(t *testing.T) {
	if !tss_db.KeyRetirementEnabled {
		return
	}
	src, err := os.ReadFile("tss.go")
	if err != nil {
		t.Fatal(err)
	}
	i := strings.Index(string(src), "Keystore cleanup: delete flatfs entries for newly retired keys")
	if i < 0 {
		t.Fatal("retired-key delete block not found in tss.go; re-check row 25 before enabling retirement")
	}
	t.Fatal("tss_db.KeyRetirementEnabled is true but the retired-key delete has no fund (purge) check: " +
		"row 25 KEY-RETIRE-DELETE-FUNDED-1, a funded key's shares would be deleted permanently")
}
