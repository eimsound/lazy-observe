package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type Local struct{ root string }

func NewLocal(root string) (*Local, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("create blob root: %w", err)
	}
	return &Local{root: filepath.Clean(root)}, nil
}

func (s *Local) path(key string, prefix bool) (string, error) {
	if err := validateKey(key, prefix); err != nil {
		return "", err
	}
	return filepath.Join(s.root, filepath.FromSlash(strings.TrimSuffix(key, "/"))), nil
}

func (s *Local) Put(ctx context.Context, key string, r io.Reader) error {
	path, err := s.path(key, false)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create blob directory: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".blob-*")
	if err != nil {
		return fmt.Errorf("create temporary blob: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = io.Copy(f, &contextReader{ctx: ctx, r: r}); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write blob: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("commit blob: %w", err)
	}
	return nil
}

func (s *Local) Get(_ context.Context, key string) (io.ReadCloser, error) {
	path, err := s.path(key, false)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("open blob: %w", err)
	}
	return f, nil
}

func (s *Local) ListPages(
	ctx context.Context,
	prefix string,
	pageSize int,
	fn func([]Object) (bool, error),
) error {
	normalized, err := normalizePrefix(prefix)
	if err != nil {
		return err
	}
	base, err := s.path(normalized, true)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Stat(base)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list blobs: %w", err)
	}
	if !info.IsDir() || fn == nil {
		return nil
	}
	if pageSize <= 0 {
		pageSize = DefaultListPageSize
	}
	page := make([]Object, 0, pageSize)
	cont, err := s.walkDirPaged(ctx, base, pageSize, &page, fn)
	if err != nil {
		return err
	}
	if cont && len(page) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := fn(page); err != nil {
			return err
		}
	}
	return nil
}

func (s *Local) walkDirPaged(
	ctx context.Context,
	dir string,
	pageSize int,
	page *[]Object,
	fn func([]Object) (bool, error),
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	f, err := os.Open(dir)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("list blobs: %w", err)
	}
	defer f.Close()

	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		entries, readErr := f.ReadDir(pageSize)
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			name := entry.Name()
			fullPath := filepath.Join(dir, name)
			if entry.IsDir() {
				cont, err := s.walkDirPaged(ctx, fullPath, pageSize, page, fn)
				if err != nil || !cont {
					return cont, err
				}
				continue
			}
			if strings.HasPrefix(name, ".blob-") {
				continue
			}
			info, infoErr := entry.Info()
			if infoErr != nil {
				if errors.Is(infoErr, os.ErrNotExist) {
					continue
				}
				return false, fmt.Errorf("list blobs: %w", infoErr)
			}
			rel, relErr := filepath.Rel(s.root, fullPath)
			if relErr != nil {
				return false, fmt.Errorf("list blobs: %w", relErr)
			}
			*page = append(*page, Object{
				Key:     filepath.ToSlash(rel),
				Size:    info.Size(),
				ModTime: info.ModTime().UTC(),
			})
			if len(*page) >= pageSize {
				batch := *page
				*page = make([]Object, 0, pageSize)
				cont, err := fn(batch)
				if err != nil || !cont {
					return false, err
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			return true, nil
		}
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) {
				return true, nil
			}
			return false, fmt.Errorf("list blobs: %w", readErr)
		}
	}
}

func (s *Local) Delete(_ context.Context, key string) error {
	path, err := s.path(key, false)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("delete blob: %w", err)
	}
	return nil
}

func (s *Local) DeletePrefix(_ context.Context, prefix string) error {
	normalized, err := normalizePrefix(prefix)
	if err != nil {
		return err
	}
	path, err := s.path(normalized, true)
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete blob prefix: %w", err)
	}
	if !info.IsDir() {
		return nil
	}
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("delete blob prefix: %w", err)
	}
	return nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
