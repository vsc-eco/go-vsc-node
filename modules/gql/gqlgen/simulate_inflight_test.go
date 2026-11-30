package gqlgen

import (
	"context"
	"strings"
	"testing"
	"time"
)

// DRYRUN-CPU-UNBOUNDED-1: with every dry-run slot taken, a further dry run is
// refused as busy after simulateSlotWait, before it reads any state; a freed
// slot is taken again.
func TestSimulateConcurrencyIsBounded(t *testing.T) {
	old := simulateSlotWait
	simulateSlotWait = 50 * time.Millisecond
	defer func() { simulateSlotWait = old }()

	var held []func()
	for i := 0; i < cap(simulateSlots); i++ {
		rel, ok := acquireSimulateSlot(context.Background())
		if !ok {
			t.Fatalf("slot %d of %d not granted", i+1, cap(simulateSlots))
		}
		held = append(held, rel)
	}
	if _, ok := acquireSimulateSlot(context.Background()); ok {
		t.Fatalf("a slot was granted with all %d taken", cap(simulateSlots))
	}
	in := SimulateContractCallsInput{
		RequiredAuths: []string{"hive:alice"},
		Calls:         []SimulateContractCallInput{{ContractID: "vsc1test", Action: "noop", RcLimit: 1000}},
	}
	msg, panicked := runSimulate(in)
	if panicked != nil || !strings.Contains(msg, "dry runs busy") {
		t.Fatalf("with every slot taken the dry run was not refused as busy: err %q panic %v", msg, panicked)
	}
	held[0]()
	rel, ok := acquireSimulateSlot(context.Background())
	if !ok {
		t.Fatal("a freed slot was not granted")
	}
	rel()
	for _, r := range held[1:] {
		r()
	}
	if len(simulateSlots) != 0 {
		t.Fatalf("%d slots still held after every release", len(simulateSlots))
	}
}
