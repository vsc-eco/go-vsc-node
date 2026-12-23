package systemconfig

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func overridePoolBuilds(t *testing.T, c SystemConfig, body string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sysconfig.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.LoadOverrides(path); err != nil {
		t.Fatal(err)
	}
}

// Mainnet and testnet approve one build, the one ETH:HBD and HBD:USDC run, and
// an operator's override changes nothing there: a list that differs per node
// splits the chain at the first swap of a self-listed pool.
func TestPoolBuilds_BakedOnMainnetAndTestnet(t *testing.T) {
	want := []PendulumPoolBuild{{Runtime: "go", Code: "bafkreicbojeeyvadnmwpubrucxilf2drx77a3ra2u2ptxcsl3d2q2posw4"}}
	for name, c := range map[string]SystemConfig{"mainnet": MainnetConfig(), "testnet": TestnetConfig()} {
		for _, when := range []string{"default", "after an override"} {
			if got := c.PendulumPoolBuildsAt(1 << 40); !slices.Equal(got, want) {
				t.Errorf("%s, %s: approved builds %v, want %v", name, when, got, want)
			}
			overridePoolBuilds(t, c, `{"pendulumPoolBuilds":[{"runtime":"go","code":"bafkEvil"}]}`)
		}
	}
}

// Devnet approves none by itself and takes the list from -sysconfig; a build
// counts from its height, and one without a runtime or a code never does.
func TestPoolBuilds_DevnetOverrideAndHeights(t *testing.T) {
	c := DevnetConfig()
	if got := c.PendulumPoolBuildsAt(1 << 40); len(got) != 0 {
		t.Fatalf("devnet default approves %v, want none", got)
	}
	overridePoolBuilds(t, c, `{"pendulumPoolBuilds":[{"runtime":"go","code":"a"},{"runtime":"go","code":"b","fromHeight":100},{"code":"c"},{"runtime":"go"}]}`)
	for _, tc := range []struct {
		height uint64
		want   int
	}{{0, 1}, {99, 1}, {100, 2}, {101, 2}} {
		if got := c.PendulumPoolBuildsAt(tc.height); len(got) != tc.want {
			t.Errorf("height %d: %v, want %d builds", tc.height, got, tc.want)
		}
	}
}

// Approving a build adds nobody to the id lists: neither the swap list other
// code reads, nor the collateral list, whose pools' self-reported reserves
// enter the pendulum geometry.
func TestPoolBuilds_NeverReachTheIdLists(t *testing.T) {
	c := DevnetConfig()
	overridePoolBuilds(t, c, `{"pendulumPoolWhitelist":["vsc1Dao"],"pendulumPoolBuilds":[{"runtime":"go","code":"a"}]}`)
	for name, got := range map[string][]string{"swap": c.PendulumPoolWhitelistAt(1000), "collateral": c.PendulumCollateralPoolsAt(1000)} {
		if !slices.Equal(got, []string{"vsc1Dao"}) {
			t.Errorf("%s list %v, want [vsc1Dao]", name, got)
		}
	}
}
