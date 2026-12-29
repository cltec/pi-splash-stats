// Package manager implements the splash-man shared service: configuration,
// runtime descriptor ownership, the owned llama-swap supervisor, admission,
// and the authenticated loopback HTTP surface. Standard library only.
package manager

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ConfigPathEnv overrides the default config location for one invocation.
const ConfigPathEnv = "PI_SPLASH_SWAP_CONFIG"

// DefaultConfigRelPath is the user-managed config location under $HOME.
const DefaultConfigRelPath = ".pi/agent/splash/llama-swap.yaml"

// ErrConfigMismatch reports an invocation that names a different config file
// while a manager is already running with another one.
var ErrConfigMismatch = errors.New("config mismatch: manager is already running with a different config file")

// canonicalIDPattern is the short canonical picker ID contract:
// [A-Za-z0-9][A-Za-z0-9._-]{0,63}.
var canonicalIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// supportedTopLevelKeys is the strict allowlist of top-level config keys.
var supportedTopLevelKeys = []string{"apiKeys", "captureBuffer", "healthCheckTimeout", "startPort", "models"}

// ModelEntry is one validated Splash child definition from the config.
type ModelEntry struct {
	ID            string // canonical picker ID (map key)
	Cmd           string // command line, launched as argv without a shell
	CheckEndpoint string // readiness path; defaults to /ready
	SplashModelID string // metadata.splash_model_id: expected real Splash ID
	UseModelName  string // optional: upstream model name when it differs from the picker ID
}

// supportedModelKeys is the strict per-model allowlist for the snapshot.
var supportedModelKeys = []string{"cmd", "checkEndpoint", "metadata", "useModelName"}

// Config is the validated subset of a llama-swap YAML config the manager
// supports. Parsing is strict: anything outside the supported grammar is an
// actionable error rather than a silent misread.
type Config struct {
	Path               string // absolute resolved source path (never written)
	APIKeys            []string
	CaptureBuffer      int // must be 0: captures disabled
	HealthCheckTimeout int
	StartPort          int          // 0 = llama-swap default (5800)
	Models             []ModelEntry // sorted by canonical ID
}

// ResolveConfigPath returns the absolute config path for this invocation.
// runningPath is the config path recorded by an already-running manager (""
// when none); a different requested file is rejected with ErrConfigMismatch.
func ResolveConfigPath(runningPath string) (string, error) {
	raw := strings.TrimSpace(os.Getenv(ConfigPathEnv))
	if raw == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot resolve home directory for default config %s: %w", DefaultConfigRelPath, err)
		}
		raw = filepath.Join(home, filepath.FromSlash(DefaultConfigRelPath))
	} else if !filepath.IsAbs(raw) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("cannot resolve working directory for relative config override: %w", err)
		}
		raw = filepath.Join(cwd, raw)
	}
	resolved := filepath.Clean(raw)
	if runningPath != "" {
		if filepath.Clean(runningPath) != resolved {
			return "", fmt.Errorf("%w (running: %s; requested: %s)", ErrConfigMismatch, runningPath, resolved)
		}
	}
	return resolved, nil
}

// ParseConfig reads and validates the supported YAML subset at path.
func ParseConfig(path string) (*Config, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve config path %q: %w", path, err)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, fmt.Errorf("cannot read Splash config %s: %w (create it from companion/llama-swap.example.yaml)", abs, err)
	}
	doc, err := parseYAMLSubset(string(data))
	if err != nil {
		return nil, fmt.Errorf("invalid Splash config %s: %w", abs, err)
	}
	cfg := &Config{Path: abs}
	for key, node := range doc.values {
		switch key {
		case "apiKeys":
			seq, ok := node.([]any)
			if !ok {
				return nil, fmt.Errorf("%s: key %q must be a list", abs, key)
			}
			for _, item := range seq {
				s, ok := item.(string)
				if !ok || strings.TrimSpace(s) == "" {
					return nil, fmt.Errorf("%s: apiKeys entries must be non-empty strings (use ${env.NAME} macros, not literal secrets in argv)", abs)
				}
				cfg.APIKeys = append(cfg.APIKeys, s)
			}
		case "captureBuffer":
			n, err := asInt(node)
			if err != nil || n != 0 {
				return nil, fmt.Errorf("%s: captureBuffer must be 0 (captures disabled; request/response bodies are never stored)", abs)
			}
			cfg.CaptureBuffer = 0
		case "healthCheckTimeout":
			n, err := asInt(node)
			if err != nil || n < 0 {
				return nil, fmt.Errorf("%s: healthCheckTimeout must be a non-negative integer", abs)
			}
			cfg.HealthCheckTimeout = n
		case "startPort":
			n, err := asInt(node)
			if err != nil || n < 0 || n > 65535 {
				return nil, fmt.Errorf("%s: startPort must be an integer in 0..65535", abs)
			}
			cfg.StartPort = n
		case "models":
			models, err := parseModels(abs, node)
			if err != nil {
				return nil, err
			}
			cfg.Models = models
		default:
			return nil, fmt.Errorf("%s line %d: unsupported top-level key %q (supported: %s)",
				abs, doc.lineOf(key), key, strings.Join(supportedTopLevelKeys, ", "))
		}
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", abs, err)
	}
	return cfg, nil
}

// Validate enforces the supported-config contract independent of parsing.
func (c *Config) Validate() error {
	if len(c.Models) == 0 {
		return errors.New("config defines no models: add Splash entries under `models:`")
	}
	seen := map[string]bool{}
	for i := range c.Models {
		m := &c.Models[i]
		if !canonicalIDPattern.MatchString(m.ID) {
			return fmt.Errorf("model id %q is not canonical: match [A-Za-z0-9][A-Za-z0-9._-]{0,63}", m.ID)
		}
		if seen[m.ID] {
			return fmt.Errorf("duplicate model id %q", m.ID)
		}
		seen[m.ID] = true
		if strings.TrimSpace(m.Cmd) == "" {
			return fmt.Errorf("model %q has an empty cmd", m.ID)
		}
		if strings.TrimSpace(m.SplashModelID) == "" {
			return fmt.Errorf("model %q needs metadata.splash_model_id (the expected real Splash ID used for verification)", m.ID)
		}
		if m.CheckEndpoint == "" {
			m.CheckEndpoint = "/ready"
		}
	}
	sort.Slice(c.Models, func(i, j int) bool { return c.Models[i].ID < c.Models[j].ID })
	return nil
}

func parseModels(abs string, node any) ([]ModelEntry, error) {
	mapping, ok := node.(map[string]any)
	if !ok || len(mapping) == 0 {
		return nil, fmt.Errorf("%s: `models:` must map canonical IDs to model definitions", abs)
	}
	entries := make([]ModelEntry, 0, len(mapping))
	for id, raw := range mapping {
		body, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: model %q must be a mapping", abs, id)
		}
		entry := ModelEntry{ID: id, CheckEndpoint: "/ready"}
		for key := range body {
			if !isSupportedModelKey(key) {
				return nil, fmt.Errorf("%s: model %q has unsupported key %q (supported: %s)", abs, id, key, strings.Join(supportedModelKeys, ", "))
			}
		}
		if v, ok := body["cmd"]; ok {
			entry.Cmd = scalarString(v)
		}
		if v, ok := body["checkEndpoint"]; ok {
			entry.CheckEndpoint = scalarString(v)
		}
		if v, ok := body["useModelName"]; ok {
			entry.UseModelName = scalarString(v)
		}
		if meta, ok := body["metadata"].(map[string]any); ok {
			for key := range meta {
				if key != "splash_model_id" {
					return nil, fmt.Errorf("%s: model %q metadata has unsupported key %q (supported: splash_model_id)", abs, id, key)
				}
			}
			if v, ok := meta["splash_model_id"]; ok {
				entry.SplashModelID = scalarString(v)
			}
		}
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	return entries, nil
}

func isSupportedModelKey(key string) bool {
	for _, k := range supportedModelKeys {
		if k == key {
			return true
		}
	}
	return false
}

func asInt(node any) (int, error) {
	switch v := node.(type) {
	case int:
		return v, nil
	case string:
		return strconv.Atoi(strings.TrimSpace(v))
	default:
		return 0, fmt.Errorf("not an integer: %T", node)
	}
}

func scalarString(node any) string {
	switch v := node.(type) {
	case string:
		return v
	default:
		return fmt.Sprint(v)
	}
}

// --- minimal strict YAML-subset parser (no external dependency) ------------
//
// Supported grammar: block mappings at any depth, block sequences of scalar
// items, quoted/unquoted scalar values, whole-line comments. Deliberately
// unsupported (rejected with a line number): block scalars (| >), flow
// collections ({...} [...]), anchors/aliases (& *), tabs in indentation,
// duplicate keys, misaligned indentation.

type yamlNode struct {
	line int
	ind  int
	text string // trimmed content
}

type yamlDoc struct {
	values map[string]any
	lines  map[string]int
}

func (d *yamlDoc) lineOf(key string) int {
	if ln, ok := d.lines[key]; ok {
		return ln
	}
	return 0
}

func parseYAMLSubset(src string) (*yamlDoc, error) {
	var nodes []yamlNode
	for i, raw := range strings.Split(src, "\n") {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := raw[:len(raw)-len(strings.TrimLeft(raw, " "))]
		if strings.ContainsRune(indent, '\t') {
			return nil, fmt.Errorf("line %d: tab indentation is unsupported", i+1)
		}
		nodes = append(nodes, yamlNode{line: i + 1, ind: len(indent), text: trimmed})
	}
	if len(nodes) == 0 {
		return nil, errors.New("config is empty")
	}
	if nodes[0].ind != 0 {
		return nil, fmt.Errorf("line %d: top-level keys must start at column 0", nodes[0].line)
	}
	doc := &yamlDoc{values: map[string]any{}, lines: map[string]int{}}
	for idx := 0; idx < len(nodes); idx++ {
		n := nodes[idx]
		if n.ind != 0 {
			return nil, fmt.Errorf("line %d: unexpected indentation (top-level key expected)", n.line)
		}
		key, value, hasValue := splitKV(n.text)
		if key == "" || strings.ContainsAny(key, " \t\"'") {
			return nil, fmt.Errorf("line %d: malformed mapping entry %q", n.line, n.text)
		}
		if _, dup := doc.values[key]; dup {
			return nil, fmt.Errorf("line %d: duplicate key %q", n.line, key)
		}
		doc.lines[key] = n.line
		var val any
		var err error
		if hasValue {
			val, err = parseInlineValue(n.line, value)
		} else {
			var children []yamlNode
			j := idx + 1
			for j < len(nodes) && nodes[j].ind > 0 {
				children = append(children, nodes[j])
				j++
			}
			idx = j - 1
			if len(children) == 0 {
				val = ""
			} else if isSeqItem(children[0].text) {
				val, err = parseSeq(children)
			} else {
				val, err = parseMapLevel(children, children[0].ind)
			}
		}
		if err != nil {
			return nil, err
		}
		doc.values[key] = val
	}
	return doc, nil
}

func parseMapLevel(ns []yamlNode, indent int) (map[string]any, error) {
	m := map[string]any{}
	i := 0
	for i < len(ns) {
		n := ns[i]
		if n.ind != indent {
			return nil, fmt.Errorf("line %d: misaligned mapping entry (expected indent %d)", n.line, indent)
		}
		key, value, hasValue := splitKV(n.text)
		if key == "" || strings.ContainsAny(key, " \t\"'") {
			return nil, fmt.Errorf("line %d: malformed mapping entry %q", n.line, n.text)
		}
		if _, dup := m[key]; dup {
			return nil, fmt.Errorf("line %d: duplicate key %q", n.line, key)
		}
		var val any
		var err error
		if hasValue {
			val, err = parseInlineValue(n.line, value)
			i++
		} else {
			var children []yamlNode
			j := i + 1
			for j < len(ns) && ns[j].ind > indent {
				children = append(children, ns[j])
				j++
			}
			i = j
			if len(children) == 0 {
				val = ""
			} else if isSeqItem(children[0].text) {
				val, err = parseSeq(children)
			} else {
				val, err = parseMapLevel(children, children[0].ind)
			}
		}
		if err != nil {
			return nil, err
		}
		m[key] = val
	}
	return m, nil
}

func parseSeq(ns []yamlNode) ([]any, error) {
	out := make([]any, 0, len(ns))
	for _, n := range ns {
		if !isSeqItem(n.text) {
			return nil, fmt.Errorf("line %d: mixed list and mapping content in one block", n.line)
		}
		item := strings.TrimSpace(strings.TrimPrefix(n.text, "-"))
		if item == "" {
			return nil, fmt.Errorf("line %d: nested list items are unsupported", n.line)
		}
		v, err := parseInlineValue(n.line, item)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func isSeqItem(text string) bool {
	return text == "-" || strings.HasPrefix(text, "- ")
}

// splitKV splits "key: value" or "key:"; it returns hasValue=false when the
// line is a block opener (nothing after the colon).
func splitKV(text string) (key, value string, hasValue bool) {
	i := strings.Index(text, ":")
	if i <= 0 {
		return "", "", false
	}
	value = strings.TrimSpace(text[i+1:])
	// "key:" or "key: " opens a block; "key: v" carries an inline value.
	return text[:i], value, value != ""
}

func parseInlineValue(line int, value string) (any, error) {
	if value == "" {
		return "", nil
	}
	first := value[0]
	if first == '|' || first == '>' {
		return nil, fmt.Errorf("line %d: block scalars (| or >) are unsupported", line)
	}
	if first == '{' || first == '[' {
		return nil, fmt.Errorf("line %d: flow collections are unsupported; use block style", line)
	}
	if first == '&' || first == '*' {
		return nil, fmt.Errorf("line %d: anchors and aliases are unsupported", line)
	}
	if (first == '"' && strings.HasSuffix(value, `"`) && len(value) >= 2) ||
		(first == '\'' && strings.HasSuffix(value, "'") && len(value) >= 2) {
		return value[1 : len(value)-1], nil
	}
	return value, nil
}
