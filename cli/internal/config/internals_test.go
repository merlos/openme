package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestClientsMapToNodeBranches(t *testing.T) {
	node, err := clientsMapToNode(nil)
	if err != nil || node == nil {
		t.Fatalf("nil clients node=%v err=%v", node, err)
	}
	node, err = clientsMapToNode(map[string]*ClientEntry{
		"alice": {Ed25519PubKey: "pub", AllowedPorts: []PortSpec{"22/tcp"}},
	})
	if err != nil || node.Kind != yaml.MappingNode {
		t.Fatalf("clients node=%v err=%v", node, err)
	}
}

func TestUpdateClientsInASTBranches(t *testing.T) {
	for _, input := range []string{
		"server: [",
		"- scalar",
	} {
		if _, err := updateClientsInAST([]byte(input), nil); err == nil {
			t.Fatalf("unexpected success for input %q", input)
		}
	}

	updated, err := updateClientsInAST([]byte("server:\n  host: test\n"), map[string]*ClientEntry{
		"alice": {Ed25519PubKey: "pub"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !containsBytes(updated, []byte("clients:")) {
		t.Fatalf("clients key not appended: %s", updated)
	}

	updated, err = updateClientsInAST([]byte("clients: {}\nserver:\n  host: test\n"), map[string]*ClientEntry{
		"bob": {Ed25519PubKey: "pub"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !containsBytes(updated, []byte("bob:")) {
		t.Fatalf("client not replaced: %s", updated)
	}
}

func containsBytes(haystack, needle []byte) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func TestDurationYAMLBranches(t *testing.T) {
	d := Duration{Duration: 90 * time.Second}
	node, err := d.MarshalYAML()
	if err != nil || node != "1m30s" {
		t.Fatalf("duration marshal=%v err=%v", node, err)
	}
	var parsed Duration
	if err := parsed.UnmarshalYAML(&yaml.Node{Value: "30s"}); err != nil || parsed.Duration != 30*time.Second {
		t.Fatalf("duration=%v err=%v", parsed, err)
	}
	if err := parsed.UnmarshalYAML(&yaml.Node{Value: "invalid"}); err == nil {
		t.Fatal("invalid duration should fail")
	}
}

func TestJoinGroupNamesAndSaveErrors(t *testing.T) {
	names := joinGroupNames(map[string][]PortSpec{"default": nil, "admin": nil})
	if names != "admin, default" {
		t.Fatalf("group names=%q", names)
	}

	dir := t.TempDir()
	parentFile := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(parentFile, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultServerConfig()
	if err := SaveServerConfig(filepath.Join(parentFile, "server.yaml"), cfg); err == nil {
		t.Fatal("save with file parent should fail")
	}
	clientCfg := &ClientConfig{Profiles: map[string]*Profile{}}
	if err := SaveClientConfig(filepath.Join(parentFile, "client.yaml"), clientCfg); err == nil {
		t.Fatal("client save with file parent should fail")
	}

	dirConfig := filepath.Join(t.TempDir(), "directory.yaml")
	if err := os.Mkdir(dirConfig, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := SaveServerConfig(dirConfig, cfg); err == nil {
		t.Fatal("server save to a directory should fail")
	}
	if err := SaveClientConfig(dirConfig, clientCfg); err == nil {
		t.Fatal("client save to a directory should fail")
	}
}

func TestConfigASTAndPortHelpers(t *testing.T) {
	groups := map[string][]PortSpec{}
	entry := &ClientEntry{AllowedPorts: []PortSpec{"unknown"}}
	if _, err := EffectivePorts(groups, entry); err == nil {
		t.Fatal("unknown group should fail")
	}
	entry.AllowedPorts = nil
	if ports, err := EffectivePorts(groups, entry); err != nil || len(ports) != 0 {
		t.Fatalf("empty ports=%v err=%v", ports, err)
	}

	updated, err := updateClientsInAST([]byte("server:\n  host: test\n"), map[string]*ClientEntry{
		"charlie": {Ed25519PubKey: "pub"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !containsBytes(updated, []byte("charlie")) {
		t.Fatal("appended client missing")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "server.yaml")
	cfg := DefaultServerConfig()
	cfg.Clients["alice"] = &ClientEntry{Ed25519PubKey: "pub"}
	if err := SaveServerConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Clients["bob"] = &ClientEntry{Ed25519PubKey: "pub"}
	if err := SaveServerConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadServerConfig(path)
	if err != nil || loaded.Clients["bob"] == nil {
		t.Fatalf("loaded=%v err=%v", loaded, err)
	}
}

func TestConfigASTEdgeFormsAndPortSpacing(t *testing.T) {
	if _, err := ExpandPortSpec("80--82/tcp"); err == nil {
		t.Fatal("malformed range separator should be invalid")
	}
	if _, err := ExpandPortSpec("65535/tcp"); err != nil {
		t.Fatal(err)
	}
	if _, err := ExpandPortSpec("65536/tcp"); err == nil {
		t.Fatal("out-of-range port should fail")
	}

	for _, input := range []string{
		"[]\n",
		"scalar\n",
	} {
		if _, err := updateClientsInAST([]byte(input), nil); err == nil {
			t.Fatalf("unexpected AST success for %q", input)
		}
	}

	updated, err := updateClientsInAST([]byte("other: value\n"), map[string]*ClientEntry{
		"alice": {Ed25519PubKey: "pub"},
	})
	if err != nil || !containsBytes(updated, []byte("clients")) {
		t.Fatalf("append clients updated=%s err=%v", updated, err)
	}

	updated, err = updateClientsInAST([]byte("clients:\n  alice:\n    ed25519_pubkey: pub\n"), map[string]*ClientEntry{
		"alice": {Ed25519PubKey: "new"},
	})
	if err != nil || !containsBytes(updated, []byte("new")) {
		t.Fatalf("replace clients updated=%s err=%v", updated, err)
	}
}

func TestDefaultClientConfigPathAndDuration(t *testing.T) {
	if got := DefaultClientConfigPath(); got == "" {
		t.Fatal("default client config path should not be empty")
	}
	d := Duration{Duration: 2*time.Hour + 3*time.Minute}
	node, err := d.MarshalYAML()
	if err != nil || node != "2h3m0s" {
		t.Fatalf("duration marshal node=%v err=%v", node, err)
	}
}

func TestConfigFallbackAndASTFailureBranches(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "server.yaml")
	if err := os.WriteFile(path, []byte("server: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultServerConfig()
	cfg.Clients["alice"] = &ClientEntry{Ed25519PubKey: "pub"}
	if err := SaveServerConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadServerConfig(path)
	if err != nil || loaded.Clients["alice"] == nil {
		t.Fatalf("fallback loaded=%v err=%v", loaded, err)
	}

	for _, input := range []string{
		"",
		"- one\n- two\n",
		"scalar",
	} {
		if _, err := updateClientsInAST([]byte(input), nil); err == nil {
			t.Fatalf("unexpected AST success for %q", input)
		}
	}
}

func TestConfigLastUncoveredBranches(t *testing.T) {
	groups := map[string][]PortSpec{}
	entry := &ClientEntry{}
	rules, err := EffectivePorts(groups, entry)
	if err != nil || len(rules) != 0 {
		t.Fatalf("no-default fallback rules=%v err=%v", rules, err)
	}

	entry.AllowedPorts = []PortSpec{"bad"}
	if _, err := EffectivePorts(groups, entry); err == nil {
		t.Fatal("unknown named group should fail")
	}
	entry.AllowedPorts = []PortSpec{"bad/spec"}
	if _, err := EffectivePorts(groups, entry); err == nil {
		t.Fatal("malformed inline spec should fail")
	}
	groups["bad"] = []PortSpec{"bad/spec"}
	entry.AllowedPorts = []PortSpec{"bad"}
	if _, err := EffectivePorts(groups, entry); err == nil {
		t.Fatal("malformed named group spec should fail")
	}

	dir := t.TempDir()
	invalidTypes := []string{
		"server: []\n",
		"clients: []\n",
		"ports: []\n",
		"server: [\n",
	}
	for i, content := range invalidTypes {
		path := filepath.Join(dir, "bad-"+string(rune('a'+i))+".yaml")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadServerConfig(path); err == nil {
			t.Fatalf("invalid server YAML %q should fail", content)
		}
	}
}

func TestConfigFinalLoadAndASTShapes(t *testing.T) {
	if _, err := ExpandPortSpec("80-abc/tcp"); err == nil {
		t.Fatal("invalid range endpoint should fail")
	}

	dir := t.TempDir()
	for name, content := range map[string]string{
		"sequence.yaml":  "[]\n",
		"scalar.yaml":    "scalar\n",
		"malformed.yaml": "server: [",
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadServerConfig(path); err == nil {
			t.Fatalf("invalid server config %s should fail", name)
		}
	}

	for _, input := range []string{"", "- item\n", "scalar\n"} {
		if _, err := updateClientsInAST([]byte(input), map[string]*ClientEntry{
			"alice": {Ed25519PubKey: "pub"},
		}); err == nil {
			t.Fatalf("unexpected AST success for %q", input)
		}
	}

	updated, err := updateClientsInAST(
		[]byte("clients: {} # old foot\nserver:\n  host: test\n"),
		map[string]*ClientEntry{"alice": {Ed25519PubKey: "pub"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !containsBytes(updated, []byte("alice")) {
		t.Fatal("updated AST missing client")
	}

	updated, err = updateClientsInAST([]byte("server:\n  host: test\n"), nil)
	if err != nil || !containsBytes(updated, []byte("clients")) {
		t.Fatalf("append-only AST updated=%s err=%v", updated, err)
	}
}

func TestConfigASTEmptyAndFootComment(t *testing.T) {
	for _, input := range []string{"", "# comment only\n", "- a\n"} {
		if _, err := updateClientsInAST([]byte(input), nil); err == nil {
			t.Fatalf("unexpected AST success for %q", input)
		}
	}

	updated, err := updateClientsInAST(
		[]byte("clients:\n  alice: {} # preserved foot\nserver:\n  host: test\n"),
		map[string]*ClientEntry{"alice": {Ed25519PubKey: "new"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !containsBytes(updated, []byte("new")) {
		t.Fatal("replacement client missing")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "bad.yaml")
	for _, content := range []string{"server: [", "clients: [", "ports: ["} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadServerConfig(path); err == nil {
			t.Fatalf("malformed YAML %q should fail", content)
		}
	}
}
