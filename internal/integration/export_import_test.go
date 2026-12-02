package integration_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	common "era/booru/internal/integration/common"
	"era/booru/internal/server"
	"github.com/jackc/pgx/v5"
)

func createTestDatabase(t *testing.T, ctx context.Context, admin *pgx.Conn, dsn string) string {
	t.Helper()
	name := "erabooru_export_" + strings.ToLower(rand.Text())
	identifier := pgx.Identifier{name}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+identifier); err != nil {
		t.Fatalf("create test database: %v", err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.Exec(cleanup, "DROP DATABASE "+identifier); err != nil {
			t.Errorf("drop test database: %v", err)
		}
	})
	if !strings.HasPrefix(dsn, "postgres://") && !strings.HasPrefix(dsn, "postgresql://") {
		return dsn + " dbname=" + name
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse test database URL: %v", err)
	}
	parsed.Path = "/" + name
	parsed.RawPath = ""
	params := parsed.Query()
	params.Del("database")
	params.Del("dbname")
	parsed.RawQuery = params.Encode()
	return parsed.String()
}

func TestExportImportCycle(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_DSN to an isolated pgvector server with permission to create test databases")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close(context.Background()) })
	sourceDSN := createTestDatabase(t, ctx, admin, dsn)
	destinationDSN := createTestDatabase(t, ctx, admin, dsn)
	cfg := common.SetupEnv(t, sourceDSN)

	srv, err := server.New(ctx, cfg)
	if err != nil {
		t.Fatalf("server: %v", err)
	}
	defer srv.Close()

	ts := httptest.NewServer(srv.Router)
	defer ts.Close()
	client := ts.Client()
	ec := common.NewClient(t, client, ts.URL)

	img1Hash := ec.UploadAndWait(ctx, filepath.Join("testdata", "img1.png"))
	img2Hash := ec.UploadAndWait(ctx, filepath.Join("testdata", "img2.png"))
	img3Hash := ec.UploadAndWait(ctx, filepath.Join("testdata", "img3.png"))

	ec.AddTags(img1Hash, []string{"alpha"})
	ec.AddTags(img2Hash, []string{"beta"})
	ec.AddTags(img3Hash, []string{"gamma"})

	ec.SetUploadDate(img1Hash, "2021-01-02")
	ec.SetUploadDate(img2Hash, "2022-02-03")

	resp, err := client.Get(ts.URL + "/api/admin/metadata")
	if err != nil {
		t.Fatalf("export request: %v", err)
	}
	first, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("export response %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Disposition"); got != `attachment; filename="metadata.ndjson.gz"` {
		t.Fatalf("export filename: %q", got)
	}
	items1 := common.ParseExport(t, first)
	if len(items1) != 3 {
		t.Fatalf("expected three exported media records, got %d", len(items1))
	}

	srv.Close()
	ts.Close()

	cfg.PostgresDSN = destinationDSN
	srv, err = server.New(ctx, cfg)
	if err != nil {
		t.Fatalf("restart server: %v", err)
	}
	defer srv.Close()

	// Create new HTTP test server
	ts = httptest.NewServer(srv.Router)
	defer ts.Close()
	client = ts.Client()
	ec = common.NewClient(t, client, ts.URL)

	// Repair discovers the source originals in the shared media directory.
	resp, err = client.Post(ts.URL+"/api/admin/regenerate", "application/json", nil)
	if err != nil {
		t.Fatalf("regenerate request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("regenerate response %d", resp.StatusCode)
	}

	ec.WaitForMedia(img1Hash, 30*time.Second)
	ec.WaitForMedia(img2Hash, 30*time.Second)
	ec.WaitForMedia(img3Hash, 30*time.Second)

	resp, err = client.Post(ts.URL+"/api/admin/metadata", "application/gzip", bytes.NewReader(first))
	if err != nil {
		t.Fatalf("import request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("import response %d", resp.StatusCode)
	}

	resp, err = client.Get(ts.URL + "/api/admin/metadata")
	if err != nil {
		t.Fatalf("re-export request: %v", err)
	}
	second, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("re-export response %d", resp.StatusCode)
	}
	items2 := common.ParseExport(t, second)

	sort.Slice(items1, func(i, j int) bool { return items1[i]["id"].(string) < items1[j]["id"].(string) })
	sort.Slice(items2, func(i, j int) bool { return items2[i]["id"].(string) < items2[j]["id"].(string) })

	if !reflect.DeepEqual(items1, items2) {
		t.Fatalf("export/import mismatch:\nfirst: %+v\nrestored: %+v", items1, items2)
	}
}
