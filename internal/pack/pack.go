package pack

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	magicBytes  = "BASALTMF"
	headerBytes = 64 << 10
	headerSize  = 64
	entrySize   = 128
	maxMetaSize = 16 << 20
)

type section struct {
	Name   string
	Offset uint64
	Size   uint64
	SHA256 [32]byte
	Part   uint8
}

// Pack summarizes one local .basalt model pack (single-file or multi-part).
type Pack struct {
	ID         string    `json:"id"`
	Path       string    `json:"path"`
	Parts      []string  `json:"parts"`
	PartCount  int       `json:"part_count"`
	TotalBytes int64     `json:"total_bytes"`
	ModTime    time.Time `json:"mod_time"`
	Name       string    `json:"name"`
	Arch       string    `json:"arch,omitempty"`
	Version    uint32    `json:"version"`
	CacheHash  string    `json:"cache_hash,omitempty"`
	HasVision  bool      `json:"has_vision"`
	Drafter    string    `json:"drafter,omitempty"`
	Valid      bool      `json:"valid"`
	Error      string    `json:"error,omitempty"`
}

// Inspect reads only the 64 KiB header and meta JSON of a .basalt file (never triggers a model load).
func Inspect(path string) (Pack, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return Pack{}, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return Pack{}, err
	}
	base := strings.TrimSuffix(filepath.Base(abs), ".basalt")
	p := Pack{
		ID:         base,
		Path:       abs,
		Parts:      []string{abs},
		PartCount:  1,
		TotalBytes: info.Size(),
		ModTime:    info.ModTime(),
		Name:       base,
	}

	f, err := os.Open(abs)
	if err != nil {
		p.Error = err.Error()
		return p, err
	}
	defer f.Close()

	hdr := make([]byte, headerBytes)
	n, err := io.ReadFull(f, hdr)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		p.Error = "failed to read header"
		return p, err
	}
	if n < headerSize || string(hdr[:8]) != magicBytes {
		p.Error = "not a valid BASALTMF file"
		return p, errors.New(p.Error)
	}

	version := binary.LittleEndian.Uint32(hdr[8:12])
	nSections := binary.LittleEndian.Uint32(hdr[12:16])
	part := hdr[24]
	extraParts := hdr[25]
	p.Version = version

	if part > 0 {
		p.Error = fmt.Sprintf("secondary part %d of multi-part pack", part+1)
		return p, errors.New(p.Error)
	}

	maxEntries := uint32((n - headerSize) / entrySize)
	if nSections > maxEntries {
		p.Error = "corrupt section count in header"
		return p, errors.New(p.Error)
	}

	// Expand multi-part paths if version 3 and extraParts > 0.
	var missingParts []string
	if extraParts > 0 && strings.HasSuffix(abs, "-01.basalt") {
		prefix := strings.TrimSuffix(abs, "-01.basalt")
		p.PartCount = int(extraParts) + 1
		p.Parts = make([]string, 0, p.PartCount)
		p.TotalBytes = 0
		for i := 0; i < p.PartCount; i++ {
			partPath := fmt.Sprintf("%s-%02d.basalt", prefix, i+1)
			if st, e := os.Stat(partPath); e == nil {
				p.Parts = append(p.Parts, partPath)
				p.TotalBytes += st.Size()
			} else {
				missingParts = append(missingParts, filepath.Base(partPath))
			}
		}
	}

	var metaSec *section
	secNames := make(map[string]bool, nSections)
	for i := uint32(0); i < nSections; i++ {
		off := headerSize + int(i)*entrySize
		rawName := hdr[off : off+64]
		if idx := bytes.IndexByte(rawName, 0); idx >= 0 {
			rawName = rawName[:idx]
		}
		sec := section{
			Name:   string(rawName),
			Offset: binary.LittleEndian.Uint64(hdr[off+64 : off+72]),
			Size:   binary.LittleEndian.Uint64(hdr[off+72 : off+80]),
			Part:   hdr[off+112],
		}
		copy(sec.SHA256[:], hdr[off+80:off+112])
		secNames[sec.Name] = true
		if sec.Name == "meta" {
			sc := sec
			metaSec = &sc
		}
	}

	p.HasVision = secNames["vision/mmproj"]
	switch {
	case secNames["dmtp"]:
		p.Drafter = "dmtp"
	case secNames["dflash2"] || secNames["dflash2/data"]:
		p.Drafter = "dflash2"
	case secNames["dfly"]:
		p.Drafter = "dfly2"
	case secNames["dspark/gguf"]:
		p.Drafter = "dspark"
	case secNames["mtp/dense"] || secNames["mtp/experts"]:
		p.Drafter = "mtp"
	}

	if metaSec != nil {
		p.CacheHash = hex.EncodeToString(metaSec.SHA256[:])[:16]
		if metaSec.Size > 0 && metaSec.Size <= maxMetaSize {
			if metaBytes, err := readSection(p.Parts, *metaSec); err == nil {
				var meta struct {
					Name   string         `json:"name"`
					Arch   string         `json:"arch"`
					Vision any            `json:"vision"`
					DFlash any            `json:"dflash2"`
					DFly2  any            `json:"dfly2"`
					DSpark any            `json:"dspark"`
					MTP    any            `json:"mtp"`
					GGUFKV map[string]any `json:"gguf_kv"`
				}
				if json.Unmarshal(metaBytes, &meta) == nil {
					if meta.Name != "" {
						p.Name = meta.Name
					}
					if meta.Arch != "" {
						p.Arch = meta.Arch
					} else if a, ok := meta.GGUFKV["general.architecture"].(string); ok && a != "" {
						p.Arch = a
					}
					if meta.Vision != nil {
						p.HasVision = true
					}
					if p.Drafter == "" {
						switch {
						case meta.DFlash != nil:
							p.Drafter = "dflash2"
						case meta.DFly2 != nil:
							p.Drafter = "dfly2"
						case meta.DSpark != nil:
							p.Drafter = "dspark"
						case meta.MTP != nil:
							p.Drafter = "mtp"
						}
					}
				}
			}
		}
	}

	if len(missingParts) > 0 {
		p.Valid = false
		p.Error = "missing part(s): " + strings.Join(missingParts, ", ")
		return p, nil
	}
	p.Valid = true
	return p, nil
}

func readSection(parts []string, sec section) ([]byte, error) {
	if int(sec.Part) >= len(parts) {
		return nil, errors.New("section part out of range")
	}
	f, err := os.Open(parts[sec.Part])
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := f.Seek(int64(sec.Offset), io.SeekStart); err != nil {
		return nil, err
	}
	buf := make([]byte, sec.Size)
	if _, err := io.ReadFull(f, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

var partSuffixRe = regexp.MustCompile(`-(\d{2})\.basalt$`)

// Scan collects .basalt packs from directories and explicit paths, grouping multi-part packs.
func Scan(dirs []string, extraPaths []string) []Pack {
	candidates := make(map[string]bool)
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".basalt") {
				continue
			}
			if m := partSuffixRe.FindStringSubmatch(e.Name()); m != nil && m[1] != "01" {
				first := filepath.Join(dir, partSuffixRe.ReplaceAllString(e.Name(), "-01.basalt"))
				if _, err := os.Stat(first); err == nil {
					continue
				}
			}
			if abs, err := filepath.Abs(filepath.Join(dir, e.Name())); err == nil {
				candidates[abs] = true
			}
		}
	}
	for _, p := range extraPaths {
		if p == "" {
			continue
		}
		if abs, err := filepath.Abs(p); err == nil {
			if _, err := os.Stat(abs); err == nil {
				candidates[abs] = true
			}
		}
	}

	paths := make([]string, 0, len(candidates))
	for p := range candidates {
		paths = append(paths, p)
	}
	slices.Sort(paths)

	var out []Pack
	for _, path := range paths {
		pk, err := Inspect(path)
		if err != nil && strings.HasPrefix(pk.Error, "secondary part ") {
			continue
		}
		out = append(out, pk)
	}
	return out
}

// IsUnderRoots checks that path resolves strictly inside at least one allowed directory.
func IsUnderRoots(path string, roots []string) bool {
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return false
	}
	realPath, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return false
	}
	for _, r := range roots {
		if r == "" {
			continue
		}
		realRoot, err := filepath.EvalSymlinks(filepath.Clean(r))
		if err != nil {
			continue
		}
		if rel, err := filepath.Rel(realRoot, realPath); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// DeleteFiles removes regular .basalt files after verifying each lies under allowedRoots.
func DeleteFiles(paths []string, allowedRoots []string) error {
	for _, p := range paths {
		if !IsUnderRoots(p, allowedRoots) {
			return fmt.Errorf("path outside allowed model directories: %s", p)
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing non-regular file: %s", p)
		}
	}
	for _, p := range paths {
		if err := os.Remove(p); err != nil {
			return fmt.Errorf("failed to remove %s: %w", p, err)
		}
	}
	return nil
}

var hex16Re = regexp.MustCompile(`^[0-9a-f]{16}$`)

// DeleteCacheDir removes a single 16-hex directory strictly inside cacheRoot.
func DeleteCacheDir(cacheRoot, hashKey string) error {
	if cacheRoot == "" || !hex16Re.MatchString(hashKey) {
		return errors.New("invalid cache directory key")
	}
	target := filepath.Join(filepath.Clean(cacheRoot), hashKey)
	info, err := os.Lstat(target)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("cache target is not a real directory")
	}
	if !IsUnderRoots(target, []string{cacheRoot}) {
		return errors.New("cache target escapes cache root")
	}
	return os.RemoveAll(target)
}

// ClearConversationCache removes only the conversations/ subdirectory inside a 16-hex cache directory,
// preserving engine.log and the parent directory for active .basalt packs.
func ClearConversationCache(cacheRoot, hashKey string) (string, error) {
	if cacheRoot == "" || !hex16Re.MatchString(hashKey) {
		return "", errors.New("invalid cache directory key")
	}
	baseDir := filepath.Join(filepath.Clean(cacheRoot), hashKey)
	baseInfo, err := os.Lstat(baseDir)
	if err != nil {
		return "", err
	}
	if !baseInfo.IsDir() || baseInfo.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("cache target is not a real directory")
	}
	if !IsUnderRoots(baseDir, []string{cacheRoot}) {
		return "", errors.New("cache target escapes cache root")
	}

	convDir := filepath.Join(baseDir, "conversations")
	convInfo, err := os.Lstat(convDir)
	if err != nil {
		if os.IsNotExist(err) {
			return convDir, nil
		}
		return "", err
	}
	if !convInfo.IsDir() || convInfo.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("conversation cache target is not a real directory")
	}
	if !IsUnderRoots(convDir, []string{cacheRoot}) {
		return "", errors.New("conversation cache target escapes cache root")
	}
	if err := os.RemoveAll(convDir); err != nil {
		return "", err
	}
	return convDir, nil
}
