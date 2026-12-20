package blob

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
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
