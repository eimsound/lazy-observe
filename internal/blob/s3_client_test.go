package blob

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// Private S3 endpoints are commonly trusted through AWS_CA_BUNDLE; the SDK only
// applies it when the configured HTTP client is its own BuildableClient.
func TestNewS3HonorsCustomCABundle(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>` +
			`<ListBucketResult><IsTruncated>false</IsTruncated>` +
			`<Contents><Key>replay/1.json.gz</Key><Size>3</Size></Contents></ListBucketResult>`))
	}))
	defer server.Close()

	bundle := filepath.Join(t.TempDir(), "ca.pem")
	encoded := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(bundle, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CA_BUNDLE", bundle)

	store, err := NewS3(S3Config{Bucket: "test", Endpoint: server.URL, AccessKey: "ak", SecretKey: "sk"})
	if err != nil {
		t.Fatalf("NewS3 with AWS_CA_BUNDLE: %v", err)
	}
	var objects []Object
	if err := store.ListPages(context.Background(), "replay", 10, func(page []Object) (bool, error) {
		objects = append(objects, page...)
		return true, nil
	}); err != nil {
		t.Fatalf("ListPages through custom CA: %v", err)
	}
	if len(objects) != 1 || objects[0].Key != "replay/1.json.gz" {
		t.Fatalf("unexpected objects: %+v", objects)
	}
}

type tokenClient struct {
	S3Client
	t          *testing.T
	cycle      bool
	calls      int
	startAfter string
}

func (c *tokenClient) ListObjectsV2(
	_ context.Context,
	in *s3.ListObjectsV2Input,
	_ ...func(*s3.Options),
) (*s3.ListObjectsV2Output, error) {
	if c.calls >= 3 {
		c.t.Fatal("listed past the third response")
	}
	if c.calls == 0 {
		if aws.ToString(in.StartAfter) != c.startAfter {
			c.t.Fatalf("missing StartAfter %q", c.startAfter)
		}
	} else if in.StartAfter != nil {
		c.t.Fatal("sent StartAfter with continuation token")
	}
	if aws.ToString(in.ContinuationToken) != []string{"", "A", "B"}[c.calls] {
		c.t.Fatal("unexpected token")
	}
	key := []string{"a/1", "a/2", "a/3"}[c.calls]
	c.calls++
	out := &s3.ListObjectsV2Output{Contents: []types.Object{{Key: aws.String(key)}}}
	if c.calls < 3 || c.cycle {
		out.IsTruncated = aws.Bool(true)
		out.NextContinuationToken = aws.String([]string{"A", "B", "A"}[c.calls-1])
	}
	return out, nil
}

func TestS3TokenTraversal(t *testing.T) {
	for _, cycle := range []bool{true, false} {
		for _, after := range []string{"", "a/0"} {
			client := &tokenClient{t: t, cycle: cycle, startAfter: after}
			store := NewS3WithClient(client, "bucket")
			var keys []string
			fn := func(page []Object) (bool, error) {
				keys = append(keys, page[0].Key)
				return true, nil
			}
			var err error
			if after == "" {
				err = store.ListPages(t.Context(), "a/", 1, fn)
			} else {
				err = store.ListPagesFrom(t.Context(), "a/", after, 1, fn)
			}
			if cycle {
				if err == nil || !strings.Contains(err.Error(), "continuation token cycle") ||
					!slices.Equal(keys, []string{"a/1", "a/2"}) {
					t.Fatalf("cycle: keys=%v err=%v", keys, err)
				}
			} else if err != nil || !slices.Equal(keys, []string{"a/1", "a/2", "a/3"}) {
				t.Fatalf("traversal: keys=%v err=%v", keys, err)
			}
		}
	}
}
