package main

import (
	"os"
	"testing"

	"github.com/vsc-eco/hivego"
)

// TestVerifyAgainstNodeLive asks a real Hive node to serialize the exact shape
// of transaction a paid contract update sends — a custom_json plus the fee
// transfer — and compares its bytes with ours. This is the only check that
// proves the digest hived will verify against; the golden vectors in
// legacy_serialize_test.go come from a second implementation, not from hived.
//
// Opt-in, because it needs the network:
//
//	HIVE_LIVE_CHECK=https://api.hive.blog go test ./cmd/contract-deployer/ -run Live -v
func TestVerifyAgainstNodeLive(t *testing.T) {
	uri := os.Getenv("HIVE_LIVE_CHECK")
	if uri == "" {
		t.Skip("set HIVE_LIVE_CHECK=<hive node url> to run")
	}

	tx := goldenTx(goldenCj(), hivego.TransferOperation{
		From: "vsc.dao", To: "vsc.gateway", Amount: "10.000 HBD", Memo: "",
	})
	digest, body, err := legacySigDigest(tx, goldenChainId)
	if err != nil {
		t.Fatalf("legacySigDigest: %v", err)
	}
	t.Logf("digest %x", digest)

	if err := verifyAgainstNode([]string{uri}, tx, body); err != nil {
		t.Fatalf("node disagrees with our serialization: %v", err)
	}

	// The same check must REJECT hivego's bytes, or it is not actually
	// comparing anything.
	hivegoBody, err := hivego.SerializeTx(tx)
	if err != nil {
		t.Fatalf("hivego.SerializeTx: %v", err)
	}
	if err := verifyAgainstNode([]string{uri}, tx, hivegoBody); err == nil {
		t.Fatal("the node check accepted hivego's (wrong) asset serialization")
	} else {
		t.Logf("correctly rejected hivego's bytes")
	}
}
