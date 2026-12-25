package sweep

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/eimsound/lazy-observe/internal/blob"
)

func TestSweepConcurrentWalkAndPageFailure(t *testing.T) {
	store, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for _, key := range []string{"p/a", "p/b", "p/c"} {
		if err := store.Put(ctx, key, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	var cursor Cursor
	entered, resume := make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	pageErr := errors.New("page failure")
	go func() {
		result <- cursor.Walk(ctx, store, "p", 1, func(page []blob.Object, _ func(string)) error {
			if page[0].Key == "p/a" {
				return nil
			}
			close(entered)
			<-resume
			return pageErr
		})
	}()
	select {
	case <-entered:
	case err := <-result:
		t.Fatalf("second page never visited: %v", err)
	}
	var keys []string
	visit := func(page []blob.Object, _ func(string)) error {
		keys = append(keys, page[0].Key)
		return nil
	}
	err = cursor.Walk(ctx, store, "p", 1, visit)
	close(resume)
	if first := <-result; !errors.Is(first, pageErr) || err != nil || len(keys) != 0 {
		t.Fatalf("overlapping walk: first=%v second=%v keys=%v", first, err, keys)
	}
	if err := cursor.Walk(ctx, store, "p", 1, visit); err != nil || !slices.Equal(keys, []string{"p/b", "p/c"}) {
		t.Fatalf("failed page not resumed: keys=%v err=%v", keys, err)
	}
}

func TestSweepResumeAfterListingError(t *testing.T) {
	store, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for _, key := range []string{"p/a", "p/b", "p/c"} {
		if err := store.Put(ctx, key, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	var cursor Cursor
	fault := &interruptedList{Local: store}
	keep := func([]blob.Object, func(string)) error { return nil }
	if err := cursor.Walk(ctx, fault, "p", 2, keep); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v", err)
	}
	// A new earlier key waits for the next pass, even if the checkpoint disappeared.
	if err := store.Delete(ctx, "p/b"); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "p/0", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	for _, want := range [][]string{{"p/c"}, {"p/0", "p/a"}} {
		var deleted []string
		err := cursor.Walk(ctx, store, "p", 2, func(page []blob.Object, _ func(string)) error {
			for _, item := range page {
				if err := store.Delete(ctx, item.Key); err != nil {
					return err
				}
				deleted = append(deleted, item.Key)
			}
			return nil
		})
		if err != nil || !slices.Equal(deleted, want) {
			t.Fatalf("deleted=%v want=%v err=%v", deleted, want, err)
		}
	}
}

type interruptedList struct{ *blob.Local }

func (s *interruptedList) ListPagesFrom(
	ctx context.Context,
	prefix, startAfter string,
	size int,
	fn func([]blob.Object) (bool, error),
) error {
	return s.Local.ListPagesFrom(ctx, prefix, startAfter, size, func(page []blob.Object) (bool, error) {
		if cont, err := fn(page); err != nil || !cont {
			return cont, err
		}
		return false, context.DeadlineExceeded
	})
}
