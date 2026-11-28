package gqlgen

import (
	"os"
	"strings"
	"testing"
)

// The GraphQL API never resolves a consensus version through the engine's
// fail-stop read (StateEngine.ActiveConsensusVersion, or RcSystem.FrozenCapped,
// which goes through it): that read retries until Mongo answers, so a blip held
// every request that reached it. Display paths use DisplayActiveConsensusVersion
// (fails open); a dry run, which must pick the chain's exact gates, uses
// ActiveConsensusVersionOnce and reports "database unavailable".
func TestResolversNeverUseTheBlockingVersionRead(t *testing.T) {
	for _, f := range []string{"schema.resolvers.go", "state_read.go"} {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{".ActiveConsensusVersion(", ".RcSystem.FrozenCapped("} {
			if strings.Contains(string(src), bad) {
				t.Errorf("%s calls %s: an API request would wait for as long as Mongo is down", f, strings.Trim(bad, ".("))
			}
		}
	}
}
