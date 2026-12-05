package gen

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func trimTestKey(c byte) string { return strings.Repeat(string(c), 64) }

// writeAged writes a file at p with its mtime set to mtime.
func writeAged(t *testing.T, p string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestTrimCacheRemovesStaleEntries(t *testing.T) {
	root := t.TempDir()
	writeSentinel(root)
	now := time.Now()
	stale := now.Add(-cacheTrimLimit - cacheMtimeInterval - time.Minute)
	fresh := now.Add(-cacheTrimLimit + time.Hour)

	staleGen := entryPath(root, trimTestKey('a'))
	freshGen := entryPath(root, trimTestKey('b'))
	staleGraph := entryPath(filepath.Join(root, graphEntrySubdir), trimTestKey('c'))
	freshGraph := entryPath(filepath.Join(root, graphEntrySubdir), trimTestKey('d'))
	staleTmp := filepath.Join(root, "aa", "tmp-123")
	freshTmp := filepath.Join(root, "aa", "tmp-456")
	unrelated := filepath.Join(root, "aa", "notes.txt")
	shortName := filepath.Join(root, "aa", "aaaa")
	upperName := filepath.Join(root, "12", strings.Repeat("F", 64)) // no other F key: APFS is case-insensitive
	outsideShard := filepath.Join(root, trimTestKey('e'))
	for _, p := range []string{staleGen, staleGraph, staleTmp, unrelated, shortName, upperName, outsideShard} {
		writeAged(t, p, stale)
	}
	for _, p := range []string{freshGen, freshGraph, freshTmp} {
		writeAged(t, p, fresh)
	}
	tag := filepath.Join(root, "CACHEDIR.TAG")
	os.Chtimes(tag, stale, stale)

	if !trimCache(root, now) {
		t.Fatal("trimCache did not scan a cache with no trim.txt")
	}
	for _, p := range []string{staleGen, staleGraph, staleTmp} {
		if exists(p) {
			t.Errorf("stale %s survived the trim", p)
		}
	}
	for _, p := range []string{freshGen, freshGraph, freshTmp, unrelated, shortName, upperName, outsideShard, tag} {
		if !exists(p) {
			t.Errorf("%s was removed; only stale entries and temp files may be", p)
		}
	}
	data, err := os.ReadFile(filepath.Join(root, cacheTrimFile))
	if err != nil || strings.TrimSpace(string(data)) != strconv.FormatInt(now.Unix(), 10) {
		t.Errorf("trim.txt = %q, %v; want %d", data, err, now.Unix())
	}
}

func TestTrimCacheGating(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name  string
		stamp string // "" = no trim.txt
		scan  bool
	}{
		{"missing", "", true},
		{"fresh", strconv.FormatInt(now.Add(-time.Hour).Unix(), 10), false},
		{"just under a day", strconv.FormatInt(now.Add(-cacheTrimInterval+time.Minute).Unix(), 10), false},
		{"over a day", strconv.FormatInt(now.Add(-25*time.Hour).Unix(), 10), true},
		{"slightly future", strconv.FormatInt(now.Add(30*time.Minute).Unix(), 10), false},
		{"far future", strconv.FormatInt(now.Add(48*time.Hour).Unix(), 10), true},
		{"garbage", "not a time", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeSentinel(root)
			if tc.stamp != "" {
				os.WriteFile(filepath.Join(root, cacheTrimFile), []byte(tc.stamp), 0o644)
			}
			stale := entryPath(root, trimTestKey('a'))
			writeAged(t, stale, now.Add(-30*24*time.Hour))
			if got := trimCache(root, now); got != tc.scan {
				t.Fatalf("trimCache scanned = %v, want %v", got, tc.scan)
			}
			if exists(stale) == tc.scan {
				t.Errorf("stale entry exists = %v after scan = %v", exists(stale), tc.scan)
			}
		})
	}
}

func TestTrimCacheRequiresCachedirTag(t *testing.T) {
	root := t.TempDir()
	stale := entryPath(root, trimTestKey('a'))
	writeAged(t, stale, time.Now().Add(-30*24*time.Hour))
	if trimCache(root, time.Now()) {
		t.Fatal("trimCache scanned a directory without CACHEDIR.TAG")
	}
	if !exists(stale) || exists(filepath.Join(root, cacheTrimFile)) {
		t.Fatal("trimCache touched a directory without CACHEDIR.TAG")
	}
}

func TestMarkUsed(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	p := filepath.Join(t.TempDir(), "entry")

	recent := now.Add(-cacheMtimeInterval + time.Minute)
	writeAged(t, p, recent)
	markUsed(p, now)
	if info, _ := os.Stat(p); !info.ModTime().Equal(recent) {
		t.Errorf("markUsed moved an mtime younger than %v: %v", cacheMtimeInterval, info.ModTime())
	}

	old := now.Add(-cacheMtimeInterval)
	writeAged(t, p, old)
	markUsed(p, now)
	if info, _ := os.Stat(p); !info.ModTime().Equal(now) {
		t.Errorf("markUsed left an mtime %v old at %v", cacheMtimeInterval, info.ModTime())
	}

	markUsed(filepath.Join(t.TempDir(), "missing"), now) // must not panic or create
}

// A hit refreshes the entry, so the next trim keeps it.
func TestStoreGetHitSurvivesTrim(t *testing.T) {
	root := t.TempDir()
	key := trimTestKey('f')
	if err := storePut(root, key, cacheEntry{files: pkgOutput{"a.x.go": []byte("package a\n")}}); err != nil {
		t.Fatal(err)
	}
	p := entryPath(root, key)
	old := time.Now().Add(-30 * 24 * time.Hour)
	os.Chtimes(p, old, old)
	if _, status, _ := storeGet(root, key); status != cacheLookupHit {
		t.Fatalf("storeGet status = %v, want hit", status)
	}
	trimCache(root, time.Now())
	if _, status, _ := storeGet(root, key); status != cacheLookupHit {
		t.Fatalf("after trim storeGet status = %v; a hit must refresh the entry", status)
	}
}

// A shard that is a symlink is not followed: the trim stays inside the root.
func TestTrimCacheSkipsSymlinkedShard(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	writeSentinel(root)
	victim := filepath.Join(outside, trimTestKey('a'))
	writeAged(t, victim, time.Now().Add(-30*24*time.Hour))
	if err := os.Symlink(outside, filepath.Join(root, "aa")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	if !trimCache(root, time.Now()) {
		t.Fatal("trimCache did not scan")
	}
	if !exists(victim) {
		t.Fatal("trim followed a symlinked shard and deleted a file outside the cache")
	}
}
