package blobstore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// LocalStore stores objects on the local filesystem rooted at DATA_DIR,
// mapping every blob key 1:1 to filepath.Join(root, filepath.FromSlash(key)).
type LocalStore struct {
	root string
}

// NewLocal constructs a LocalStore rooted at dir and ensures dir exists.
func NewLocal(dir string) (*LocalStore, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("blobstore: local root directory is empty")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("blobstore: abs %q: %w", dir, err)
	}
	if err := os.MkdirAll(abs, 0o750); err != nil {
		return nil, fmt.Errorf("blobstore: mkdir %q: %w", abs, err)
	}
	return &LocalStore{root: abs}, nil
}

func (s *LocalStore) Backend() Backend { return BackendLocal }

func (s *LocalStore) resolve(key string) (string, string, error) {
	clean, err := CleanKey(key)
	if err != nil {
		return "", "", err
	}
	p := filepath.Join(s.root, filepath.FromSlash(clean))
	return clean, p, nil
}

func (s *LocalStore) LocalPath(key string) (string, bool) {
	_, p, err := s.resolve(key)
	if err != nil {
		return "", false
	}
	return p, true
}

func (s *LocalStore) Put(ctx context.Context, key string, r io.Reader, _ int64, opts PutOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, dest, err := s.resolve(key)
	if err != nil {
		return err
	}
	if opts.NoClobber {
		if fi, statErr := os.Stat(dest); statErr == nil {
			if fi.IsDir() {
				return fmt.Errorf("blobstore: destination %q is a directory", key)
			}
			return fmt.Errorf("local put %q: %w", key, ErrAlreadyExists)
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
		return err
	}
	created, err := writeAtomicFile(ctx, dest, r, opts.NoClobber)
	if err != nil {
		return err
	}
	if opts.NoClobber && !created {
		return fmt.Errorf("local put %q: %w", key, ErrAlreadyExists)
	}
	return nil
}

func (s *LocalStore) PutFromFile(ctx context.Context, key, localPath string, opts PutOptions) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	_, dest, err := s.resolve(key)
	if err != nil {
		return false, err
	}
	if opts.NoClobber {
		if fi, statErr := os.Stat(dest); statErr == nil {
			if fi.IsDir() {
				return false, fmt.Errorf("blobstore: destination %q is a directory", key)
			}
			return false, nil
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return false, statErr
		}
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
		return false, err
	}
	if opts.MoveSource && !opts.NoClobber {
		if err := os.Rename(localPath, dest); err == nil {
			return true, nil
		}
	}
	if opts.HardlinkSource {
		if fi, lerr := os.Lstat(localPath); lerr == nil && fi.Mode()&os.ModeSymlink == 0 {
			err := os.Link(localPath, dest)
			if err == nil {
				return true, nil
			}
			if errors.Is(err, os.ErrExist) && opts.NoClobber {
				return false, nil
			}
		}
	}
	f, err := os.Open(localPath)
	if err != nil {
		return false, err
	}
	defer f.Close()
	return writeAtomicFile(ctx, dest, f, opts.NoClobber)
}

func (s *LocalStore) Open(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, ObjectInfo{}, err
	}
	_, p, err := s.resolve(key)
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	f, err := os.Open(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ObjectInfo{}, fmt.Errorf("local open %q: %w", key, ErrNotExist)
		}
		return nil, ObjectInfo{}, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, ObjectInfo{}, err
	}
	if st.IsDir() {
		_ = f.Close()
		return nil, ObjectInfo{}, fmt.Errorf("local open %q (directory): %w", key, ErrNotExist)
	}
	return f, ObjectInfo{
		Size:    st.Size(),
		ModTime: st.ModTime(),
	}, nil
}

func (s *LocalStore) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, err
	}
	_, p, err := s.resolve(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	st, err := os.Stat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ObjectInfo{}, fmt.Errorf("local stat %q: %w", key, ErrNotExist)
		}
		return ObjectInfo{}, err
	}
	if st.IsDir() {
		return ObjectInfo{}, fmt.Errorf("local stat %q (directory): %w", key, ErrNotExist)
	}
	return ObjectInfo{
		Size:    st.Size(),
		ModTime: st.ModTime(),
	}, nil
}

func (s *LocalStore) Delete(_ context.Context, key string) error {
	clean, p, err := s.resolve(key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Book files live in per-hash leaf directories library/<h[:2]>/<h>/<fileName>;
	// best-effort prune the empty <h> directory without touching shard or root dirs.
	if strings.HasPrefix(clean, "library/") && strings.Count(clean, "/") >= 3 {
		_ = os.Remove(filepath.Dir(p))
	}
	return nil
}

func (s *LocalStore) DeletePrefix(_ context.Context, prefix string) error {
	clean, err := CleanPrefix(prefix)
	if err != nil {
		return err
	}
	target := filepath.Join(s.root, filepath.FromSlash(clean))
	if err := os.RemoveAll(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *LocalStore) PresignGet(_ context.Context, _ string, _ PresignGetOptions) (string, bool, error) {
	return "", false, nil
}

func writeAtomicFile(ctx context.Context, dest string, r io.Reader, noClobber bool) (bool, error) {
	part, err := createExclusivePart(dest)
	if err != nil {
		return false, err
	}
	partPath := part.Name()
	keep := false
	defer func() {
		if !keep {
			_ = part.Close()
			_ = os.Remove(partPath)
		}
	}()
	if _, err := io.Copy(part, ctxReader{ctx: ctx, r: r}); err != nil {
		return false, err
	}
	if err := part.Sync(); err != nil {
		return false, err
	}
	if err := part.Close(); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if noClobber {
		if _, err := os.Stat(dest); err == nil {
			return false, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	if err := os.Rename(partPath, dest); err != nil {
		return false, err
	}
	keep = true
	return true, nil
}

func createExclusivePart(dest string) (*os.File, error) {
	var b [8]byte
	for range 8 {
		if _, err := rand.Read(b[:]); err != nil {
			return nil, err
		}
		p := dest + ".part-" + hex.EncodeToString(b[:])
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		return f, err
	}
	return nil, fmt.Errorf("blobstore: failed to allocate unique staging file for %s", filepath.Base(dest))
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
