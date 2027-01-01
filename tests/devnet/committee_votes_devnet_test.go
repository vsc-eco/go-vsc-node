package devnet

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// votePost is one committee post on Hive: how many members signed it and how
// many secp256k1 signatures it carries behind the BLS aggregate.
type votePost struct {
	Block        uint64
	Id           string
	Signers, Two int
	Size         int
}

// votePosts reads the elections, key commitments and L2 blocks posted after
// `from`, and returns the last Hive block it read.
func votePosts(t *testing.T, d *Devnet, from uint64) (posts []votePost, last uint64) {
	t.Helper()
	var props struct {
		Head uint64 `json:"head_block_number"`
	}
	gwHiveRPC(t, d, "condenser_api.get_dynamic_global_properties", []any{}, &props)
	add := func(block uint64, id string, size int, sig, bv string) {
		s, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(sig, "="))
		b, err2 := base64.RawURLEncoding.DecodeString(strings.TrimRight(bv, "="))
		if err != nil || err2 != nil || len(s) < 96 || (len(s)-96)%65 != 0 {
			t.Errorf("RESULT %s in block %d: unreadable signature (%d bytes)", id, block, len(s))
			return
		}
		n := 0
		bits := new(big.Int).SetBytes(b)
		for i := range bits.BitLen() {
			n += int(bits.Bit(i))
		}
		posts = append(posts, votePost{block, id, n, (len(s) - 96) / 65, size})
	}
	type circuit struct {
		Sig string `json:"sig"`
		Bv  string `json:"bv"`
	}
	for last = from; last < props.Head; {
		var out struct {
			Blocks []struct {
				Transactions []struct {
					Operations []struct {
						Value struct {
							Id   string `json:"id"`
							Json string `json:"json"`
						} `json:"value"`
					} `json:"operations"`
				} `json:"transactions"`
			} `json:"blocks"`
		}
		gwHiveRPC(t, d, "block_api.get_block_range", map[string]any{"starting_block_num": last + 1, "count": min(props.Head-last, 100)}, &out)
		if len(out.Blocks) == 0 {
			break
		}
		for i, b := range out.Blocks {
			block := last + 1 + uint64(i)
			for _, tx := range b.Transactions {
				for _, op := range tx.Operations {
					j, size := []byte(op.Value.Json), len(op.Value.Json)
					switch op.Value.Id {
					case "vsc.election_result":
						var e struct {
							Signature circuit `json:"signature"`
						}
						if json.Unmarshal(j, &e) == nil && e.Signature.Sig != "" {
							add(block, op.Value.Id, size, e.Signature.Sig, e.Signature.Bv)
						}
					case "vsc.produce_block":
						var e struct {
							SignedBlock struct {
								Signature circuit `json:"signature"`
							} `json:"signed_block"`
						}
						if json.Unmarshal(j, &e) == nil {
							add(block, op.Value.Id, size, e.SignedBlock.Signature.Sig, e.SignedBlock.Signature.Bv)
						}
					case "vsc.tss_commitment":
						var e []struct {
							Signature string `json:"signature"`
							BitSet    string `json:"bv"`
							Alt       string `json:"bit_set"`
						}
						if json.Unmarshal(j, &e) == nil {
							for _, c := range e {
								add(block, op.Value.Id, size, c.Signature, c.BitSet+c.Alt)
							}
						}
					}
				}
			}
		}
		last += uint64(len(out.Blocks))
	}
	return posts, last
}

var votePostIds = []string{"vsc.election_result", "vsc.produce_block", "vsc.tss_commitment"}

// logVotePosts counts the posts with and without the list, and fails on a list
// that does not hold one signature per signer.
func logVotePosts(t *testing.T, label string, posts []votePost) (with, without map[string]int) {
	t.Helper()
	with, without = map[string]int{}, map[string]int{}
	size := map[string]int{}
	for _, p := range posts {
		size[p.Id] = max(size[p.Id], p.Size)
		switch p.Two {
		case 0:
			without[p.Id]++
		case p.Signers:
			with[p.Id]++
		default:
			t.Errorf("%s: %s in block %d has %d signers and %d signatures", label, p.Id, p.Block, p.Signers, p.Two)
		}
	}
	for _, id := range votePostIds {
		t.Logf("RESULT %s: %s: %d with the list, %d without, largest %d bytes", label, id, with[id], without[id], size[id])
	}
	return with, without
}

type voteElection struct {
	Epoch       uint64 `bson:"epoch"`
	Data        string `bson:"data"`
	Protocol    uint64 `bson:"protocol_version"`
	BlockHeight uint64 `bson:"block_height"`
	Members     []struct {
		Account    string `bson:"account"`
		GatewayKey string `bson:"gatewaykey"`
	} `bson:"members"`
}

func (e voteElection) keys() (out []string) {
	for _, m := range e.Members {
		if m.GatewayKey != "" {
			out = append(out, m.GatewayKey)
		}
	}
	sort.Strings(out)
	return out
}

func voteElections(t *testing.T, d *Devnet, ctx context.Context, node int) map[uint64]voteElection {
	t.Helper()
	client, err := d.mongoClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	cur, err := client.Database(d.nodeDbName(node)).Collection("elections").Find(ctx, bson.M{}, options.Find().SetSort(bson.M{"epoch": 1}))
	if err != nil {
		t.Fatal(err)
	}
	var rows []voteElection
	if err := cur.All(ctx, &rows); err != nil {
		t.Fatal(err)
	}
	out := map[uint64]voteElection{}
	for _, r := range rows {
		out[r.Epoch] = r
	}
	return out
}

func latestVoteElection(m map[uint64]voteElection) (e voteElection) {
	for _, x := range m {
		if x.Epoch >= e.Epoch {
			e = x
		}
	}
	return e
}

func votesConfig(floor uint64) *Config {
	cfg := tssTestConfig()
	cfg.Nodes = 9 // the gateway rotates its keys only with 8 or more
	cfg.StartBatch = 5
	cfg.SkipFunding = false
	cfg.LogLevel = "error,ep=info,tss=info,gateway=info,se=warn,bp=warn"
	cp := cfg.SysConfigOverrides.ConsensusParams
	cp.ConsensusVersionFloorMajor = 0
	cp.ConsensusVersionFloorConsensus = floor
	cp.ConsensusVersionFloorEpoch = 1
	cfg.MagiEnv = map[string]string{"VSC_GATEWAY_ROTATION_INTERVAL": "20", "VSC_GATEWAY_ACTION_INTERVAL": "20"}
	return cfg
}

// voteEpochs waits for n more elections on the listed nodes.
func voteEpochs(t *testing.T, d *Devnet, ctx context.Context, label string, n uint64, nodes ...int) {
	t.Helper()
	// From the stored elections: localNodeInfo is one behind when one just landed.
	start, at := latestVoteElection(voteElections(t, d, ctx, nodes[0])).Epoch, devnetNow()
	for _, node := range nodes {
		if err := d.waitForElectionEpoch(ctx, node, start+n, 25*time.Minute); err != nil {
			t.Fatalf("RESULT %s: %v", label, err)
		}
	}
	t.Logf("RESULT %s: epochs %d to %d in %s", label, start, start+n, devnetSince(at).Round(time.Second))
}

// votePayout sends HBD out through the gateway wallet.
func votePayout(t *testing.T, d *Devnet, label string) {
	t.Helper()
	to := d.witnessAccount(2)
	before, at := gwL1Hbd(t, d, to), devnetNow()
	if _, err := d.Withdraw(1, to, "1.000", "hbd", label); err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	for end := devnetNow().Add(8 * time.Minute); devnetNow().Before(end); devnetSleep(5 * time.Second) {
		if gwL1Hbd(t, d, to) >= before+1000 {
			t.Logf("RESULT %s: paid out on Hive after %s", label, devnetSince(at).Round(time.Second))
			return
		}
	}
	t.Errorf("RESULT %s: not paid out within 8 minutes", label)
}

func voteDeploy(t *testing.T, d *Devnet, ctx context.Context, wasm, label string) {
	t.Helper()
	id, err := d.DeployContract(ctx, ContractDeployOpts{WasmPath: wasm, Name: "votes", DeployerNode: 1, GQLNode: 2})
	if err != nil {
		t.Errorf("RESULT %s: contract not deployed: %v", label, err)
		return
	}
	if _, err := d.CallContract(ctx, 2, id, "init", `{"start_height":1}`); err != nil {
		t.Fatal(err)
	}
	client, err := d.mongoClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	for end := devnetNow().Add(4 * time.Minute); devnetNow().Before(end); devnetSleep(5 * time.Second) {
		n, _ := client.Database(d.nodeDbName(3)).Collection("contracts").CountDocuments(ctx, bson.M{"id": id})
		if n > 0 {
			t.Logf("RESULT %s: contract %s deployed, its storage proof was accepted", label, id)
			return
		}
	}
	t.Errorf("RESULT %s: contract %s never appeared on node 3", label, id)
}

func reshareCount(t *testing.T, d *Devnet, ctx context.Context) int {
	c, err := d.GetCommitments(ctx, 1, bson.M{"key_id": "test-key-main", "type": "reshare"})
	if err != nil {
		t.Logf("commitments: %v", err)
	}
	return len(c)
}

// TestCommitteeVotesRollout is the whole upgrade: three of nine nodes still run
// CV_OLD_DIR (the build before) while the chain is on 0.21, then they upgrade one
// after the other, 0.22 is voted in, the elections list the keys and every post
// carries the list, and at the end the nodes and the gateway wallet move to the
// new keys. Elections, L2 blocks, key commitments and payouts go on throughout.
func TestCommitteeVotesRollout(t *testing.T) {
	old := os.Getenv("CV_OLD_DIR")
	if old == "" {
		t.Skip("CV_OLD_DIR (a checkout of the build before) is not set")
	}
	wasm, err := BuildBtcStubContract(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	cfg := votesConfig(21)
	cfg.OldCodeSourceDir, cfg.OldCodeNodes, cfg.OldCodeSysconfig = old, []int{7, 8, 9}, true
	d, ctx := startDevnet(t, cfg, 80*time.Minute)
	if err := d.waitForElectionEpoch(ctx, 1, 2, 20*time.Minute); err != nil {
		t.Fatal(err)
	}
	if v := vfActiveConsensus(d, ctx); v != 21 {
		t.Fatalf("active consensus 0.%d, want 0.21", v)
	}
	if _, err := d.Deposit(ctx, 1, "20.000", "hbd"); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	for end := devnetNow().Add(5 * time.Minute); ; devnetSleep(5 * time.Second) {
		if b, err := d.GetAccountBalance(ctx, 1, "hive:"+d.witnessAccount(1)); err == nil && b.Hbd >= 20_000 {
			break
		}
		if devnetNow().After(end) {
			t.Fatal("deposit never credited")
		}
	}

	// 1. Mixed fleet on 0.21: everything as before, no list anywhere.
	voteEpochs(t, d, ctx, "MIXED", 3, 1, 7)
	votePayout(t, d, "MIXED payout")
	posts, at := votePosts(t, d, 0)
	with, without := logVotePosts(t, "MIXED", posts)
	for _, id := range votePostIds {
		if with[id] != 0 || without[id] == 0 {
			t.Errorf("MIXED: %s: %d with, %d without the list", id, with[id], without[id])
		}
	}

	// 2. The rest upgrades, 0.22 is voted in.
	for _, n := range []int{7, 8, 9} {
		if err := d.rhUpgradeNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		devnetSleep(20 * time.Second)
	}
	_, epoch, _ := d.LocalNodeInfo(ctx, 1)
	if _, err := d.proposeConsensusVersion(1, 0, 22, epoch+2); err != nil {
		t.Fatal(err)
	}
	for end := devnetNow().Add(15 * time.Minute); vfActiveConsensus(d, ctx) != 22; devnetSleep(5 * time.Second) {
		if devnetNow().After(end) {
			t.Fatal("RESULT 0.22 never became active")
		}
	}
	voteEpochs(t, d, ctx, "ACTIVATED", 1, 1, 7)
	els := voteElections(t, d, ctx, 1)
	var first voteElection
	for e := uint64(1); e <= latestVoteElection(els).Epoch; e++ {
		if len(els[e].keys()) > 0 {
			first = els[e]
			break
		}
	}
	if first.Epoch == 0 || len(first.keys()) != len(first.Members) || els[first.Epoch-1].Protocol != 22 {
		t.Fatalf("RESULT first election with keys: %+v, before it 0.%d", first, els[first.Epoch-1].Protocol)
	}
	t.Logf("RESULT ACTIVATED: 0.22 active from epoch %d, epoch %d lists %d keys", first.Epoch-1, first.Epoch, len(first.keys()))
	reshares := reshareCount(t, d, ctx)
	voteEpochs(t, d, ctx, "LIST", 4, 1, 7)
	votePayout(t, d, "LIST payout")
	voteDeploy(t, d, ctx, wasm, "LIST deploy")
	posts, at = votePosts(t, d, at)
	var after []votePost
	for _, p := range posts {
		if p.Block > first.BlockHeight+20 { // one slot, and commitments made just before
			after = append(after, p)
		}
	}
	with, without = logVotePosts(t, "LIST", after)
	for _, id := range votePostIds {
		if with[id] == 0 || without[id] != 0 {
			t.Errorf("LIST: %s: %d with, %d without the list", id, with[id], without[id])
		}
	}
	if n := reshareCount(t, d, ctx); n <= reshares {
		t.Errorf("LIST: no reshare landed (%d before, %d now)", reshares, n)
	}

	// 3. The nodes announce their new key (a restart, instead of waiting a day).
	oldKeys := latestVoteElection(voteElections(t, d, ctx, 1)).keys()
	for n := 1; n <= 9; n++ {
		if err := d.StopNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		if err := d.StartNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		devnetSleep(15 * time.Second)
		if n == 5 {
			voteEpochs(t, d, ctx, "NEW KEYS, half way", 2, 6, 7)
			votePayout(t, d, "NEW KEYS, half way, payout")
		}
	}
	voteEpochs(t, d, ctx, "NEW KEYS", 4, 1, 7)
	newKeys := latestVoteElection(voteElections(t, d, ctx, 1)).keys()
	same := 0
	for _, k := range newKeys {
		if strings.Contains(strings.Join(oldKeys, " "), k) {
			same++
		}
	}
	_, wallet := gwActiveWeights(t, d)
	onWallet := 0
	for _, k := range newKeys {
		if _, ok := wallet[k]; ok {
			onWallet++
		}
	}
	t.Logf("RESULT NEW KEYS: %d keys listed, %d of them old, %d on the gateway wallet", len(newKeys), same, onWallet)
	if len(newKeys) != 9 || same != 0 || onWallet != 9 {
		t.Error("not every node moved to its new key")
	}
	votePayout(t, d, "NEW KEYS payout")

	posts, _ = votePosts(t, d, at)
	with, without = logVotePosts(t, "NEW KEYS", posts)
	for _, id := range votePostIds {
		if with[id] == 0 || without[id] != 0 {
			t.Errorf("NEW KEYS: %s: %d with, %d without the list", id, with[id], without[id])
		}
	}
	t.Logf("RESULT reshares landed: %d", reshareCount(t, d, ctx))
	sameElections(t, d, ctx)
}

// sameElections: nodes 1 and 7 stored the same elections.
func sameElections(t *testing.T, d *Devnet, ctx context.Context) {
	t.Helper()
	a, b := voteElections(t, d, ctx, 1), voteElections(t, d, ctx, 7)
	n := 0
	for e, x := range a {
		if y, ok := b[e]; ok {
			n++
			if x.Data != y.Data || fmt.Sprint(x.keys()) != fmt.Sprint(y.keys()) {
				t.Errorf("epoch %d differs between node 1 and 7", e)
			}
		}
	}
	t.Logf("RESULT %d elections the same on nodes 1 and 7", n)
}

// TestCommitteeVotesTwoOff: seven of nine nodes, the fewest above 2/3, keep the
// chain going: elections, L2 blocks, payouts. DEVNET_FLOOR_CONSENSUS=21 runs the
// same without vote keys. The election interval leaves room for one more attempt
// at the same anchor (electionAnchorAt), as on mainnet: with the 20 blocks of the
// other tests every overdue attempt is a step and misses the signers one block
// behind.
func TestCommitteeVotesTwoOff(t *testing.T) {
	floor := uint64(22)
	if os.Getenv("DEVNET_FLOOR_CONSENSUS") == "21" {
		floor = 21
	}
	cfg := votesConfig(floor)
	cfg.SysConfigOverrides.ConsensusParams.ElectionInterval = 90
	d, ctx := startDevnet(t, cfg, 80*time.Minute)
	if err := d.waitForElectionEpoch(ctx, 1, 3, 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Deposit(ctx, 1, "20.000", "hbd"); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	_, at := votePosts(t, d, 0)
	for _, n := range []int{8, 9} {
		if err := d.StopNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	voteEpochs(t, d, ctx, "TWO OFF", 3, 1, 7)
	votePayout(t, d, "TWO OFF payout")
	posts, _ := votePosts(t, d, at)
	with, without := logVotePosts(t, "TWO OFF", posts)
	for _, id := range []string{"vsc.election_result", "vsc.produce_block"} {
		if n, other := with[id], without[id]; (floor == 22) != (n > 0) || (floor == 22) != (other == 0) {
			t.Errorf("TWO OFF: %s: %d with, %d without the list", id, n, other)
		}
	}
	sameElections(t, d, ctx)
}
