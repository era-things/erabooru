//go:build !embeddings && !vips

package processing

func IngestImageWithVips(string, int) (int, int, []byte, error) {
	return 0, 0, nil, ErrVipsUnavailable
}
