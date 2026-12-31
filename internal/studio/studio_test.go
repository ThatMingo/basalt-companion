package studio

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestHFValidationAndArgs(t *testing.T) {
	if err := ValidateHFRepo("jesdga/Qwen4-35B-A3B-Basalt"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := ValidateHFRepo("../evil"); err == nil {
		t.Fatal("expected traversal repo to fail")
	}
	if err := ValidateHFFile("model.gguf"); err == nil {
		t.Fatal("expected non-.basalt file to fail")
	}
	args, err := BuildHFDownloadArgs("jesdga/Qwen4-35B-A3B-Basalt", []string{"Qwen4.basalt"}, "/tmp/models")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"tool", "run", "--from", "huggingface-hub", "hf", "download", "jesdga/Qwen4-35B-A3B-Basalt", "Qwen4.basalt", "--local-dir", "/tmp/models"}
	if !slices.Equal(args, want) {
		t.Fatalf("args=%v want=%v", args, want)
	}
}

func TestScanGGUFsGroupingAndConvertArgs(t *testing.T) {
	dir := t.TempDir()
	s1 := filepath.Join(dir, "Model-Q4-00001-of-00002.gguf")
	s2 := filepath.Join(dir, "Model-Q4-00002-of-00002.gguf")
	ng := filepath.Join(dir, "Model-ngram-Q8_0.gguf")
	mm := filepath.Join(dir, "mmproj-BF16.gguf")
	basePack := filepath.Join(dir, "base.basalt")
	for _, f := range []string{s1, s2, ng, mm, basePack} {
		_ = os.WriteFile(f, make([]byte, 128), 0o644)
	}

	entries, err := ScanGGUFs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("expected 3 grouped GGUF entries (model shards, ngram, mmproj), got %d: %+v", len(entries), entries)
	}
	var foundShard, foundNgram, foundMM bool
	for _, e := range entries {
		switch e.Kind {
		case "model":
			foundShard = e.ShardCount == 2 && e.TotalBytes == 256 && e.Path == s1
		case "ngram":
			foundNgram = e.Path == ng
		case "mmproj":
			foundMM = e.Path == mm
		}
	}
	if !foundShard || !foundNgram || !foundMM {
		t.Fatalf("unexpected classification: %+v", entries)
	}

	// Verify repeatable --gguf for companion ngram + --sections-from + --compat-bf16 + --ple-q
	args, outPath, err := BuildConvertArgs("/tmp/convert.py", dir, ConvertRequest{
		PrimaryGGUF:  s1,
		ExtraGGUFs:   []string{ng},
		SectionsFrom: basePack,
		CompatBF16:   true,
		PleQ:         "q8_0",
		OutName:      "out.basalt",
	}, true)
	if err != nil {
		t.Fatalf("BuildConvertArgs: %v", err)
	}
	if outPath != filepath.Join(dir, "out.basalt") {
		t.Fatalf("unexpected outPath: %s", outPath)
	}
	ggufCount := 0
	for _, a := range args {
		if a == "--gguf" {
			ggufCount++
		}
	}
	if ggufCount != 2 {
		t.Fatalf("expected 2 --gguf flags, got %d in %v", ggufCount, args)
	}

	// Mutual exclusion: --sections-from + --no-vision must fail
	if _, _, err := BuildConvertArgs("/tmp/convert.py", dir, ConvertRequest{
		PrimaryGGUF:  s1,
		SectionsFrom: basePack,
		NoVision:     true,
		OutName:      "out.basalt",
	}, true); err == nil {
		t.Fatal("expected mutual exclusion error")
	}

	// Fake convert.py dry-run test
	fakePy := filepath.Join(dir, "fake_py.sh")
	_ = os.WriteFile(fakePy, []byte("#!/bin/sh\necho 'dry run: 12 sections, 1073741824 bytes (1.000 GiB) -> "+filepath.Join(dir, "out.basalt")+"'\n"), 0o755)
	rep, err := RunDryRun(context.Background(), fakePy, "/tmp/convert.py", dir, ConvertRequest{
		PrimaryGGUF: s1,
		NoVision:    true,
		OutName:     "out.basalt",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK || rep.Sections != 12 || rep.EstimatedBytes != 1073741824 {
		t.Fatalf("unexpected dry-run report: %+v", rep)
	}
}

func TestCleanLocalHFCache(t *testing.T) {
	modelsDir := t.TempDir()
	packFile := filepath.Join(modelsDir, "model.basalt")
	hfMeta := filepath.Join(modelsDir, ".cache", "huggingface", "download")
	_ = os.WriteFile(packFile, []byte("ok"), 0o644)
	_ = os.MkdirAll(hfMeta, 0o755)
	_ = os.WriteFile(filepath.Join(hfMeta, "meta.lock"), []byte("1"), 0o644)

	if err := CleanLocalHFCache(modelsDir); err != nil {
		t.Fatalf("CleanLocalHFCache: %v", err)
	}
	if _, err := os.Stat(filepath.Join(modelsDir, ".cache")); !os.IsNotExist(err) {
		t.Fatalf("expected empty .cache dir removed")
	}
	if _, err := os.Stat(packFile); err != nil {
		t.Fatalf("expected .basalt pack preserved: %v", err)
	}

	// If another user file exists inside .cache, only .cache/huggingface is removed.
	otherFile := filepath.Join(modelsDir, ".cache", "keep.txt")
	_ = os.MkdirAll(hfMeta, 0o755)
	_ = os.WriteFile(otherFile, []byte("keep"), 0o644)
	if err := CleanLocalHFCache(modelsDir); err != nil {
		t.Fatalf("CleanLocalHFCache with sibling: %v", err)
	}
	if _, err := os.Stat(filepath.Join(modelsDir, ".cache", "huggingface")); !os.IsNotExist(err) {
		t.Fatalf("expected .cache/huggingface removed")
	}
	if _, err := os.Stat(otherFile); err != nil {
		t.Fatalf("expected unrelated file in .cache preserved: %v", err)
	}
}
