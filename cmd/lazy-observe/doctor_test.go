package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	appconfig "github.com/eimsound/lazy-observe/internal/config"
	"github.com/eimsound/lazy-observe/internal/secret"
)

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() {
		os.Stdout = orig
	}()

	done := make(chan string, 1)
	go func() {
		raw, _ := io.ReadAll(r)
		done <- string(raw)
	}()

	fn()
	_ = w.Close()
	out := <-done
	_ = r.Close()
	return out
}

func TestRunDoctorProbesRedisS3SecretsAndSplitSignalEndpoints(t *testing.T) {
	redisServer := miniredis.RunT(t)

	var s3Status atomic.Int32
	s3Status.Store(http.StatusOK)
	s3Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := int(s3Status.Load())
		if code != http.StatusOK {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`<Error><Code>InternalError</Code></Error>`))
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>lazy-observe</Name>
  <Prefix>doctor/</Prefix>
  <KeyCount>0</KeyCount>
  <MaxKeys>1000</MaxKeys>
  <IsTruncated>false</IsTruncated>
</ListBucketResult>`))
	}))
	defer s3Server.Close()

	var logsIngestStatus atomic.Int32
	logsIngestStatus.Store(http.StatusOK)
	healthyOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	}))
	defer healthyOK.Close()

	logsIngest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(logsIngestStatus.Load()))
	}))
	defer logsIngest.Close()

	dir := t.TempDir()
	secretPath := filepath.Join(dir, "secret.key")
	if _, err := secret.LoadOrCreate(secretPath); err != nil {
		t.Fatal(err)
	}
	adminPwPath := filepath.Join(dir, "admin-password")
	if err := os.WriteFile(adminPwPath, []byte("strong-ha-bootstrap-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	baseCfg := func() appconfig.Config {
		cfg := appconfig.Defaults()
		cfg.Topology = appconfig.TopologyHA
		cfg.Standalone = true
		// Use an unreachable local Postgres port so Postgres fails fast in unit tests
		// while Redis, S3, secret-key, admin-password, and split storage probes execute live.
		cfg.Meta.DBURL = "postgres://postgres:pass@127.0.0.1:1/lazy_observe?sslmode=disable&connect_timeout=1"
		cfg.Redis.Enabled = true
		cfg.Redis.Addr = redisServer.Addr()
		cfg.Blob.Backend = "s3"
		cfg.Blob.S3.Bucket = "lazy-observe"
		cfg.Blob.S3.Region = "us-east-1"
		cfg.Blob.S3.Endpoint = s3Server.URL
		cfg.Blob.S3.AccessKey = "ak"
		cfg.Blob.S3.SecretKey = "sk"
		cfg.Security.SecretKeyFile = secretPath
		cfg.Security.AdminPasswordFile = adminPwPath
		cfg.Storage.Metrics.QueryURL = healthyOK.URL
		cfg.Storage.Metrics.IngestURL = healthyOK.URL
		cfg.Storage.Logs.QueryURL = healthyOK.URL
		cfg.Storage.Logs.IngestURL = logsIngest.URL
		cfg.Storage.Traces.URL = healthyOK.URL
		return cfg
	}

	var runErr error
	out := captureStdout(t, func() {
		runErr = runDoctor(baseCfg())
	})
	if runErr == nil || !strings.Contains(runErr.Error(), "metadata-postgres") {
		t.Fatalf("expected only metadata-postgres to fail against closed port, got err=%v\nout=%s", runErr, out)
	}
	for _, passLine := range []string{
		"PASS standalone",
		"PASS redis",
		"PASS secret-key",
		"PASS admin-password",
		"PASS blob-s3",
		"PASS storage-metrics",
		"PASS storage-metrics-ingest",
		"PASS storage-logs",
		"PASS storage-logs-ingest",
		"PASS storage-traces",
	} {
		if !strings.Contains(out, passLine) {
			t.Fatalf("doctor output missing %q:\n%s", passLine, out)
		}
	}

	// Degrade S3, split logs-ingest, secret-key, and admin-password to verify each probe reports failure.
	s3Status.Store(http.StatusForbidden)
	logsIngestStatus.Store(http.StatusServiceUnavailable)
	badCfg := baseCfg()
	badCfg.Security.SecretKeyFile = filepath.Join(dir, "missing-secret.key")
	shortPwPath := filepath.Join(dir, "short-pw")
	if err := os.WriteFile(shortPwPath, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	badCfg.Security.AdminPasswordFile = shortPwPath

	out = captureStdout(t, func() {
		runErr = runDoctor(badCfg)
	})
	if runErr == nil {
		t.Fatal("expected degraded doctor run to return error")
	}
	for _, failToken := range []string{
		"FAIL secret-key",
		"FAIL admin-password",
		"FAIL blob-s3",
		"FAIL storage-logs-ingest",
	} {
		if !strings.Contains(out, failToken) {
			t.Fatalf("degraded doctor output missing %q:\n%s", failToken, out)
		}
	}
}
