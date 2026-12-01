package devnet

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
	"go.mongodb.org/mongo-driver/bson"
)

// TestKeyNodeGateDevnet (row 5c guard 1, opt-in): three of four witnesses turn
// on KeyNodeGate the way an operator does (p2pConfig.json, restart), one at a
// time; the fourth stays open, as an operator's relay or API node would.
//
//   - a peer that is neither a committee member nor a bootstrap peer is refused
//     by every gated node, and still accepted by the open one (and by node 1
//     before its gate was on, so the refusal is the gate's);
//
//   - the gated witnesses keep the network running: blocks, an election, a
//     reshare that names all four members, a contract deploy whose storage
//     proof is collected over gossip with a gated node serving GraphQL, and a
//     new TSS key generated through that contract.
//
//     DEVNET_PREPARAMS_DIR=$HOME/.cache/magi-devnet-preparams DEVNET_FASTBLOCKS=1 \
//     go test -v -run '^TestKeyNodeGateDevnet$' -timeout 100m ./tests/devnet/
func TestKeyNodeGateDevnet(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping devnet integration test in short mode")
	}
	cfg := tssTestConfig()
	cfg.Nodes = 4
	cfg.LogLevel = "error,tss=trace,p2p=info" // the gate logs "key-node gate on" at info
	cfg.SkipFunding = false                   // the contract deploy pays a 10 HBD fee on Hive
	cfg.GenesisNode = 4                       // genesis = last node (DefaultConfig invariant)
	d, ctx := startDevnet(t, cfg, 90*time.Minute)
	t.Cleanup(func() {
		if t.Failed() {
			tssDumpLogs(t, d, cfg.Nodes, "key-node gate|reshare|blame|InterceptSecured")
		}
	})
	keygen := waitForCommitment(t, d.MongoURI(), "keygen", 15*time.Minute)
	t.Logf("[gate] keygen at %d", keygen.BlockHeight)

	if ok, err := strangerConnects(t, d, ctx, 1); err != nil || !ok {
		t.Fatalf("control: a stranger could not connect to magi-1 before its gate was on (%v): the probe itself is broken", err)
	}

	for n := 1; n <= 3; n++ {
		turnOnKeyNodeGate(t, d, ctx, n)
	}
	for n := 1; n <= 4; n++ {
		logs, _ := d.Logs(ctx, fmt.Sprintf("magi-%d", n))
		if on, want := strings.Contains(logs, "key-node gate on"), n <= 3; on != want {
			t.Fatalf("magi-%d: gate on = %v, want %v", n, on, want)
		}
	}
	t.Log("[gate] magi-1..3 gated, magi-4 open")

	// The gate loads the committee at start and every minute (node wall clock).
	for n := 1; n <= 3; n++ {
		refused := false
		for i := 0; i < 12 && !refused; i++ {
			ok, err := strangerConnects(t, d, ctx, n)
			if err != nil {
				t.Fatalf("stranger probe of magi-%d: %v", n, err)
			}
			refused = !ok
			if !refused {
				time.Sleep(10 * time.Second) // wall: the node's 1-minute committee refresh
			}
		}
		if !refused {
			t.Fatalf("magi-%d (gated) still accepts a peer outside the committee after 2 minutes", n)
		}
	}
	if ok, err := strangerConnects(t, d, ctx, 4); err != nil || !ok {
		t.Fatalf("magi-4 (open) refused a stranger (%v): the gate leaked onto an ungated node", err)
	}
	t.Log("[gate] a stranger is refused by magi-1..3 and accepted by magi-4")

	head, _, err := d.LocalNodeInfo(ctx, 4)
	if err != nil {
		t.Fatalf("localNodeInfo: %v", err)
	}
	c, err := d.WaitForCommitment(ctx, 1, bson.M{"type": "reshare", "block_height": bson.M{"$gt": head}}, 25*time.Minute)
	if err != nil {
		t.Fatalf("no reshare with three gated witnesses: %v", err)
	}
	if named := namedIn(t, d, ctx, *c); len(named) != 4 {
		t.Fatalf("reshare at %d with three gated witnesses named %v, want all four", c.BlockHeight, named)
	}
	t.Logf("[gate] reshare at %d named all four", c.BlockHeight)

	wasm, err := BuildCallTssContract(ctx)
	if err != nil {
		t.Fatalf("building call-tss: %v", err)
	}
	id, err := d.DeployContract(ctx, ContractDeployOpts{WasmPath: wasm, Name: "gate-deploy", DeployerNode: 4, GQLNode: 1})
	if err != nil {
		t.Fatalf("contract deploy with three gated witnesses: %v", err)
	}
	if _, err := d.CallContract(ctx, 2, id, "tssCreate", `{"key_name":"gated","epochs":10}`); err != nil {
		t.Fatalf("tssCreate: %v", err)
	}
	if _, err := d.WaitForCommitment(ctx, 1, bson.M{"key_id": id + "-gated", "type": "keygen"}, 15*time.Minute); err != nil {
		t.Fatalf("a new TSS key among three gated witnesses was not generated: %v", err)
	}
	t.Logf("[gate] contract %s deployed through gated magi-1; its key generated", id)
}

// turnOnKeyNodeGate sets KeyNodeGate in a node's p2pConfig.json and restarts it,
// as an operator would, then waits for it to catch up.
func turnOnKeyNodeGate(t *testing.T, d *Devnet, ctx context.Context, n int) {
	t.Helper()
	path := fmt.Sprintf("/data/devnet/data-%d/config/p2pConfig.json", n)
	raw, err := exec.CommandContext(ctx, "docker", "exec", d.containerName(4), "cat", path).Output()
	if err != nil {
		t.Fatalf("reading magi-%d p2p config: %v", n, err)
	}
	conf := map[string]any{}
	if err := json.Unmarshal(raw, &conf); err != nil {
		t.Fatalf("magi-%d p2p config: %v", n, err)
	}
	conf["KeyNodeGate"] = true
	out, _ := json.MarshalIndent(conf, "", "  ")
	head, _, err := d.LocalNodeInfo(ctx, 4)
	if err != nil {
		t.Fatalf("localNodeInfo: %v", err)
	}
	if err := d.StopNode(ctx, n); err != nil {
		t.Fatalf("stopping magi-%d: %v", n, err)
	}
	if err := d.writeNodeConfigFile(ctx, n, "p2pConfig.json", out); err != nil {
		t.Fatalf("writing magi-%d p2p config: %v", n, err)
	}
	if err := d.StartNode(ctx, n); err != nil {
		t.Fatalf("starting magi-%d: %v", n, err)
	}
	if err := d.WaitForBlockProcessing(ctx, n, head+5, 10*time.Minute); err != nil {
		t.Fatalf("magi-%d did not catch up with its gate on: %v", n, err)
	}
}

// strangerConnects dials a node's p2p port with a fresh libp2p identity that is
// neither a committee member nor a bootstrap peer, and reports whether the
// connection is up a few seconds later.
func strangerConnects(t *testing.T, d *Devnet, ctx context.Context, node int) (bool, error) {
	t.Helper()
	pidStr, _ := latestWitnessRow(t, d, ctx, node, d.witnessAccount(node))["peer_id"].(string)
	pid, err := peer.Decode(pidStr)
	if err != nil {
		return false, fmt.Errorf("magi-%d witness peer id %q: %w", node, pidStr, err)
	}
	// The node's own listen port (p2pConfig.json; devnet-setup's -p2p-port
	// default, not the harness's published P2PBasePort) at its container IP.
	raw, err := exec.CommandContext(ctx, "docker", "exec", d.containerName(node), "cat", fmt.Sprintf("/data/devnet/data-%d/config/p2pConfig.json", node)).Output()
	if err != nil {
		return false, fmt.Errorf("magi-%d p2p config: %w", node, err)
	}
	var conf struct{ Port int }
	if err := json.Unmarshal(raw, &conf); err != nil || conf.Port == 0 {
		return false, fmt.Errorf("magi-%d p2p port: %v", node, err)
	}
	ip, err := d.containerIP(ctx, d.containerName(node))
	if err != nil {
		return false, err
	}
	h, err := libp2p.New(libp2p.NoListenAddrs)
	if err != nil {
		return false, err
	}
	defer h.Close()
	addr := multiaddr.StringCast(fmt.Sprintf("/ip4/%s/tcp/%d", ip, conf.Port))
	dctx, cancel := context.WithTimeout(ctx, 20*time.Second) // wall: one dial
	defer cancel()
	if err := h.Connect(dctx, peer.AddrInfo{ID: pid, Addrs: []multiaddr.Multiaddr{addr}}); err != nil {
		t.Logf("[gate] stranger -> magi-%d at %s: %v", node, addr, err)
		return false, nil
	}
	time.Sleep(3 * time.Second) // wall: a gated node drops the connection right after the handshake
	return h.Network().Connectedness(pid) == network.Connected, nil
}
