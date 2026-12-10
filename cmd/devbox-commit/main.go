/*
Copyright 2026 scclabs.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Command devbox-commit freezes a DevBox root disk into an image.
//
// It runs in an unprivileged build pod with the root disk PVC (or a snapshot
// clone of it) mounted read-only. It reads the pinned base image manifest and
// config over HTTPS, scans upper/ into one increment layer, and appends that
// layer to the base manifest in the destination repository. Nothing from the
// base image's layers is downloaded.
//
// The result is written to the termination log so the operator can read it
// without another round trip to the registry.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/scclabs/devbox/internal/commit"
	"github.com/scclabs/devbox/internal/ext4"
	"github.com/scclabs/devbox/internal/initroot"
	"github.com/scclabs/devbox/internal/netutil"
	"github.com/scclabs/devbox/internal/policy"
)

const (
	// defaultResultFile is where a Job's pod termination message is read from.
	defaultResultFile = "/dev/termination-log"
	// diskImageFile is the loop-backed ext4 root disk filename on shared storage.
	diskImageFile = "disk.img"
	// maxExt4JSONBytes caps metadata JSON files read out of an ext4 disk.img.
	maxExt4JSONBytes = 1 << 20
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

type cliOptions struct {
	rootDisk                  string
	upperDir                  string
	baseImage                 string
	baseDigest                string
	repository                string
	tags                      string
	arch                      string
	compression               string
	excludes                  string
	cleanCache                bool
	scratchDir                string
	username                  string
	password                  string
	passwordFile              string
	plainHTTP                 bool
	allowInsecureCreds        bool
	allowedInternalRegistries string
	requireExplicitBase       bool
	author                    string
	comment                   string
	envPairs                  string
	workingDir                string
	cmdLine                   string
	resultFile                string
	dryRun                    bool
	chunkSize                 int64
}

func parseCLI(args []string, stderr io.Writer) (*cliOptions, error) {
	flags := flag.NewFlagSet("devbox-commit", flag.ContinueOnError)
	flags.SetOutput(stderr)

	opts := &cliOptions{}
	flags.StringVar(&opts.rootDisk, "rootdisk", initroot.DefaultRootDisk,
		"Mount point of the root disk PVC; upper/ and .meta/ (or disk.img) are read from here.")
	flags.StringVar(&opts.upperDir, "upper", "",
		"Scan this directory instead of <rootdisk>/upper; used for a snapshot clone.")
	flags.StringVar(&opts.baseImage, "base-image", "",
		"Base image reference; defaults to the one recorded in .meta/base-image.json.")
	flags.StringVar(&opts.baseDigest, "base-digest", "",
		"Base image digest; defaults to the one recorded in .meta/base-image.json.")
	flags.StringVar(&opts.repository, "repository", "",
		"Destination repository without a tag, for example registry.example.com/library/devbox.")
	flags.StringVar(&opts.tags, "tags", "",
		"Comma separated tags to push.")
	flags.StringVar(&opts.arch, "arch", runtime.GOARCH,
		"Target image CPU architecture when resolving a multi-platform base image (defaults to runtime.GOARCH).")
	flags.StringVar(&opts.compression, "compression", commit.CompressionZstd,
		"Layer compression: zstd, zstd:chunked, or gzip. A docker base image accepts gzip only.")
	flags.StringVar(&opts.excludes, "exclude", "",
		"Extra globs to skip, relative to the layer root: a JSON string array, or a comma separated list.")
	flags.BoolVar(&opts.cleanCache, "clean-package-cache", true,
		"Strip apt archives and pip, uv and npm caches from the layer.")
	flags.StringVar(&opts.scratchDir, "scratch-dir", os.Getenv("TMPDIR"),
		"Directory for the staged layer blob; defaults to the system temp dir.")
	flags.StringVar(&opts.username, "username", os.Getenv("DEVBOX_REGISTRY_USERNAME"),
		"Registry username; falls back to the image pull secret keychain.")
	flags.StringVar(&opts.password, "password", os.Getenv("DEVBOX_REGISTRY_PASSWORD"),
		"Registry password or bearer token; prefer --password-file or the environment.")
	flags.StringVar(&opts.passwordFile, "password-file", "",
		"Read the registry password or token from this file. A mounted secret avoids a password on the command line.")
	flags.BoolVar(&opts.plainHTTP, "plain-http", false,
		"Talk to the registry over plain HTTP; for a local test registry.")
	flags.BoolVar(&opts.allowInsecureCreds, "allow-insecure-credentials", false,
		"Allow sending registry credentials over plain HTTP to non-loopback hosts.")
	flags.StringVar(&opts.allowedInternalRegistries, "allowed-internal-registries", "",
		"Comma-separated internal registry host patterns explicitly permitted to resolve to private/cluster IPs.")
	flags.BoolVar(&opts.requireExplicitBase, "require-explicit-base", false,
		"Require explicit --base-image and --base-digest instead of reading .meta/base-image.json.")
	flags.StringVar(&opts.author, "author", "", "Set the image config author.")
	flags.StringVar(&opts.comment, "comment", "", "Set the commit message recorded in the image history.")
	flags.StringVar(&opts.envPairs, "env", "",
		"NAME=VALUE entries to set in the image config: a JSON string array, or a comma separated list.")
	flags.StringVar(&opts.workingDir, "working-dir", "", "Replace the image config working directory.")
	flags.StringVar(&opts.cmdLine, "cmd", "",
		`Replace the image config CMD; a JSON string array (e.g. ["/bin/bash","-l"]), `+
			"or a shell quoted string parsed like a Dockerfile CMD.")
	flags.StringVar(&opts.resultFile, "result-file", defaultResultFile,
		"Write the JSON result here; the kubelet surfaces it as the pod termination message.")
	flags.BoolVar(&opts.dryRun, "dry-run", false,
		"Stage the layer and report it without pushing anything.")
	flags.Int64Var(&opts.chunkSize, "upload-chunk-size", commit.ChunkSize,
		"Bytes per registry upload request. The layer is sent in chunks this size and "+
			"resumed from the last acknowledged byte when one fails, so a proxy timeout "+
			"costs one chunk instead of the whole layer. 0 sends it in one request.")

	if err := flags.Parse(args); err != nil {
		return opts, err
	}
	return opts, nil
}

// run parses the command line, performs the commit and reports it. It is
// separate from main so the logic is testable and the exit code is explicit.
func run(args []string, stdout, stderr *os.File) int {
	var logMu sync.Mutex
	logf := func(msg string, kv ...any) {
		fields := make([]string, 0, len(kv)/2)
		for i := 0; i+1 < len(kv); i += 2 {
			fields = append(fields, fmt.Sprintf("%v=%v", kv[i], kv[i+1]))
		}
		line := msg
		if len(fields) > 0 {
			line += " " + strings.Join(fields, " ")
		}
		logMu.Lock()
		_, _ = fmt.Fprintf(stderr, "devbox-commit: %s\n", line)
		logMu.Unlock()
	}

	opts, err := parseCLI(args, stderr)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			writeResult(stderr, opts.resultFile, map[string]any{"error": err.Error()})
		}
		return 2
	}

	fail := func(code int, logMsg, errMsg string) int {
		logf(logMsg, "err", errMsg)
		writeResult(stderr, opts.resultFile, map[string]any{"error": errMsg})
		return code
	}

	input, closeInput, err := openCommitInput(opts.rootDisk, opts.upperDir, logf)
	if err != nil {
		return fail(1, "Could not open the root disk", err.Error())
	}
	defer closeInput()

	if opts.requireExplicitBase &&
		(strings.TrimSpace(opts.baseImage) == "" || strings.TrimSpace(opts.baseDigest) == "") {
		return fail(2, "Startup failed",
			"explicit --base-image and --base-digest are required when --require-explicit-base is set")
	}
	if err := resolveBaseMeta(input.meta, input.metaErr, &opts.baseImage, &opts.baseDigest); err != nil {
		return fail(1, "Could not determine the base image", err.Error())
	}
	if opts.repository == "" {
		return fail(2, "Startup failed", "a destination repository is required")
	}
	destinationTags := splitList(opts.tags)
	if len(destinationTags) == 0 {
		return fail(2, "Startup failed", "at least one destination tag is required")
	}
	arch := strings.TrimSpace(opts.arch)
	if arch == "" || policy.HasWhitespaceOrControl(arch) {
		return fail(2, "Startup failed", fmt.Sprintf("invalid --arch %q", opts.arch))
	}
	if opts.chunkSize < 0 {
		return fail(2, "Startup failed", fmt.Sprintf("invalid --upload-chunk-size %d: must be >= 0", opts.chunkSize))
	}

	if input.opaqueErr != nil {
		// The snapshot is an optimisation for the common case; an unreadable one
		// must not fail a commit that would otherwise be correct.
		logf("Could not read the opaque directory snapshot", "err", input.opaqueErr.Error())
	}
	if len(input.opaque) > 0 {
		logf("Read opaque directories", "count", len(input.opaque))
	}

	changes, err := buildChanges(opts.author, opts.comment, opts.envPairs, opts.workingDir, opts.cmdLine)
	if err != nil {
		return fail(2, "Startup failed", err.Error())
	}
	excludePaths, err := parseList(opts.excludes)
	if err != nil {
		return fail(2, "Startup failed", "invalid --exclude: "+err.Error())
	}

	secrets, err := readPassword(opts.password, opts.passwordFile)
	if err != nil {
		return fail(2, "Could not read the registry password", err.Error())
	}

	regCfg, err := configureRegistryClientsWithAllowed(
		opts.baseImage, opts.repository, opts.username, secrets,
		opts.plainHTTP, opts.allowInsecureCreds, splitList(opts.allowedInternalRegistries),
	)
	if err != nil {
		return fail(2, "Could not configure the registry client", err.Error())
	}

	var uploader commit.BlobUploader
	if opts.chunkSize > 0 {
		uploader = &commit.RegistryUploader{
			ChunkSize:   opts.chunkSize,
			Auth:        regCfg.destAuth,
			Transport:   regCfg.destTransport,
			NameOptions: regCfg.destNameOptions,
			Logf:        func(msg string, kv ...any) { logf(msg, kv...) },
		}
	}

	request := commit.PushRequest{
		BaseReference:     opts.baseImage,
		BaseDigest:        opts.baseDigest,
		Repository:        opts.repository,
		Tags:              destinationTags,
		Platform:          &v1.Platform{OS: "linux", Architecture: arch},
		UpperDir:          input.upperDir,
		Source:            input.source,
		OpaqueDirs:        input.opaque,
		ExcludePaths:      excludePaths,
		CleanPackageCache: opts.cleanCache,
		Compression:       opts.compression,
		Changes:           changes,
		ScratchDir:        opts.scratchDir,
		DryRun:            opts.dryRun,
		Options:           regCfg.destOptions,
		BaseOptions:       regCfg.baseOptions,
		BaseTransport:     regCfg.baseTransport,
		NameOptions:       regCfg.destNameOptions,
		BaseNameOptions:   regCfg.baseNameOptions,
		Uploader:          uploader,
	}

	logf("Starting commit", "base", opts.baseImage, "digest", opts.baseDigest,
		"repository", opts.repository, "tags", strings.Join(destinationTags, ","), "arch", arch)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	result, err := commit.Push(ctx, request)
	if err != nil {
		return fail(1, "Commit failed", err.Error())
	}

	logf("Commit succeeded",
		"manifest", result.ManifestDigest.String(),
		"layer-size", result.LayerSize,
		"files", result.Stats.Files,
		"whiteouts", result.Stats.Whiteouts,
		"opaque-dirs", result.Stats.OpaqueDirs,
		"hardlinks", result.Stats.Hardlinks,
		"skipped", result.Stats.Skipped)

	summary := map[string]any{
		"baseDigest":     result.BaseDigest,
		"manifestDigest": result.ManifestDigest.String(),
		"configDigest":   result.ConfigDigest.String(),
		"diffID":         result.DiffID.String(),
		"layerSize":      result.LayerSize,
		"images":         result.Images,
		"stats":          result.Stats,
	}
	writeResult(stderr, opts.resultFile, summary)
	printSummary(stdout, result)
	return 0
}

type registryClientConfig struct {
	destOptions     []remote.Option
	baseOptions     []remote.Option
	destAuth        authn.Authenticator
	destTransport   http.RoundTripper
	baseTransport   http.RoundTripper
	destNameOptions []name.Option
	baseNameOptions []name.Option
}

func configureRegistryClients(
	baseImage, repository, username, password string,
	plainHTTP, allowInsecureCreds bool,
) (*registryClientConfig, error) {
	return configureRegistryClientsWithAllowed(
		baseImage, repository, username, password, plainHTTP, allowInsecureCreds, nil,
	)
}

func configureRegistryClientsWithAllowed(
	baseImage, repository, username, password string,
	plainHTTP, allowInsecureCreds bool,
	allowedInternal []string,
) (*registryClientConfig, error) {
	destNameOpts := nameOptions(plainHTTP)
	destRepo, err := name.NewRepository(repository, destNameOpts...)
	if err != nil {
		return nil, fmt.Errorf("parse destination repository %q: %w", repository, err)
	}
	baseRef, err := name.ParseReference(baseImage)
	if err != nil {
		return nil, fmt.Errorf("parse base image %q: %w", baseImage, err)
	}

	destHost := destRepo.RegistryStr()
	baseHost := baseRef.Context().RegistryStr()
	sameRegistry := policy.NormalizeRegistry(baseHost) == policy.NormalizeRegistry(destHost)
	basePlainHTTP := plainHTTP && sameRegistry
	baseNameOpts := []name.Option{}
	if basePlainHTTP {
		baseNameOpts = nameOptions(true)
		baseRef, err = name.ParseReference(baseImage, baseNameOpts...)
		if err != nil {
			return nil, fmt.Errorf("parse base image %q: %w", baseImage, err)
		}
	}

	destAuth, err := registryAuthenticator(username, password, repository, plainHTTP)
	if err != nil {
		return nil, err
	}
	destTransport := safeRegistryTransportWithAllowed(destHost, plainHTTP, allowedInternal)
	destOpts, err := registryOptions(
		username, password,
		commit.NewNonHeadCappedTransport(destTransport, commit.MaxRegistryMetadataBytes),
	)
	if err != nil {
		return nil, err
	}

	var (
		baseOpts      []remote.Option
		baseTransport http.RoundTripper
	)
	if sameRegistry {
		baseTransport = destTransport
		if !strings.EqualFold(baseHost, destHost) {
			baseTransport = safeRegistryTransportWithAllowed(baseHost, basePlainHTTP, allowedInternal)
		}
		baseOpts, err = registryOptions(username, password, nil)
		if err != nil {
			return nil, err
		}
	} else {
		// Isolate base registry reads from destination push credentials and
		// destination --plain-http so pulling an upstream HTTPS base image
		// (e.g. ubuntu:24.04) while pushing to a plain-HTTP in-cluster registry
		// still uses HTTPS and never sends destination credentials upstream.
		baseTransport = safeRegistryTransportWithAllowed(baseHost, false, allowedInternal)
		if _, err := authn.DefaultKeychain.Resolve(baseRef.Context()); err != nil {
			return nil, fmt.Errorf("resolve base registry credentials for %q: %w", baseHost, err)
		}
		baseOpts = []remote.Option{
			remote.WithAuthFromKeychain(authn.DefaultKeychain),
		}
	}

	if plainHTTP && !allowInsecureCreds {
		if err := checkPlainHTTPCredentials(destHost, destAuth); err != nil {
			return nil, err
		}
	}

	return &registryClientConfig{
		destOptions:     destOpts,
		baseOptions:     baseOpts,
		destAuth:        destAuth,
		destTransport:   destTransport,
		baseTransport:   baseTransport,
		destNameOptions: destNameOpts,
		baseNameOptions: baseNameOpts,
	}, nil
}

func safeRegistryTransport(registryHost string, plainHTTP bool) http.RoundTripper {
	return safeRegistryTransportWithAllowed(registryHost, plainHTTP, nil)
}

func safeRegistryTransportWithAllowed(registryHost string, plainHTTP bool, allowedInternal []string) http.RoundTripper {
	// Never trust an untrusted user-supplied destination/base host as an internal
	// SSRF exemption in cluster HTTPS mode; only operator-configured
	// --allowed-internal-registries may resolve to private/cluster IPs.
	// Standalone CLI --plain-http mode without an explicit allowlist retains
	// scoped access to the explicitly specified local registry host.
	allowed := allowedInternal
	if plainHTTP && len(allowed) == 0 && registryHost != "" {
		allowed = []string{registryHost}
	}
	return netutil.NewSafeRoundTripper(netutil.SafeTransportOptions{
		AllowedHosts:  allowed,
		AllowLoopback: false,
		RequireHTTPS:  !plainHTTP,
	})
}

func checkPlainHTTPCredentials(host string, auth authn.Authenticator) error {
	if netutil.IsLoopbackHost(host) {
		return nil
	}
	hasCreds, err := hasAuthCredentials(auth)
	if err != nil {
		return fmt.Errorf("inspect credentials for %q: %w", host, err)
	}
	if hasCreds {
		return fmt.Errorf(
			"refusing to send registry credentials over plain HTTP to non-loopback host %q; "+
				"use HTTPS or pass --allow-insecure-credentials",
			host,
		)
	}
	return nil
}

func hasAuthCredentials(auth authn.Authenticator) (bool, error) {
	if auth == nil || auth == authn.Anonymous {
		return false, nil
	}
	cfg, err := auth.Authorization()
	if err != nil {
		return false, err
	}
	if cfg == nil {
		return false, nil
	}
	return cfg.Username != "" || cfg.Password != "" || cfg.Auth != "" ||
		cfg.IdentityToken != "" || cfg.RegistryToken != "", nil
}

type commitInput struct {
	upperDir  string
	source    commit.Source
	meta      *initroot.BaseImageMeta
	metaErr   error
	opaque    []string
	opaqueErr error
}

// openCommitInput picks either the mounted directory tree (<rootdisk>/upper)
// or, when that is absent and <rootdisk>/disk.img exists, a read-only userspace
// ext4 parser over disk.img so unprivileged build pods need no loop device.
func openCommitInput(rootDisk, upperDir string, logf func(string, ...any)) (*commitInput, func(), error) {
	noop := func() {}
	if upperDir != "" {
		if info, err := os.Lstat(upperDir); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return nil, noop, fmt.Errorf("upper dir %s must not be a symlink", upperDir)
		}
	} else {
		defaultUpper := filepath.Join(rootDisk, initroot.UpperDir)
		upperInfo, err := os.Lstat(defaultUpper)
		switch {
		case err == nil:
			if upperInfo.Mode()&os.ModeSymlink != 0 {
				return nil, noop, fmt.Errorf("upper dir %s must not be a symlink", defaultUpper)
			}
		case errors.Is(err, fs.ErrNotExist):
			diskPath := filepath.Join(rootDisk, diskImageFile)
			diskInfo, diskErr := os.Lstat(diskPath)
			switch {
			case diskErr == nil:
				if diskInfo.Mode()&os.ModeSymlink != 0 {
					return nil, noop, fmt.Errorf("disk image %s must not be a symlink", diskPath)
				}
				if !diskInfo.Mode().IsRegular() {
					return nil, noop, fmt.Errorf("disk image %s is not a regular file", diskPath)
				}
				return openExt4CommitInput(diskPath, logf)
			case !errors.Is(diskErr, fs.ErrNotExist):
				return nil, noop, fmt.Errorf("stat %s: %w", diskPath, diskErr)
			}
		default:
			return nil, noop, fmt.Errorf("stat %s: %w", defaultUpper, err)
		}
		upperDir = defaultUpper
	}

	meta, metaErr := initroot.ReadBaseImageMeta(rootDisk)
	var opaque []string
	var opaqueErr error
	if meta == nil || meta.XattrNamespace != "user" {
		opaque, opaqueErr = initroot.ReadOpaqueIndex(rootDisk)
		if errors.Is(opaqueErr, fs.ErrNotExist) {
			opaqueErr = nil
		}
	}
	return &commitInput{
		upperDir:  upperDir,
		meta:      meta,
		metaErr:   metaErr,
		opaque:    opaque,
		opaqueErr: opaqueErr,
	}, noop, nil
}

func openExt4CommitInput(diskPath string, logf func(string, ...any)) (*commitInput, func(), error) {
	noop := func() {}
	img, err := ext4.OpenFile(diskPath)
	if err != nil {
		return nil, noop, fmt.Errorf("open %s: %w", diskPath, err)
	}
	if logf != nil {
		logf("Opened ext4 root disk image",
			"path", diskPath,
			"needs-recovery", img.NeedsRecovery(),
			"replayed", img.Replayed())
		for _, w := range img.Warnings() {
			logf("ext4 image warning", "path", diskPath, "warning", w)
		}
	}
	meta, metaErr := readExt4BaseImageMeta(img)
	var opaque []string
	var opaqueErr error
	if meta == nil || meta.XattrNamespace != "user" {
		opaque, opaqueErr = readExt4OpaqueIndex(img)
	}
	return &commitInput{
		source:    &commit.Ext4Source{Img: img, Root: initroot.UpperDir},
		meta:      meta,
		metaErr:   metaErr,
		opaque:    opaque,
		opaqueErr: opaqueErr,
	}, func() { _ = img.Close() }, nil
}

func readExt4BaseImageMeta(img *ext4.Image) (*initroot.BaseImageMeta, error) {
	var meta initroot.BaseImageMeta
	rel := path.Join(initroot.MetaDir, initroot.BaseImageFile)
	if err := readExt4JSON(img, rel, &meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

func readExt4OpaqueIndex(img *ext4.Image) ([]string, error) {
	var dirs []string
	rel := path.Join(initroot.MetaDir, initroot.OpaqueIndexFile)
	err := readExt4JSON(img, rel, &dirs)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return dirs, nil
}

func readExt4JSON(img *ext4.Image, rel string, out any) error {
	ino, err := img.Lookup(rel)
	if err != nil {
		return err
	}
	sr, err := img.OpenSection(ino)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(sr, maxExt4JSONBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxExt4JSONBytes {
		return fmt.Errorf("%s exceeds maximum allowed size of %d bytes", rel, maxExt4JSONBytes)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("parse %s: %w", rel, err)
	}
	return nil
}

// resolveBaseMeta resolves the base image reference and digest. Explicit CLI
// flags (passed by the trusted operator from DevBox status) take precedence
// over .meta/base-image.json on disk so tampering with the root disk cannot
// redirect the commit onto an arbitrary private base image. The on-disk pin is
// only consulted to fill values that were not provided by flags.
func resolveBaseMeta(meta *initroot.BaseImageMeta, err error, image, digest *string) error {
	explicitImage := *image != ""
	explicitDigest := *digest != ""
	if explicitImage && explicitDigest {
		return nil
	}
	switch {
	case err == nil && meta != nil:
		if !explicitImage && meta.ImageRef != "" {
			*image = meta.ImageRef
		}
		// Only inherit the on-disk digest when it matches the chosen image
		// (or when no explicit --base-image flag was supplied), so a tampered
		// .meta/base-image.json cannot override an explicit --base-image.
		if !explicitDigest && meta.ImageDigest != "" && (!explicitImage || meta.ImageRef == *image) {
			*digest = meta.ImageDigest
		}
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		// A corrupt pin is worth reporting but not fatal when explicit flags
		// already describe a usable base.
		if *image == "" {
			return fmt.Errorf("read base image pin: %w", err)
		}
	}
	if *image == "" {
		return fmt.Errorf("no base image reference in .meta/%s and none given by flag", initroot.BaseImageFile)
	}
	return nil
}

// buildChanges assembles the config overlay from the CLI.
func buildChanges(author, comment, envPairs, workingDir, cmdLine string) (commit.Changes, error) {
	if workingDir != "" && !policy.IsCleanAbsPath(workingDir) {
		return commit.Changes{}, fmt.Errorf("invalid --working-dir %q: must be a clean absolute path", workingDir)
	}
	changes := commit.Changes{Author: author, Comment: comment, WorkingDir: workingDir}
	pairs, err := parseList(envPairs)
	if err != nil {
		return changes, fmt.Errorf("invalid --env: %w", err)
	}
	for _, pair := range pairs {
		key, value, ok := strings.Cut(pair, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			return changes, fmt.Errorf("invalid env entry %q, want NAME=VALUE", pair)
		}
		if policy.HasWhitespaceOrControl(key) {
			return changes, fmt.Errorf("invalid env key %q: must not contain whitespace or control characters", key)
		}
		if policy.IsReservedCommitEnvKey(key) {
			return changes, fmt.Errorf("reserved environment variable %q cannot be set via commit changes", key)
		}
		changes.Env = append(changes.Env, commit.EnvVar{Name: key, Value: value})
	}
	if cmdLine != "" {
		argv, err := splitCommand(cmdLine)
		if err != nil {
			return changes, err
		}
		changes.Cmd = argv
	}
	return changes, nil
}

// splitCommand parses a CMD the way a Dockerfile does: a quoted string becomes
// shell words, an unquoted one stays a single argument so that
// "sleep infinity" is not confused with a program name containing a space.
func splitCommand(line string) ([]string, error) {
	line = strings.TrimSpace(line)
	if line == "" {
		return nil, nil
	}
	if strings.HasPrefix(line, "[") {
		var argv []string
		if err := json.Unmarshal([]byte(line), &argv); err != nil {
			return nil, fmt.Errorf("parse CMD as a JSON array: %w", err)
		}
		if len(argv) == 0 {
			return nil, fmt.Errorf("CMD array is empty")
		}
		return argv, nil
	}
	if strings.ContainsAny(line, "\"'") {
		argv, err := splitQuoted(line)
		if err != nil {
			return nil, err
		}
		return argv, nil
	}
	argv := []string{line}
	return argv, nil
}

// splitQuoted splits on spaces while honouring single and double quotes.
func splitQuoted(line string) ([]string, error) {
	var (
		argv    []string
		current strings.Builder
		quote   rune
		opened  bool
	)
	for _, r := range line {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
				continue
			}
			current.WriteRune(r)
		case r == '\'' || r == '"':
			quote = r
			opened = true
		case r == ' ' || r == '\t':
			if current.Len() > 0 || opened {
				argv = append(argv, current.String())
				current.Reset()
				opened = false
			}
		default:
			current.WriteRune(r)
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote in CMD %q", line)
	}
	if current.Len() > 0 || opened {
		argv = append(argv, current.String())
	}
	if len(argv) == 0 {
		return nil, fmt.Errorf("CMD %q contains no arguments", line)
	}
	return argv, nil
}

// readPassword loads the registry password from the file when one is given, so
// a mounted secret never appears in the process list.
func readPassword(inline, file string) (string, error) {
	if file == "" {
		return inline, nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(data), "\r\n"), nil
}

// nameOptions configures reference parsing. Loopback hosts already default to
// http, so the flag only matters for a plain registry on a real hostname.
func nameOptions(plainHTTP bool) []name.Option {
	if plainHTTP {
		return []name.Option{name.Insecure}
	}
	return nil
}

// registryAuthenticator returns the credential the chunked uploader uses.
//
// It mirrors registryOptions so explicit basic credentials, password/token-only
// bearer credentials, and default keychain lookups behave consistently.
func registryAuthenticator(username, password, repository string, plainHTTP bool) (authn.Authenticator, error) {
	switch {
	case username != "" && password != "":
		return &authn.Basic{Username: username, Password: password}, nil
	case username != "":
		return nil, fmt.Errorf("a username was given without a password")
	case password != "":
		return &authn.Bearer{Token: password}, nil
	default:
		repo, err := name.NewRepository(repository, nameOptions(plainHTTP)...)
		if err != nil {
			return nil, fmt.Errorf("parse destination repository %q: %w", repository, err)
		}
		return authn.DefaultKeychain.Resolve(repo)
	}
}

// registryOptions builds the request options shared with the destination registry.
func registryOptions(username, password string, rt http.RoundTripper) ([]remote.Option, error) {
	var opts []remote.Option
	switch {
	case username != "" && password != "":
		opts = append(opts, remote.WithAuth(&authn.Basic{Username: username, Password: password}))
	case username != "":
		return nil, fmt.Errorf("a username was given without a password")
	case password != "":
		opts = append(opts, remote.WithAuth(&authn.Bearer{Token: password}))
	default:
		// A build Job mounts the destination pull secret; go-containerregistry
		// reads it from DOCKER_CONFIG through the default keychain.
		opts = append(opts, remote.WithAuthFromKeychain(authn.DefaultKeychain))
	}
	if rt != nil {
		opts = append(opts, remote.WithTransport(rt))
	}
	return opts, nil
}

const maxTerminationLogBytes = 4096

// writeResult stores the JSON summary for the operator to read back.
// Kubelet truncates /dev/termination-log at 4096 bytes, so if the full payload
// exceeds the limit (e.g. many long tags in images), trim images while
// preserving digest, layerDiffID, layerSize, and baseImageDigest.
func writeResult(stderr *os.File, resultPath string, payload map[string]any) {
	data, err := json.Marshal(payload)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "devbox-commit: Could not encode the result: %v\n", err)
		return
	}
	if len(data)+1 > maxTerminationLogBytes {
		compact := make(map[string]any, len(payload))
		for k, v := range payload {
			if k == "images" {
				continue
			}
			compact[k] = v
		}
		if cdata, cerr := json.Marshal(compact); cerr == nil && len(cdata)+1 <= maxTerminationLogBytes {
			data = cdata
		}
	}
	if err := os.WriteFile(resultPath, append(data, '\n'), 0o644); err != nil {
		_, _ = fmt.Fprintf(stderr, "devbox-commit: Could not write %s: %v\n", resultPath, err)
	}
}

// printSummary shows the pushed references on stdout, which is what a developer
// running the binary by hand wants to read.
func printSummary(stdout *os.File, result *commit.PushResult) {
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintf(w, "MANIFEST\t%s\n", result.ManifestDigest.String())
	_, _ = fmt.Fprintf(w, "LAYER\t%s\t%d bytes\n", result.DiffID.String(), result.LayerSize)
	for _, image := range result.Images {
		_, _ = fmt.Fprintf(w, "IMAGE\t%s\n", image)
	}
	_ = w.Flush()
}

// parseList reads a list flag. A JSON string array keeps entries verbatim, so a
// value may contain commas (NO_PROXY=a,b or a {a,b} glob); any other value is
// read as the legacy comma separated list.
func parseList(value string) ([]string, error) {
	trimmed := strings.TrimSpace(value)
	if !strings.HasPrefix(trimmed, "[") {
		return splitList(value), nil
	}
	var entries []string
	if err := json.Unmarshal([]byte(trimmed), &entries); err != nil {
		return nil, fmt.Errorf("parse JSON list: %w", err)
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry != "" {
			out = append(out, entry)
		}
	}
	return out, nil
}

// splitList splits a comma separated flag, dropping blank entries.
func splitList(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
