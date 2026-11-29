package gqlgen

import (
	"strings"
	"testing"

	"vsc-node/modules/common/params"
)

// DRYRUN-PAYLOAD-CAP-1 (row 78): the chain refuses a contract-call payload over
// MAX_CONTRACT_PAYLOAD_SIZE (100 RC charged), so the dry run refuses it too,
// before reading any state. The limit itself is still accepted (the chain's
// check is ">").
func TestSimulateRefusesPayloadTheChainRefuses(t *testing.T) {
	call := func(n int) SimulateContractCallsInput {
		return SimulateContractCallsInput{
			RequiredAuths: []string{"hive:alice"},
			Calls: []SimulateContractCallInput{{
				ContractID: "vsc1test", Action: "setString", RcLimit: 1000,
				Payload: strings.Repeat("a", n),
			}},
		}
	}
	over := params.MAX_CONTRACT_PAYLOAD_SIZE + 810 // the devnet probe's 9,002 bytes
	msg, _ := runSimulate(call(over))
	if !strings.Contains(msg, "the chain refuses a contract call payload over") {
		t.Fatalf("a %d-byte payload (chain refuses over %d) was not refused by the dry run: err %q", over, params.MAX_CONTRACT_PAYLOAD_SIZE, msg)
	}
	msg, _ = runSimulate(call(params.MAX_CONTRACT_PAYLOAD_SIZE))
	if strings.Contains(msg, "payload is") {
		t.Fatalf("a payload of exactly the limit was refused: %q", msg)
	}
}
