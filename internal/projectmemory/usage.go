package projectmemory

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"syscall"
	"time"

	"ccdp/internal/atomicfile"
	"ccdp/internal/fsops"
)

const (
	usageFileName         = ".usage.json"
	usageLockFileName     = ".usage.lock"
	maxUsageFileBytes     = 64 << 10
	consolidationMetaFile = ".consolidation.json"
)

// UsageStat tracks non-authoritative read telemetry for a note. Stored in a
// separate file so reading notes never mutates note files or invalidates
// optimistic write/extraction snapshots.
type UsageStat struct {
	ReadCount  int       `json:"read_count"`
	LastReadAt time.Time `json:"last_read_at,omitzero"`
}

func readUsageMap(root *os.Root) map[string]UsageStat {
	f, err := fsops.OpenRegularAt(root, usageFileName)
	if err != nil {
		return map[string]UsageStat{}
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxUsageFileBytes+1))
	if err != nil || len(raw) > maxUsageFileBytes {
		return map[string]UsageStat{}
	}
	var stats map[string]UsageStat
	if err := json.Unmarshal(raw, &stats); err != nil || stats == nil {
		return map[string]UsageStat{}
	}
	return stats
}

// Usage returns a copy of non-authoritative read statistics for this scope.
// Missing or unreadable telemetry degrades to an empty map without creating files.
func (s *Store) Usage() map[string]UsageStat {
	root, err := s.openRoot(false)
	if err != nil {
		return map[string]UsageStat{}
	}
	defer root.Close()
	return readUsageMap(root)
}

// RecordRead increments read_count and updates last_read_at for a note when the
// store is writable and already exists. It never creates directories, never
// mutates note files, and silently ignores contention/errors.
func (s *Store) RecordRead(ctx context.Context, id string) {
	if s.readOnly || !validID.MatchString(id) {
		return
	}
	if ctx != nil && ctx.Err() != nil {
		return
	}
	root, err := s.openRoot(false)
	if err != nil {
		return
	}
	defer root.Close()
	f, err := root.OpenFile(usageLockFileName, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return
	}
	lock, err := atomicfile.AcquireOpenedLock(f)
	if err != nil {
		return
	}
	defer lock.Close()
	stats := readUsageMap(root)
	stat := stats[id]
	stat.ReadCount++
	stat.LastReadAt = time.Now().UTC()
	stats[id] = stat
	raw, err := json.Marshal(stats)
	if err != nil || len(raw) > maxUsageFileBytes {
		return
	}
	_ = write(root, usageFileName, raw)
}

func pruneUsageStats(root *os.Root, active map[string]bool) {
	f, err := root.OpenFile(usageLockFileName, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return
	}
	lock, err := atomicfile.AcquireOpenedLock(f)
	if err != nil {
		return
	}
	defer lock.Close()
	stats := readUsageMap(root)
	changed := false
	for id := range stats {
		if !active[id] {
			delete(stats, id)
			changed = true
		}
	}
	if !changed {
		return
	}
	raw, err := json.Marshal(stats)
	if err != nil || len(raw) > maxUsageFileBytes {
		return
	}
	_ = write(root, usageFileName, raw)
}
