package fork

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/abrosimov/otelcol-otelbox/tools/ci/internal/contract"
)

const (
	DefaultUpstream = "https://github.com/open-telemetry/opentelemetry-collector.git"

	branchPrefix          = "persistent_queue_dispatch_durability_"
	collectorModulePrefix = "go.opentelemetry.io/collector/"

	localGitTimeout = 30 * time.Second
	// Covers fetches and pushes, and checkouts and cherry-picks in a partial
	// clone, which download the blobs they need from the fork.
	remoteGitTimeout = 5 * time.Minute
	testTimeout      = 20 * time.Minute
	// Children such as git-remote-https and test binaries inherit the pipes and
	// would otherwise keep Wait blocked after the context kills the parent.
	waitDelay = 5 * time.Second
)

type Options struct {
	ManifestPath string
	ForkDir      string
	Upstream     string
	BundlePath   string
}

type commandRunner interface {
	Output(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error)
	Stream(ctx context.Context, dir string, output io.Writer, name string, args ...string) error
}

type execRunner struct{}

func (execRunner) Output(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, name, args...)
	command.Dir = dir
	command.WaitDelay = waitDelay
	if len(env) != 0 {
		command.Env = append(os.Environ(), env...)
	}
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		return output, &commandError{command: append([]string{name}, args...), output: stderr.Bytes(), cause: err}
	}
	return output, nil
}

func (execRunner) Stream(ctx context.Context, dir string, output io.Writer, name string, args ...string) error {
	command := exec.CommandContext(ctx, name, args...)
	command.Dir = dir
	command.WaitDelay = waitDelay
	command.Stdout = output
	command.Stderr = output
	if err := command.Run(); err != nil {
		return &commandError{command: append([]string{name}, args...), cause: err}
	}
	return nil
}

type commandError struct {
	command []string
	output  []byte
	cause   error
}

func (err *commandError) Error() string {
	message := fmt.Sprintf("%s: %v", strings.Join(err.command, " "), err.cause)
	if output := bytes.TrimSpace(err.output); len(output) != 0 {
		message += ": " + string(output)
	}
	return message
}

func (err *commandError) Unwrap() error {
	return err.cause
}

type rebasePlan struct {
	pin          string
	base         string
	moduleDir    string
	moduleTag    string
	branch       string
	baseBranch   string
	revision     string
	replacement  contract.Replacement
	manifestPath string
}

type outcome struct {
	head    string
	existed bool
	picked  int
	// Commits on the base branch after the pinned revision, which the re-base leaves out.
	beyondPin int
}

func Rebase(ctx context.Context, options Options, stdout io.Writer, log io.Writer) error {
	return rebase(ctx, options, stdout, log, execRunner{})
}

func rebase(ctx context.Context, options Options, stdout io.Writer, log io.Writer, runner commandRunner) error {
	if options.ForkDir == "" {
		return errors.New("fork rebase requires --fork-dir")
	}
	if options.Upstream == "" {
		return errors.New("fork rebase requires --upstream")
	}
	manifest, err := readManifest(options.ManifestPath)
	if err != nil {
		return err
	}
	if manifest.ReplacementBasedOnPin() {
		printNothingNeeded(stdout, manifest)
		return nil
	}
	plan, err := planRebase(manifest, options.ManifestPath)
	if err != nil {
		return err
	}
	repository := gitRepository{dir: options.ForkDir, runner: runner}

	result, err := repository.rebaseOrReuse(ctx, plan, options.Upstream, log)
	if err != nil {
		return err
	}
	if options.BundlePath != "" {
		if err := repository.writeBundle(ctx, plan, result.head, options.BundlePath, log); err != nil {
			return err
		}
	}
	version, err := repository.pseudoVersion(ctx, plan.pin, result.head)
	if err != nil {
		return err
	}
	return report(stdout, plan, result, options.BundlePath != "", version)
}

func printNothingNeeded(stdout io.Writer, manifest contract.ForkManifest) {
	fmt.Fprintf(stdout, "### exporterhelper fork\n\nThe replacement `%s` is already based on the upstream pin `%s`; no re-base is needed.\n",
		manifest.Replacement.Version, manifest.UpstreamPin)
}

func readManifest(path string) (contract.ForkManifest, error) {
	file, err := os.Open(path)
	if err != nil {
		return contract.ForkManifest{}, fmt.Errorf("open manifest: %w", err)
	}
	manifest, readErr := contract.ReadForkManifest(file)
	closeErr := file.Close()
	if readErr != nil {
		return contract.ForkManifest{}, readErr
	}
	if closeErr != nil {
		return contract.ForkManifest{}, fmt.Errorf("close manifest: %w", closeErr)
	}
	return manifest, nil
}

func planRebase(manifest contract.ForkManifest, manifestPath string) (rebasePlan, error) {
	base, err := contract.PseudoVersionBase(manifest.Replacement.Version)
	if err != nil {
		return rebasePlan{}, fmt.Errorf("derive the fork's base release: %w", err)
	}
	revision, err := contract.PseudoVersionRevision(manifest.Replacement.Version)
	if err != nil {
		return rebasePlan{}, fmt.Errorf("derive the fork's pinned revision: %w", err)
	}
	moduleDir := strings.TrimPrefix(manifest.Replacement.Module, collectorModulePrefix)
	// Tags and the test directory are derived from upstream's layout, which the fork must keep.
	if moduleDir == "" || !strings.HasSuffix(manifest.Replacement.Target, "/"+moduleDir) {
		return rebasePlan{}, fmt.Errorf("replacement target %s does not keep the directory of %s", manifest.Replacement.Target, manifest.Replacement.Module)
	}
	return rebasePlan{
		pin:          manifest.UpstreamPin,
		base:         base,
		moduleDir:    moduleDir,
		moduleTag:    moduleDir + "/" + manifest.UpstreamPin,
		branch:       branchPrefix + manifest.UpstreamPin,
		baseBranch:   branchPrefix + base,
		revision:     revision,
		replacement:  manifest.Replacement,
		manifestPath: manifestPath,
	}, nil
}

type gitRepository struct {
	dir    string
	runner commandRunner
	env    []string
}

func (repository gitRepository) git(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	return repository.gitWithEnv(ctx, timeout, nil, args...)
}

func (repository gitRepository) gitWithEnv(ctx context.Context, timeout time.Duration, env []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	output, err := repository.runner.Output(ctx, repository.dir, append(slices.Clone(repository.env), env...), "git", args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

func (repository gitRepository) rebaseOrReuse(ctx context.Context, plan rebasePlan, upstream string, log io.Writer) (outcome, error) {
	remote, err := repository.git(ctx, remoteGitTimeout, "ls-remote", "--heads", "origin", "refs/heads/"+plan.branch)
	if err != nil {
		return outcome{}, fmt.Errorf("look up branch %s on the fork: %w", plan.branch, err)
	}
	tags := []string{plan.pin, plan.moduleTag}
	if remote == "" {
		haveBase, err := repository.git(ctx, localGitTimeout, "tag", "--list", plan.base)
		if err != nil {
			return outcome{}, fmt.Errorf("look up tag %s: %w", plan.base, err)
		}
		if haveBase == "" {
			tags = append(tags, plan.base)
		}
	}
	if err := repository.fetchTags(ctx, remoteGitTimeout, upstream, tags, log); err != nil {
		return outcome{}, err
	}

	if remote != "" {
		fmt.Fprintf(log, "branch %s already exists on the fork; using its head\n", plan.branch)
		head, err := repository.fetchBranch(ctx, plan.branch)
		if err != nil {
			return outcome{}, err
		}
		if err := repository.requireDescendant(ctx, plan.moduleTag, head); err != nil {
			return outcome{}, err
		}
		return outcome{head: head, existed: true}, nil
	}

	result, err := repository.cherryPick(ctx, plan, log)
	if err != nil {
		return outcome{}, err
	}
	if err := repository.requireDescendant(ctx, plan.moduleTag, result.head); err != nil {
		return outcome{}, err
	}
	fmt.Fprintf(log, "running exporterhelper tests on %s\n", result.head)
	testCtx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	if err := repository.runner.Stream(testCtx, filepath.Join(repository.dir, plan.moduleDir), log, "go", "test", "./..."); err != nil {
		return outcome{}, fmt.Errorf("%s tests failed on the re-based head %s: %w", plan.moduleDir, result.head, err)
	}
	return result, nil
}

func (repository gitRepository) fetchTags(ctx context.Context, timeout time.Duration, upstream string, tags []string, log io.Writer) error {
	fmt.Fprintf(log, "fetching tags %s from %s\n", strings.Join(tags, ", "), upstream)
	fetch := []string{"fetch", "--no-tags", upstream}
	for _, tag := range tags {
		fetch = append(fetch, "refs/tags/"+tag+":refs/tags/"+tag)
	}
	if _, err := repository.git(ctx, timeout, fetch...); err != nil {
		return fmt.Errorf("fetch release tags from %s: %w", upstream, err)
	}
	return nil
}

func (repository gitRepository) fetchBranch(ctx context.Context, branch string) (string, error) {
	remoteRef := "refs/remotes/origin/" + branch
	if _, err := repository.git(ctx, remoteGitTimeout, "fetch", "--no-tags", "origin", "+refs/heads/"+branch+":"+remoteRef); err != nil {
		return "", fmt.Errorf("fetch branch %s from the fork: %w", branch, err)
	}
	head, err := repository.git(ctx, localGitTimeout, "rev-parse", "--verify", remoteRef+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve branch %s: %w", branch, err)
	}
	return head, nil
}

func (repository gitRepository) cherryPick(ctx context.Context, plan rebasePlan, log io.Writer) (outcome, error) {
	status, err := repository.git(ctx, localGitTimeout, "status", "--porcelain")
	if err != nil {
		return outcome{}, fmt.Errorf("read the fork clone's status: %w", err)
	}
	if status != "" {
		return outcome{}, fmt.Errorf("fork clone %s has uncommitted changes, which the tests would run against:\n%s", repository.dir, status)
	}
	baseHead, err := repository.fetchBranch(ctx, plan.baseBranch)
	if err != nil {
		return outcome{}, err
	}
	pinned, beyondPin, err := repository.resolvePinned(ctx, plan, baseHead)
	if err != nil {
		return outcome{}, err
	}
	commitRange := "refs/tags/" + plan.base + ".." + pinned
	merges, err := repository.git(ctx, localGitTimeout, "rev-list", "--merges", commitRange)
	if err != nil {
		return outcome{}, fmt.Errorf("list merge commits between %s and %s: %w", plan.base, plan.revision, err)
	}
	if merges != "" {
		return outcome{}, fmt.Errorf("commits between %s and %s include merge commits %s; the fork's branches are linear, so re-base %s by hand",
			plan.base, plan.revision, strings.Join(strings.Fields(merges), ", "), plan.branch)
	}
	commitList, err := repository.git(ctx, localGitTimeout, "rev-list", "--reverse", commitRange)
	if err != nil {
		return outcome{}, fmt.Errorf("list the commits between %s and %s: %w", plan.base, plan.revision, err)
	}
	commits := strings.Fields(commitList)
	if len(commits) == 0 {
		return outcome{}, fmt.Errorf("pinned revision %s carries no commits on top of %s", plan.revision, plan.base)
	}

	if _, err := repository.git(ctx, remoteGitTimeout, "switch", "--detach", "refs/tags/"+plan.pin); err != nil {
		return outcome{}, fmt.Errorf("check out %s: %w", plan.pin, err)
	}
	for _, commit := range commits {
		fmt.Fprintf(log, "cherry-picking %s onto %s\n", commit, plan.pin)
		if _, pickErr := repository.git(ctx, remoteGitTimeout, "cherry-pick", commit); pickErr != nil {
			return outcome{}, repository.abortCherryPick(ctx, plan, commit, pickErr)
		}
	}
	head, err := repository.git(ctx, localGitTimeout, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return outcome{}, fmt.Errorf("resolve the re-based head: %w", err)
	}
	return outcome{head: head, picked: len(commits), beyondPin: beyondPin}, nil
}

// A commit pushed to the base branch after the replacement was pinned must not ship unreviewed.
func (repository gitRepository) resolvePinned(ctx context.Context, plan rebasePlan, baseHead string) (string, int, error) {
	pinned, err := repository.git(ctx, localGitTimeout, "rev-parse", "--verify", plan.revision+"^{commit}")
	if err != nil {
		return "", 0, fmt.Errorf("resolve the pinned revision %s: %w", plan.revision, err)
	}
	onBranch, err := repository.isAncestor(ctx, pinned, baseHead)
	if err != nil {
		return "", 0, err
	}
	if !onBranch {
		return "", 0, fmt.Errorf("pinned revision %s is not on branch %s", plan.revision, plan.baseBranch)
	}
	baseTag, err := repository.git(ctx, localGitTimeout, "rev-parse", "--verify", "refs/tags/"+plan.base+"^{commit}")
	if err != nil {
		return "", 0, fmt.Errorf("resolve tag %s: %w", plan.base, err)
	}
	onBase, err := repository.isAncestor(ctx, baseTag, pinned)
	if err != nil {
		return "", 0, err
	}
	if !onBase {
		return "", 0, fmt.Errorf("pinned revision %s does not descend from %s", plan.revision, plan.base)
	}
	beyond, err := repository.git(ctx, localGitTimeout, "rev-list", "--count", pinned+".."+baseHead)
	if err != nil {
		return "", 0, fmt.Errorf("count the commits of %s after %s: %w", plan.baseBranch, plan.revision, err)
	}
	beyondPin, err := strconv.Atoi(beyond)
	if err != nil {
		return "", 0, fmt.Errorf("count the commits of %s after %s: %w", plan.baseBranch, plan.revision, err)
	}
	return pinned, beyondPin, nil
}

func (repository gitRepository) abortCherryPick(ctx context.Context, plan rebasePlan, commit string, pickErr error) error {
	subject, err := repository.git(ctx, localGitTimeout, "show", "--no-patch", "--format=%h %s", commit)
	if err != nil {
		subject = commit
	}
	conflicts, conflictsErr := repository.git(ctx, localGitTimeout, "diff", "--name-only", "--diff-filter=U")
	inProgress, progressErr := repository.cherryPickInProgress(ctx)
	failure := fmt.Errorf("cherry-pick of %s onto %s failed: %w", subject, plan.pin, pickErr)
	if conflictsErr == nil && conflicts != "" {
		failure = fmt.Errorf("cherry-pick of %s onto %s conflicts in %s; re-base %s by hand: %w",
			subject, plan.pin, strings.Join(strings.Fields(conflicts), ", "), plan.branch, pickErr)
	}
	errs := []error{failure}
	if conflictsErr != nil {
		errs = append(errs, fmt.Errorf("list conflicting files: %w", conflictsErr))
	}
	if progressErr != nil {
		errs = append(errs, progressErr)
	}
	if inProgress {
		if _, abortErr := repository.git(ctx, localGitTimeout, "cherry-pick", "--abort"); abortErr != nil {
			errs = append(errs, fmt.Errorf("abort cherry-pick: %w", abortErr))
		}
	}
	return errors.Join(errs...)
}

func (repository gitRepository) cherryPickInProgress(ctx context.Context) (bool, error) {
	path, err := repository.git(ctx, localGitTimeout, "rev-parse", "--git-path", "CHERRY_PICK_HEAD")
	if err != nil {
		return false, fmt.Errorf("locate CHERRY_PICK_HEAD: %w", err)
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(repository.dir, path)
	}
	_, err = os.Stat(path)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("stat CHERRY_PICK_HEAD: %w", err)
	}
}

// Go bases the pseudo-version on the module's own tag only when the commit descends from it.
func (repository gitRepository) requireDescendant(ctx context.Context, tag string, head string) error {
	tagCommit, err := repository.git(ctx, localGitTimeout, "rev-parse", "--verify", "refs/tags/"+tag+"^{commit}")
	if err != nil {
		return fmt.Errorf("resolve tag %s: %w", tag, err)
	}
	descends, err := repository.isAncestor(ctx, tagCommit, head)
	if err != nil {
		return err
	}
	if !descends {
		return fmt.Errorf("head %s does not descend from tag %s, so Go would not base its pseudo-version on that release", head, tag)
	}
	return nil
}

func (repository gitRepository) isAncestor(ctx context.Context, ancestor string, descendant string) (bool, error) {
	mergeBase, err := repository.git(ctx, localGitTimeout, "merge-base", ancestor, descendant)
	if err != nil {
		return false, fmt.Errorf("find the merge base of %s and %s: %w", ancestor, descendant, err)
	}
	return mergeBase == ancestor, nil
}

// The ref is set from the recorded head, so nothing run since the checks
// (the fork's tests included) can change what is bundled.
func (repository gitRepository) writeBundle(ctx context.Context, plan rebasePlan, head string, path string, log io.Writer) error {
	bundlePath, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve bundle path: %w", err)
	}
	ref := "refs/heads/" + plan.branch
	if _, err := repository.git(ctx, localGitTimeout, "update-ref", ref, head); err != nil {
		return fmt.Errorf("point %s at %s: %w", ref, head, err)
	}
	fmt.Fprintf(log, "bundling %s at %s into %s\n", ref, head, bundlePath)
	if _, err := repository.git(ctx, remoteGitTimeout, "bundle", "create", bundlePath, ref, "^refs/tags/"+plan.pin); err != nil {
		return fmt.Errorf("create bundle %s: %w", bundlePath, err)
	}
	return nil
}

func (repository gitRepository) pseudoVersion(ctx context.Context, release string, head string) (string, error) {
	output, err := repository.git(ctx, localGitTimeout, "show", "--no-patch", "--format=%H %ct", head)
	if err != nil {
		return "", fmt.Errorf("read commit %s: %w", head, err)
	}
	fields := strings.Fields(output)
	if len(fields) != 2 {
		return "", fmt.Errorf("commit %s: unexpected hash and committer time %q", head, output)
	}
	seconds, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return "", fmt.Errorf("commit %s: parse committer time: %w", head, err)
	}
	return contract.PseudoVersion(release, time.Unix(seconds, 0), fields[0])
}

func report(stdout io.Writer, plan rebasePlan, result outcome, bundled bool, version string) error {
	var text strings.Builder
	text.WriteString("### exporterhelper fork\n\n")
	if result.existed {
		fmt.Fprintf(&text, "Branch `%s` already exists on the fork; its head `%s` was used without re-basing again.\n", plan.branch, result.head)
	} else {
		fmt.Fprintf(&text, "Cherry-picked the commits of `%s` up to the pinned `%s` (%d) onto `%s` as `%s`; the %s tests passed.\n",
			plan.baseBranch, plan.revision, result.picked, plan.pin, plan.branch, plan.moduleDir)
	}
	if result.beyondPin > 0 {
		fmt.Fprintf(&text, "`%s` carries %d commits after the pinned `%s`; they are not included.\n",
			plan.baseBranch, result.beyondPin, plan.revision)
	}
	switch {
	case bundled:
		fmt.Fprintf(&text, "Bundled `%s` for `fork push`, which pushes it with the tags `%s` and `%s`.\n", plan.branch, plan.pin, plan.moduleTag)
	case result.existed:
		text.WriteString("Dry run: no bundle was written.\n")
	default:
		text.WriteString("Dry run: no bundle was written, so the line below resolves only once a bundled run is pushed.\n")
	}

	files, err := replacementFiles(plan.manifestPath)
	if err != nil {
		return err
	}
	text.WriteString("\nReplace the exporterhelper line in each of:\n\n")
	for _, file := range files {
		fmt.Fprintf(&text, "- `%s`\n", file)
	}
	next := plan.replacement
	next.Version = version
	fmt.Fprintf(&text, "\nwith:\n\n```text\n%s\n```\n", next)
	if modules := files[1:]; len(modules) != 0 {
		// CI builds in readonly module mode, so a go.sum without the new version fails the pull request.
		text.WriteString("\nThen refresh each adaptation module's `go.sum`:\n\n```console\n")
		for _, module := range modules {
			fmt.Fprintf(&text, "go -C %s mod tidy\n", path.Dir(module))
		}
		text.WriteString("```\n\nCommit `builder.yaml` together with each module's `go.mod` and `go.sum`.\n")
	}
	_, err = io.WriteString(stdout, text.String())
	return err
}

func replacementFiles(manifestPath string) ([]string, error) {
	root := filepath.Dir(manifestPath)
	modules, err := filepath.Glob(filepath.Join(root, "internal", "exporters", "*", "go.mod"))
	if err != nil {
		return nil, fmt.Errorf("list adaptation modules: %w", err)
	}
	files := make([]string, 0, len(modules)+1)
	for _, path := range append([]string{manifestPath}, modules...) {
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return nil, fmt.Errorf("locate %s relative to the manifest: %w", path, err)
		}
		files = append(files, filepath.ToSlash(relative))
	}
	return files, nil
}
