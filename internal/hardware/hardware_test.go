package hardware

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestParseNvidiaSMIFloatFields(t *testing.T) {
	sample := "0, NVIDIA GeForce RTX 4070 SUPER, 35.46, 0, 11743, 12282, 4.33, 220.00\n1, NVIDIA RTX 4060 Ti, 41.0, 25, 4096, 16380, 45.2, 165.0\n"
	gpus := ParseNvidiaSMI(sample)
	if len(gpus) != 2 {
		t.Fatalf("expected 2 GPUs, got %d", len(gpus))
	}
	if gpus[0].TempC != 35.46 || gpus[0].PowerW != 4.33 || gpus[0].MemUsedMiB != 11743 {
		t.Fatalf("unexpected GPU[0]: %+v", gpus[0])
	}
	if gpus[1].Index != 1 || gpus[1].UtilPct != 25 {
		t.Fatalf("unexpected GPU[1]: %+v", gpus[1])
	}
}

func TestReadRAMAndScanCacheDirs(t *testing.T) {
	dir := t.TempDir()
	meminfo := filepath.Join(dir, "meminfo")
	_ = os.WriteFile(meminfo, []byte("MemTotal:       32455680 kB\nMemFree:         1000000 kB\nMemAvailable:    5652480 kB\n"), 0o600)
	ram := ReadRAM(meminfo)
	if ram == nil || ram.TotalKiB != 32455680 || ram.UsedKiB != 32455680-5652480 {
		t.Fatalf("unexpected RAM: %+v", ram)
	}

	cacheRoot := filepath.Join(dir, "cache")
	hashDir := filepath.Join(cacheRoot, "2f862daa60b86a82")
	h1 := filepath.Join(hashDir, "conversations")
	_ = os.MkdirAll(h1, 0o755)
	_ = os.WriteFile(filepath.Join(h1, "c1.bin"), make([]byte, 4096), 0o644)
	_ = os.WriteFile(filepath.Join(hashDir, "engine.log"), make([]byte, 512), 0o644)

	entries, total := ScanCacheDirs(context.Background(), cacheRoot, nil)
	if len(entries) != 1 || entries[0].Key != "2f862daa60b86a82" || total != 4608 || entries[0].ConversationsBytes != 4096 {
		t.Fatalf("unexpected cache scan: entries=%+v total=%d", entries, total)
	}

	disk := StatDisk(dir)
	if disk == nil || disk.TotalBytes == 0 {
		t.Fatalf("expected valid disk stats, got %+v", disk)
	}
}
