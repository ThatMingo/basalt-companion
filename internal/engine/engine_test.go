package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestParseExecStartLine(t *testing.T) {
	line := `{ path=/home/core/basalt/current/bin/basalt ; argv[]=/home/core/basalt/current/bin/basalt serve --config /home/core/basalt/basalt_config.json --api-key-file /home/core/basalt/api-key ; ignore_errors=no }`
	var out DiscoveredUnit
	ParseExecStartLine(line, &out)
	if out.InstallRoot != "/home/core/basalt" {
		t.Fatalf("InstallRoot=%q", out.InstallRoot)
	}
	if out.ConfigPath != "/home/core/basalt/basalt_config.json" {
		t.Fatalf("ConfigPath=%q", out.ConfigPath)
	}
	if out.APIKeyFile != "/home/core/basalt/api-key" {
		t.Fatalf("APIKeyFile=%q", out.APIKeyFile)
	}
}

func TestSystemdStatusAndPolkitHint(t *testing.T) {
	s := &Systemd{
		User: false,
		Unit: "basalt.service",
		Run: func(_ context.Context, _ string, args ...string) (string, error) {
			if len(args) > 0 && args[0] == "is-active" {
				return "active", nil
			}
			return "Failed to restart basalt.service: Interactive authentication required.", errors.New("exit 1")
		},
	}
	st := s.Status(context.Background())
	if st.Active != "active" || st.Scope != "systemd-system" {
		t.Fatalf("unexpected state: %+v", st)
	}
	if err := s.Restart(context.Background()); err == nil || !strings.Contains(err.Error(), "polkit") {
		t.Fatalf("expected polkit hint, got %v", err)
	}
}
