package config

import (
	"encoding/json"
	"slices"
	"strings"

	"era/booru/web"
)

type mediaFormat struct {
	Kind       string
	Extensions []string
}

var mediaFormats = func() []mediaFormat {
	var formats []mediaFormat
	if err := json.Unmarshal([]byte(web.MediaFormats), &formats); err != nil {
		panic(err)
	}
	return formats
}()

func ImageFormatSlice() []string {
	return formatExtensions("image")
}

func VideoFormatSlice() []string {
	return formatExtensions("video")
}

func formatExtensions(kind string) []string {
	var extensions []string
	for _, format := range mediaFormats {
		if format.Kind == kind {
			extensions = append(extensions, format.Extensions...)
		}
	}
	return extensions
}

func IsVideoFormat(format string) bool {
	return formatKind(format) == "video"
}

func IsImageFormat(format string) bool {
	return formatKind(format) == "image"
}

func formatKind(extension string) string {
	extension = strings.ToLower(extension)
	for _, format := range mediaFormats {
		if slices.Contains(format.Extensions, extension) {
			return format.Kind
		}
	}
	return ""
}
