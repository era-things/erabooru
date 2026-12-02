package mediaworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"era/booru/internal/processing"
)

func ingestImageWithFFmpeg(ctx context.Context, src string) (width, height int, preview []byte, err error) {
	width, height, err = probeImage(ctx, src)
	if err != nil {
		return 0, 0, nil, err
	}
	preview, err = ffmpegPreview(ctx, src, "")
	return width, height, preview, err
}

func probeImage(ctx context.Context, src string) (int, int, error) {
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-threads", processing.FFmpegThreads(),
		"-select_streams", "v:0", "-read_intervals", "%+#1",
		"-show_entries", "frame=width,height:frame_side_data=rotation", "-of", "json", "-i", src).Output()
	if err != nil {
		return 0, 0, decodeCommandError(ctx, "ffprobe image", err)
	}
	var result struct {
		Frames []struct {
			Width    int
			Height   int
			SideData []struct{ Rotation int } `json:"side_data_list"`
		}
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return 0, 0, fmt.Errorf("read ffprobe image metadata: %w", err)
	}
	if len(result.Frames) == 0 || result.Frames[0].Width <= 0 || result.Frames[0].Height <= 0 {
		return 0, 0, processing.PermanentMedia(errors.New("ffprobe could not decode an image frame"))
	}
	frame := result.Frames[0]
	for _, data := range frame.SideData {
		if data.Rotation%180 != 0 {
			return frame.Height, frame.Width, nil
		}
	}
	return frame.Width, frame.Height, nil
}

func decodeCommandError(ctx context.Context, operation string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		stderr := strings.TrimSpace(string(exit.Stderr))
		wrapped := fmt.Errorf("%s: %w: %s", operation, err, stderr)
		if processing.IsPermanentFFmpegStderr(stderr) {
			return processing.PermanentMedia(wrapped)
		}
		return wrapped
	}
	return fmt.Errorf("%s: %w", operation, err)
}
