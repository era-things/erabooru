package api

import (
	"net/url"
	"testing"
)

func TestMediaSearchQueries(t *testing.T) {
	for _, test := range []struct {
		query, tags, vector string
		random              bool
	}{
		{"q=tag&vector=1", "", "tag", false},
		{"q=tag&vector=1&vector_q=", "tag", "tag", false},
		{"q=tag&vector=1&vector_q=++", "tag", "tag", false},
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
