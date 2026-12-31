package contract

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	semanticVersion  = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	pseudoVersionTag = regexp.MustCompile(`^-0\.[0-9]{14}-[0-9a-f]{12}$`)
)

const contribModulePrefix = "github.com/open-telemetry/opentelemetry-collector-contrib/"

type componentPin struct {
	module  string
	version string
}

func (pin componentPin) contrib() bool {
	return strings.HasPrefix(pin.module, contribModulePrefix)
}

func (pin componentPin) major() (string, error) {
	parts := semanticVersion.FindStringSubmatch(strings.TrimPrefix(pin.version, "v"))
	if !strings.HasPrefix(pin.version, "v") || parts == nil || (parts[1] != "0" && parts[1] != "1") {
		return "", fmt.Errorf("component pin %s %s must be a v0 or v1 semantic version prefixed with v", pin.module, pin.version)
	}
	return parts[1], nil
}

// UpstreamPin is the Collector release; StablePin is the core release of the
// modules the Collector has declared stable, empty when the manifest pins none.
type ManifestResolution struct {
	Version         string
	UpstreamPin     string
	UpstreamVersion string
	StablePin       string
	Replacements    []string
}

type scannedManifest struct {
	versions      []string
	componentPins []componentPin
	replacements  [][]string
}

func scanManifest(input io.Reader) (scannedManifest, error) {
	scanner := bufio.NewScanner(input)
	var manifest scannedManifest

	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "  version:") {
			fields := strings.Fields(line)
			if len(fields) != 2 || fields[0] != "version:" {
				return scannedManifest{}, fmt.Errorf("dist.version must be one unquoted scalar")
			}
			manifest.versions = append(manifest.versions, fields[1])
		}

		fields := strings.Fields(line)
		if len(fields) > 1 && fields[0] == "-" && slices.Contains(fields, "=>") {
			manifest.replacements = append(manifest.replacements, fields[1:])
			continue
		}
		if len(fields) < 2 || fields[0] != "-" || fields[1] != "gomod:" {
			continue
		}
		if len(fields) != 4 {
			return scannedManifest{}, fmt.Errorf("gomod entry %q must be \"- gomod: <module> <version>\" with no trailing text", strings.TrimSpace(line))
		}
		manifest.componentPins = append(manifest.componentPins, componentPin{module: fields[2], version: fields[3]})
	}
	if err := scanner.Err(); err != nil {
		return scannedManifest{}, fmt.Errorf("read manifest: %w", err)
	}
	return manifest, nil
}

// A module the Collector declares stable leaves the release's v0 line for its
// own v1 line, so the release is the version the v0 core and local pins share.
func (manifest scannedManifest) upstreamPin() (string, error) {
	upstreamPin := ""
	for _, pin := range manifest.componentPins {
		if pin.contrib() {
			continue
		}
		major, err := pin.major()
		if err != nil {
			return "", err
		}
		if major != "0" {
			continue
		}
		if upstreamPin, err = sameRelease("component", upstreamPin, pin.version); err != nil {
			return "", err
		}
	}
	if upstreamPin == "" {
		return "", fmt.Errorf("manifest must pin at least one v0 Collector core or local component, whose version names the Collector release")
	}
	return upstreamPin, nil
}

func sameRelease(kind, release, version string) (string, error) {
	if release != "" && version != release {
		return "", fmt.Errorf("manifest mixes %s pins %s and %s", kind, release, version)
	}
	return version, nil
}

func ResolveManifest(input io.Reader) (ManifestResolution, error) {
	manifest, err := scanManifest(input)
	if err != nil {
		return ManifestResolution{}, err
	}
	versions := manifest.versions
	if len(versions) != 1 {
		return ManifestResolution{}, fmt.Errorf("manifest must contain exactly one dist.version, got %d", len(versions))
	}
	if !semanticVersion.MatchString(versions[0]) {
		return ManifestResolution{}, fmt.Errorf("dist.version must be an unquoted stable semantic version, got %q", versions[0])
	}
	upstreamPin, err := manifest.upstreamPin()
	if err != nil {
		return ManifestResolution{}, err
	}
	stablePin, err := checkComponentPins(manifest.componentPins, upstreamPin)
	if err != nil {
		return ManifestResolution{}, err
	}
	normalised := make([]string, 0, len(manifest.replacements))
	for _, replacement := range manifest.replacements {
		if err := checkReplacement(replacement, upstreamPin); err != nil {
			return ManifestResolution{}, err
		}
		normalised = append(normalised, strings.Join(replacement, " "))
	}

	return ManifestResolution{
		Version:         versions[0],
		UpstreamPin:     upstreamPin,
		UpstreamVersion: strings.TrimPrefix(upstreamPin, "v"),
		StablePin:       stablePin,
		Replacements:    normalised,
	}, nil
}

// Contrib cuts patch releases, such as v0.164.1, on top of an unchanged core
// release. Stable v1 lines are numbered independently, so a stable contrib
// release can be held only to itself, not to the core release.
func checkComponentPins(pins []componentPin, upstreamPin string) (string, error) {
	stablePin, contribPin, contribStablePin := "", "", ""
	for _, pin := range pins {
		major, err := pin.major()
		if err != nil {
			return "", err
		}
		switch {
		case !pin.contrib() && major == "0":
			_, err = sameRelease("component", upstreamPin, pin.version)
		case !pin.contrib():
			stablePin, err = sameRelease("stable component", stablePin, pin.version)
		case major == "0":
			contribPin, err = sameRelease("contrib", contribPin, pin.version)
		default:
			contribStablePin, err = sameRelease("stable contrib", contribStablePin, pin.version)
		}
		if err != nil {
			return "", err
		}
	}
	if contribPin != "" && !onPatchLine(contribPin, upstreamPin) {
		return "", fmt.Errorf("contrib pin %s is not a contrib release on the core line of %s", contribPin, upstreamPin)
	}
	return stablePin, nil
}

func onPatchLine(version, release string) bool {
	versionParts := semanticVersion.FindStringSubmatch(strings.TrimPrefix(version, "v"))
	releaseParts := semanticVersion.FindStringSubmatch(strings.TrimPrefix(release, "v"))
	if !strings.HasPrefix(version, "v") || versionParts == nil || releaseParts == nil {
		return false
	}
	if versionParts[1] != releaseParts[1] || versionParts[2] != releaseParts[2] {
		return false
	}
	versionPatch, versionErr := strconv.Atoi(versionParts[3])
	releasePatch, releaseErr := strconv.Atoi(releaseParts[3])
	return versionErr == nil && releaseErr == nil && versionPatch >= releasePatch
}

type Replacement struct {
	Module  string
	Target  string
	Version string
}

func (replacement Replacement) String() string {
	return replacement.Module + " => " + replacement.Target + " " + replacement.Version
}

type ForkManifest struct {
	UpstreamPin string
	Replacement Replacement
}

func (manifest ForkManifest) ReplacementBasedOnPin() bool {
	return basedOnRelease(manifest.Replacement.Version, manifest.UpstreamPin)
}

// Unlike ResolveManifest, this accepts a replacement that is not yet based on
// the upstream pin: that is the state a fork re-base starts from.
func ReadForkManifest(input io.Reader) (ForkManifest, error) {
	manifest, err := scanManifest(input)
	if err != nil {
		return ForkManifest{}, err
	}
	upstreamPin, err := manifest.upstreamPin()
	if err != nil {
		return ForkManifest{}, err
	}
	if len(manifest.replacements) != 1 {
		return ForkManifest{}, fmt.Errorf("manifest must contain exactly one replacement, got %d", len(manifest.replacements))
	}
	replacement, err := parseReplacement(manifest.replacements[0])
	if err != nil {
		return ForkManifest{}, err
	}
	return ForkManifest{UpstreamPin: upstreamPin, Replacement: replacement}, nil
}

// A version-form left side would stop applying silently once MVS selects another version.
func parseReplacement(fields []string) (Replacement, error) {
	text := strings.Join(fields, " ")
	if len(fields) != 4 || fields[1] != "=>" {
		return Replacement{}, fmt.Errorf("replacement %q must have the form <module> => <module> <version>", text)
	}
	if !strings.HasPrefix(fields[0], "go.opentelemetry.io/collector/") {
		return Replacement{}, fmt.Errorf("replacement %q replaces a module outside the Collector core", text)
	}
	return Replacement{Module: fields[0], Target: fields[2], Version: fields[3]}, nil
}

func checkReplacement(fields []string, upstreamPin string) error {
	replacement, err := parseReplacement(fields)
	if err != nil {
		return err
	}
	if !basedOnRelease(replacement.Version, upstreamPin) {
		return fmt.Errorf("replacement %q is not based on the upstream pin %s; re-base the fork", replacement, upstreamPin)
	}
	return nil
}

func basedOnRelease(version, release string) bool {
	if version == release {
		return true
	}
	parts := semanticVersion.FindStringSubmatch(strings.TrimPrefix(release, "v"))
	if parts == nil {
		return false
	}
	patch, err := strconv.Atoi(parts[3])
	if err != nil {
		return false
	}
	prefix := fmt.Sprintf("v%s.%s.%d", parts[1], parts[2], patch+1)
	tag, found := strings.CutPrefix(version, prefix)
	return found && pseudoVersionTag.MatchString(tag)
}

func PseudoVersionBase(version string) (string, error) {
	release, tag, found := strings.Cut(version, "-")
	parts := semanticVersion.FindStringSubmatch(strings.TrimPrefix(release, "v"))
	if !found || !strings.HasPrefix(release, "v") || parts == nil || parts[3] == "0" || !pseudoVersionTag.MatchString("-"+tag) {
		return "", fmt.Errorf("%q is not a pseudo-version based on a release", version)
	}
	patch, err := strconv.Atoi(parts[3])
	if err != nil {
		return "", fmt.Errorf("parse patch of %q: %w", version, err)
	}
	return fmt.Sprintf("v%s.%s.%d", parts[1], parts[2], patch-1), nil
}

func PseudoVersionRevision(version string) (string, error) {
	if _, err := PseudoVersionBase(version); err != nil {
		return "", err
	}
	return version[len(version)-12:], nil
}

// Go's rule for a commit that descends from the release tag of its module.
func PseudoVersion(release string, committed time.Time, revision string) (string, error) {
	parts := semanticVersion.FindStringSubmatch(strings.TrimPrefix(release, "v"))
	if !strings.HasPrefix(release, "v") || parts == nil {
		return "", fmt.Errorf("release %q is not a stable semantic version prefixed with v", release)
	}
	if len(revision) < 12 {
		return "", fmt.Errorf("revision %q is shorter than 12 characters", revision)
	}
	patch, err := strconv.Atoi(parts[3])
	if err != nil {
		return "", fmt.Errorf("parse patch of %q: %w", release, err)
	}
	version := fmt.Sprintf("v%s.%s.%d-0.%s-%s", parts[1], parts[2], patch+1, committed.UTC().Format("20060102150405"), revision[:12])
	if !basedOnRelease(version, release) {
		return "", fmt.Errorf("revision %q committed at %s does not form a pseudo-version on %s", revision, committed.UTC().Format(time.RFC3339), release)
	}
	return version, nil
}

func CheckAdaptationReplacements(replacements []string, paths []string) error {
	for _, path := range paths {
		module, err := readModuleDirectives(path)
		if err != nil {
			return err
		}
		for _, replacement := range module.replacements {
			if !slices.Contains(replacements, replacement) {
				return fmt.Errorf("adaptation module %s carries replacement %q, which builder.yaml does not", path, replacement)
			}
		}
		for _, replacement := range replacements {
			replaced, _, _ := strings.Cut(replacement, " ")
			if slices.Contains(module.requirements, replaced) && !slices.Contains(module.replacements, replacement) {
				return fmt.Errorf("adaptation module %s requires %s without the builder.yaml replacement %q", path, replaced, replacement)
			}
		}
	}
	return nil
}

type moduleDirectives struct {
	requirements []string
	replacements []string
}

func readModuleDirectives(path string) (moduleDirectives, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return moduleDirectives{}, fmt.Errorf("read adaptation module %s: %w", path, err)
	}
	var directives moduleDirectives
	block := ""
	for line := range strings.Lines(string(content)) {
		fields := strings.Fields(line)
		switch {
		case len(fields) == 0:
			continue
		case fields[0] == ")":
			block = ""
			continue
		case len(fields) == 2 && fields[1] == "(":
			block = fields[0]
			continue
		}
		directive := block
		if directive == "" {
			directive, fields = fields[0], fields[1:]
		}
		switch directive {
		case "require":
			if len(fields) >= 2 {
				directives.requirements = append(directives.requirements, fields[0])
			}
		case "replace":
			directives.replacements = append(directives.replacements, strings.Join(fields, " "))
		}
	}
	return directives, nil
}

func CheckAdaptationVersions(upstreamPin string, paths []string) error {
	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read adaptation version %s: %w", path, err)
		}
		actual := strings.TrimSpace(string(content))
		if actual != upstreamPin {
			return fmt.Errorf("adaptation %s is based on %s, not %s", path, actual, upstreamPin)
		}
	}
	return nil
}

func CheckAdaptationModules(upstreamPin string, paths []string) (string, error) {
	stablePin := ""
	for _, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			return "", fmt.Errorf("open adaptation module %s: %w", path, err)
		}
		scanner := bufio.NewScanner(file)
		collectorDependencies := 0
		for scanner.Scan() {
			line := scanner.Text()
			fields := strings.Fields(line)
			if len(fields) < 2 || !strings.HasPrefix(fields[0], "go.opentelemetry.io/collector") || slices.Contains(fields, "=>") {
				continue
			}
			// An indirect requirement is selected by an upstream module's own
			// go.mod, not declared here: v0.163.0 of otlpexporter still
			// requires the root collector module at v0.162.0. Only direct
			// requirements state which release a wrapper adapts.
			if strings.HasSuffix(strings.TrimSpace(line), "// indirect") {
				continue
			}
			collectorDependencies++
			pin := fields[1]
			switch {
			case strings.HasPrefix(pin, "v0."):
				if pin != upstreamPin {
					file.Close()
					return "", fmt.Errorf("adaptation module %s mixes %s with %s", path, upstreamPin, pin)
				}
			case strings.HasPrefix(pin, "v1."):
				if stablePin == "" {
					stablePin = pin
				} else if pin != stablePin {
					file.Close()
					return "", fmt.Errorf("adaptation modules mix stable Collector pins %s and %s", stablePin, pin)
				}
			default:
				file.Close()
				return "", fmt.Errorf("adaptation module %s has unsupported Collector pin %s", path, pin)
			}
		}
		scanErr := scanner.Err()
		closeErr := file.Close()
		if scanErr != nil {
			return "", fmt.Errorf("read adaptation module %s: %w", path, scanErr)
		}
		if closeErr != nil {
			return "", fmt.Errorf("close adaptation module %s: %w", path, closeErr)
		}
		if collectorDependencies == 0 {
			return "", fmt.Errorf("adaptation module %s declares no Collector dependencies", path)
		}
	}
	if len(paths) != 0 && stablePin == "" {
		return "", fmt.Errorf("adaptation modules declare no stable Collector dependencies")
	}
	return stablePin, nil
}
