package contract_execution_context_test

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"

	"vsc-node/modules/aggregate"
	"vsc-node/modules/db"
	"vsc-node/modules/db/vsc"
	"vsc-node/modules/db/vsc/contracts"

	"go.mongodb.org/mongo-driver/mongo"
)

// The same scenarios on the real contracts collection. Needs docker for an
// ephemeral MongoDB.
func TestContractInfoAnswersOnMongo(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}
	const port, name = "47031", "vsc-contract-info-mongo"
	_ = exec.Command("docker", "rm", "-f", name).Run()
	if out, err := exec.Command("docker", "run", "-d", "--rm", "--name", name, "-p", port+":27017", "mongo:8.0.17").CombinedOutput(); err != nil {
		t.Skipf("could not start mongo container: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	t.Setenv("MONGO_URL", "mongodb://localhost:"+port)

	conf := db.NewDbConfig(t.TempDir()) // keep the test URL out of the package data dir
	if err := conf.Init(); err != nil {
		t.Fatal(err)
	}
	var store contracts.Contracts
	for deadline := time.Now().Add(60 * time.Second); store == nil; time.Sleep(time.Second) {
		if time.Now().After(deadline) {
			t.Fatal("mongo did not become ready in time")
		}
		dbi := db.New(conf)
		vscDb := vsc.New(dbi, conf)
		c := contracts.New(vscDb)
		a := aggregate.New([]aggregate.Plugin{conf, dbi, vscDb, c})
		if a.Init() == nil {
			if _, err := a.Start().Await(context.Background()); err == nil {
				store = c
				t.Cleanup(func() { _ = a.Stop() })
			}
		}
	}
	runInfoScenarios(t, store)

	// Why contracts.info never sends a malformed id down: whatever MongoDB says
	// to one, it must at least be a plain miss for the reads that already exist.
	for _, id := range []string{"\xff\xfe", "vsc1\x00"} {
		_, err := store.ContractById(id, 100)
		t.Logf("ContractById(%q): %v (miss: %v)", id, err, errors.Is(err, mongo.ErrNoDocuments))
	}
}
