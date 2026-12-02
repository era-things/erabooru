package processing

import (
	"errors"
	"fmt"
	"strings"
)

// ErrPermanentMedia identifies decode, container, or buffer errors that cannot
// succeed on retry and should cancel durable processing immediately.
var ErrPermanentMedia = errors.New("permanent media processing failure")

// PermanentMedia marks err with ErrPermanentMedia when non-nil.
func PermanentMedia(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrPermanentMedia) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrPermanentMedia, err)
}

// IsPermanentFFmpegStderr reports whether FFmpeg/ffprobe stderr describes a
// specific container/codec rejection rather than a transient I/O or system failure.
func IsPermanentFFmpegStderr(stderr string) bool {
	if stderr == "" {
		return false
	}
	for _, marker := range []string{
		"Invalid data found when processing input",
		"could not find codec parameters",
		"does not contain any stream",
		"moov atom not found",
	} {
		if strings.Contains(stderr, marker) {
			return true
		}
	}
	return strings.Contains(stderr, "Decoder (codec") && strings.Contains(stderr, "not found")
}
