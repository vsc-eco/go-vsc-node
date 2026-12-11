package main

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/vsc-eco/hivego"
)

// Golden vectors produced independently by python-beem's deriveDigest (the
// implementation whose bytes were checked against hived's own
// condenser_api.get_transaction_hex), for the Hive mainnet chain id. They pin
// the one thing that cannot be caught locally: an asset-carrying transaction's
// digest. hivego's SerializeTx disagrees with all of them.
const (
	goldenChainId  = "beeab0de00000000000000000000000000000000000000000000000000000000"
	goldenRefNum   = 4242
	goldenRefPfx   = 4276993775
	goldenExpiry   = "2026-12-11T09:49:15"
	goldenCjJson   = `{"net_id":"vsc-mainnet","id":"vsc1BdZFXb8HdLptKUamNG4nL74hSb6UUBEiQA","name":"marketplace"}`
	goldenCjBody   = "9210efbeedfe1bc71b6b011201077673632e64616f00137673632e7570646174655f636f6e74726163745b7b226e65745f6964223a227673632d6d61696e6e6574222c226964223a227673633142645a4658623848644c70744b55616d4e47346e4c37346853623655554245695141222c226e616d65223a226d61726b6574706c616365227d00"
	goldenCjDigest = "7cf122e65cd65405ba6f8ed43496f9043eda6c65945cb43d8d6479bce6f7e35e"
	goldenCjTxId   = "7d4000c785b8915a315f993de1511b7d805f7ce7"

	goldenHbdBody   = "9210efbeedfe1bc71b6b0102077673632e64616f0b7673632e67617465776179102700000000000003534244000000000000"
	goldenHbdDigest = "6d47d046ef26c6cff73f058562b319211734d12b95f209544fbf1a7a5636178c"

	goldenHiveBody   = "9210efbeedfe1bc71b6b010205616c69636503626f62010000000000000003535445454d00000568656c6c6f00"
	goldenHiveDigest = "c0e44e8bffbb3f16e1115271d077ab8aba0cd29664e6e345c5d8b8c7ea188d4e"

	goldenBothBody   = "9210efbeedfe1bc71b6b021201077673632e64616f00137673632e7570646174655f636f6e74726163745b7b226e65745f6964223a227673632d6d61696e6e6574222c226964223a227673633142645a4658623848644c70744b55616d4e47346e4c37346853623655554245695141222c226e616d65223a226d61726b6574706c616365227d02077673632e64616f0b7673632e67617465776179102700000000000003534244000000000000"
	goldenBothDigest = "53b563d6e6a4cf770b01e316fc42a15df8da132b3a1381301c939c38b71b061e"
	goldenBothTxId   = "7072f822e0e481a48d0b6230b971f6453faee9a0"
)

func goldenTx(ops ...hivego.HiveOperation) hivego.HiveTransaction {
	return hivego.HiveTransaction{
		RefBlockNum:    goldenRefNum,
		RefBlockPrefix: goldenRefPfx,
		Expiration:     goldenExpiry,
		Operations:     ops,
	}
}

func goldenCj() hivego.CustomJsonOperation {
	return hivego.CustomJsonOperation{
		RequiredAuths:        []string{"vsc.dao"},
		RequiredPostingAuths: []string{},
		Id:                   "vsc.update_contract",
		Json:                 goldenCjJson,
	}
}

func TestSerializeTxLegacyGolden(t *testing.T) {
	cases := []struct {
		name   string
		tx     hivego.HiveTransaction
		body   string
		digest string
	}{
		{"custom_json only", goldenTx(goldenCj()), goldenCjBody, goldenCjDigest},
		{
			"transfer HBD (symbol on the wire is SBD)",
			goldenTx(hivego.TransferOperation{
				From: "vsc.dao", To: "vsc.gateway", Amount: "10.000 HBD", Memo: "",
			}),
			goldenHbdBody, goldenHbdDigest,
		},
		{
			"transfer HIVE with memo (symbol on the wire is STEEM)",
			goldenTx(hivego.TransferOperation{
				From: "alice", To: "bob", Amount: "0.001 HIVE", Memo: "hello",
			}),
			goldenHiveBody, goldenHiveDigest,
		},
		{
			"contract update: custom_json + fee transfer",
			goldenTx(goldenCj(), hivego.TransferOperation{
				From: "vsc.dao", To: "vsc.gateway", Amount: "10.000 HBD", Memo: "",
			}),
			goldenBothBody, goldenBothDigest,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			digest, body, err := legacySigDigest(tc.tx, goldenChainId)
			if err != nil {
				t.Fatalf("legacySigDigest: %v", err)
			}
			if got := hex.EncodeToString(body); got != tc.body {
				t.Errorf("serialized body mismatch:\n got  %s\n want %s", got, tc.body)
			}
			if got := hex.EncodeToString(digest); got != tc.digest {
				t.Errorf("digest mismatch:\n got  %s\n want %s", got, tc.digest)
			}
		})
	}
}

func TestLegacyTxIdGolden(t *testing.T) {
	for _, tc := range []struct {
		name string
		tx   hivego.HiveTransaction
		want string
	}{
		{"custom_json only", goldenTx(goldenCj()), goldenCjTxId},
		{"custom_json + fee transfer", goldenTx(goldenCj(), hivego.TransferOperation{
			From: "vsc.dao", To: "vsc.gateway", Amount: "10.000 HBD", Memo: "",
		}), goldenBothTxId},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := legacyTxId(tc.tx)
			if err != nil {
				t.Fatalf("legacyTxId: %v", err)
			}
			if got != tc.want {
				t.Fatalf("txid = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestHivegoDisagreesOnAssets documents WHY this serializer exists, and fails
// loudly if a future hivego fixes its asset form — at which point this package
// can delegate again. A custom_json (no asset) already agrees; a transfer does
// not.
func TestHivegoDisagreesOnAssets(t *testing.T) {
	cjTx := goldenTx(goldenCj())
	hivegoBody, err := hivego.SerializeTx(cjTx)
	if err != nil {
		t.Fatalf("hivego.SerializeTx: %v", err)
	}
	if got := hex.EncodeToString(hivegoBody); got != goldenCjBody {
		t.Errorf("hivego no longer agrees on an asset-free transaction:\n got  %s\n want %s", got, goldenCjBody)
	}

	feeTx := goldenTx(goldenCj(), hivego.TransferOperation{
		From: "vsc.dao", To: "vsc.gateway", Amount: "10.000 HBD", Memo: "",
	})
	hivegoFee, err := hivego.SerializeTx(feeTx)
	if err != nil {
		t.Fatalf("hivego.SerializeTx: %v", err)
	}
	if hex.EncodeToString(hivegoFee) == goldenBothBody {
		t.Fatal("hivego now serializes assets the way hived does — drop legacy_serialize.go and use hivego.SerializeTx")
	}
}

func TestAppendLegacyAssetRejects(t *testing.T) {
	cases := []struct {
		asset string
		want  string
	}{
		{"10.000 XYZ", "unsupported asset symbol"},
		{"10.000", "invalid asset"},
		{"10.0001 HBD", "more than 3 decimal places"},
		{"1.2.3 HBD", "invalid amount"},
		{"abc HBD", "parse amount"},
	}
	for _, tc := range cases {
		t.Run(tc.asset, func(t *testing.T) {
			tx := goldenTx(hivego.TransferOperation{
				From: "a", To: "b", Amount: tc.asset, Memo: "",
			})
			_, _, err := legacySigDigest(tx, goldenChainId)
			if err == nil {
				t.Fatalf("expected %q to be rejected", tc.asset)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

// An operation the tool does not emit must be a hard error: silently dropping
// it would sign bytes that differ from what gets broadcast.
func TestAppendLegacyOpRejectsUnknown(t *testing.T) {
	tx := goldenTx(hivego.ClaimAccountOperation{Creator: "alice", Fee: "0.000 HIVE"})
	if _, _, err := legacySigDigest(tx, goldenChainId); err == nil {
		t.Fatal("expected an unsupported operation to be rejected")
	}
}

func TestLegacySigDigestRejectsBadChainId(t *testing.T) {
	if _, _, err := legacySigDigest(goldenTx(goldenCj()), "not-hex"); err == nil {
		t.Fatal("expected a non-hex chain id to be rejected")
	}
	if _, _, err := legacySigDigest(goldenTx(goldenCj()), "abc"); err == nil {
		t.Fatal("expected an odd-length chain id to be rejected")
	}
}
