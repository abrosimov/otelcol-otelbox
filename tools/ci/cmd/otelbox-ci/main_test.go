package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abrosimov/otelcol-otelbox/tools/ci/internal/fork"
)

func TestRunRejectsIncompleteAndUnknownCommands(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "missing command"},
		{name: "unknown command", args: []string{"manifest", "check"}},
		{name: "missing binary", args: []string{"binary", "check"}},
		{name: "unexpected binary argument", args: []string{"binary", "check", "extra"}},
		{name: "missing image", args: []string{"image", "smoke"}},
		{name: "unexpected image argument", args: []string{"image", "smoke", "extra"}},
		{name: "unexpected manifest argument", args: []string{"manifest", "resolve", "extra"}},
		{name: "redaction without sources", args: []string{"redaction", "check"}},
		{name: "unexpected redaction argument", args: []string{"redaction", "check", "extra"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := run(test.args, &bytes.Buffer{}); err == nil {
				t.Fatal("run() error = nil, want an error")
			}
		})
	}
}

func TestRunManifestResolveReconcilesTheStablePins(t *testing.T) {
	const resolved = "version=2.1.0\nupstream_pin=v0.167.0\nupstream_version=0.167.0\n"
	tests := []struct {
		name         string
		receiverPin  string
		modulePin    string
		wantStdout   string
		wantContains string
	}{
		{name: "manifest and adaptation module disagree", receiverPin: "v1.73.0", modulePin: "v1.74.0", wantContains: "builder.yaml pins the stable Collector release v1.73.0, but the adaptation modules require v1.74.0"},
		{name: "manifest and adaptation module agree", receiverPin: "v1.73.0", modulePin: "v1.73.0", wantStdout: resolved + "stable_pin=v1.73.0\n"},
		{name: "only the manifest names a stable pin", receiverPin: "v1.73.0", wantStdout: resolved + "stable_pin=v1.73.0\n"},
		{name: "only the adaptation module names a stable pin", receiverPin: "v0.167.0", modulePin: "v1.73.0", wantStdout: resolved + "stable_pin=v1.73.0\n"},
		{name: "no stable pin anywhere", receiverPin: "v0.167.0", wantStdout: resolved},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			manifest := filepath.Join(directory, "builder.yaml")
			content := "dist:\n  version: 2.1.0\nreceivers:\n  - gomod: go.opentelemetry.io/collector/receiver/otlpreceiver " + test.receiverPin + "\nprocessors:\n  - gomod: go.opentelemetry.io/collector/processor/memorylimiterprocessor v0.167.0\n"
			if err := os.WriteFile(manifest, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			args := []string{"manifest", "resolve", "--manifest", manifest}
			if test.modulePin != "" {
				module := filepath.Join(directory, "go.mod")
				requirements := "module example\nrequire (\n\tgo.opentelemetry.io/collector/exporter/otlpexporter v0.167.0\n\tgo.opentelemetry.io/collector/component " + test.modulePin + "\n)\n"
				if err := os.WriteFile(module, []byte(requirements), 0o600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--adaptation-module", module)
			}
			var stdout bytes.Buffer

			err := run(args, &stdout)

			if test.wantContains == "" && err != nil {
				t.Fatalf("run() error = %v", err)
			}
			if test.wantContains != "" && (err == nil || !strings.Contains(err.Error(), test.wantContains)) {
				t.Fatalf("run() error = %v, want one containing %q", err, test.wantContains)
			}
			if stdout.String() != test.wantStdout {
				t.Fatalf("stdout = %q, want %q", stdout.String(), test.wantStdout)
			}
		})
	}
}

func writeForkManifest(t *testing.T, replacementVersion string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "builder.yaml")
	manifest := "dist:\n  version: 2.1.0\nreceivers:\n  - gomod: go.opentelemetry.io/collector/receiver/otlpreceiver v0.167.0\nreplaces:\n  - go.opentelemetry.io/collector/exporter/exporterhelper => example.com/fork/exporter/exporterhelper " + replacementVersion + "\n"
	if err := os.WriteFile(path, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunForkRebaseRejectsInvalidArguments(t *testing.T) {
	manifest := writeForkManifest(t, "v0.167.1-0.20261112140826-33b610adf7d3")
	forkDir := t.TempDir()
	tests := []struct {
		name     string
		args     []string
		contains string
	}{
		{name: "missing fork directory", args: []string{"fork", "rebase", "--manifest", manifest}, contains: "--fork-dir"},
		{name: "empty upstream", args: []string{"fork", "rebase", "--manifest", manifest, "--fork-dir", forkDir, "--upstream", ""}, contains: "--upstream"},
		{name: "positional argument", args: []string{"fork", "rebase", "--manifest", manifest, "--fork-dir", forkDir, "extra"}, contains: "positional"},
		{name: "unknown flag", args: []string{"fork", "rebase", "--manifest", manifest, "--fork-dir", forkDir, "--force"}, contains: "force"},
		{name: "the push flag is gone", args: []string{"fork", "rebase", "--manifest", manifest, "--fork-dir", forkDir, "--push"}, contains: "push"},
		{name: "absent manifest", args: []string{"fork", "rebase", "--manifest", filepath.Join(t.TempDir(), "absent.yaml"), "--fork-dir", forkDir}, contains: "open manifest"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var stdout bytes.Buffer

			err := run(test.args, &stdout)

			if err == nil || !strings.Contains(err.Error(), test.contains) {
				t.Fatalf("run() error = %v, want one containing %q", err, test.contains)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want none", stdout.String())
			}
		})
	}
}

func TestRunForkPushRejectsInvalidArguments(t *testing.T) {
	manifest := writeForkManifest(t, "v0.166.1-0.20261112140826-33b610adf7d3")
	base := []string{"fork", "push", "--manifest", manifest, "--bundle", filepath.Join(t.TempDir(), "fork.bundle"), "--fork", "fork", "--upstream", "upstream"}
	with := func(extra ...string) []string { return append(append([]string{}, base...), extra...) }
	tests := []struct {
		name     string
		args     []string
		token    string
		contains string
	}{
		{name: "positional argument", args: with("extra"), token: "ghs_placeholder", contains: "positional"},
		{name: "unknown flag", args: with("--force"), token: "ghs_placeholder", contains: "force"},
		{name: "the rebase directory flag", args: with("--fork-dir", "x"), token: "ghs_placeholder", contains: "fork-dir"},
		{name: "empty fork", args: with("--fork", ""), token: "ghs_placeholder", contains: "--fork"},
		{name: "empty upstream", args: with("--upstream", ""), token: "ghs_placeholder", contains: "--upstream"},
		{name: "empty token", args: base, token: "", contains: fork.TokenEnv},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(fork.TokenEnv, test.token)
			var stdout bytes.Buffer

			err := run(test.args, &stdout)

			if err == nil || !strings.Contains(err.Error(), test.contains) {
				t.Fatalf("run() error = %v, want one containing %q", err, test.contains)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want none", stdout.String())
			}
		})
	}
}

func TestRunForkPushReadsTheTokenAndTheManifestFlagAndSkipsAForkAlreadyBasedOnThePin(t *testing.T) {
	manifest := writeForkManifest(t, "v0.167.1-0.20261112140826-33b610adf7d3")
	t.Setenv(fork.TokenEnv, "ghs_placeholder")
	var stdout bytes.Buffer

	err := run([]string{"fork", "push", "--manifest", manifest}, &stdout)

	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if !strings.Contains(stdout.String(), "no re-base is needed") {
		t.Fatalf("stdout = %q, want the nothing-to-push summary", stdout.String())
	}
}

func TestRunForkRebaseReadsTheManifestFlagAndWritesTheSummaryToStandardOutput(t *testing.T) {
	manifest := writeForkManifest(t, "v0.167.1-0.20261112140826-33b610adf7d3")
	var stdout bytes.Buffer

	err := run([]string{"fork", "rebase", "--manifest", manifest, "--fork-dir", filepath.Join(t.TempDir(), "absent"), "--bundle", filepath.Join(t.TempDir(), "fork.bundle")}, &stdout)

	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	for _, want := range []string{"no re-base is needed", "v0.167.1-0.20261112140826-33b610adf7d3", "v0.167.0"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("stdout = %q, want it to contain %q", stdout.String(), want)
		}
	}
}

func TestRunUsageNamesForkRebaseAndForkPush(t *testing.T) {
	err := run(nil, &bytes.Buffer{})

	if err == nil || !strings.Contains(err.Error(), "fork rebase") || !strings.Contains(err.Error(), "fork push") {
		t.Fatalf("run() error = %v, want a usage message naming fork rebase and fork push", err)
	}
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", dir}, args...)...)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, stderr.String())
	}
	return strings.TrimSpace(string(output))
}

func commitFiles(t *testing.T, repository string, subject string, files map[string]string) string {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(repository, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, repository, "add", "-A")
	runGit(t, repository, "commit", "-q", "-m", subject)
	return runGit(t, repository, "rev-parse", "HEAD")
}

func TestRunForkRebaseThenForkPushDeliversTheBundleToTheFork(t *testing.T) {
	for key, value := range map[string]string{
		"GIT_CONFIG_GLOBAL":   os.DevNull,
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_COUNT":    "0",
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_AUTHOR_NAME":     "Fork Test",
		"GIT_AUTHOR_EMAIL":    "fork-test@example.com",
		"GIT_COMMITTER_NAME":  "Fork Test",
		"GIT_COMMITTER_EMAIL": "fork-test@example.com",
		"GOTOOLCHAIN":         "local",
		"GOWORK":              "off",
		"GOPROXY":             "off",
		"GOFLAGS":             "",
	} {
		t.Setenv(key, value)
	}
	root := t.TempDir()
	upstream, origin, clone := filepath.Join(root, "upstream"), filepath.Join(root, "origin.git"), filepath.Join(root, "clone")
	const (
		module     = "exporter/exporterhelper"
		baseBranch = "persistent_queue_dispatch_durability_v0.166.0"
		newBranch  = "persistent_queue_dispatch_durability_v0.167.0"
	)

	runGit(t, root, "init", "-q", "-b", "main", upstream)
	base := commitFiles(t, upstream, "Release v0.166.0", map[string]string{
		module + "/go.mod":         "module go.opentelemetry.io/collector/exporter/exporterhelper\n\ngo 1.21\n",
		module + "/helper.go":      "package exporterhelper\n\nfunc Value() int { return 1 }\n",
		module + "/helper_test.go": "package exporterhelper\n\nimport \"testing\"\n\nfunc TestValue(t *testing.T) {\n\tif Value() != 1 {\n\t\tt.Fatal(\"Value() != 1\")\n\t}\n}\n",
	})
	runGit(t, upstream, "tag", "v0.166.0")
	runGit(t, root, "init", "-q", "--bare", "-b", "main", origin)
	runGit(t, upstream, "push", "-q", origin, base+":refs/heads/main")
	runGit(t, upstream, "switch", "-q", "--detach", "v0.166.0")
	forkCommit := commitFiles(t, upstream, "Count dispatched items", map[string]string{module + "/dispatch.go": "package exporterhelper\n\nfunc Dispatched() int { return 1 }\n"})
	runGit(t, upstream, "push", "-q", origin, forkCommit+":refs/heads/"+baseBranch)
	runGit(t, upstream, "switch", "-q", "main")
	commitFiles(t, upstream, "Release v0.167.0", map[string]string{module + "/upstream.go": "package exporterhelper\n\nfunc Upstream() int { return 1 }\n"})
	runGit(t, upstream, "tag", "v0.167.0")
	runGit(t, upstream, "tag", module+"/v0.167.0")
	runGit(t, root, "clone", "-q", origin, clone)
	manifest := writeForkManifest(t, "v0.166.1-0.20261112140826-"+forkCommit[:12])
	bundle := filepath.Join(t.TempDir(), "fork.bundle")
	var rebaseStdout, pushStdout bytes.Buffer

	err := run([]string{"fork", "rebase", "--manifest", manifest, "--fork-dir", clone, "--upstream", upstream, "--bundle", bundle}, &rebaseStdout)

	if err != nil {
		t.Fatalf("fork rebase error = %v", err)
	}
	if got := runGit(t, origin, "for-each-ref", "--format=%(refname)", "refs/tags", "refs/heads/"+newBranch); got != "" {
		t.Fatalf("fork refs after the re-base = %q, want the re-base to push nothing", got)
	}

	t.Setenv(fork.TokenEnv, "ghs_read_from_the_environment")
	err = run([]string{"fork", "push", "--manifest", manifest, "--bundle", bundle, "--fork", origin, "--upstream", upstream}, &pushStdout)

	if err != nil {
		t.Fatalf("fork push error = %v", err)
	}
	head := runGit(t, origin, "rev-parse", "--verify", "refs/heads/"+newBranch)
	for _, tag := range []string{"v0.167.0", module + "/v0.167.0"} {
		runGit(t, origin, "rev-parse", "--verify", "refs/tags/"+tag)
	}
	if !strings.Contains(pushStdout.String(), "at `"+head+"`") || !strings.Contains(rebaseStdout.String(), "-"+head[:12]+"\n```") {
		t.Fatalf("push stdout = %q, re-base stdout = %q, want both to name head %s", pushStdout.String(), rebaseStdout.String(), head)
	}
	if strings.Contains(pushStdout.String(), "ghs_read_from_the_environment") {
		t.Fatalf("stdout = %q, want no token", pushStdout.String())
	}
}
