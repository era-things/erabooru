package api

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"era/booru/internal/config"
	"github.com/gin-gonic/gin"
)

func TestMetadataImportLimitsAndChecksum(t *testing.T) {
	raw := []byte("{\"version\":3}\n")
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	if _, err := writer.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	valid := buf.Bytes()
	bad := bytes.Clone(valid)
	bad[len(bad)-8] ^= 0xff // Corrupt the gzip checksum, leaving the JSON intact.
	for _, tc := range []struct {
		name                 string
		body                 []byte
		compressed, expanded int
		want                 int
	}{
		{"exact_limits", valid, len(valid), len(raw), http.StatusOK},
		{"compressed_overflow", valid, len(valid) - 1, len(raw), http.StatusRequestEntityTooLarge},
		{"expanded_overflow", valid, len(valid), len(raw) - 1, http.StatusRequestEntityTooLarge},
		{"bad_checksum", bad, len(bad), len(raw), http.StatusBadRequest},
		{"truncated_trailer", valid[:len(valid)-1], len(valid), len(raw), http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gin.New()
			r.POST("/import", importTagsHandler(nil, config.MetadataImportLimits{
				Compressed: int64(tc.compressed), Expanded: int64(tc.expanded),
			}))
			req := httptest.NewRequest(http.MethodPost, "/import", bytes.NewReader(tc.body))
			req.ContentLength = -1
			response := httptest.NewRecorder()
			r.ServeHTTP(response, req)
			if response.Code != tc.want {
				t.Fatalf("got %d, want %d: %s", response.Code, tc.want, response.Body)
			}
		})
	}
}

func TestMetadataRecordValidation(t *testing.T) {
	for _, test := range []struct {
		name    string
		version int
		item    metadataRecord
		valid   bool
	}{
		{"legacy dates", 2, metadataRecord{ID: "media", Dates: []metadataDate{{"upload", "2021-01-02"}}}, true},
		{"timestamp", 3, metadataRecord{ID: "media", NegativeTags: []string{}, Dates: []metadataDate{{"upload", "2021-01-02T03:04:05.123456Z"}}}, true},
		{"missing negatives", 3, metadataRecord{ID: "media"}, false},
		{"conflicting feedback", 3, metadataRecord{ID: "media", Tags: []string{"cat"}, NegativeTags: []string{" cat "}}, false},
		{"rejected system tag", 3, metadataRecord{ID: "media", NegativeTags: []string{"tagme"}}, false},
		{"missing ID", 3, metadataRecord{NegativeTags: []string{}}, false},
		{"invalid date", 3, metadataRecord{ID: "media", NegativeTags: []string{}, Dates: []metadataDate{{"upload", "bad"}}}, false},
		{"duplicate dates", 3, metadataRecord{ID: "media", NegativeTags: []string{}, Dates: []metadataDate{{"upload", "2021-01-02T00:00:00Z"}, {"upload", "2021-01-02T00:00:00Z"}}}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := test.item.metadata(test.version)
			if (err == nil) != test.valid {
				t.Fatalf("valid=%v, err=%v", test.valid, err)
			}
		})
	}
	legacy, err := (metadataRecord{ID: "media"}).metadata(2)
	if err != nil || legacy.NegativeTags != nil {
		t.Fatalf("legacy import must preserve feedback: %+v, %v", legacy, err)
	}
	item, err := (metadataRecord{ID: "media", NegativeTags: []string{" cat ", "cat"}, Dates: []metadataDate{{"upload", "2021-01-02T03:04:05.123456Z"}}}).metadata(3)
	if err != nil || len(item.NegativeTags) != 1 || item.Dates[0].Value.Nanosecond() != 123456000 || item.Dates[0].Value.Hour() != 3 {
		t.Fatalf("normalization or precision lost: %+v, %v", item, err)
	}
	if !item.Dates[0].Value.Equal(time.Date(2021, 1, 2, 3, 4, 5, 123456000, time.UTC)) {
		t.Fatal("date changed")
	}
}
