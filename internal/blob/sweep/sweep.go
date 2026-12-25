// Package sweep provides shared bookkeeping for orphan blob sweeps.
package sweep

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/eimsound/lazy-observe/internal/blob"
)

// Cursor belongs to one cleaner and prefix. Its zero value starts at the beginning.
type Cursor struct {
	mu    sync.Mutex
	after string
}

// Walk checkpoints complete pages and lets visit record finer progress in
// listing order. A failed list retains the checkpoint, even if it was deleted.
// Stores without ordered listing retain their original full-scan behavior.
func (c *Cursor) Walk(
	ctx context.Context,
	store blob.Store,
	prefix string,
	pageSize int,
	visit func(page []blob.Object, done func(string)) error,
) error {
	// An overlapping sweep cannot advance or reset another pass's cursor.
	if !c.mu.TryLock() {
		return ctx.Err()
	}
	defer c.mu.Unlock()
	lister, resumable := store.(blob.ResumableLister)
	done := func(key string) {
		if resumable {
			c.after = key
		}
	}
	pageFn := func(page []blob.Object) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := visit(page, done); err != nil {
			return false, err
		}
		if len(page) > 0 {
			done(page[len(page)-1].Key)
		}
		return true, nil
	}
	var err error
	if resumable {
		err = lister.ListPagesFrom(ctx, prefix, c.after, pageSize, pageFn)
	} else {
		err = store.ListPages(ctx, prefix, pageSize, pageFn)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		c.after = ""
	}
	return err
}

// Errors keeps a single budget across expiration and orphan cleanup. Retain
// cancellation and deadline signals even after the sample is full.
type Errors struct {
	Operation          string
	sample             []error
	omitted            int
	canceled, timedOut bool
}

func (b *Errors) Add(err error) {
	if err == nil {
		return
	}
	const limit = 8
	if len(b.sample) < limit {
		b.sample = append(b.sample, err)
		return
	}
	if !b.canceled && errors.Is(err, context.Canceled) {
		b.canceled = true
	} else if !b.timedOut && errors.Is(err, context.DeadlineExceeded) {
		b.timedOut = true
	} else {
		b.omitted++
	}
}

func (b *Errors) Err() error {
	all := b.sample
	if b.canceled {
		all = append(all, context.Canceled)
	}
	if b.timedOut {
		all = append(all, context.DeadlineExceeded)
	}
	if b.omitted > 0 {
		all = append(all, fmt.Errorf("... (%d more %s errors omitted)", b.omitted, b.Operation))
	}
	return errors.Join(all...)
}
