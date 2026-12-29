package manager

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestNewDescriptorHasSchemaIdentityAndSecret(t *testing.T) {
	d, err := NewDescriptor("http://127.0.0.1:12345")
	if err != nil {
		t.Fatalf("NewDescriptor() error = %v", err)
	}
	if d.Schema != DescriptorSchema || DescriptorSchema != 1 {
		t.Fatalf("schema = %d, want %d", d.Schema, DescriptorSchema)
	}
	if d.InstanceID == "" || d.Token == "" {
		t.Fatalf("descriptor missing identity/token: %+v", d)
	}
	if d.PID <= 0 {
		t.Fatalf("pid = %d, want positive", d.PID)
	}
	if d.Origin != "http://127.0.0.1:12345" {
		t.Fatalf("origin = %q", d.Origin)
	}
	// Tokens are random per descriptor.
	d2, _ := NewDescriptor("http://127.0.0.1:12345")
	if d2.Token == d.Token || d2.InstanceID == d.InstanceID {
		t.Fatal("descriptors reuse identity/token material")
	}
}

func TestPublishLoadDescriptorRoundTripAndPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "splash")
	d, err := NewDescriptor("http://127.0.0.1:41234")
	if err != nil {
		t.Fatal(err)
	}
	if err := PublishDescriptor(dir, d); err != nil {
		t.Fatalf("PublishDescriptor() error = %v", err)
	}
	// Private runtime directory and file: 0700 / 0600.
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if mode := dirInfo.Mode().Perm(); mode != 0o700 {
		t.Fatalf("runtime dir mode = %o, want 700", mode)
	}
	file := filepath.Join(dir, DescriptorFileName)
	fileInfo, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if mode := fileInfo.Mode().Perm(); mode != 0o600 {
		t.Fatalf("descriptor mode = %o, want 600", mode)
	}
	got, err := LoadDescriptor(dir)
	if err != nil {
		t.Fatalf("LoadDescriptor() error = %v", err)
	}
	if got.Schema != d.Schema || got.InstanceID != d.InstanceID ||
		got.Token != d.Token || got.Origin != d.Origin || got.PID != d.PID {
		t.Fatalf("round trip mismatch:\n got %+v\nwant %+v", got, d)
	}
	// Overwriting publishes a fresh descriptor cleanly (no torn state).
	d2, _ := NewDescriptor("http://127.0.0.1:41235")
	if err := PublishDescriptor(dir, d2); err != nil {
		t.Fatal(err)
	}
	got2, err := LoadDescriptor(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got2.InstanceID != d2.InstanceID {
		t.Fatal("republish did not replace the descriptor")
	}
	// No leftover temp files in the runtime dir.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != DescriptorFileName {
			t.Fatalf("unexpected file in runtime dir: %q", e.Name())
		}
	}
}

func TestLoadDescriptorRejectsGarbage(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"wrong schema", `{"schema":2,"instanceId":"x","origin":"http://127.0.0.1:1","token":"t","pid":1}`},
		{"missing fields", `{"schema":1}`},
		{"non-loopback origin", `{"schema":1,"instanceId":"x","origin":"http://example.com:1","token":"t","pid":1}`},
		{"truncated json", `{"schema":1,"instanceId":`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, DescriptorFileName), []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadDescriptor(dir); err == nil {
				t.Fatal("LoadDescriptor() accepted garbage descriptor")
			}
		})
	}
	// Missing file is a clean error, not a panic.
	if _, err := LoadDescriptor(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("LoadDescriptor() accepted a missing runtime dir")
	}
}

func TestPublishDescriptorRejectsNonLoopbackOrigin(t *testing.T) {
	dir := t.TempDir()
	d := Descriptor{Schema: DescriptorSchema, InstanceID: "x", Token: "t", PID: os.Getpid(),
		Origin: "http://10.0.0.5:8080"}
	if err := PublishDescriptor(dir, d); err == nil {
		t.Fatal("PublishDescriptor() accepted a non-loopback origin")
	}
	d.Origin = "file:///tmp/x"
	if err := PublishDescriptor(dir, d); err == nil {
		t.Fatal("PublishDescriptor() accepted a non-HTTP origin")
	}
}

func TestValidateOriginLoopbackRules(t *testing.T) {
	good := []string{
		"http://127.0.0.1:41234",
		"http://[::1]:41234",
		"http://localhost:41234",
		"http://127.0.0.1:1",
	}
	for _, o := range good {
		if err := ValidateOrigin(o); err != nil {
			t.Fatalf("ValidateOrigin(%q) error = %v", o, err)
		}
	}
	bad := []string{
		"",
		"http://example.com:80",
		"http://10.0.0.5:80",
		"https://127.0.0.1:443", // v1 manager listens on plain loopback HTTP only
		"http://user:pass@127.0.0.1:1",
		"http://127.0.0.1:1/path",
		"http://127.0.0.1:1?q=1",
		"http://127.0.0.1:1#frag",
		"http://127.0.0.1:0",
		"http://127.0.0.1", // no port: random-port origin must carry one
		"ftp://127.0.0.1:21",
		"not a url",
	}
	for _, o := range bad {
		if err := ValidateOrigin(o); err == nil {
			t.Fatalf("ValidateOrigin(%q) accepted an invalid origin", o)
		}
	}
}

func TestDescriptorJSONShapeIsStable(t *testing.T) {
	// The on-disk wire shape is part of the shared protocol: exact keys.
	d := Descriptor{Schema: 1, InstanceID: "i", Origin: "http://127.0.0.1:1", Token: "t", PID: 7}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"schema", "instanceId", "origin", "token", "pid"} {
		if _, ok := m[key]; !ok {
			t.Fatalf("descriptor JSON missing key %q: %s", key, raw)
		}
	}
	if len(m) != 5 {
		t.Fatalf("descriptor JSON has unexpected extra fields: %s", raw)
	}
	// Load rejects a descriptor whose token would leak into logs: none required,
	// but an empty token is invalid.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, DescriptorFileName),
		[]byte(`{"schema":1,"instanceId":"i","origin":"http://127.0.0.1:1","token":"","pid":7}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDescriptor(dir); err == nil {
		t.Fatal("LoadDescriptor() accepted an empty token")
	}
}
