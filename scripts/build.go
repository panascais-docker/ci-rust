package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/panascais-docker/toolkit"
	"github.com/spf13/cobra"
)

const (
	digestsDirectory = "digests"
	defaultVariant   = "trixie"
)

var registries = []toolkit.Registry{
	{Host: "ghcr.io", Image: "ghcr.io/panascais-docker/ci-rust/ci-rust", Secrets: "CONTAINER", Parallelism: 4},
	{Image: "panascais/ci-rust", Secrets: "DOCKER", Parallelism: 2},
	{Host: "quay.io", Image: "quay.io/panascais/ci-rust", Secrets: "QUAY", Parallelism: 4},
}

type build struct {
	line          string
	variant       string
	base          string
	version       string
	names         []string
	toolchainBase string
}

type bakeFile struct {
	Group  map[string]bakeGroup  `json:"group"`
	Target map[string]bakeTarget `json:"target"`
}

type bakeGroup struct {
	Targets []string `json:"targets"`
}

type bakeTarget struct {
	Args      map[string]string `json:"args"`
	Context   string            `json:"context"`
	Output    []string          `json:"output,omitzero"`
	Platforms []string          `json:"platforms"`
	Tags      []string          `json:"tags,omitzero"`
	Target    string            `json:"target"`
}

type export func(build build) (tags, outputs []string)

func buildCommand() *cobra.Command {
	var platform string

	command := &cobra.Command{
		Use:   "build <line>",
		Short: "Smoke test and build every variant of a line, pushing by digest on GitHub Actions and loading locally",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return buildLine(command.Context(), arguments[0], platform)
		},
	}
	command.Flags().StringVar(&platform, "platform", "linux/"+runtime.GOARCH, "platform to smoke test and build")

	return command
}

func buildLine(ctx context.Context, line, platform string) error {
	lines, err := toolkit.ReadConfiguration[toolkit.Configuration](linesFile)
	if err != nil {
		return err
	}

	basePins, err := toolkit.ReadConfiguration[toolkit.Configuration](basesFile)
	if err != nil {
		return err
	}

	toolPins, err := toolkit.ReadConfiguration[toolkit.Configuration](toolsFile)
	if err != nil {
		return err
	}

	builds, err := planBuilds(line, lines, basePins)
	if err != nil {
		return err
	}

	pushing := os.Getenv("GITHUB_ACTIONS") == "true"

	revision := "local"
	if pushing {
		if revision, err = toolkit.Output("git", "rev-parse", "--short", "HEAD"); err != nil {
			return err
		}

		for _, registry := range registries {
			if err := registry.Login(); err != nil {
				return err
			}
		}

		_, architecture, _ := strings.Cut(platform, "/")
		for index, build := range builds {
			digest, _, err := fetchBase(ctx, build.variant, architecture)
			if err != nil {
				return err
			}

			builds[index].toolchainBase = baseImage + "@" + digest
		}
	}

	arguments := buildArguments(toolPins, revision)

	smoke := func(build) ([]string, []string) { return nil, []string{"type=cacheonly"} }
	if err := bake(builds, arguments, platform, "smoke", smoke); err != nil {
		return err
	}

	if !pushing {
		load := func(build build) ([]string, []string) { return build.tags(registries...), nil }

		return bake(builds, arguments, platform, "image", load, "--load")
	}

	return push(builds, arguments, platform)
}

func planBuilds(line string, lines, basePins configuration) ([]build, error) {
	if _, found := lines[line]; !found {
		return nil, fmt.Errorf("invalid line %q, expected one of %s", line, strings.Join(toolkit.SortedKeys(lines), ", "))
	}

	version := lines[line]["version"]
	if !regexp.MustCompile(`^` + regexp.QuoteMeta(line) + `\.\d+$`).MatchString(version) {
		return nil, fmt.Errorf("invalid rust version %q for %s", version, line)
	}

	var builds []build
	for _, variant := range toolkit.SortedKeys(basePins) {
		image, digest := basePins[variant]["image"], basePins[variant]["digest"]
		if image == "" || !toolkit.DigestPattern.MatchString(digest) {
			return nil, fmt.Errorf("invalid %s base %q@%q", variant, image, digest)
		}

		builds = append(builds, build{
			line:    line,
			variant: variant,
			base:    image + "@" + digest,
			version: version,
			names:   resolveNames(toolkit.SortedKeys(lines), line, variant, version),
		})
	}

	return builds, nil
}

func resolveNames(lines []string, line, variant, version string) []string {
	names := aliases(lines, line, version, "-"+variant)
	if variant == defaultVariant {
		names = append(names, aliases(lines, line, version, "")...)
	}

	return names
}

func aliases(lines []string, line, version, suffix string) []string {
	major, _, _ := strings.Cut(line, ".")
	sameMajor := where(lines, func(candidate string) bool { return strings.HasPrefix(candidate, major+".") })

	names := []string{line + suffix, version + suffix}
	if slices.MaxFunc(sameMajor, toolkit.CompareKeys) == line {
		names = append(names, major+suffix)
	}

	if slices.MaxFunc(lines, toolkit.CompareKeys) == line {
		names = append(names, "latest"+suffix)
	}

	return names
}

func where(lines []string, keep func(string) bool) []string {
	return slices.DeleteFunc(slices.Clone(lines), func(line string) bool { return !keep(line) })
}

func buildArguments(toolPins configuration, revision string) map[string]string {
	arguments := map[string]string{
		"BUILD_DATE": time.Now().UTC().Format(time.RFC3339),
		"VCS_REF":    revision,
	}

	for name, pin := range toolPins {
		prefix := argumentPrefix(name)
		if pin["image"] != "" {
			arguments[prefix+"_IMAGE"] = pin["image"] + "@" + pin["digest"]

			continue
		}

		for field, value := range pin {
			if slices.Contains(architectures, field) {
				field = "sha256_" + field
			}

			arguments[prefix+"_"+strings.ToUpper(field)] = value
		}
	}

	return arguments
}

func description(build build, arguments map[string]string) string {
	versions := []string{"rust " + build.version}
	for _, tool := range tools {
		versions = append(versions, tool.name+" "+arguments[argumentPrefix(tool.name)+"_VERSION"])
	}

	for _, wheel := range wheels {
		versions = append(versions, wheel.name+" "+arguments[argumentPrefix(wheel.name)+"_VERSION"])
	}

	for _, crate := range crates {
		versions = append(versions, crate.name+" "+arguments[argumentPrefix(crate.name)+"_VERSION"])
	}

	return "Panascais Rust Continuous Integration Image (" + strings.Join(versions, ", ") + ")"
}

func argumentPrefix(name string) string {
	return strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

func (build build) key() string {
	return build.line + "-" + build.variant
}

func (build build) target() string {
	return strings.ReplaceAll(build.key(), ".", "_")
}

func (build build) system() string {
	if build.variant == "alpine" {
		return "alpine"
	}

	return "debian"
}

func (build build) tags(registries ...toolkit.Registry) []string {
	var tags []string
	for _, registry := range registries {
		for _, name := range build.names {
			tags = append(tags, registry.Image+":"+name)
		}
	}

	return tags
}

func push(builds []build, arguments map[string]string, platform string) error {
	metadataFile := filepath.Join(os.TempDir(), "ci-rust-metadata.json")
	push := func(build) ([]string, []string) { return nil, []string{toolkit.PushOutput(registries[0])} }
	if err := bake(builds, arguments, platform, "image", push, "--metadata-file", metadataFile); err != nil {
		return err
	}

	targets := make([]string, len(builds))
	for index, build := range builds {
		targets[index] = build.target()
	}

	pushed, err := toolkit.ReadBakeDigests(metadataFile, targets)
	if err != nil {
		return err
	}

	_, architecture, _ := strings.Cut(platform, "/")
	for _, build := range builds {
		if err := toolkit.WriteDigest(digestsDirectory, build.key(), architecture, pushed[build.target()]); err != nil {
			return err
		}
	}

	return nil
}

func bake(builds []build, arguments map[string]string, platform, stage string, export export, flags ...string) error {
	definition, err := bakeDefinition(builds, arguments, platform, stage, export)
	if err != nil {
		return err
	}

	return toolkit.Retry(func() *exec.Cmd {
		process := toolkit.Command("docker", slices.Concat([]string{"buildx", "bake", "--file", "-", "--progress=plain"}, flags)...)
		process.Stdin = bytes.NewReader(definition)

		return process
	})
}

func bakeDefinition(builds []build, arguments map[string]string, platform, stage string, export export) ([]byte, error) {
	targets := make(map[string]bakeTarget, len(builds))
	for _, build := range builds {
		args := maps.Clone(arguments)
		args["DESCRIPTION"] = description(build, arguments)
		args["BASE_IMAGE"] = build.base
		args["RUST_VERSION"] = build.version
		args["SYSTEM"] = build.system()
		if build.toolchainBase != "" {
			args["TOOLCHAIN_BASE"] = build.toolchainBase
		}

		tags, outputs := export(build)
		targets[build.target()] = bakeTarget{
			Args:      args,
			Context:   ".",
			Output:    outputs,
			Platforms: []string{platform},
			Tags:      tags,
			Target:    stage,
		}
	}

	return json.Marshal(bakeFile{
		Group:  map[string]bakeGroup{"default": {Targets: slices.Sorted(maps.Keys(targets))}},
		Target: targets,
	})
}
