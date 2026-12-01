package api

import "testing"

func TestLRUCacheGetPutDeleteEvict(t *testing.T) {
	t.Parallel()
	c := newLRUCache[string, int](2)
	c.put("a", 1)
	c.put("b", 2)
	if v, ok := c.get("a"); !ok || v != 1 {
		t.Fatalf("get a: %v %v", v, ok)
	}
	c.put("c", 3) // evicts "b"
	if _, ok := c.get("b"); ok {
		t.Fatal("expected b to be evicted")
	}
	c.delete("a")
	if _, ok := c.get("a"); ok {
		t.Fatal("expected a to be deleted")
	}
	var nilCache *lruCache[string, int]
	nilCache.delete("safe")
}

func TestMediaURLIncludesGeneration(t *testing.T) {
	t.Parallel()
	if got := mediaURL("abc", "gen1", true); got != "/files/previews/abc?g=gen1" {
		t.Fatalf("preview url=%q", got)
	}
	if got := mediaURL("abc", "gen1", false); got != "/files/originals/abc?g=gen1" {
		t.Fatalf("original url=%q", got)
	}
	if got := mediaURL("abc", "", false); got != "/files/originals/abc" {
		t.Fatalf("unversioned original url=%q", got)
	}
}
