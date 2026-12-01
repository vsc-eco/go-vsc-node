package state_engine

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Every gate the chain sets on a contract call must also reach a contract that
// call reaches through contracts.call. The nested context is built from an
// explicit option list (execution-context.go, the New(...) after
// nextRecursion), so a new gate added only to ContractCallGatesFor silently
// skips nested calls: the 0.19.0 wasm admission guard first did exactly that.
func TestEveryContractCallGateReachesNestedCalls(t *testing.T) {
	gates, err := os.ReadFile("contract_call_gates.go")
	if err != nil {
		t.Fatal(err)
	}
	exec, err := os.ReadFile("../contract/execution-context/execution-context.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(gates)
	start := strings.Index(src, "func ContractCallGatesFor(")
	if start < 0 {
		t.Fatal("ContractCallGatesFor not found")
	}
	body := src[start:]
	body = body[:strings.Index(body, "\n}\n")]
	opt := regexp.MustCompile(`contract_execution_context\.(With[A-Za-z0-9]+)\(`)

	e := string(exec)
	from := strings.Index(e, "nextRecursion,")
	to := strings.Index(e[from:], "callPayload := payload")
	if from < 0 || to < 0 {
		t.Fatal("nested call option list not found in execution-context.go")
	}
	nested := e[from : from+to]

	seen := 0
	for _, m := range opt.FindAllStringSubmatch(body, -1) {
		seen++
		if !strings.Contains(nested, m[1]+"(") {
			t.Errorf("%s is set on the chain's contract calls but not propagated to nested calls (execution-context.go nested New options)", m[1])
		}
	}
	if seen < 17 {
		t.Fatalf("found %d gate options in ContractCallGatesFor, want >= 17: the parser no longer matches the file", seen)
	}
}
