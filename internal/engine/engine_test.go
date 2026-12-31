package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSystemdAdapterParsingAndPolkitHint(t *testing.T) {
	a := &SystemdAdapter{
		User: false,
		Unit: "basalt.service",
		Run: func(_ context.Context, name string, args ...string) (string, error) {
			if len(args) > 0 && args[0] == "is-active" {
				return "active", nil
			}
			return "Failed to restart basalt.service: Interactive authentication required.", errors.New("exit 1")
		},
	}

	st := a.Status(context.Background())
	if st.Active != "active" || st.Adapter != "systemd-system" {
		t.Fatalf("unexpected state: %+v", st)
	}
	err := a.Restart(context.Background())
	if err == nil || !strings.Contains(err.Error(), "polkit") {
		t.Fatalf("expected polkit guidance error, got: %v", err)
	}
}

func TestManagedAdapterStartStreamStop(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "fake-basalt")
	script := "#!/bin/sh\necho 'ready line 1'\necho 'ready line 2' >&2\nexec sleep 30\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	m := NewManagedAdapter(func() string { return fakeBin }, func() string { return dir }, "", "")
	ctx := context.Background()

	if err := m.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if st := m.Status(ctx); st.Active != "active" || st.PID == 0 {
		t.Fatalf("expected active managed process, got %+v", st)
	}

	streamCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var got []string
	var seen1, seen2 bool
	_ = m.StreamLogs(streamCtx, 50, func(line string) {
		got = append(got, line)
		if strings.Contains(line, "ready line 1") {
			seen1 = true
		}
		if strings.Contains(line, "ready line 2") {
			seen2 = true
		}
		if seen1 && seen2 {
			cancel()
		}
	})
	joined := strings.Join(got, "\n")
	if !seen1 || !seen2 {
		t.Fatalf("expected streamed log lines, got: %q", joined)
	}

	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if st := m.Status(ctx); st.Active != "inactive" {
		t.Fatalf("expected inactive after stop, got %+v", st)
	}
}
