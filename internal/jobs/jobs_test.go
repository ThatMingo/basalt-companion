package jobs

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestJobLifecycleAndSubscription(t *testing.T) {
	mgr := NewManager()
	ready := make(chan struct{})
	snap, err := mgr.Start("test", "Echo job", true, func(ctx context.Context, logf func(string, ...any)) (any, error) {
		<-ready
		logf("step 1")
		logf("step 2")
		return map[string]string{"ok": "yes"}, nil
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Exclusive kind should reject concurrent second start
	if _, err := mgr.Start("test", "Duplicate", true, func(ctx context.Context, logf func(string, ...any)) (any, error) {
		return nil, nil
	}); err == nil {
		t.Fatal("expected exclusive job error")
	}

	_, _, ch, unsub, ok := mgr.Subscribe(snap.ID)
	if !ok {
		t.Fatal("expected subscribe to succeed")
	}
	defer unsub()

	close(ready)

	var lines []string
	var finalStatus string
	for ev := range ch {
		if ev.Type == "line" {
			lines = append(lines, ev.Line)
		} else if ev.Type == "state" && ev.Snapshot != nil {
			finalStatus = ev.Snapshot.Status
		}
	}
	mgr.Wait(snap.ID)

	if finalStatus != StatusDone {
		t.Fatalf("expected status done, got %q", finalStatus)
	}
	if len(lines) != 2 || !strings.Contains(lines[0], "step 1") || !strings.Contains(lines[1], "step 2") {
		t.Fatalf("unexpected lines: %v", lines)
	}
}

func TestJobCancellationKillsProcessGroup(t *testing.T) {
	mgr := NewManager()
	started := make(chan struct{})
	snap, err := mgr.Start("cmd", "Long sleep", false, func(ctx context.Context, logf func(string, ...any)) (any, error) {
		cmd := exec.Command("sh", "-c", "echo started; sleep 30")
		close(started)
		return nil, StreamCommand(ctx, cmd, logf)
	})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	time.Sleep(100 * time.Millisecond)

	if err := mgr.Cancel(snap.ID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}

	done := make(chan struct{})
	go func() {
		mgr.Wait(snap.ID)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled job did not terminate promptly")
	}

	got, _, ok := mgr.Get(snap.ID)
	if !ok || got.Status != StatusCancelled {
		t.Fatalf("expected cancelled status, got %+v", got)
	}
}
