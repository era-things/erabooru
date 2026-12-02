//go:build !embeddings && !vips

package processing

func IngestImageWithVips(string, int) (int, int, []byte, error) {
	return 0, 0, nil, ErrVipsUnavailable
}

func ThumbnailSquareRGB24([]byte, int) ([]byte, error) {
	return nil, ErrVipsUnavailable
}

func ThumbnailSquareRGB24File(string, int) ([]byte, error) {
	return nil, ErrVipsUnavailable
}
