// Package commandstub provides fake firewall executables for CLI tests.
package commandstub

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const (
	activeEnv = "OPENME_TEST_FIREWALL_STUB"
	failEnv   = "OPENME_TEST_FIREWALL_STUB_FAIL"
	logEnv    = "OPENME_TEST_FIREWALL_STUB_LOG"
)

// Run exits as a fake command when a copied test executable is invoked.
// Call it from TestMain before running the tests.
func Run() {
	if os.Getenv(activeEnv) != "1" {
		return
	}
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(os.Args[0])), ".exe")
	switch name {
	case "iptables", "ip6tables", "nft", "sh":
	default:
		return
	}

	args := strings.Join(os.Args[1:], " ")
	log, err := os.OpenFile(os.Getenv(logEnv), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if _, err := fmt.Fprintf(log, "%s %s\n", name, args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if err := log.Close(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	for _, pattern := range strings.Split(os.Getenv(failEnv), "|") {
		if pattern == "*" || (name != "sh" && pattern != "" && strings.Contains(args, pattern)) {
			os.Exit(1)
		}
	}
	os.Exit(0)
}

// Setup installs fake commands on PATH and returns their invocation log path.
// Nonempty failPatterns make matching command arguments fail; "*" fails all commands.
func Setup(t *testing.T, failPatterns ...string) string {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, name := range []string{"iptables", "ip6tables", "nft", "sh"} {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	logPath := filepath.Join(t.TempDir(), "commands.log")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(activeEnv, "1")
	t.Setenv(failEnv, strings.Join(failPatterns, "|"))
	t.Setenv(logEnv, logPath)
	t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
	for _, name := range []string{"iptables", "ip6tables", "nft", "sh"} {
		want := filepath.Join(dir, name)
		if runtime.GOOS == "windows" {
			want += ".exe"
		}
		got, err := exec.LookPath(name)
		if err != nil {
			t.Fatalf("find fake %s: %v", name, err)
		}
		matches := got == want
		if runtime.GOOS == "windows" {
			matches = strings.EqualFold(got, want)
		}
		if !matches {
			t.Fatalf("fake %s not selected: got %q, want %q", name, got, want)
		}
	}
	return logPath
}
