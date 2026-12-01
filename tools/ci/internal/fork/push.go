package fork

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultFork = "https://github.com/abrosimov/opentelemetry-collector.git"
	TokenEnv    = "EXPORTERHELPER_FORK_TOKEN"

	pushHeaderKey = "http.https://github.com/.extraheader"
	// The push starts from an empty repository, so it fetches upstream's whole history.
	upstreamFetchTimeout = 15 * time.Minute
)

type PushOptions struct {
	ManifestPath string
	BundlePath   string
	Fork         string
	Upstream     string
	Token        string
}

func Push(ctx context.Context, options PushOptions, stdout io.Writer, log io.Writer) error {
	return push(ctx, options, stdout, log, execRunner{})
}

func push(ctx context.Context, options PushOptions, stdout io.Writer, log io.Writer, runner commandRunner) (err error) {
	if options.Fork == "" {
		return errors.New("fork push requires --fork")
	}
	if options.Upstream == "" {
		return errors.New("fork push requires --upstream")
	}
	if options.Token == "" {
		return fmt.Errorf("fork push requires the %s environment variable", TokenEnv)
	}
	manifest, err := readManifest(options.ManifestPath)
	if err != nil {
		return err
	}
	if manifest.ReplacementBasedOnPin() {
		printNothingNeeded(stdout, manifest)
		return nil
	}
	if options.BundlePath == "" {
		return fmt.Errorf("fork push requires --bundle: replacement %s is not based on the upstream pin %s", manifest.Replacement.Version, manifest.UpstreamPin)
	}
	plan, err := planRebase(manifest, options.ManifestPath)
	if err != nil {
		return err
	}
	bundlePath, err := filepath.Abs(options.BundlePath)
	if err != nil {
		return fmt.Errorf("resolve bundle path: %w", err)
	}

	temporaryDir, err := os.MkdirTemp("", "otelbox-fork-push-")
	if err != nil {
		return fmt.Errorf("create push directory: %w", err)
	}
	defer func() {
		if removeErr := os.RemoveAll(temporaryDir); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("remove push directory: %w", removeErr))
		}
	}()
	hooksDir := filepath.Join(temporaryDir, "hooks")
	if err := os.Mkdir(hooksDir, 0o700); err != nil {
		return fmt.Errorf("create empty hooks directory: %w", err)
	}
	repositoryDir := filepath.Join(temporaryDir, "repository")
	repository := gitRepository{dir: temporaryDir, runner: runner, env: isolatedGitEnv(hooksDir)}
	if _, err := repository.git(ctx, localGitTimeout, "init", "--quiet", "--bare", "--template=", repositoryDir); err != nil {
		return fmt.Errorf("create push repository: %w", err)
	}
	repository.dir = repositoryDir

	if err := repository.fetchTags(ctx, upstreamFetchTimeout, options.Upstream, []string{plan.pin, plan.moduleTag}, log); err != nil {
		return err
	}
	head, err := repository.importBundle(ctx, plan, bundlePath)
	if err != nil {
		return err
	}
	if err := repository.requireDescendant(ctx, plan.moduleTag, head); err != nil {
		return err
	}
	version, err := repository.pseudoVersion(ctx, plan.pin, head)
	if err != nil {
		return err
	}
	if err := repository.pushToFork(ctx, plan, head, options.Fork, options.Token, log); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "### exporterhelper fork push\n\nPushed `%s` at `%s` and the tags `%s` and `%s` to %s; the head resolves as `%s`.\n",
		plan.branch, head, plan.pin, plan.moduleTag, options.Fork, version)
	return nil
}

// Neither the runner's git configuration nor any hook takes part in a command that may carry the credential.
func isolatedGitEnv(hooksDir string) []string {
	return []string{
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.hooksPath",
		"GIT_CONFIG_VALUE_0=" + hooksDir,
	}
}

func (repository gitRepository) importBundle(ctx context.Context, plan rebasePlan, bundlePath string) (string, error) {
	if _, err := repository.git(ctx, localGitTimeout, "bundle", "verify", bundlePath); err != nil {
		return "", fmt.Errorf("verify bundle %s against upstream's %s: %w", bundlePath, plan.pin, err)
	}
	heads, err := repository.git(ctx, localGitTimeout, "bundle", "list-heads", bundlePath)
	if err != nil {
		return "", fmt.Errorf("list the heads of bundle %s: %w", bundlePath, err)
	}
	ref := "refs/heads/" + plan.branch
	fields := strings.Fields(heads)
	if len(fields) != 2 || fields[1] != ref {
		return "", fmt.Errorf("bundle %s must carry exactly %s, got %q", bundlePath, ref, heads)
	}
	if _, err := repository.git(ctx, localGitTimeout, "fetch", "--no-tags", bundlePath, ref+":"+ref); err != nil {
		return "", fmt.Errorf("fetch %s from bundle %s: %w", ref, bundlePath, err)
	}
	head, err := repository.git(ctx, localGitTimeout, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", ref, err)
	}
	if head != fields[0] {
		return "", fmt.Errorf("bundle %s lists %s at %s, but it resolved to %s", bundlePath, ref, fields[0], head)
	}
	return head, nil
}

// The token travels in this command's environment alone, never in its arguments.
func (repository gitRepository) pushToFork(ctx context.Context, plan rebasePlan, head string, fork string, token string, log io.Writer) error {
	refs := []string{head + ":refs/heads/" + plan.branch, "refs/tags/" + plan.pin, "refs/tags/" + plan.moduleTag}
	credential := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	env := []string{
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_1=" + pushHeaderKey,
		"GIT_CONFIG_VALUE_1=AUTHORIZATION: basic " + credential,
	}
	fmt.Fprintf(log, "pushing %s to %s\n", strings.Join(refs, " "), fork)
	_, err := repository.gitWithEnv(ctx, remoteGitTimeout, env, append([]string{"push", "--atomic", fork}, refs...)...)
	if err == nil {
		return nil
	}
	if message := err.Error(); strings.Contains(message, token) || strings.Contains(message, credential) {
		cause := errors.New("command failed")
		var failed *commandError
		if errors.As(err, &failed) {
			cause = failed.cause
		}
		return fmt.Errorf("push to the fork failed; its output contained the credential and is withheld: %w", cause)
	}
	return fmt.Errorf("push to the fork: %w", err)
}
