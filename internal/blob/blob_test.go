package blob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

func listAllForTest(t *testing.T, ctx context.Context, store Store, prefix string, pageSize int) ([]Object, int, int) {
	t.Helper()
	var objects []Object
	pages := 0
	maxPage := 0
	err := store.ListPages(ctx, prefix, pageSize, func(page []Object) (bool, error) {
		pages++
		if len(page) > maxPage {
			maxPage = len(page)
		}
		objects = append(objects, page...)
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].Key < objects[j].Key })
	return objects, pages, maxPage
}

func TestStoreContract(t *testing.T) {
	factories := map[string]func(*testing.T) Store{
		"local": func(t *testing.T) Store {
			s, err := NewLocal(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			return s
		},
		"s3-fake": func(*testing.T) Store { return NewS3WithClient(&memoryS3{objects: map[string][]byte{}}, "test") },
	}
	for name, factory := range factories {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := factory(t)
			if err := store.Put(ctx, "replay/project/session/1.json.gz", strings.NewReader("one")); err != nil {
				t.Fatal(err)
			}
			if err := store.Put(ctx, "replay/project/session/2.json.gz", strings.NewReader("two")); err != nil {
				t.Fatal(err)
			}
			if err := store.Put(ctx, "replay/project/session/1.json.gz", strings.NewReader("replaced")); err != nil {
				t.Fatal(err)
			}
			r, err := store.Get(ctx, "replay/project/session/1.json.gz")
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(r)
			r.Close()
			if string(got) != "replaced" {
				t.Fatalf("Get = %q", got)
			}
			objects, _, _ := listAllForTest(t, ctx, store, "replay/project/session/", DefaultListPageSize)
			if len(objects) != 2 {
				t.Fatalf("ListPages length = %d", len(objects))
			}
			if err := store.Delete(ctx, "replay/project/session/1.json.gz"); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Get(ctx, "replay/project/session/1.json.gz"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Get deleted error = %v", err)
			}
			if err := store.DeletePrefix(ctx, "replay/project/session/"); err != nil {
				t.Fatal(err)
			}
			objects, _, _ = listAllForTest(t, ctx, store, "replay/project/session/", DefaultListPageSize)
			if len(objects) != 0 {
				t.Fatalf("ListPages after DeletePrefix = %v", objects)
			}
		})
	}
}

func TestStoreListPagesMultiPageEarlyStopDeleteAndCancel(t *testing.T) {
	factories := map[string]func(*testing.T) Store{
		"local": func(t *testing.T) Store {
			s, err := NewLocal(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			return s
		},
		"s3-fake": func(*testing.T) Store {
			return NewS3WithClient(&memoryS3{objects: map[string][]byte{}, pageSize: 7}, "test")
		},
	}
	for name, factory := range factories {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := factory(t)
			const total = 25
			const pageSize = 7
			wantKeys := make([]string, 0, total)
			for i := range total {
				// Spread across nested subdirectories to exercise recursive local walk.
				key := fmt.Sprintf("profiles/p%d/svc/cpu/%03d.pb.gz", i%3, i)
				wantKeys = append(wantKeys, key)
				if err := store.Put(ctx, key, strings.NewReader("payload")); err != nil {
					t.Fatal(err)
				}
			}
			sort.Strings(wantKeys)

			// 1. Full multi-page listing bounds each page to <= pageSize.
			objects, pages, maxPage := listAllForTest(t, ctx, store, "profiles/", pageSize)
			if pages < 4 {
				t.Fatalf("pages=%d want >= 4", pages)
			}
			if maxPage > pageSize {
				t.Fatalf("maxPage=%d exceeded pageSize=%d", maxPage, pageSize)
			}
			gotKeys := make([]string, 0, len(objects))
			for _, obj := range objects {
				gotKeys = append(gotKeys, obj.Key)
			}
			if !slices.Equal(gotKeys, wantKeys) {
				t.Fatalf("listed keys mismatch: got %d want %d", len(gotKeys), len(wantKeys))
			}

			// 2. Early stop after page 1 returns nil without reading remaining pages.
			earlyPages := 0
			if err := store.ListPages(ctx, "profiles/", pageSize, func(page []Object) (bool, error) {
				earlyPages++
				if len(page) > pageSize {
					t.Fatalf("early page len=%d > %d", len(page), pageSize)
				}
				return false, nil
			}); err != nil {
				t.Fatalf("early stop err=%v", err)
			}
			if earlyPages != 1 {
				t.Fatalf("earlyPages=%d want 1", earlyPages)
			}

			// 3. Context cancellation between pages stops iteration cleanly.
			cancelCtx, cancel := context.WithCancel(ctx)
			cancelPages := 0
			err := store.ListPages(cancelCtx, "profiles/", pageSize, func(_ []Object) (bool, error) {
				cancelPages++
				cancel()
				return true, nil
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel err=%v want context.Canceled", err)
			}
			if cancelPages != 1 {
				t.Fatalf("cancelPages=%d want 1", cancelPages)
			}

			// 4. Deleting objects during paged iteration removes every object across all pages.
			deleted := 0
			deletePages := 0
			if err := store.ListPages(ctx, "profiles/", pageSize, func(page []Object) (bool, error) {
				deletePages++
				for _, obj := range page {
					if err := store.Delete(ctx, obj.Key); err != nil {
						return false, err
					}
					deleted++
				}
				return true, nil
			}); err != nil {
				t.Fatalf("delete during ListPages err=%v", err)
			}
			if deletePages < 4 || deleted != total {
				t.Fatalf("deleted=%d deletePages=%d want %d across >=4 pages", deleted, deletePages, total)
			}
			remaining, _, _ := listAllForTest(t, ctx, store, "profiles/", pageSize)
			if len(remaining) != 0 {
				t.Fatalf("remaining objects after paged delete = %+v", remaining)
			}
		})
	}
}

func TestPrefixOperationsMatchDirectoryBoundariesAcrossBackends(t *testing.T) {
	factories := map[string]func(*testing.T) Store{
		"local": func(t *testing.T) Store {
			s, err := NewLocal(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			return s
		},
		"s3-fake": func(*testing.T) Store { return NewS3WithClient(&memoryS3{objects: map[string][]byte{}}, "test") },
	}
	for name, factory := range factories {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := factory(t)
			if err := store.Put(ctx, "replay/a/1.json.gz", strings.NewReader("a")); err != nil {
				t.Fatal(err)
			}
			if err := store.Put(ctx, "replay/ab/1.json.gz", strings.NewReader("ab")); err != nil {
				t.Fatal(err)
			}
			// Prefix without trailing slash must not match sibling prefix "replay/ab/".
			objects, _, _ := listAllForTest(t, ctx, store, "replay/a", DefaultListPageSize)
			if len(objects) != 1 || objects[0].Key != "replay/a/1.json.gz" {
				t.Fatalf("ListPages(replay/a) = %+v", objects)
			}
			if err := store.DeletePrefix(ctx, "replay/a"); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Get(ctx, "replay/a/1.json.gz"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("replay/a/1.json.gz should be deleted, err=%v", err)
			}
			if r, err := store.Get(ctx, "replay/ab/1.json.gz"); err != nil {
				t.Fatalf("sibling prefix replay/ab/1.json.gz was deleted: %v", err)
			} else {
				_ = r.Close()
			}
		})
	}
}

func TestLocalListSkipsTempFiles(t *testing.T) {
	root := t.TempDir()
	store, err := NewLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := store.Put(ctx, "replay/p/s/0.json.gz", strings.NewReader("ok")); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "replay/p/.blob-sess/0.json.gz", strings.NewReader("dot-blob-dir")); err != nil {
		t.Fatal(err)
	}
	tmpPath := filepath.Join(root, "replay", "p", "s", ".blob-12345")
	if err := os.WriteFile(tmpPath, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	dirTmpPath := filepath.Join(root, "replay", "p", ".blob-sess", ".blob-99999")
	if err := os.WriteFile(dirTmpPath, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	objects, _, _ := listAllForTest(t, ctx, store, "replay/p/", DefaultListPageSize)
	got := make([]string, 0, len(objects))
	for _, obj := range objects {
		got = append(got, obj.Key)
	}
	want := []string{"replay/p/.blob-sess/0.json.gz", "replay/p/s/0.json.gz"}
	if !slices.Equal(got, want) {
		t.Fatalf("Local.ListPages keys = %v want %v", got, want)
	}
}

func TestStoresRejectPathTraversal(t *testing.T) {
	stores := map[string]Store{}
	local, err := NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stores["local"] = local
	stores["s3-fake"] = NewS3WithClient(&memoryS3{objects: map[string][]byte{}}, "test")
	for name, store := range stores {
		for _, key := range []string{"../escape", "replay/../escape", "/absolute", "replay/a b/x", "replay//x"} {
			t.Run(name+"/"+key, func(t *testing.T) {
				if err := store.Put(context.Background(), key, strings.NewReader("x")); !errors.Is(err, ErrInvalidKey) {
					t.Fatalf("error = %v", err)
				}
			})
		}
	}
}

type memoryS3 struct {
	mu            sync.Mutex
	objects       map[string][]byte
	pageSize      int
	deleteBatches []int
	ops           []string
	deleteError   *types.Error
	brokenToken   *string
	forceTrunc    bool
	listCalls     int
}

func (m *memoryS3) PutObject(
	_ context.Context,
	in *s3.PutObjectInput,
	_ ...func(*s3.Options),
) (*s3.PutObjectOutput, error) {
	b, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[aws.ToString(in.Key)] = bytes.Clone(b)
	return &s3.PutObjectOutput{}, nil
}

func (m *memoryS3) GetObject(
	_ context.Context,
	in *s3.GetObjectInput,
	_ ...func(*s3.Options),
) (*s3.GetObjectOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[aws.ToString(in.Key)]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "NoSuchKey", Message: "The specified key does not exist."}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(bytes.Clone(b)))}, nil
}

func (m *memoryS3) ListObjectsV2(
	_ context.Context,
	in *s3.ListObjectsV2Input,
	_ ...func(*s3.Options),
) (*s3.ListObjectsV2Output, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listCalls++
	m.ops = append(m.ops, "list")
	if m.listCalls > 20 {
		return nil, errors.New("runaway ListObjectsV2 loop detected")
	}
	keys := make([]string, 0)
	for key := range m.objects {
		if strings.HasPrefix(key, aws.ToString(in.Prefix)) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	if m.forceTrunc {
		out := &s3.ListObjectsV2Output{
			IsTruncated:           aws.Bool(true),
			NextContinuationToken: m.brokenToken,
		}
		for _, key := range keys {
			out.Contents = append(
				out.Contents,
				types.Object{Key: aws.String(key), Size: aws.Int64(int64(len(m.objects[key])))},
			)
		}
		return out, nil
	}
	// Use key-based cursor semantics like real S3 so deleting keys from an
	// earlier page does not shift or skip subsequent keys.
	start := 0
	if in.ContinuationToken != nil {
		after := aws.ToString(in.ContinuationToken)
		start = sort.SearchStrings(keys, after)
		if start < len(keys) && keys[start] == after {
			start++
		}
	}
	limit := m.pageSize
	if in.MaxKeys != nil && *in.MaxKeys > 0 {
		req := int(*in.MaxKeys)
		if limit <= 0 || req < limit {
			limit = req
		}
	}
	end := len(keys)
	var nextToken *string
	truncated := false
	if limit > 0 && start+limit < len(keys) {
		end = start + limit
		truncated = true
		nextToken = aws.String(keys[end-1])
	}
	out := &s3.ListObjectsV2Output{
		IsTruncated:           aws.Bool(truncated),
		NextContinuationToken: nextToken,
	}
	for _, key := range keys[start:end] {
		size := int64(len(m.objects[key]))
		out.Contents = append(out.Contents, types.Object{Key: aws.String(key), Size: aws.Int64(size)})
	}
	return out, nil
}

func (m *memoryS3) DeleteObject(
	_ context.Context,
	in *s3.DeleteObjectInput,
	_ ...func(*s3.Options),
) (*s3.DeleteObjectOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ops = append(m.ops, "delete")
	delete(m.objects, aws.ToString(in.Key))
	return &s3.DeleteObjectOutput{}, nil
}

func (m *memoryS3) DeleteObjects(
	_ context.Context,
	in *s3.DeleteObjectsInput,
	_ ...func(*s3.Options),
) (*s3.DeleteObjectsOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ops = append(m.ops, "delete_batch")
	m.deleteBatches = append(m.deleteBatches, len(in.Delete.Objects))
	if m.deleteError != nil {
		return &s3.DeleteObjectsOutput{Errors: []types.Error{*m.deleteError}}, nil
	}
	for _, obj := range in.Delete.Objects {
		delete(m.objects, aws.ToString(obj.Key))
	}
	return &s3.DeleteObjectsOutput{}, nil
}

func TestS3PaginationBatchDeleteValidationAndBrokenContinuationGuard(t *testing.T) {
	ctx := context.Background()

	// 1. NewS3 config validation.
	if _, err := NewS3(S3Config{}); err == nil {
		t.Fatal("expected empty bucket to fail")
	}
	if _, err := NewS3(S3Config{Bucket: "b", AccessKey: "ak"}); err == nil {
		t.Fatal("expected asymmetric credentials to fail")
	}
	if store, err := NewS3(
		S3Config{Bucket: "b", Endpoint: "http://127.0.0.1:9000", AccessKey: "ak", SecretKey: "sk"},
	); err != nil ||
		store == nil {
		t.Fatalf("NewS3 valid config err=%v", err)
	}

	// 2. Multi-page ListPages + paged DeletePrefix (interleaved list/delete_batch) + partial error reporting.
	objs := make(map[string][]byte, 1205)
	for i := range 1205 {
		objs[fmt.Sprintf("replay/proj/%04d.json.gz", i)] = []byte("x")
	}
	fake := &memoryS3{objects: objs, pageSize: 500}
	s := NewS3WithClient(fake, "b")
	listed, pages, maxPage := listAllForTest(t, ctx, s, "replay/proj/", DefaultListPageSize)
	if len(listed) != 1205 || fake.listCalls != 3 || pages != 3 || maxPage != 500 {
		t.Fatalf("ListPages len=%d calls=%d pages=%d maxPage=%d", len(listed), fake.listCalls, pages, maxPage)
	}

	fake.listCalls = 0
	fake.deleteError = &types.Error{Code: aws.String("AccessDenied")}
	if err := s.DeletePrefix(ctx, "replay/proj/"); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("expected partial delete error AccessDenied, got %v", err)
	}

	fake.listCalls = 0
	fake.deleteBatches = nil
	fake.ops = nil
	fake.deleteError = nil
	if err := s.DeletePrefix(ctx, "replay/proj/"); err != nil {
		t.Fatalf("DeletePrefix err=%v", err)
	}
	if !slices.Equal(fake.deleteBatches, []int{500, 500, 205}) {
		t.Fatalf("deleteBatches=%v want [500 500 205]", fake.deleteBatches)
	}
	// DeletePrefix must delete each page before listing the next page (never materialize all keys).
	wantOps := []string{"list", "delete_batch", "list", "delete_batch", "list", "delete_batch"}
	if !slices.Equal(fake.ops, wantOps) {
		t.Fatalf("DeletePrefix ops=%v want %v", fake.ops, wantOps)
	}
	if len(fake.objects) != 0 {
		t.Fatalf("DeletePrefix left %d objects behind", len(fake.objects))
	}

	// 3. Broken S3 compatible servers returning IsTruncated=true with empty or repeating
	// NextContinuationToken must abort immediately on page 1/2 instead of looping until OOM.
	emptyTokFake := &memoryS3{objects: map[string][]byte{"a/1": []byte("x")}, forceTrunc: true, brokenToken: nil}
	emptyPages := 0
	if err := NewS3WithClient(emptyTokFake, "b").ListPages(ctx, "a/", 10, func([]Object) (bool, error) {
		emptyPages++
		return true, nil
	}); err == nil || emptyTokFake.listCalls != 1 || emptyPages != 0 {
		t.Fatalf(
			"empty NextContinuationToken calls=%d pages=%d err=%v, want 1 call, 0 pages, and error",
			emptyTokFake.listCalls,
			emptyPages,
			err,
		)
	}

	repeatTok := aws.String("stuck-token")
	repeatTokFake := &memoryS3{objects: map[string][]byte{"a/1": []byte("x")}, forceTrunc: true, brokenToken: repeatTok}
	repeatPages := 0
	if err := NewS3WithClient(repeatTokFake, "b").ListPages(ctx, "a/", 10, func([]Object) (bool, error) {
		repeatPages++
		return true, nil
	}); err == nil || repeatTokFake.listCalls != 2 || repeatPages != 1 {
		t.Fatalf(
			"repeating NextContinuationToken calls=%d pages=%d err=%v, want 2 calls, 1 page, and error",
			repeatTokFake.listCalls,
			repeatPages,
			err,
		)
	}
}

func TestLocalListPagesFrom(t *testing.T) {
	s, err := NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{"p/a-1", "p/a.b", "p/a/b", "p/a/c", "p/a0", "p/b/a"}
	for _, key := range keys {
		if err := s.Put(t.Context(), key, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	for after, want := range map[string][]string{"": keys, "p/a.b": keys[2:], "p/a/b": keys[3:], "p/a/bb": keys[3:], "p/a0": keys[5:], "p/b/a": nil} {
		var got []string
		err := s.ListPagesFrom(t.Context(), "p", after, 2, func(page []Object) (bool, error) {
			if len(page) > 2 {
				t.Fatal("oversized page")
			}
			for _, o := range page {
				got = append(got, o.Key)
			}
			return true, nil
		})
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("after %q got %v want %v err=%v", after, got, want, err)
		}
	}
}
