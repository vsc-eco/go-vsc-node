package ledger_db

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"vsc-node/modules/aggregate"
	"vsc-node/modules/db"
	"vsc-node/modules/db/vsc"
)

func TestGetPendingActionsDustLastOrder(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}
	const port = "47032"
	name := "vsc-ledger-dust-last-mongo"
	_ = exec.Command("docker", "rm", "-f", name).Run()
	if out, err := exec.Command("docker", "run", "-d", "--rm", "--name", name,
		"-p", port+":27017", "mongo:8.0.17").CombinedOutput(); err != nil {
		t.Skipf("could not start mongo container: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	t.Setenv("MONGO_URL", "mongodb://localhost:"+port)

	conf := db.NewDbConfig(t.TempDir())
	if err := conf.Init(); err != nil {
		t.Fatalf("conf init: %v", err)
	}
	var (
		agg     aggregate.Plugin
		store   Ledger
		actions BridgeActions
		started bool
	)
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		dbi := db.New(conf)
		vscDb := vsc.New(dbi, conf)
		store = New(vscDb)
		actions = NewActionsDb(vscDb)
		a := aggregate.New([]aggregate.Plugin{conf, dbi, vscDb, store, actions})
		if err := a.Init(); err == nil {
			if _, err := a.Start().Await(context.Background()); err == nil {
				agg, started = a, true
				break
			}
		}
	}
	if !started {
		t.Fatal("mongo did not become ready in time")
	}

	t.Cleanup(func() { agg.Stop() })
	_ = store
	// GetPendingActionsDustLast (GATEWAY-DUST-STARVE-1): non-dust first, then
	// Hive withdrawals under 1.000, each oldest first.
	for _, a := range []ActionRecord{
		{Id: "dA", Status: "pending", Amount: 5, Asset: "hbd", Type: "withdraw", BlockHeight: 1000},
		{Id: "dB", Status: "pending", Amount: 999, Asset: "hive", Type: "withdraw", BlockHeight: 1000},
		{Id: "honest", Status: "pending", Amount: 5_000, Asset: "hbd", Type: "withdraw", BlockHeight: 1001},
		{Id: "edge", Status: "pending", Amount: 1_000, Asset: "hive", Type: "withdraw", BlockHeight: 1002},
		{Id: "stk", Status: "pending", Amount: 10, Asset: "hbd_savings", Type: "stake", BlockHeight: 1003},
	} {
		if err := actions.StoreAction(a); err != nil {
			t.Fatal(err)
		}
	}
	got, err := actions.GetPendingActionsDustLast(1005, GatewayDustBelow, "withdraw", "stake", "unstake")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, a := range got {
		ids = append(ids, a.Id)
	}
	if strings.Join(ids, ",") != "honest,edge,stk,dA,dB" {
		t.Fatalf("dust-last order %v, want honest,edge,stk,dA,dB", ids)
	}
}
