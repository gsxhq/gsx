package gen

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Cache expiration, the same policy as the go command's build cache
// (cmd/go/internal/cache): an entry's mtime records its last use, refreshed at
// most once per cacheMtimeInterval; the cache is scanned at most once per
// cacheTrimInterval; a scan removes entries unused for cacheTrimLimit. Every
// rebuilt gsx binary keys a fresh set of entries (codegenIdentity), so without
// this the cache only grows. See
// docs/superpowers/specs/2026-12-05-cache-eviction-design.md.
const (
	cacheMtimeInterval = 1 * time.Hour
	cacheTrimInterval  = 24 * time.Hour
	cacheTrimLimit     = 5 * 24 * time.Hour
	cacheTrimFile      = "trim.txt"
)

// markUsed records a hit on the entry at p by moving its mtime to now, at most
// once per cacheMtimeInterval so a hit rarely writes an inode. Best effort: a
// failure only makes the entry look older to the next trim.
func markUsed(p string, now time.Time) {
	info, err := os.Stat(p)
	if err != nil {
		return
	}
	if now.Sub(info.ModTime()) >= cacheMtimeInterval {
		_ = os.Chtimes(p, now, now)
	}
}

// trimPersistentCache trims the persistent cache, when it is enabled. Commands
// call it as they finish, like the go command's cache Close: by then every hit
// of the run has refreshed its entry, so the trim cannot delete an entry the
// same run is about to read.
func trimPersistentCache() {
	if dir, ok := cacheDir(); ok {
		trimCache(dir, time.Now())
	}
}

// trimCache removes entries of the cache rooted at root whose last use is
// older than cacheTrimLimit (plus cacheMtimeInterval, the slack of markUsed),
// at most once per cacheTrimInterval. It reports whether it scanned. It only
// scans a root carrying CACHEDIR.TAG (which every cache write creates), and only
// removes key-named and tmp- files inside real two-hex shard directories, so a
// GSXCACHE naming some other directory loses nothing else.
func trimCache(root string, now time.Time) bool {
	if _, err := os.Stat(filepath.Join(root, "CACHEDIR.TAG")); err != nil {
		return false
	}
	stamp := filepath.Join(root, cacheTrimFile)
	if data, err := os.ReadFile(stamp); err == nil && trimRecent(data, now) {
		return false
	}
	// Record the trim before scanning so concurrent gsx processes skip it
	// rather than all scanning at once. Two that race both scan; their
	// deletes are idempotent.
	if writeAtomic(root, stamp, []byte(strconv.FormatInt(now.Unix(), 10))) != nil {
		return false
	}
	cutoff := now.Add(-cacheTrimLimit - cacheMtimeInterval)
	trimShards(root, cutoff)
	trimShards(filepath.Join(root, graphEntrySubdir), cutoff)
	return true
}

// trimRecent reports whether data, a trim.txt, records a trim less than
// cacheTrimInterval ago. A stamp that does not parse, or lies more than
// cacheMtimeInterval in the future (a clock that jumped), does not count.
func trimRecent(data []byte, now time.Time) bool {
	t, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return false
	}
	d := now.Sub(time.Unix(t, 0))
	return d < cacheTrimInterval && d > -cacheMtimeInterval
}

// trimShards removes stale entries and stale temp files from the two-hex
// shard directories under base.
func trimShards(base string, cutoff time.Time) {
	for i := range 256 {
		shard := filepath.Join(base, fmt.Sprintf("%02x", i))
		// A symlinked shard would lead the trim outside the cache root.
		if info, err := os.Lstat(shard); err != nil || !info.IsDir() {
			continue
		}
		// Read every name before removing any, so removal cannot disturb the
		// directory read.
		entries, err := os.ReadDir(shard)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			trimmable := isCacheKeyName(name) || strings.HasPrefix(name, "tmp-")
			if !e.Type().IsRegular() || !trimmable {
				continue
			}
			info, err := e.Info()
			if err == nil && info.ModTime().Before(cutoff) {
				_ = os.Remove(filepath.Join(shard, name))
			}
		}
	}
}

// isCacheKeyName reports whether name is an entry file name: a lowercase hex
// sha256, as computeKey and graphKey produce.
func isCacheKeyName(name string) bool {
	if len(name) != 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
