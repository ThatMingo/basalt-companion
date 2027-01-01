package config

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestStripJSONCAndRoundTrip(t *testing.T) {
	raw := []byte(`{
  // leading comment
  "version": 2,
  "server": {
    "host": "127.0.0.1", // inline comment
    "port": 8080,
    "cors-origin": ["https://example.com//keep"]
  },
  "engine": {
    "answer-room": 0,
    "max-context": 262144
  },
  "models": [
    {"model": "models/a.basalt", "expert-profile-save": "profiles/a.json"}
  ]
}`)
	doc, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	host, port := ServerEndpoint(doc)
	if host != "127.0.0.1" || port != 8080 {
		t.Fatalf("ServerEndpoint: %s:%d", host, port)
	}
	// Verify URL inside string wasn't truncated by comment stripper
	srv := doc["server"].(map[string]any)
	origins := srv["cors-origin"].([]any)
	if origins[0].(string) != "https://example.com//keep" {
		t.Fatalf("corrupted string with //: %v", origins[0])
	}
}

func TestLossyFlagDetectionAnswerRoomPolarity(t *testing.T) {
	// answer-room: 0 MUST NOT be flagged as lossy!
	lossless, err := Parse([]byte(`{
		"version": 2,
		"engine": {"answer-room": 0, "relaxed-drafting": false, "route-tail-skip": 0},
		"models": [{"model": "a.basalt", "answer-room": "0"}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := DetectLossyFlags(lossless); len(got) != 0 {
		t.Fatalf("expected 0 lossy flags when answer-room=0, got: %+v", got)
	}

	// answer-room: "auto" and positive integer, relaxed-drafting, route-tail-skip MUST be flagged!
	lossy, err := Parse([]byte(`{
		"version": 2,
		"engine": {"answer-room": "auto", "relaxed-drafting": 0.5},
		"models": [{"alias": "m1", "model": "a.basalt", "answer-room": 2048, "route-tail-skip": 2}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	got := DetectLossyFlags(lossy)
	if len(got) != 4 {
		t.Fatalf("expected 4 lossy flags, got %d: %+v", len(got), got)
	}
}

func TestValidateCandidateAndBackupSave(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "basalt")
	script := `#!/bin/sh
if [ "$1" = "config" ] && [ "$2" = "check" ]; then
  if grep -q '"bad-flag"' "$3"; then
    echo '{"file":"'"$3"'","ok":false,"errors":[{"path":"engine.bad-flag","message":"unknown flag"}]}'
    exit 1
  fi
  echo '{"file":"'"$3"'","ok":true,"errors":[]}'
  exit 0
fi
if [ "$1" = "doctor" ]; then
  echo '{"schema":1,"ok":true,"checks":[{"id":"config","status":"ok","message":"ok"}]}'
  exit 0
fi
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "basalt_config.json")
	orig := []byte(`{"version":2,"models":[{"model":"a.basalt"}]}` + "\n")
	if err := os.WriteFile(cfgPath, orig, 0o644); err != nil {
		t.Fatal(err)
	}

	// Bad config fails preflight
	bad := []byte(`{"version":2,"engine":{"bad-flag":true},"models":[{"model":"a.basalt"}]}`)
	res, err := ValidateCandidate(context.Background(), fakeBin, cfgPath, bad)
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || len(res.ConfigErrors) != 1 {
		t.Fatalf("expected bad config preflight failure, got %+v", res)
	}

	// Valid config passes preflight
	good := []byte(`{"version":2,"engine":{"answer-room":0},"models":[{"model":"a.basalt"}]}` + "\n")
	res, err = ValidateCandidate(context.Background(), fakeBin, cfgPath, good)
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK || len(res.DoctorChecks) != 1 {
		t.Fatalf("expected valid preflight, got %+v", res)
	}

	// SaveWithBackup creates .bak with original content and updates file
	if err := SaveWithBackup(cfgPath, good); err != nil {
		t.Fatal(err)
	}
	if !HasBackup(cfgPath) {
		t.Fatal("expected .bak file to exist")
	}
	bakData, _ := os.ReadFile(BackupPath(cfgPath))
	if string(bakData) != string(orig) {
		t.Fatalf("backup mismatch: got %q want %q", bakData, orig)
	}
}

func TestConversationCacheDiskBudgets(t *testing.T) {
	doc, err := Parse([]byte(`{
		"version": 2,
		"engine": {"conversation-cache-disk-mib": 65536},
		"models": [
			{"model": "/models/a.basalt"},
			{"model": "/models/b.basalt", "conversation-cache-disk-mib": 32768},
			{"model": "/models/c.basalt", "conversation-cache-disk-mib": 0}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	def, per := ConversationCacheDiskBudgets(doc, "/etc/basalt/basalt_config.json")
	if def != 65536<<20 {
		t.Fatalf("expected default 64 GiB, got %d", def)
	}
	if per["/models/b.basalt"] != 32768<<20 {
		t.Fatalf("expected override 32 GiB for b, got %d", per["/models/b.basalt"])
	}
	if v, ok := per["/models/c.basalt"]; !ok || v != 0 {
		t.Fatalf("expected explicit 0 override for c, got %d (ok=%v)", v, ok)
	}
}
