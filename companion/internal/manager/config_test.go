package manager

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeConfig drops a config file under a temporary root and returns its path.
func writeConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "llama-swap.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const exampleBody = `apiKeys:
  - "${env.SPLASH_MAN_UPSTREAM_KEY}"
captureBuffer: 0
healthCheckTimeout: 15
models:
  planner:
    cmd: splash serve planner --offline
    checkEndpoint: /ready
    metadata:
      splash_model_id: splash-planner-model
  implementer:
    cmd: splash serve implementer --offline
    checkEndpoint: /ready
    metadata:
      splash_model_id: splash-implementer-model
`

func TestResolveConfigPathDefaultUnderHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(ConfigPathEnv, "")
	got, err := ResolveConfigPath("")
	if err != nil {
		t.Fatalf("ResolveConfigPath() error = %v", err)
	}
	want := filepath.Join(home, ".pi", "agent", "splash", "llama-swap.yaml")
	if got != want {
		t.Fatalf("default config path = %q, want %q", got, want)
	}
}

func TestResolveConfigPathEnvOverrideResolvedToAbsolute(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	rel := filepath.Join(dir, "swap.yaml")
	t.Setenv(ConfigPathEnv, rel) // absolute already; also exercise a relative one below
	got, err := ResolveConfigPath("")
	if err != nil {
		t.Fatalf("ResolveConfigPath() error = %v", err)
	}
	if got != rel {
		t.Fatalf("override path = %q, want %q", got, rel)
	}
	// A relative override resolves against the working directory once.
	cwd := t.TempDir()
	t.Chdir(cwd)
	t.Setenv(ConfigPathEnv, "custom/swap.yaml")
	got, err = ResolveConfigPath("")
	if err != nil {
		t.Fatalf("ResolveConfigPath(relative) error = %v", err)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("relative override not made absolute: %q", got)
	}
	if want := filepath.Join(cwd, "custom", "swap.yaml"); got != want {
		t.Fatalf("relative override = %q, want %q", got, want)
	}
}

func TestResolveConfigPathRejectsMismatchWhileManagerRuns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	running := filepath.Join(t.TempDir(), "running.yaml")
	if _, err := ResolveConfigPath(running); !errors.Is(err, ErrConfigMismatch) {
		t.Fatalf("mismatch invocation err = %v, want %v", err, ErrConfigMismatch)
	}
	// Same file as the running manager is accepted.
	t.Setenv(ConfigPathEnv, running)
	got, err := ResolveConfigPath(running)
	if err != nil {
		t.Fatalf("matching invocation err = %v", err)
	}
	if got != running {
		t.Fatalf("resolved %q, want %q", got, running)
	}
}

func TestParseConfigExampleSubset(t *testing.T) {
	p := writeConfig(t, exampleBody)
	cfg, err := ParseConfig(p)
	if err != nil {
		t.Fatalf("ParseConfig() error = %v", err)
	}
	if cfg.Path != p {
		t.Fatalf("cfg.Path = %q, want %q", cfg.Path, p)
	}
	if len(cfg.Models) != 2 {
		t.Fatalf("models = %d, want 2", len(cfg.Models))
	}
	// Canonical sorted order.
	if cfg.Models[0].ID != "implementer" || cfg.Models[1].ID != "planner" {
		t.Fatalf("model order = [%s %s], want sorted [implementer planner]",
			cfg.Models[0].ID, cfg.Models[1].ID)
	}
	for _, m := range cfg.Models {
		if m.SplashModelID == "" {
			t.Fatalf("model %q lost splash_model_id", m.ID)
		}
		if m.Cmd == "" {
			t.Fatalf("model %q lost cmd", m.ID)
		}
		if m.CheckEndpoint != "/ready" {
			t.Fatalf("model %q checkEndpoint = %q, want /ready", m.ID, m.CheckEndpoint)
		}
	}
	if len(cfg.APIKeys) != 1 || !strings.Contains(cfg.APIKeys[0], "${env.") {
		t.Fatalf("apiKeys = %v, want one env macro reference", cfg.APIKeys)
	}
	if cfg.CaptureBuffer != 0 {
		t.Fatalf("captureBuffer = %d, want 0", cfg.CaptureBuffer)
	}
}

func TestParseConfigRejectsInvalidShapes(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string // substring of the actionable error message
	}{
		{"no models", "apiKeys:\n  - \"k\"\n", "models"},
		{"id with space", "models:\n  bad id:\n    cmd: x\n    metadata:\n      splash_model_id: m\n", "id"},
		{"id leading dot", "models:\n  .hidden:\n    cmd: x\n    metadata:\n      splash_model_id: m\n", "id"},
		{"id too long", "models:\n  " + strings.Repeat("a", 65) + ":\n    cmd: x\n    metadata:\n      splash_model_id: m\n", "id"},
		{"missing splash_model_id", "models:\n  ok-id:\n    cmd: x\n", "splash_model_id"},
		{"empty cmd", "models:\n  ok-id:\n    metadata:\n      splash_model_id: m\n", "cmd"},
		{"captures enabled", "captureBuffer: 5\nmodels:\n  ok-id:\n    cmd: x\n    metadata:\n      splash_model_id: m\n", "capture"},
		{"unsupported block scalar", "models:\n  ok-id:\n    cmd: |\n      something\n    metadata:\n      splash_model_id: m\n", "line"},
		{"unknown top-level key", "logLevel: debug\nmodels:\n  ok-id:\n    cmd: x\n    metadata:\n      splash_model_id: m\n", "unsupported"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeConfig(t, tc.body)
			_, err := ParseConfig(p)
			if err == nil {
				t.Fatalf("ParseConfig() accepted invalid config %q", tc.name)
			}
			if !strings.Contains(strings.ToLower(err.Error()), tc.want) {
				t.Fatalf("error %q does not mention %q", err.Error(), tc.want)
			}
		})
	}
}

func TestParseConfigReadsOptionalScalars(t *testing.T) {
	body := "startPort: 26100\n" + exampleBody // exampleBody carries healthCheckTimeout: 15
	cfg, err := ParseConfig(writeConfig(t, body))
	if err != nil {
		t.Fatalf("ParseConfig() error = %v", err)
	}
	if cfg.StartPort != 26100 {
		t.Fatalf("startPort = %d, want 26100", cfg.StartPort)
	}
	if cfg.HealthCheckTimeout != 15 {
		t.Fatalf("healthCheckTimeout = %d, want 15", cfg.HealthCheckTimeout)
	}
}

func TestParseConfigMissingFileIsActionable(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope.yaml")
	_, err := ParseConfig(missing)
	if err == nil {
		t.Fatal("ParseConfig() accepted a missing file")
	}
	if !strings.Contains(err.Error(), missing) {
		t.Fatalf("error %q does not name the missing path", err.Error())
	}
}

func TestValidateRejectsBadIDs(t *testing.T) {
	cfg := &Config{Models: []ModelEntry{{ID: "has space", SplashModelID: "m", Cmd: "c"}}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate() accepted an invalid canonical id")
	}
	cfg = &Config{Models: nil}
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate() accepted a config without models")
	}
}
