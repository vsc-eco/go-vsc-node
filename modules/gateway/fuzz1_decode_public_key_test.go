package gateway_test

// Audit finding FUZZ-1, fixed by hivego >= 3923c93 (bumped to 4d6efe6 in batch
// 0.20): hivego.DecodePublicKey panicked ("slice bounds out of range [-4:]") on
// a prefix-only public key such as "STM". A malicious or misconfigured witness
// could publish one as its GatewayKey, and the next gateway key rotation
// (multisig.keyRotation -> hiveCreator.UpdateAccount -> SerializeOp ->
// writePublicKey -> DecodePublicKey) panicked while serializing. It now returns
// an error, so the rotation round fails instead of the node.

import (
	"testing"

	"github.com/vsc-eco/hivego"
)

func TestFUZZ1_DecodePublicKeyRejectsShortInputs(t *testing.T) {
	for _, in := range []string{"STM", "STM1", "STM11", "STM111"} {
		in := in
		t.Run(in, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("DecodePublicKey(%q) panicked: %v", in, r)
				}
			}()
			if _, err := hivego.DecodePublicKey(in); err == nil {
				t.Fatalf("DecodePublicKey(%q) accepted a malformed key", in)
			}
		})
	}
}
