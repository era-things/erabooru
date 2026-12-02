package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestMediaSearchQueries(t *testing.T) {
	for _, test := range []struct {
		query, tags, vector string
		random              bool
	}{
		{"q=tag&vector=1&vector_q=forest", "tag", "forest", false},
		{"q=tag&vector=1", "tag", "", false},
		{"q=tag&vector_q=forest", "tag", "forest", false},
		{"q=tag&vector_q=++", "tag", "", false},
		{"q=tag&vector=1&vector_q=forest&sort=random&seed=saved", "tag", "", true},
	} {
		t.Run(test.query, func(t *testing.T) {
			params, err := url.ParseQuery(test.query)
			if err != nil {
				t.Fatal(err)
			}
			tags, vector, random := mediaSearchQueries(params)
			if tags != test.tags || vector != test.vector || random != test.random {
				t.Fatalf("got tags=%q vector=%q random=%v", tags, vector, random)
			}
		})
	}
}

func TestBindLimitedJSONOrAbort(t *testing.T) {
	r := gin.New()
	r.POST("/limited", func(c *gin.Context) {
		var body struct {
			Value string `json:"value"`
		}
		if !bindLimitedJSONOrAbort(c, &body, 32) {
			return
		}
		c.Status(http.StatusOK)
	})

	for _, tc := range []struct {
		name    string
		body    string
		chunked bool
		want    int
	}{
		{"valid", `{"value":"ok"}`, false, http.StatusOK},
		{"malformed", `{"value":`, false, http.StatusBadRequest},
		{"trailing_json", `{"value":"ok"}{"value":"two"}`, false, http.StatusBadRequest},
		{"oversized", `{"value":"0123456789abcdefghijklmnop"}`, false, http.StatusRequestEntityTooLarge},
		{"oversized_whitespace_known_length", `{"value":"ok"}` + strings.Repeat(" ", 32), false, http.StatusRequestEntityTooLarge},
		{"oversized_whitespace_chunked", `{"value":"ok"}` + strings.Repeat(" ", 32), true, http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/limited", strings.NewReader(tc.body))
			if tc.chunked {
				req.ContentLength = -1
			}
			req.Header.Set("Content-Type", "application/json")
			res := httptest.NewRecorder()
			r.ServeHTTP(res, req)
			if res.Code != tc.want {
				t.Fatalf("got %d, want %d", res.Code, tc.want)
			}
		})
	}
}
