package manager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// DefaultOutputCeiling is the default Pi client output ceiling (design: 32768).
const DefaultOutputCeiling = 32768

// UpstreamKeyEnv is the environment macro name the private snapshot uses for
// the manager-generated upstream credential. The macro value lives only in the
// owned child's environment; it never appears in argv, logs, or the snapshot.
const UpstreamKeyEnv = "SPLASH_MAN_UPSTREAM_KEY"

// SnapshotFileName is the private, manager-generated config snapshot name.
const SnapshotFileName = "llama-swap.snapshot.yaml"

// ErrAlreadyRunning reports Start on a backend that already owns a process.
var ErrAlreadyRunning = errors.New("backend already owns a running process")

// errRedirect is returned (never followed) for any redirect from the backend.
var errRedirect = errors.New("refusing redirect from managed backend")

// RunningEntry is one entry of llama-swap's authenticated GET /running.
type RunningEntry struct {
	Model string
	State string
	Proxy string // expanded proxy target (http://localhost:<port> in v286)
	Cmd   string
}

// Capabilities are the runtime capability fields reported by the actual
// upstream (never inferred from names): context window, input modalities, and
// reasoning support, plus the manager-computed fingerprint binding them.
type Capabilities struct {
	ContextWindow                  int
	Input                          []string
	Reasoning                      bool
	ThinkingLevelMap               map[string]string
	SupportsMidConvoSystemMessages bool
	Fingerprint                    string
}

// VerifiedModel is the identity proof for a ready managed model: exact Splash
// ID confirmed against the actual upstream, with observed work counts and the
// upstream-reported capability fields.
type VerifiedModel struct {
	ID             string         // canonical picker ID
	SplashModelID  string         // expected real Splash ID, confirmed upstream
	ActiveRequests int            // native Splash active_requests; -1 when unknown
	Status         map[string]any // raw upstream /status snapshot
	ModelIDs       []string       // IDs advertised by the upstream catalog
	Capabilities   *Capabilities  // nil until the upstream reports them
}

// splashReasoning is the object reported by Splash 1.9.2, including explicit
// nulls for thinks and default when reasoning is unavailable.
type splashReasoning struct {
	Thinks  json.RawMessage `json:"thinks"`
	Efforts []string        `json:"efforts"`
	Default json.RawMessage `json:"default"`
}

func verifiedCapabilitiesForSplash(id string, contextWindow int, modalities []string, r *splashReasoning, status map[string]any) (*Capabilities, error) {
	if contextWindow <= 0 || !slices.Contains(modalities, "text") {
		return nil, errors.New("Splash did not report a usable context limit and text input")
	}
	modalities = slices.Clone(modalities)
	slices.Sort(modalities)
	for i, m := range modalities {
		if (m != "text" && m != "image" && m != "pdf" && m != "video") || (i > 0 && modalities[i-1] == m) {
			return nil, errors.New("Splash reported invalid input modalities")
		}
	}
	if r == nil || r.Efforts == nil || len(r.Default) == 0 {
		return nil, errors.New("Splash did not report complete reasoning metadata")
	}
	var thinks *bool
	var defaultEffort *string
	if json.Unmarshal(r.Thinks, &thinks) != nil || json.Unmarshal(r.Default, &defaultEffort) != nil ||
		(thinks == nil && (len(r.Efforts) != 0 || defaultEffort != nil)) ||
		(defaultEffort != nil && !slices.Contains(r.Efforts, *defaultEffort)) {
		return nil, errors.New("Splash reported invalid reasoning metadata")
	}
	caps := &Capabilities{ContextWindow: contextWindow, Input: []string{"text"}, Reasoning: thinks != nil}
	if slices.Contains(modalities, "image") {
		caps.Input = append(caps.Input, "image") // Pi 1.6.0 supports only text/image.
	}
	if caps.Reasoning {
		caps.ThinkingLevelMap = map[string]string{"off": "none"}
		for _, effort := range r.Efforts {
			switch effort {
			case "minimal", "low", "medium", "high", "xhigh", "max":
				caps.ThinkingLevelMap[effort] = effort
			default:
				return nil, errors.New("Splash reported an invalid reasoning effort")
			}
		}
	}
	template, _ := status["chat_template"].(map[string]any)
	laterSystem, ok := laterSystemCompatibility(template["later_system"])
	if !ok {
		return nil, errors.New("Splash did not report usable chat-template compatibility")
	}
	caps.SupportsMidConvoSystemMessages = laterSystem
	// Bind actual values, including the native modalities Pi cannot register.
	efforts := slices.Clone(r.Efforts)
	slices.Sort(efforts)
	data, _ := json.Marshal([]any{id, contextWindow, modalities, thinks, efforts, defaultEffort, laterSystem, DefaultOutputCeiling})
	h := sha256.Sum256(data)
	caps.Fingerprint = hex.EncodeToString(h[:])
	return caps, nil
}

func laterSystemCompatibility(v any) (supported bool, known bool) {
	switch v := v.(type) {
	case string:
		switch v {
		case "native", "patched":
			return true, true
		case "unsupported":
			return false, true
		}
	case map[string]any:
		if len(v) == 0 {
			return false, false
		}
		supported = true
		for _, value := range v {
			if _, ok := value.(string); !ok {
				return false, false
			}
			yes, known := laterSystemCompatibility(value)
			if !known {
				return false, false
			}
			supported = supported && yes
		}
		return supported, true
	}
	return false, false
}

// Backend owns one llama-swap process launched from a manager-rendered private
// snapshot. All inference goes through this backend's loopback origin; passive
// identity observation dials the expanded proxy target directly, without
// forwarding any credential.
type Backend struct {
	cfg *Config

	// RuntimeDir is the private runtime directory (0700) holding the snapshot
	// and descriptor. Defaults to $HOME/.pi/agent/splash.
	RuntimeDir string
	// SwapBin is the llama-swap executable name/path; launched as argv, never
	// through a shell. Defaults to "llama-swap" resolved from PATH.
	SwapBin string

	origin     string
	token      string
	client     *http.Client
	proc       *exec.Cmd
	launch     func(ctx context.Context, argv []string, env []string) (*exec.Cmd, error)
	readyProbe func(ctx context.Context, origin string) error

	startTimeout time.Duration
	stopTimeout  time.Duration
}

// NewBackend prepares a backend from a validated config. It generates the
// private upstream credential and validates the config contract.
func NewBackend(cfg *Config) *Backend {
	token, err := randomHex(32)
	if err != nil {
		// randomHex only fails if the system CSPRNG fails; that is fatal.
		panic(fmt.Sprintf("cannot generate upstream credential: %v", err))
	}
	b := &Backend{
		cfg:          cfg,
		token:        token,
		client:       loopbackClient(),
		startTimeout: 20 * time.Second,
		stopTimeout:  5 * time.Second,
	}
	if cfg != nil {
		_ = cfg.Validate()
	}
	return b
}

// Origin returns the loopback origin of the running backend, or "" before
// Start.
func (b *Backend) Origin() string { return b.origin }

// renderSnapshot renders the private, manager-controlled snapshot document.
// JSON is YAML-compatible; the shape is strict: manager-controlled apiKeys
// macro, captures disabled, no peers/selectors/hooks, /ready checks, exact
// per-model metadata, and useModelName only when configured.
func renderSnapshot(cfg *Config, keyEnv string, startPort int) ([]byte, error) {
	if cfg == nil {
		return nil, errors.New("snapshot requires a config")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	models := make(map[string]any, len(cfg.Models))
	for _, m := range cfg.Models {
		entry := map[string]any{
			"cmd":           m.Cmd,
			"checkEndpoint": endpointOrDefault(m.CheckEndpoint),
			"metadata":      map[string]any{"splash_model_id": m.SplashModelID},
			// Manager-controlled per model (v286 api-keys-and-auth): stops
			// llama-swap from forwarding the private upstream credential to
			// the Splash child. Never sourced from user YAML.
			"disablePassthroughAuth": true,
		}
		if m.UseModelName != "" {
			entry["useModelName"] = m.UseModelName
		}
		models[m.ID] = entry
	}
	doc := map[string]any{
		"apiKeys":       []any{"${env." + keyEnv + "}"},
		"captureBuffer": 0,
		"models":        models,
	}
	if cfg.HealthCheckTimeout > 0 {
		doc["healthCheckTimeout"] = cfg.HealthCheckTimeout
	}
	if startPort > 0 {
		doc["startPort"] = startPort
	}
	raw, err := json.Marshal(doc) // Go marshals map keys sorted: deterministic
	if err != nil {
		return nil, fmt.Errorf("cannot encode snapshot: %w", err)
	}
	return append(raw, '\n'), nil
}

func endpointOrDefault(ep string) string {
	if strings.TrimSpace(ep) == "" {
		return "/ready"
	}
	return ep
}

// Start renders the private snapshot, spawns the owned llama-swap process as
// argv (no shell), and waits for the listener to become usable.
func (b *Backend) Start(ctx context.Context) error {
	if b.proc != nil {
		return ErrAlreadyRunning
	}
	dir := b.runtimeDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("cannot create runtime directory %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("cannot secure runtime directory %s: %w", dir, err)
	}
	snapshot, err := renderSnapshot(b.cfg, UpstreamKeyEnv, b.cfg.StartPort)
	if err != nil {
		return err
	}
	snapshotPath := filepath.Join(dir, SnapshotFileName)
	if err := writePrivateFile(snapshotPath, snapshot); err != nil {
		return fmt.Errorf("cannot write private snapshot %s: %w", snapshotPath, err)
	}
	port, err := pickFreePort()
	if err != nil {
		return fmt.Errorf("cannot allocate a private loopback port: %w", err)
	}
	bin := b.SwapBin
	if bin == "" {
		bin = "llama-swap"
	}
	argv := []string{bin, "-config", snapshotPath, "-listen", fmt.Sprintf("127.0.0.1:%d", port)}
	env := b.childEnv(dir)
	launch := b.launch
	if launch == nil {
		launch = defaultLaunch
	}
	cmd, err := launch(ctx, argv, env)
	if err != nil {
		return fmt.Errorf("cannot launch %s: %w", bin, err)
	}
	if cmd.Process == nil {
		// defaultLaunch sets SysProcAttr; a custom seam may not. Ensure the
		// child cannot outlive us unexpectedly.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("cannot start %s: %w", bin, err)
	}
	b.proc = cmd
	b.origin = fmt.Sprintf("http://127.0.0.1:%d", port)
	probe := b.readyProbe
	if probe == nil {
		probe = b.waitReady
	}
	probeCtx, cancel := context.WithTimeout(ctx, b.startTimeout)
	defer cancel()
	if err := probe(probeCtx, b.origin); err != nil {
		b.killGroup(syscall.SIGKILL)
		_ = cmd.Wait()
		b.proc = nil
		b.origin = ""
		return fmt.Errorf("backend did not become ready at %s: %w", b.origin, err)
	}
	return nil
}

// Stop drains nothing by itself: it signals the owned process group, waits a
// bounded time, escalates to SIGKILL, and reaps. It never signals unrelated
// processes and never touches a discovered PID from a stale descriptor.
func (b *Backend) Stop(_ context.Context) error {
	if b.proc == nil {
		return nil
	}
	cmd := b.proc
	b.killGroup(syscall.SIGTERM)
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	select {
	case <-exited:
		b.proc = nil
		b.origin = ""
		return nil
	case <-time.After(b.stopTimeout):
	}
	b.killGroup(syscall.SIGKILL)
	select {
	case <-exited:
		b.proc = nil
		b.origin = ""
		return nil
	case <-time.After(b.stopTimeout):
		return fmt.Errorf("owned backend process %d did not exit after SIGKILL", cmd.Process.Pid)
	}
}

func (b *Backend) killGroup(sig syscall.Signal) {
	if b.proc == nil || b.proc.Process == nil {
		return
	}
	_ = syscall.Kill(-b.proc.Process.Pid, sig) // negative PID = process group
}

// childEnv builds the explicit allowlisted environment for the owned child:
// PATH for binary resolution, HOME pinned to the private runtime directory
// (isolating child state), and the manager-generated upstream credential.
// No ambient provider/cloud credentials are inherited.
func (b *Backend) childEnv(homeDir string) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + homeDir,
		UpstreamKeyEnv + "=" + b.token,
	}
}

func (b *Backend) runtimeDir() string {
	if b.RuntimeDir != "" {
		return b.RuntimeDir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, ".pi", "agent", "splash")
}

func defaultLaunch(_ context.Context, argv []string, env []string) (*exec.Cmd, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd, nil
}

// waitReady polls the authenticated catalog until the listener serves or the
// context deadline expires.
func (b *Backend) waitReady(ctx context.Context, _ string) error {
	deadline := time.Now().Add(20 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		_, _, lastErr = b.do(ctx, http.MethodGet, "/v1/models", nil, true)
		if lastErr == nil {
			return nil
		}
		select {
		case <-time.After(200 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if lastErr == nil {
		lastErr = errors.New("timeout")
	}
	return lastErr
}

func pickFreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		return 0, err
	}
	return port, nil
}

func writePrivateFile(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Chmod(path, 0o600)
}

// loopbackClient returns an HTTP client that pins dials to loopback IPs,
// resolves "localhost" to 127.0.0.1, and refuses every redirect.
func loopbackClient() *http.Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if host == "localhost" {
				host = "127.0.0.1"
			}
			ip := net.ParseIP(host)
			if ip == nil || !ip.IsLoopback() {
				return nil, fmt.Errorf("refusing non-loopback dial target %q", addr)
			}
			d := net.Dialer{Timeout: 5 * time.Second}
			return d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		},
		TLSHandshakeTimeout: 5 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return errRedirect
		},
	}
}

// get performs an authenticated GET against the backend origin.
func (b *Backend) get(ctx context.Context, path string) (int, []byte, error) {
	return b.do(ctx, http.MethodGet, path, nil, true)
}

// getAnon performs an unauthenticated GET (passive upstream observation).
func (b *Backend) getAnon(ctx context.Context, url string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := readCapped(resp.Body, maxErrorBody)
	return resp.StatusCode, body, err
}

const maxErrorBody = 64 * 1024

func readCapped(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("response body exceeds size limit")
	}
	return data, err
}

func (b *Backend) do(ctx context.Context, method, path string, body []byte, authed bool) (int, []byte, error) {
	url := b.origin + path
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if authed {
		req.Header.Set("Authorization", "Bearer "+b.token)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := readCapped(resp.Body, maxErrorBody)
	if err != nil {
		return resp.StatusCode, data, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, data, fmt.Errorf("%s %s returned %d: %s", method, path, resp.StatusCode, truncate(string(data), 200))
	}
	return resp.StatusCode, data, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// Running returns llama-swap's authenticated running-state list. Keys are
// matched exactly (canonical lowercase); any case variant of a canonical
// key is rejected so it cannot alias/overwrite the authoritative field.
func (b *Backend) Running(ctx context.Context) ([]RunningEntry, error) {
	_, data, err := b.get(ctx, "/running")
	if err != nil {
		return nil, fmt.Errorf("cannot read /running from %s: %w", b.origin, err)
	}
	generic, err := decodeStrictJSON(data, false)
	if err != nil {
		return nil, fmt.Errorf("malformed /running response: %w", err)
	}
	root, ok := generic.(map[string]any)
	if !ok {
		return nil, errors.New("malformed /running response: not an object")
	}
	for k := range root {
		if strings.EqualFold(k, "running") && k != "running" {
			return nil, fmt.Errorf("malformed /running response: non-canonical key %q", k)
		}
	}
	raw, ok := root["running"]
	if !ok {
		return nil, errors.New("malformed /running response: missing running array")
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, errors.New("malformed /running response: running is not an array")
	}
	out := make([]RunningEntry, 0, len(arr))
	for i, item := range arr {
		entry, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("malformed /running response: entry %d is not an object", i)
		}
		var e RunningEntry
		for k, v := range entry {
			field, canonical := "", false
			switch strings.ToLower(k) {
			case "model": field, canonical = "model", k == "model"
			case "state": field, canonical = "state", k == "state"
			case "proxy": field, canonical = "proxy", k == "proxy"
			case "cmd": field, canonical = "cmd", k == "cmd"
			}
			if field == "" {
				continue // unknown extra fields are ignored
			}
			if !canonical {
				return nil, fmt.Errorf("malformed /running response: entry %d non-canonical key %q", i, k)
			}
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("malformed /running response: entry %d field %q is not a string", i, field)
			}
			switch field {
			case "model": e.Model = s
			case "state": e.State = s
			case "proxy": e.Proxy = s
			case "cmd": e.Cmd = s
			}
		}
		out = append(out, e)
	}
	return out, nil
}

// WarmModel performs the intentional load of one model via the tagged
// /upstream/<id>/ready route. This is the only path that may start a model;
// passive observation never uses tagged routes.
func (b *Backend) WarmModel(ctx context.Context, canonicalID string) error {
	if !canonicalIDPattern.MatchString(canonicalID) {
		return fmt.Errorf("model id %q is not canonical", canonicalID)
	}
	_, _, err := b.get(ctx, "/upstream/"+canonicalID+"/ready")
	if err != nil {
		return fmt.Errorf("warming model %q via tagged ready route: %w", canonicalID, err)
	}
	return nil
}

// NativeDrainState passively observes the native engine behind the
// authenticated /running list — a fresh observation for the drain decision
// that never loads anything and never uses tagged routes. It inspects EVERY
// live model the backend reports, regardless of any cached ready ID: a failed
// or skipped warm-up can leave the engine running with no ready model known to
// the manager. Returns (idle, known); known=false means the observation could
// not be completed safely (unreachable /running, missing or invalid proxy
// target, unreachable/malformed status, missing/fractional/negative work
// count) and the caller must fail closed. An empty successful /running list is
// safely idle; every reported model must positively show zero work.
func (b *Backend) NativeDrainState(ctx context.Context) (idle bool, known bool) {
	entries, err := b.Running(ctx)
	if err != nil {
		return false, false
	}
	if len(entries) == 0 {
		return true, true
	}
	for _, e := range entries {
		if e.Proxy == "" {
			return false, false
		}
		if err := ValidateOrigin(e.Proxy); err != nil {
			return false, false
		}
		code, data, err := b.getAnon(ctx, strings.TrimRight(e.Proxy, "/")+"/status")
		if err != nil || code != 200 {
			return false, false
		}
		// Typed integer decoding with UseNumber: every JSON value stays a
		// json.Number token, so a quoted count (\"0\"), a fraction, an exponent
		// (1e-400), a negative, or an overflow all fail the type check / integer
		// parse below instead of coercing silently to zero. decodeStrictJSON
		// also rejects duplicate keys at any depth and trailing bytes.
		generic, err := decodeStrictJSON(data, true)
		if err != nil {
			return false, false
		}
		status, ok := generic.(map[string]any)
		if !ok {
			return false, false
		}
		if !freshSplashStatus(status) {
			return false, false
		}
		count, ok := status["active_requests"].(json.Number)
		if !ok {
			return false, false
		}
		n, err := strconv.ParseInt(count.String(), 10, 64)
		if err != nil || n < 0 {
			return false, false
		}
		if n > 0 {
			return false, true // known and busy
		}
	}
	return true, true
}

func freshSplashStatus(status map[string]any) bool {
	transport, _ := status["transport"].(map[string]any)
	stale, known := transport["status_stale"].(bool)
	return known && !stale
}

// VerifyReadyModel confirms the exact ready identity of canonicalID against
// the actual upstream: authenticated /running for the expanded proxy target,
// then passive unauthenticated direct loopback GET /ready, /status, and
// /v1/models on that target. No credential is forwarded to the Splash child.
func (b *Backend) VerifyReadyModel(ctx context.Context, canonicalID, expectedSplashID string) (VerifiedModel, error) {
	vm := VerifiedModel{ID: canonicalID, ActiveRequests: -1}
	if !canonicalIDPattern.MatchString(canonicalID) {
		return vm, fmt.Errorf("model id %q is not canonical", canonicalID)
	}
	entries, err := b.Running(ctx)
	if err != nil {
		return vm, err
	}
	var proxy string
	for _, e := range entries {
		if e.Model == canonicalID {
			if e.State != "ready" {
				return vm, fmt.Errorf("model %q state is %q, want ready", canonicalID, e.State)
			}
			proxy = e.Proxy
			break
		}
	}
	if proxy == "" {
		return vm, fmt.Errorf("model %q is not running (no /running entry)", canonicalID)
	}
	if err := ValidateOrigin(proxy); err != nil {
		return vm, fmt.Errorf("model %q proxy target invalid: %w", canonicalID, err)
	}
	base := strings.TrimRight(proxy, "/")
	// Passive readiness: direct loopback, no credentials, no redirects.
	code, data, err := b.getAnon(ctx, base+"/ready")
	if err != nil {
		return vm, fmt.Errorf("upstream %s /ready observation failed: %w", canonicalID, err)
	}
	var ready struct {
		Status string `json:"status"`
	}
	if code != 200 || json.Unmarshal(data, &ready) != nil || ready.Status != "ready" {
		return vm, fmt.Errorf("upstream %s did not report ready", canonicalID)
	}
	// Passive native status: exact Splash model identity + work count.
	code, data, err = b.getAnon(ctx, base+"/status")
	if err != nil {
		return vm, fmt.Errorf("upstream %s /status observation failed: %w", canonicalID, err)
	}
	if code != 200 {
		return vm, fmt.Errorf("upstream %s /status returned %d", canonicalID, code)
	}
	var status map[string]any
	if err := json.Unmarshal(data, &status); err != nil {
		return vm, fmt.Errorf("upstream %s /status is not JSON: %w", canonicalID, err)
	}
	if !freshSplashStatus(status) {
		return vm, fmt.Errorf("upstream %s /status freshness is not confirmed", canonicalID)
	}
	vm.Status = status
	observedID := splashStatusModelID(status)
	if observedID == "" {
		return vm, fmt.Errorf("upstream %s /status does not report a model identity", canonicalID)
	}
	if observedID != expectedSplashID {
		return vm, fmt.Errorf("upstream %s reports model %q, want %q", canonicalID, observedID, expectedSplashID)
	}
	vm.SplashModelID = expectedSplashID
	if v, ok := status["active_requests"]; ok {
		if f, ok := v.(float64); ok && f >= 0 {
			vm.ActiveRequests = int(f)
		}
	}
	// Passive catalog: exact Splash ID with splash ownership.
	code, data, err = b.getAnon(ctx, base+"/v1/models")
	if err != nil {
		return vm, fmt.Errorf("upstream %s catalog observation failed: %w", canonicalID, err)
	}
	if code != 200 {
		return vm, fmt.Errorf("upstream %s catalog returned %d", canonicalID, code)
	}
	var catalog struct {
		Data []struct {
			ID            string           `json:"id"`
			OwnedBy       string           `json:"owned_by"`
			ContextLength int              `json:"context_length"`
			Modalities    []string         `json:"input_modalities"`
			Reasoning     *splashReasoning `json:"reasoning"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &catalog); err != nil {
		return vm, fmt.Errorf("upstream %s catalog is not JSON: %w", canonicalID, err)
	}
	found := false
	for _, m := range catalog.Data {
		vm.ModelIDs = append(vm.ModelIDs, m.ID)
		if m.ID == expectedSplashID {
			if m.OwnedBy != "splash" {
				return vm, fmt.Errorf("upstream %s advertises %q with owner %q, want splash", canonicalID, m.ID, m.OwnedBy)
			}
			if found {
				return vm, fmt.Errorf("upstream %s advertised a duplicate model %q", canonicalID, m.ID)
			}
			caps, err := verifiedCapabilitiesForSplash(m.ID, m.ContextLength, m.Modalities, m.Reasoning, status)
			if err != nil {
				return vm, fmt.Errorf("upstream %s: %w", canonicalID, err)
			}
			vm.Capabilities = caps
			found = true
		}
	}
	if !found {
		return vm, fmt.Errorf("upstream %s catalog does not advertise model %q", canonicalID, expectedSplashID)
	}
	return vm, nil
}

// splashStatusModelID extracts the instance model identity from an actual
// Splash /status document (top-level "model" or nested "instance.model").
func splashStatusModelID(status map[string]any) string {
	if v, ok := status["model"].(string); ok && v != "" {
		return v
	}
	if instance, ok := status["instance"].(map[string]any); ok {
		if v, ok := instance["model"].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// ProxyChat streams one chat completion through the backend, copying the
// response body byte-for-byte (SSE pass-through) and propagating cancellation.
// It never captures or stores bodies.
func (b *Backend) ProxyChat(ctx context.Context, payload []byte, w io.Writer) error {
	if b.origin == "" {
		return errors.New("backend has no origin (Start first)")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.origin+"/v1/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+b.token)
	resp, err := b.client.Do(req)
	if err != nil {
		return fmt.Errorf("chat request to %s failed: %w", b.origin, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := readCapped(resp.Body, maxErrorBody)
		return fmt.Errorf("chat request returned %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	// Pass-through copy: cancellation of ctx aborts the copy and cancels the
	// upstream request via the request context.
	if _, err := io.Copy(w, resp.Body); err != nil {
		return fmt.Errorf("chat stream interrupted: %w", err)
	}
	return nil
}
