// Package blob provides reusable object storage for large payloads that do not belong in SQLite.
package blob

import (
	"context"
	"errors"
	"io"
	"time"
)

var (
	ErrInvalidKey = errors.New("invalid blob key")
	ErrNotFound   = errors.New("blob not found")
)

const DefaultListPageSize = 1000

type Object struct {
	Key     string    `json:"key"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time,omitempty"`
}

type Store interface {
	Put(context.Context, string, io.Reader) error
	Get(context.Context, string) (io.ReadCloser, error)
	// ListPages iterates objects under prefix in bounded pages of at most
	// pageSize items (defaulting to DefaultListPageSize when <= 0). Returning
	// (false, nil) from fn stops iteration early without an error.
	ListPages(ctx context.Context, prefix string, pageSize int, fn func([]Object) (bool, error)) error
	Delete(context.Context, string) error
	DeletePrefix(context.Context, string) error
}

// ResumableLister lists in ascending key order, strictly after startAfter
// (empty for a new pass). The checkpoint key need not still exist.
type ResumableLister interface {
	ListPagesFrom(ctx context.Context, prefix, startAfter string, pageSize int, fn func([]Object) (bool, error)) error
}
