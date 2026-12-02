package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"era/booru/internal/config"
	"era/booru/internal/db"
	"era/booru/internal/processing"
	"era/booru/internal/queue"
	"era/booru/internal/search"
	"era/booru/internal/storage"
	"era/booru/internal/workers/mediaworker"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertest"
	"github.com/riverqueue/river/rivertype"
)

func TestLifecycleRetryDeletionAndReupload(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_DSN to an isolated test database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := db.Open(ctx, &config.Config{PostgresDSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	store, err := storage.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	process := &mediaworker.ProcessWorker{Store: store, DB: pool, Decode: processing.NewLimiter(1)}
	cleanup := &mediaworker.CleanupWorker{Store: store, DB: pool}
	repair := &mediaworker.RepairWorker{Store: store, DB: pool}
	workers := river.NewWorkers()
	river.AddWorker(workers, process)
	river.AddWorker(workers, cleanup)
	river.AddWorker(workers, repair)
	client, err := queue.NewClient(ctx, pool, workers, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	RegisterMediaRoutes(router, pool, store, client, nil, search.NewVectorStore(), processing.NewInferenceLimiter(1), nil, nil, 0, false)
	RegisterAdminRoutes(router, pool, client, nil, config.MetadataImportLimits{})
	request := func(method, path string, body []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		if method == http.MethodPost && path == "/api/media" {
			r = mediaUploadRequest(t, "2026-11-09T13-04-05Z.png", "image/png", body, false)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	repairWorker := rivertest.NewWorker(t, riverpgxv5.New(pool), &river.Config{}, repair)
	runRepair := func() {
		t.Helper()
		start := func() int64 {
			response := request(http.MethodPost, "/api/admin/regenerate", nil)
			var job struct {
				ID int64 `json:"job_id"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &job); err != nil || response.Code != http.StatusAccepted || job.ID == 0 {
				t.Fatalf("enqueue repair: %d %s", response.Code, response.Body)
			}
			return job.ID
		}
		id := start()
		if duplicate := start(); duplicate != id {
			t.Fatalf("repair created duplicate job %d while %d was active", duplicate, id)
		}
		defer pool.Exec(context.Background(), `DELETE FROM river_job WHERE id=$1`, id)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background())
		job, err := client.JobGetTx(ctx, tx, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := repairWorker.WorkJob(ctx, t, tx, job); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		status := request(http.MethodGet, fmt.Sprintf("/api/admin/regenerate/%d", id), nil)
		if status.Code != http.StatusOK || !strings.Contains(status.Body.String(), `"state":"completed"`) {
			t.Fatalf("repair status: %d %s", status.Code, status.Body)
		}
	}
	// Deliberately invalid bytes let ingestion fail without depending on ffmpeg.
	content := []byte(fmt.Sprintf("lifecycle integration: invalid image %d", time.Now().UnixNano()))
	upload := request(http.MethodPost, "/api/media", content)
	if upload.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", upload.Code, upload.Body)
	}
	var uploaded struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(upload.Body.Bytes(), &uploaded); err != nil {
		t.Fatal(err)
	}
	id := uploaded.ID
	defer pool.Exec(context.Background(), `DELETE FROM river_job WHERE args->>'key'=$1`, id)
	defer pool.Exec(context.Background(), `DELETE FROM media WHERE id=$1`, id)
	defer pool.Exec(context.Background(), `DELETE FROM deleted_media WHERE id=$1`, id)
	checkExists := func(want int) {
		t.Helper()
		response := request(http.MethodHead, "/api/media/"+id, nil)
		if response.Code != want || response.Body.Len() != 0 || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("existence: status=%d body=%q headers=%v", response.Code, response.Body, response.Header())
		}
	}
	checkExists(http.StatusOK) // Queued originals already count as uploaded.
	generation, status, err := db.MediaLifecycle(ctx, pool, id)
	if err != nil || status != "queued" {
		t.Fatalf("queued: %s %v", status, err)
	}
	fileURL := "/files/originals/" + strings.ToUpper(id) + "?g=" + generation
	req := httptest.NewRequest(http.MethodGet, fileURL, nil)
	req.Header.Set("Range", "bytes=0-4")
	ranged := httptest.NewRecorder()
	router.ServeHTTP(ranged, req)
	if ranged.Code != http.StatusPartialContent || ranged.Body.String() != string(content[:5]) ||
		ranged.Header().Get("Content-Type") != "application/octet-stream" || ranged.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("pending original range: %d %s %v", ranged.Code, ranged.Body, ranged.Header())
	}
	etag := ranged.Header().Get("ETag")
	if gotCC := ranged.Header().Get("Cache-Control"); gotCC != "no-cache" {
		t.Fatalf("pending original Cache-Control=%q, want no-cache", gotCC)
	}
	head := request(http.MethodHead, fileURL, nil)
	if head.Code != http.StatusOK || head.Body.Len() != 0 || etag == "" || head.Header().Get("ETag") != etag {
		t.Fatalf("file head: %d %v", head.Code, head.Header())
	}
	if response := request(http.MethodHead, "/api/media/00000000000000000000000000000000", nil); response.Code != http.StatusNotFound {
		t.Fatalf("missing media existence: %d", response.Code)
	}
	detail := request(http.MethodGet, "/api/media/"+id, nil)
	if detail.Code != 200 {
		t.Fatalf("pending detail: %d %s", detail.Code, detail.Body)
	}
	var state struct {
		Status       string `json:"status"`
		OriginalName string `json:"original_name"`
	}
	if err := json.Unmarshal(detail.Body.Bytes(), &state); err != nil || (state.Status != "queued" || state.OriginalName != "2026-11-09T13-04-05Z.png") {
		t.Fatalf("pending response: %s %v", detail.Body, err)
	}
	ingestion := request(http.MethodGet, "/api/media/ingestion?id="+strings.ToUpper(id)+"&id=00000000000000000000000000000000", nil)
	var progress struct {
		Media []mediaIngestionResponse `json:"media"`
	}
	if err := json.Unmarshal(ingestion.Body.Bytes(), &progress); err != nil || ingestion.Code != http.StatusOK ||
		ingestion.Header().Get("Cache-Control") != "no-store" || len(progress.Media) != 1 ||
		progress.Media[0].ID != id || progress.Media[0].Status != "queued" || progress.Media[0].URL != "" {
		t.Fatalf("pending upload progress: %d %s %v", ingestion.Code, ingestion.Body, err)
	}
	// Transient probe failure on attempt 1 transitions to retrying, then attempt 3 transitions to failed.
	emptyPath := t.TempDir()
	origPath := os.Getenv("PATH")
	job := &river.Job[queue.ProcessArgs]{JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: 3}, Args: queue.ProcessArgs{Key: id, Generation: generation, ContentType: "video/mp4"}}
	func() {
		if err := os.Setenv("PATH", emptyPath); err != nil {
			t.Fatal(err)
		}
		defer os.Setenv("PATH", origPath)
		if err := process.Work(ctx, job); err == nil {
			t.Fatal("invalid video accepted")
		}
	}()
	_, status, err = db.MediaLifecycle(ctx, pool, id)
	if err != nil || status != "retrying" {
		t.Fatalf("retrying: %s %v", status, err)
	}
	job.Attempt = 3
	if err := process.Work(ctx, job); err == nil {
		t.Fatal("invalid video accepted")
	}
	_, status, err = db.MediaLifecycle(ctx, pool, id)
	if err != nil || status != "failed" {
		t.Fatalf("terminal: %s %v", status, err)
	}
	checkExists(http.StatusOK) // Processing failures need repair, not a re-upload.
	if started, err := db.StartIngestion(ctx, pool, id, generation); err != nil || started {
		t.Fatalf("terminal restarted: %v %v", started, err)
	}
	// A finishing job still owns its uniqueness slot. Repair must wait for it.
	runRepair()
	_, status, _ = db.MediaLifecycle(ctx, pool, id)
	if status != "failed" {
		t.Fatal("repair requeued while River job still active")
	}
	if _, err := pool.Exec(ctx, `UPDATE river_job SET state='cancelled', finalized_at=now() WHERE kind='process_media' AND args->>'key'=$1`, id); err != nil {
		t.Fatal(err)
	}
	runRepair()
	_, status, err = db.MediaLifecycle(ctx, pool, id)
	if err != nil || status != "queued" {
		t.Fatalf("repair did not requeue: %s %v", status, err)
	}
	if response := request(http.MethodDelete, "/api/media/"+id, nil); response.Code != 204 {
		t.Fatalf("delete: %d %s", response.Code, response.Body)
	}
	if response := request(http.MethodGet, "/api/media/"+id, nil); response.Code != 404 {
		t.Fatalf("deleted detail: %d", response.Code)
	}
	checkExists(http.StatusNotFound) // Even before original-file cleanup finishes.
	req = httptest.NewRequest(http.MethodGet, fileURL, nil)
	req.Header.Set("If-None-Match", etag)
	deletedFile := httptest.NewRecorder()
	router.ServeHTTP(deletedFile, req)
	if deletedFile.Code != http.StatusNotFound || deletedFile.Header().Get("Cache-Control") != "" {
		t.Fatalf("deleted file revalidation: %d %v", deletedFile.Code, deletedFile.Header())
	}
	var cleanupJobs int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM river_job WHERE kind='cleanup_media' AND args->>'key'=$1`, id).Scan(&cleanupJobs); err != nil || cleanupJobs != 1 {
		t.Fatalf("cleanup not durable: %d %v", cleanupJobs, err)
	}
	// Make file cleanup fail after removing the original.
	if err := os.MkdirAll(store.PreviewPath(id), 0755); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(store.PreviewPath(id), "blocked")
	if err := os.WriteFile(blocker, []byte("block removal"), 0600); err != nil {
		t.Fatal(err)
	}
	cleanupJob := &river.Job[queue.CleanupArgs]{Args: queue.CleanupArgs{Key: id, Generation: generation}}
	if err := cleanup.Work(ctx, cleanupJob); err == nil {
		t.Fatal("expected cleanup failure")
	}
	// Recreate an orphan original to reproduce the original resurrection bug.
	if err := store.PutOriginal(ctx, id, bytes.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	runRepair()
	if exists, err := db.MediaExists(ctx, pool, id); err != nil || exists {
		t.Fatalf("deleted item resurrected: %v %v", exists, err)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := cleanup.Work(ctx, cleanupJob); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(store.OriginalPath(id)); !os.IsNotExist(err) {
		t.Fatalf("cleanup left original: %v", err)
	}
	// Re-upload explicitly restores the content with a fresh generation.
	if response := request(http.MethodPost, "/api/media", content); response.Code != 201 {
		t.Fatalf("reupload: %d %s", response.Code, response.Body)
	}
	newGeneration, _, err := db.MediaLifecycle(ctx, pool, id)
	if err != nil || newGeneration == generation {
		t.Fatalf("generation not replaced: %s %v", newGeneration, err)
	}
	// A delayed cleanup job must not remove the replacement original.
	if err := cleanup.Work(ctx, cleanupJob); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(store.OriginalPath(id)); err != nil {
		t.Fatalf("old cleanup removed replacement: %v", err)
	}
	if err := db.RecordIngestionError(ctx, pool, id, generation, "failed", errors.New("old job")); err != nil {
		t.Fatal(err)
	}
	_, status, err = db.MediaLifecycle(ctx, pool, id)
	if err != nil || status != "queued" {
		t.Fatalf("stale attempt changed replacement: %s %v", status, err)
	}
	// Cleanup and a fresh upload can race in either order. The publication lock
	// must leave the explicitly uploaded generation and its original intact.
	if response := request(http.MethodDelete, "/api/media/"+id, nil); response.Code != 204 {
		t.Fatalf("second delete: %d", response.Code)
	}
	start := make(chan struct{})
	cleanupResult := make(chan error, 1)
	uploadResult := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		<-start
		cleanupResult <- cleanup.Work(ctx, &river.Job[queue.CleanupArgs]{Args: queue.CleanupArgs{Key: id, Generation: newGeneration}})
	}()
	go func() { <-start; uploadResult <- request(http.MethodPost, "/api/media", content) }()
	close(start)
	if err := <-cleanupResult; err != nil {
		t.Fatal(err)
	}
	if response := <-uploadResult; response.Code != 201 {
		t.Fatalf("concurrent reupload: %d %s", response.Code, response.Body)
	}
	if _, err := os.Stat(store.OriginalPath(id)); err != nil {
		t.Fatalf("concurrent cleanup removed replacement: %v", err)
	}
	if current, _, err := db.MediaLifecycle(ctx, pool, id); err != nil || current == newGeneration {
		t.Fatalf("concurrent replacement: %s %v", current, err)
	}
	// Missing DELETEs are idempotent, and never manufacture deletion markers.
	if response := request(http.MethodDelete, "/api/media/00000000000000000000000000000000", nil); response.Code != 204 {
		t.Fatalf("missing delete: %d", response.Code)
	}
	if _, _, err := db.MediaLifecycle(ctx, pool, "00000000000000000000000000000000"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}

	// Ready media with matching ?g=<generation> serves immutable cache headers,
	// populates the file metadata cache, and is immediately invalidated by delete.
	readyGen, _, err := db.MediaLifecycle(ctx, pool, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutPreview(ctx, id, bytes.NewReader([]byte("preview-bytes"))); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteIngestionTx(ctx, tx, db.Media{ID: id, Generation: readyGen, Format: "png", Width: 10, Height: 10, Size: int64(len(content))}); err != nil {
		tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	detailReady := request(http.MethodGet, "/api/media/"+id, nil)
	if detailReady.Code != http.StatusOK {
		t.Fatalf("ready detail: %d %s", detailReady.Code, detailReady.Body)
	}
	var readyBody struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(detailReady.Body.Bytes(), &readyBody); err != nil || readyBody.URL != "/files/originals/"+id+"?g="+readyGen {
		t.Fatalf("expected generation-stamped original url, got %q (%v)", readyBody.URL, err)
	}
	immutableOrig := request(http.MethodGet, readyBody.URL, nil)
	if immutableOrig.Code != http.StatusOK || immutableOrig.Header().Get("Cache-Control") != "private, max-age=31536000, immutable" {
		t.Fatalf("immutable original: code=%d cc=%q", immutableOrig.Code, immutableOrig.Header().Get("Cache-Control"))
	}
	immutablePrev := request(http.MethodGet, "/files/previews/"+id+"?g="+readyGen, nil)
	if immutablePrev.Code != http.StatusOK || immutablePrev.Header().Get("Cache-Control") != "private, max-age=31536000, immutable" {
		t.Fatalf("immutable preview: code=%d cc=%q", immutablePrev.Code, immutablePrev.Header().Get("Cache-Control"))
	}
	for _, kind := range []string{"originals", "previews"} {
		for _, suffix := range []string{"", "?g=" + generation} {
			path := "/files/" + kind + "/" + id + suffix
			if response := request(http.MethodGet, path, nil); response.Code != http.StatusNotFound {
				t.Fatalf("file request for missing or stale generation %s: %d", path, response.Code)
			}
		}
	}
	if response := request(http.MethodDelete, "/api/media/"+id, nil); response.Code != http.StatusNoContent {
		t.Fatalf("delete cached media: %d", response.Code)
	}
	if afterDelete := request(http.MethodGet, readyBody.URL, nil); afterDelete.Code != http.StatusNotFound {
		t.Fatalf("deleted media still served: %d", afterDelete.Code)
	}
}
