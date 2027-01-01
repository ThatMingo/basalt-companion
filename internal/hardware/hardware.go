package hardware

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// GPU captures one NVIDIA card from nvidia-smi.
type GPU struct {
	Index      int     `json:"index"`
	Name       string  `json:"name"`
	TempC      float64 `json:"temp_c"`
	UtilPct    float64 `json:"util_pct"`
	MemUsedMiB float64 `json:"mem_used_mib"`
	MemTotMiB  float64 `json:"mem_total_mib"`
	PowerW     float64 `json:"power_w"`
	PowerLimW  float64 `json:"power_limit_w"`
}

// RAM captures host memory usage in KiB.
type RAM struct {
	UsedKiB  uint64 `json:"used_kib"`
	TotalKiB uint64 `json:"total_kib"`
}

// Disk captures filesystem capacity in bytes.
type Disk struct {
	Path           string `json:"path"`
	TotalBytes     uint64 `json:"total_bytes"`
	UsedBytes      uint64 `json:"used_bytes"`
	AvailableBytes uint64 `json:"available_bytes"`
}

// CacheEntry tracks one conversation cache directory size.
type CacheEntry struct {
	Key                string `json:"key"` // 16-hex hash dir name or custom label
	Path               string `json:"path"`
	Bytes              uint64 `json:"bytes"`
	ConversationsBytes uint64 `json:"conversations_bytes"`
}

// Snapshot is returned by GET /api/hardware independently of fast overview reads.
type Snapshot struct {
	CollectedAt     time.Time    `json:"collected_at"`
	GPUs            []GPU        `json:"gpus,omitempty"`
	GPUError        string       `json:"gpu_error,omitempty"`
	RAM             *RAM         `json:"ram,omitempty"`
	Disk            *Disk        `json:"disk,omitempty"`
	CacheTotalBytes uint64       `json:"cache_total_bytes"`
	CacheEntries    []CacheEntry `json:"cache_entries,omitempty"`
}

// Probe runs GPU, RAM, filesystem, and NVMe conversation cache sizing probes in parallel.
func Probe(ctx context.Context, modelsDir string, extraCacheDirs []string) Snapshot {
	var (
		wg   sync.WaitGroup
		snap = Snapshot{CollectedAt: time.Now()}
	)

	wg.Add(3)
	go func() {
		defer wg.Done()
		gpus, err := QueryGPUs(ctx)
		if err != nil {
			snap.GPUError = err.Error()
		} else {
			snap.GPUs = gpus
		}
	}()

	go func() {
		defer wg.Done()
		snap.RAM = ReadRAM("/proc/meminfo")
	}()

	go func() {
		defer wg.Done()
		snap.Disk = StatDisk(modelsDir)
		entries, total := ScanCacheDirs(ctx, DefaultCacheRoot(), extraCacheDirs)
		snap.CacheEntries = entries
		snap.CacheTotalBytes = total
	}()

	wg.Wait()
	return snap
}

// DefaultCacheRoot returns ~/.cache/basalt.
func DefaultCacheRoot() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".cache", "basalt")
}

// QueryGPUs executes nvidia-smi and parses all visible GPUs.
func QueryGPUs(ctx context.Context) ([]GPU, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nvidia-smi",
		"--query-gpu=index,name,temperature.gpu,utilization.gpu,memory.used,memory.total,power.draw,power.limit",
		"--format=csv,noheader,nounits")
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return ParseNvidiaSMI(string(out)), nil
}

// ParseNvidiaSMI parses CSV lines from nvidia-smi (supporting float temps and power).
func ParseNvidiaSMI(out string) []GPU {
	var gpus []GPU
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) < 8 {
			continue
		}
		idx, _ := strconv.Atoi(strings.TrimSpace(parts[0]))
		gpus = append(gpus, GPU{
			Index:      idx,
			Name:       strings.TrimSpace(parts[1]),
			TempC:      parseFloat(parts[2]),
			UtilPct:    parseFloat(parts[3]),
			MemUsedMiB: parseFloat(parts[4]),
			MemTotMiB:  parseFloat(parts[5]),
			PowerW:     parseFloat(parts[6]),
			PowerLimW:  parseFloat(parts[7]),
		})
	}
	return gpus
}

func parseFloat(s string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0
	}
	return v
}

// ReadRAM parses /proc/meminfo for MemTotal and MemAvailable.
func ReadRAM(path string) *RAM {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var total, avail uint64
	for line := range strings.SplitSeq(string(b), "\n") {
		var val uint64
		if _, err := fmt.Sscanf(line, "MemTotal: %d", &val); err == nil && val > 0 {
			total = val
		}
		if _, err := fmt.Sscanf(line, "MemAvailable: %d", &val); err == nil && val > 0 {
			avail = val
		}
	}
	if total == 0 {
		return nil
	}
	var used uint64
	if total >= avail {
		used = total - avail
	}
	return &RAM{UsedKiB: used, TotalKiB: total}
}

// StatDisk inspects filesystem space for target path (walking up to nearest existing parent).
func StatDisk(target string) *Disk {
	if target == "" {
		return nil
	}
	where := filepath.Clean(target)
	for {
		if _, err := os.Stat(where); err == nil {
			break
		}
		parent := filepath.Dir(where)
		if parent == where {
			return nil
		}
		where = parent
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(where, &st); err != nil || st.Blocks == 0 || st.Bsize <= 0 {
		return nil
	}
	bsize := uint64(st.Bsize)
	total := st.Blocks * bsize
	free := st.Bfree * bsize
	avail := uint64(max(int64(st.Bavail), 0)) * bsize
	var used uint64
	if total >= free {
		used = total - free
	}
	return &Disk{
		Path:           target,
		TotalBytes:     total,
		UsedBytes:      used,
		AvailableBytes: avail,
	}
}

// ScanCacheDirs walks ~/.cache/basalt/<hash> directories and any configured custom conversation-cache-dir paths.
func ScanCacheDirs(ctx context.Context, defaultRoot string, extraDirs []string) ([]CacheEntry, uint64) {
	seen := make(map[string]bool)
	var entries []CacheEntry
	var total uint64

	addDir := func(key, dir string) {
		clean := filepath.Clean(dir)
		if clean == "" || seen[clean] {
			return
		}
		seen[clean] = true
		sz, convSz := dirSizes(ctx, clean)
		entries = append(entries, CacheEntry{Key: key, Path: clean, Bytes: sz, ConversationsBytes: convSz})
		total += sz
	}

	if defaultRoot != "" {
		if items, err := os.ReadDir(defaultRoot); err == nil {
			for _, it := range items {
				if !it.IsDir() {
					continue
				}
				addDir(it.Name(), filepath.Join(defaultRoot, it.Name()))
			}
		}
	}
	for _, extra := range extraDirs {
		extra = strings.TrimSpace(extra)
		if extra == "" {
			continue
		}
		addDir("custom:"+filepath.Base(extra), extra)
	}
	return entries, total
}

func dirSizes(ctx context.Context, root string) (total uint64, conversations uint64) {
	convPrefix := "conversations" + string(filepath.Separator)
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if info, e := d.Info(); e == nil {
			sz := uint64(max(info.Size(), 0))
			total += sz
			if rel, rErr := filepath.Rel(root, p); rErr == nil && (rel == "conversations" || strings.HasPrefix(rel, convPrefix)) {
				conversations += sz
			}
		}
		return nil
	})
	return total, conversations
}
