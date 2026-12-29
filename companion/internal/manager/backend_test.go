package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestHelperProcess re-execs the test binary as a dumb owned child for
// process-ownership tests (offline, no external tools).
func TestHelperProcess(t *testing.T) {
	if os.Getenv("SPLASH_MAN_HELPER") != "1" {
		t.Skip("helper process mode")
	}
	if os.Args[len(os.Args)-1] == "sleep" {
		time.Sleep(10 * time.Minute)
	}
	if os.Args[len(os.Args)-1] == "serve-foreground" {
		os.Exit(Run([]string{"__serve"}))
	}
	os.Exit(0)
}

func testConfig(t *testing.T) *Config {
	t.Helper()
	cfg := &Config{
		APIKeys:            []string{"${env.USER_KEY}"},
		HealthCheckTimeout: 15,
		Models: []ModelEntry{
			{ID: "implementer", Cmd: "splash serve implementer --offline", CheckEndpoint: "/ready", SplashModelID: "real-implementer"},
			{ID: "planner", Cmd: "splash serve planner --offline", CheckEndpoint: "/ready", SplashModelID: "real-planner", UseModelName: "real-planner"},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestRenderSnapshotIsManagerControlledAndStrict(t *testing.T) {
	cfg := testConfig(t)
	raw, err := renderSnapshot(cfg, "SPLASH_MAN_UPSTREAM_KEY", 0)
	if err != nil {
		t.Fatalf("renderSnapshot() error = %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("snapshot is not valid JSON/YAML: %v\n%s", err, raw)
	}
	// Manager-controlled upstream-only credential macro; user literal keys are
	// never forwarded into the snapshot.
	apiKeys, _ := doc["apiKeys"].([]any)
	if len(apiKeys) != 1 || apiKeys[0] != "${env.SPLASH_MAN_UPSTREAM_KEY}" {
		t.Fatalf("snapshot apiKeys = %v", doc["apiKeys"])
	}
	if n, ok := doc["captureBuffer"].(float64); !ok || n != 0 {
		t.Fatalf("snapshot captureBuffer = %v, want 0", doc["captureBuffer"])
	}
	for _, banned := range []string{"peers", "selectors", "hooks", "auth", "preload", "preloads"} {
		if _, ok := doc[banned]; ok {
			t.Fatalf("snapshot contains banned top-level key %q", banned)
		}
	}
	models, ok := doc["models"].(map[string]any)
	if !ok || len(models) != 2 {
		t.Fatalf("snapshot models = %v", doc["models"])
	}
	imp, _ := models["implementer"].(map[string]any)
	if imp == nil {
		t.Fatal("missing implementer in snapshot")
	}
	if imp["cmd"] != "splash serve implementer --offline" {
		t.Fatalf("implementer cmd = %v", imp["cmd"])
	}
	if imp["checkEndpoint"] != "/ready" {
		t.Fatalf("implementer checkEndpoint = %v, want /ready", imp["checkEndpoint"])
	}
	meta, _ := imp["metadata"].(map[string]any)
	if meta == nil || meta["splash_model_id"] != "real-implementer" {
		t.Fatalf("implementer metadata = %v", imp["metadata"])
	}
	if _, has := imp["useModelName"]; has {
		t.Fatalf("implementer must not carry useModelName when not configured: %v", imp["useModelName"])
	}
	plan, _ := models["planner"].(map[string]any)
	if plan == nil || plan["useModelName"] != "real-planner" {
		t.Fatalf("planner useModelName missing/wrong: %v", plan)
	}
	// Snapshot renders deterministically for identical typed input.
	raw2, err := renderSnapshot(cfg, "SPLASH_MAN_UPSTREAM_KEY", 0)
	if err != nil || string(raw) != string(raw2) {
		t.Fatalf("renderSnapshot not deterministic: %v", err)
	}
}

// TestRenderSnapshotDisablesPassthroughAuthPerModel verifies that every model
// entry of the manager-rendered snapshot disables llama-swap's passthrough
// auth, so the private manager credential is never forwarded to the Splash
// child. Per the v286 docs (api-keys-and-auth), this is a manager-controlled,
// per-model setting injected by renderSnapshot; it is not exposed to user YAML.
func TestRenderSnapshotDisablesPassthroughAuthPerModel(t *testing.T) {
	cfg := testConfig(t)
	raw, err := renderSnapshot(cfg, "SPLASH_MAN_UPSTREAM_KEY", 0)
	if err != nil {
		t.Fatalf("renderSnapshot() error = %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("snapshot is not valid JSON/YAML: %v\n%s", err, raw)
	}
	models, ok := doc["models"].(map[string]any)
	if !ok || len(models) != len(cfg.Models) {
		t.Fatalf("snapshot models = %v", doc["models"])
	}
	for id, entry := range models {
		m, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("model %q entry is not an object: %v", id, entry)
		}
		if v, ok := m["disablePassthroughAuth"].(bool); !ok || !v {
			t.Fatalf("model %q disablePassthroughAuth = %v, want true (private credential must not reach the Splash child)", id, m["disablePassthroughAuth"])
		}
	}
}

func TestRenderSnapshotRejectsUnvalidatedConfig(t *testing.T) {
	cfg := testConfig(t)
	cfg.Models = nil
	if _, err := renderSnapshot(cfg, "K", 0); err == nil {
		t.Fatal("renderSnapshot() accepted a config without models")
	}
}

func TestParseConfigCarriesUseModelNameAndRejectsUnknownModelKeys(t *testing.T) {
	body := "captureBuffer: 0\nmodels:\n  planner:\n    cmd: splash serve planner --offline\n    checkEndpoint: /ready\n    useModelName: real-planner\n    metadata:\n      splash_model_id: real-planner\n"
	cfg, err := ParseConfig(writeFile(t, body))
	if err != nil {
		t.Fatalf("ParseConfig() error = %v", err)
	}
	if cfg.Models[0].UseModelName != "real-planner" {
		t.Fatalf("useModelName = %q", cfg.Models[0].UseModelName)
	}
	bad := "captureBuffer: 0\nmodels:\n  planner:\n    cmd: x\n    ttl: 60\n    metadata:\n      splash_model_id: m\n"
	if _, err := ParseConfig(writeFile(t, bad)); err == nil ||
		!strings.Contains(strings.ToLower(err.Error()), "ttl") {
		t.Fatalf("unknown per-model key error = %v", err)
	}
}

// fakeBackend serves the authenticated llama-swap surface plus a passive
// Splash-shaped upstream behind a proxy target, recording auth per request.
type fakeBackend struct {
	t             *testing.T
	mu            sync.Mutex
	requests      []fakeRequest
	server        *httptest.Server
	upstream      *httptest.Server
	token         string
	running       []map[string]any
	status        map[string]any
	catalog       map[string]any
	chatBody      string
	readyStatus   string
	statusDelay   time.Duration
	statusTrailer string
}

type fakeRequest struct {
	path string
	auth bool
}

func newFakeBackend(t *testing.T) *fakeBackend {
	fb := &fakeBackend{t: t, token: "upstream-token-1", readyStatus: "ready",
		chatBody: "data: {\"prompt_progress\": {\"loaded\": 1, \"total\": 2}}\n\n" +
			"data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\n" +
			"data: [DONE]\n\n"}
	fb.running = []map[string]any{{"model": "planner", "state": "ready", "proxy": ""}}
	fb.status = map[string]any{"model": "real-planner", "active_requests": float64(0),
		"transport":     map[string]any{"status_stale": false},
		"chat_template": map[string]any{"later_system": "unsupported"}}
	fb.catalog = map[string]any{"data": []any{fakeSplashModel()}}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fb.mu.Lock()
		fb.requests = append(fb.requests, fakeRequest{path: r.URL.Path,
			auth: r.Header.Get("Authorization") != ""})
		fb.mu.Unlock()
		path := r.URL.Path
		switch {
		case path == "/running":
			fb.mu.Lock()
			defer fb.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"running": fb.running})
		case path == "/upstream/planner/ready":
			writeJSON(w, http.StatusOK, map[string]any{"status": "ready"})
		case path == "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, fb.chatBody)
		default:
			http.NotFound(w, r)
		}
	})
	fb.server = httptest.NewServer(mux)
	t.Cleanup(fb.server.Close)
	upstreamMux := http.NewServeMux()
	upstreamMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fb.mu.Lock()
		fb.requests = append(fb.requests, fakeRequest{path: r.URL.Path,
			auth: r.Header.Get("Authorization") != ""})
		fb.mu.Unlock()
		switch r.URL.Path {
		case "/ready":
			fb.mu.Lock()
			defer fb.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"status": fb.readyStatus})
		case "/status":
			// Marshal under the fixture lock: tests mutate the status map
			// concurrently (work-appears-after-admission scenarios).
			fb.mu.Lock()
			delay := fb.statusDelay
			trailer := fb.statusTrailer
			data, _ := json.Marshal(fb.status)
			fb.mu.Unlock()
			if delay > 0 {
				time.Sleep(delay)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			if trailer != "" {
				_, _ = io.WriteString(w, trailer)
			}
		case "/v1/models":
			fb.mu.Lock()
			defer fb.mu.Unlock()
			writeJSON(w, http.StatusOK, fb.catalog)
		default:
			http.NotFound(w, r)
		}
	})
	fb.upstream = httptest.NewServer(upstreamMux)
	t.Cleanup(fb.upstream.Close)
	return fb
}

func fakeSplashModel() map[string]any {
	return map[string]any{
		"id": "real-planner", "owned_by": "splash", "context_length": 65536,
		"input_modalities": []string{"text"},
		"reasoning":        map[string]any{"thinks": nil, "efforts": []string{}, "default": nil},
	}
}

func (fb *fakeBackend) authedCount(path string) int {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	n := 0
	for _, r := range fb.requests {
		if r.path == path && r.auth {
			n++
		}
	}
	return n
}

func (fb *fakeBackend) unauthedPaths() []string {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	out := []string{}
	for _, r := range fb.requests {
		if !r.auth {
			out = append(out, r.path)
		}
	}
	return out
}

func TestBackendStartStopOwnsAndReapsProcess(t *testing.T) {
	dir := t.TempDir()
	b := NewBackend(testConfig(t))
	b.RuntimeDir = dir
	// Launch seam: re-exec this test binary as the owned child (no shell).
	b.launch = func(_ context.Context, _ []string, env []string) (*exec.Cmd, error) {
		cmd := exec.Command(os.Args[0], "-test.run=TestHelperProcess", "--", "sleep")
		cmd.Env = env
		return cmd, nil
	}
	b.readyProbe = func(context.Context, string) error { return nil } // helper has no HTTP surface
	ctx := context.Background()
	if err := b.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if b.proc == nil || b.proc.Process == nil {
		t.Fatal("Start() did not record an owned process")
	}
	pid := b.proc.Process.Pid
	if err := b.Stop(ctx); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if processAlive(pid) {
		t.Fatalf("owned process %d still alive after Stop()", pid)
	}
	// Double stop is a clean no-op, not an error.
	if err := b.Stop(ctx); err != nil {
		t.Fatalf("second Stop() error = %v", err)
	}
}

func TestBackendEnvIsAllowlisted(t *testing.T) {
	t.Setenv("SOME_CLOUD_CREDS", "leak-me")
	t.Setenv("PATH", "/usr/bin:/bin")
	dir := t.TempDir()
	b := NewBackend(testConfig(t))
	b.RuntimeDir = dir
	var gotEnv []string
	b.launch = func(_ context.Context, _ []string, env []string) (*exec.Cmd, error) {
		gotEnv = env
		cmd := exec.Command(os.Args[0], "-test.run=TestHelperProcess", "--", "sleep")
		cmd.Env = env
		return cmd, nil
	}
	b.readyProbe = func(context.Context, string) error { return nil }
	if err := b.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer b.Stop(context.Background())
	joined := strings.Join(gotEnv, "\n")
	if strings.Contains(joined, "leak-me") {
		t.Fatal("child environment inherited ambient credentials")
	}
	if !strings.Contains(joined, "SPLASH_MAN_UPSTREAM_KEY=") {
		t.Fatalf("child env missing manager upstream credential macro: %v", gotEnv)
	}
	if !strings.Contains(joined, "PATH=") {
		t.Fatalf("child env missing PATH: %v", gotEnv)
	}
	if !strings.Contains(joined, "HOME="+dir) {
		t.Fatalf("child HOME not the private runtime dir: %v", gotEnv)
	}
}

func TestProxyChatPassesThroughSSEAndPropagatesCancellation(t *testing.T) {
	fb := newFakeBackend(t)
	b := &Backend{origin: fb.server.URL, token: fb.token, client: loopbackClient()}
	var buf bytes.Buffer
	err := b.ProxyChat(context.Background(), []byte(`{"model":"planner"}`), &buf)
	if err != nil {
		t.Fatalf("ProxyChat() error = %v", err)
	}
	if buf.String() != fb.chatBody {
		t.Fatalf("ProxyChat body mismatch:\n got %q\nwant %q", buf.String(), fb.chatBody)
	}
	if fb.authedCount("/v1/chat/completions") != 1 {
		t.Fatalf("expected one authenticated chat request, got %d", fb.authedCount("/v1/chat/completions"))
	}
	// Cancellation: the upstream handler must observe client disconnect.
	disconnected := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "data: {\"partial\":true}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
		close(disconnected)
	}))
	defer slow.Close()
	b2 := &Backend{origin: slow.URL, token: "t", client: loopbackClient()}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	err = b2.ProxyChat(ctx, []byte("{}"), io.Discard)
	if err == nil {
		t.Fatal("ProxyChat() returned nil after cancellation")
	}
	select {
	case <-disconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream did not observe cancellation within 5s")
	}
}

func TestProxyChatRejectsRedirects(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer srv.Close()
	b := &Backend{origin: srv.URL, token: "t", client: loopbackClient()}
	err := b.ProxyChat(context.Background(), []byte("{}"), io.Discard)
	if err == nil {
		t.Fatal("ProxyChat() followed a redirect")
	}
	if hits != 1 {
		t.Fatalf("redirect target hit %d times, want 1", hits)
	}
}

func TestVerifyReadyModelRequiresExactIdentity(t *testing.T) {
	fb := newFakeBackend(t)
	// The expanded proxy target from /running points at the passive upstream.
	fb.mu.Lock()
	fb.running[0]["proxy"] = fb.upstream.URL
	fb.mu.Unlock()
	b := &Backend{origin: fb.server.URL, token: fb.token, client: loopbackClient()}
	vm, err := b.VerifyReadyModel(context.Background(), "planner", "real-planner")
	if err != nil {
		t.Fatalf("VerifyReadyModel() error = %v", err)
	}
	if vm.SplashModelID != "real-planner" {
		t.Fatalf("verified splash id = %q", vm.SplashModelID)
	}
	if vm.ActiveRequests != 0 {
		t.Fatalf("active requests = %d", vm.ActiveRequests)
	}
	// Passive observations must NOT carry the llama-swap credential and must
	// never use tagged /upstream/<id>/ routes (those can trigger loads).
	unauthed := fb.unauthedPaths()
	for _, want := range []string{"/ready", "/status", "/v1/models"} {
		found := false
		for _, p := range unauthed {
			if p == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing unauthenticated passive observation %q in %v", want, unauthed)
		}
	}
	for _, p := range fb.allPaths() {
		if strings.HasPrefix(p, "/upstream/") {
			t.Fatalf("verification used tagged llama-swap route %q", p)
		}
	}
	// Wrong expected Splash ID must fail closed.
	if _, err := b.VerifyReadyModel(context.Background(), "planner", "wrong-id"); err == nil {
		t.Fatal("VerifyReadyModel() accepted a wrong Splash ID")
	}
	// Wrong owner in the catalog must fail closed.
	fb.mu.Lock()
	fb.catalog = map[string]any{"data": []any{
		map[string]any{"id": "real-planner", "owned_by": "llama-swap"}}}
	fb.mu.Unlock()
	if _, err := b.VerifyReadyModel(context.Background(), "planner", "real-planner"); err == nil {
		t.Fatal("VerifyReadyModel() accepted a non-splash owner")
	}
	// Missing running entry must fail closed.
	fb.mu.Lock()
	fb.running = nil
	fb.mu.Unlock()
	if _, err := b.VerifyReadyModel(context.Background(), "planner", "real-planner"); err == nil {
		t.Fatal("VerifyReadyModel() claimed readiness with nothing running")
	}
}

func TestVerifyReadyModelRequiresSplash192Capabilities(t *testing.T) {
	fb := newFakeBackend(t)
	b := &Backend{origin: fb.server.URL, token: fb.token, client: loopbackClient()}
	for _, tc := range []struct {
		name, field string
		value       any
	}{
		{"missing context", "context_length", nil}, {"zero context", "context_length", 0},
		{"missing input", "input_modalities", nil}, {"empty input", "input_modalities", []string{}},
		{"no text", "input_modalities", []string{"image"}},
		{"null input entry", "input_modalities", []any{"text", nil}},
		{"missing reasoning", "reasoning", nil}, {"legacy bool reasoning", "reasoning", false},
		{"incomplete reasoning", "reasoning", map[string]any{"efforts": []string{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := fakeSplashModel()
			if tc.value == nil {
				delete(model, tc.field)
			} else {
				model[tc.field] = tc.value
			}
			fb.mu.Lock()
			fb.running[0]["proxy"] = fb.upstream.URL
			fb.catalog["data"] = []any{model}
			fb.mu.Unlock()
			if _, err := b.VerifyReadyModel(context.Background(), "planner", "real-planner"); err == nil {
				t.Fatal("accepted unusable Splash capabilities")
			}
		})
	}
}

func (fb *fakeBackend) allPaths() []string {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	out := make([]string, 0, len(fb.requests))
	for _, r := range fb.requests {
		out = append(out, r.path)
	}
	return out
}

func TestReadCappedRejectsOversize(t *testing.T) {
	for _, body := range []string{"abcd", "abcde"} {
		got, err := readCapped(strings.NewReader(body), 4)
		if len(body) == 4 && (err != nil || string(got) != body) {
			t.Fatalf("exact-limit body rejected: %q, %v", got, err)
		}
		if len(body) > 4 && err == nil {
			t.Fatalf("oversize body accepted as %q", got)
		}
	}
}

func TestNativeDrainRequiresCompleteRunningArray(t *testing.T) {
	const idle = `{"running":[]}`
	for _, tc := range []struct{ name, body string }{
		{"missing", `{}`}, {"null", `{"running":null}`},
		{"object", `{"running":{}}`},
		{"oversize", idle + strings.Repeat(" ", maxErrorBody-len(idle)) + "!"},
		{"empty array", idle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			b := &Backend{origin: srv.URL, client: loopbackClient()}
			want := tc.name == "empty array"
			if idle, known := b.NativeDrainState(context.Background()); idle != want || known != want {
				t.Fatalf("drain observation = (%t, %t), want (%t, %t)", idle, known, want, want)
			}
		})
	}
}

func TestNativeDrainRequiresFreshStatus(t *testing.T) {
	fb := newFakeBackend(t)
	b := &Backend{origin: fb.server.URL, token: fb.token, client: loopbackClient()}
	for _, tc := range []struct{ name, transport string }{
		{"stale", `{"status_stale":true}`}, {"missing flag", `{}`},
		{"null flag", `{"status_stale":null}`}, {"quoted flag", `{"status_stale":"false"}`},
		{"fresh", `{"status_stale":false}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb.mu.Lock()
			fb.running[0]["proxy"] = fb.upstream.URL
			fb.status["transport"] = json.RawMessage(tc.transport)
			fb.mu.Unlock()
			want := tc.name == "fresh"
			if idle, known := b.NativeDrainState(context.Background()); idle != want || known != want {
				t.Fatalf("drain observation = (%t, %t), want (%t, %t)", idle, known, want, want)
			}
		})
	}
}

func rawDrainBackend(t *testing.T, runningTmpl, status string) *Backend {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/status" {
			_, _ = io.WriteString(w, status)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(upstream.Close)
	running := strings.ReplaceAll(runningTmpl, "%PROXY%", upstream.URL)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/running" {
			_, _ = io.WriteString(w, running)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(origin.Close)
	return &Backend{origin: origin.URL, client: loopbackClient()}
}

func TestNativeDrainStateRejectsDuplicateKeys(t *testing.T) {
	one := `{"running":[{"model":"planner","state":"ready","proxy":"%PROXY%"}]}`
	idle := `{"active_requests":0,"transport":{"status_stale":false}}`
	cases := map[string]struct{ running, status string }{
		"duplicate active_requests idle-then-busy": {one, `{"active_requests":0,"active_requests":1,"transport":{"status_stale":false}}`},
		"duplicate active_requests busy-then-idle": {one, `{"active_requests":1,"active_requests":0,"transport":{"status_stale":false}}`},
		"duplicate status_stale fresh-then-stale":  {one, `{"active_requests":0,"transport":{"status_stale":false,"status_stale":true}}`},
		"duplicate status_stale stale-then-fresh":  {one, `{"active_requests":0,"transport":{"status_stale":true,"status_stale":false}}`},
		"duplicate nested unrelated":               {one, `{"active_requests":0,"transport":{"status_stale":false},"extra":{"a":1,"a":2}}`},
		"duplicate running top-level":              {`{"running":[],"running":[{"model":"planner","state":"ready","proxy":"%PROXY%"}]}`, idle},
		"duplicate running entry proxy":            {`{"running":[{"model":"planner","state":"ready","proxy":"","proxy":"%PROXY%"}]}`, idle},
		"duplicate running entry model":            {`{"running":[{"model":"planner","model":"other","state":"ready","proxy":"%PROXY%"}]}`, idle},
		"duplicate status top-level":               {one, `{"active_requests":0,"transport":{"status_stale":false},"active_requests":0}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			b := rawDrainBackend(t, tc.running, tc.status)
			if idle, known := b.NativeDrainState(context.Background()); known {
				t.Fatalf("NativeDrainState() = (%v,%v), want known=false for duplicate keys", idle, known)
			}
		})
	}
}

func TestRunningRejectsCaseVariantKeys(t *testing.T) {
	cases := map[string]string{
		"capital top-level":        `{"Running":[]}`,
		"mixed top-level override": `{"running":[],"Running":[{"model":"x","state":"ready","proxy":"","cmd":""}]}`,
		"entry capital proxy":      `{"running":[{"model":"m","state":"ready","Proxy":"http://127.0.0.1:1"}]}`,
		"entry mixed proxy":        `{"running":[{"model":"m","state":"ready","proxy":"","Proxy":"http://127.0.0.1:1"}]}`,
		"entry non-string model":   `{"running":[{"model":1,"state":"ready","proxy":"","cmd":""}]}`,
		"entry long-s state":       `{"running":[{"model":"m","ſtate":"ready","proxy":"","cmd":""}]}`,
		"entry long-s top-level":   `{"ſtate":[]}`,
		"canonical":                `{"running":[{"model":"m","state":"ready","proxy":"http://127.0.0.1:9","cmd":"x"}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }))
			defer srv.Close()
			b := &Backend{origin: srv.URL, client: loopbackClient()}
			entries, err := b.Running(context.Background())
			if name == "canonical" {
				if err != nil || len(entries) != 1 || entries[0].Proxy != "http://127.0.0.1:9" {
					t.Fatalf("canonical = %+v err=%v", entries, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Running() accepted case-variant %s", body)
			}
		})
	}
}

func TestWarmReadyUsesTaggedRouteAndAuth(t *testing.T) {
	fb := newFakeBackend(t)
	b := &Backend{origin: fb.server.URL, token: fb.token, client: loopbackClient()}
	if err := b.WarmModel(context.Background(), "planner"); err != nil {
		t.Fatalf("WarmModel() error = %v", err)
	}
	if fb.authedCount("/upstream/planner/ready") != 1 {
		t.Fatal("WarmModel() did not hit the tagged ready route with auth")
	}
}

func writeFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "llama-swap.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func processAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}
