package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// captureCLI runs the public CLI in-process and captures stdout+stderr. Every
// process it touches is owned by the test; nothing is detached or signalled.
func captureCLI(t *testing.T, args ...string) (int, string) {
	t.Helper()
	origOut, origErr := os.Stdout, os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = w, w
	done := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(r)
		done <- string(data)
	}()
	code := Run(args)
	os.Stdout, os.Stderr = origOut, origErr
	_ = w.Close()
	return code, <-done
}

// cliFixture installs an owned fake manager surface (hello/state/ensure_ready)
// in a temporary HOME and publishes its descriptor plus recorded config path.
// No real service is contacted; the fixture PID is diagnostic only.
func cliFixture(t *testing.T, recordedConfig string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".pi", "agent", "splash")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const instance = "cli-fixture-instance"
	ready := "planner"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/manager/v1/hello":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema": DescriptorSchema, "instanceId": instance,
			})
		case "/manager/v1/state":
			if r.Header.Get("Authorization") != "Bearer fixture-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(StateResponse{
				Schema: DescriptorSchema, ConfigGeneration: 1, Revision: 1, Phase: "ready",
				ReadyModelID: &ready,
				Models:       []ModelState{{ID: "planner", Name: "planner", UpstreamID: "real-planner", Phase: "ready"}},
			})
		case "/manager/v1/ensure_ready":
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	if err := PublishDescriptor(dir, Descriptor{
		Schema: DescriptorSchema, InstanceID: instance, Origin: srv.URL,
		Token: "fixture-token", PID: os.Getpid(),
	}); err != nil {
		t.Fatal(err)
	}
	if recordedConfig != "" {
		if err := os.WriteFile(filepath.Join(dir, ActiveConfigFileName), []byte(recordedConfig+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

// TestCLIStartReuseEnforcesConfigMatch proves the start reuse path honors the
// requested config: a matching override reuses; a different one is refused
// instead of being silently ignored.
func TestCLIStartReuseEnforcesConfigMatch(t *testing.T) {
	base := t.TempDir()
	cliFixture(t, filepath.Join(base, "recorded.yaml"))
	// Matching override -> reuse exits 0.
	t.Setenv(ConfigPathEnv, filepath.Join(base, "recorded.yaml"))
	code, out := captureCLI(t, "start")
	if code != 0 || !strings.Contains(out, "reusing manager") {
		t.Fatalf("start with matching config = %d %q", code, out)
	}
	// Different override -> refuse instead of silently reusing.
	t.Setenv(ConfigPathEnv, filepath.Join(base, "other.yaml"))
	code, out = captureCLI(t, "start")
	if code != 1 || !strings.Contains(strings.ToLower(out), "config mismatch") {
		t.Fatalf("start with different config = %d %q", code, out)
	}
}

// TestCLIPiReuseEnforcesConfigMatchBeforeLaunch proves the pi reuse path
// refuses a mismatching config BEFORE launching Pi, and proceeds with a
// matching one (the stub records every launch).
func TestCLIPiReuseEnforcesConfigMatchBeforeLaunch(t *testing.T) {
	base := t.TempDir()
	marker := filepath.Join(base, "pi-launched")
	stub := filepath.Join(base, "stub-pi")
	script := fmt.Sprintf("#!/bin/sh\ntouch '%s'\nexit 0\n", marker)
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPLASH_MAN_PI_BIN", stub)
	cliFixture(t, filepath.Join(base, "recorded.yaml"))
	// Matching config: Pi launches and its exit status is followed.
	t.Setenv(ConfigPathEnv, filepath.Join(base, "recorded.yaml"))
	code, out := captureCLI(t, "pi")
	if code != 0 {
		t.Fatalf("pi with matching config = %d %q", code, out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("pi was not launched with matching config: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	// Different config: refuse before launching anything.
	t.Setenv(ConfigPathEnv, filepath.Join(base, "other.yaml"))
	code, out = captureCLI(t, "pi")
	if code != 1 || !strings.Contains(strings.ToLower(out), "config mismatch") {
		t.Fatalf("pi with different config = %d %q", code, out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("pi launched despite a config mismatch")
	}
}

// TestCLIStartWaitPathRejectsDifferentConfig exercises the spawn-then-poll
// discovery path deterministically (no detached process): the invocation
// initially sees no manager, a winner with a different recorded config appears
// during polling, and the loser must refuse instead of silently accepting the
// winner's manager.
func TestCLIStartWaitPathRejectsDifferentConfig(t *testing.T) {
	base := t.TempDir()
	recorded := filepath.Join(base, "recorded.yaml")
	home := filepath.Join(base, "home")
	dir := filepath.Join(home, ".pi", "agent", "splash")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	if err := os.WriteFile(filepath.Join(dir, ActiveConfigFileName), []byte(recorded+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// This invocation requests a different config than the winner recorded.
	t.Setenv(ConfigPathEnv, filepath.Join(base, "other.yaml"))

	var calls int
	winner := &managerHandle{Origin: "http://127.0.0.1:1", InstanceID: "winner-instance", Token: "fixture-token"}
	liveManagerFn = func() *managerHandle {
		calls++
		if calls <= 1 {
			return nil // entry sees no manager -> spawn path
		}
		return winner // polling discovers the winner
	}
	spawned := 0
	spawnManagerFn = func() error { spawned++; return nil }
	t.Cleanup(func() { liveManagerFn = nil; spawnManagerFn = nil })

	code, out := captureCLI(t, "start")
	if code != 1 || !strings.Contains(strings.ToLower(out), "config mismatch") {
		t.Fatalf("start wait path with different config = %d %q", code, out)
	}
	if spawned != 1 {
		t.Fatalf("spawn calls = %d, want 1", spawned)
	}
}

// TestCLIPiWaitPathRejectsDifferentConfig proves `pi` rechecks the resolved
// config after the poll discovered a winner: a mismatching request refuses
// before any Pi launch (the stub records every launch).
func TestCLIPiWaitPathRejectsDifferentConfig(t *testing.T) {
	base := t.TempDir()
	marker := filepath.Join(base, "pi-launched")
	stub := filepath.Join(base, "stub-pi")
	script := fmt.Sprintf("#!/bin/sh\ntouch '%s'\nexit 0\n", marker)
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPLASH_MAN_PI_BIN", stub)
	recorded := filepath.Join(base, "recorded.yaml")
	home := filepath.Join(base, "home")
	dir := filepath.Join(home, ".pi", "agent", "splash")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	if err := os.WriteFile(filepath.Join(dir, ActiveConfigFileName), []byte(recorded+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(ConfigPathEnv, filepath.Join(base, "other.yaml"))

	var calls int
	winner := &managerHandle{Origin: "http://127.0.0.1:1", InstanceID: "winner-instance", Token: "fixture-token"}
	// Entry check (cliPi) AND cliStart's own entry check both see no manager;
	// only the poll loop discovers the winner — the exact wait/discovery path.
	liveManagerFn = func() *managerHandle {
		calls++
		if calls <= 2 {
			return nil
		}
		return winner
	}
	spawnManagerFn = func() error { return nil }
	t.Cleanup(func() { liveManagerFn = nil; spawnManagerFn = nil })

	code, out := captureCLI(t, "pi")
	if code != 1 || !strings.Contains(strings.ToLower(out), "config mismatch") {
		t.Fatalf("pi wait path with different config = %d %q", code, out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("pi launched despite a config mismatch on the wait path")
	}
}

// headlessStub installs an owned stub Pi binary that records its argv and
// environment, and blocks the detached-spawn seam so a detection failure fails
// loudly in-test instead of leaking a real daemon.
func headlessStub(t *testing.T) (argvFile, envFile string) {
	t.Helper()
	base := t.TempDir()
	argvFile = filepath.Join(base, "argv")
	envFile = filepath.Join(base, "env")
	stub := filepath.Join(base, "stub-pi")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > '%s'\nenv | sort > '%s'\nexit 7\n", argvFile, envFile)
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPLASH_MAN_PI_BIN", stub)
	spawnManagerFn = func() error { return errors.New("test seam: spawn blocked") }
	t.Cleanup(func() { spawnManagerFn = nil })
	return argvFile, envFile
}

// TestHeadlessArgDetection pins the headless detection against the Pi 1.6.0
// parsing: `--mode <value>` (space form; values text|json|rpc, case-sensitive)
// and print mode via `-p`/`--print`. The equals spelling is defended even
// though the pin does not parse it as a mode.
func TestHeadlessArgDetection(t *testing.T) {
	headless := [][]string{
		{"--mode", "json"}, {"--mode", "rpc"},
		{"-p"}, {"--print"},
		{"-p", "hello prompt"},
		{"--mode", "json", "--session", "abc"},
	}
	for _, args := range headless {
		if !headlessArg(args) {
			t.Fatalf("headlessArg(%q) = false, want true", args)
		}
	}
	managed := [][]string{
		nil,
		{},
		{"--session", "abc"},
		{"--mode", "text"},
		// The pin does not parse `--mode=value` as a mode (unrecognized
		// argument -> default interactive mode), so it is NOT headless.
		{"--mode=json"}, {"--mode=rpc"}, {"--mode=text"},
		{"--mode"},
		{"--mode", "JSON"},
	}
	for _, args := range managed {
		if headlessArg(args) {
			t.Fatalf("headlessArg(%q) = true, want false (interactive/managed path)", args)
		}
	}
}

// TestCLIPiHeadlessPassThroughNoManagement proves every headless form passes
// the exact user argv through with allowlisted env, follows the exit status,
// and produces no manager output, spawn, or warm side effects.
func TestCLIPiHeadlessPassThroughNoManagement(t *testing.T) {
	forms := [][]string{
		{"--mode", "json"}, {"--mode", "rpc"},
		{"-p"}, {"--print"},
	}
	for _, form := range forms {
		t.Run(strings.Join(form, " "), func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			argvFile, envFile := headlessStub(t)
			code, out := captureCLI(t, append([]string{"pi"}, form...)...)
			if code != 7 {
				t.Fatalf("headless %q: exit status not followed: rc=%d out=%q", form, code, out)
			}
			data, err := os.ReadFile(argvFile)
			if err != nil {
				t.Fatalf("headless %q: stub never ran: %v (out=%q)", form, err, out)
			}
			if want := strings.Join(form, "\n") + "\n"; string(data) != want {
				t.Fatalf("headless %q: argv not verbatim: got %q want %q", form, data, want)
			}
			envData, err := os.ReadFile(envFile)
			if err != nil {
				t.Fatalf("headless %q: env not recorded: %v", form, err)
			}
			if strings.Contains(string(envData), "SPLASH_MAN_") {
				t.Fatalf("headless %q: manager env leaked to Pi:\n%s", form, envData)
			}
			low := strings.ToLower(out)
			if strings.Contains(low, "manager") || strings.Contains(out, "phase:") || strings.Contains(low, "reusing") {
				t.Fatalf("headless %q: manager output on the stream: %q", form, out)
			}
			if _, err := os.Stat(filepath.Join(home, ".pi", "agent", "splash", DescriptorFileName)); err == nil {
				t.Fatalf("headless %q: supervisor spawned a descriptor", form)
			}
		})
	}
}

// TestCLIPiHeadlessDoesNotWarmExistingManager proves headless pass-through
// never touches a live manager: no tagged warm route, no banner, status
// followed.
func TestCLIPiHeadlessDoesNotWarmExistingManager(t *testing.T) {
	s := newTestService(t, testCfgModels())
	fb := attachFakeBackend(t, s)
	s.Dir = t.TempDir()
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	home := t.TempDir()
	dir := filepath.Join(home, ".pi", "agent", "splash")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := PublishDescriptor(dir, Descriptor{
		Schema: DescriptorSchema, InstanceID: s.InstanceID(), Origin: s.Origin(),
		Token: s.Token(), PID: os.Getpid(),
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	headlessStub(t)
	code, out := captureCLI(t, "pi", "--mode", "json")
	if code != 7 {
		t.Fatalf("headless with live manager: exit status not followed: rc=%d out=%q", code, out)
	}
	if n := fb.authedCount("/upstream/planner/ready"); n != 0 {
		t.Fatalf("headless invocation warmed the manager (%d tagged hits)", n)
	}
	low := strings.ToLower(out)
	if strings.Contains(low, "manager") || strings.Contains(out, "phase:") || strings.Contains(low, "reusing") {
		t.Fatalf("manager output on headless stream: %q", out)
	}
}
