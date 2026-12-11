package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestServeStartupDiagnosticProcess(t *testing.T) {
	if os.Getenv("PATRIS_FIXTURE_STARTUP_PROCESS") != "1" {
		return
	}
	start := slices.Index(os.Args, "--")
	if start < 0 {
		t.Fatal("missing subprocess arguments")
	}
	os.Args = append(os.Args[:1], os.Args[start+1:]...)
	main()
}

func TestServeStartupDiagnosticDistinguishesRealEarlyStages(t *testing.T) {
	const private = "private-fixture-do-not-print"
	for _, tc := range []struct {
		name        string
		config      string
		flags       []string
		stage       string
		lastReached string
	}{
		{"flag", "{}", []string{"--http=" + private}, "flags", ""},
		{"bad config", `{"server":` + private + `}`, []string{"--http=false", "--ipc=false"}, "config_load", ""},
		{"transport guard", "{}", []string{"--http=false", "--ipc=false"}, "transport_options", "config_environment"},
		{"mapping", "{}", []string{"--mapping", private, "--http=false", "--ipc=false"}, "transform_mapping", "config_environment"},
		{"charmap", "{}", []string{"--charmap", private, "--http=true", "--watch=false", "--ipc=false"}, "character_map", "config_persist"},
		{"server", "{}", []string{"--http=true", "--watch=false", "--ipc=false"}, "server_construct", "character_map"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			config := filepath.Join(dir, private+".json")
			if err := os.WriteFile(config, []byte(tc.config), 0600); err != nil {
				t.Fatal(err)
			}
			input := filepath.Join(dir, "synthetic-unsupported-input."+private)
			if err := os.WriteFile(input, nil, 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"-test.run=^TestServeStartupDiagnosticProcess$", "--", "serve", input,
				"--config", config, "--startup-diagnostic"}
			args = append(args, tc.flags...)
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			cmd := isolatedStartupProcess(ctx, dir, args)
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 || ctx.Err() != nil {
				t.Fatalf("want intentional exit 1, got %v (duration: %v)", err, ctx.Err())
			}
			if bytes.Contains(output, []byte(private)) {
				t.Fatal("private value escaped diagnostic output")
			}
			var reached string
			var failed startupDiagnosticEntry
			for _, line := range bytes.Split(output, []byte{'\n'}) {
				var entry startupDiagnosticEntry
				if json.Unmarshal(line, &entry) == nil && entry.Kind == "patris-startup" {
					if entry.State == "ok" {
						reached = entry.Stage
					}
					if entry.State == "failed" {
						failed = entry
					}
				}
			}
			if failed.Stage != tc.stage || reached != tc.lastReached || failed.Class == "" {
				t.Fatalf("wrong boundary: failed=%+v last_completed=%q", failed, reached)
			}
		})
	}
}

func isolatedStartupProcess(ctx context.Context, dir string, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Dir = dir
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(entry), "PATRIS_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "PATRIS_FIXTURE_STARTUP_PROCESS=1")
	return cmd
}

func TestServeStartupDiagnosticDistinguishesOccupiedLoopbackAfterWatch(t *testing.T) {
	dir := t.TempDir()
	config, input := filepath.Join(dir, "config.json"), filepath.Join(dir, "fixture.json")
	for path, content := range map[string]string{config: "{}", input: "[]"} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	bound, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer bound.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := isolatedStartupProcess(ctx, dir, []string{"-test.run=^TestServeStartupDiagnosticProcess$", "--", "serve", input,
		"--config", config, "--startup-diagnostic", "--addr", bound.Addr().String(), "--watch=true", "--http=true", "--ipc=false"})
	// Only the typed stderr stream is parsed. The app can still have other
	// operational logs; a launcher must not persist raw process streams.
	_, err = cmd.Output()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || ctx.Err() != nil {
		t.Fatalf("want intentional bind exit 1, got %v", err)
	}
	var watchStarted bool
	var bindFailed bool
	for _, line := range bytes.Split(exit.Stderr, []byte{'\n'}) {
		var entry startupDiagnosticEntry
		if json.Unmarshal(line, &entry) == nil && entry.Kind == "patris-startup" {
			watchStarted = watchStarted || (entry.Stage == "watch_start" && entry.State == "ok")
			bindFailed = bindFailed || (entry.Stage == "http_serve" && entry.State == "failed" && entry.Errno != 0)
		}
	}
	if !watchStarted || !bindFailed {
		t.Fatalf("wrong boundary: watch_started=%t bind_failed_with_errno=%t", watchStarted, bindFailed)
	}
}

func TestStartupDiagnosticOnlyEmitsClosedErrorMetadata(t *testing.T) {
	var out bytes.Buffer
	diagnostic := &startupDiagnostic{&out}
	diagnostic.failure("config_load", &os.PathError{Op: "load", Path: "/private/customer-data", Err: syscall.EINVAL})
	var got startupDiagnosticEntry
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Errno != uint64(syscall.EINVAL) ||
		got.Class == "" || strings.Contains(out.String(), "customer-data") {
		t.Fatalf("unsafe or incomplete diagnostic: %+v", got)
	}
	var disabled *startupDiagnostic
	if disabled.failure("config_load", syscall.EINVAL) {
		t.Fatal("ordinary errors must keep their default presentation")
	}
	if startupDiagnosticRequested([]string{"--startup-diagnostic", "--startup-diagnostic=false"}) ||
		startupDiagnosticRequested([]string{"--", "--startup-diagnostic"}) ||
		!startupDiagnosticRequested([]string{"serve", "--startup-diagnostic=true"}) {
		t.Fatal("unexpected flag parsing opt-in")
	}
}
