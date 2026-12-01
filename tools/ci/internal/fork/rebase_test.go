package fork

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abrosimov/otelcol-otelbox/tools/ci/internal/contract"
)

const (
	pin               = "v0.167.0"
	baseRelease       = "v0.166.0"
	moduleTag         = "exporter/exporterhelper/" + pin
	baseBranch        = branchPrefix + baseRelease
	targetBranch      = branchPrefix + pin
	replacedModule    = "go.opentelemetry.io/collector/exporter/exporterhelper"
	replacementTarget = "example.com/fork/exporter/exporterhelper"
	staleVersion      = "v0.166.1-0.20261112140826-33b610adf7d3"

	commitTime    = 1796110901
	commitTimeGit = "1796110901 +0000"
	commitStamp   = "20261201074141"
)

const (
	cleanSeries       = "clean"
	conflictingSeries = "conflicting"
	failingSeries     = "failing"
	redundantSeries   = "redundant"
	emptySeries       = "empty"
	mergeSeries       = "merge"
)

var errUnexpectedCommand = errors.New("unexpected command")

type recordedCall struct {
	dir  string
	env  []string
	name string
	args []string
}

type recordingRunner struct {
	inner commandRunner
	calls []recordedCall
}

func (runner *recordingRunner) Output(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
	runner.calls = append(runner.calls, recordedCall{dir: dir, env: env, name: name, args: args})
	if runner.inner == nil {
		return nil, errUnexpectedCommand
	}
	return runner.inner.Output(ctx, dir, env, name, args...)
}

func (runner *recordingRunner) Stream(ctx context.Context, dir string, output io.Writer, name string, args ...string) error {
	runner.calls = append(runner.calls, recordedCall{dir: dir, name: name, args: args})
	if runner.inner == nil {
		return errUnexpectedCommand
	}
	return runner.inner.Stream(ctx, dir, output, name, args...)
}

func (runner *recordingRunner) gitCalls(verb string) [][]string {
	var matching [][]string
	for _, call := range runner.calls {
		if call.name == "git" && len(call.args) > 0 && call.args[0] == verb {
			matching = append(matching, call.args)
		}
	}
	return matching
}

func (runner *recordingRunner) goCalls() []recordedCall {
	var matching []recordedCall
	for _, call := range runner.calls {
		if call.name == "go" {
			matching = append(matching, call)
		}
	}
	return matching
}

func isolateEnvironment(t *testing.T) {
	t.Helper()
	for key, value := range map[string]string{
		"GIT_CONFIG_GLOBAL":   os.DevNull,
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_COUNT":    "0",
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_AUTHOR_NAME":     "Fork Test",
		"GIT_AUTHOR_EMAIL":    "fork-test@example.com",
		"GIT_COMMITTER_NAME":  "Fork Test",
		"GIT_COMMITTER_EMAIL": "fork-test@example.com",
		"GIT_AUTHOR_DATE":     commitTimeGit,
		"GIT_COMMITTER_DATE":  commitTimeGit,
		"GOTOOLCHAIN":         "local",
		"GOWORK":              "off",
		"GOPROXY":             "off",
		"GOFLAGS":             "",
	} {
		t.Setenv(key, value)
	}
}

func gitOutput(dir string, args ...string) (string, error) {
	command := exec.Command("git", append([]string{"-C", dir}, args...)...)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(output)), nil
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	output, err := gitOutput(dir, args...)
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return output
}

func gitSucceeds(dir string, args ...string) bool {
	_, err := gitOutput(dir, args...)
	return err == nil
}

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func requireErrorContaining(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want one containing %q", parts)
	}
	for _, part := range parts {
		if !strings.Contains(err.Error(), part) {
			t.Fatalf("error = %q, want it to contain %q", err, part)
		}
	}
}

func requireContains(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Fatalf("text %q does not contain %q", text, part)
		}
	}
}

func manifestText(upstreamPin string, replacementVersion string, target string) string {
	return "dist:\n  version: 2.1.0\nreceivers:\n  - gomod: go.opentelemetry.io/collector/receiver/otlpreceiver " + upstreamPin +
		"\nreplaces:\n  - " + replacedModule + " => " + target + " " + replacementVersion + "\n"
}

func writeManifest(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "builder.yaml")
	writeFiles(t, filepath.Dir(path), map[string]string{"builder.yaml": text})
	return path
}

func replacementLine(t *testing.T, stdout string) string {
	t.Helper()
	_, after, found := strings.Cut(stdout, "```text\n")
	if !found {
		t.Fatalf("stdout %q carries no replacement block", stdout)
	}
	line, _, found := strings.Cut(after, "\n```")
	if !found {
		t.Fatalf("stdout %q carries an unterminated replacement block", stdout)
	}
	return line
}

func testSource(name string, expression string) string {
	return "package exporterhelper\n\nimport \"testing\"\n\nfunc " + name + "(t *testing.T) {\n\tif !(" + expression + ") {\n\t\tt.Fatal(\"" + name + " failed\")\n\t}\n}\n"
}

type forkCommit struct {
	hash    string
	subject string
	files   map[string]string
}

type fixture struct {
	upstream      string
	origin        string
	clone         string
	manifest      string
	rootCommit    string
	baseCommit    string
	releaseCommit string
	forkHead      string
	pinned        string
	forkCommits   []forkCommit
	root          string
	bundle        string
}

func releaseFiles() map[string]string {
	return map[string]string{
		"exporter/exporterhelper/helper.go":   "package exporterhelper\n\nfunc Value() int { return 3 }\n",
		"exporter/exporterhelper/upstream.go": "package exporterhelper\n\nfunc Upstream() int { return 1 }\n",
	}
}

func seriesCommits(series string) []forkCommit {
	dispatch := forkCommit{subject: "Count dispatched items", files: map[string]string{
		"exporter/exporterhelper/dispatch.go":      "package exporterhelper\n\nfunc Dispatched() int { return 1 }\n",
		"exporter/exporterhelper/dispatch_test.go": testSource("TestDispatched", "Dispatched() == 1"),
	}}
	switch series {
	case mergeSeries:
		return []forkCommit{dispatch}
	case cleanSeries:
		return []forkCommit{dispatch, {subject: "Persist dispatch before acknowledgement", files: map[string]string{
			"exporter/exporterhelper/durability.go": "package exporterhelper\n\nfunc Durable() bool { return true }\n",
		}}}
	case conflictingSeries:
		return []forkCommit{dispatch, {subject: "Rework Value for the dispatch counter", files: map[string]string{
			"exporter/exporterhelper/helper.go": "package exporterhelper\n\nfunc Value() int { return 2 }\n",
		}}}
	case failingSeries:
		return []forkCommit{dispatch, {subject: "Break the durability test", files: map[string]string{
			"exporter/exporterhelper/durability_test.go": testSource("TestDurability", "false"),
		}}}
	case redundantSeries:
		return []forkCommit{dispatch, {subject: "Add the upstream helper", files: map[string]string{
			"exporter/exporterhelper/upstream.go": releaseFiles()["exporter/exporterhelper/upstream.go"],
		}}}
	default:
		return nil
	}
}

func commitAll(t *testing.T, repository string, subject string, files map[string]string) string {
	t.Helper()
	writeFiles(t, repository, files)
	runGit(t, repository, "add", "-A")
	runGit(t, repository, "commit", "-q", "-m", subject)
	return runGit(t, repository, "rev-parse", "HEAD")
}

func newFixture(t *testing.T, series string) *fixture {
	t.Helper()
	isolateEnvironment(t)
	root := t.TempDir()
	f := &fixture{
		upstream: filepath.Join(root, "upstream"),
		origin:   filepath.Join(root, "origin.git"),
		clone:    filepath.Join(root, "clone"),
		manifest: filepath.Join(root, "builder.yaml"),
		root:     root,
	}

	runGit(t, root, "init", "-q", "-b", "main", f.upstream)
	f.rootCommit = commitAll(t, f.upstream, "Before the release", map[string]string{"README.md": "history before the base release\n"})
	f.baseCommit = commitAll(t, f.upstream, "Release "+baseRelease, map[string]string{
		"exporter/exporterhelper/go.mod":         "module " + replacedModule + "\n\ngo 1.21\n",
		"exporter/exporterhelper/helper.go":      "package exporterhelper\n\nfunc Value() int { return 1 }\n",
		"exporter/exporterhelper/helper_test.go": testSource("TestValue", "Value() >= 1"),
	})
	runGit(t, f.upstream, "tag", baseRelease)

	runGit(t, root, "init", "-q", "--bare", "-b", "main", f.origin)
	runGit(t, f.upstream, "push", "-q", f.origin, f.baseCommit+":refs/heads/main")
	runGit(t, f.upstream, "switch", "-q", "--detach", baseRelease)
	f.forkHead = f.baseCommit
	for _, commit := range seriesCommits(series) {
		commit.hash = commitAll(t, f.upstream, commit.subject, commit.files)
		f.forkHead = commit.hash
		f.forkCommits = append(f.forkCommits, commit)
	}
	if series == mergeSeries {
		first := f.forkHead
		runGit(t, f.upstream, "switch", "-q", "--detach", baseRelease)
		commitAll(t, f.upstream, "Side change", map[string]string{"exporter/exporterhelper/side.go": "package exporterhelper\n\nfunc Side() int { return 1 }\n"})
		runGit(t, f.upstream, "merge", "-q", "--no-ff", "-m", "Merge the side change", first)
		f.forkHead = runGit(t, f.upstream, "rev-parse", "HEAD")
	}
	f.pinned = f.forkHead
	runGit(t, f.upstream, "push", "-q", f.origin, f.forkHead+":refs/heads/"+baseBranch)
	runGit(t, f.upstream, "switch", "-q", "main")

	f.releaseCommit = commitAll(t, f.upstream, "Release "+pin, releaseFiles())
	runGit(t, f.upstream, "tag", pin)
	runGit(t, f.upstream, "tag", moduleTag)

	runGit(t, root, "clone", "-q", f.origin, f.clone)

	writeFiles(t, root, map[string]string{
		"internal/exporters/otlpb/go.mod":    "module example.com/otlpb\n",
		"internal/exporters/otlpa/go.mod":    "module example.com/otlpa\n",
		"internal/exporters/README.md":       "not a module\n",
		"internal/exporters/otlpa/helper.go": "package otlpa\n",
	})
	f.writeManifest(t, f.pinned)
	return f
}

func (f *fixture) manifestVersion(revision string) string {
	return "v0.166.1-0.20261112140826-" + revision[:12]
}

func (f *fixture) writeManifest(t *testing.T, revision string) {
	t.Helper()
	writeFiles(t, f.root, map[string]string{"builder.yaml": manifestText(pin, f.manifestVersion(revision), replacementTarget)})
}

func (f *fixture) addBranchCommits(t *testing.T, subjects ...string) {
	t.Helper()
	runGit(t, f.upstream, "switch", "-q", "--detach", f.forkHead)
	for index, subject := range subjects {
		f.forkHead = commitAll(t, f.upstream, subject, map[string]string{fmt.Sprintf("exporter/exporterhelper/late%d.go", index): fmt.Sprintf("package exporterhelper\n\nfunc Late%d() int { return 1 }\n", index)})
	}
	runGit(t, f.upstream, "push", "-q", f.origin, f.forkHead+":refs/heads/"+baseBranch)
	runGit(t, f.upstream, "switch", "-q", "main")
}

// A commit on the fork that is not on the base branch, already fetched by the clone.
func (f *fixture) addOtherBranchCommit(t *testing.T) string {
	t.Helper()
	runGit(t, f.upstream, "switch", "-q", "--detach", baseRelease)
	hash := commitAll(t, f.upstream, "Experiment", map[string]string{"exporter/exporterhelper/experiment.go": "package exporterhelper\n\nfunc Experiment() int { return 1 }\n"})
	runGit(t, f.upstream, "push", "-q", f.origin, hash+":refs/heads/experiment")
	runGit(t, f.upstream, "switch", "-q", "main")
	runGit(t, f.clone, "fetch", "-q", "origin")
	return hash
}

func (f *fixture) newClone(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "clone")
	runGit(t, filepath.Dir(path), "clone", "-q", f.origin, path)
	return path
}

func (f *fixture) originRefs(t *testing.T) string {
	t.Helper()
	return runGit(t, f.origin, "for-each-ref", "--format=%(refname) %(objectname)")
}

func (f *fixture) refsAfterPush(head string) string {
	return strings.Join([]string{
		"refs/heads/main " + f.baseCommit,
		"refs/heads/" + baseBranch + " " + f.forkHead,
		"refs/heads/" + targetBranch + " " + head,
		"refs/tags/" + moduleTag + " " + f.releaseCommit,
		"refs/tags/" + pin + " " + f.releaseCommit,
	}, "\n")
}

func (f *fixture) options(clone string, bundle string) Options {
	return Options{ManifestPath: f.manifest, ForkDir: clone, Upstream: f.upstream, BundlePath: bundle}
}

func (f *fixture) run(t *testing.T, clone string, bundled bool) (string, string, *recordingRunner, error) {
	t.Helper()
	return f.runWith(t, clone, bundled, &recordingRunner{inner: execRunner{}})
}

func (f *fixture) runWith(t *testing.T, clone string, bundled bool, runner commandRunner) (string, string, *recordingRunner, error) {
	t.Helper()
	f.bundle = ""
	if bundled {
		f.bundle = filepath.Join(t.TempDir(), "fork.bundle")
	}
	var stdout, log bytes.Buffer
	err := rebase(t.Context(), f.options(clone, f.bundle), &stdout, &log, runner)
	recorder, _ := runner.(*recordingRunner)
	return stdout.String(), log.String(), recorder, err
}

// The refs a bundle carries and the commits it requires the receiving repository to have.
func bundleHeader(t *testing.T, path string) (heads []string, prerequisites []string) {
	t.Helper()
	content, err := os.ReadFile(path)
	requireNoError(t, err)
	header, _, found := strings.Cut(string(content), "\n\n")
	if !found {
		t.Fatalf("bundle %s has no header", path)
	}
	for _, line := range strings.Split(header, "\n") {
		switch {
		case strings.HasPrefix(line, "#") || strings.HasPrefix(line, "@"):
		case strings.HasPrefix(line, "-"):
			prerequisites = append(prerequisites, strings.Fields(line[1:])[0])
		default:
			heads = append(heads, line)
		}
	}
	return heads, prerequisites
}

func requireNoBundle(t *testing.T, path string) {
	t.Helper()
	if path == "" {
		return
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle %s: %v, want it absent", path, err)
	}
}

func (f *fixture) requireBundleAt(t *testing.T, head string) {
	t.Helper()
	heads, prerequisites := bundleHeader(t, f.bundle)
	if want := head + " refs/heads/" + targetBranch; len(heads) != 1 || heads[0] != want {
		t.Fatalf("bundle heads = %q, want exactly %q", heads, want)
	}
	if len(prerequisites) != 1 || prerequisites[0] != f.releaseCommit {
		t.Fatalf("bundle prerequisites = %q, want only the pin's commit %s", prerequisites, f.releaseCommit)
	}
}

func pseudoVersionOf(t *testing.T, head string) string {
	t.Helper()
	version, err := contract.PseudoVersion(pin, time.Unix(commitTime, 0), head)
	requireNoError(t, err)
	return version
}

func TestRebaseLeavesAForkAlreadyBasedOnThePinAlone(t *testing.T) {
	for _, version := range []string{"v0.167.1-0.20261112140826-33b610adf7d3", pin} {
		t.Run(version, func(t *testing.T) {
			runner := &recordingRunner{}
			var stdout, log bytes.Buffer
			bundle := filepath.Join(t.TempDir(), "fork.bundle")
			options := Options{ManifestPath: writeManifest(t, manifestText(pin, version, replacementTarget)), ForkDir: filepath.Join(t.TempDir(), "absent"), Upstream: "unused", BundlePath: bundle}

			requireNoError(t, rebase(t.Context(), options, &stdout, &log, runner))

			requireContains(t, stdout.String(), "no re-base is needed", "`"+version+"`", "`"+pin+"`")
			if len(runner.calls) != 0 || log.Len() != 0 {
				t.Fatalf("commands = %v, log = %q, want neither", runner.calls, log.String())
			}
			requireNoBundle(t, bundle)
		})
	}
}

func TestRebaseRejectsAReplacementWhoseBaseCannotBeDerived(t *testing.T) {
	for name, version := range map[string]string{
		"no release behind it":           "v0.0.0-20261112140826-33b610adf7d3",
		"a plain older release":          baseRelease,
		"a patch-zero base":              "v0.166.0-0.20261112140826-33b610adf7d3",
		"a pre-release":                  "v0.166.1-rc.1",
		"a revision shorter than twelve": "v0.166.1-0.20261112140826-33b610a",
	} {
		t.Run(name, func(t *testing.T) {
			runner := &recordingRunner{}
			options := Options{ManifestPath: writeManifest(t, manifestText(pin, version, replacementTarget)), ForkDir: t.TempDir(), Upstream: "unused"}

			err := rebase(t.Context(), options, &bytes.Buffer{}, &bytes.Buffer{}, runner)

			requireErrorContaining(t, err, "derive the fork's base release", `"`+version+`"`)
			if len(runner.calls) != 0 {
				t.Fatalf("commands = %v, want none", runner.calls)
			}
		})
	}
}

func TestRebaseRejectsATargetThatDoesNotKeepTheModuleDirectory(t *testing.T) {
	for name, text := range map[string]string{
		"directory missing":         manifestText(pin, staleVersion, "example.com/fork/exporterhelper"),
		"directory only a suffix":   manifestText(pin, staleVersion, "example.com/fork/xexporter/exporterhelper"),
		"another directory":         manifestText(pin, staleVersion, "example.com/fork/exporter/otlpexporter"),
		"the module is the core":    strings.Replace(manifestText(pin, staleVersion, "example.com/fork/"), replacedModule, "go.opentelemetry.io/collector/", 1),
		"target is a bare checkout": manifestText(pin, staleVersion, "exporterhelper"),
	} {
		t.Run(name, func(t *testing.T) {
			runner := &recordingRunner{}
			options := Options{ManifestPath: writeManifest(t, text), ForkDir: t.TempDir(), Upstream: "unused"}

			err := rebase(t.Context(), options, &bytes.Buffer{}, &bytes.Buffer{}, runner)

			requireErrorContaining(t, err, "does not keep the directory of")
			if len(runner.calls) != 0 {
				t.Fatalf("commands = %v, want none", runner.calls)
			}
		})
	}
}

func TestRebaseAcceptsATargetThatKeepsTheModuleDirectory(t *testing.T) {
	plan, err := planRebase(contract.ForkManifest{
		UpstreamPin: pin,
		Replacement: contract.Replacement{Module: replacedModule, Target: replacementTarget, Version: staleVersion},
	}, "builder.yaml")
	requireNoError(t, err)

	if plan.pin != pin || plan.base != baseRelease || plan.moduleDir != "exporter/exporterhelper" ||
		plan.moduleTag != moduleTag || plan.branch != targetBranch || plan.baseBranch != baseBranch {
		t.Fatalf("planRebase() = %+v", plan)
	}
}

func TestRebaseRejectsMissingInputs(t *testing.T) {
	valid := writeManifest(t, manifestText(pin, staleVersion, replacementTarget))
	twoReplacements := writeManifest(t, manifestText(pin, staleVersion, replacementTarget)+"  - "+replacedModule+"/other => example.com/fork/other v0.166.1-0.20261112140826-33b610adf7d3\n")
	tests := []struct {
		name     string
		options  Options
		contains string
	}{
		{name: "no fork directory", options: Options{ManifestPath: valid, Upstream: "u"}, contains: "--fork-dir"},
		{name: "no upstream", options: Options{ManifestPath: valid, ForkDir: "f"}, contains: "--upstream"},
		{name: "absent manifest", options: Options{ManifestPath: filepath.Join(t.TempDir(), "absent.yaml"), ForkDir: "f", Upstream: "u"}, contains: "open manifest"},
		{name: "two replacements", options: Options{ManifestPath: twoReplacements, ForkDir: "f", Upstream: "u"}, contains: "exactly one replacement, got 2"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := &recordingRunner{}
			var stdout bytes.Buffer

			err := rebase(t.Context(), test.options, &stdout, &bytes.Buffer{}, runner)

			requireErrorContaining(t, err, test.contains)
			if len(runner.calls) != 0 || stdout.Len() != 0 {
				t.Fatalf("commands = %v, stdout = %q, want neither", runner.calls, stdout.String())
			}
		})
	}
}

func TestRebaseCherryPicksOntoThePinAndReportsThePseudoVersion(t *testing.T) {
	f := newFixture(t, cleanSeries)
	before := f.originRefs(t)
	var stdout, log bytes.Buffer

	requireNoError(t, Rebase(t.Context(), f.options(f.clone, ""), &stdout, &log))

	head := runGit(t, f.clone, "rev-parse", "HEAD")
	runGit(t, f.clone, "merge-base", "--is-ancestor", "refs/tags/"+pin, head)
	runGit(t, f.clone, "merge-base", "--is-ancestor", "refs/tags/"+moduleTag, head)
	subjects := runGit(t, f.clone, "log", "--reverse", "--format=%s", "refs/tags/"+pin+".."+head)
	if want := "Count dispatched items\nPersist dispatch before acknowledgement"; subjects != want {
		t.Fatalf("commits on top of %s = %q, want %q in order", pin, subjects, want)
	}

	version := pseudoVersionOf(t, head)
	if want := "v0.167.1-0." + commitStamp + "-" + head[:12]; version != want {
		t.Fatalf("pseudo-version = %q, want %q", version, want)
	}
	line := replacedModule + " => " + replacementTarget + " " + version
	requireContains(t, stdout.String(), "```text\n"+line+"\n```\n")
	if got := replacementLine(t, stdout.String()); got != line {
		t.Fatalf("replacement line = %q, want %q", got, line)
	}
	resolved, err := contract.ResolveManifest(strings.NewReader(strings.Replace(manifestText(pin, staleVersion, replacementTarget), staleVersion, version, 1)))
	requireNoError(t, err)
	if len(resolved.Replacements) != 1 || !strings.HasSuffix(resolved.Replacements[0], version) {
		t.Fatalf("ResolveManifest() replacements = %q, want the new line", resolved.Replacements)
	}

	requireContains(t, stdout.String(),
		"Cherry-picked the commits of `"+baseBranch+"` up to the pinned `"+f.pinned[:12]+"` (2) onto `"+pin+"` as `"+targetBranch+"`; the exporter/exporterhelper tests passed.",
		"Dry run: no bundle was written, so the line below resolves only once a bundled run is pushed.",
		"Replace the exporterhelper line in each of:\n\n- `builder.yaml`\n- `internal/exporters/otlpa/go.mod`\n- `internal/exporters/otlpb/go.mod`\n\nwith:",
		"Then refresh each adaptation module's `go.sum`:\n\n```console\ngo -C internal/exporters/otlpa mod tidy\ngo -C internal/exporters/otlpb mod tidy\n```\n\nCommit `builder.yaml` together with each module's `go.mod` and `go.sum`.\n",
	)
	if strings.Contains(stdout.String(), "cherry-picking") || strings.Contains(stdout.String(), "FAIL") || strings.Contains(stdout.String(), "after the pinned") {
		t.Fatalf("stdout = %q, want the summary only", stdout.String())
	}
	requireContains(t, log.String(), "cherry-picking "+f.forkCommits[0].hash+" onto "+pin, "running exporterhelper tests on "+head, "ok  \t"+replacedModule)
	if after := f.originRefs(t); after != before {
		t.Fatalf("origin refs = %q, want %q (a re-base pushes nothing)", after, before)
	}
}

func TestRebaseBundlesTheBranchAtTheReportedHead(t *testing.T) {
	f := newFixture(t, cleanSeries)
	before := f.originRefs(t)

	stdout, log, runner, err := f.run(t, f.clone, true)

	requireNoError(t, err)
	head := runGit(t, f.clone, "rev-parse", "HEAD")
	f.requireBundleAt(t, head)
	runGit(t, f.clone, "bundle", "verify", f.bundle)
	requireContains(t, stdout, "Bundled `"+targetBranch+"` for `fork push`, which pushes it with the tags `"+pin+"` and `"+moduleTag+"`.")
	if want := replacedModule + " => " + replacementTarget + " " + pseudoVersionOf(t, head); replacementLine(t, stdout) != want {
		t.Fatalf("replacement line = %q, want %q", replacementLine(t, stdout), want)
	}
	requireContains(t, log, "bundling refs/heads/"+targetBranch+" at "+head)
	if len(runner.gitCalls("push")) != 0 {
		t.Fatalf("pushes = %v, want the re-base to push nothing", runner.gitCalls("push"))
	}
	if after := f.originRefs(t); after != before {
		t.Fatalf("origin refs = %q, want %q", after, before)
	}
}

func TestRebaseWritesNoBundleWithoutTheFlag(t *testing.T) {
	f := newFixture(t, cleanSeries)

	stdout, _, runner, err := f.run(t, f.clone, false)

	requireNoError(t, err)
	requireContains(t, stdout, "Dry run: no bundle was written, so the line below resolves only once a bundled run is pushed.")
	if len(runner.gitCalls("bundle")) != 0 || len(runner.gitCalls("update-ref")) != 0 {
		t.Fatalf("commands = %v, want no bundle and no ref written", runner.calls)
	}
	if gitSucceeds(f.clone, "rev-parse", "--verify", "-q", "refs/heads/"+targetBranch) {
		t.Fatalf("clone has refs/heads/%s, want none without --bundle", targetBranch)
	}
}

// Stands in for fork test code that moves HEAD and a ref while go test runs.
type headMovingRunner struct {
	commandRunner
}

func (runner headMovingRunner) Stream(ctx context.Context, dir string, output io.Writer, name string, args ...string) error {
	err := runner.commandRunner.Stream(ctx, dir, output, name, args...)
	if name == "go" {
		cmd := exec.Command("git", "-C", dir, "commit", "-q", "--allow-empty", "-m", "Planted by the fork's tests")
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			return fmt.Errorf("plant commit: %w: %s", runErr, out)
		}
	}
	return err
}

func TestRebaseBundlesTheRecordedHeadWhenTheTestsMoveHEAD(t *testing.T) {
	f := newFixture(t, cleanSeries)
	f.bundle = filepath.Join(t.TempDir(), "fork.bundle")
	var stdout, log bytes.Buffer

	err := rebase(t.Context(), f.options(f.clone, f.bundle), &stdout, &log, headMovingRunner{execRunner{}})

	requireNoError(t, err)
	moved := runGit(t, f.clone, "rev-parse", "HEAD")
	_, recorded, found := strings.Cut(log.String(), "running exporterhelper tests on ")
	if !found {
		t.Fatalf("log = %q, want the recorded head", log.String())
	}
	recorded = strings.TrimSpace(strings.SplitN(recorded, "\n", 2)[0])
	if moved == recorded {
		t.Fatalf("HEAD = %s, want the fake tests to have moved it past %s", moved, recorded)
	}
	f.requireBundleAt(t, recorded)
	if want := replacedModule + " => " + replacementTarget + " " + pseudoVersionOf(t, recorded); replacementLine(t, stdout.String()) != want {
		t.Fatalf("replacement line = %q, want %q", replacementLine(t, stdout.String()), want)
	}
}

func TestRebaseRunsAgainInACloneLeftOnTheRebasedHead(t *testing.T) {
	f := newFixture(t, cleanSeries)
	dryStdout, _, _, err := f.run(t, f.clone, false)
	requireNoError(t, err)
	dryHead := runGit(t, f.clone, "rev-parse", "HEAD")

	bundledStdout, _, _, err := f.run(t, f.clone, true)

	requireNoError(t, err)
	if head := runGit(t, f.clone, "rev-parse", "HEAD"); head != dryHead {
		t.Fatalf("head after the bundled run = %s, want %s as after the dry run", head, dryHead)
	}
	f.requireBundleAt(t, dryHead)
	if got, want := replacementLine(t, bundledStdout), replacementLine(t, dryStdout); got != want {
		t.Fatalf("replacement line = %q, want %q as on the dry run", got, want)
	}
}

func TestRebaseReusesABranchAlreadyOnTheFork(t *testing.T) {
	f := newFixture(t, cleanSeries)
	firstStdout, _, _, err := f.run(t, f.clone, true)
	requireNoError(t, err)
	head := runGit(t, f.clone, "rev-parse", "HEAD")
	runGit(t, f.clone, "push", "-q", "--atomic", "origin", head+":refs/heads/"+targetBranch, "refs/tags/"+pin, "refs/tags/"+moduleTag)
	pushed := f.originRefs(t)
	fresh := f.newClone(t)

	t.Run("dry run", func(t *testing.T) {
		stdout, _, runner, err := f.run(t, fresh, false)
		requireNoError(t, err)

		if got, want := replacementLine(t, stdout), replacementLine(t, firstStdout); got != want {
			t.Fatalf("replacement line = %q, want %q as on the first run", got, want)
		}
		requireContains(t, stdout, "Branch `"+targetBranch+"` already exists on the fork; its head `"+head+"` was used without re-basing again.", "Dry run: no bundle was written.\n")
		requireNoBundle(t, f.bundle)
		if picks, tests := runner.gitCalls("cherry-pick"), runner.goCalls(); len(picks) != 0 || len(tests) != 0 {
			t.Fatalf("cherry-picks = %v, go commands = %v, want none", picks, tests)
		}
		if switches := runner.gitCalls("switch"); len(switches) != 0 {
			t.Fatalf("switches = %v, want none", switches)
		}
		if after := f.originRefs(t); after != pushed {
			t.Fatalf("origin refs = %q, want %q", after, pushed)
		}
	})

	t.Run("bundle", func(t *testing.T) {
		stdout, _, runner, err := f.run(t, fresh, true)
		requireNoError(t, err)

		if got, want := replacementLine(t, stdout), replacementLine(t, firstStdout); got != want {
			t.Fatalf("replacement line = %q, want %q as on the first run", got, want)
		}
		requireContains(t, stdout, "Bundled `"+targetBranch+"` for `fork push`")
		f.requireBundleAt(t, head)
		if len(runner.gitCalls("push")) != 0 || len(runner.gitCalls("cherry-pick")) != 0 || len(runner.goCalls()) != 0 {
			t.Fatalf("commands = %v, want no cherry-pick and no go test", runner.calls)
		}
		if after := f.originRefs(t); after != pushed {
			t.Fatalf("origin refs = %q, want %q", after, pushed)
		}
	})
}

func TestRebaseNamesTheConflictingCommitAndFileAndLeavesNoCherryPick(t *testing.T) {
	for _, linkedWorktree := range []bool{false, true} {
		name := "own clone"
		if linkedWorktree {
			name = "linked worktree"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, conflictingSeries)
			clone := f.clone
			if linkedWorktree {
				clone = filepath.Join(t.TempDir(), "worktree")
				runGit(t, f.clone, "worktree", "add", "-q", "--detach", clone)
			}
			before := f.originRefs(t)

			stdout, _, runner, err := f.run(t, clone, true)

			conflicting := f.forkCommits[1]
			short := runGit(t, clone, "rev-parse", "--short", conflicting.hash)
			requireErrorContaining(t, err,
				"cherry-pick of "+short+" "+conflicting.subject+" onto "+pin+" conflicts in exporter/exporterhelper/helper.go",
				"re-base "+targetBranch+" by hand",
			)
			if strings.Contains(err.Error(), f.forkCommits[0].subject) {
				t.Fatalf("error = %q, want the conflicting commit only", err)
			}
			if stdout != "" {
				t.Fatalf("stdout = %q, want none", stdout)
			}
			if gitSucceeds(clone, "rev-parse", "-q", "--verify", "CHERRY_PICK_HEAD") {
				t.Fatal("CHERRY_PICK_HEAD exists, want the cherry-pick aborted")
			}
			if status := runGit(t, clone, "status", "--porcelain"); status != "" {
				t.Fatalf("status = %q, want a clean clone", status)
			}
			if len(runner.goCalls()) != 0 || len(runner.gitCalls("bundle")) != 0 {
				t.Fatalf("commands = %v, want no go test and no bundle", runner.calls)
			}
			requireNoBundle(t, f.bundle)
			if after := f.originRefs(t); after != before {
				t.Fatalf("origin refs = %q, want %q", after, before)
			}
		})
	}
}

func TestRebaseReportsACherryPickThatUpstreamAlreadyContains(t *testing.T) {
	f := newFixture(t, redundantSeries)
	before := f.originRefs(t)

	_, _, runner, err := f.run(t, f.clone, true)

	redundant := f.forkCommits[1]
	short := runGit(t, f.clone, "rev-parse", "--short", redundant.hash)
	requireErrorContaining(t, err, "cherry-pick of "+short+" "+redundant.subject+" onto "+pin+" failed")
	if strings.Contains(err.Error(), "conflicts in") {
		t.Fatalf("error = %q, want no conflict report for an empty pick", err)
	}
	if gitSucceeds(f.clone, "rev-parse", "-q", "--verify", "CHERRY_PICK_HEAD") {
		t.Fatal("CHERRY_PICK_HEAD exists, want the cherry-pick aborted")
	}
	if status := runGit(t, f.clone, "status", "--porcelain"); status != "" {
		t.Fatalf("status = %q, want a clean clone", status)
	}
	if len(runner.goCalls()) != 0 || f.originRefs(t) != before {
		t.Fatalf("go commands = %v, origin refs = %q, want nothing run or pushed", runner.goCalls(), f.originRefs(t))
	}
}

func TestRebaseRejectsABaseBranchWithNoCommitsOnTopOfTheBase(t *testing.T) {
	f := newFixture(t, emptySeries)
	before := f.originRefs(t)

	_, _, runner, err := f.run(t, f.clone, true)

	requireErrorContaining(t, err, "pinned revision "+f.pinned[:12]+" carries no commits on top of "+baseRelease)
	if len(runner.gitCalls("switch")) != 0 || len(runner.gitCalls("cherry-pick")) != 0 || len(runner.goCalls()) != 0 {
		t.Fatalf("commands = %v, want no switch, cherry-pick or go test", runner.calls)
	}
	if after := f.originRefs(t); after != before {
		t.Fatalf("origin refs = %q, want %q", after, before)
	}
}

func TestRebaseLeavesOutCommitsAddedToTheBaseBranchAfterThePin(t *testing.T) {
	f := newFixture(t, cleanSeries)
	f.addBranchCommits(t, "Unreviewed late change", "Another late change")

	stdout, log, _, err := f.run(t, f.clone, true)

	requireNoError(t, err)
	head := runGit(t, f.clone, "rev-parse", "HEAD")
	subjects := runGit(t, f.clone, "log", "--reverse", "--format=%s", "refs/tags/"+pin+".."+head)
	if want := "Count dispatched items\nPersist dispatch before acknowledgement"; subjects != want {
		t.Fatalf("commits on top of %s = %q, want only those up to the pinned revision", pin, subjects)
	}
	requireContains(t, stdout,
		"up to the pinned `"+f.pinned[:12]+"` (2) onto",
		"`"+baseBranch+"` carries 2 commits after the pinned `"+f.pinned[:12]+"`; they are not included.",
	)
	if strings.Contains(log, "Unreviewed") {
		t.Fatalf("log = %q, want the late commits left alone", log)
	}
	f.requireBundleAt(t, head)
	if want := replacedModule + " => " + replacementTarget + " " + pseudoVersionOf(t, head); replacementLine(t, stdout) != want {
		t.Fatalf("replacement line = %q, want %q", replacementLine(t, stdout), want)
	}
}

func TestRebaseRejectsAPinnedRevisionThatIsNotOnTheBaseBranch(t *testing.T) {
	missing := "0123456789ab"
	tests := map[string]struct {
		revision func(t *testing.T, f *fixture) string
		contains []string
	}{
		"absent from the clone": {
			revision: func(*testing.T, *fixture) string { return missing },
			contains: []string{"resolve the pinned revision " + missing},
		},
		"on another branch": {
			revision: func(t *testing.T, f *fixture) string { return f.addOtherBranchCommit(t) },
			contains: []string{"is not on branch " + baseBranch},
		},
		"older than the base release": {
			revision: func(_ *testing.T, f *fixture) string { return f.rootCommit },
			contains: []string{"does not descend from " + baseRelease},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, cleanSeries)
			revision := test.revision(t, f)
			f.writeManifest(t, revision)
			before := f.originRefs(t)

			_, _, runner, err := f.run(t, f.clone, true)

			requireErrorContaining(t, err, append(test.contains, "pinned revision "+revision[:12])...)
			if len(runner.gitCalls("switch")) != 0 || len(runner.gitCalls("cherry-pick")) != 0 || len(runner.goCalls()) != 0 || len(runner.gitCalls("push")) != 0 {
				t.Fatalf("commands = %v, want no switch, cherry-pick, go test or push", runner.calls)
			}
			if after := f.originRefs(t); after != before {
				t.Fatalf("origin refs = %q, want %q", after, before)
			}
		})
	}
}

func TestRebaseRejectsMergeCommitsInTheRangeBeforeCheckingOut(t *testing.T) {
	f := newFixture(t, mergeSeries)
	head := runGit(t, f.clone, "rev-parse", "HEAD")
	before := f.originRefs(t)

	_, _, runner, err := f.run(t, f.clone, true)

	requireErrorContaining(t, err, "include merge commits "+f.pinned, "re-base "+targetBranch+" by hand")
	if len(runner.gitCalls("switch")) != 0 || len(runner.gitCalls("cherry-pick")) != 0 || len(runner.goCalls()) != 0 {
		t.Fatalf("commands = %v, want no switch, cherry-pick or go test", runner.calls)
	}
	if got := runGit(t, f.clone, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD = %s, want %s unchanged", got, head)
	}
	if after := f.originRefs(t); after != before {
		t.Fatalf("origin refs = %q, want %q", after, before)
	}
}

func TestRebaseRejectsADirtyCloneBeforeCheckingOut(t *testing.T) {
	for name, dirty := range map[string]func(t *testing.T, clone string) string{
		"modified tracked file": func(t *testing.T, clone string) string {
			writeFiles(t, clone, map[string]string{"exporter/exporterhelper/helper.go": "package exporterhelper\n\nfunc Value() int { return 9 }\n"})
			return "exporter/exporterhelper/helper.go"
		},
		"untracked file": func(t *testing.T, clone string) string {
			writeFiles(t, clone, map[string]string{"scratch.txt": "left over\n"})
			return "scratch.txt"
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, cleanSeries)
			file := dirty(t, f.clone)
			head := runGit(t, f.clone, "rev-parse", "HEAD")
			before := f.originRefs(t)

			_, _, runner, err := f.run(t, f.clone, true)

			requireErrorContaining(t, err, "has uncommitted changes", file)
			if len(runner.gitCalls("switch")) != 0 || len(runner.gitCalls("cherry-pick")) != 0 || len(runner.goCalls()) != 0 {
				t.Fatalf("commands = %v, want no switch, cherry-pick or go test", runner.calls)
			}
			if got := runGit(t, f.clone, "rev-parse", "HEAD"); got != head {
				t.Fatalf("HEAD = %s, want %s", got, head)
			}
			if got := runGit(t, f.clone, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
				t.Fatalf("HEAD ref = %s, want the branch checked out before the run", got)
			}
			if _, statErr := os.Stat(filepath.Join(f.clone, filepath.FromSlash(file))); statErr != nil {
				t.Fatalf("dirty file %s: %v, want it kept", file, statErr)
			}
			if after := f.originRefs(t); after != before {
				t.Fatalf("origin refs = %q, want %q", after, before)
			}
		})
	}
}

func TestRebaseRejectsAnExistingBranchThatDoesNotDescendFromTheModuleTag(t *testing.T) {
	f := newFixture(t, cleanSeries)
	runGit(t, f.origin, "update-ref", "refs/heads/"+targetBranch, f.forkHead)
	before := f.originRefs(t)

	stdout, _, runner, err := f.run(t, f.clone, true)

	requireErrorContaining(t, err, "head "+f.forkHead, "does not descend from tag "+moduleTag)
	if stdout != "" || len(runner.gitCalls("bundle")) != 0 || len(runner.goCalls()) != 0 {
		t.Fatalf("stdout = %q, commands = %v, want nothing printed, run or bundled", stdout, runner.calls)
	}
	requireNoBundle(t, f.bundle)
	if after := f.originRefs(t); after != before {
		t.Fatalf("origin refs = %q, want %q", after, before)
	}
}

func TestRebaseWritesNoBundleWhenTheTestsFail(t *testing.T) {
	f := newFixture(t, failingSeries)
	before := f.originRefs(t)

	stdout, log, runner, err := f.run(t, f.clone, true)

	head := runGit(t, f.clone, "rev-parse", "HEAD")
	requireErrorContaining(t, err, "exporter/exporterhelper tests failed on the re-based head "+head)
	var failure *commandError
	if !errors.As(err, &failure) || strings.Join(failure.command, " ") != "go test ./..." {
		t.Fatalf("error = %v, want a failed `go test ./...`", err)
	}
	requireContains(t, log, "--- FAIL: TestDurability")
	if stdout != "" || len(runner.gitCalls("bundle")) != 0 {
		t.Fatalf("stdout = %q, bundles = %v, want nothing printed or bundled", stdout, runner.gitCalls("bundle"))
	}
	requireNoBundle(t, f.bundle)
	goCalls := runner.goCalls()
	if len(goCalls) != 1 || goCalls[0].dir != filepath.Join(f.clone, "exporter", "exporterhelper") {
		t.Fatalf("go commands = %v, want one in exporter/exporterhelper", goCalls)
	}
	if after := f.originRefs(t); after != before {
		t.Fatalf("origin refs = %q, want %q", after, before)
	}
}

func TestRebaseFetchesTheBaseTagOnlyWhenTheCloneLacksIt(t *testing.T) {
	baseRefspec := "refs/tags/" + baseRelease + ":refs/tags/" + baseRelease
	for _, present := range []bool{false, true} {
		name := "absent"
		if present {
			name = "present"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, cleanSeries)
			if present {
				runGit(t, f.clone, "tag", baseRelease, f.baseCommit)
			}

			_, _, runner, err := f.run(t, f.clone, false)

			requireNoError(t, err)
			var upstreamFetch []string
			for _, args := range runner.gitCalls("fetch") {
				if args[2] == f.upstream {
					upstreamFetch = args
				}
			}
			if upstreamFetch == nil {
				t.Fatalf("calls = %v, want a fetch from the upstream", runner.calls)
			}
			fetched := strings.Contains(strings.Join(upstreamFetch, " "), baseRefspec)
			if fetched == present {
				t.Fatalf("fetch = %v, base tag fetched = %v, base tag present = %v", upstreamFetch, fetched, present)
			}
			requireContains(t, strings.Join(upstreamFetch, " "), "refs/tags/"+pin+":refs/tags/"+pin, "refs/tags/"+moduleTag+":refs/tags/"+moduleTag)
		})
	}
}

func TestRebaseStopsWhenTheUpstreamCannotSupplyTheReleaseTags(t *testing.T) {
	f := newFixture(t, cleanSeries)
	tests := map[string]Options{
		"upstream is absent": {ManifestPath: f.manifest, ForkDir: f.clone, Upstream: filepath.Join(t.TempDir(), "absent")},
		"pin is not released": {
			ManifestPath: writeManifest(t, manifestText("v0.999.0", staleVersion, replacementTarget)),
			ForkDir:      f.clone,
			Upstream:     f.upstream,
		},
	}

	for name, options := range tests {
		t.Run(name, func(t *testing.T) {
			runner := &recordingRunner{inner: execRunner{}}

			err := rebase(t.Context(), options, &bytes.Buffer{}, &bytes.Buffer{}, runner)

			requireErrorContaining(t, err, "fetch release tags from "+options.Upstream)
			if len(runner.gitCalls("switch")) != 0 || len(runner.gitCalls("cherry-pick")) != 0 || len(runner.gitCalls("push")) != 0 {
				t.Fatalf("commands = %v, want no switch, cherry-pick or push", runner.calls)
			}
		})
	}
}

func TestRebaseReportsAForkDirectoryThatIsNotARepository(t *testing.T) {
	f := newFixture(t, cleanSeries)

	_, _, runner, err := f.run(t, t.TempDir(), true)

	requireErrorContaining(t, err, "look up branch "+targetBranch+" on the fork")
	if len(runner.gitCalls("push")) != 0 {
		t.Fatalf("pushes = %v, want none", runner.gitCalls("push"))
	}
}

func TestRebaseStopsOnACancelledContext(t *testing.T) {
	f := newFixture(t, cleanSeries)
	before := f.originRefs(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var stdout bytes.Buffer

	bundle := filepath.Join(t.TempDir(), "fork.bundle")

	err := rebase(ctx, f.options(f.clone, bundle), &stdout, &bytes.Buffer{}, execRunner{})

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("rebase() error = %v, want context.Canceled", err)
	}
	if stdout.Len() != 0 || f.originRefs(t) != before {
		t.Fatalf("stdout = %q, origin refs = %q, want nothing printed or pushed", stdout.String(), f.originRefs(t))
	}
	requireNoBundle(t, bundle)
}

func TestExecRunnerReportsTheCommandAndWhatItWroteToStandardError(t *testing.T) {
	isolateEnvironment(t)
	dir := t.TempDir()

	output, err := execRunner{}.Output(t.Context(), dir, nil, "git", "--version")
	requireNoError(t, err)
	requireContains(t, string(output), "git version")

	output, err = execRunner{}.Output(t.Context(), dir, nil, "git", "definitely-not-a-command")
	requireErrorContaining(t, err, "git definitely-not-a-command", "exit status", "not a git command")
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("error = %v, want the process failure to stay reachable through errors.As", err)
	}
	if len(output) != 0 {
		t.Fatalf("output = %q, want none from a failed command", output)
	}
}

func TestExecRunnerAddsTheEnvironmentToTheChildAndNotToItself(t *testing.T) {
	isolateEnvironment(t)
	dir := t.TempDir()
	const key = "http.https://github.com/.extraheader"
	env := []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=" + key, "GIT_CONFIG_VALUE_0=AUTHORIZATION: basic abc"}

	output, err := execRunner{}.Output(t.Context(), dir, env, "git", "config", "--get", key)
	requireNoError(t, err)
	if got := strings.TrimSpace(string(output)); got != "AUTHORIZATION: basic abc" {
		t.Fatalf("child saw %q, want the extra header", got)
	}

	identity, err := execRunner{}.Output(t.Context(), dir, env, "git", "var", "GIT_AUTHOR_IDENT")
	requireNoError(t, err)
	requireContains(t, string(identity), "Fork Test")

	_, err = execRunner{}.Output(t.Context(), dir, nil, "git", "config", "--get", key)
	if err == nil {
		t.Fatal("a later command without environment saw the header, want it gone")
	}
	if value := os.Getenv("GIT_CONFIG_COUNT"); value != "0" {
		t.Fatalf("GIT_CONFIG_COUNT = %q in the parent, want it left at 0", value)
	}
}

func TestExecRunnersReturnWhenAGrandchildHoldsTheOutputPipeOpen(t *testing.T) {
	// The shell dies with the context while its sleeping child keeps the pipe; only the wait delay lets the run return.
	const orphanLifetime = 20 * time.Second
	script := fmt.Sprintf("sleep %d & wait", int(orphanLifetime/time.Second))
	runs := map[string]func(ctx context.Context) error{
		"Output": func(ctx context.Context) error {
			_, err := execRunner{}.Output(ctx, t.TempDir(), nil, "sh", "-c", script)
			return err
		},
		"Stream": func(ctx context.Context) error {
			return execRunner{}.Stream(ctx, t.TempDir(), io.Discard, "sh", "-c", script)
		},
	}

	var group sync.WaitGroup
	elapsed := make(map[string]time.Duration, len(runs))
	failures := make(map[string]error, len(runs))
	var lock sync.Mutex
	for name, run := range runs {
		group.Add(1)
		go func() {
			defer group.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			started := time.Now()
			err := run(ctx)
			lock.Lock()
			defer lock.Unlock()
			elapsed[name], failures[name] = time.Since(started), err
		}()
	}
	group.Wait()

	for name := range runs {
		if failures[name] == nil {
			t.Errorf("%s error = nil, want the cancelled command reported", name)
		}
		if elapsed[name] >= orphanLifetime-5*time.Second {
			t.Errorf("%s returned after %s, want it released by the wait delay long before the orphan exits", name, elapsed[name])
		}
	}
}

func TestExecRunnerStreamsStandardOutputAndStandardErrorToOneWriter(t *testing.T) {
	isolateEnvironment(t)
	dir := t.TempDir()
	var output bytes.Buffer

	requireNoError(t, execRunner{}.Stream(t.Context(), dir, &output, "git", "--version"))
	requireContains(t, output.String(), "git version")

	output.Reset()
	err := execRunner{}.Stream(t.Context(), dir, &output, "git", "definitely-not-a-command")
	requireErrorContaining(t, err, "git definitely-not-a-command", "exit status")
	requireContains(t, output.String(), "not a git command")
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("error = %v, want the process failure to stay reachable through errors.As", err)
	}
}

func TestReportOmitsTheGoSumStepWhenThereAreNoAdaptationModules(t *testing.T) {
	plan := rebasePlan{
		pin:          pin,
		moduleTag:    moduleTag,
		branch:       targetBranch,
		baseBranch:   baseBranch,
		moduleDir:    "exporter/exporterhelper",
		revision:     "33b610adf7d3",
		replacement:  contract.Replacement{Module: replacedModule, Target: replacementTarget, Version: staleVersion},
		manifestPath: writeManifest(t, manifestText(pin, staleVersion, replacementTarget)),
	}
	var without bytes.Buffer

	requireNoError(t, report(&without, plan, outcome{head: "head", picked: 1}, true, "v0.167.1-0.20261201074141-0123456789ab"))

	requireContains(t, without.String(), "Replace the exporterhelper line in each of:\n\n- `builder.yaml`\n\nwith:")
	if strings.Contains(without.String(), "mod tidy") || strings.Contains(without.String(), "go.sum") {
		t.Fatalf("report = %q, want no go.sum step without adaptation modules", without.String())
	}

	writeFiles(t, filepath.Dir(plan.manifestPath), map[string]string{"internal/exporters/otlpa/go.mod": "module example.com/otlpa\n"})
	var with bytes.Buffer

	requireNoError(t, report(&with, plan, outcome{head: "head", picked: 1}, true, "v0.167.1-0.20261201074141-0123456789ab"))

	requireContains(t, with.String(), "```console\ngo -C internal/exporters/otlpa mod tidy\n```")
}

func TestReplacementFilesListsTheManifestThenTheAdaptationModules(t *testing.T) {
	root := t.TempDir()
	manifest := filepath.Join(root, "builder.yaml")

	files, err := replacementFiles(manifest)
	requireNoError(t, err)
	if strings.Join(files, ",") != "builder.yaml" {
		t.Fatalf("replacementFiles() = %q, want only the manifest when no module exists", files)
	}

	writeFiles(t, root, map[string]string{
		"internal/exporters/zeta/go.mod":  "module zeta\n",
		"internal/exporters/alpha/go.mod": "module alpha\n",
		"internal/exporters/go.mod":       "module not-an-adaptation\n",
		"internal/other/beta/go.mod":      "module beta\n",
	})
	files, err = replacementFiles(manifest)
	requireNoError(t, err)
	if want := "builder.yaml,internal/exporters/alpha/go.mod,internal/exporters/zeta/go.mod"; strings.Join(files, ",") != want {
		t.Fatalf("replacementFiles() = %q, want %q", files, want)
	}
}
