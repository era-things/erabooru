package embed

import (
	"errors"
	"slices"
	"testing"
)

func TestResolveDynamicVisionSize(t *testing.T) {
	var attempts []int
	size, err := resolveDynamicVisionSize(func(size int) error {
		attempts = append(attempts, size)
		if size == 224 {
			return errors.New("Input shape:{1,768,14,14}, requested shape:{-1,768,576}")
		}
		return nil
	})
	if err != nil || size != 384 || !slices.Equal(attempts, []int{224, 384}) {
		t.Fatalf("size %d, attempts %v, error %v", size, attempts, err)
	}
}

func TestResolveDynamicVisionSizeRejectsCycle(t *testing.T) {
	cause := errors.New("Input shape:{1,768,24,24}, requested shape:{-1,768,196}")
	_, err := resolveDynamicVisionSize(func(size int) error {
		if size == 224 {
			return errors.New("Input shape:{1,768,14,14}, requested shape:{-1,768,576}")
		}
		return cause
	})
	if !errors.Is(err, cause) {
		t.Fatalf("expected the startup error, got %v", err)
	}
}
