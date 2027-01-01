package pack

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFakeBasalt(t *testing.T, path string, metaJSON string, extraParts uint8, part uint8) string {
	t.Helper()
	buf := make([]byte, headerBytes)
	copy(buf[:8], magicBytes)
	ver := uint32(2)
	if extraParts > 0 || part > 0 {
		ver = 3
	}
	binary.LittleEndian.PutUint32(buf[8:12], ver)
	var metaSum [32]byte
	if part == 0 {
		binary.LittleEndian.PutUint32(buf[12:16], 3)
		buf[24] = part
		buf[25] = extraParts

		metaBytes := []byte(metaJSON)
		metaSum = sha256.Sum256(metaBytes)

		off := headerSize
		copy(buf[off:off+64], "meta")
		binary.LittleEndian.PutUint64(buf[off+64:off+72], headerBytes)
		binary.LittleEndian.PutUint64(buf[off+72:off+80], uint64(len(metaBytes)))
		copy(buf[off+80:off+112], metaSum[:])

		off += entrySize
		copy(buf[off:off+64], "vision/mmproj")

		off += entrySize
		copy(buf[off:off+64], "mtp/dense")

		buf = append(buf, metaBytes...)
	} else {
		buf[24] = part
		buf[25] = extraParts
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(metaSum[:])[:16]
}

func TestInspectSingleMultiMissingAndDelete(t *testing.T) {
	dir := t.TempDir()
	single := filepath.Join(dir, "qwen4.basalt")
	wantHash := writeFakeBasalt(t, single, `{"name":"Qwen4-Test","gguf_kv":{"general.architecture":"qwen4exp"}}`, 0, 0)

	p1 := filepath.Join(dir, "big-01.basalt")
	p2 := filepath.Join(dir, "big-02.basalt")
	writeFakeBasalt(t, p1, `{"name":"BigModel","arch":"deepseek41"}`, 1, 0)
	writeFakeBasalt(t, p2, "", 1, 1)

	// Missing part-02 pack should report Valid=false cleanly
	inc := filepath.Join(dir, "broken-01.basalt")
	writeFakeBasalt(t, inc, `{"name":"Broken"}`, 1, 0)

	packs := Scan([]string{dir}, nil)
	if len(packs) != 3 {
		t.Fatalf("expected 3 packs, got %d: %+v", len(packs), packs)
	}

	var gotSingle, gotMulti, gotBroken Pack
	for _, pk := range packs {
		switch pk.Name {
		case "Qwen4-Test":
			gotSingle = pk
		case "BigModel":
			gotMulti = pk
		case "Broken":
			gotBroken = pk
		}
	}
	if !gotSingle.Valid || gotSingle.CacheHash != wantHash || !gotSingle.HasVision || gotSingle.Drafter != "mtp" || gotSingle.Arch != "qwen4exp" {
		t.Fatalf("unexpected single pack: %+v", gotSingle)
	}
	if !gotMulti.Valid || gotMulti.PartCount != 2 || len(gotMulti.Parts) != 2 {
		t.Fatalf("unexpected multi pack: %+v", gotMulti)
	}
	if gotBroken.Valid || !strings.Contains(gotBroken.Error, "missing part") || len(gotBroken.Parts) != 1 {
		t.Fatalf("expected missing part error, got: %+v", gotBroken)
	}

	// Delete refuses outside allowed root
	if err := DeleteFiles(gotMulti.Parts, []string{t.TempDir()}); err == nil {
		t.Fatal("expected delete outside allowed root to fail")
	}
	// Delete succeeds inside allowed root
	if err := DeleteFiles(gotMulti.Parts, []string{dir}); err != nil {
		t.Fatalf("DeleteFiles: %v", err)
	}
	for _, fp := range gotMulti.Parts {
		if _, err := os.Stat(fp); !os.IsNotExist(err) {
			t.Fatalf("expected %s deleted", fp)
		}
	}

	// Cache dir delete (orphan) and conversation-only clear (active pack)
	cacheRoot := t.TempDir()
	orphan := filepath.Join(cacheRoot, "0123456789abcdef")
	_ = os.MkdirAll(filepath.Join(orphan, "conversations"), 0o755)
	if err := DeleteCacheDir(cacheRoot, "../escape"); err == nil {
		t.Fatal("expected traversal cache key to fail")
	}
	if err := DeleteCacheDir(cacheRoot, "0123456789abcdef"); err != nil {
		t.Fatalf("DeleteCacheDir: %v", err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("expected orphan cache dir removed")
	}

	activeCache := filepath.Join(cacheRoot, "fedcba9876543210")
	convDir := filepath.Join(activeCache, "conversations")
	engLog := filepath.Join(activeCache, "engine.log")
	_ = os.MkdirAll(convDir, 0o755)
	_ = os.WriteFile(filepath.Join(convDir, "turn.bin"), []byte("cached kv"), 0o644)
	_ = os.WriteFile(engLog, []byte("engine started\n"), 0o644)

	if _, err := ClearConversationCache(cacheRoot, "../escape"); err == nil {
		t.Fatal("expected traversal key to fail in ClearConversationCache")
	}
	gotConv, err := ClearConversationCache(cacheRoot, "fedcba9876543210")
	if err != nil {
		t.Fatalf("ClearConversationCache: %v", err)
	}
	if gotConv != convDir {
		t.Fatalf("expected conv path %q, got %q", convDir, gotConv)
	}
	if _, err := os.Stat(convDir); !os.IsNotExist(err) {
		t.Fatal("expected conversations/ directory removed")
	}
	if _, err := os.Stat(engLog); err != nil {
		t.Fatalf("expected engine.log preserved, got: %v", err)
	}
	// Idempotent when conversations/ is already absent
	if _, err := ClearConversationCache(cacheRoot, "fedcba9876543210"); err != nil {
		t.Fatalf("expected idempotent ClearConversationCache, got: %v", err)
	}
}
