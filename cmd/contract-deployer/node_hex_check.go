package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/vsc-eco/hivego"
)

// verifyAgainstNode asks a Hive node to serialize the transaction we are about
// to sign and compares its bytes with ours.
//
// Why this exists: hived derives the signing digest from its own binary form of
// the transaction. If our bytes differ by even one, the signature recovers to a
// key that does not exist and hived answers
//
//	Missing Active Authority <account> / Transaction failed to validate using
//	both new (hf26) and legacy serialization
//
// which reads exactly like a wrong key or a missing authority. For a multisig
// hand-off that is the worst possible failure: several people sign, the
// broadcast is refused, and the error points at the authority instead of at the
// bytes. This check settles it before anyone signs, with no key and no
// broadcast.
//
// hived returns the serialized SIGNED transaction, so its answer is our bytes
// plus the signatures vector — for an unsigned transaction, a single 0x00.
//
// A node that cannot answer is not treated as a failure: the check is a
// safety net, not a dependency. A node that answers with DIFFERENT bytes is.
func verifyAgainstNode(hiveURIs []string, tx hivego.HiveTransaction, ours []byte) error {
	wire, err := opsToWire(tx.Operations)
	if err != nil {
		return fmt.Errorf("encode operations for the node check: %w", err)
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "condenser_api.get_transaction_hex",
		"params": []any{map[string]any{
			"ref_block_num":    tx.RefBlockNum,
			"ref_block_prefix": tx.RefBlockPrefix,
			"expiration":       tx.Expiration,
			"operations":       wire,
			"extensions":       []string{},
			"signatures":       []string{},
		}},
	})
	if err != nil {
		return fmt.Errorf("encode the node check request: %w", err)
	}

	theirs, err := fetchTransactionHex(hiveURIs, payload)
	if err != nil {
		fmt.Println("note: could not cross-check serialization with the node:", err)
		fmt.Println("      proceeding on our own bytes")
		return nil
	}

	want := hex.EncodeToString(ours) + "00" // + empty signatures vector
	if strings.EqualFold(theirs, want) {
		return nil
	}
	return fmt.Errorf(
		"refusing to sign: our serialization does not match the node's.\n"+
			"  ours (+ empty signature vector): %s\n"+
			"  node:                            %s\n"+
			"A digest built from the wrong bytes is rejected as a MISSING AUTHORITY,\n"+
			"not as a serialization error, so do not read that as a key problem.\n"+
			"The usual cause is an asset field: hived writes HBD as \"SBD\" and HIVE as\n"+
			"\"STEEM\" (see legacy_serialize.go)",
		want,
		theirs,
	)
}

// fetchTransactionHex posts one JSON-RPC request, trying each node in turn, and
// returns the hex string.
func fetchTransactionHex(hiveURIs []string, payload []byte) (string, error) {
	if len(hiveURIs) == 0 {
		return "", fmt.Errorf("no hive node address configured")
	}
	var lastErr error
	for _, uri := range hiveURIs {
		hexStr, err := postTransactionHex(uri, payload)
		if err == nil {
			return hexStr, nil
		}
		lastErr = err
	}
	return "", lastErr
}

func postTransactionHex(address string, payload []byte) (string, error) {
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Post(address, "application/json", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s returned HTTP %d", address, resp.StatusCode)
	}

	var body struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", err
	}
	if len(body.Error) > 0 {
		return "", fmt.Errorf("node error: %s", strings.TrimSpace(string(body.Error)))
	}

	// Nodes answer either with a bare string or with {"hex": "..."}.
	var asString string
	if err := json.Unmarshal(body.Result, &asString); err == nil && asString != "" {
		return asString, nil
	}
	var asObject struct {
		Hex string `json:"hex"`
	}
	if err := json.Unmarshal(body.Result, &asObject); err == nil && asObject.Hex != "" {
		return asObject.Hex, nil
	}
	return "", fmt.Errorf("unexpected get_transaction_hex result: %s", string(body.Result))
}
