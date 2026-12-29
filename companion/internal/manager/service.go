package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ErrLiveManager reports that an authenticated manager already owns the
// runtime directory; callers reuse it instead of starting a second instance.
var ErrLiveManager = errors.New("a splash-man manager is already running")

// errDrainTimeout reports a declined stop because admitted work did not drain.
var errDrainTimeout = errors.New("drain timeout: admitted work is still in flight; nothing was stopped")

// ActiveConfigFileName records the config path of the running manager so a
// later invocation can reject a mismatched config file while it runs.
const ActiveConfigFileName = "active-config-path"

// Phases reported by status/state (Task 1 subset of the CLI vocabulary).
const (
	PhaseStopped  = "stopped"
	PhaseStarting = "starting"
	PhaseReady    = "ready"
	PhaseDegraded = "degraded"
)

// VerifiedMetadata mirrors the shared protocol's nullable capability proof.
type VerifiedMetadata struct {
	ConfigGeneration               int               `json:"configGeneration"`
	ContextWindow                  int               `json:"contextWindow"`
	MaxTokens                      int               `json:"maxTokens"`
	Input                          []string          `json:"input"`
	Reasoning                      bool              `json:"reasoning"`
	ThinkingLevelMap               map[string]string `json:"thinkingLevelMap"`
	SupportsMidConvoSystemMessages bool              `json:"supportsMidConvoSystemMessages"`
	Fingerprint                    string            `json:"fingerprint"`
}

// OperationState mirrors the shared protocol operation object (null until used).
type OperationState struct {
	ID        string  `json:"id"`
	Kind      string  `json:"kind"`
	TargetID  string  `json:"targetId"`
	Phase     string  `json:"phase"`
	Restored  bool    `json:"restored"`
	ErrorCode *string `json:"errorCode"`
}

// ModelState is one catalog entry in the state document.
type ModelState struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	UpstreamID string            `json:"upstreamId"`
	Phase      string            `json:"phase"`
	Verified   *VerifiedMetadata `json:"verified"`
}

// StateResponse is GET /manager/v1/state per the shared protocol.
type StateResponse struct {
	Schema           int             `json:"schema"`
	ConfigGeneration int             `json:"configGeneration"`
	Revision         int64           `json:"revision"`
	Phase            string          `json:"phase"`
	ReadyModelID     *string         `json:"readyModelId"`
	GatewayInFlight  int             `json:"gatewayInFlight"`
	SplashActive     *int            `json:"splashActive"`
	Models           []ModelState    `json:"models"`
	Operation        *OperationState `json:"operation"`
	// LastVerifiedFingerprint is the manager-observed fingerprint of the most
	// recent inference request carrying X-Splash-Man-Model-Fingerprint that
	// matches the verified capability fingerprint (metadata, not a secret).
	LastVerifiedFingerprint *string `json:"lastVerifiedFingerprint"`
}

// Service is the authenticated shared manager: one loopback listener per user,
// descriptor ownership, admission, and the inference pass-through.
type Service struct {
	// Dir is the private runtime directory (0700), default $HOME/.pi/agent/splash.
	Dir string
	// DrainTimeout bounds a stop drain; expiry declines the stop.
	DrainTimeout time.Duration
	// StartTimeout bounds backend readiness and live-manager probing.
	StartTimeout time.Duration

	cfg             *Config
	startErr        error    // test seam: fail backend start without spawning
	backendOverride *Backend // test seam: pre-built backend treated as ready
	configPath      string
	instanceID      string
	token           string
	backend         *Backend
	chatOverride    func(ctx context.Context, payload []byte, w io.Writer) error

	warmMu           sync.Mutex // serializes the initial choice and intentional load
	mu               sync.Mutex
	onStopped        func() // invoked once when a stop succeeds
	stoppedNotified  bool
	caps             *Capabilities
	lastFingerprint  string
	phase            string
	revision         int64
	configGeneration int
	readyModelID     string
	gatewayInFlight  int
	splashActive     *int
	draining         bool
	listener         net.Listener
	server           *http.Server
	serverPending    bool // server shutdown deferred until after stop ack flush
	running          bool
}

// NewService prepares a manager for a validated config. Identity material is
// generated per instance; it never touches the user's ambient environment.
func NewService(cfg *Config) *Service {
	instanceID, err := randomHex(16)
	if err != nil {
		panic(fmt.Sprintf("cannot generate instance id: %v", err))
	}
	token, err := randomHex(32)
	if err != nil {
		panic(fmt.Sprintf("cannot generate service token: %v", err))
	}
	return &Service{cfg: cfg, instanceID: instanceID, token: token, phase: PhaseStopped, DrainTimeout: 30 * time.Second, StartTimeout: 20 * time.Second}
}

// InstanceID, Token, Origin, ConfigPath expose identity for diagnostics and
// the authenticated client paths. Token is a secret: never log or print it.
func (s *Service) InstanceID() string { return s.instanceID }
func (s *Service) Token() string      { return s.token }
func (s *Service) Origin() string     { return originOf(s.listener) }
func (s *Service) ConfigPath() string { return s.configPath }

func originOf(ln net.Listener) string {
	if ln == nil {
		return ""
	}
	return "http://" + ln.Addr().String()
}

// noteGatewayActivity bumps the monotonic revision (state mutations do too).
func (s *Service) noteGatewayActivity() {
	s.mu.Lock()
	s.revision++
	s.mu.Unlock()
}

// Start acquires ownership, verifies no live manager holds the directory,
// starts the owned backend and the authenticated listener, and publishes the
// descriptor. A stale or foreign descriptor never causes signaling or reuse.
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return ErrAlreadyRunning
	}
	s.mu.Unlock()

	dir := s.runtimeDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("cannot create runtime directory %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("cannot secure runtime directory %s: %w", dir, err)
	}
	unlock, err := acquireOwnershipLock(dir)
	if err != nil {
		return err
	}
	defer unlock()

	// A live manager whose listener answers hello with the DESCRIPTOR's own
	// identity means reuse: fail closed with ErrLiveManager, never overwrite
	// the live descriptor and never start a second instance. Comparing against
	// this service's fresh random ID would never match and would orphan the
	// first manager, so the recorded identity is the only valid comparison.
	if live, err := LoadDescriptor(dir); err == nil && live.InstanceID != "" {
		probeCtx, cancel := context.WithTimeout(ctx, boundedTimeout(s.StartTimeout, 2*time.Second))
		match := helloMatches(probeCtx, live.Origin, live.InstanceID)
		cancel()
		if match {
			return fmt.Errorf("%w (origin %s)", ErrLiveManager, live.Origin)
		}
	}

	cfgPath := s.cfgPathResolved()
	if err := s.ensureConfigPathRecorded(dir, cfgPath); err != nil {
		return err
	}
	s.mu.Lock()
	s.configPath = cfgPath
	s.mu.Unlock()

	s.mu.Lock()
	s.phase = PhaseStarting
	s.revision++
	s.mu.Unlock()

	var backend *Backend
	var startErr error
	switch {
	case s.startErr != nil:
		startErr = s.startErr
	case s.backendOverride != nil:
		backend = s.backendOverride // seam: already usable
	default:
		b := NewBackend(s.cfg)
		b.RuntimeDir = s.runtimeDir()
		startErr = b.Start(ctx)
		backend = b
	}
	if startErr != nil {
		s.mu.Lock()
		s.phase = PhaseDegraded
		s.revision++
		s.mu.Unlock()
		return fmt.Errorf("starting managed llama-swap: %w", startErr)
	}
	s.backend = backend

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = backend.Stop(context.Background())
		return fmt.Errorf("cannot bind loopback listener: %w", err)
	}
	srv := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 5 * time.Second}
	s.mu.Lock()
	s.listener, s.server, s.running = ln, srv, true
	s.phase = PhaseReady
	s.configGeneration = 1
	s.revision++
	s.mu.Unlock()

	descriptor := Descriptor{Schema: DescriptorSchema, InstanceID: s.instanceID,
		Origin: s.Origin(), Token: s.token, PID: os.Getpid()}
	if err := PublishDescriptor(dir, descriptor); err != nil {
		_ = srv.Close()
		_ = backend.Stop(context.Background())
		s.mu.Lock()
		s.running, s.listener, s.server = false, nil, nil
		s.phase = PhaseDegraded
		s.mu.Unlock()
		return fmt.Errorf("cannot publish runtime descriptor: %w", err)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	go func() {
		if err := <-errCh; err != nil && err != http.ErrServerClosed {
			s.mu.Lock()
			s.phase = PhaseDegraded
			s.revision++
			s.mu.Unlock()
		}
	}()
	return nil
}

func boundedTimeout(a, b time.Duration) time.Duration {
	if a > 0 && a < b {
		return a
	}
	return b
}

func (s *Service) cfgPathResolved() string {
	if s.configPath != "" {
		return s.configPath
	}
	p, err := ResolveConfigPath("")
	if err != nil {
		return ""
	}
	return p
}

func (s *Service) ensureConfigPathRecorded(dir, cfgPath string) error {
	if cfgPath == "" {
		return nil
	}
	recorded, err := os.ReadFile(filepath.Join(dir, ActiveConfigFileName))
	if err == nil && strings.TrimSpace(string(recorded)) != "" &&
		strings.TrimSpace(string(recorded)) != cfgPath {
		return fmt.Errorf("%w (running: %s; requested: %s)", ErrConfigMismatch,
			strings.TrimSpace(string(recorded)), cfgPath)
	}
	return writePrivateFile(filepath.Join(dir, ActiveConfigFileName), []byte(cfgPath+"\n"))
}

func (s *Service) runtimeDir() string {
	if s.Dir != "" {
		return s.Dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, ".pi", "agent", "splash")
}

// acquireOwnershipLock serializes start/stop across processes with a
// non-blocking flock retry loop bounded by the caller's deadline.
func acquireOwnershipLock(dir string) (func(), error) {
	path := filepath.Join(dir, "owner.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cannot open ownership lock %s: %w", path, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			f.Close()
			return nil, fmt.Errorf("ownership lock %s: %w", path, err)
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("timed out acquiring ownership lock %s (another splash-man operation may be stuck)", path)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// reserveWork atomically checks the lifecycle gate and reserves a work slot
// under one lock acquisition: admission can no longer interleave with a drain
// flip, so Stop never sees zero while an admitted request is between its gate
// check and its count. Returns (admitted, stopped); callers that got
// admitted=true must release via admitRelease on every exit path.
func (s *Service) reserveWork() (admitted bool, stopped bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running {
		return false, true
	}
	if s.draining {
		return false, false
	}
	s.gatewayInFlight++
	s.revision++
	return true, false
}

// admitRelease releases one reserved work slot (gateway count + revision).
func (s *Service) admitRelease() {
	s.mu.Lock()
	s.gatewayInFlight--
	s.revision++
	s.mu.Unlock()
}

// writeAdmissionRefusal answers an admission refusal with the protocol's
// retryable busy contract while draining, or stopped when the service is down.
func (s *Service) writeAdmissionRefusal(w http.ResponseWriter, stopped bool) {
	if stopped {
		writeError(w, http.StatusServiceUnavailable, "manager_stopped", "the shared manager is stopped; run splash-man start or splash-man pi")
		return
	}
	w.Header().Set("Retry-After", "1")
	writeError(w, http.StatusServiceUnavailable, "manager_busy", "manager is draining admitted work; retry shortly")
}

// helloMatches probes a candidate manager origin WITHOUT credentials (hello
// receives none) and compares the returned instance identity.
func helloMatches(ctx context.Context, origin, wantInstance string) bool {
	client := loopbackClient()
	defer client.CloseIdleConnections()
	return probeHello(ctx, client, origin, wantInstance)
}

func probeHello(ctx context.Context, client *http.Client, origin, wantInstance string) bool {
	if wantInstance == "" || ValidateOrigin(origin) != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/manager/v1/hello", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return false
	}
	var hello struct {
		Schema     int    `json:"schema"`
		InstanceID string `json:"instanceId"`
	}
	body, err := readCapped(resp.Body, 4096)
	if err != nil || json.Unmarshal(body, &hello) != nil {
		return false
	}
	return hello.Schema == DescriptorSchema && hello.InstanceID == wantInstance
}

// StateSnapshot returns the current state document.
func (s *Service) StateSnapshot() StateResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := StateResponse{
		Schema:           DescriptorSchema,
		ConfigGeneration: s.configGeneration,
		Revision:         s.revision,
		Phase:            s.phase,
		GatewayInFlight:  s.gatewayInFlight,
		SplashActive:     s.splashActive,
		Operation:        nil,
		Models:           []ModelState{},
	}
	if s.readyModelID != "" {
		id := s.readyModelID
		out.ReadyModelID = &id
	}
	for _, m := range s.cfg.Models {
		phase := "unloaded"
		var verified *VerifiedMetadata
		if m.ID == s.readyModelID {
			phase = "ready"
			if caps := s.caps; caps != nil { // caller holds s.mu
				verified = &VerifiedMetadata{
					ConfigGeneration:               s.configGeneration,
					ContextWindow:                  caps.ContextWindow,
					MaxTokens:                      DefaultOutputCeiling,
					Input:                          append([]string{}, caps.Input...),
					Reasoning:                      caps.Reasoning,
					ThinkingLevelMap:               maps.Clone(caps.ThinkingLevelMap),
					SupportsMidConvoSystemMessages: caps.SupportsMidConvoSystemMessages,
					Fingerprint:                    caps.Fingerprint,
				}
			}
		}
		out.Models = append(out.Models, ModelState{
			ID: m.ID, Name: m.ID, UpstreamID: m.SplashModelID,
			Phase: phase, Verified: verified,
		})
	}
	if s.lastFingerprint != "" {
		fp := s.lastFingerprint
		out.LastVerifiedFingerprint = &fp
	}
	return out
}

// handler routes the authenticated manager surface. Only hello is
// credential-free; everything else requires the private bearer token.
func (s *Service) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/manager/v1/hello", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "hello is GET only")
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{
			"schema": DescriptorSchema, "instanceId": s.instanceID,
		})
	})
	mux.HandleFunc("/manager/v1/state", s.authed(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "state is GET only")
			return
		}
		writeJSONResp(w, http.StatusOK, s.StateSnapshot())
	}))
	mux.HandleFunc("/manager/v1/stop", s.authed(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "stop is POST only")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), s.DrainTimeout+5*time.Second)
		defer cancel()
		// Drain + backend stop only: do NOT shut down the HTTP server here
		// (srv.Shutdown waits for this handler). Foreground Shutdown then
		// gracefully shuts the server down post-handler.
		if err := s.shutdown(ctx, false, false); err != nil {
			writeError(w, http.StatusServiceUnavailable, "drain_timeout", err.Error())
			return
		}
		// Drain already succeeded: notify the foreground finalize even if
		// the ack cannot be flushed (e.g. client disconnect); the send is
		// best-effort and must not suppress finalization.
		_ = writeFramedJSONResp(w, http.StatusOK, map[string]any{"schema": DescriptorSchema, "phase": PhaseStopped})
		s.signalStopped()
	}))
	mux.HandleFunc("/v1/chat/completions", s.authed(func(w http.ResponseWriter, r *http.Request) {
		s.serveChat(w, r)
	}))
	// Internal convenience used by `splash-man pi` to warm+verify the initial
	// model before launching Pi. Authenticated; not part of the public protocol.
	mux.HandleFunc("/manager/v1/ensure_ready", s.authed(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "ensure_ready is POST only")
			return
		}
		// Warm-up is managed work: it sits behind the same drain gate as chat,
		// so a declining drain cannot be overtaken by a background warm-up.
		admitted, stopped := s.reserveWork()
		if !admitted {
			s.writeAdmissionRefusal(w, stopped)
			return
		}
		defer s.admitRelease()
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var doc struct {
			ModelID string `json:"modelId"`
		}
		target := ""
		if json.Unmarshal(body, &doc) == nil {
			target = doc.ModelID
		}
		if target != "" && !s.knownModel(target) {
			writeError(w, http.StatusNotFound, "model_not_found", fmt.Sprintf("model %q is not in the managed catalog", target))
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), s.StartTimeout)
		defer cancel()
		if err := s.ensureReadyModel(ctx, target); err != nil {
			writeError(w, http.StatusServiceUnavailable, "model_not_ready", err.Error())
			return
		}
		writeJSONResp(w, http.StatusOK, s.StateSnapshot())
	}))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "no such manager route")
	})
	return mux
}

func (s *Service) authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		const prefix = "Bearer "
		if !strings.HasPrefix(auth, prefix) {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing bearer token")
			return
		}
		got := strings.TrimPrefix(auth, prefix)
		if len(got) != len(s.token) || !constantTimeEqual(got, s.token) {
			writeError(w, http.StatusUnauthorized, "unauthorized", "invalid bearer token")
			return
		}
		next(w, r)
	}
}

func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var diff byte
	for i := 0; i < len(a); i++ {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}

func writeError(w http.ResponseWriter, code int, errorCode, message string) {
	writeJSONResp(w, code, map[string]any{"error": map[string]any{"code": errorCode, "message": message}})
}

func writeJSONResp(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// writeFramedJSONResp writes a fully framed response: explicit
// Content-Length, complete body, then Flush. Any write/flush error is
// reported so callers can refrain from side effects (e.g. signalling exit).
func writeFramedJSONResp(w http.ResponseWriter, code int, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	for len(body) > 0 {
		n, err := w.Write(body)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		body = body[n:]
	}
	return http.NewResponseController(w).Flush()
}

// serveChat applies admission (drain/busy, known model, ready identity) and
// forwards the payload through the owned backend without capturing bodies.
func (s *Service) serveChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "chat is POST only")
		return
	}
	// Atomic check-and-count admission: the lifecycle gate and the work-count
	// reservation happen under ONE lock acquisition, so Stop can never observe
	// zero and tear down the backend while an admitted request is mid-flight
	// (including its body read and warm-up). Every exit path after reservation
	// releases the slot via the function-level defer below.
	admitted, stopped := s.reserveWork()
	if !admitted {
		s.writeAdmissionRefusal(w, stopped)
		return
	}
	defer s.admitRelease()
	payload, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "cannot read request body")
		return
	}
	modelID, ok := payloadModelID(payload)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must be a JSON object with a string model")
		return
	}
	if !s.knownModel(modelID) {
		writeError(w, http.StatusNotFound, "model_not_found", fmt.Sprintf("model %q is not in the managed catalog", modelID))
		return
	}
	// Managed fingerprint gate: inference must carry the exact verified-model
	// fingerprint the manager proved (X-Splash-Man-Model-Fingerprint). Missing
	// or mismatching headers are rejected before any backend work; the
	// fingerprint is capability metadata, never a secret, and nothing here is
	// logged. Readiness bootstrap goes through ensure_ready / `splash-man pi`.
	s.mu.Lock()
	expectedFingerprint := ""
	if s.caps != nil {
		expectedFingerprint = s.caps.Fingerprint
	}
	s.mu.Unlock()
	if expectedFingerprint == "" || r.Header.Get("X-Splash-Man-Model-Fingerprint") != expectedFingerprint {
		writeError(w, http.StatusForbidden, "model_fingerprint_mismatch",
			"request must carry the verified model fingerprint (X-Splash-Man-Model-Fingerprint)")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.StartTimeout)
	err = s.revalidateReadyModel(ctx, modelID, expectedFingerprint)
	cancel()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "model_not_ready", err.Error())
		return
	}
	s.mu.Lock()
	s.lastFingerprint = expectedFingerprint
	s.revision++
	s.mu.Unlock()
	forward := s.chatOverride
	if forward == nil {
		forward = func(ctx context.Context, payload []byte, w io.Writer) error {
			return s.backend.ProxyChat(ctx, payload, w)
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	// Flush after every write: the server buffers small writes, so without
	// this an SSE progress frame stays invisible until the stream ends.
	stream := io.Writer(w)
	if f, ok := w.(http.Flusher); ok {
		stream = &flushOnWriteWriter{w: w, f: f}
	}
	if err := forward(r.Context(), payload, stream); err != nil {
		// Headers may already be sent; the client observes the interrupted
		// stream. Never log or store the body.
		return
	}
}

// flushOnWriteWriter forwards writes to an http.ResponseWriter and flushes
// after each one, so small SSE frames reach clients immediately instead of
// sitting in the server write buffer until the stream completes.
type flushOnWriteWriter struct {
	w http.ResponseWriter
	f http.Flusher
}

func (fw *flushOnWriteWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	fw.f.Flush()
	return n, err
}

func payloadModelID(payload []byte) (string, bool) {
	var doc struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(payload, &doc) != nil {
		return "", false
	}
	if doc.Model == "" {
		return "", false
	}
	return doc.Model, true
}

func (s *Service) knownModel(id string) bool {
	if !canonicalIDPattern.MatchString(id) {
		return false
	}
	for _, m := range s.cfg.Models {
		if m.ID == id {
			return true
		}
	}
	return false
}

// ensureReadyModel allows an intentional initial warm only from the launcher.
// Once selected, the model may only be passively revalidated in this slice.
func (s *Service) ensureReadyModel(ctx context.Context, requested string) error {
	ready, caps := s.readyProof()
	if ready == "" {
		s.warmMu.Lock()
		defer s.warmMu.Unlock()
		ready, caps = s.readyProof()
	}
	if ready != "" {
		if requested == "" {
			requested = ready
		}
		return s.revalidateReadyModel(ctx, requested, caps.Fingerprint)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	target := requested
	if target == "" {
		target = s.firstModelID()
	}
	if target == "" {
		return errors.New("no managed models configured")
	}
	if s.backend == nil || s.backend.Origin() == "" {
		return fmt.Errorf("managed backend is not running")
	}
	if err := s.backend.WarmModel(ctx, target); err != nil {
		return err
	}
	vm, err := s.backend.VerifyReadyModel(ctx, target, s.splashIDFor(target))
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.readyModelID = vm.ID
	s.caps = vm.Capabilities
	s.revision++
	if vm.ActiveRequests >= 0 {
		n := vm.ActiveRequests
		s.splashActive = &n
	}
	s.mu.Unlock()
	return nil
}

func (s *Service) readyProof() (string, *Capabilities) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readyModelID, s.caps
}

func (s *Service) revalidateReadyModel(ctx context.Context, target, fingerprint string) error {
	ready, _ := s.readyProof()
	if ready == "" || target != ready {
		return fmt.Errorf("model %q conflicts with the ready model %q; no automatic switching in this slice", target, ready)
	}
	vm, err := s.backend.VerifyReadyModel(ctx, target, s.splashIDFor(target))
	if err != nil {
		return err
	}
	if vm.Capabilities.Fingerprint != fingerprint {
		return errors.New("verified Splash capabilities changed")
	}
	return ctx.Err()
}

func (s *Service) splashIDFor(canonicalID string) string {
	for _, m := range s.cfg.Models {
		if m.ID == canonicalID {
			return m.SplashModelID
		}
	}
	return ""
}

func (s *Service) firstModelID() string {
	ids := make([]string, 0, len(s.cfg.Models))
	for _, m := range s.cfg.Models {
		ids = append(ids, m.ID)
	}
	if len(ids) == 0 {
		return ""
	}
	// Config keeps models sorted canonically; take the first.
	return s.cfg.Models[0].ID
}

// Shutdown drains admitted work, stops the owned backend and listener, and
// removes the descriptor. It never signals by descriptor PID and never force-
// cancels accepted work: a drain timeout declines the operation and reopens
// admission.
func (s *Service) Shutdown(ctx context.Context) error {
	return s.shutdown(ctx, true, true)
}

// signalStopped fires the onStopped callback exactly once.
func (s *Service) signalStopped() {
	s.mu.Lock()
	notify := s.onStopped != nil && !s.stoppedNotified
	s.stoppedNotified = true
	s.mu.Unlock()
	if notify {
		s.onStopped()
	}
}

// finalizePending gracefully shuts down a server whose stop ack was already
// flushed by the stop handler. It acquires the ownership lock BEFORE closing
// the old listener or unlinking runtime files, and only clears pending
// ownership after acquisition succeeds and ownership is re-verified, so a
// concurrent replacement cannot lose its descriptor/config.
func (s *Service) finalizePending(ctx context.Context, notifyOnSuccess bool) error {
	dir := s.runtimeDir()
	unlock, err := acquireOwnershipLock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	s.mu.Lock()
	if !s.serverPending || s.running {
		s.mu.Unlock()
		return nil
	}
	var srv = s.server
	s.server, s.serverPending, s.listener = nil, false, nil
	s.mu.Unlock()
	if srv != nil {
		shutdownCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_ = srv.Shutdown(shutdownCtx)
		cancel()
	}
	s.removeOwnRuntimeFiles(dir)
	if notifyOnSuccess {
		s.signalStopped()
	}
	return nil
}

// removeOwnRuntimeFiles unlinks descriptor.json and active-config-path only
// when the on-disk descriptor is readable and belongs to this instance.
// An unreadable or replacement descriptor is left untouched. Caller must
// hold the ownership lock.
func (s *Service) removeOwnRuntimeFiles(dir string) {
	d, err := LoadDescriptor(dir)
	if err != nil || d.InstanceID != s.instanceID {
		return
	}
	_ = os.Remove(filepath.Join(dir, DescriptorFileName))
	_ = os.Remove(filepath.Join(dir, ActiveConfigFileName))
}

func (s *Service) shutdown(ctx context.Context, notifyOnSuccess bool, stopServer bool) error {
	s.mu.Lock()
	if stopServer && !s.running && s.serverPending {
		s.mu.Unlock()
		return s.finalizePending(ctx, notifyOnSuccess)
	}
	if !s.running {
		s.mu.Unlock()
		return nil
	}
	s.draining = true
	s.revision++
	backend := s.backend
	s.mu.Unlock()

	// Wait-only bounded drain: gateway work must reach zero AND a FRESH passive
	// native observation must show EVERY live engine model idle (the probe runs
	// regardless of any cached ready ID — a failed warm can leave native work
	// running). The probe context carries the full drain deadline, and an idle
	// observation is accepted only inside that deadline. Unknown counts, missing
	// targets, or an expired deadline decline at the bound; nothing force-tears
	// down.
	// The drain context derives from the CALLER's context with the full drain
	// deadline: caller cancellation and bound expiry share one fail-closed
	// outcome (decline + reopen admission), never an unintended forced stop.
	// A monotonic wall-clock check guards acceptance even before the context
	// timer is scheduled to fire.
	deadline := time.Now().Add(s.DrainTimeout)
	drainCtx, cancelDrain := context.WithTimeout(ctx, s.DrainTimeout)
	defer cancelDrain()
	for {
		s.mu.Lock()
		inFlight := s.gatewayInFlight
		s.mu.Unlock()
		nativeIdle := false
		if backend != nil {
			if idle, known := backend.NativeDrainState(drainCtx); known && idle {
				nativeIdle = true
			}
		}
		// Honor idle only while the drain context is live AND inside the monotonic
		// deadline; anything else declines at the bound (admission reopens).
		if inFlight == 0 && nativeIdle && drainCtx.Err() == nil && time.Now().Before(deadline) {
			break
		}
		if drainCtx.Err() != nil || !time.Now().Before(deadline) {
			s.mu.Lock()
			s.draining = false
			s.revision++
			s.mu.Unlock()
			return errDrainTimeout
		}
		select {
		case <-time.After(25 * time.Millisecond):
		case <-drainCtx.Done():
		}
	}

	dir := s.runtimeDir()
	unlock, err := acquireOwnershipLock(dir)
	if err != nil {
		s.mu.Lock()
		s.draining = false
		s.revision++
		s.mu.Unlock()
		return err
	}
	defer unlock()

	if backend != nil {
		if err := backend.Stop(context.Background()); err != nil {
			return err
		}
		s.mu.Lock()
		s.backend = nil
		s.mu.Unlock()
	}
	s.mu.Lock()
	srv := s.server
	if stopServer {
		s.server = nil
	} else if srv != nil {
		s.serverPending = true
	}
	s.listener = nil
	s.running = false
	s.phase = PhaseStopped
	s.readyModelID = ""
	s.revision++
	s.mu.Unlock()
	if stopServer {
		if srv != nil {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = srv.Shutdown(shutdownCtx)
			cancel()
		}
		s.removeOwnRuntimeFiles(dir)
	}
	if notifyOnSuccess {
		s.signalStopped()
	}
	return nil
}

// SetOnStopped registers a callback fired exactly once when a stop succeeds;
// the foreground daemon uses it to exit when an authenticated stop arrives.
func (s *Service) SetOnStopped(fn func()) {
	s.mu.Lock()
	s.onStopped = fn
	s.mu.Unlock()
}
