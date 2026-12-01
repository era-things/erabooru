package storage

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestStoreLifecycle(t *testing.T) {
	store, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	id, existed, err := store.PutHashedOriginal(ctx, bytes.NewBufferString("hashed"))
	if err != nil || existed || id != "afd9fe2e29bcfac47456c5db865d13ef" {
		t.Fatalf("hashed original: id=%q existed=%v err=%v", id, existed, err)
	}
	duplicateID, existed, err := store.PutHashedOriginal(ctx, bytes.NewBufferString("hashed"))
	if err != nil || !existed || duplicateID != id {
		t.Fatalf("duplicate hashed original: id=%q existed=%v err=%v", duplicateID, existed, err)
	}

	if err := store.PutOriginal(ctx, "media", bytes.NewBufferString("original")); err != nil {
		t.Fatal(err)
	}
	if err := store.PutOriginal(ctx, "media", bytes.NewBufferString("duplicate")); !errors.Is(err, ErrExists) {
		t.Fatalf("expected ErrExists, got %v", err)
	}

	for _, value := range []string{"first", "replacement"} {
		if err := store.PutPreview(ctx, "media", bytes.NewBufferString(value)); err != nil {
			t.Fatal(err)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := store.PutPreview(cancelled, "media", bytes.NewBufferString("cancelled")); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled replacement returned %v", err)
	}
	preview, err := os.ReadFile(store.PreviewPath("media"))
	if err != nil {
		t.Fatal(err)
	}
	if string(preview) != "replacement" {
		t.Fatalf("unexpected preview %q", preview)
	}

	if err := store.Remove("media"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(store.OriginalPath("media")); !os.IsNotExist(err) {
		t.Fatalf("original still exists: %v", err)
	}
}

func TestStagedOriginalIsPrivateAndDiscardable(t *testing.T) {
	store, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	staged, err := store.StageOriginal(context.Background(), bytes.NewBufferString("private upload"))
	if err != nil {
		t.Fatal(err)
	}
	defer staged.Close()
	if _, err := os.Stat(store.OriginalPath(staged.ID)); !os.IsNotExist(err) {
		t.Fatalf("unvalidated upload was published: %v", err)
	}
	if entries, err := os.ReadDir(store.OriginalsDir()); err != nil || len(entries) != 0 {
		t.Fatalf("staging exposed through originals directory: %v %v", entries, err)
	}
	if err := store.WalkOriginals(context.Background(), func(id string) error {
		t.Fatalf("repair saw staged upload %q", id)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	staged.Close()
	entries, err := os.ReadDir(store.OriginalsDir())
	if err != nil || len(entries) != 0 {
		t.Fatalf("discard left files: %v %v", entries, err)
	}
	if entries, err := os.ReadDir(store.incoming); err != nil || len(entries) != 1 || entries[0].Name() != ".sweep.lock" {
		t.Fatalf("discard left staging files: %v %v", entries, err)
	}
}

func TestStoreShardingMigrationAndIncomingSweep(t *testing.T) {
	root := t.TempDir()
	originalsDir := filepath.Join(root, "originals")
	previewsDir := filepath.Join(root, "previews")
	incomingDir := filepath.Join(root, ".incoming")
	for _, dir := range []string{originalsDir, previewsDir, incomingDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	const (
		legacyID   = "ab1234567890abcdef1234567890abcd"
		conflictID = "cd1234567890abcdef1234567890abcd"
	)
	if err := os.WriteFile(filepath.Join(originalsDir, legacyID), []byte("legacy-orig"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(previewsDir, legacyID), []byte("legacy-prev"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A byte-identical duplicate can be consolidated safely.
	if err := os.MkdirAll(filepath.Join(originalsDir, "cd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(originalsDir, "cd", conflictID), []byte("new-orig"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(originalsDir, conflictID), []byte("new-orig"), 0o644); err != nil {
		t.Fatal(err)
	}

	staleTmp := filepath.Join(incomingDir, "upload-stale")
	freshTmp := filepath.Join(incomingDir, "upload-fresh")
	if err := os.WriteFile(staleTmp, []byte("abandoned"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(freshTmp, []byte("active"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(staleTmp, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	store, err := New(root)
	if err != nil {
		t.Fatal(err)
	}

	wantOrig := filepath.Join(originalsDir, "ab", legacyID)
	if store.OriginalPath(legacyID) != wantOrig {
		t.Fatalf("OriginalPath=%q want %q", store.OriginalPath(legacyID), wantOrig)
	}
	if data, err := os.ReadFile(store.OriginalPath(legacyID)); err != nil || string(data) != "legacy-orig" {
		t.Fatalf("migrated original=%q err=%v", data, err)
	}
	if data, err := os.ReadFile(store.PreviewPath(legacyID)); err != nil || string(data) != "legacy-prev" {
		t.Fatalf("migrated preview=%q err=%v", data, err)
	}
	if _, err := os.Stat(filepath.Join(originalsDir, legacyID)); !os.IsNotExist(err) {
		t.Fatalf("legacy flat original still exists: %v", err)
	}
	if data, err := os.ReadFile(store.OriginalPath(conflictID)); err != nil || string(data) != "new-orig" {
		t.Fatalf("conflict target overwritten: %q %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(originalsDir, conflictID)); !os.IsNotExist(err) {
		t.Fatalf("legacy duplicate original not removed: %v", err)
	}

	var walked []string
	if err := store.WalkOriginals(context.Background(), func(id string) error {
		walked = append(walked, id)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(walked)
	if !slices.Equal(walked, []string{legacyID, conflictID}) {
		t.Fatalf("WalkOriginals=%v", walked)
	}

	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Fatalf("stale incoming file survived sweep: %v", err)
	}
	if _, err := os.Stat(freshTmp); err != nil {
		t.Fatalf("fresh incoming file removed prematurely: %v", err)
	}
	staged, err := store.StageOriginal(context.Background(), bytes.NewBufferString("slow upload"))
	if err != nil {
		t.Fatal(err)
	}
	defer staged.Close()
	if err := os.Chtimes(staged.temp.Name(), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if _, err := New(root); err != nil {
		t.Fatalf("restart with an active lease: %v", err)
	}
	if _, err := staged.Install(); err != nil {
		t.Fatalf("sweep removed an active upload: %v", err)
	}
	conflict := filepath.Join(originalsDir, conflictID)
	if err := os.WriteFile(conflict, []byte("different bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := New(root); err == nil {
		t.Fatal("expected conflicting originals to stop migration")
	}
	if data, err := os.ReadFile(conflict); err != nil || string(data) != "different bytes" {
		t.Fatalf("conflict source lost: %q %v", data, err)
	}
	if data, err := os.ReadFile(store.OriginalPath(conflictID)); err != nil || string(data) != "new-orig" {
		t.Fatalf("conflict target lost: %q %v", data, err)
	}
}
