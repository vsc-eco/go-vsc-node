package gateway

import (
	"context"
	"encoding/json"
	mrand "math/rand"
	"slices"
	"testing"
	"time"

	"vsc-node/modules/common"
	systemconfig "vsc-node/modules/common/system-config"

	"github.com/vsc-eco/hivego"
)

type walletClient struct{ keys *[]string }

func (w walletClient) GetAccount([]string) ([]hivego.AccountData, error) {
	a := hivego.AccountData{}
	for _, k := range *w.keys {
		a.Owner.KeyAuths = append(a.Owner.KeyAuths, []interface{}{k, float64(1)})
	}
	a.Owner.WeightThreshold = (len(*w.keys)*2 + 2) / 3
	return []hivego.AccountData{a}, nil
}

type hoNode struct {
	ms            *MultiSig
	old, new      string
	announce      string
	before0_22    bool // answers with the old key alone
	onlyTheNewKey bool // a build that forgot the old key
}

func hoCommittee(t *testing.T, wallet *[]string) []*hoNode {
	t.Helper()
	out := make([]*hoNode, 18)
	for i := range out {
		id := common.NewIdentityConfig(t.TempDir())
		if err := id.Init(); err != nil {
			t.Fatal(err)
		}
		o, n, err := id.GatewayKeys()
		if err != nil {
			t.Fatal(err)
		}
		sc := systemconfig.MainnetConfig()
		nd := &hoNode{old: *o.GetPublicKeyString(), new: *n.GetPublicKeyString(),
			ms: &MultiSig{sconf: sc, identity: id, accountClient: walletClient{wallet}, msgChan: map[string]chan *p2pMessage{},
				hiveClient: &hivego.HiveRpcNode{ChainID: sc.HiveChainId()}}}
		nd.announce = nd.old
		*wallet = append(*wallet, nd.old)
		out[i] = nd
	}
	return out
}

// sign runs one wallet signature through the leader's collector and returns the
// weight it reaches, stopping at the wallet's threshold (12 of 18).
func hoSign(t *testing.T, nodes []*hoNode) (uint64, []string) {
	t.Helper()
	leader := nodes[0].ms
	tx := hivego.HiveTransaction{Expiration: time.Now().Add(time.Minute).UTC().Format("2006-01-02T15:04:05")}
	txId, err := tx.GenerateTrxId()
	if err != nil {
		t.Fatal(err)
	}
	leader.setMsgChan(txId)
	defer leader.deleteMsgChan(txId)
	ch := leader.getMsgChan(txId)
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	go func() {
		for _, n := range nodes {
			r, err := n.ms.signResponse(tx, txId)
			if err != nil {
				t.Error(err)
			}
			if n.before0_22 {
				r.NextSig = ""
			}
			if n.onlyTheNewKey {
				r.Sig, r.NextSig = r.NextSig, ""
			}
			b, _ := json.Marshal(r)
			select {
			case ch <- &p2pMessage{Type: "sign_response", Data: string(b)}:
			case <-ctx.Done():
				return
			}
		}
	}()
	sigs, weight, _ := leader.waitForSigs(ctx, tx, txId)
	return weight, sigs
}

func rotate(nodes []*hoNode, wallet *[]string) {
	next := []string{}
	for _, n := range nodes {
		next = append(next, n.announce)
	}
	*wallet = next
}

func TestHandover_EveryStepCanSign(t *testing.T) {
	for round := 0; round < 5; round++ {
		wallet := []string{}
		nodes := hoCommittee(t, &wallet)
		order := mrand.Perm(18)
		for len(order) > 0 { // between two rotations 1 to 18 nodes switch
			k := 1 + mrand.Intn(len(order))
			for _, i := range order[:k] {
				nodes[i].announce = nodes[i].new
			}
			order = order[k:]
			for _, when := range []string{"before", "after"} {
				w, sigs := hoSign(t, nodes)
				if w != 12 || len(sigs) != 12 {
					t.Fatalf("%s the rotation: weight %d from %d signatures, want 12", when, w, len(sigs))
				}
				if when == "before" {
					rotate(nodes, &wallet)
				}
			}
		}
		for _, n := range nodes {
			if slices.Contains(wallet, n.old) || !slices.Contains(wallet, n.new) {
				t.Fatal("an old key is still on the wallet")
			}
		}
	}
}

func TestHandover_WithNodesOfToday(t *testing.T) {
	wallet := []string{}
	nodes := hoCommittee(t, &wallet)
	for i := range nodes[:9] {
		nodes[17-i].before0_22 = true
	}
	w, _ := hoSign(t, nodes)
	t.Logf("RESULT 9 nodes of today, 9 new ones, old keys on the wallet: weight %d of 12", w)
	if w != 12 {
		t.Fatal("cannot sign")
	}
	// What 0.23 before everybody runs 0.22 would do: hence the order of releases.
	for _, n := range nodes {
		n.announce = n.new
	}
	rotate(nodes, &wallet)
	w, _ = hoSign(t, nodes)
	t.Logf("RESULT 9 nodes of today, new keys on the wallet: weight %d of 12", w)
	if w != 9 {
		t.Fatal("control")
	}
	wallet = nil
	for _, n := range nodes {
		n.before0_22, n.onlyTheNewKey = false, true
		wallet = append(wallet, n.old)
	}
	w, _ = hoSign(t, nodes)
	t.Logf("RESULT new key alone, old keys on the wallet: weight %d of 12", w)
	if w != 0 {
		t.Fatal("control")
	}
}
