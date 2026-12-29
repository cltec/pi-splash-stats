package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// --- helpers -------------------------------------------------------------

// attachFakeBackend wires a service to the in-process fake backend surface so
// unit tests never need the real llama-swap binary on PATH.
func attachFakeBackend(t *testing.T, s *Service) *fakeBackend {
	t.Helper()
	fb := newFakeBackend(t)
	fb.mu.Lock()
	fb.running[0]["proxy"] = fb.upstream.URL
	fb.mu.Unlock()
	s.backendOverride = &Backend{origin: fb.server.URL, token: fb.token, client: loopbackClient()}
	return fb
}

func newTestService(t *testing.T, cfg *Config) *Service {
	t.Helper()
	s := NewService(cfg)
	s.Dir = t.TempDir()
	s.DrainTimeout = 2 * time.Second
	s.StartTimeout = 2 * time.Second
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	return s
}

func testCfgModels() *Config {
	return &Config{
		HealthCheckTimeout: 15,
		Models: []ModelEntry{
			{ID: "planner", Cmd: "stub-planner", CheckEndpoint: "/ready", SplashModelID: "real-planner"},
			{ID: "implementer", Cmd: "stub-implementer", CheckEndpoint: "/ready", SplashModelID: "real-implementer"},
		},
	}
}

func TestServiceHelloIsCredentialFree(t *testing.T) {
	s := newTestService(t, testCfgModels())
	attachFakeBackend(t, s)
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	origin := s.Origin()
	// hello requires no credentials and leaks nothing else.
	resp, err := http.Get(origin + "/manager/v1/hello")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("hello status = %d", resp.StatusCode)
	}
	var hello struct {
		Schema     int    `json:"schema"`
		InstanceID string `json:"instanceId"`
	}
	body, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(body, &hello); err != nil {
		t.Fatalf("hello body %s: %v", body, err)
	}
	if hello.Schema != DescriptorSchema || hello.InstanceID != s.InstanceID() {
		t.Fatalf("hello = %s", body)
	}
	if strings.Contains(string(body), s.Token()) {
		t.Fatal("hello leaked the service token")
	}
	// Even bogus credentials are accepted-and-ignored for hello (it receives
	// none): sending creds must never grant more than identity.
	req, _ := http.NewRequest("GET", origin+"/manager/v1/hello", nil)
	req.Header.Set("Authorization", "Bearer wrong-token")
	resp2, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Fatalf("hello with bogus creds status = %d", resp2.StatusCode)
	}
}

type recordingWriter struct {
	http.ResponseWriter
	stopped        *atomic.Bool
	stoppedAtWrite *atomic.Bool
	wrote          *atomic.Bool
	seen           *atomic.Bool
	mu             sync.Mutex
	events         []string
}

func (w *recordingWriter) sample(event string) {
	if w.seen.CompareAndSwap(false, true) {
		w.stoppedAtWrite.Store(w.stopped.Load())
	}
	w.wrote.Store(true)
	w.mu.Lock()
	w.events = append(w.events, event)
	w.mu.Unlock()
}

func (w *recordingWriter) WriteHeader(code int) {
	w.sample("header")
	w.ResponseWriter.WriteHeader(code)
}

func (w *recordingWriter) Write(p []byte) (int, error) {
	w.sample("write")
	return w.ResponseWriter.Write(p)
}

func (w *recordingWriter) Flush() {
	w.sample("flush")
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func TestStopHandlerNotifiesOnlyAfterResponse(t *testing.T) {
	s := newTestService(t, testCfgModels())
	var stopped, wrote, seen, stoppedAtWrite atomic.Bool
	notified := make(chan struct{})
	var once sync.Once
	s.SetOnStopped(func() { stopped.Store(true); once.Do(func() { close(notified) }) })
	rw := &recordingWriter{ResponseWriter: nil, stopped: &stopped, stoppedAtWrite: &stoppedAtWrite, wrote: &wrote, seen: &seen}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw.ResponseWriter = w
		s.handler().ServeHTTP(rw, r)
	})
	srv := httptest.NewServer(h)
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/manager/v1/stop", nil)
	req.Header.Set("Authorization", "Bearer "+s.Token())
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("stop request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("stop status = %d, want 200", resp.StatusCode)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read stop body: %v", err)
	}
	select {
	case <-notified:
	case <-time.After(2 * time.Second):
		t.Fatal("onStopped not fired after stop response")
	}
	if !wrote.Load() || seen.Load() && stoppedAtWrite.Load() {
		t.Fatalf("response not written before notification (wrote=%v stoppedAtWrite=%v)", wrote.Load(), stoppedAtWrite.Load())
	}
	rw.mu.Lock()
	events := append([]string(nil), rw.events...)
	rw.mu.Unlock()
	idx := func(e string) int {
		for i, v := range events {
			if v == e {
				return i
			}
		}
		return -1
	}
	if idx("write") < 0 || idx("flush") < 0 || idx("flush") < idx("write") || events[len(events)-1] != "flush" {
		t.Fatalf("response order events=%v, want write before flush as last event", events)
	}
}

func TestStopResponseFullyFramedBeforeStoppedSignal(t *testing.T) {
	s := newTestService(t, testCfgModels())
	var stopped atomic.Bool
	notified := make(chan struct{})
	var once sync.Once
	s.SetOnStopped(func() { stopped.Store(true); once.Do(func() { close(notified) }) })
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/manager/v1/stop", nil)
	req.Header.Set("Authorization", "Bearer "+s.Token())
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("stop body read: %v", err)
	}
	if resp.ContentLength < 0 || int(resp.ContentLength) != len(body) {
		t.Fatalf("Content-Length %d != body %d", resp.ContentLength, len(body))
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil || doc["phase"] != "stopped" {
		t.Fatalf("stop ack body=%s err=%v", body, err)
	}
	select {
	case <-notified:
	case <-time.After(2 * time.Second):
		t.Fatal("onStopped not fired after full ack read")
	}
}

func TestServiceStateRequiresAuthAndIsMonotonic(t *testing.T) {
	s := newTestService(t, testCfgModels())
	attachFakeBackend(t, s)
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	origin := s.Origin()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect }}
	// Unauthenticated -> 401 OpenAI-shaped error, no state leak.
	resp, err := client.Get(origin + "/manager/v1/state")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("unauthenticated state status = %d body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), `"code"`) {
		t.Fatalf("error body not OpenAI-shaped: %s", body)
	}
	// Wrong token -> 401.
	req, _ := http.NewRequest("GET", origin+"/manager/v1/state", nil)
	req.Header.Set("Authorization", "Bearer nope")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("wrong-token state status = %d", resp.StatusCode)
	}
	// Correct token -> state with protocol fields.
	st := s.fetchState(t)
	if st.Schema != 1 {
		t.Fatalf("state schema = %d", st.Schema)
	}
	first := st.Revision
	if st.Phase == "" || st.Models == nil {
		t.Fatalf("state missing phase/models: %+v", st)
	}
	if st.Operation != nil {
		t.Fatalf("operation should be null until used: %+v", st.Operation)
	}
	for _, m := range st.Models {
		if m.Verified != nil {
			t.Fatalf("verified must be null before any verification: %+v", m)
		}
	}
	// Revision is monotonic across mutations.
	s.noteGatewayActivity()
	second := s.fetchState(t)
	if second.Revision <= first {
		t.Fatalf("revision did not advance: %d -> %d", first, second.Revision)
	}
}

func (s *Service) fetchState(t *testing.T) StateResponse {
	t.Helper()
	req, _ := http.NewRequest("GET", s.Origin()+"/manager/v1/state", nil)
	req.Header.Set("Authorization", "Bearer "+s.Token())
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("state status = %d", resp.StatusCode)
	}
	var st StateResponse
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

// validChatFingerprint bootstraps readiness through the authenticated internal
// endpoint and returns the manager-proven fingerprint of the ready model — the
// real capability value from the manager state document, never a placeholder.
func validChatFingerprint(t *testing.T, s *Service, modelID string) string {
	t.Helper()
	req, _ := http.NewRequest("POST", s.Origin()+"/manager/v1/ensure_ready",
		strings.NewReader(`{"modelId":"`+modelID+`"}`))
	req.Header.Set("Authorization", "Bearer "+s.Token())
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("ensure_ready status = %d %s", resp.StatusCode, data)
	}
	st := s.fetchState(t)
	for _, m := range st.Models {
		if m.ID == modelID && m.Phase == "ready" && m.Verified != nil && m.Verified.Fingerprint != "" {
			return m.Verified.Fingerprint
		}
	}
	t.Fatalf("no verified fingerprint for model %q in the state document", modelID)
	return ""
}

func TestServiceRevalidatesReadyModelWithoutWarming(t *testing.T) {
	s := NewService(testCfgModels())
	fb := attachFakeBackend(t, s)
	s.backend = s.backendOverride
	s.running = true
	s.phase = PhaseReady
	const warm = "/upstream/planner/ready"
	var forwarded int
	s.chatOverride = func(_ context.Context, _ []byte, w io.Writer) error {
		forwarded++
		_, err := io.WriteString(w, "data: [DONE]\n\n")
		return err
	}
	h := s.handler()
	post := func(path, body, fingerprint string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+s.Token())
		r.Header.Set("X-Splash-Man-Model-Fingerprint", fingerprint)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	ensure := func(id string) *httptest.ResponseRecorder {
		return post("/manager/v1/ensure_ready", `{"modelId":`+jsonQuote(id)+`}`, "")
	}
	chat := func(id, fp string) *httptest.ResponseRecorder {
		return post("/v1/chat/completions", `{"model":`+jsonQuote(id)+`}`, fp)
	}
	if w := ensure("planner"); w.Code != http.StatusOK {
		t.Fatalf("initial warm = %d %s", w.Code, w.Body)
	}
	v := s.StateSnapshot().Models[0].Verified
	if v == nil || v.ContextWindow != 65536 || v.Fingerprint == "" {
		t.Fatalf("initial verification did not publish actual capabilities: %+v", v)
	}
	if w := ensure(""); w.Code != http.StatusOK || fb.authedCount(warm) != 1 {
		t.Fatalf("default reuse = %d, tagged warms = %d", w.Code, fb.authedCount(warm))
	}
	if w := chat("planner", v.Fingerprint); w.Code != http.StatusOK || forwarded != 1 {
		t.Fatalf("verified chat = %d, forwarded = %d", w.Code, forwarded)
	}
	for _, tc := range []struct {
		name   string
		change func(map[string]any)
	}{
		{"not running", func(_ map[string]any) { fb.running[0]["state"] = "stopping" }},
		{"not ready", func(_ map[string]any) { fb.readyStatus = "unavailable" }},
		{"wrong identity", func(_ map[string]any) { fb.status["model"] = "wrong" }},
		{"wrong owner", func(model map[string]any) { model["owned_by"] = "foreign" }},
		{"changed context", func(model map[string]any) { model["context_length"] = 32768 }},
		{"changed template", func(_ map[string]any) { fb.status["chat_template"] = map[string]any{"later_system": "patched"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb.mu.Lock()
			model := fakeSplashModel()
			fb.running[0]["state"] = "ready"
			fb.readyStatus = "ready"
			fb.status["model"] = "real-planner"
			fb.status["chat_template"] = map[string]any{"later_system": "unsupported"}
			tc.change(model)
			fb.catalog["data"] = []any{model}
			fb.mu.Unlock()
			if w := ensure("planner"); w.Code != http.StatusServiceUnavailable {
				t.Errorf("reuse = %d %s", w.Code, w.Body)
			}
			if w := chat("planner", v.Fingerprint); w.Code != http.StatusServiceUnavailable {
				t.Errorf("chat = %d %s", w.Code, w.Body)
			}
			if w := ensure("implementer"); w.Code == http.StatusOK || fb.authedCount("/upstream/implementer/ready") != 0 {
				t.Error("failed verification allowed an implicit switch")
			}
			if warms := fb.authedCount(warm); warms != 1 || forwarded != 1 {
				t.Errorf("revalidation performed work: tagged warms=%d, forwarded=%d", warms, forwarded)
			}
		})
	}
}

// TestServiceChatRejectsMissingOrMismatchedFingerprintHeader proves the
// managed fingerprint gate: a request without the header, or with one that does
// not match the manager-proven capability fingerprint, is rejected before any
// backend work; only the exact match is admitted.
func TestServiceChatRejectsMissingOrMismatchedFingerprintHeader(t *testing.T) {
	s := newTestService(t, testCfgModels())
	attachFakeBackend(t, s)
	var forwarded int64
	s.chatOverride = func(_ context.Context, _ []byte, w io.Writer) error {
		atomic.AddInt64(&forwarded, 1)
		_, err := io.WriteString(w, "data: [DONE]\n\n")
		return err
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	valid := validChatFingerprint(t, s, "planner")
	post := func(fingerprint string) (int, string) {
		req, _ := http.NewRequest("POST", s.Origin()+"/v1/chat/completions",
			strings.NewReader(`{"model":"planner","stream":true}`))
		req.Header.Set("Authorization", "Bearer "+s.Token())
		if fingerprint != "" {
			req.Header.Set("X-Splash-Man-Model-Fingerprint", fingerprint)
		}
		resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect }}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(data)
	}
	// Missing header -> rejected before the backend sees anything.
	code, body := post("")
	if code != 403 || !strings.Contains(body, "model_fingerprint_mismatch") {
		t.Fatalf("missing-fingerprint chat = %d %s", code, body)
	}
	// Mismatching header -> rejected the same way; no secret leaks into the error.
	code, body = post("not-the-verified-fingerprint")
	if code != 403 || !strings.Contains(body, "model_fingerprint_mismatch") {
		t.Fatalf("mismatched-fingerprint chat = %d %s", code, body)
	}
	if strings.Contains(body, s.Token()) {
		t.Fatal("error response leaked the bearer token")
	}
	if atomic.LoadInt64(&forwarded) != 0 {
		t.Fatalf("backend received %d forwarded requests despite rejection", atomic.LoadInt64(&forwarded))
	}
	// Exact match -> admitted and forwarded byte-for-byte.
	code, body = post(valid)
	if code != 200 || body != "data: [DONE]\n\n" {
		t.Fatalf("valid-fingerprint chat = %d %s", code, body)
	}
	if atomic.LoadInt64(&forwarded) != 1 {
		t.Fatalf("forwarded count after valid request = %d", atomic.LoadInt64(&forwarded))
	}
}

func TestServiceChatAdmissionWrongModelAndBusy(t *testing.T) {
	s := newTestService(t, testCfgModels())
	attachFakeBackend(t, s)
	var forwarded []byte
	s.chatOverride = func(_ context.Context, payload []byte, w io.Writer) error {
		forwarded = payload
		io.WriteString(w, "data: {\"prompt_progress\":{\"loaded\":1,\"total\":1}}\n\ndata: [DONE]\n\n")
		return nil
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	origin := s.Origin()
	fingerprint := validChatFingerprint(t, s, "planner")
	post := func(body string, auth string) (int, string, http.Header) {
		req, _ := http.NewRequest("POST", origin+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("X-Splash-Man-Model-Fingerprint", fingerprint)
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect }}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(data), resp.Header
	}
	// Unauthenticated inference -> 401.
	code, body, _ := post(`{"model":"planner"}`, "")
	if code != 401 {
		t.Fatalf("unauthenticated chat status = %d %s", code, body)
	}
	// Unknown model -> OpenAI-shaped 404-style error.
	code, body, _ = post(`{"model":"not-configured"}`, s.Token())
	if code != 404 || !strings.Contains(body, "model_not_found") {
		t.Fatalf("unknown model chat = %d %s", code, body)
	}
	// Known model streams through byte-for-byte.
	code, body, _ = post(`{"model":"planner","stream":true}`, s.Token())
	if code != 200 || body != "data: {\"prompt_progress\":{\"loaded\":1,\"total\":1}}\n\ndata: [DONE]\n\n" {
		t.Fatalf("chat passthrough = %d %q", code, body)
	}
	if !strings.Contains(string(forwarded), "\"planner\"") {
		t.Fatalf("forwarded payload missing model: %s", forwarded)
	}
}

// TestServiceChatSSEFlushesSmallFramesBeforeEOF verifies that a small SSE
// frame becomes client-visible through the real HTTP service while the
// upstream stream is still held open before EOF. The Go server buffers writes
// below its flush threshold, so without an explicit flush on the SSE path a
// progress frame stays invisible until the stream ends — exactly the state
// where a TUI spinner cannot show intermediate progress.
func TestServiceChatSSEFlushesSmallFramesBeforeEOF(t *testing.T) {
	s := newTestService(t, testCfgModels())
	attachFakeBackend(t, s)

	// One small frame, far below any server write-buffer size.
	firstFrame := "data: {\"prompt_progress\":{\"loaded\":1,\"total\":3}}\n\n"
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock) // never leave the handler goroutine stuck

	s.chatOverride = func(ctx context.Context, _ []byte, w io.Writer) error {
		if _, err := io.WriteString(w, firstFrame); err != nil {
			return err
		}
		// Hold the stream open before EOF: deterministic barrier, bounded deadline.
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return errors.New("SSE hold barrier deadline expired")
		}
		_, err := io.WriteString(w, "data: [DONE]\n\n")
		return err
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	fingerprint := validChatFingerprint(t, s, "planner")

	req, err := http.NewRequest("POST", s.Origin()+"/v1/chat/completions",
		strings.NewReader(`{"model":"planner","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+s.Token())
	req.Header.Set("X-Splash-Man-Model-Fingerprint", fingerprint)

	// Request + first-frame read run together in a goroutine: without server-
	// side flushing, neither headers nor the small frame leave the server
	// until the handler completes, so this pair blocks for the whole hold.
	type chatOutcome struct {
		resp    *http.Response
		data    []byte
		doErr   error
		readErr error
	}
	outcomes := make(chan chatOutcome, 1)
	var resp *http.Response
	go func() {
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect }}
		r, doErr := client.Do(req)
		if doErr != nil {
			outcomes <- chatOutcome{nil, nil, doErr, nil}
			return
		}
		buf := make([]byte, len(firstFrame))
		n, readErr := io.ReadFull(r.Body, buf)
		outcomes <- chatOutcome{r, buf[:n], nil, readErr}
	}()
	select {
	case out := <-outcomes:
		if out.doErr != nil {
			t.Fatalf("chat request failed: %v", out.doErr)
		}
		defer out.resp.Body.Close()
		if out.resp.StatusCode != http.StatusOK {
			t.Fatalf("chat status = %d", out.resp.StatusCode)
		}
		if out.readErr != nil {
			t.Fatalf("first SSE frame did not arrive while upstream held the stream: %v", out.readErr)
		}
		if string(out.data) != firstFrame {
			t.Fatalf("first SSE frame = %q, want %q", out.data, firstFrame)
		}
		resp = out.resp
	case <-time.After(2 * time.Second):
		t.Fatal("first SSE frame never became client-visible within 2s while upstream was held before EOF (server-side buffering)")
	}

	// Release the barrier; the remaining frames arrive and the stream ends.
	unblock()
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading rest of SSE stream: %v", err)
	}
	if !strings.Contains(string(rest), "data: [DONE]") {
		t.Fatalf("stream tail missing [DONE]: %q", rest)
	}
}

// TestServiceStopDrainsHeldStreams covers stream lifetime vs stop drain:
// a held stream keeps admission busy; stop waits (and declines on timeout),
// then succeeds once the stream closes.
func TestServiceStopDrainsHeldStreams(t *testing.T) {
	s := newTestService(t, testCfgModels())
	attachFakeBackend(t, s)
	release := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	s.chatOverride = func(ctx context.Context, _ []byte, _ io.Writer) error {
		once.Do(func() { close(started) })
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	fingerprint := validChatFingerprint(t, s, "planner")
	go func() {
		req, _ := http.NewRequest("POST", s.Origin()+"/v1/chat/completions",
			strings.NewReader(`{"model":"planner"}`))
		req.Header.Set("Authorization", "Bearer "+s.Token())
		req.Header.Set("X-Splash-Man-Model-Fingerprint", fingerprint)
		resp, err := (&http.Client{}).Do(req)
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	<-started
	// While a stream is held, state reports gateway work.
	st := s.fetchState(t)
	if st.GatewayInFlight < 1 {
		t.Fatalf("gatewayInFlight = %d while a stream is held", st.GatewayInFlight)
	}
	// Stop with a held stream must decline (drain timeout), not kill work.
	ctx := context.Background()
	err := s.Shutdown(ctx)
	if err == nil {
		t.Fatal("Shutdown() accepted a drain timeout with held work")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "drain") {
		t.Fatalf("shutdown error = %v", err)
	}
	// Admission reopens after a declined drain; the service still works.
	close(release)
	time.Sleep(100 * time.Millisecond)
	st = s.fetchState(t)
	if st.GatewayInFlight != 0 {
		t.Fatalf("gatewayInFlight = %d after stream close", st.GatewayInFlight)
	}
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown() after drain error = %v", err)
	}
	// After stop, the listener is gone and the descriptor is removed.
	if _, err := os.Stat(filepath.Join(s.Dir, DescriptorFileName)); !os.IsNotExist(err) {
		t.Fatalf("descriptor still present after stop: %v", err)
	}
}

func TestServiceOwnershipStaleDescriptorNeverSignalsPID(t *testing.T) {
	dir := t.TempDir()
	// A stale descriptor pointing at an unrelated live process (our helper).
	unrelated := spawnHelper(t, "sleep")
	defer func() { _ = unrelated.Kill(); _, _ = unrelated.Wait() }()
	stale := Descriptor{Schema: DescriptorSchema, InstanceID: "stale-instance",
		Origin: "http://127.0.0.1:1", Token: "stale-token", PID: unrelated.Pid}
	if err := PublishDescriptor(dir, stale); err != nil {
		t.Fatal(err)
	}
	s := NewService(testCfgModels())
	s.Dir = dir
	s.StartTimeout = 2 * time.Second
	attachFakeBackend(t, s)
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start() over stale descriptor error = %v", err)
	}
	defer func() { _ = s.Shutdown(context.Background()) }()
	// The unrelated process must still be alive: we never signal descriptor PIDs.
	if !processAlive(unrelated.Pid) {
		t.Fatal("unrelated process exited: the service signalled a descriptor PID")
	}
	// A fresh descriptor now identifies our live service.
	live, err := LoadDescriptor(dir)
	if err != nil {
		t.Fatal(err)
	}
	if live.InstanceID == "stale-instance" || live.InstanceID != s.InstanceID() {
		t.Fatalf("descriptor not replaced by live instance: %+v", live)
	}
	if live.Origin != s.Origin() || live.Token != s.Token() {
		t.Fatalf("descriptor does not match live service")
	}
}

func TestServiceForeignListenerRejectsCredentials(t *testing.T) {
	// A foreign server at the descriptor origin must receive NO credentials
	// and no inference; the service treats it as stale and starts its own.
	foreignAuthHits := 0
	foreign := newForeignServer(t, func(path string, auth string) {
		if auth != "" {
			foreignAuthHits++
		}
	})
	defer foreign.Close()
	dir := t.TempDir()
	stale := Descriptor{Schema: DescriptorSchema, InstanceID: "foreign",
		Origin: foreign.URL, Token: "foreign-token", PID: os.Getpid()}
	if err := PublishDescriptor(dir, stale); err != nil {
		t.Fatal(err)
	}
	s := NewService(testCfgModels())
	s.Dir = dir
	s.StartTimeout = 2 * time.Second
	attachFakeBackend(t, s)
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Shutdown(context.Background()) }()
	if foreignAuthHits != 0 {
		t.Fatalf("foreign listener received %d authenticated requests (must be zero: no creds forwarded)", foreignAuthHits)
	}
	live, err := LoadDescriptor(dir)
	if err != nil || live.InstanceID != s.InstanceID() {
		t.Fatalf("live descriptor missing after foreign takeover: %+v err=%v", live, err)
	}
}

func newForeignServer(t *testing.T, handler func(path, auth string)) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		handler(r.URL.Path, r.Header.Get("Authorization"))
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func helperCmd(mode string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=TestHelperProcess", "--", mode)
	cmd.Env = []string{"SPLASH_MAN_HELPER=1", "PATH=" + os.Getenv("PATH")}
	return cmd
}

func spawnHelper(t *testing.T, mode string) *os.Process {
	t.Helper()
	cmd := helperCmd(mode)
	cmd.Env = []string{"SPLASH_MAN_HELPER=1", "PATH=" + os.Getenv("PATH")}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Wait() })
	return cmd.Process
}

func TestServiceConfigMismatchAgainstRunningManager(t *testing.T) {
	p := writeFile(t, "captureBuffer: 0\nmodels:\n  planner:\n    cmd: stub-planner\n    metadata:\n      splash_model_id: real-planner\n")
	cfg, err := ParseConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	s := NewService(cfg)
	s.Dir = t.TempDir()
	s.StartTimeout = 2 * time.Second
	attachFakeBackend(t, s)
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	running := s.ConfigPath()
	if running == "" {
		t.Fatal("service did not record its resolved config path")
	}
	t.Setenv(ConfigPathEnv, filepath.Join(t.TempDir(), "other.yaml"))
	if _, err := ResolveConfigPath(running); !errors.Is(err, ErrConfigMismatch) {
		t.Fatalf("ResolveConfigPath accepted a mismatch while a manager runs: %v", err)
	}
	// Same path is fine.
	t.Setenv(ConfigPathEnv, running)
	if _, err := ResolveConfigPath(running); err != nil {
		t.Fatalf("matching invocation rejected: %v", err)
	}
}

func TestServiceMissingBinaryIsActionable(t *testing.T) {
	cfg := testCfgModels()
	cfg.Models[0].Cmd = "definitely-not-installed-binary --offline"
	s := NewService(cfg)
	s.Dir = t.TempDir()
	s.StartTimeout = time.Second
	s.startErr = fmt.Errorf("exec: \"definitely-not-installed-binary\": executable file not found in $PATH")
	err := s.Start(context.Background())
	if err == nil {
		t.Fatal("Start() accepted a missing backend binary")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "definitely-not-installed-binary") {
		t.Fatalf("error does not name the missing binary: %v", err)
	}
}

// --- CLI-level launcher contract ------------------------------------------

func TestBuildPiArgvPreservesUserArgsAndInjectsProviderOnlyWhenAbsent(t *testing.T) {
	user := []string{"--thinking", "off", "--model", "my-choice"}
	got := BuildPiArgv(user, "splash-manager", "planner")
	// User arguments survive verbatim and in order.
	if got[0] != "--thinking" || got[1] != "off" {
		t.Fatalf("user args reordered: %v", got)
	}
	// User-specified model wins; provider injected because absent.
	if !containsArg(got, "--model") || got[indexOf(got, "--model")+1] != "my-choice" {
		t.Fatalf("user model not preserved: %v", got)
	}
	if !containsArg(got, "--provider") || got[indexOf(got, "--provider")+1] != "splash-manager" {
		t.Fatalf("provider not injected: %v", got)
	}
	// No duplicate injection when the user already chose both.
	user2 := []string{"--provider", "other", "--model", "x"}
	got2 := BuildPiArgv(user2, "splash-manager", "planner")
	if countFlag(got2, "--provider") != 1 || countFlag(got2, "--model") != 1 {
		t.Fatalf("duplicate injection: %v", got2)
	}
	if got2[indexOf(got2, "--provider")+1] != "other" {
		t.Fatalf("user provider overwritten: %v", got2)
	}
}

func TestVerifiedCapabilitiesCarriesThinkingAndMidConvo(t *testing.T) {
	ready := "planner"
	st := StateResponse{ReadyModelID: &ready, Models: []ModelState{{ID: "planner", Verified: &VerifiedMetadata{
		ContextWindow: 65536, MaxTokens: 32768, Input: []string{"text"}, Reasoning: true,
		ThinkingLevelMap:               map[string]string{"off": "none", "low": "low", "high": "high"},
		SupportsMidConvoSystemMessages: true, Fingerprint: "fp-1"}}}}
	got := verifiedCapabilities(st)
	if got == nil {
		t.Fatal("capabilities nil")
	}
	if m, _ := got["thinkingLevelMap"].(map[string]string); m["high"] != "high" || m["off"] != "none" {
		t.Fatalf("thinkingLevelMap not carried: %v", got["thinkingLevelMap"])
	}
	if got["supportsMidConvoSystemMessages"] != true {
		t.Fatalf("mid-convo flag not carried: %v", got)
	}
	// Non-reasoning: no map emitted, flag carried verbatim.
	st.Models[0].Verified.Reasoning = false
	st.Models[0].Verified.ThinkingLevelMap = nil
	st.Models[0].Verified.SupportsMidConvoSystemMessages = false
	got = verifiedCapabilities(st)
	if _, ok := got["thinkingLevelMap"]; ok {
		t.Fatalf("non-reasoning map emitted: %v", got)
	}
	if got["supportsMidConvoSystemMessages"] != false {
		t.Fatalf("mid-convo false not carried: %v", got)
	}
}

func TestLaunchEnvCarriesSecretsChildOnly(t *testing.T) {
	d := Descriptor{Schema: 1, InstanceID: "inst-1", Origin: "http://127.0.0.1:1", Token: "tok-secret", PID: 5}
	env := LaunchEnv(d, "planner", true, []string{"PATH=/usr/bin"}, nil)
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "SPLASH_MAN_LAUNCH=") || !strings.Contains(joined, "inst-1") {
		t.Fatalf("launch descriptor env missing: %v", env)
	}
	if !strings.Contains(joined, "SPLASH_MAN_TOKEN=tok-secret") {
		t.Fatalf("bearer env missing: %v", env)
	}
	// The launch JSON must round-trip the protocol fields.
	for _, e := range env {
		if strings.HasPrefix(e, "SPLASH_MAN_LAUNCH=") {
			var got map[string]any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(e, "SPLASH_MAN_LAUNCH=")), &got); err != nil {
				t.Fatalf("launch JSON invalid: %v", err)
			}
			if got["schema"] != float64(1) || got["instanceId"] != "inst-1" ||
				got["origin"] != d.Origin || got["modelId"] != "planner" || got["verified"] != true {
				t.Fatalf("launch JSON fields: %v", got)
			}
		}
	}
	// Parent environment is untouched by construction (function is pure).
	if os.Getenv("SPLASH_MAN_TOKEN") != "" {
		t.Fatal("test hygiene: parent leaked token")
	}
}

func containsArg(args []string, flag string) bool { return countFlag(args, flag) >= 1 }

func countFlag(args []string, flag string) int {
	n := 0
	for _, a := range args {
		if a == flag {
			n++
		}
	}
	return n
}

func indexOf(args []string, flag string) int {
	for i, a := range args {
		if a == flag {
			return i
		}
	}
	return -1
}

// stubLlamaSwapSource is a minimal loopback stand-in for llama-swap so the
// process-lifecycle regression can boot a real owned daemon offline.
const stubLlamaSwapSource = `
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def _json(self, body):
        raw = body.encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        if self.path == "/running":
            self._json('{"running":[]}')
        else:
            self._json('{"data":[]}')

    def do_POST(self):
        self.rfile.read(int(self.headers.get("Content-Length", "0")))
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Content-Length", "0")
        self.end_headers()


addr = "127.0.0.1:0"
args = sys.argv[1:]
for i, a in enumerate(args):
    if a == "-listen" and i + 1 < len(args):
        addr = args[i + 1]
host, port = addr.rsplit(":", 1)
ThreadingHTTPServer((host, int(port)), Handler).serve_forever()
`

// TestAuthenticatedStopExitsOwnedServeProcess proves an authenticated stop
// exits the owned daemon process itself, not merely its listener.
func TestAuthenticatedStopExitsOwnedServeProcess(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent", "splash"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("python3 required for the stubbed llama-swap fixture: %v", err)
	}
	stub := filepath.Join(root, "stub-llama-swap.py")
	if err := os.WriteFile(stub, []byte(stubLlamaSwapSource), 0o600); err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(bin, "llama-swap")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec "+python+" "+stub+" \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(home, ".pi", "agent", "splash", "llama-swap.yaml")
	body := "captureBuffer: 0\nmodels:\n  planner:\n    cmd: python3 " + stub + " ${PORT}\n    checkEndpoint: /ready\n    metadata:\n      splash_model_id: real-planner\n"
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"SPLASH_MAN_HELPER=1",
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"HOME=" + home,
		"LANG=C.UTF-8",
	}
	cmd := exec.Command(os.Args[0], "-test.run=TestHelperProcess", "--", "serve-foreground")
	cmd.Env = env
	// Nil stdio routes child output to /dev/null WITHOUT creating pipes: the
	// daemon's own child (stub backend) would otherwise inherit the write end
	// and keep cmd.Wait blocked after the daemon exits.
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// exited is closed when cmd.Wait returns; close broadcasts to every
	// receiver, so the test body and the deferred cleanup can both observe
	// completion without one consuming the only signal the other waits on.
	// exitCode is written before close and read after receive, which orders
	// it race-free under -race.
	exited := make(chan struct{})
	var exitCode int
	go func() {
		err := cmd.Wait()
		code := 0
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ProcessState.ExitCode()
			} else {
				code = -1
			}
		}
		exitCode = code
		close(exited)
	}()
	defer func() {
		select {
		case <-exited:
		default:
			_ = cmd.Process.Kill()
			<-exited
		}
	}()
	// Wait for the owned daemon to publish its descriptor (bounded).
	descriptor := filepath.Join(home, ".pi", "agent", "splash", "descriptor.json")
	deadline := time.Now().Add(15 * time.Second)
	var d Descriptor
	found := false
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(descriptor); err == nil {
			if err := json.Unmarshal(raw, &d); err == nil && d.InstanceID != "" {
				found = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !found {
		t.Fatal("owned daemon never published a descriptor within 15s")
	}
	// Authenticated stop against the private descriptor.
	req, _ := http.NewRequest("POST", d.Origin+"/manager/v1/stop", nil)
	req.Header.Set("Authorization", "Bearer "+d.Token)
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect }}).Do(req)
	if err != nil {
		t.Fatalf("stop request failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("stop returned %d", resp.StatusCode)
	}
	select {
	case <-exited:
		if exitCode != 0 {
			t.Fatalf("owned daemon exited with %v after authenticated stop", exitCode)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("owned daemon process survived an authenticated stop")
	}
}

// TestConcurrentStartSingleManager proves two simultaneous public starts on
// one runtime directory yield exactly one live manager: the loser fails closed
// with ErrLiveManager and the winner's descriptor is never overwritten.
func TestConcurrentStartSingleManager(t *testing.T) {
	dir := t.TempDir()
	s1 := NewService(testCfgModels())
	s1.Dir = dir
	s1.StartTimeout = 2 * time.Second
	s2 := NewService(testCfgModels())
	s2.Dir = dir
	s2.StartTimeout = 2 * time.Second
	attachFakeBackend(t, s1)
	attachFakeBackend(t, s2)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s1.Shutdown(ctx)
		_ = s2.Shutdown(ctx)
	})

	type startResult struct {
		svc *Service
		err error
	}
	results := make(chan startResult, 2)
	go func() { results <- startResult{s1, s1.Start(context.Background())} }()
	go func() { results <- startResult{s2, s2.Start(context.Background())} }()

	wins, liveErrs := 0, 0
	var winner *Service
	for range 2 {
		r := <-results
		switch {
		case r.err == nil:
			wins++
			winner = r.svc
		case errors.Is(r.err, ErrLiveManager):
			liveErrs++
		default:
			t.Fatalf("unexpected concurrent-start error: %v", r.err)
		}
	}
	if wins != 1 || liveErrs != 1 {
		t.Fatalf("concurrent starts: wins=%d liveErrs=%d (want exactly one of each)", wins, liveErrs)
	}
	// The survivor keeps its own descriptor; nothing was overwritten or orphaned.
	d, err := LoadDescriptor(dir)
	if err != nil {
		t.Fatalf("descriptor after concurrent starts: %v", err)
	}
	if d.InstanceID != winner.InstanceID() {
		t.Fatalf("descriptor instance = %q, want winner %q", d.InstanceID, winner.InstanceID())
	}
	if !helloMatches(context.Background(), d.Origin, d.InstanceID) {
		t.Fatal("surviving manager does not answer hello with the descriptor identity")
	}
	if st := winner.fetchState(t); st.Phase != "ready" {
		t.Fatalf("surviving phase = %q, want ready", st.Phase)
	}
}

// TestStartDifferentConfigAgainstLiveManagerFailsClosed proves starting a
// manager with a different config against a live manager fails without
// touching the running instance (no descriptor overwrite, no silent reuse).
func TestStartDifferentConfigAgainstLiveManagerFailsClosed(t *testing.T) {
	dir := t.TempDir()
	s1 := NewService(testCfgModels())
	s1.Dir = dir
	s1.StartTimeout = 2 * time.Second
	attachFakeBackend(t, s1)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s1.Shutdown(ctx)
	})
	if err := s1.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	before, err := LoadDescriptor(dir)
	if err != nil {
		t.Fatal(err)
	}

	other := &Config{HealthCheckTimeout: 15, Models: []ModelEntry{
		{ID: "other", Cmd: "stub-other", CheckEndpoint: "/ready", SplashModelID: "real-other"},
	}}
	s2 := NewService(other)
	s2.Dir = dir
	s2.StartTimeout = 2 * time.Second
	attachFakeBackend(t, s2)
	err = s2.Start(context.Background())
	if err == nil {
		t.Fatal("a second manager with a different config started against a live manager")
	}
	if !errors.Is(err, ErrLiveManager) {
		t.Fatalf("second start error = %v, want ErrLiveManager", err)
	}
	// The live manager is untouched: same descriptor, still answering.
	after, err := LoadDescriptor(dir)
	if err != nil {
		t.Fatal(err)
	}
	if after.InstanceID != before.InstanceID {
		t.Fatalf("descriptor overwritten: %q -> %q", before.InstanceID, after.InstanceID)
	}
	if !helloMatches(context.Background(), after.Origin, after.InstanceID) {
		t.Fatal("live manager stopped answering after a rejected start")
	}
	if st := s1.fetchState(t); st.Phase != "ready" {
		t.Fatalf("live phase = %q, want ready", st.Phase)
	}
}

// setDraining flips the drain gate under the service lock: the test exercises
// the gate itself without waiting for a real Shutdown to reach it.
func setDraining(t *testing.T, s *Service, draining bool) {
	t.Helper()
	s.mu.Lock()
	s.draining = draining
	s.mu.Unlock()
}

// TestEnsureReadyAndChatRespectDrainGate proves warm-up is inside the drain
// gate: while draining, both the internal ensure_ready route and chat refuse
// with the retryable busy contract; once the gate reopens they work again.
func TestEnsureReadyAndChatRespectDrainGate(t *testing.T) {
	s := newTestService(t, testCfgModels())
	attachFakeBackend(t, s)
	s.chatOverride = func(_ context.Context, _ []byte, w io.Writer) error {
		_, err := io.WriteString(w, "data: [DONE]\n\n")
		return err
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	fingerprint := validChatFingerprint(t, s, "planner")
	post := func(path string, body string) (int, string) {
		req, _ := http.NewRequest("POST", s.Origin()+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+s.Token())
		req.Header.Set("X-Splash-Man-Model-Fingerprint", fingerprint)
		resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect }}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(data)
	}
	setDraining(t, s, true)
	defer setDraining(t, s, false)
	code, body := post("/manager/v1/ensure_ready", `{"modelId":"planner"}`)
	if code != 503 || !strings.Contains(body, "manager_busy") {
		t.Fatalf("ensure_ready while draining = %d %s", code, body)
	}
	code, body = post("/v1/chat/completions", `{"model":"planner","stream":true}`)
	if code != 503 || !strings.Contains(body, "manager_busy") {
		t.Fatalf("chat while draining = %d %s", code, body)
	}
	setDraining(t, s, false)
	code, _ = post("/v1/chat/completions", `{"model":"planner","stream":true}`)
	if code != 200 {
		t.Fatalf("chat after gate reopened = %d", code)
	}
}

// TestStopDeclinesWhenNativeEngineBusy proves stop consults a FRESH passive
// native observation, not the count captured at warm-up time: work appearing
// on the native engine after admission keeps the drain declined at its bound.
func TestStopDeclinesWhenNativeEngineBusy(t *testing.T) {
	s := newTestService(t, testCfgModels())
	fb := attachFakeBackend(t, s)
	s.chatOverride = func(_ context.Context, _ []byte, w io.Writer) error {
		_, err := io.WriteString(w, "data: [DONE]\n\n")
		return err
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.DrainTimeout = 300 * time.Millisecond
	// Warm up once (native count observed idle at that moment), then native
	// work appears afterwards.
	fingerprint := validChatFingerprint(t, s, "planner")
	req, _ := http.NewRequest("POST", s.Origin()+"/v1/chat/completions", strings.NewReader(`{"model":"planner","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+s.Token())
	req.Header.Set("X-Splash-Man-Model-Fingerprint", fingerprint)
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	fb.mu.Lock()
	fb.status["active_requests"] = float64(1)
	fb.mu.Unlock()
	t.Cleanup(func() {
		fb.mu.Lock()
		fb.status["active_requests"] = float64(0)
		fb.mu.Unlock()
	})
	err = s.Shutdown(context.Background())
	if err == nil {
		t.Fatal("Shutdown succeeded while the native engine reported active work")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "drain") {
		t.Fatalf("shutdown error = %v, want a drain decline", err)
	}
}

// TestStopDeclinesWhenNativeCountUnknown proves an unavailable native count
// is never treated as idle-forcing-stop: the drain declines at its bound.
func TestStopDeclinesWhenNativeCountUnknown(t *testing.T) {
	s := newTestService(t, testCfgModels())
	fb := attachFakeBackend(t, s)
	s.chatOverride = func(_ context.Context, _ []byte, w io.Writer) error {
		_, err := io.WriteString(w, "data: [DONE]\n\n")
		return err
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.DrainTimeout = 300 * time.Millisecond
	// The native engine stops reporting a work count: warm-up still verifies
	// (the count is optional there), but stop must not assume idle.
	fb.mu.Lock()
	delete(fb.status, "active_requests")
	fb.mu.Unlock()
	fingerprint := validChatFingerprint(t, s, "planner")
	req, _ := http.NewRequest("POST", s.Origin()+"/v1/chat/completions", strings.NewReader(`{"model":"planner","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+s.Token())
	req.Header.Set("X-Splash-Man-Model-Fingerprint", fingerprint)
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	err = s.Shutdown(context.Background())
	if err == nil {
		t.Fatal("Shutdown succeeded with an unknown native work count")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "drain") {
		t.Fatalf("shutdown error = %v, want a drain decline", err)
	}
}

// TestStopDeclinesWhenNativeRunsUnverifiedWork proves shutdown observes the
// native engine even when NO model was ever verified/ready: a skipped or failed
// warm must not leave native work running unobserved.
func TestStopDeclinesWhenNativeRunsUnverifiedWork(t *testing.T) {
	s := newTestService(t, testCfgModels())
	fb := attachFakeBackend(t, s)
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.DrainTimeout = 300 * time.Millisecond
	// The native engine reports live work although the manager never warmed a
	// model (no ready ID cached).
	fb.mu.Lock()
	fb.status["active_requests"] = float64(1)
	fb.mu.Unlock()
	t.Cleanup(func() {
		fb.mu.Lock()
		fb.status["active_requests"] = float64(0)
		fb.mu.Unlock()
	})
	err := s.Shutdown(context.Background())
	if err == nil {
		t.Fatal("Shutdown succeeded while the native engine had unverified running work")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "drain") {
		t.Fatalf("shutdown error = %v, want a drain decline", err)
	}
}

// TestStopDeclinesOnFractionalNativeCount proves a fractional active_requests
// count is unknown (fail closed), never truncated toward idle.
func TestStopDeclinesOnFractionalNativeCount(t *testing.T) {
	s := newTestService(t, testCfgModels())
	fb := attachFakeBackend(t, s)
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.DrainTimeout = 300 * time.Millisecond
	fb.mu.Lock()
	fb.status["active_requests"] = 0.5
	fb.mu.Unlock()
	t.Cleanup(func() {
		fb.mu.Lock()
		fb.status["active_requests"] = float64(0)
		fb.mu.Unlock()
	})
	err := s.Shutdown(context.Background())
	if err == nil {
		t.Fatal("Shutdown accepted a fractional native work count as idle")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "drain") {
		t.Fatalf("shutdown error = %v, want a drain decline", err)
	}
}

// TestStopDeclinesWhenNativeProxyMissing proves a /running entry without a
// proxy target is unknown work, not idle: teardown requires a positive
// observation for every live model.
func TestStopDeclinesWhenNativeProxyMissing(t *testing.T) {
	s := newTestService(t, testCfgModels())
	fb := attachFakeBackend(t, s)
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.DrainTimeout = 300 * time.Millisecond
	fb.mu.Lock()
	fb.running[0]["proxy"] = ""
	fb.mu.Unlock()
	t.Cleanup(func() {
		fb.mu.Lock()
		fb.running[0]["proxy"] = fb.upstream.URL
		fb.mu.Unlock()
	})
	err := s.Shutdown(context.Background())
	if err == nil {
		t.Fatal("Shutdown treated a missing native proxy target as idle")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "drain") {
		t.Fatalf("shutdown error = %v, want a drain decline", err)
	}
}

// TestStopDeclinesWhenIdleObservedAfterDeadline proves the drain deadline is
// checked before accepting an idle observation: a native status that answers
// only after the bound must decline, not proceed.
func TestStopDeclinesWhenIdleObservedAfterDeadline(t *testing.T) {
	s := newTestService(t, testCfgModels())
	fb := attachFakeBackend(t, s)
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.DrainTimeout = 100 * time.Millisecond
	fb.mu.Lock()
	fb.statusDelay = 250 * time.Millisecond
	fb.mu.Unlock()
	t.Cleanup(func() {
		fb.mu.Lock()
		fb.statusDelay = 0
		fb.mu.Unlock()
	})
	err := s.Shutdown(context.Background())
	if err == nil {
		t.Fatal("Shutdown accepted an idle observation delivered after the drain deadline")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "drain") {
		t.Fatalf("shutdown error = %v, want a drain decline", err)
	}
}

// TestStopDeclinesOnTinyFractionalNativeCount proves a work count that only
// looks like zero after float coercion (1e-400 underflows to 0) is unknown:
// typed integer decoding must refuse it instead of silently idling.
func TestStopDeclinesOnTinyFractionalNativeCount(t *testing.T) {
	s := newTestService(t, testCfgModels())
	fb := attachFakeBackend(t, s)
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.DrainTimeout = 300 * time.Millisecond
	fb.mu.Lock()
	fb.status["active_requests"] = json.RawMessage(`1e-400`)
	fb.mu.Unlock()
	t.Cleanup(func() {
		fb.mu.Lock()
		fb.status["active_requests"] = float64(0)
		fb.mu.Unlock()
	})
	err := s.Shutdown(context.Background())
	if err == nil {
		t.Fatal("Shutdown accepted a subnormal-float work count as idle")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "drain") {
		t.Fatalf("shutdown error = %v, want a drain decline", err)
	}
}

// TestStopHonorsCallerCancellationWithoutTeardown proves the production stop
// contract: a cancelled caller context declines the drain (restoring admission)
// instead of forcing teardown; the manager stays usable afterwards.
func TestStopHonorsCallerCancellationWithoutTeardown(t *testing.T) {
	s := newTestService(t, testCfgModels())
	fb := attachFakeBackend(t, s)
	s.chatOverride = func(_ context.Context, _ []byte, w io.Writer) error {
		_, err := io.WriteString(w, "data: [DONE]\n\n")
		return err
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.DrainTimeout = 2 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := s.Shutdown(ctx)
	if err == nil {
		t.Fatal("Shutdown completed teardown after caller cancellation")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "drain") {
		t.Fatalf("shutdown error = %v, want a drain decline", err)
	}
	// Admission was restored: the still-running manager serves a request.
	fingerprint := validChatFingerprint(t, s, "planner")
	serve := func() int {
		req, _ := http.NewRequest("POST", s.Origin()+"/v1/chat/completions", strings.NewReader(`{"model":"planner","stream":true}`))
		req.Header.Set("Authorization", "Bearer "+s.Token())
		req.Header.Set("X-Splash-Man-Model-Fingerprint", fingerprint)
		resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect }}).Do(req)
		if err != nil {
			t.Fatalf("manager unusable after declined drain: %v", err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if code := serve(); code != 200 {
		t.Fatalf("chat after declined drain = %d", code)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, DescriptorFileName)); err != nil {
		t.Fatalf("descriptor removed after declined drain: %v", err)
	}
	// Cancellation DURING a blocked native probe must decline too, not tear
	// down: the slow status endpoint keeps each probe busy, and the caller
	// cancels while it is in flight.
	fb.mu.Lock()
	fb.statusDelay = 300 * time.Millisecond
	fb.mu.Unlock()
	t.Cleanup(func() {
		fb.mu.Lock()
		fb.statusDelay = 0
		fb.mu.Unlock()
	})
	ctx2, cancel2 := context.WithCancel(context.Background())
	shutdownErr := make(chan error, 1)
	go func() { shutdownErr <- s.Shutdown(ctx2) }()
	time.Sleep(50 * time.Millisecond)
	cancel2()
	if err := <-shutdownErr; err == nil {
		t.Fatal("Shutdown completed teardown after cancellation during a blocked probe")
	} else if !strings.Contains(strings.ToLower(err.Error()), "drain") {
		t.Fatalf("shutdown error = %v, want a drain decline", err)
	}
	if code := serve(); code != 200 {
		t.Fatalf("chat after mid-probe declined drain = %d", code)
	}
}

// TestStopDeclinesOnQuotedNativeCount proves a quoted JSON work count
// ("0") is not a valid integral count: it must read as unknown (fail closed),
// never as idle.
func TestStopDeclinesOnQuotedNativeCount(t *testing.T) {
	s := newTestService(t, testCfgModels())
	fb := attachFakeBackend(t, s)
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.DrainTimeout = 300 * time.Millisecond
	fb.mu.Lock()
	fb.status["active_requests"] = json.RawMessage(`"0"`)
	fb.mu.Unlock()
	t.Cleanup(func() {
		fb.mu.Lock()
		fb.status["active_requests"] = float64(0)
		fb.mu.Unlock()
	})
	err := s.Shutdown(context.Background())
	if err == nil {
		t.Fatal("Shutdown accepted a quoted JSON work count as idle")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "drain") {
		t.Fatalf("shutdown error = %v, want a drain decline", err)
	}
}

// TestStopDeclinesOnTrailingGarbageNativeStatus proves the native status
// observation requires exactly one complete JSON document: trailing bytes or a
// concatenated second value are unknown (fail closed), never accepted.
func TestStopDeclinesOnTrailingGarbageNativeStatus(t *testing.T) {
	s := newTestService(t, testCfgModels())
	fb := attachFakeBackend(t, s)
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.DrainTimeout = 300 * time.Millisecond
	for _, trailer := range []string{"garbage", `{"active_requests":0}`} {
		fb.mu.Lock()
		fb.statusTrailer = trailer
		fb.mu.Unlock()
		err := s.Shutdown(context.Background())
		if err == nil {
			t.Fatalf("Shutdown accepted a native status with trailing bytes %q", trailer)
		}
		if !strings.Contains(strings.ToLower(err.Error()), "drain") {
			t.Fatalf("shutdown error = %v, want a drain decline", err)
		}
	}
	fb.mu.Lock()
	fb.statusTrailer = ""
	fb.mu.Unlock()
}

func TestDeferredFinalizerWaitsForOwnershipLock(t *testing.T) {
	s := newTestService(t, testCfgModels())
	dir := s.runtimeDir()
	own := Descriptor{Schema: DescriptorSchema, InstanceID: s.instanceID, Origin: "http://127.0.0.1:1", Token: "t", PID: os.Getpid()}
	if err := PublishDescriptor(dir, own); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ActiveConfigFileName), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})}
	go func() { _ = srv.Serve(ln) }()
	s.mu.Lock()
	s.server = srv
	s.serverPending = true
	s.mu.Unlock()

	unlock, err := acquireOwnershipLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Shutdown(context.Background()) }()
	time.Sleep(200 * time.Millisecond)
	s.mu.Lock()
	pending := s.serverPending
	s.mu.Unlock()
	if !pending {
		t.Fatal("pending cleared before ownership lock acquired")
	}
	if _, err := os.Stat(filepath.Join(dir, DescriptorFileName)); err != nil {
		t.Fatalf("descriptor removed before lock: %v", err)
	}
	unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("finalizer: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("finalizer did not complete after lock release")
	}
	s.mu.Lock()
	pending = s.serverPending
	s.mu.Unlock()
	if pending {
		t.Fatal("pending not cleared after finalizer")
	}
	if _, err := os.Stat(filepath.Join(dir, DescriptorFileName)); !os.IsNotExist(err) {
		t.Fatalf("descriptor remains: %v", err)
	}
}

type flushFailWriter struct {
	httptest.ResponseRecorder
	flushed atomic.Bool
}

func (w *flushFailWriter) Flush() {}
func (w *flushFailWriter) FlushError() error {
	w.flushed.Store(true)
	return errors.New("simulated flush failure")
}

func TestStopNotifiesForegroundEvenWhenFlushFails(t *testing.T) {
	s := newTestService(t, testCfgModels())
	notified := make(chan struct{})
	var once sync.Once
	s.SetOnStopped(func() { once.Do(func() { close(notified) }) })
	req, _ := http.NewRequest(http.MethodPost, "/manager/v1/stop", nil)
	req.Header.Set("Authorization", "Bearer "+s.Token())
	rec := &flushFailWriter{}
	s.handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("stop status = %d, want 200", rec.Code)
	}
	if !rec.flushed.Load() {
		t.Fatal("FlushError was not invoked")
	}
	select {
	case <-notified:
	case <-time.After(2 * time.Second):
		t.Fatal("onStopped not fired after flush failure (drain already succeeded)")
	}
}

func TestDeferredFinalizerPreservesReplacementRuntimeFiles(t *testing.T) {
	s := newTestService(t, testCfgModels())
	dir := s.runtimeDir()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})}
	go func() { _ = srv.Serve(ln) }()
	s.mu.Lock()
	s.server = srv
	s.serverPending = true
	s.mu.Unlock()
	// Replacement publishes its own descriptor + active config before finalizer runs.
	repl, err := NewDescriptor("http://127.0.0.1:9")
	if err != nil {
		t.Fatal(err)
	}
	if err := PublishDescriptor(dir, repl); err != nil {
		t.Fatal(err)
	}
	wantActive := []byte("/replacement/config.yaml\n")
	if err := os.WriteFile(filepath.Join(dir, ActiveConfigFileName), wantActive, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Shutdown(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("finalizer: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("finalizer did not complete")
	}
	got, err := LoadDescriptor(dir)
	if err != nil || got.InstanceID != repl.InstanceID {
		t.Fatalf("replacement descriptor lost: got %+v err=%v want instance %s", got, err, repl.InstanceID)
	}
	act, err := os.ReadFile(filepath.Join(dir, ActiveConfigFileName))
	if err != nil || string(act) != string(wantActive) {
		t.Fatalf("replacement active config lost: %q err=%v", act, err)
	}
	s.mu.Lock()
	pending := s.serverPending
	s.mu.Unlock()
	if pending {
		t.Fatal("pending not cleared")
	}
}
