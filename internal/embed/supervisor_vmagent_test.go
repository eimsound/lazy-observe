package embed

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDisableVMAgentOmitsAgentInAllInOneAndStandalone(t *testing.T) {
	dataDir := t.TempDir()

	allInOneDefs := componentDefinitions(Config{
		Standalone:     false,
		DisableVMAgent: true,
	}, dataDir)
	if len(allInOneDefs) != 3 {
		t.Fatalf("all-in-one DisableVMAgent defs=%d want 3", len(allInOneDefs))
	}
	for i := range allInOneDefs {
		if allInOneDefs[i].name == "vmagent" {
			t.Fatal("vmagent must not be defined when DisableVMAgent is true")
		}
	}

	standaloneDefs := componentDefinitions(Config{
		Standalone:       true,
		DisableVMAgent:   true,
		MetricsIngestURL: "http://vminsert:8480",
	}, dataDir)
	if len(standaloneDefs) != 0 {
		t.Fatalf("standalone DisableVMAgent defs=%d want 0", len(standaloneDefs))
	}

	// Starting supervisor in standalone + DisableVMAgent requires no BinarySource
	// and does not create any scrape config directory.
	sup, err := Start(context.Background(), Config{
		DataDir:          dataDir,
		Standalone:       true,
		DisableVMAgent:   true,
		MetricsIngestURL: "http://vminsert:8480",
		Output:           io.Discard,
	})
	if err != nil {
		t.Fatalf("Start standalone DisableVMAgent: %v", err)
	}
	defer func() { _ = sup.Shutdown() }()

	if _, err := os.Stat(filepath.Join(dataDir, "scrape")); !os.IsNotExist(err) {
		t.Fatalf("scrape directory should not be created when vmagent is disabled: err=%v", err)
	}
}

func TestBuildVMAgentEnvAllowlistAndNonNilEmpty(t *testing.T) {
	parent := []string{
		"PATH=/usr/local/bin:/usr/bin",
		"TZ=Asia/Shanghai",
		"TZ=UTC",
		"SSL_CERT_FILE=/etc/ssl/cert.pem",
		"SSL_CERT_DIR=/etc/ssl/certs",
		"TMPDIR=/tmp/custom",
		"GOMAXPROCS=2",
		"GOMEMLIMIT=512MiB",
		"LAZY_OBSERVE_TEST_SECRET=secret-1",
		"LO_META_DB_URL=postgres://user:pass@db/lo",
		"AWS_SECRET_ACCESS_KEY=secret-2",
		"PGPASSWORD=secret-3",
		"DATABASE_URL=postgres://secret-4",
		"REDIS_PASSWORD=secret-5",
		"OPENAI_API_KEY=sk-secret-6",
		"ANTHROPIC_API_KEY=sk-ant-secret-7",
		"CUSTOM_SECRET=secret-8",
		"PATH_EXTRA=/evil",
		"TMPDIR_SECRET=/evil",
		"TZ_CUSTOM=evil",
		"MALFORMED_NO_EQUALS",
	}

	got := buildVMAgentEnv(parent)
	want := []string{
		"PATH=/usr/local/bin:/usr/bin",
		"TZ=UTC",
		"SSL_CERT_FILE=/etc/ssl/cert.pem",
		"SSL_CERT_DIR=/etc/ssl/certs",
		"TMPDIR=/tmp/custom",
		"GOMAXPROCS=2",
		"GOMEMLIMIT=512MiB",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("buildVMAgentEnv=%v want=%v", got, want)
	}

	for _, tc := range []struct {
		name string
		env  []string
	}{
		{"nil", nil},
		{
			"secrets-only",
			[]string{
				"LAZY_OBSERVE_TEST_SECRET=1",
				"AWS_SECRET_ACCESS_KEY=2",
				"DATABASE_URL=3",
				"OPENAI_API_KEY=4",
				"CUSTOM_SECRET=5",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filtered := buildVMAgentEnv(tc.env)
			if filtered == nil || len(filtered) != 0 {
				t.Fatalf("buildVMAgentEnv(%s)=%#v want non-nil empty slice", tc.name, filtered)
			}
		})
	}
}

func TestDefaultComponentCommandIsolatesVMAgentEnv(t *testing.T) {
	canaries := map[string]string{
		"LAZY_OBSERVE_TEST_SECRET": "canary-lo",
		"AWS_SECRET_ACCESS_KEY":    "canary-aws",
		"DATABASE_URL":             "postgres://canary-db",
		"OPENAI_API_KEY":           "sk-canary-openai",
		"CUSTOM_SECRET":            "canary-custom",
	}
	for k, v := range canaries {
		t.Setenv(k, v)
	}
	t.Setenv("TZ", "UTC")
	t.Setenv("GOMEMLIMIT", "256MiB")
	t.Setenv("SSL_CERT_FILE", "/etc/ssl/certs/ca-certificates.crt")

	cmd := defaultComponentCommand("vmagent", "/bin/true", nil)
	if cmd.Env == nil {
		t.Fatal("defaultComponentCommand(vmagent) left cmd.Env nil (would inherit os.Environ)")
	}
	envMap := envSliceToMap(cmd.Env)
	for k, v := range map[string]string{
		"TZ":            "UTC",
		"GOMEMLIMIT":    "256MiB",
		"SSL_CERT_FILE": "/etc/ssl/certs/ca-certificates.crt",
	} {
		if envMap[k] != v {
			t.Errorf("allowlisted %s=%q want %q", k, envMap[k], v)
		}
	}
	for k := range canaries {
		if _, leaked := envMap[k]; leaked {
			t.Errorf("canary secret %s leaked into vmagent cmd.Env", k)
		}
	}

	// Unset every allowlisted variable while canaries stay set: cmd.Env must be non-nil and empty.
	type savedEnv struct {
		val string
		ok  bool
	}
	saved := make(map[string]savedEnv, len(vmagentEnvAllowlist))
	for _, key := range vmagentEnvAllowlist {
		val, ok := os.LookupEnv(key)
		saved[key] = savedEnv{val: val, ok: ok}
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for key, orig := range saved {
			if orig.ok {
				_ = os.Setenv(key, orig.val)
			} else {
				_ = os.Unsetenv(key)
			}
		}
	})

	emptyCmd := defaultComponentCommand("vmagent", "/bin/true", nil)
	if emptyCmd.Env == nil || len(emptyCmd.Env) != 0 {
		t.Fatalf("empty allowlist cmd.Env=%#v want non-nil empty slice", emptyCmd.Env)
	}
}

func TestSupervisorSpawnsVMAgentWithIsolatedEnv(t *testing.T) {
	canaries := []string{
		"LAZY_OBSERVE_TEST_SECRET",
		"AWS_SECRET_ACCESS_KEY",
		"DATABASE_URL",
		"OPENAI_API_KEY",
		"CUSTOM_SECRET",
		"LO_SECURITY_SECRET_KEY_FILE",
	}
	for _, key := range canaries {
		t.Setenv(key, "secret-value-"+key)
	}
	t.Setenv("TZ", "UTC")
	t.Setenv("GOMEMLIMIT", "256MiB")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	portOffset := ln.Addr().(*net.TCPAddr).Port - 22428
	_ = ln.Close()

	envFile := filepath.Join(t.TempDir(), "vmagent.env")
	sup, err := Start(context.Background(), Config{
		Source:           testBinarySource{},
		DataDir:          t.TempDir(),
		StartupTimeout:   3 * time.Second,
		ShutdownTimeout:  3 * time.Second,
		RestartInitial:   10 * time.Millisecond,
		RestartMax:       10 * time.Millisecond,
		Output:           io.Discard,
		Standalone:       true,
		MetricsIngestURL: "http://metrics.example",
		PortOffset:       portOffset,
		restartJitter:    func() float64 { return 1 },
		command: func(_ string, binary string, args []string) *exec.Cmd {
			// Return cmd with Env == nil so Supervisor.launch must enforce isolation.
			cmdArgs := append(
				[]string{"-test.run=^TestVMAgentEnvHelperProcess$", "--", "-lo-vmagent-env-dump=" + envFile},
				args...,
			)
			return exec.Command(binary, cmdArgs...)
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = sup.Shutdown() })

	assertIsolatedEnv := func(phase string) {
		t.Helper()
		raw, readErr := os.ReadFile(envFile)
		if readErr != nil {
			t.Fatalf("%s: read env dump: %v", phase, readErr)
		}
		lines := strings.FieldsFunc(string(raw), func(r rune) bool { return r == '\n' })
		envMap := envSliceToMap(lines)
		for key := range envMap {
			if !isAllowedVMAgentEnvKey(key) {
				t.Errorf("%s: disallowed env var %s leaked to vmagent process", phase, key)
			}
		}
		if envMap["TZ"] != "UTC" || envMap["GOMEMLIMIT"] != "256MiB" {
			t.Errorf("%s: missing allowlisted vars in %v", phase, envMap)
		}
		for _, key := range canaries {
			if _, leaked := envMap[key]; leaked {
				t.Errorf("%s: canary secret %s leaked to vmagent process", phase, key)
			}
		}
	}

	assertIsolatedEnv("initial")

	firstPID := sup.componentPID("vmagent")
	if firstPID <= 0 {
		t.Fatalf("initial vmagent PID=%d", firstPID)
	}
	if err := os.Remove(envFile); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(firstPID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitForSupervisorCondition(t, 5*time.Second, func() bool {
		return sup.componentPID("vmagent") != firstPID && sup.Health(context.Background())["vmagent"] == nil
	})
	assertIsolatedEnv("restart")
}

func TestVMAgentEnvHelperProcess(t *testing.T) {
	dumpPath := ""
	address := ""
	for _, arg := range os.Args {
		switch {
		case strings.HasPrefix(arg, "-lo-vmagent-env-dump="):
			dumpPath = strings.TrimPrefix(arg, "-lo-vmagent-env-dump=")
		case strings.HasPrefix(arg, "-httpListenAddr="):
			address = strings.TrimPrefix(arg, "-httpListenAddr=")
		}
	}
	if dumpPath == "" {
		return
	}
	if err := os.WriteFile(dumpPath, []byte(strings.Join(os.Environ(), "\n")), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, "OK")
	})}
	stopping := make(chan os.Signal, 1)
	signal.Notify(stopping, syscall.SIGTERM, syscall.SIGINT)
	go func() { _ = server.Serve(listener) }()
	<-stopping
	_ = server.Shutdown(context.Background())
	os.Exit(0)
}

func envSliceToMap(entries []string) map[string]string {
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			out[k] = v
		}
	}
	return out
}
