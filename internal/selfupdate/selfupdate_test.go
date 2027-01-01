package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestCheckAndApplyUpdate(t *testing.T) {
	payload := []byte("#!/bin/sh\necho v0.2.0\n")
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + RepoPath + "/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.2.0",
				"name":     "v0.2.0",
				"assets": []map[string]any{
					{
						"name":                 "basalt-companion-linux-amd64",
						"size":                 len(payload),
						"browser_download_url": srvURL + "/bin",
					},
					{
						"name":                 "SHA256SUMS",
						"size":                 100,
						"browser_download_url": srvURL + "/SHA256SUMS",
					},
				},
			})
		case "/SHA256SUMS":
			_, _ = w.Write([]byte(hexSum + "  basalt-companion-linux-amd64\n"))
		case "/bin":
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	exe := filepath.Join(t.TempDir(), "basalt-companion")
	_ = os.WriteFile(exe, []byte("old-binary"), 0o755)

	u := New("v0.1.0")
	u.APIBase = srv.URL
	u.GOOS = "linux"
	u.GOARCH = "amd64"

	st, err := u.Check(context.Background())
	if err != nil || !st.UpdateReady || st.Latest.Tag != "v0.2.0" {
		t.Fatalf("Check: st=%+v err=%v", st, err)
	}
	rel, err := u.Apply(context.Background(), exe)
	if err != nil || rel.Tag != "v0.2.0" {
		t.Fatalf("Apply: rel=%+v err=%v", rel, err)
	}
	got, _ := os.ReadFile(exe)
	if string(got) != string(payload) {
		t.Fatalf("binary not replaced: got %q", got)
	}
}
