package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/abrosimov/otelcol-otelbox/tools/ci/internal/contract"
	"github.com/abrosimov/otelcol-otelbox/tools/ci/internal/fork"
	"github.com/abrosimov/otelcol-otelbox/tools/ci/internal/imagecheck"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "otelbox-ci: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: otelbox-ci shared check | binary check | image smoke | manifest resolve | redaction check | fork rebase | fork push [options]")
	}

	switch args[0] + " " + args[1] {
	case "shared check":
		return runSharedCheck(args[2:], stdout)
	case "binary check":
		return runBinaryCheck(args[2:], stdout)
	case "image smoke":
		return runImageSmoke(args[2:], stdout)
	case "manifest resolve":
		return runManifestResolve(args[2:], stdout)
	case "redaction check":
		return runRedactionCheck(args[2:], stdout)
	case "fork rebase":
		return runForkRebase(args[2:], stdout)
	case "fork push":
		return runForkPush(args[2:], stdout)
	default:
		return fmt.Errorf("unknown command %q", args[0]+" "+args[1])
	}
}

func runImageSmoke(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("image smoke", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	image := flags.String("image", "", "container image reference")
	config := flags.String("config", "", "image smoke configuration")
	probeImage := flags.String("probe-image", imagecheck.DefaultProbeImage, "readiness probe image")
	timeout := flags.Duration("timeout", 30*time.Second, "readiness timeout")
	pull := flags.Bool("pull", false, "pull the image reference before checking it")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("image smoke does not accept positional arguments")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return imagecheck.Smoke(ctx, imagecheck.Options{
		Image:      *image,
		ConfigPath: *config,
		ProbeImage: *probeImage,
		Timeout:    *timeout,
		Pull:       *pull,
	}, stdout)
}

func runForkRebase(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("fork rebase", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	manifest := flags.String("manifest", "builder.yaml", "OCB manifest")
	forkDir := flags.String("fork-dir", "", "clone of the exporterhelper fork, whose origin is the fork")
	upstream := flags.String("upstream", fork.DefaultUpstream, "upstream Collector repository")
	bundle := flags.String("bundle", "", "write the re-based branch to this git bundle for fork push")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("fork rebase does not accept positional arguments")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Standard output is the step summary, so git and test progress go to standard error.
	return fork.Rebase(ctx, fork.Options{
		ManifestPath: *manifest,
		ForkDir:      *forkDir,
		Upstream:     *upstream,
		BundlePath:   *bundle,
	}, stdout, os.Stderr)
}

func runForkPush(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("fork push", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	manifest := flags.String("manifest", "builder.yaml", "OCB manifest")
	bundle := flags.String("bundle", "", "git bundle written by fork rebase")
	forkURL := flags.String("fork", fork.DefaultFork, "fork repository to push to")
	upstream := flags.String("upstream", fork.DefaultUpstream, "upstream Collector repository")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("fork push does not accept positional arguments")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return fork.Push(ctx, fork.PushOptions{
		ManifestPath: *manifest,
		BundlePath:   *bundle,
		Fork:         *forkURL,
		Upstream:     *upstream,
		Token:        os.Getenv(fork.TokenEnv),
	}, stdout, os.Stderr)
}

type stringList []string

func (values *stringList) String() string {
	return fmt.Sprint([]string(*values))
}

func (values *stringList) Set(value string) error {
	*values = append(*values, value)
	return nil
}

func runManifestResolve(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("manifest resolve", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	manifest := flags.String("manifest", "builder.yaml", "OCB manifest")
	var adaptations stringList
	var adaptationModules stringList
	flags.Var(&adaptations, "adaptation-version", "path to an adaptation UPSTREAM_VERSION file")
	flags.Var(&adaptationModules, "adaptation-module", "path to an adaptation go.mod file")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("manifest resolve does not accept positional arguments")
	}

	manifestFile, err := os.Open(*manifest)
	if err != nil {
		return fmt.Errorf("open manifest: %w", err)
	}
	resolution, resolveErr := contract.ResolveManifest(manifestFile)
	closeErr := manifestFile.Close()
	if resolveErr != nil {
		return resolveErr
	}
	if closeErr != nil {
		return fmt.Errorf("close manifest: %w", closeErr)
	}
	if err := contract.CheckAdaptationVersions(resolution.UpstreamPin, adaptations); err != nil {
		return err
	}
	adaptationStablePin, err := contract.CheckAdaptationModules(resolution.UpstreamPin, adaptationModules)
	if err != nil {
		return err
	}
	if resolution.StablePin != "" && adaptationStablePin != "" && resolution.StablePin != adaptationStablePin {
		return fmt.Errorf("builder.yaml pins the stable Collector release %s, but the adaptation modules require %s", resolution.StablePin, adaptationStablePin)
	}
	if err := contract.CheckAdaptationReplacements(resolution.Replacements, adaptationModules); err != nil {
		return err
	}

	fmt.Fprintf(stdout, "version=%s\n", resolution.Version)
	fmt.Fprintf(stdout, "upstream_pin=%s\n", resolution.UpstreamPin)
	fmt.Fprintf(stdout, "upstream_version=%s\n", resolution.UpstreamVersion)
	if stablePin := cmp.Or(adaptationStablePin, resolution.StablePin); stablePin != "" {
		fmt.Fprintf(stdout, "stable_pin=%s\n", stablePin)
	}
	return nil
}

func runSharedCheck(args []string, stdout io.Writer) error {
	profiles := args
	if len(profiles) == 0 {
		profiles = []string{"config/edge.yaml", "config/gateway.yaml", "config/host-agent.yaml"}
	}

	return contract.CheckSharedFiles(profiles, stdout)
}

func runBinaryCheck(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("binary check", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	binary := flags.String("binary", "", "collector binary")
	manifest := flags.String("manifest", "builder.yaml", "OCB manifest")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("binary check does not accept positional arguments")
	}
	if *binary == "" {
		return fmt.Errorf("binary check requires --binary")
	}

	manifestFile, err := os.Open(*manifest)
	if err != nil {
		return fmt.Errorf("open manifest: %w", err)
	}
	defer manifestFile.Close()

	command := exec.Command(*binary, "components")
	components, err := command.Output()
	if err != nil {
		return fmt.Errorf("run %s components: %w", *binary, err)
	}

	return contract.CheckBinary(manifestFile, components, stdout)
}

func runRedactionCheck(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("redaction check", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	profile := flags.String("profile", "config/edge.yaml", "role profile carrying the shared redaction/secrets block")
	exceptionsPath := flags.String("exceptions", "tools/ci/redaction-exceptions.tsv", "convention keys deliberately left masked")
	var openInference stringList
	var semconv stringList
	flags.Var(&openInference, "openinference", "OpenInference Python semantic-conventions module")
	flags.Var(&semconv, "semconv", "semantic-conventions registry YAML")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("redaction check does not accept positional arguments")
	}
	if len(openInference)+len(semconv) == 0 {
		return fmt.Errorf("redaction check needs at least one --openinference or --semconv source")
	}

	keys, err := contract.ReadRedactionKeys(*profile)
	if err != nil {
		return err
	}
	exceptions, err := contract.ReadRedactionExceptions(*exceptionsPath)
	if err != nil {
		return err
	}
	var conventions []string
	for _, source := range []struct {
		paths   []string
		extract func(io.Reader) ([]string, error)
	}{
		{openInference, contract.ExtractOpenInferenceKeys},
		{semconv, contract.ExtractSemconvKeys},
	} {
		for _, path := range source.paths {
			file, err := os.Open(path)
			if err != nil {
				return fmt.Errorf("open convention source: %w", err)
			}
			extracted, extractErr := source.extract(file)
			closeErr := file.Close()
			if extractErr != nil {
				return fmt.Errorf("read convention source %s: %w", path, extractErr)
			}
			if closeErr != nil {
				return fmt.Errorf("close convention source %s: %w", path, closeErr)
			}
			if len(extracted) == 0 {
				return fmt.Errorf("convention source %s yielded no attribute keys; its format may have changed", path)
			}
			conventions = append(conventions, extracted...)
		}
	}
	return contract.CheckRedactionConventions(keys, conventions, exceptions, stdout)
}
