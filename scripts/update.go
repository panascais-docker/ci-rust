package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/panascais-docker/toolkit"
	"github.com/spf13/cobra"
)

const (
	minimumLine      = "1.85"
	manifestsURL     = "https://static.rust-lang.org/manifests.txt"
	rustupURL        = "https://static.rust-lang.org/rustup"
	rustupReleaseURL = rustupURL + "/release-stable.toml"
	cratesURL        = "https://crates.io/api/v1/crates/"
	userAgent        = "ci-rust (https://github.com/panascais-docker/ci-rust)"
	dockerImage      = "docker.io/library/docker:29-cli"
)

var (
	architectures   = []string{"amd64", "arm64"}
	triples         = map[string]string{"amd64": "x86_64", "arm64": "aarch64"}
	manifestPattern = regexp.MustCompile(`/channel-rust-(\d+\.\d+)\.(\d+)\.toml$`)
	rustupPattern   = regexp.MustCompile(`(?m)^version = '(\d+\.\d+\.\d+)'$`)
	checksumPattern = regexp.MustCompile(`^([0-9a-f]{64})\s`)
	bases           = []base{
		{variant: "alpine", repository: "docker.io/library/alpine", tag: regexp.MustCompile(`^3\.\d+$`)},
		{variant: "trixie", repository: "docker.io/library/debian", tag: regexp.MustCompile(`^trixie-slim$`)},
	}
	tools = []tool{
		{name: "cargo-deny", repository: "EmbarkStudios/cargo-deny", release: regexp.MustCompile(`^(\d+\.\d+\.\d+)$`), asset: "cargo-deny-%s-%s-unknown-linux-musl.tar.gz"},
		{name: "cargo-nextest", repository: "nextest-rs/nextest", release: regexp.MustCompile(`^cargo-nextest-(\d+\.\d+\.\d+)$`), asset: "cargo-nextest-%s-%s-unknown-linux-musl.tar.gz"},
		{name: "just", repository: "casey/just", release: regexp.MustCompile(`^(\d+\.\d+\.\d+)$`), asset: "just-%s-%s-unknown-linux-musl.tar.gz"},
		{name: "sccache", repository: "mozilla/sccache", release: regexp.MustCompile(`^v(\d+\.\d+\.\d+)$`), asset: "sccache-v%s-%s-unknown-linux-musl.tar.gz"},
	}
	wheels = []wheel{
		{name: "cargo-zigbuild", project: "cargo-zigbuild"},
		{name: "zig", project: "ziglang"},
	}
	crates = []crate{
		{name: "cargo-audit"},
	}
)

type base struct {
	variant    string
	repository string
	tag        *regexp.Regexp
}

type tool struct {
	name       string
	repository string
	release    *regexp.Regexp
	asset      string
}

type githubRelease struct {
	TagName    string        `json:"tag_name"`
	Draft      bool          `json:"draft"`
	Prerelease bool          `json:"prerelease"`
	Assets     []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name   string `json:"name"`
	Digest string `json:"digest"`
}

type wheel struct {
	name    string
	project string
}

type pypiProject struct {
	Info struct {
		Version string `json:"version"`
	} `json:"info"`
	Files []pypiFile `json:"urls"`
}

type crate struct {
	name string
}

type cratesProject struct {
	Crate struct {
		MaxStableVersion string `json:"max_stable_version"`
	} `json:"crate"`
	Versions []crateVersion `json:"versions"`
}

type crateVersion struct {
	Number      string `json:"num"`
	Checksum    string `json:"checksum"`
	RustVersion string `json:"rust_version"`
	Yanked      bool   `json:"yanked"`
}

type pypiFile struct {
	Filename string `json:"filename"`
	Digests  struct {
		SHA256 string `json:"sha256"`
	} `json:"digests"`
}

func updateCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "update",
		Short: `Pin the newest base images, Rust patch per line and tools, printing the changed lines as a JSON array`,
		Args:  cobra.NoArgs,
		RunE:  func(command *cobra.Command, _ []string) error { return update(command.Context()) },
	}
}

func update(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	basesBefore, err := toolkit.ReadConfiguration[toolkit.Configuration](basesFile)
	if err != nil {
		return err
	}

	linesBefore, err := toolkit.ReadConfiguration[toolkit.Configuration](linesFile)
	if err != nil {
		return err
	}

	toolPinsBefore, err := toolkit.ReadConfiguration[toolkit.Configuration](toolsFile)
	if err != nil {
		return err
	}

	manifests, err := fetch(ctx, manifestsURL, nil)
	if err != nil {
		return err
	}

	lines := resolveLines(string(manifests))

	basePins, err := resolveBases(ctx, basesBefore)
	if err != nil {
		return err
	}

	toolPins, err := resolveTools(ctx, toolPinsBefore)
	if err != nil {
		return err
	}

	if lines.equal(linesBefore) && basePins.equal(basesBefore) && toolPins.equal(toolPinsBefore) {
		fmt.Println("[]")

		return nil
	}

	for path, value := range map[string]configuration{basesFile: basePins, linesFile: lines, toolsFile: toolPins} {
		if err := toolkit.WriteConfiguration(path, value); err != nil {
			return err
		}
	}

	changed := changedLines(lines, linesBefore)
	if !basePins.equal(basesBefore) || !toolPins.equal(toolPinsBefore) {
		changed = toolkit.SortedKeys(lines)
	}

	encoded, err := json.Marshal(changed)
	if err != nil {
		return err
	}

	fmt.Println(string(encoded))

	return nil
}

func changedLines(lines, linesBefore configuration) []string {
	changed := []string{}
	for _, line := range toolkit.SortedKeys(lines) {
		if lines.changed(linesBefore, line) {
			changed = append(changed, line)
		}
	}

	return changed
}

func resolveLines(manifests string) configuration {
	patches := map[string]int{}
	for manifest := range strings.FieldsSeq(manifests) {
		match := manifestPattern.FindStringSubmatch(manifest)
		if match == nil || toolkit.CompareKeys(match[1], minimumLine) < 0 {
			continue
		}

		patch, _ := strconv.Atoi(match[2])
		if current, found := patches[match[1]]; !found || current < patch {
			patches[match[1]] = patch
		}
	}

	lines := configuration{}
	for line, patch := range patches {
		lines.set(line, "version", line+"."+strconv.Itoa(patch))
	}

	return lines
}

func resolveBases(ctx context.Context, basesBefore configuration) (configuration, error) {
	pins := configuration{}
	for _, base := range bases {
		names, err := upstreamTags(ctx, base.repository)
		if err != nil {
			return nil, err
		}

		matching := slices.DeleteFunc(names, func(tag string) bool { return !base.tag.MatchString(tag) })
		if len(matching) == 0 {
			return nil, fmt.Errorf("no %s tag in %s matches %s", base.variant, base.repository, base.tag)
		}

		image := base.repository + ":" + slices.MaxFunc(matching, toolkit.CompareKeys)
		before := basesBefore[base.variant]

		pinned := ""
		if before["image"] == image {
			pinned = before["digest"]
		}

		digest, err := fetchDigest(ctx, image, pinned)
		if err != nil {
			return nil, err
		}

		if digest == "" {
			image, digest = before["image"], before["digest"]
		}

		if digest == "" {
			return nil, fmt.Errorf("%s has no image for every architecture", image)
		}

		pins.set(base.variant, "image", image)
		pins.set(base.variant, "digest", digest)
	}

	return pins, nil
}

func fetchDigest(ctx context.Context, image, pinned string) (string, error) {
	head, err := crane.Head(image, registryOptions(ctx)...)
	if toolkit.Missing(err) {
		return "", nil
	}

	if err != nil || head.Digest.String() == pinned {
		return pinned, err
	}

	repository, _, _ := strings.Cut(image, ":")

	manifest, err := crane.Manifest(repository+"@"+head.Digest.String(), registryOptions(ctx)...)
	if err != nil {
		return "", err
	}

	index, err := v1.ParseIndexManifest(bytes.NewReader(manifest))
	if err != nil {
		return "", err
	}

	for _, architecture := range architectures {
		if !slices.ContainsFunc(index.Manifests, func(entry v1.Descriptor) bool {
			return entry.Platform != nil && entry.Platform.Architecture == architecture
		}) {
			return "", nil
		}
	}

	return head.Digest.String(), nil
}

func upstreamTags(ctx context.Context, repository string) ([]string, error) {
	return crane.ListTags(strings.TrimPrefix(repository, "docker.io/"), append(registryOptions(ctx), func(options *crane.Options) {
		options.Name = append(options.Name, name.WithDefaultRegistry("registry-1.docker.io"))
	})...)
}

func registryOptions(ctx context.Context) []crane.Option {
	return []crane.Option{crane.WithContext(ctx), func(options *crane.Options) {
		options.Remote = append(options.Remote, remote.WithPageSize(1_000_000))
	}}
}

func resolveTools(ctx context.Context, toolPinsBefore configuration) (configuration, error) {
	pins := configuration{}
	for _, tool := range tools {
		content, err := fetch(ctx, "https://api.github.com/repos/"+tool.repository+"/releases", githubHeaders())
		if err != nil {
			return nil, err
		}

		var releases []githubRelease
		if err := json.Unmarshal(content, &releases); err != nil {
			return nil, fmt.Errorf("parsing %s releases: %w", tool.repository, err)
		}

		pin, err := tool.pin(releases)
		if err != nil {
			return nil, err
		}

		pins[tool.name] = pin
	}

	for _, wheel := range wheels {
		content, err := fetch(ctx, "https://pypi.org/pypi/"+wheel.project+"/json", nil)
		if err != nil {
			return nil, err
		}

		var project pypiProject
		if err := json.Unmarshal(content, &project); err != nil {
			return nil, fmt.Errorf("parsing %s project: %w", wheel.project, err)
		}

		pin, err := wheel.pin(project)
		if err != nil {
			return nil, err
		}

		pins[wheel.name] = pin
	}

	for _, crate := range crates {
		content, err := fetch(ctx, cratesURL+crate.name, map[string]string{"User-Agent": userAgent})
		if err != nil {
			return nil, err
		}

		var project cratesProject
		if err := json.Unmarshal(content, &project); err != nil {
			return nil, fmt.Errorf("parsing %s crate: %w", crate.name, err)
		}

		pin, err := crate.pin(project)
		if err != nil {
			return nil, err
		}

		pins[crate.name] = pin
	}

	release, err := fetch(ctx, rustupReleaseURL, nil)
	if err != nil {
		return nil, err
	}

	match := rustupPattern.FindSubmatch(release)
	if match == nil {
		return nil, fmt.Errorf("no rustup version in %s", rustupReleaseURL)
	}

	for _, libc := range []string{"gnu", "musl"} {
		rustup, err := resolveRustup(ctx, string(match[1]), libc)
		if err != nil {
			return nil, err
		}

		pins["rustup-"+libc] = rustup
	}

	pinned := ""
	if toolPinsBefore["docker"]["image"] == dockerImage {
		pinned = toolPinsBefore["docker"]["digest"]
	}

	digest, err := fetchDigest(ctx, dockerImage, pinned)
	if err != nil {
		return nil, err
	}

	if digest = cmp.Or(digest, pinned); digest == "" {
		return nil, fmt.Errorf("%s has no image for every architecture", dockerImage)
	}

	pins.set("docker", "image", dockerImage)
	pins.set("docker", "digest", digest)

	return pins, nil
}

func (tool tool) pin(releases []githubRelease) (map[string]string, error) {
	for _, release := range releases {
		match := tool.release.FindStringSubmatch(release.TagName)
		if match == nil || release.Draft || release.Prerelease {
			continue
		}

		pin := map[string]string{"version": match[1]}
		for _, architecture := range architectures {
			asset := fmt.Sprintf(tool.asset, match[1], triples[architecture])
			index := slices.IndexFunc(release.Assets, func(candidate githubAsset) bool { return candidate.Name == asset })
			if index < 0 || !toolkit.DigestPattern.MatchString(release.Assets[index].Digest) {
				return nil, fmt.Errorf("%s %s has no %s with a sha256 digest", tool.name, match[1], asset)
			}

			pin[architecture] = release.Assets[index].Digest
		}

		return pin, nil
	}

	return nil, fmt.Errorf("no %s release found in %s", tool.name, tool.repository)
}

// The manylinux wheels hold static binaries, so they run on musl as well.
func (wheel wheel) pin(project pypiProject) (map[string]string, error) {
	pin := map[string]string{"version": project.Info.Version}
	for _, architecture := range architectures {
		index := slices.IndexFunc(project.Files, func(file pypiFile) bool {
			return strings.Contains(file.Filename, "manylinux") && strings.HasSuffix(file.Filename, "_"+triples[architecture]+".whl")
		})
		if index < 0 || !toolkit.DigestPattern.MatchString("sha256:"+project.Files[index].Digests.SHA256) {
			return nil, fmt.Errorf("%s %s has no manylinux %s wheel with a sha256 digest", wheel.project, project.Info.Version, triples[architecture])
		}

		pin[architecture] = "sha256:" + project.Files[index].Digests.SHA256
	}

	return pin, nil
}

func (crate crate) pin(project cratesProject) (map[string]string, error) {
	version := project.Crate.MaxStableVersion
	index := slices.IndexFunc(project.Versions, func(candidate crateVersion) bool { return candidate.Number == version && !candidate.Yanked })
	if index < 0 || !toolkit.DigestPattern.MatchString("sha256:"+project.Versions[index].Checksum) {
		return nil, fmt.Errorf("%s %q has no unyanked release with a sha256 checksum", crate.name, version)
	}

	rust := project.Versions[index].RustVersion
	if rust == "" {
		return nil, fmt.Errorf("%s %s states no rust version", crate.name, version)
	}

	return map[string]string{"version": version, "sha256": "sha256:" + project.Versions[index].Checksum, "rust": rust}, nil
}

func resolveRustup(ctx context.Context, version, libc string) (map[string]string, error) {
	pin := map[string]string{"version": version}
	for _, architecture := range architectures {
		url := rustupURL + "/archive/" + version + "/" + triples[architecture] + "-unknown-linux-" + libc + "/rustup-init.sha256"

		checksum, err := fetch(ctx, url, nil)
		if err != nil {
			return nil, err
		}

		hash := checksumPattern.FindSubmatch(checksum)
		if hash == nil {
			return nil, fmt.Errorf("no sha256 in %s", url)
		}

		pin[architecture] = "sha256:" + string(hash[1])
	}

	return pin, nil
}

func githubHeaders() map[string]string {
	headers := map[string]string{"Accept": "application/vnd.github+json"}
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		headers["Authorization"] = "Bearer " + token
	}

	return headers
}

func fetch(ctx context.Context, url string, headers map[string]string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	for key, value := range headers {
		request.Header.Set(key, value)
	}

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()

	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching %s: %s", url, response.Status)
	}

	return io.ReadAll(response.Body)
}
