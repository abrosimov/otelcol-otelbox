package contract

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResolveManifest(t *testing.T) {
	manifest := `dist:
  version: 2.1.0
receivers:
  - gomod: go.opentelemetry.io/collector/receiver/otlpreceiver v0.158.0
exporters:
  - gomod: example/exporter v0.158.0
`

	resolution, err := ResolveManifest(strings.NewReader(manifest))
	if err != nil {
		t.Fatalf("ResolveManifest() error = %v", err)
	}
	if resolution.Version != "2.1.0" || resolution.UpstreamPin != "v0.158.0" || resolution.UpstreamVersion != "0.158.0" || resolution.StablePin != "" {
		t.Fatalf("ResolveManifest() = %#v", resolution)
	}
}

func manifestWithPins(pins ...string) string {
	manifest := "dist:\n  version: 2.1.0\nreceivers:\n"
	for _, pin := range pins {
		manifest += "  - gomod: " + pin + "\n"
	}
	return manifest
}

func TestResolveManifestDerivesTheReleaseFromTheV0Pins(t *testing.T) {
	for name, test := range map[string]struct {
		pins      []string
		stablePin string
	}{
		"otlpreceiver and transformprocessor are stable": {
			pins: []string{
				"go.opentelemetry.io/collector/receiver/otlpreceiver v1.73.0",
				"go.opentelemetry.io/collector/processor/memorylimiterprocessor v0.167.0",
				"github.com/abrosimov/otelcol-otelbox/processor/spandedup v0.167.0",
				"github.com/abrosimov/otelcol-otelbox/exporter/otlpauthretry v0.167.0",
				"github.com/abrosimov/otelcol-otelbox/exporter/otlphttpauthretry v0.167.0",
				"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/prometheusreceiver v0.167.0",
				"github.com/open-telemetry/opentelemetry-collector-contrib/processor/filterprocessor v0.167.0",
				"github.com/open-telemetry/opentelemetry-collector-contrib/processor/transformprocessor v1.6.0",
			},
			stablePin: "v1.73.0",
		},
		"several stable pins agree within core and within contrib": {
			pins: []string{
				"go.opentelemetry.io/collector/receiver/otlpreceiver v1.73.0",
				"go.opentelemetry.io/collector/exporter/otlpexporter v1.73.0",
				"go.opentelemetry.io/collector/processor/memorylimiterprocessor v0.167.0",
				"github.com/open-telemetry/opentelemetry-collector-contrib/processor/transformprocessor v1.6.0",
				"github.com/open-telemetry/opentelemetry-collector-contrib/processor/filterprocessor v1.6.0",
			},
			stablePin: "v1.73.0",
		},
		"a stable contrib pin is no stable core pin": {
			pins: []string{
				"go.opentelemetry.io/collector/processor/memorylimiterprocessor v0.167.0",
				"github.com/open-telemetry/opentelemetry-collector-contrib/processor/transformprocessor v1.6.0",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			resolution, err := ResolveManifest(strings.NewReader(manifestWithPins(test.pins...)))
			requireNoError(t, err)
			if resolution.UpstreamPin != "v0.167.0" || resolution.UpstreamVersion != "0.167.0" || resolution.StablePin != test.stablePin {
				t.Fatalf("ResolveManifest() = %#v, want pin v0.167.0, version 0.167.0 and stable pin %q", resolution, test.stablePin)
			}
		})
	}
}

func TestResolveManifestRejectsPinsThatNameNoSingleRelease(t *testing.T) {
	const core = "go.opentelemetry.io/collector/processor/memorylimiterprocessor v0.167.0"
	tests := []struct {
		name     string
		pins     []string
		contains string
	}{
		{
			name: "no v0 core or local pin",
			pins: []string{
				"go.opentelemetry.io/collector/receiver/otlpreceiver v1.73.0",
				"github.com/open-telemetry/opentelemetry-collector-contrib/processor/filterprocessor v0.167.0",
			},
			contains: "at least one v0 Collector core or local component",
		},
		{
			name: "two stable core releases",
			pins: []string{
				core,
				"go.opentelemetry.io/collector/receiver/otlpreceiver v1.73.0",
				"go.opentelemetry.io/collector/exporter/otlpexporter v1.74.0",
			},
			contains: "mixes stable component pins v1.73.0 and v1.74.0",
		},
		{
			name: "two stable contrib releases",
			pins: []string{
				core,
				"github.com/open-telemetry/opentelemetry-collector-contrib/processor/transformprocessor v1.6.0",
				"github.com/open-telemetry/opentelemetry-collector-contrib/processor/filterprocessor v1.7.0",
			},
			contains: "mixes stable contrib pins v1.6.0 and v1.7.0",
		},
		{
			name: "v2 core pin",
			pins: []string{
				core,
				"go.opentelemetry.io/collector/receiver/otlpreceiver v2.0.0",
			},
			contains: "otlpreceiver v2.0.0 must be a v0 or v1 semantic version",
		},
		{
			name: "v2 contrib pin",
			pins: []string{
				core,
				"github.com/open-telemetry/opentelemetry-collector-contrib/processor/transformprocessor v2.0.0",
			},
			contains: "transformprocessor v2.0.0 must be a v0 or v1 semantic version",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := ResolveManifest(strings.NewReader(manifestWithPins(test.pins...)))
			if err == nil || !strings.Contains(err.Error(), test.contains) {
				t.Fatalf("ResolveManifest() error = %v, want one containing %q", err, test.contains)
			}
		})
	}
}

func TestResolveManifestRejectsAGomodEntryThatIsNotAModuleAndAVersion(t *testing.T) {
	const core = "go.opentelemetry.io/collector/receiver/otlpreceiver v0.158.0"
	const exporter = "go.opentelemetry.io/collector/exporter/otlpexporter"

	for name, entry := range map[string]string{
		"trailing comment": exporter + " v0.158.0 # held back",
		"no version":       exporter,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ResolveManifest(strings.NewReader(manifestWithPins(core, entry)))
			if err == nil || !strings.Contains(err.Error(), `must be "- gomod: <module> <version>"`) {
				t.Fatalf("ResolveManifest() error = %v, want the gomod form rejection", err)
			}
		})
	}
}

func manifestWithContribPins(corePin string, contribPins ...string) string {
	manifest := "dist:\n  version: 2.1.0\nreceivers:\n  - gomod: go.opentelemetry.io/collector/receiver/otlpreceiver " + corePin + "\nprocessors:\n  - gomod: go.opentelemetry.io/collector/processor/memorylimiterprocessor " + corePin + "\n"
	for index, pin := range contribPins {
		manifest += fmt.Sprintf("  - gomod: github.com/open-telemetry/opentelemetry-collector-contrib/processor/component%dprocessor %s\n", index, pin)
	}
	return manifest
}

func TestResolveManifestAcceptsAContribPatchReleaseOnTheCoreMinorLine(t *testing.T) {
	for _, contribPin := range []string{"v0.158.0", "v0.158.1", "v0.158.12"} {
		t.Run(contribPin, func(t *testing.T) {
			resolution, err := ResolveManifest(strings.NewReader(manifestWithContribPins("v0.158.0", contribPin, contribPin)))
			requireNoError(t, err)
			if resolution.UpstreamPin != "v0.158.0" || resolution.UpstreamVersion != "0.158.0" {
				t.Fatalf("ResolveManifest() = %#v, want the core pin v0.158.0", resolution)
			}
		})
	}
}

func TestResolveManifestDoesNotHoldAStableContribPinToTheCoreRelease(t *testing.T) {
	resolution, err := ResolveManifest(strings.NewReader(manifestWithContribPins("v0.158.0", "v1.158.0")))
	requireNoError(t, err)
	if resolution.UpstreamPin != "v0.158.0" || resolution.StablePin != "" {
		t.Fatalf("ResolveManifest() = %#v, want pin v0.158.0 and no stable core pin", resolution)
	}
}

func TestResolveManifestRejectsContribPinsOffTheCorePatchLine(t *testing.T) {
	tests := []struct {
		name     string
		corePin  string
		contrib  []string
		contains string
	}{
		{name: "next contrib minor", corePin: "v0.158.0", contrib: []string{"v0.159.0"}, contains: "not a contrib release on the core line"},
		{name: "previous contrib minor", corePin: "v0.158.0", contrib: []string{"v0.157.3"}, contains: "not a contrib release on the core line"},
		{name: "contrib behind a core patch", corePin: "v0.158.1", contrib: []string{"v0.158.0"}, contains: "not a contrib release on the core line"},
		{name: "v0 contrib off the line beside a stable contrib", corePin: "v0.158.0", contrib: []string{"v1.6.0", "v0.159.0"}, contains: "contrib pin v0.159.0 is not a contrib release on the core line"},
		{name: "contrib pre-release", corePin: "v0.158.0", contrib: []string{"v0.158.1-rc.1"}, contains: "v0.158.1-rc.1 must be a v0 or v1 semantic version"},
		{name: "contrib without v prefix", corePin: "v0.158.0", contrib: []string{"0.158.1"}, contains: "0.158.1 must be a v0 or v1 semantic version"},
		{name: "two contrib releases", corePin: "v0.158.0", contrib: []string{"v0.158.0", "v0.158.1"}, contains: "mixes contrib pins"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := ResolveManifest(strings.NewReader(manifestWithContribPins(test.corePin, test.contrib...)))
			if err == nil || !strings.Contains(err.Error(), test.contains) {
				t.Fatalf("ResolveManifest() error = %v, want one containing %q", err, test.contains)
			}
		})
	}
}

func TestResolveManifestHoldsV0NonContribPinsToOneRelease(t *testing.T) {
	for name, manifest := range map[string]string{
		"core module on a patch the core never released": "dist:\n  version: 2.1.0\nreceivers:\n  - gomod: go.opentelemetry.io/collector/receiver/otlpreceiver v0.158.0\nprocessors:\n  - gomod: go.opentelemetry.io/collector/processor/memorylimiterprocessor v0.158.1\n",
		"local module on the contrib patch":              "dist:\n  version: 2.1.0\nreceivers:\n  - gomod: go.opentelemetry.io/collector/receiver/otlpreceiver v0.158.0\n  - gomod: github.com/open-telemetry/opentelemetry-collector-contrib/receiver/prometheusreceiver v0.158.1\nexporters:\n  - gomod: github.com/abrosimov/otelcol-otelbox/exporter/otlpauthretry v0.158.1\n",
		"module path only resembling contrib":            "dist:\n  version: 2.1.0\nreceivers:\n  - gomod: go.opentelemetry.io/collector/receiver/otlpreceiver v0.158.0\n  - gomod: github.com/open-telemetry/opentelemetry-collector-contrib-fork/receiver/prometheusreceiver v0.158.1\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ResolveManifest(strings.NewReader(manifest))
			if err == nil || !strings.Contains(err.Error(), "manifest mixes component pins") {
				t.Fatalf("ResolveManifest() error = %v, want a mixed-pin rejection", err)
			}
		})
	}
}

func TestResolveManifestRejectsInvalidContracts(t *testing.T) {
	tests := []struct {
		name     string
		manifest string
	}{
		{name: "missing version", manifest: "receivers:\n  - gomod: go.opentelemetry.io/collector/receiver/otlpreceiver v0.158.0\n"},
		{name: "quoted version", manifest: "dist:\n  version: \"2.1.0\"\nreceivers:\n  - gomod: go.opentelemetry.io/collector/receiver/otlpreceiver v0.158.0\n"},
		{name: "missing receiver", manifest: "dist:\n  version: 2.1.0\n"},
		{name: "invalid upstream", manifest: "dist:\n  version: 2.1.0\nreceivers:\n  - gomod: go.opentelemetry.io/collector/receiver/otlpreceiver latest\n"},
		{name: "mixed pins", manifest: "dist:\n  version: 2.1.0\nreceivers:\n  - gomod: go.opentelemetry.io/collector/receiver/otlpreceiver v0.158.0\nexporters:\n  - gomod: example/exporter v0.157.0\n"},
		{name: "replacement based on an older release", manifest: manifestWithReplacement("go.opentelemetry.io/collector/exporter/exporterhelper => example.com/fork/exporterhelper v0.157.1-0.20261112140826-33b610adf7d3")},
		{name: "replacement based on no release", manifest: manifestWithReplacement("go.opentelemetry.io/collector/exporter/exporterhelper => example.com/fork/exporterhelper v0.0.0-20261112140826-33b610adf7d3")},
		{name: "replacement of one version", manifest: manifestWithReplacement("go.opentelemetry.io/collector/exporter/exporterhelper v0.158.0 => example.com/fork/exporterhelper v0.158.1-0.20261112140826-33b610adf7d3")},
		{name: "directory replacement", manifest: manifestWithReplacement("go.opentelemetry.io/collector/exporter/exporterhelper => ../exporterhelper")},
		{name: "replacement outside the Collector core", manifest: manifestWithReplacement("example.com/other => example.com/fork/other v0.158.1-0.20261112140826-33b610adf7d3")},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := ResolveManifest(strings.NewReader(test.manifest)); err == nil {
				t.Fatal("ResolveManifest() error = nil, want an error")
			}
		})
	}
}

const forkReplacement = "go.opentelemetry.io/collector/exporter/exporterhelper => example.com/fork/exporterhelper v0.158.1-0.20261112140826-33b610adf7d3"

func manifestWithReplacement(replacement string) string {
	return "dist:\n  version: 2.1.0\nreceivers:\n  - gomod: go.opentelemetry.io/collector/receiver/otlpreceiver v0.158.0\nreplaces:\n  - " + replacement + "\n"
}

func TestResolveManifestAcceptsReplacementsBasedOnTheUpstreamPin(t *testing.T) {
	for _, replacement := range []string{
		forkReplacement,
		"go.opentelemetry.io/collector/exporter/exporterhelper => example.com/fork/exporterhelper v0.158.0",
	} {
		resolution, err := ResolveManifest(strings.NewReader(manifestWithReplacement(replacement)))
		requireNoError(t, err)
		if len(resolution.Replacements) != 1 || resolution.Replacements[0] != replacement {
			t.Fatalf("ResolveManifest() replacements = %q, want [%q]", resolution.Replacements, replacement)
		}
	}
}

func TestCheckAdaptationReplacements(t *testing.T) {
	directory := t.TempDir()
	files := map[string]string{
		"single.mod":    "module example\nrequire go.opentelemetry.io/collector/exporter/exporterhelper v0.158.0\nreplace " + forkReplacement + "\n",
		"block.mod":     "module example\nrequire (\n\tgo.opentelemetry.io/collector/exporter/exporterhelper v0.158.0\n)\nreplace (\n\t" + forkReplacement + "\n)\n",
		"unrelated.mod": "module example\nrequire go.opentelemetry.io/collector/component v1.64.0\n",
		"missing.mod":   "module example\nrequire (\n\tgo.opentelemetry.io/collector/exporter/exporterhelper v0.158.0 // indirect\n)\n",
		"stale.mod":     "module example\nrequire go.opentelemetry.io/collector/exporter/exporterhelper v0.158.0\nreplace go.opentelemetry.io/collector/exporter/exporterhelper => example.com/fork/exporterhelper v0.157.1-0.20261001000000-0123456789ab\n",
	}
	paths := make(map[string]string, len(files))
	for name, content := range files {
		paths[name] = filepath.Join(directory, name)
		if err := os.WriteFile(paths[name], []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	requireNoError(t, CheckAdaptationReplacements([]string{forkReplacement}, []string{paths["single.mod"], paths["block.mod"], paths["unrelated.mod"]}))
	requireNoError(t, CheckAdaptationReplacements(nil, []string{paths["unrelated.mod"], paths["missing.mod"]}))

	for _, test := range []struct {
		name         string
		replacements []string
		path         string
	}{
		{name: "module requires the replaced module without the replacement", replacements: []string{forkReplacement}, path: paths["missing.mod"]},
		{name: "module replacement differs from builder.yaml", replacements: []string{forkReplacement}, path: paths["stale.mod"]},
		{name: "module replacement absent from builder.yaml", path: paths["single.mod"]},
		{name: "unreadable module", path: filepath.Join(directory, "absent.mod")},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := CheckAdaptationReplacements(test.replacements, []string{test.path}); err == nil {
				t.Fatal("CheckAdaptationReplacements() error = nil, want an error")
			}
		})
	}
}

func TestCheckAdaptationVersions(t *testing.T) {
	directory := t.TempDir()
	matching := filepath.Join(directory, "matching")
	different := filepath.Join(directory, "different")
	if err := os.WriteFile(matching, []byte("v0.158.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(different, []byte("v0.157.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := CheckAdaptationVersions("v0.158.0", []string{matching}); err != nil {
		t.Fatalf("CheckAdaptationVersions() error = %v", err)
	}
	if err := CheckAdaptationVersions("v0.158.0", []string{different}); err == nil {
		t.Fatal("CheckAdaptationVersions() mismatch error = nil")
	}
	if err := CheckAdaptationVersions("v0.158.0", []string{filepath.Join(directory, "absent")}); err == nil {
		t.Fatal("CheckAdaptationVersions() missing file error = nil")
	}
}

func TestCheckAdaptationModules(t *testing.T) {
	directory := t.TempDir()
	matching := filepath.Join(directory, "matching.mod")
	mixedUpstream := filepath.Join(directory, "mixed-upstream.mod")
	mixedStable := filepath.Join(directory, "mixed-stable.mod")
	noCollector := filepath.Join(directory, "no-collector.mod")
	files := map[string]string{
		matching: `module example
require (
  go.opentelemetry.io/collector/exporter/otlpexporter v0.158.0
  go.opentelemetry.io/collector/component v1.64.0
)
require (
  go.opentelemetry.io/collector v0.157.0 // indirect
  go.opentelemetry.io/collector/featuregate v1.63.0 // indirect
)
replace (
  go.opentelemetry.io/collector/exporter/exporterhelper => example.com/fork/exporterhelper v0.158.1-0.20261112140826-33b610adf7d3
)
`,
		mixedUpstream: "module example\nrequire go.opentelemetry.io/collector/exporter/otlpexporter v0.157.0\n",
		mixedStable: `module example
require (
  go.opentelemetry.io/collector/exporter/otlpexporter v0.158.0
  go.opentelemetry.io/collector/component v1.64.0
  go.opentelemetry.io/collector/consumer v1.63.0
)
`,
		noCollector: "module example\nrequire github.com/stretchr/testify v1.11.1\n",
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	stablePin, err := CheckAdaptationModules("v0.158.0", []string{matching})
	requireNoError(t, err)
	if stablePin != "v1.64.0" {
		t.Fatalf("CheckAdaptationModules() stable pin = %q", stablePin)
	}

	for _, path := range []string{mixedUpstream, mixedStable, noCollector, filepath.Join(directory, "absent.mod")} {
		if _, err := CheckAdaptationModules("v0.158.0", []string{path}); err == nil {
			t.Fatalf("CheckAdaptationModules(%q) error = nil", path)
		}
	}
}

func TestReadForkManifest(t *testing.T) {
	const staleReplacement = "go.opentelemetry.io/collector/exporter/exporterhelper => example.com/fork/exporter/exporterhelper v0.157.1-0.20261112140826-33b610adf7d3"

	manifest, err := ReadForkManifest(strings.NewReader(manifestWithReplacement(staleReplacement)))
	requireNoError(t, err)

	want := Replacement{
		Module:  "go.opentelemetry.io/collector/exporter/exporterhelper",
		Target:  "example.com/fork/exporter/exporterhelper",
		Version: "v0.157.1-0.20261112140826-33b610adf7d3",
	}
	if manifest.UpstreamPin != "v0.158.0" || manifest.Replacement != want {
		t.Fatalf("ReadForkManifest() = %+v, want pin v0.158.0 and %+v", manifest, want)
	}
	if manifest.ReplacementBasedOnPin() {
		t.Fatal("ReplacementBasedOnPin() = true for a replacement based on an older release")
	}
	if got, wantLine := manifest.Replacement.String(), staleReplacement; got != wantLine {
		t.Fatalf("Replacement.String() = %q, want %q", got, wantLine)
	}
}

func TestReadForkManifestDerivesTheReleaseFromTheV0Pins(t *testing.T) {
	const replacement = "go.opentelemetry.io/collector/exporter/exporterhelper => example.com/fork/exporterhelper v0.167.1-0.20261112140826-33b610adf7d3"

	manifest, err := ReadForkManifest(strings.NewReader(manifestWithPins(
		"go.opentelemetry.io/collector/receiver/otlpreceiver v1.73.0",
		"go.opentelemetry.io/collector/processor/memorylimiterprocessor v0.167.0",
	) + "replaces:\n  - " + replacement + "\n"))

	requireNoError(t, err)
	if manifest.UpstreamPin != "v0.167.0" || manifest.Replacement.String() != replacement {
		t.Fatalf("ReadForkManifest() = %+v, want pin v0.167.0 and %q", manifest, replacement)
	}
	if !manifest.ReplacementBasedOnPin() {
		t.Fatal("ReplacementBasedOnPin() = false for a replacement based on v0.167.0")
	}
}

func TestForkManifestReplacementBasedOnPin(t *testing.T) {
	tests := []struct {
		name    string
		pin     string
		version string
		want    bool
	}{
		{name: "pseudo-version on the pin", pin: "v0.158.0", version: "v0.158.1-0.20261112140826-33b610adf7d3", want: true},
		{name: "the pin itself", pin: "v0.158.0", version: "v0.158.0", want: true},
		{name: "pseudo-version on a patch pin", pin: "v0.158.1", version: "v0.158.2-0.20261112140826-33b610adf7d3", want: true},
		{name: "pseudo-version on the previous patch", pin: "v0.158.1", version: "v0.158.1-0.20261112140826-33b610adf7d3"},
		{name: "pseudo-version on the previous minor", pin: "v0.158.0", version: "v0.157.1-0.20261112140826-33b610adf7d3"},
		{name: "pseudo-version two patches ahead", pin: "v0.158.0", version: "v0.158.2-0.20261112140826-33b610adf7d3"},
		{name: "pseudo-version based on no release", pin: "v0.158.0", version: "v0.0.0-20261112140826-33b610adf7d3"},
		{name: "older plain release", pin: "v0.158.0", version: "v0.157.0"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			manifest := ForkManifest{UpstreamPin: test.pin, Replacement: Replacement{Version: test.version}}
			if got := manifest.ReplacementBasedOnPin(); got != test.want {
				t.Fatalf("ReplacementBasedOnPin() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestReadForkManifestRejectsInvalidManifests(t *testing.T) {
	const second = "  - go.opentelemetry.io/collector/exporter/otlpexporter => example.com/fork/otlpexporter v0.158.1-0.20261112140826-33b610adf7d3\n"
	tests := []struct {
		name     string
		manifest string
		contains string
	}{
		{name: "no replacement", manifest: "dist:\n  version: 2.1.0\nreceivers:\n  - gomod: go.opentelemetry.io/collector/receiver/otlpreceiver v0.158.0\n", contains: "exactly one replacement, got 0"},
		{name: "two replacements", manifest: manifestWithReplacement(forkReplacement) + second, contains: "exactly one replacement, got 2"},
		{name: "no v0 core or local pin", manifest: "dist:\n  version: 2.1.0\nreplaces:\n  - " + forkReplacement + "\n", contains: "at least one v0 Collector core or local component"},
		{name: "two v0 releases", manifest: manifestWithPins("go.opentelemetry.io/collector/processor/memorylimiterprocessor v0.158.0", "github.com/abrosimov/otelcol-otelbox/processor/spandedup v0.157.0") + "replaces:\n  - " + forkReplacement + "\n", contains: "manifest mixes component pins v0.158.0 and v0.157.0"},
		{name: "core pin without v", manifest: strings.Replace(manifestWithReplacement(forkReplacement), "otlpreceiver v0.158.0", "otlpreceiver 0.158.0", 1), contains: "otlpreceiver 0.158.0 must be a v0 or v1 semantic version"},
		{name: "core pin is latest", manifest: strings.Replace(manifestWithReplacement(forkReplacement), "otlpreceiver v0.158.0", "otlpreceiver latest", 1), contains: "otlpreceiver latest must be a v0 or v1 semantic version"},
		{name: "version-form replacement", manifest: manifestWithReplacement("go.opentelemetry.io/collector/exporter/exporterhelper v0.158.0 => example.com/fork/exporterhelper v0.158.1-0.20261112140826-33b610adf7d3"), contains: "must have the form"},
		{name: "directory replacement", manifest: manifestWithReplacement("go.opentelemetry.io/collector/exporter/exporterhelper => ../exporterhelper"), contains: "must have the form"},
		{name: "replacement outside the Collector core", manifest: manifestWithReplacement("example.com/other => example.com/fork/other v0.158.1-0.20261112140826-33b610adf7d3"), contains: "outside the Collector core"},
		{name: "gomod entry with a trailing comment", manifest: manifestWithPins("go.opentelemetry.io/collector/receiver/otlpreceiver v0.158.0", "go.opentelemetry.io/collector/exporter/otlpexporter v0.158.0 # held back") + "replaces:\n  - " + forkReplacement + "\n", contains: `must be "- gomod: <module> <version>"`},
		{name: "unquoted version with a trailing field", manifest: "dist:\n  version: 2.1.0 extra\n" + manifestWithReplacement(forkReplacement), contains: "dist.version must be one unquoted scalar"},
		{name: "line longer than the scanner buffer", manifest: manifestWithReplacement(forkReplacement) + "# " + strings.Repeat("x", 128*1024) + "\n", contains: "read manifest"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := ReadForkManifest(strings.NewReader(test.manifest))
			if err == nil || !strings.Contains(err.Error(), test.contains) {
				t.Fatalf("ReadForkManifest() error = %v, want one containing %q", err, test.contains)
			}
		})
	}
}

func TestResolveManifestStillRejectsAReplacementReadForkManifestAccepts(t *testing.T) {
	manifest := manifestWithReplacement("go.opentelemetry.io/collector/exporter/exporterhelper => example.com/fork/exporterhelper v0.157.1-0.20261112140826-33b610adf7d3")

	if _, err := ReadForkManifest(strings.NewReader(manifest)); err != nil {
		t.Fatalf("ReadForkManifest() error = %v", err)
	}
	_, err := ResolveManifest(strings.NewReader(manifest))
	if err == nil || !strings.Contains(err.Error(), "is not based on the upstream pin v0.158.0; re-base the fork") {
		t.Fatalf("ResolveManifest() error = %v, want the re-base rejection", err)
	}
}

var rejectedPseudoVersions = map[string]string{
	"based on no release":         "v0.0.0-20261201074141-f029baf5fe41",
	"patch zero has no base":      "v0.166.0-0.20261201074141-f029baf5fe41",
	"plain release":               "v0.166.1",
	"no v prefix":                 "0.166.1-0.20261201074141-f029baf5fe41",
	"pre-release":                 "v0.166.1-rc.1",
	"upper-case revision":         "v0.166.1-0.20261201074141-F029BAF5FE41",
	"revision shorter than 12":    "v0.166.1-0.20261201074141-f029baf5fe4",
	"revision longer than 12":     "v0.166.1-0.20261201074141-f029baf5fe411",
	"timestamp of 13 digits":      "v0.166.1-0.2026120107414-f029baf5fe41",
	"timestamp of 15 digits":      "v0.166.1-0.202612010741411-f029baf5fe41",
	"not a zero pre-release":      "v0.166.1-1.20261201074141-f029baf5fe41",
	"build metadata":              "v0.166.1-0.20261201074141-f029baf5fe41+incompatible",
	"leading zero in the patch":   "v0.166.01-0.20261201074141-f029baf5fe41",
	"two-part release":            "v0.166-0.20261201074141-f029baf5fe41",
	"extra suffix after revision": "v0.166.1-0.20261201074141-f029baf5fe41-extra",
	"empty":                       "",
}

func TestPseudoVersionBase(t *testing.T) {
	accepted := []struct {
		version string
		want    string
	}{
		{version: "v0.166.1-0.20261201074141-f029baf5fe41", want: "v0.166.0"},
		{version: "v0.165.1-0.20261117134157-f044956987b8", want: "v0.165.0"},
		{version: "v1.64.10-0.20261201074141-f029baf5fe41", want: "v1.64.9"},
		{version: "v0.166.100-0.20261201074141-f029baf5fe41", want: "v0.166.99"},
	}
	for _, test := range accepted {
		t.Run(test.version, func(t *testing.T) {
			got, err := PseudoVersionBase(test.version)
			requireNoError(t, err)
			if got != test.want {
				t.Fatalf("PseudoVersionBase() = %q, want %q", got, test.want)
			}
		})
	}

	for name, version := range rejectedPseudoVersions {
		t.Run(name, func(t *testing.T) {
			got, err := PseudoVersionBase(version)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%q", version)) {
				t.Fatalf("PseudoVersionBase(%q) = %q, %v, want an error naming the value", version, got, err)
			}
		})
	}
}

func TestPseudoVersionRevision(t *testing.T) {
	for _, test := range []struct {
		version string
		want    string
	}{
		{version: "v0.166.1-0.20261201074141-f029baf5fe41", want: "f029baf5fe41"},
		{version: "v0.165.1-0.20261117134157-f044956987b8", want: "f044956987b8"},
		{version: "v1.64.10-0.20261201074141-0123456789ab", want: "0123456789ab"},
	} {
		t.Run(test.version, func(t *testing.T) {
			got, err := PseudoVersionRevision(test.version)
			requireNoError(t, err)
			if got != test.want {
				t.Fatalf("PseudoVersionRevision() = %q, want %q", got, test.want)
			}
		})
	}

	for name, version := range rejectedPseudoVersions {
		t.Run(name, func(t *testing.T) {
			got, err := PseudoVersionRevision(version)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%q", version)) {
				t.Fatalf("PseudoVersionRevision(%q) = %q, %v, want an error naming the value", version, got, err)
			}
		})
	}
}

func TestPseudoVersion(t *testing.T) {
	const revision = "f029baf5fe4101494b19e0eed1a53fc8d49a2208"
	committed := time.Unix(1796110901, 0)

	got, err := PseudoVersion("v0.166.0", committed, revision)
	requireNoError(t, err)
	if want := "v0.166.1-0.20261201074141-f029baf5fe41"; got != want {
		t.Fatalf("PseudoVersion() = %q, want %q", got, want)
	}

	t.Run("time zone does not change the stamp", func(t *testing.T) {
		got, err := PseudoVersion("v0.166.0", committed.In(time.FixedZone("UTC+9", 9*60*60)), revision)
		requireNoError(t, err)
		if want := "v0.166.1-0.20261201074141-f029baf5fe41"; got != want {
			t.Fatalf("PseudoVersion() = %q, want %q", got, want)
		}
	})

	t.Run("sub-second part is dropped", func(t *testing.T) {
		got, err := PseudoVersion("v0.166.0", committed.Add(999*time.Millisecond), revision)
		requireNoError(t, err)
		if want := "v0.166.1-0.20261201074141-f029baf5fe41"; got != want {
			t.Fatalf("PseudoVersion() = %q, want %q", got, want)
		}
	})

	t.Run("a revision of exactly twelve characters", func(t *testing.T) {
		got, err := PseudoVersion("v0.166.0", committed, revision[:12])
		requireNoError(t, err)
		if want := "v0.166.1-0.20261201074141-f029baf5fe41"; got != want {
			t.Fatalf("PseudoVersion() = %q, want %q", got, want)
		}
	})

	t.Run("patch carries into a second digit", func(t *testing.T) {
		got, err := PseudoVersion("v0.166.9", committed, revision)
		requireNoError(t, err)
		if want := "v0.166.10-0.20261201074141-f029baf5fe41"; got != want {
			t.Fatalf("PseudoVersion() = %q, want %q", got, want)
		}
	})

	rejected := map[string]struct {
		release  string
		revision string
		time     time.Time
	}{
		"revision of 11 characters": {release: "v0.166.0", revision: revision[:11], time: committed},
		"empty revision":            {release: "v0.166.0", revision: "", time: committed},
		"revision not in hex":       {release: "v0.166.0", revision: "zzzzzzzzzzzz" + revision[12:], time: committed},
		"upper-case revision":       {release: "v0.166.0", revision: strings.ToUpper(revision), time: committed},
		"release without v":         {release: "0.166.0", revision: revision, time: committed},
		"two-part release":          {release: "v0.166", revision: revision, time: committed},
		"pre-release":               {release: "v0.166.0-rc.1", revision: revision, time: committed},
		"empty release":             {release: "", revision: revision, time: committed},
		"stamp beyond year 9999":    {release: "v0.166.0", revision: revision, time: time.Date(10000, time.January, 1, 0, 0, 0, 0, time.UTC)},
	}
	for name, test := range rejected {
		t.Run(name, func(t *testing.T) {
			got, err := PseudoVersion(test.release, test.time, test.revision)
			if err == nil {
				t.Fatalf("PseudoVersion() = %q, want an error", got)
			}
		})
	}
}

func TestPseudoVersionRoundTripsThroughPseudoVersionBaseAndTheManifestCheck(t *testing.T) {
	const revision = "f029baf5fe4101494b19e0eed1a53fc8d49a2208"
	committed := time.Unix(1796110901, 0)

	for _, release := range []string{"v0.158.0", "v0.158.1", "v0.158.9", "v0.158.99", "v1.64.0"} {
		t.Run(release, func(t *testing.T) {
			version, err := PseudoVersion(release, committed, revision)
			requireNoError(t, err)

			base, err := PseudoVersionBase(version)
			requireNoError(t, err)
			if base != release {
				t.Fatalf("PseudoVersionBase(%q) = %q, want %q", version, base, release)
			}
			if !(ForkManifest{UpstreamPin: release, Replacement: Replacement{Version: version}}).ReplacementBasedOnPin() {
				t.Fatalf("ReplacementBasedOnPin() = false for %q on %s", version, release)
			}
		})
	}

	version, err := PseudoVersion("v0.158.0", committed, revision)
	requireNoError(t, err)
	resolution, err := ResolveManifest(strings.NewReader(manifestWithReplacement("go.opentelemetry.io/collector/exporter/exporterhelper => example.com/fork/exporterhelper " + version)))
	requireNoError(t, err)
	if len(resolution.Replacements) != 1 || !strings.HasSuffix(resolution.Replacements[0], " "+version) {
		t.Fatalf("ResolveManifest() replacements = %q, want one ending in %q", resolution.Replacements, version)
	}
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
