package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

const incomingLeaseSuffix = ".lease"

// The lease lasts through validation and publish, including pauses with no writes.
type incomingFile struct {
	*os.File
	lease *flock.Flock
}

func (s *Store) createIncoming(ctx context.Context, pattern string) (*incomingFile, error) {
	var temp *incomingFile
	err := withStorageLock(ctx, filepath.Join(s.incoming, ".sweep.lock"), func() error {
		file, err := os.CreateTemp(s.incoming, pattern)
		if err != nil {
			return err
		}
		temp = &incomingFile{File: file, lease: flock.New(file.Name() + incomingLeaseSuffix)}
		return temp.lease.Lock()
	})
	if err != nil {
		if temp != nil {
			temp.discard()
		}
		return nil, err
	}
	return temp, nil
}

func (f *incomingFile) discard() {
	_ = f.Close()
	_ = os.Remove(f.Name())
	_ = f.lease.Close()
	_ = os.Remove(f.lease.Path())
}

func (s *Store) SweepIncoming(ctx context.Context, maxAge time.Duration) error {
	return withStorageLock(ctx, filepath.Join(s.incoming, ".sweep.lock"), func() error {
		entries, err := os.ReadDir(s.incoming)
		if err != nil {
			return err
		}
		now := time.Now()
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := entry.Name()
			if !entry.Type().IsRegular() || !(strings.HasPrefix(name, "upload-") || strings.HasPrefix(name, ".incoming-")) {
				continue
			}
			info, err := entry.Info()
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if now.Sub(info.ModTime()) < maxAge {
				continue
			}
			path := filepath.Join(s.incoming, strings.TrimSuffix(name, incomingLeaseSuffix))
			if name != filepath.Base(path) {
				if _, err := os.Lstat(path); err == nil {
					continue
				} else if !os.IsNotExist(err) {
					return err
				}
			}
			lease := flock.New(path + incomingLeaseSuffix)
			locked, err := lease.TryLock()
			if err != nil {
				return err
			}
			if !locked {
				continue
			}
			if err := errors.Join(removeIfPresent(path), lease.Close(), removeIfPresent(lease.Path())); err != nil {
				return err
			}
		}
		return nil
	})
}

func removeIfPresent(path string) error {
	err := os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
