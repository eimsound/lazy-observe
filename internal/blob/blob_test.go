package blob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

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
			objects, err := store.List(ctx, "replay/project/session/")
			if err != nil {
				t.Fatal(err)
			}
			if len(objects) != 2 {
				t.Fatalf("List length = %d", len(objects))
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
			objects, err = store.List(ctx, "replay/project/session/")
			if err != nil || len(objects) != 0 {
				t.Fatalf("List after DeletePrefix = %v, %v", objects, err)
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
			objects, err := store.List(ctx, "replay/a")
			if err != nil {
				t.Fatal(err)
			}
			if len(objects) != 1 || objects[0].Key != "replay/a/1.json.gz" {
				t.Fatalf("List(replay/a) = %+v", objects)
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
	tmpPath := filepath.Join(root, "replay", "p", "s", ".blob-12345")
	if err := os.WriteFile(tmpPath, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	objects, err := store.List(ctx, "replay/p/s/")
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 1 || objects[0].Key != "replay/p/s/0.json.gz" {
		t.Fatalf("Local.List exposed temp file: %+v", objects)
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
	start := 0
	if in.ContinuationToken != nil {
		parsed, err := strconv.Atoi(aws.ToString(in.ContinuationToken))
		if err != nil {
			return nil, err
		}
		start = parsed
	}
	end := len(keys)
	var nextToken *string
	truncated := false
	if m.pageSize > 0 && start+m.pageSize < len(keys) {
		end = start + m.pageSize
		truncated = true
		nextToken = aws.String(strconv.Itoa(end))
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

	// 2. Multi-page List + >1000 keys DeletePrefix chunking + partial error reporting.
	objs := make(map[string][]byte, 1205)
	for i := range 1205 {
		objs[fmt.Sprintf("replay/proj/%04d.json.gz", i)] = []byte("x")
	}
	fake := &memoryS3{objects: objs, pageSize: 500}
	s := NewS3WithClient(fake, "b")
	listed, err := s.List(ctx, "replay/proj/")
	if err != nil || len(listed) != 1205 || fake.listCalls != 3 {
		t.Fatalf("List len=%d calls=%d err=%v", len(listed), fake.listCalls, err)
	}

	fake.listCalls = 0
	fake.deleteError = &types.Error{Code: aws.String("AccessDenied")}
	if err := s.DeletePrefix(ctx, "replay/proj/"); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("expected partial delete error AccessDenied, got %v", err)
	}

	fake.listCalls = 0
	fake.deleteBatches = nil
	fake.deleteError = nil
	if err := s.DeletePrefix(ctx, "replay/proj/"); err != nil {
		t.Fatalf("DeletePrefix err=%v", err)
	}
	if len(fake.deleteBatches) != 2 || fake.deleteBatches[0] != 1000 || fake.deleteBatches[1] != 205 {
		t.Fatalf("deleteBatches=%v want [1000 205]", fake.deleteBatches)
	}

	// 3. Broken S3 compatible servers returning IsTruncated=true with empty or repeating NextContinuationToken must abort immediately on page 1/2 instead of looping until OOM.
	emptyTokFake := &memoryS3{objects: map[string][]byte{"a/1": []byte("x")}, forceTrunc: true, brokenToken: nil}
	if _, err := NewS3WithClient(emptyTokFake, "b").List(ctx, "a/"); err == nil || emptyTokFake.listCalls != 1 {
		t.Fatalf("empty NextContinuationToken calls=%d err=%v, want 1 call and error", emptyTokFake.listCalls, err)
	}

	repeatTok := aws.String("stuck-token")
	repeatTokFake := &memoryS3{objects: map[string][]byte{"a/1": []byte("x")}, forceTrunc: true, brokenToken: repeatTok}
	if _, err := NewS3WithClient(repeatTokFake, "b").List(ctx, "a/"); err == nil || repeatTokFake.listCalls != 2 {
		t.Fatalf(
			"repeating NextContinuationToken calls=%d err=%v, want 2 calls and error",
			repeatTokFake.listCalls,
			err,
		)
	}
}
