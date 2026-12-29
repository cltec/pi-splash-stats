package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"maps"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// Run dispatches the splash-man CLI. Exit codes: 0 success/stopped, 1
// operational failure, 2 usage. Secrets never appear in output.
func Run(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: splash-man <start|status|stop|pi [-- <pi arguments>...]>")
		return 2
	}
	switch args[0] {
	case "start":
		return cliStart()
	case "status":
		return cliStatus()
	case "stop":
		return cliStop()
	case "pi":
		return cliPi(args[1:])
	case "__serve":
		return serveForeground()
	default:
		fmt.Fprintf(os.Stderr, "splash-man: unknown command %q (expected start, status, stop, or pi)\n", args[0])
		return 2
	}
}

// requireMatchingConfig refuses an invocation whose requested config differs
// from the config an already-running manager recorded: the reuse path must
// enforce the ownership contract instead of silently ignoring an explicit
// PI_SPLASH_SWAP_CONFIG override.
func requireMatchingConfig() error {
	runningPath := ""
	if data, err := os.ReadFile(filepath.Join(managerDir(), ActiveConfigFileName)); err == nil {
		runningPath = strings.TrimSpace(string(data))
	}
	_, err := ResolveConfigPath(runningPath)
	return err
}

// cliStart starts (or reuses) the shared manager as a detached daemon and
// reports its phase. It never loads a model.
func cliStart() int {
	if existing := liveManager(); existing != nil {
		if err := requireMatchingConfig(); err != nil {
			fmt.Fprintf(os.Stderr, "splash-man: %v\n", err)
			return 1
		}
		fmt.Printf("reusing manager at %s (instance %s)\n", existing.Origin, shortID(existing.InstanceID))
		return 0
	}
	if err := spawnManagerFn(); err != nil {
		fmt.Fprintf(os.Stderr, "splash-man: cannot start manager: %v\n", err)
		return 1
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if d := liveManager(); d != nil {
			// Discovery may have found ANOTHER invocation's manager (concurrent
			// start race): enforce the resolved-config match before accepting it.
			if err := requireMatchingConfig(); err != nil {
				fmt.Fprintf(os.Stderr, "splash-man: %v\n", err)
				return 1
			}
			fmt.Printf("manager ready at %s (instance %s)\n", d.Origin, shortID(d.InstanceID))
			return 0
		}
		time.Sleep(100 * time.Millisecond)
	}
	fmt.Fprintln(os.Stderr, "splash-man: manager did not become ready within 10s; check "+filepath.Join(managerDir(), "service.log"))
	return 1
}

// cliStatus is read-only: it reports the observed phase and work counts and
// never wakes anything.
func cliStatus() int {
	d := liveManager()
	if d == nil {
		fmt.Println("phase: stopped")
		return 0
	}
	st, err := fetchState(d)
	if err != nil {
		fmt.Printf("phase: degraded (descriptor at %s does not answer: %v)\n", managerDir(), err)
		return 1
	}
	ready := "none"
	if st.ReadyModelID != nil {
		ready = *st.ReadyModelID
	}
	active := "unknown"
	if st.SplashActive != nil {
		active = fmt.Sprintf("%d", *st.SplashActive)
	}
	fmt.Printf("phase: %s\nready model: %s\ngateway in flight: %d\nsplash active: %s\nrevision: %d\n",
		st.Phase, ready, st.GatewayInFlight, active, st.Revision)
	for _, m := range st.Models {
		verified := "unverified"
		if m.Verified != nil {
			verified = "verified"
		}
		fmt.Printf("  model %s: %s (upstream %s, %s)\n", m.ID, m.Phase, m.UpstreamID, verified)
	}
	return 0
}

// cliStop explicitly drains and stops the managed processes; it never signals
// by descriptor PID and declines (nonzero) when drain times out.
func cliStop() int {
	d := liveManager()
	if d == nil {
		fmt.Println("phase: stopped")
		return 0
	}
	resp, err := d.request(http.MethodPost, "/manager/v1/stop", nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "splash-man: cannot reach manager at %s: %v\n", d.Origin, err)
		return 1
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		fmt.Fprintf(os.Stderr, "splash-man: stop response truncated: %v\n", err)
		return 1
	}
	if resp.ContentLength >= 0 && int64(len(body)) != resp.ContentLength {
		fmt.Fprintf(os.Stderr, "splash-man: stop response incomplete: got %d bytes, Content-Length %d\n", len(body), resp.ContentLength)
		return 1
	}
	if resp.StatusCode != 200 {
		fmt.Fprintf(os.Stderr, "splash-man: stop declined (%d): %s\n", resp.StatusCode, strings.TrimSpace(string(body)))
		return 1
	}
	var ack map[string]any
	if err := json.Unmarshal(body, &ack); err != nil || ack["phase"] != "stopped" {
		fmt.Fprintf(os.Stderr, "splash-man: stop response not a complete ack: %s\n", strings.TrimSpace(string(body)))
		return 1
	}
	fmt.Println("phase: stopped (drained)")
	return 0
}

// headlessArg reports whether the pinned Pi 1.6.0 argv selects a headless
// operation mode (JSON/RPC protocol stream or print mode), where management
// effects are forbidden by design: no supervisor spawn, no warm-up, no manager
// output on stdout/Pi's stream.
//
// Pin note (Pi 1.6.0 argument parsing): `--mode` accepts ONLY the space form
// with a following non-dash value of exactly text|json|rpc (case-sensitive);
// `--mode=value` is NOT parsed as a mode by the pin (it becomes an
// unrecognized argument and Pi runs its default interactive mode), so it must
// not bypass management here. Print mode is `-p`/`--print`. `--mode text`,
// bare invocations, and everything else stay on the interactive managed path.
func headlessArg(args []string) bool {
	for i, a := range args {
		switch {
		case a == "-p" || a == "--print":
			return true
		case a == "--mode":
			if i+1 < len(args) {
				if v := args[i+1]; v == "json" || v == "rpc" {
					return true
				}
			}
		}
	}
	return false
}

// runPi launches Pi with the given argv/env and follows its exit status and
// terminal signals. Shared by the managed and headless pass-through paths; the
// shared manager is never signalled here.
func runPi(piBin string, argv []string, env []string) int {
	cmd := newCmd(piBin, argv...)
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "splash-man: cannot launch %q from PATH: %v\n", piBin, err)
		return 1
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		for sig := range sigCh {
			_ = cmd.Process.Signal(sig)
		}
	}()
	waitErr := cmd.Wait()
	signal.Stop(sigCh)
	return exitStatusOf(waitErr)
}

// piBin resolves the Pi binary: the SPLASH_MAN_PI_BIN override when set,
// otherwise "pi" from PATH.
func piBin() string {
	if p := os.Getenv("SPLASH_MAN_PI_BIN"); p != "" {
		return p
	}
	return "pi"
}

// cliPi launches Pi against the managed model. User arguments are preserved
// verbatim as separate argv elements; provider/model are injected only when
// absent. Pi's exit status and signals are followed without signalling the
// shared manager. Headless invocations (JSON/RPC/print) pass through with no
// management effects at all.
func cliPi(userArgs []string) int {
	if headlessArg(userArgs) {
		// Headless pass-through: exact user argv, allowlisted Pi env, no
		// descriptor read, no spawn, no warm, no manager output. Headless may
		// use the user's own provisioned Pi config via HOME.
		return runPi(piBin(), userArgs, baseChildEnv())
	}
	if liveManager() == nil {
		if code := cliStart(); code != 0 {
			return code
		}
	}
	// Re-check after ANY discovery, including the spawn-then-poll path: the
	// winner found there may record a different config than this invocation
	// requested; silent reuse of a mismatching manager is never allowed.
	if err := requireMatchingConfig(); err != nil {
		fmt.Fprintf(os.Stderr, "splash-man: %v\n", err)
		return 1
	}
	d := liveManager()
	if d == nil {
		fmt.Fprintln(os.Stderr, "splash-man: manager is not running")
		return 1
	}
	st, err := fetchState(d)
	if err != nil {
		fmt.Fprintf(os.Stderr, "splash-man: cannot read manager state: %v\n", err)
		return 1
	}
	modelID := ""
	if st.ReadyModelID != nil {
		modelID = *st.ReadyModelID
	}
	if modelID == "" && len(st.Models) > 0 {
		modelID = st.Models[0].ID
	}
	if modelID == "" {
		fmt.Fprintln(os.Stderr, "splash-man: no managed models configured; see companion/llama-swap.example.yaml")
		return 1
	}
	if err := ensureModelReady(d, modelID); err != nil {
		fmt.Fprintf(os.Stderr, "splash-man: cannot verify model %q: %v\n", modelID, err)
		return 1
	}
	// Refresh AFTER verification: the launch descriptor must carry the
	// manager-proven capability fields, never placeholders.
	st, err = fetchState(d)
	if err != nil {
		fmt.Fprintf(os.Stderr, "splash-man: cannot read verified state: %v\n", err)
		return 1
	}
	if st.ReadyModelID != nil && *st.ReadyModelID != "" {
		modelID = *st.ReadyModelID
	}
	argv := BuildPiArgv(userArgs, "splash-manager", modelID)
	env := LaunchEnv(Descriptor{Schema: DescriptorSchema, InstanceID: d.InstanceID,
		Origin: d.Origin, Token: d.Token}, modelID, true, baseChildEnv(),
		verifiedCapabilities(st))
	return runPi(piBin(), argv, env)
}

func exitStatusOf(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if code := ee.ProcessState.ExitCode(); code >= 0 {
			return code
		}
	}
	return 1
}

// BuildPiArgv returns the Pi argv: user arguments verbatim, with --provider
// and --model appended only when the user did not supply them.
func BuildPiArgv(userArgs []string, provider, model string) []string {
	out := append([]string{}, userArgs...)
	if !hasFlag(out, "--provider") {
		out = append(out, "--provider", provider)
	}
	if !hasFlag(out, "--model") {
		out = append(out, "--model", model)
	}
	return out
}

// verifiedCapabilities extracts the manager-proven capability fields for the
// launch descriptor; nil when the manager has not verified them (no placeholders).
func verifiedCapabilities(st StateResponse) map[string]any {
	for _, m := range st.Models {
		if st.ReadyModelID != nil && m.ID == *st.ReadyModelID && m.Verified != nil {
			v := m.Verified
			out := map[string]any{
				"contextWindow":                  v.ContextWindow,
				"input":                           append([]string{}, v.Input...),
				"reasoning":                       v.Reasoning,
				"maxTokens":                       v.MaxTokens,
				"fingerprint":                     v.Fingerprint,
				"supportsMidConvoSystemMessages": v.SupportsMidConvoSystemMessages,
			}
			if len(v.ThinkingLevelMap) > 0 {
				out["thinkingLevelMap"] = maps.Clone(v.ThinkingLevelMap)
			}
			return out
		}
	}
	return nil
}

func hasFlag(args []string, flag string) bool {
	for _, a := range args {
		if a == flag {
			return true
		}
	}
	return false
}

// LaunchEnv builds the child-only environment: an explicit allowlist plus the
// launch contract (SPLASH_MAN_LAUNCH JSON and SPLASH_MAN_TOKEN bearer). The
// parent environment is never modified or leaked.
func LaunchEnv(d Descriptor, modelID string, verified bool, base []string, capabilities map[string]any) []string {
	launchDoc := map[string]any{
		"schema":     d.Schema,
		"instanceId": d.InstanceID,
		"origin":     d.Origin,
		"modelId":    modelID,
		"verified":   verified,
	}
	if capabilities != nil {
		launchDoc["capabilities"] = capabilities
	}
	launch, _ := json.Marshal(launchDoc)
	env := append([]string{}, base...)
	env = append(env,
		"SPLASH_MAN_LAUNCH="+string(launch),
		"SPLASH_MAN_TOKEN="+d.Token,
	)
	return env
}

// baseChildEnv is the explicit environment allowlist for launched children:
// PATH for resolution, HOME for state, and the config override when set. No
// ambient provider/cloud credentials are inherited.
func baseChildEnv() []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
	}
	if home := os.Getenv("HOME"); home != "" {
		env = append(env, "HOME="+home)
	}
	if v := os.Getenv(ConfigPathEnv); v != "" {
		env = append(env, ConfigPathEnv+"="+v)
	}
	// Isolation-critical: the launched Pi must share this run's agent dir
	// (settings/extensions), never the user's default one.
	if v := os.Getenv("PI_CODING_AGENT_DIR"); v != "" {
		env = append(env, "PI_CODING_AGENT_DIR="+v)
	}
	return env
}

func managerDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, ".pi", "agent", "splash")
}

type managerHandle struct {
	Origin     string
	Token      string
	InstanceID string
}

func newCmd(name string, args ...string) *exec.Cmd {
	return exec.Command(name, args...)
}

// liveManager returns the descriptor of a manager that answers hello with the
// descriptor's own identity, or nil. It never signals the recorded PID.
// liveManagerFn is the discovery seam tests use to exercise the wait/discovery
// path deterministically without detached processes; production leaves it nil.
var liveManagerFn func() *managerHandle

// spawnManagerFn is the spawn seam for the same reason; production spawns the
// real detached daemon.
var spawnManagerFn = spawnDetachedServe

func liveManager() *managerHandle {
	if liveManagerFn != nil {
		return liveManagerFn()
	}
	return discoverLiveManager()
}

func discoverLiveManager() *managerHandle {
	dir := managerDir()
	d, err := LoadDescriptor(dir)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if !helloMatches(ctx, d.Origin, d.InstanceID) {
		return nil
	}
	return &managerHandle{Origin: d.Origin, Token: d.Token, InstanceID: d.InstanceID}
}

func fetchState(d *managerHandle) (StateResponse, error) {
	resp, err := d.request(http.MethodGet, "/manager/v1/state", nil)
	if err != nil {
		return StateResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return StateResponse{}, fmt.Errorf("state returned %d", resp.StatusCode)
	}
	var st StateResponse
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return StateResponse{}, err
	}
	return st, nil
}

// ensureModelReady asks the manager to warm+verify one model (internal
// authenticated endpoint; the protocol's public surface is unchanged).
func ensureModelReady(d *managerHandle, modelID string) error {
	body := strings.NewReader(`{"modelId":` + jsonQuote(modelID) + `}`)
	resp, err := d.request(http.MethodPost, "/manager/v1/ensure_ready", body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return nil
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func (d *managerHandle) request(method, path string, body io.Reader) (*http.Response, error) {
	// Never reconnect or retry a credentialed request on an unverified socket.
	client := loopbackClient()
	defer client.CloseIdleConnections()
	transport := client.Transport.(*http.Transport)
	dial := transport.DialContext
	var dialed atomic.Bool
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if !dialed.CompareAndSwap(false, true) {
			return nil, errors.New("manager connection changed after hello")
		}
		return dial(ctx, network, addr)
	}
	if !probeHello(context.Background(), client, d.Origin, d.InstanceID) {
		return nil, errors.New("manager hello did not match descriptor")
	}
	req, err := http.NewRequest(method, d.Origin+path, body)
	if err != nil {
		return nil, err
	}
	req.Close = true
	req.Header.Set("Authorization", "Bearer "+d.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return client.Do(req)
}

func shortID(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

// spawnDetachedServe starts the manager daemon in a new session so it
// outlives this CLI invocation; its log is private (0600).
func spawnDetachedServe() error {
	dir := managerDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	logPath := filepath.Join(dir, "service.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	cmd := newCmd(os.Args[0], "__serve")
	cmd.Env = append(baseChildEnv(), "SPLASH_MAN_HELPER=")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Stdin = nil
	return cmd.Start()
}

// serveForeground runs the manager until terminated; used by __serve.
func serveForeground() int {
	cfgPath, err := ResolveConfigPath("")
	if err != nil {
		fmt.Fprintf(os.Stderr, "splash-man: %v\n", err)
		return 1
	}
	cfg, err := ParseConfig(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "splash-man: %v\n", err)
		return 1
	}
	svc := NewService(cfg)
	if err := svc.Start(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "splash-man: %v\n", err)
		return 1
	}
	fmt.Printf("manager listening on %s\n", svc.Origin())
	stopped := make(chan struct{})
	svc.SetOnStopped(func() { close(stopped) })
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	// The daemon exits on a terminal signal OR on an authenticated stop;
	// Shutdown is idempotent, so the already-stopped case is a clean 0.
	select {
	case <-sigCh:
	case <-stopped:
	}
	signal.Stop(sigCh)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := svc.Shutdown(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "splash-man: shutdown: %v\n", err)
		return 1
	}
	return 0
}
