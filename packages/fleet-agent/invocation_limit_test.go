package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/TITOCHAN2023/fleetForAgent/internal/receipts"
)

func typeEnvelope(id string) Envelope {
	return Envelope{Type: "desktop_action", Corr: id, Body: map[string]any{"action": "type", "text": id}}
}

func TestInputCommandsAreUnlimitedAndNeverRepeat(t *testing.T) {
	for _, stored := range []bool{true, false} {
		t.Run(fmt.Sprintf("stored=%v", stored), func(t *testing.T) {
			dir := t.TempDir()
			backend := &fakeDesk{}
			a := &Agent{enabled: true, permit: PermitAllow, backend: backend}
			if stored {
				ledger, err := receipts.Open(dir, nil)
				if err != nil {
					t.Fatal(err)
				}
				a.invocationReceipts = ledger
			}
			var reply Envelope
			sink := func(_ context.Context, e Envelope) error { reply = e; return nil }
			const n = 1100
			for i := 0; i < n; i++ {
				receipt, leader, err := a.claimInvocation(fmt.Sprintf("c%d", i), digestOperation("same"), Envelope{})
				if err != nil || !leader {
					t.Fatalf("command %d refused: %v", i, err)
				}
				a.completePluginInvocation(fmt.Sprintf("c%d", i), Envelope{Type: "result", Body: map[string]any{"n": float64(i)}})
				<-receipt.Done
			}
			held := 0
			for _, r := range a.pluginInvocations {
				if !r.Evicted {
					held++
				}
			}
			if held > maxInvocationReplies {
				t.Fatalf("%d replies held in memory", held)
			}
			for i := 0; i < n; i++ {
				if _, leader, _ := a.claimInvocation(fmt.Sprintf("c%d", i), digestOperation("same"), Envelope{}); leader {
					t.Fatalf("command %d ran twice", i)
				}
			}
			receipt, _, err := a.claimInvocation(fmt.Sprintf("c%d", n-1), digestOperation("same"), Envelope{})
			if err != nil || receipt.Envelope.Body["n"] != float64(n-1) {
				t.Fatalf("recent reply lost: %v", err)
			}
			a.dispatchInput(inputTestContext("owner"), sink, typeEnvelope("after"))
			a.dispatchInput(inputTestContext("owner"), sink, typeEnvelope("after"))
			if reply.Body["ok"] != true || len(backend.typed) != 1 {
				t.Fatalf("real input after %d commands: %+v typed=%v", n, reply, backend.typed)
			}
		})
	}
}

func TestConcurrentCommandsAreUnlimited(t *testing.T) {
	dir := t.TempDir()
	ledger, err := receipts.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{invocationReceipts: ledger}
	const n = 600
	digest := digestOperation("same")
	each := func(f func(id string)) {
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); f(fmt.Sprintf("c%d", i)) }()
		}
		wg.Wait()
	}
	// All of them are running at once before any finishes.
	each(func(id string) {
		if _, leader, err := a.claimInvocation(id, digest, Envelope{}); err != nil || !leader {
			t.Errorf("%s refused: %v", id, err)
		}
	})
	each(func(id string) {
		if _, leader, err := a.claimInvocation(id, digest, Envelope{}); err != nil || leader {
			t.Errorf("%s ran twice while running: %v", id, err)
		}
	})
	each(func(id string) {
		env := a.completePluginInvocation(id, Envelope{Type: "result", Body: map[string]any{"ok": true}})
		if env.Body["ok"] != true {
			t.Errorf("%s: %+v", id, env.Body)
		}
	})
	ledger.Close()
	if ledger, err = receipts.Open(dir, nil); err != nil {
		t.Fatal(err)
	}
	a = &Agent{invocationReceipts: ledger}
	each(func(id string) {
		if _, leader, _ := a.claimInvocation(id, digest, Envelope{}); leader {
			t.Errorf("%s ran twice after restart", id)
		}
	})
}

func TestRecoverableRunsHaveNoReceiptLimit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "operations")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4096; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.json", i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "new.json")
	row := operationReceipt{Version: 1, Input: digestOperation("x"), Status: "running"}
	if err := writeOperation(path, row, true); err != nil {
		t.Fatal(err)
	}
	if err := writeOperation(path, row, true); err == nil {
		t.Fatal("existing receipt overwritten")
	}
	a := &Agent{operations: map[string]*operationReceipt{"active": {Status: "running"}}}
	for i := 0; i < 3*maxCachedOperations; i++ {
		a.cacheOperationLocked(fmt.Sprint(i), path, &operationReceipt{Status: "done"})
	}
	if len(a.operations) > maxCachedOperations || a.operations["active"] == nil {
		t.Fatalf("operation cache: %d entries", len(a.operations))
	}
}
