package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/zeebo/xxh3"
)

const DefaultIncomingMaxAge = time.Hour

var ErrExists = errors.New("media already exists")

type Store struct {
	originals string
	previews  string
	incoming  string
}

func New(root string) (*Store, error) {
	s := &Store{
		originals: filepath.Join(root, "originals"),
		previews:  filepath.Join(root, "previews"),
		incoming:  filepath.Join(root, ".incoming"),
	}
	for _, dir := range []string{s.originals, s.previews, s.incoming} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	if err := withStorageLock(context.Background(), filepath.Join(root, ".layout.lock"), func() error {
		if err := migrateFlatDir(s.originals); err != nil {
			return err
		}
		return migrateFlatDir(s.previews)
	}); err != nil {
		return nil, err
	}
	if err := s.SweepIncoming(context.Background(), DefaultIncomingMaxAge); err != nil {
		return nil, err
	}
	return s, nil
}

func shardSubpath(id string) string {
	if ValidMediaID(id) {
		return filepath.Join(id[:2], id)
	}
	return id
}

func ValidMediaID(id string) bool {
	return len(id) == 32 && isLowerHex(id)
}

func isLowerHex(id string) bool {
	for i := range len(id) {
		ch := id[i]
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			return false
		}
	}
	return true
}

func (s *Store) OriginalPath(id string) string { return filepath.Join(s.originals, shardSubpath(id)) }
func (s *Store) PreviewPath(id string) string  { return filepath.Join(s.previews, shardSubpath(id)) }
func (s *Store) OriginalsDir() string          { return s.originals }
func (s *Store) PreviewsDir() string           { return s.previews }

func (s *Store) PutOriginal(ctx context.Context, id string, src io.Reader) error {
	if _, err := os.Stat(s.OriginalPath(id)); err == nil {
		return ErrExists
	} else if !os.IsNotExist(err) {
		return err
	}
	return s.writeAtomic(ctx, s.OriginalPath(id), src, true)
}

// StagedOriginal keeps incoming bytes private until the database publication
// lock is held. Close must be called even after Install.
type StagedOriginal struct {
	ID    string
	Size  int64
	temp  *incomingFile
	store *Store
}

func (s *Store) StageOriginal(ctx context.Context, src io.Reader) (_ *StagedOriginal, retErr error) {
	tmp, err := s.createIncoming(ctx, "upload-*", true)
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			tmp.discard()
		}
	}()
	h := xxh3.New()
	size, err := io.Copy(io.MultiWriter(tmp, h), &contextReader{ctx: ctx, reader: src})
	if err != nil {
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	sum := h.Sum128().Bytes()
	return &StagedOriginal{ID: hex.EncodeToString(sum[:]), Size: size, temp: tmp, store: s}, nil
}
func (o *StagedOriginal) Close() { o.temp.discard() }
func (o *StagedOriginal) Install() (bool, error) {
	target := o.store.OriginalPath(o.ID)
	if _, err := os.Stat(target); err == nil {
		return true, nil
	} else if !os.IsNotExist(err) {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return false, err
	}
	if err := os.Rename(o.temp.Name(), target); err != nil {
		if _, statErr := os.Stat(target); statErr == nil {
			return true, nil
		}
		return false, err
	}
	return false, nil
}
func (s *Store) PutHashedOriginal(ctx context.Context, src io.Reader) (string, bool, error) {
	staged, err := s.StageOriginal(ctx, src)
	if err != nil {
		return "", false, err
	}
	defer staged.Close()
	existed, err := staged.Install()
	return staged.ID, existed, err
}

func (s *Store) PutPreview(ctx context.Context, id string, src io.Reader) error {
	return s.writeAtomic(ctx, s.PreviewPath(id), src, false)
}

func (s *Store) writeAtomic(ctx context.Context, target string, src io.Reader, syncFile bool) error {
	tmp, err := s.createIncoming(ctx, ".incoming-*", false)
	if err != nil {
		return err
	}
	defer tmp.discard()

	if _, err := io.Copy(tmp, &contextReader{ctx: ctx, reader: src}); err != nil {
		return err
	}
	if syncFile {
		if err := tmp.Sync(); err != nil {
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), target)
}

func (s *Store) Remove(id string) error {
	for _, path := range []string{s.OriginalPath(id), s.PreviewPath(id)} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (s *Store) WalkOriginals(ctx context.Context, fn func(id string) error) error {
	entries, err := os.ReadDir(s.originals)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			prefix := entry.Name()
			if len(prefix) != 2 || !isLowerHex(prefix) {
				continue
			}
			subEntries, err := os.ReadDir(filepath.Join(s.originals, entry.Name()))
			if err != nil {
				return err
			}
			for _, sub := range subEntries {
				if err := ctx.Err(); err != nil {
					return err
				}
				if sub.Type().IsRegular() && ValidMediaID(sub.Name()) && strings.HasPrefix(sub.Name(), prefix) {
					if err := fn(sub.Name()); err != nil {
						return err
					}
				}
			}
			continue
		}
		if entry.Type().IsRegular() && !strings.HasPrefix(entry.Name(), ".incoming-") {
			if err := fn(entry.Name()); err != nil {
				return err
			}
		}
	}
	return nil
}

func migrateFlatDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !ValidMediaID(entry.Name()) {
			continue
		}
		oldPath := filepath.Join(dir, entry.Name())
		target := filepath.Join(dir, shardSubpath(entry.Name()))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if info, err := os.Lstat(target); err == nil {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("storage migration conflict: %s is not a regular file", target)
			}
			equal, err := sameContents(oldPath, target)
			if err != nil {
				return err
			}
			if !equal {
				return fmt.Errorf("storage migration conflict: %s and %s differ", oldPath, target)
			}
			if err := os.Remove(oldPath); err != nil && !os.IsNotExist(err) {
				return err
			}
			continue
		} else if !os.IsNotExist(err) {
			return err
		}
		if err := os.Rename(oldPath, target); err != nil {
			return err
		}
	}
	return nil
}

func sameContents(first, second string) (bool, error) {
	hash := func(path string) ([]byte, error) {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		h := sha256.New()
		_, err = io.Copy(h, f)
		return h.Sum(nil), err
	}
	a, err := hash(first)
	if err != nil {
		return false, err
	}
	b, err := hash(second)
	return bytes.Equal(a, b), err
}

func withStorageLock(ctx context.Context, path string, fn func() error) error {
	lock := flock.New(path)
	locked, err := lock.TryLockContext(ctx, 10*time.Millisecond)
	if err != nil {
		return err
	}
	if !locked {
		return ctx.Err()
	}
	return errors.Join(fn(), lock.Close())
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}
