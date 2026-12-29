package manager

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
)

// DescriptorSchema is the shared runtime-descriptor protocol version.
const DescriptorSchema = 1

// DescriptorFileName is the private runtime descriptor published under the
// per-user ownership directory ($HOME/.pi/agent/splash by default).
const DescriptorFileName = "descriptor.json"

// Descriptor is the shared runtime descriptor: {schema, instanceId, origin,
// token, pid}. The PID is diagnostic only and is never signal authority;
// identity is established by matching instanceId against GET /manager/v1/hello.
type Descriptor struct {
	Schema     int    `json:"schema"`
	InstanceID string `json:"instanceId"`
	Origin     string `json:"origin"`
	Token      string `json:"token"`
	PID        int    `json:"pid"`
}

// NewDescriptor creates a fresh descriptor for origin with random identity
// and bearer-token material.
func NewDescriptor(origin string) (Descriptor, error) {
	if err := ValidateOrigin(origin); err != nil {
		return Descriptor{}, err
	}
	instanceID, err := randomHex(16)
	if err != nil {
		return Descriptor{}, fmt.Errorf("cannot generate instance id: %w", err)
	}
	token, err := randomHex(32)
	if err != nil {
		return Descriptor{}, fmt.Errorf("cannot generate service token: %w", err)
	}
	return Descriptor{
		Schema:     DescriptorSchema,
		InstanceID: instanceID,
		Origin:     origin,
		Token:      token,
		PID:        os.Getpid(),
	}, nil
}

// PublishDescriptor atomically writes the descriptor into dir, creating dir
// with mode 0700 and enforcing 0700/0600 permissions.
func PublishDescriptor(dir string, d Descriptor) error {
	if d.Schema != DescriptorSchema {
		return fmt.Errorf("descriptor schema %d unsupported (want %d)", d.Schema, DescriptorSchema)
	}
	if d.InstanceID == "" || d.Token == "" {
		return fmt.Errorf("descriptor requires instanceId and token")
	}
	if d.PID <= 0 {
		return fmt.Errorf("descriptor pid must be positive (diagnostic only)")
	}
	if err := ValidateOrigin(d.Origin); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("cannot create runtime directory %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("cannot secure runtime directory %s: %w", dir, err)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return fmt.Errorf("cannot encode descriptor: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".descriptor-*")
	if err != nil {
		return fmt.Errorf("cannot stage descriptor in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	removeTmp := true
	defer func() {
		if removeTmp {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		tmp.Close()
		return fmt.Errorf("cannot write descriptor: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("cannot secure descriptor: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("cannot finalize descriptor: %w", err)
	}
	if err := os.Rename(tmpName, filepath.Join(dir, DescriptorFileName)); err != nil {
		return fmt.Errorf("cannot publish descriptor atomically: %w", err)
	}
	removeTmp = false
	return nil
}

// LoadDescriptor reads and validates the descriptor in dir. It never signals
// or otherwise acts on the recorded PID.
func LoadDescriptor(dir string) (Descriptor, error) {
	raw, err := os.ReadFile(filepath.Join(dir, DescriptorFileName))
	if err != nil {
		return Descriptor{}, fmt.Errorf("cannot read runtime descriptor in %s: %w", dir, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var d Descriptor
	if err := dec.Decode(&d); err != nil {
		return Descriptor{}, fmt.Errorf("runtime descriptor in %s is corrupt: %w", dir, err)
	}
	if d.Schema != DescriptorSchema {
		return Descriptor{}, fmt.Errorf("runtime descriptor schema %d unsupported (want %d)", d.Schema, DescriptorSchema)
	}
	if d.InstanceID == "" || d.Token == "" {
		return Descriptor{}, fmt.Errorf("runtime descriptor missing instanceId or token")
	}
	if d.PID <= 0 {
		return Descriptor{}, fmt.Errorf("runtime descriptor pid must be positive")
	}
	if err := ValidateOrigin(d.Origin); err != nil {
		return Descriptor{}, fmt.Errorf("runtime descriptor origin invalid: %w", err)
	}
	return d, nil
}

// ValidateOrigin enforces the vetted same-origin loopback HTTP target rules:
// plain http scheme, loopback host (127.0.0.1, ::1, or localhost), explicit
// port, no userinfo, path, query, or fragment.
func ValidateOrigin(raw string) error {
	if raw == "" {
		return fmt.Errorf("origin is empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("origin %q is not a valid URL", raw)
	}
	if u.Scheme != "http" {
		return fmt.Errorf("origin %q must use the http scheme (loopback-only manager)", raw)
	}
	if u.User != nil {
		return fmt.Errorf("origin %q must not carry userinfo credentials", raw)
	}
	if u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" || u.Path != "" {
		return fmt.Errorf("origin %q must not carry a path, query, or fragment", raw)
	}
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		return fmt.Errorf("origin %q must carry an explicit port", raw)
	}
	if p, err := parsePort(port); err != nil || p == 0 {
		return fmt.Errorf("origin %q has an invalid port", raw)
	}
	switch host {
	case "127.0.0.1", "::1", "localhost":
	default:
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			break
		}
		return fmt.Errorf("origin host %q is not loopback (allowed: 127.0.0.1, ::1, localhost)", host)
	}
	return nil
}

func parsePort(s string) (int, error) {
	p := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("bad port")
		}
		p = p*10 + int(r-'0')
		if p > 65535 {
			return 0, fmt.Errorf("port out of range")
		}
	}
	if p < 1 || p > 65535 {
		return 0, fmt.Errorf("port out of range")
	}
	return p, nil
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
