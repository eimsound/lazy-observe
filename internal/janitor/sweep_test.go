package janitor_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/blob"
	"github.com/eimsound/lazy-observe/internal/janitor"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/replay"
)

type sweepMetadata struct {
	*meta.Store
	expired int
}

func (m sweepMetadata) ListExpiredProfiles(context.Context, time.Time, int) ([]meta.ExpiredProfile, error) {
	rows := make([]meta.ExpiredProfile, m.expired)
	for i := range rows {
		rows[i] = meta.ExpiredProfile{ID: i, BlobKey: fmt.Sprintf("profiles/p/%d", i)}
	}
	return rows, nil
}

func (m sweepMetadata) ListExpiredReplaySessions(context.Context, time.Time, int) ([]meta.ExpiredReplaySession, error) {
	rows := make([]meta.ExpiredReplaySession, m.expired)
	for i := range rows {
		rows[i] = meta.ExpiredReplaySession{ID: i, SessionID: fmt.Sprint(i), ProjectSlug: "p"}
	}
	return rows, nil
}

func (sweepMetadata) ListExpiredSourceMapReleases(
	context.Context,
	time.Time,
	int,
) ([]meta.ExpiredSourceMapRelease, error) {
	return nil, nil
}

func (sweepMetadata) ProjectBySlug(context.Context, string) (meta.ProjectInfo, error) {
	return meta.ProjectInfo{ID: 1}, nil
}

func (sweepMetadata) ReferencedProfileBlobKeys(context.Context, int, []string) (map[string]bool, error) {
	return nil, nil
}

func (sweepMetadata) ReferencedReplaySessionIDs(context.Context, int, []string) (map[string]bool, error) {
	return nil, nil
}

func (sweepMetadata) ReferencedSourceMapDigests(context.Context, int, []string) (map[string]bool, error) {
	return nil, nil
}

func (sweepMetadata) ClaimSourceMapOrphans(
	_ context.Context,
	_ int,
	d []string,
	_ time.Duration,
) (string, []string, error) {
	return "claim", d, nil
}

func (sweepMetadata) ReleaseSourceMapSweepClaims(context.Context, int, string, []string) ([]string, error) {
	return nil, nil
}

func (sweepMetadata) PruneExpiredSourceMapUploadPins(context.Context) (int, error) { return 0, nil }

func (sweepMetadata) PruneExpiredSourceMapSweepClaims(context.Context) (int, error) { return 0, nil }

type sweepBlobs struct {
	blob.Store
	keys, attempts []string
	cancel         context.CancelFunc
	listErr        error
	fail           bool
}

func (s *sweepBlobs) ListPages(
	ctx context.Context,
	prefix string,
	size int,
	fn func([]blob.Object) (bool, error),
) error {
	return s.ListPagesFrom(ctx, prefix, "", size, fn)
}

func (s *sweepBlobs) ListPagesFrom(
	ctx context.Context,
	_ string,
	after string,
	size int,
	fn func([]blob.Object) (bool, error),
) error {
	var items []blob.Object
	for _, key := range s.keys {
		if key > after {
			items = append(items, blob.Object{Key: key})
		}
	}
	for page := range slices.Chunk(items, size) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if cont, err := fn(page); err != nil || !cont {
			return err
		}
	}
	return s.listErr
}

func (s *sweepBlobs) DeletePrefix(ctx context.Context, key string) error { return s.Delete(ctx, key) }

func (s *sweepBlobs) Delete(_ context.Context, key string) error {
	s.attempts = append(s.attempts, key)
	if len(s.attempts) == 2 && s.cancel != nil {
		s.cancel()
	}
	if s.fail {
		return errors.New("denied")
	}
	return nil
}

func newSweep(kind string, m sweepMetadata, b *sweepBlobs) janitor.Task {
	switch kind {
	case "profiles":
		return &janitor.Profiles{Metadata: m, Blobs: b, ListPageSize: 3}
	case "replay":
		return &replay.Cleaner{Metadata: m, Blobs: b, ListPageSize: 3}
	default:
		return &janitor.SourceMaps{Metadata: m, Blobs: b, ListPageSize: 3}
	}
}

func TestSweepResume(t *testing.T) {
	for _, kind := range []string{"profiles", "replay", "sourcemaps"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			b := &sweepBlobs{cancel: cancel}
			pattern := map[string]string{
				"profiles":   "profiles/p/cpu/%02d.pb.gz",
				"replay":     "replay/p/session-%02d/0.json.gz",
				"sourcemaps": "sourcemaps/p/revisions/%064x.map",
			}[kind]
			// Keep every key visible so restarting from the beginning can't
			// masquerade as resumption just because previous deletes succeeded.
			for i := range 6 {
				b.keys = append(b.keys, fmt.Sprintf(pattern, i))
			}
			c := newSweep(kind, sweepMetadata{}, b)
			if _, err := c.Clean(
				ctx,
				time.Time{},
			); !errors.Is(err, context.Canceled) ||
				!slices.Equal(b.attempts, b.keys[:2]) {
				t.Fatalf("interrupted: attempts=%v err=%v", b.attempts, err)
			}
			b.attempts = nil
			b.cancel = nil
			if _, err := c.Clean(t.Context(), time.Time{}); err != nil || !slices.Equal(b.attempts, b.keys[2:]) {
				t.Fatalf("resume: attempts=%d want 4 err=%v", len(b.attempts), err)
			}
			b.attempts = nil
			if _, err := c.Clean(t.Context(), time.Time{}); err != nil || !slices.Equal(b.attempts, b.keys) {
				t.Fatalf("wrap: attempts=%v err=%v", b.attempts, err)
			}
		})
	}
}

func TestSweepErrors(t *testing.T) {
	for _, kind := range []string{"profiles", "replay"} {
		for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
			t.Run(kind+"/"+cause.Error(), func(t *testing.T) {
				b := &sweepBlobs{fail: true, listErr: cause}
				for i := range 25 {
					b.keys = append(b.keys, fmt.Sprintf("%s/p/orphan/%02d.json.gz", kind, i))
				}
				c := newSweep(kind, sweepMetadata{expired: 25}, b)
				n, err := c.Clean(t.Context(), time.Time{})
				if n != 0 || len(b.attempts) != 50 || !errors.Is(err, cause) ||
					strings.Count(err.Error(), "denied") != 8 ||
					!strings.Contains(err.Error(), "42 more") {
					t.Fatalf("deleted=%d attempts=%d err=%v", n, len(b.attempts), err)
				}
			})
		}
	}
}
