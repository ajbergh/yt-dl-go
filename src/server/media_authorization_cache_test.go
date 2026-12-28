package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func cachedMediaAuthEntry(path mediaAuthFile) *mediaAuthCacheEntry {
	mediaAuthCache.mu.Lock()
	defer mediaAuthCache.mu.Unlock()
	return mediaAuthCache.entries[string(path)]
}

func clearCachedMediaAuthEntry(path mediaAuthFile) {
	mediaAuthCache.mu.Lock()
	defer mediaAuthCache.mu.Unlock()
	delete(mediaAuthCache.entries, string(path))
}

func TestMediaAuthLookupUsesCachedValidation(t *testing.T) {
	path := writeTestGrant(t, "", "b2xk")
	t.Cleanup(func() { clearCachedMediaAuthEntry(path) })
	grant := path.lookup(grantVideo, "android")
	if grant == nil || grant.GVSToken != "b2xk" {
		t.Fatal("valid cached media grant was not returned")
	}
	first := cachedMediaAuthEntry(path)
	if first == nil {
		t.Fatal("validated media authorization file was not cached")
	}
	secondGrant := path.lookup(grantVideo, "android")
	if secondGrant == nil || secondGrant.GVSToken != "b2xk" {
		t.Fatal("cached media grant was not returned on second lookup")
	}
	if second := cachedMediaAuthEntry(path); second != first {
		t.Fatal("unchanged media authorization file was reloaded instead of using the cache")
	}
	if _, err := path.read(); err != nil {
		t.Fatalf("cached read failed: %v", err)
	}
	if third := cachedMediaAuthEntry(path); third != first {
		t.Fatal("cached read reloaded an unchanged media authorization file")
	}
	// Returned grant values must not mutate the cached entry.
	firstGrant := path.lookup(grantVideo, "android")
	firstGrant.GVSToken = "mutated"
	if again := path.lookup(grantVideo, "android"); again == nil || again.GVSToken != "b2xk" {
		t.Fatal("caller mutated cached media grant")
	}
}

func TestMediaAuthCacheInvalidatesOnRewrite(t *testing.T) {
	path := writeTestGrant(t, "", "b2xk")
	t.Cleanup(func() { clearCachedMediaAuthEntry(path) })
	if grant := path.lookup(grantVideo, "android"); grant == nil || grant.GVSToken != "b2xk" {
		t.Fatal("initial media grant was not returned")
	}
	first := cachedMediaAuthEntry(path)
	if first == nil {
		t.Fatal("initial media authorization file was not cached")
	}
	writeTestGrant(t, path, "bmV3")
	// Ensure the rewrite is observable even on filesystems with coarse mtime.
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(string(path), future, future); err != nil {
		t.Fatal(err)
	}
	grant := path.lookup(grantVideo, "android")
	if grant == nil || grant.GVSToken != "bmV3" {
		t.Fatalf("rewritten media grant was not invalidated: %+v", grant)
	}
	if second := cachedMediaAuthEntry(path); second == nil || second == first {
		t.Fatal("rewritten media authorization file did not replace cache entry")
	}
	if err := os.WriteFile(string(path), []byte("null"), 0600); err != nil {
		t.Fatal(err)
	}
	if grant := path.lookup(grantVideo, "android"); grant != nil {
		t.Fatal("invalid rewritten media authorization file returned a stale grant")
	}
	if cachedMediaAuthEntry(path) != nil {
		t.Fatal("invalid rewritten media authorization file remained cached")
	}
	if _, err := path.read(); !errors.Is(err, errMediaAuthFile) {
		t.Fatalf("invalid media authorization file error = %v", err)
	}
}

func TestMediaAuthLookupSurfacesReadErrors(t *testing.T) {
	missing := mediaAuthFile(filepath.Join(t.TempDir(), "missing.json"))
	if grant := missing.lookup(grantVideo, "android"); grant != nil {
		t.Fatal("missing media authorization file returned a grant")
	}
	grant, err := missing.lookupGrant(grantVideo, "android")
	if grant != nil || !errors.Is(err, errMediaAuthFile) {
		t.Fatalf("lookupGrant() = %+v, %v; want errMediaAuthFile", grant, err)
	}
	if _, err := missing.read(); !errors.Is(err, errMediaAuthFile) {
		t.Fatalf("read() error = %v; want errMediaAuthFile", err)
	}
}
