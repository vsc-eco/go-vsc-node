package state_engine

import (
	"testing"

	"vsc-node/modules/common"
	transactionpool "vsc-node/modules/transaction-pool"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

// H7 TX-MALLEABILITY-1 / L2-DOUBLE-EXEC-1 (master row 6, HIGH). One signed L2
// body, submitted as two encodings: canonical and an indefinite-length top-level
// map (0xBF ... 0xFF). Both decode to the same transaction; their submitted
// CIDs (the old in-block dedup key, tx.Cid()) differ, so a rogue producer that
// lists both runs the victim's op twice. From 0.17.0 apply dedups on the
// canonical content CID and on (signers, nonce).

func malleatedPair(t *testing.T) (*OffchainTransaction, *OffchainTransaction) {
	t.Helper()
	body := OffchainTransaction{VSCTransactionShell: transactionpool.VSCTransactionShell{
		Type: "vsc-tx", Version: "0.2",
		Headers: transactionpool.VSCTransactionHeader{Nonce: 7, RequiredAuths: []string{"did:key:z6MkVictim"}, RcLimit: 500, NetId: "vsc-mainnet"},
		Tx:      []transactionpool.VSCTransactionOp{{Type: "transfer", Payload: []byte(`{"to":"hive:mallory","amount":"1000","asset":"hbd"}`)}},
	}}
	canon, err := common.EncodeDagCbor(body)
	if err != nil {
		t.Fatal(err)
	}
	if canon[0]&0xE0 != 0xA0 || canon[0] == 0xBF {
		t.Fatalf("expected a definite-length map header, got %x", canon[0])
	}
	// Re-encode the top-level map header as indefinite-length.
	hdrLen := 1
	switch canon[0] & 0x1F {
	case 24:
		hdrLen = 2
	case 25:
		hdrLen = 3
	}
	variant := append([]byte{0xBF}, canon[hdrLen:]...)
	variant = append(variant, 0xFF)
	pfx := cid.Prefix{Version: 1, Codec: cid.DagCBOR, MhType: mh.SHA2_256, MhLength: -1}
	mk := func(b []byte) *OffchainTransaction {
		c, _ := pfx.Sum(b)
		tx := &OffchainTransaction{TxId: c.String()}
		if err := tx.Decode(b); err != nil {
			t.Fatalf("decode %x...: %v", b[:4], err)
		}
		return tx
	}
	return mk(canon), mk(variant)
}

func TestH7_MalleatedEncodingsShareContentNotId(t *testing.T) {
	a, b := malleatedPair(t)
	if a.Cid().String() == b.Cid().String() {
		t.Fatal("setup: the two encodings must have different submitted CIDs")
	}
	ba, _ := a.ToBlock()
	bb, _ := b.ToBlock()
	if ba.Cid() != bb.Cid() {
		t.Fatal("setup: both encodings must re-canonicalise to the same signed body")
	}
	// The pre-0.17 key (seenTxIds on tx.Cid()) admits both: that is the bug.
	seen := map[string]bool{}
	admitted := 0
	for _, tx := range []*OffchainTransaction{a, b} {
		if !seen[tx.Cid().String()] {
			seen[tx.Cid().String()] = true
			admitted++
		}
	}
	if admitted != 2 {
		t.Fatalf("old key admitted %d", admitted)
	}
}

func TestH7_ApplyDedupRunsOneSignedBodyOnce(t *testing.T) {
	a, b := malleatedPair(t)
	d := newApplyDedup()
	if ok, why := d.admit(a); !ok {
		t.Fatalf("first encoding refused: %s", why)
	}
	if ok, _ := d.admit(b); ok {
		t.Fatal("the malleated second encoding of the same signed tx was admitted: it would run twice")
	}
	// Same signers + nonce, different content (a second honest-looking tx at the
	// same nonce, NONCE-EQUAL-DOUBLE-1): also once per block.
	c := *a
	c.Tx = append([]transactionpool.VSCTransactionOp{}, a.Tx...)
	c.Tx[0].Payload = []byte(`{"to":"hive:mallory","amount":"999","asset":"hbd"}`)
	if ok, _ := d.admit(&c); ok {
		t.Fatal("a second tx with the same signers and nonce was admitted in one block")
	}
	// A different nonce from the same signers is fine.
	e := c
	e.Headers.Nonce = 8
	if ok, why := d.admit(&e); !ok {
		t.Fatalf("next nonce refused: %s", why)
	}
}
