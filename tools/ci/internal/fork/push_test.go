package fork

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const pushToken = "ghs_s3cr3tT0kenValue"

func pushCredential() string {
	return base64.StdEncoding.EncodeToString([]byte("x-access-token:" + pushToken))
}

// Replaces the outcome of every git push, so a failure can carry text the real git would not.
type pushFailingRunner struct {
	recordingRunner
	output string
	cause  error
}

func (runner *pushFailingRunner) Output(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
	if name == "git" && len(args) > 0 && args[0] == "push" {
		runner.calls = append(runner.calls, recordedCall{dir: dir, env: env, name: name, args: args})
		return nil, &commandError{command: append([]string{name}, args...), output: []byte(runner.output), cause: runner.cause}
	}
	return runner.recordingRunner.Output(ctx, dir, env, name, args...)
}

func (f *fixture) pushOptions(bundle string) PushOptions {
	return PushOptions{ManifestPath: f.manifest, BundlePath: bundle, Fork: f.origin, Upstream: f.upstream, Token: pushToken}
}

// The re-base job: bundles the branch in the fixture's clone and returns the bundle and the head it records.
func (f *fixture) rebaseToBundle(t *testing.T) (string, string) {
	t.Helper()
	_, _, _, err := f.run(t, f.clone, true)
	requireNoError(t, err)
	return f.bundle, runGit(t, f.clone, "rev-parse", "HEAD")
}

func (f *fixture) runPush(t *testing.T, options PushOptions, runner commandRunner) (string, string, error) {
	t.Helper()
	var stdout, log bytes.Buffer
	err := push(t.Context(), options, &stdout, &log, runner)
	return stdout.String(), log.String(), err
}

// Points the push's temporary directory at a directory the test can inspect afterwards.
func pushTemporaryRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	return root
}

func requireEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	requireNoError(t, err)
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("%s holds %q, want it empty", dir, names)
	}
}

func requireNoCredential(t *testing.T, where string, text string) {
	t.Helper()
	if strings.Contains(text, pushToken) || strings.Contains(text, pushCredential()) {
		t.Fatalf("%s = %q, want no credential", where, text)
	}
}

func TestPushLeavesAForkAlreadyBasedOnThePinAlone(t *testing.T) {
	temporary := pushTemporaryRoot(t)
	runner := &recordingRunner{}
	options := PushOptions{
		ManifestPath: writeManifest(t, manifestText(pin, "v0.167.1-0.20261112140826-33b610adf7d3", replacementTarget)),
		Fork:         "fork", Upstream: "upstream", Token: pushToken,
	}
	f := &fixture{}

	stdout, log, err := f.runPush(t, options, runner)

	requireNoError(t, err)
	requireContains(t, stdout, "no re-base is needed", "`"+pin+"`")
	if len(runner.calls) != 0 || log != "" {
		t.Fatalf("commands = %v, log = %q, want neither", runner.calls, log)
	}
	requireEmptyDir(t, temporary)
}

func TestPushRequiresABundleWhenTheForkIsNotBasedOnThePin(t *testing.T) {
	temporary := pushTemporaryRoot(t)
	runner := &recordingRunner{}
	options := PushOptions{ManifestPath: writeManifest(t, manifestText(pin, staleVersion, replacementTarget)), Fork: "fork", Upstream: "upstream", Token: pushToken}

	_, _, err := (&fixture{}).runPush(t, options, runner)

	requireErrorContaining(t, err, "--bundle", staleVersion, pin)
	if len(runner.calls) != 0 {
		t.Fatalf("commands = %v, want none", runner.calls)
	}
	requireEmptyDir(t, temporary)
}

func TestPushRejectsMissingInputsBeforeAnyGitCommand(t *testing.T) {
	manifest := writeManifest(t, manifestText(pin, staleVersion, replacementTarget))
	tests := map[string]struct {
		options  PushOptions
		contains string
	}{
		"empty token":    {options: PushOptions{ManifestPath: manifest, BundlePath: "b", Fork: "f", Upstream: "u"}, contains: TokenEnv},
		"empty fork":     {options: PushOptions{ManifestPath: manifest, BundlePath: "b", Upstream: "u", Token: pushToken}, contains: "--fork"},
		"empty upstream": {options: PushOptions{ManifestPath: manifest, BundlePath: "b", Fork: "f", Token: pushToken}, contains: "--upstream"},
		"token before the manifest is read": {
			options:  PushOptions{ManifestPath: filepath.Join(t.TempDir(), "absent.yaml"), BundlePath: "b", Fork: "f", Upstream: "u"},
			contains: TokenEnv,
		},
		"absent manifest": {
			options:  PushOptions{ManifestPath: filepath.Join(t.TempDir(), "absent.yaml"), BundlePath: "b", Fork: "f", Upstream: "u", Token: pushToken},
			contains: "open manifest",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			temporary := pushTemporaryRoot(t)
			runner := &recordingRunner{}
			var stdout bytes.Buffer

			err := push(t.Context(), test.options, &stdout, &bytes.Buffer{}, runner)

			requireErrorContaining(t, err, test.contains)
			if name == "token before the manifest is read" && strings.Contains(err.Error(), "open manifest") {
				t.Fatalf("error = %q, want the token refused before the manifest is read", err)
			}
			if len(runner.calls) != 0 || stdout.Len() != 0 {
				t.Fatalf("commands = %v, stdout = %q, want neither", runner.calls, stdout.String())
			}
			requireEmptyDir(t, temporary)
		})
	}
}

func TestPushSendsTheBranchAndBothUpstreamTagsToTheFork(t *testing.T) {
	f := newFixture(t, cleanSeries)
	bundle, head := f.rebaseToBundle(t)
	// The re-base job's clone is not trusted: its tags may point anywhere.
	runGit(t, f.clone, "tag", "-f", pin, f.baseCommit)
	runGit(t, f.clone, "tag", "-f", moduleTag, f.rootCommit)
	before := f.originRefs(t)
	temporary := pushTemporaryRoot(t)
	runner := &recordingRunner{inner: execRunner{}}

	stdout, log, err := f.runPush(t, f.pushOptions(bundle), runner)

	requireNoError(t, err)
	if got, want := f.originRefs(t), f.refsAfterPush(head); got != want {
		t.Fatalf("fork refs = %q, want %q (was %q)", got, want, before)
	}
	requireContains(t, stdout, "Pushed `"+targetBranch+"` at `"+head+"` and the tags `"+pin+"` and `"+moduleTag+"` to "+f.origin, "the head resolves as `"+pseudoVersionOf(t, head)+"`")
	requireNoCredential(t, "stdout", stdout)
	requireNoCredential(t, "log", log)
	requireEmptyDir(t, temporary)

	credential := pushCredential()
	pushes := runner.gitCalls("push")
	wantPush := []string{"push", "--atomic", f.origin, head + ":refs/heads/" + targetBranch, "refs/tags/" + pin, "refs/tags/" + moduleTag}
	if len(pushes) != 1 || strings.Join(pushes[0], "\n") != strings.Join(wantPush, "\n") {
		t.Fatalf("pushes = %v, want %v", pushes, wantPush)
	}
	for _, call := range runner.calls {
		if call.name != "git" {
			t.Fatalf("command %s %v, want git only", call.name, call.args)
		}
		for _, argument := range call.args {
			requireNoCredential(t, "arguments of git "+strings.Join(call.args, " "), argument)
		}
		isPush := call.args[0] == "push"
		carries := false
		for _, entry := range call.env {
			if strings.Contains(entry, credential) || strings.Contains(entry, pushToken) {
				carries = true
			}
		}
		if carries != isPush {
			t.Fatalf("git %v: environment carries the credential = %v, want %v (only the push)", call.args, carries, isPush)
		}
		requireIsolation(t, call)
		if isPush {
			requireContains(t, strings.Join(call.env, "\n"),
				"GIT_CONFIG_COUNT=2",
				"GIT_CONFIG_KEY_1=http.https://github.com/.extraheader",
				"GIT_CONFIG_VALUE_1=AUTHORIZATION: basic "+credential,
			)
		}
	}

	t.Run("pushing the same bundle again changes nothing", func(t *testing.T) {
		_, _, err := f.runPush(t, f.pushOptions(bundle), &recordingRunner{inner: execRunner{}})

		requireNoError(t, err)
		if got, want := f.originRefs(t), f.refsAfterPush(head); got != want {
			t.Fatalf("fork refs = %q, want %q", got, want)
		}
	})
}

// Every command runs against the temporary repository with git's own configuration out of the way.
func requireIsolation(t *testing.T, call recordedCall) {
	t.Helper()
	env := strings.Join(call.env, "\n")
	requireContains(t, env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_KEY_0=core.hooksPath", "GIT_TERMINAL_PROMPT=0")
	var hooks string
	for _, entry := range call.env {
		if value, found := strings.CutPrefix(entry, "GIT_CONFIG_VALUE_0="); found {
			hooks = value
		}
	}
	if hooks == "" {
		t.Fatalf("git %v: environment %q names no hooks directory", call.args, call.env)
	}
	if !strings.HasPrefix(call.dir, filepath.Dir(hooks)) {
		t.Fatalf("git %v runs in %s, want it inside the temporary directory %s", call.args, call.dir, filepath.Dir(hooks))
	}
	if call.args[0] == "init" {
		requireContains(t, strings.Join(call.args, " "), "--template=", "--bare")
	}
}

func TestPushNeverRunsHooksFromTheAmbientGitConfiguration(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "hook-ran")
	hook := "#!/bin/sh\necho ran >> '" + marker + "'\nexit 0\n"
	installHook := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "pre-push"), []byte(hook), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tests := map[string]func(t *testing.T, config string, dir string){
		"hooks path in the global configuration": func(t *testing.T, config string, dir string) {
			installHook(t, dir)
			runGit(t, filepath.Dir(config), "config", "--file", config, "core.hooksPath", dir)
		},
		"template directory in the global configuration": func(t *testing.T, config string, dir string) {
			installHook(t, filepath.Join(dir, "hooks"))
			runGit(t, filepath.Dir(config), "config", "--file", config, "init.templateDir", dir)
		},
		"template directory in the environment": func(t *testing.T, config string, dir string) {
			installHook(t, filepath.Join(dir, "hooks"))
			t.Setenv("GIT_TEMPLATE_DIR", dir)
		},
	}

	for name, ambient := range tests {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, cleanSeries)
			bundle, head := f.rebaseToBundle(t)
			config := filepath.Join(t.TempDir(), "gitconfig")
			if err := os.WriteFile(config, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			ambient(t, config, filepath.Join(t.TempDir(), "ambient"))
			t.Setenv("GIT_CONFIG_GLOBAL", config)

			control := filepath.Join(t.TempDir(), "control")
			runGit(t, filepath.Dir(control), "init", "-q", "-b", "main", control)
			runGit(t, control, "commit", "-q", "--allow-empty", "-m", "control")
			runGit(t, control, "push", "-q", f.origin, "HEAD:refs/heads/control")
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("control push: %v, want the ambient hook to run for an ordinary push", err)
			}
			runGit(t, f.origin, "update-ref", "-d", "refs/heads/control")
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}

			_, _, err := f.runPush(t, f.pushOptions(bundle), &recordingRunner{inner: execRunner{}})

			requireNoError(t, err)
			if got, want := f.originRefs(t), f.refsAfterPush(head); got != want {
				t.Fatalf("fork refs = %q, want %q", got, want)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("hook marker: %v, want the ambient hook never to have run", err)
			}
		})
	}
}

func TestPushRejectsABundleThatDoesNotFitUpstreamsPin(t *testing.T) {
	f := newFixture(t, cleanSeries)
	_, head := f.rebaseToBundle(t)
	wrongBase := filepath.Join(t.TempDir(), "wrong-prerequisite.bundle")
	// The first cherry-picked commit exists only in the fork, so upstream's history cannot satisfy it.
	runGit(t, f.clone, "bundle", "create", "-q", wrongBase, "refs/heads/"+targetBranch, "^"+head+"~1")
	before := f.originRefs(t)
	temporary := pushTemporaryRoot(t)
	runner := &recordingRunner{inner: execRunner{}}

	stdout, _, err := f.runPush(t, f.pushOptions(wrongBase), runner)

	requireErrorContaining(t, err, "verify bundle", wrongBase)
	if stdout != "" || len(runner.gitCalls("push")) != 0 {
		t.Fatalf("stdout = %q, pushes = %v, want nothing printed or pushed", stdout, runner.gitCalls("push"))
	}
	if after := f.originRefs(t); after != before {
		t.Fatalf("fork refs = %q, want %q", after, before)
	}
	requireEmptyDir(t, temporary)
}

func TestPushRejectsABundleWithoutExactlyTheExpectedHead(t *testing.T) {
	f := newFixture(t, cleanSeries)
	_, head := f.rebaseToBundle(t)
	runGit(t, f.clone, "branch", "wrong_name", head)
	runGit(t, f.clone, "branch", baseBranch, head)
	runGit(t, f.clone, "tag", "rebased", head)
	build := func(refs ...string) string {
		path := filepath.Join(t.TempDir(), "fork.bundle")
		runGit(t, f.clone, append([]string{"bundle", "create", "-q", path}, append(refs, "^refs/tags/"+pin)...)...)
		return path
	}
	tests := map[string]string{
		"another branch name":         build("refs/heads/wrong_name"),
		"two heads":                   build("refs/heads/"+targetBranch, "refs/heads/wrong_name"),
		"the base branch's own name":  build("refs/heads/" + baseBranch),
		"the right commit as a tag":   build("refs/tags/rebased"),
		"the right name and a second": build("refs/heads/"+targetBranch, "refs/tags/rebased"),
	}

	for name, bundle := range tests {
		t.Run(name, func(t *testing.T) {
			before := f.originRefs(t)
			temporary := pushTemporaryRoot(t)
			runner := &recordingRunner{inner: execRunner{}}

			stdout, _, err := f.runPush(t, f.pushOptions(bundle), runner)

			requireErrorContaining(t, err, "must carry exactly refs/heads/"+targetBranch)
			if stdout != "" || len(runner.gitCalls("push")) != 0 {
				t.Fatalf("stdout = %q, pushes = %v, want nothing printed or pushed", stdout, runner.gitCalls("push"))
			}
			if after := f.originRefs(t); after != before {
				t.Fatalf("fork refs = %q, want %q", after, before)
			}
			requireEmptyDir(t, temporary)
		})
	}
}

func TestPushRejectsAHeadThatDoesNotDescendFromTheModuleTag(t *testing.T) {
	f := newFixture(t, cleanSeries)
	f.rebaseToBundle(t)
	// A head on the base release satisfies the bundle's prerequisite yet is not built on the pin.
	runGit(t, f.clone, "update-ref", "refs/heads/"+targetBranch, f.forkHead)
	stale := filepath.Join(t.TempDir(), "stale.bundle")
	runGit(t, f.clone, "bundle", "create", "-q", stale, "refs/heads/"+targetBranch, "^"+f.baseCommit)
	before := f.originRefs(t)
	temporary := pushTemporaryRoot(t)
	runner := &recordingRunner{inner: execRunner{}}

	stdout, _, err := f.runPush(t, f.pushOptions(stale), runner)

	requireErrorContaining(t, err, "head "+f.forkHead, "does not descend from tag "+moduleTag)
	if stdout != "" || len(runner.gitCalls("push")) != 0 {
		t.Fatalf("stdout = %q, pushes = %v, want nothing printed or pushed", stdout, runner.gitCalls("push"))
	}
	if after := f.originRefs(t); after != before {
		t.Fatalf("fork refs = %q, want %q", after, before)
	}
	requireEmptyDir(t, temporary)
}

func TestPushIsAtomicWhenTheForkHoldsADifferentTag(t *testing.T) {
	f := newFixture(t, cleanSeries)
	bundle, _ := f.rebaseToBundle(t)
	runGit(t, f.origin, "tag", pin, f.baseCommit)
	before := f.originRefs(t)
	temporary := pushTemporaryRoot(t)

	_, _, err := f.runPush(t, f.pushOptions(bundle), &recordingRunner{inner: execRunner{}})

	requireErrorContaining(t, err, "push to the fork")
	if after := f.originRefs(t); after != before {
		t.Fatalf("fork refs = %q, want %q (an atomic push leaves the branch out too)", after, before)
	}
	requireEmptyDir(t, temporary)
}

func TestPushWithholdsOutputThatCarriesTheCredential(t *testing.T) {
	cause := errors.New("exit status 128")
	tests := map[string]struct {
		output   string
		withheld bool
	}{
		"the token":             {output: "remote: Invalid username or token " + pushToken + "\n", withheld: true},
		"the encoded header":    {output: "fatal: unable to access: AUTHORIZATION: basic " + pushCredential() + "\n", withheld: true},
		"neither of them":       {output: "remote: Permission to the fork denied\n"},
		"a prefix of the token": {output: "remote: token " + pushToken[:len(pushToken)-1] + " rejected\n"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, cleanSeries)
			bundle, _ := f.rebaseToBundle(t)
			before := f.originRefs(t)
			temporary := pushTemporaryRoot(t)
			runner := &pushFailingRunner{recordingRunner: recordingRunner{inner: execRunner{}}, output: test.output, cause: cause}

			stdout, log, err := f.runPush(t, f.pushOptions(bundle), runner)

			requireErrorContaining(t, err, "push to the fork")
			message := err.Error()
			if test.withheld {
				requireNoCredential(t, "error", message)
				if strings.Contains(message, strings.TrimSpace(test.output)) {
					t.Fatalf("error = %q, want the git output withheld", message)
				}
				requireContains(t, message, "withheld")
				if !errors.Is(err, cause) {
					t.Fatalf("error = %v, want the process failure kept reachable", err)
				}
			} else {
				requireContains(t, message, strings.TrimSpace(test.output))
				if strings.Contains(message, "withheld") {
					t.Fatalf("error = %q, want the ordinary output kept", message)
				}
			}
			if stdout != "" {
				t.Fatalf("stdout = %q, want nothing printed", stdout)
			}
			requireNoCredential(t, "log", log)
			if after := f.originRefs(t); after != before {
				t.Fatalf("fork refs = %q, want %q", after, before)
			}
			requireEmptyDir(t, temporary)
		})
	}
}

func TestPushStopsWhenUpstreamCannotSupplyTheTags(t *testing.T) {
	f := newFixture(t, cleanSeries)
	bundle, _ := f.rebaseToBundle(t)
	temporary := pushTemporaryRoot(t)
	options := f.pushOptions(bundle)
	options.Upstream = filepath.Join(t.TempDir(), "absent")
	runner := &recordingRunner{inner: execRunner{}}

	_, _, err := f.runPush(t, options, runner)

	requireErrorContaining(t, err, "fetch release tags from "+options.Upstream)
	if len(runner.gitCalls("push")) != 0 || len(runner.gitCalls("bundle")) != 0 {
		t.Fatalf("commands = %v, want neither bundle nor push", runner.calls)
	}
	requireEmptyDir(t, temporary)
}

// Reproduces the two-job workflow: the re-base job works in a partial clone and hands over only its bundle.
func TestRebaseInAPartialCloneThenPushFromTheBundleReachesTheFork(t *testing.T) {
	f := newFixture(t, cleanSeries)
	runGit(t, f.origin, "config", "uploadpack.allowFilter", "true")
	runGit(t, f.upstream, "config", "uploadpack.allowFilter", "true")
	partial := filepath.Join(t.TempDir(), "partial")
	runGit(t, filepath.Dir(partial), "clone", "-q", "--filter=blob:none", "file://"+f.origin, partial)
	if filter := runGit(t, partial, "config", "remote.origin.partialclonefilter"); filter != "blob:none" {
		t.Fatalf("partial clone filter = %q, want blob:none", filter)
	}
	bundle := filepath.Join(t.TempDir(), "fork.bundle")
	var rebaseStdout, rebaseLog bytes.Buffer

	requireNoError(t, Rebase(t.Context(), f.options(partial, bundle), &rebaseStdout, &rebaseLog))

	head := runGit(t, partial, "rev-parse", "HEAD")
	f.bundle = bundle
	f.requireBundleAt(t, head)
	if got, want := f.originRefs(t), strings.Join([]string{
		"refs/heads/main " + f.baseCommit,
		"refs/heads/" + baseBranch + " " + f.forkHead,
	}, "\n"); got != want {
		t.Fatalf("fork refs after the re-base job = %q, want %q", got, want)
	}
	// The push job starts from nothing but the manifest and the bundle.
	var pushStdout, pushLog bytes.Buffer

	err := Push(t.Context(), f.pushOptions(bundle), &pushStdout, &pushLog)

	requireNoError(t, err)
	if got, want := f.originRefs(t), f.refsAfterPush(head); got != want {
		t.Fatalf("fork refs = %q, want %q", got, want)
	}
	version := pseudoVersionOf(t, head)
	requireContains(t, pushStdout.String(), "the head resolves as `"+version+"`")
	if want := replacedModule + " => " + replacementTarget + " " + version; replacementLine(t, rebaseStdout.String()) != want {
		t.Fatalf("re-base replacement line = %q, want %q as the push resolves it", replacementLine(t, rebaseStdout.String()), want)
	}
	requireNoCredential(t, "re-base stdout", rebaseStdout.String())
	requireNoCredential(t, "push stdout", pushStdout.String())
	requireNoCredential(t, "push log", pushLog.String())
}
