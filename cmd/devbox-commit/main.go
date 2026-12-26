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
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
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
	"github.com/scclabs/devbox/internal/commitauth"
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
	optimizeBase              bool
	excludes                  string
	cleanCache                bool
	scratchDir                string
	username                  string
	password                  string
	passwordFile              string
	baseDockerConfig          string
	registryCAFile            string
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
	flags.StringVar(&opts.compression, "compression", commit.CompressionAuto,
		"Layer compression: auto, zstd, zstd:chunked, or gzip. "+
			"auto selects zstd for OCI bases and gzip for Docker Schema 2 bases.")
	flags.BoolVar(&opts.optimizeBase, "optimize-base", false,
		"Upgrade Docker Schema 2 base manifests to OCI 1.0 and convert legacy non-chunked "+
			"base layers (>= 64 MiB) to zstd:chunked.")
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
	flags.StringVar(&opts.baseDockerConfig, "base-docker-config", "",
		"Optional path to a docker config.json file used exclusively to authenticate base image reads, "+
			"isolating pull credentials from destination push credentials.")
	flags.StringVar(&opts.registryCAFile, "registry-ca-file", "",
		"Optional path to a PEM CA certificate bundle appended to system root CAs for registry TLS verification.")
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

	regCfg, err := configureRegistryClientsWithOptions(registryClientOptions{
		baseImage:          opts.baseImage,
		repository:         opts.repository,
		username:           opts.username,
		password:           secrets,
		baseDockerConfig:   opts.baseDockerConfig,
		registryCAFile:     opts.registryCAFile,
		plainHTTP:          opts.plainHTTP,
		allowInsecureCreds: opts.allowInsecureCreds,
		allowedInternal:    splitList(opts.allowedInternalRegistries),
	})
	if err != nil {
		return fail(2, "Could not configure the registry client", err.Error())
	}

	var uploader commit.BlobUploader
	if opts.chunkSize > 0 {
		uploader = &commit.RegistryUploader{
			ChunkSize:            opts.chunkSize,
			Auth:                 regCfg.destAuth,
			Transport:            regCfg.destTransport,
			NameOptions:          regCfg.destNameOptions,
			AllowedInternalHosts: splitList(opts.allowedInternalRegistries),
			Logf:                 func(msg string, kv ...any) { logf(msg, kv...) },
		}
	}

	request := commit.PushRequest{
		BaseReference:      opts.baseImage,
		BaseDigest:         opts.baseDigest,
		Repository:         opts.repository,
		Tags:               destinationTags,
		Platform:           &v1.Platform{OS: "linux", Architecture: arch},
		UpperDir:           input.upperDir,
		Source:             input.source,
		OpaqueDirs:         input.opaque,
		ExcludePaths:       excludePaths,
		CleanPackageCache:  opts.cleanCache,
		Compression:        opts.compression,
		OptimizeBaseLayers: opts.optimizeBase,
		Changes:            changes,
		ScratchDir:         opts.scratchDir,
		DryRun:             opts.dryRun,
		Options:            regCfg.destOptions,
		BaseOptions:        regCfg.baseOptions,
		BaseTransport:      regCfg.baseTransport,
		NameOptions:        regCfg.destNameOptions,
		BaseNameOptions:    regCfg.baseNameOptions,
		Uploader:           uploader,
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
		"optimized-base-layers", result.OptimizedBaseLayers,
		"files", result.Stats.Files,
		"whiteouts", result.Stats.Whiteouts,
		"opaque-dirs", result.Stats.OpaqueDirs,
		"hardlinks", result.Stats.Hardlinks,
		"skipped", result.Stats.Skipped)

	summary := map[string]any{
		"baseDigest":          result.BaseDigest,
		"manifestDigest":      result.ManifestDigest.String(),
		"configDigest":        result.ConfigDigest.String(),
		"diffID":              result.DiffID.String(),
		"layerSize":           result.LayerSize,
		"optimizedBaseLayers": result.OptimizedBaseLayers,
		"images":              result.Images,
		"stats":               result.Stats,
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

type registryClientOptions struct {
	baseImage          string
	repository         string
	username           string
	password           string
	baseDockerConfig   string
	registryCAFile     string
	plainHTTP          bool
	allowInsecureCreds bool
	allowedInternal    []string
	allowLoopback      bool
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
	return configureRegistryClientsWithOptions(registryClientOptions{
		baseImage:          baseImage,
		repository:         repository,
		username:           username,
		password:           password,
		plainHTTP:          plainHTTP,
		allowInsecureCreds: allowInsecureCreds,
		allowedInternal:    allowedInternal,
	})
}

func configureRegistryClientsWithOptions(opts registryClientOptions) (*registryClientConfig, error) {
	destNameOpts := nameOptions(opts.plainHTTP)
	destRepo, err := name.NewRepository(opts.repository, destNameOpts...)
	if err != nil {
		return nil, fmt.Errorf("parse destination repository %q: %w", opts.repository, err)
	}
	baseRef, err := name.ParseReference(opts.baseImage)
	if err != nil {
		return nil, fmt.Errorf("parse base image %q: %w", opts.baseImage, err)
	}

	tlsCfg, err := loadTLSConfigWithCA(opts.registryCAFile)
	if err != nil {
		return nil, err
	}

	destKeychain, err := defaultDockerConfigKeychain()
	if err != nil {
		return nil, err
	}
	var baseFileKeychain authn.Keychain
	if strings.TrimSpace(opts.baseDockerConfig) != "" {
		baseFileKeychain, err = loadDockerConfigKeychain(opts.baseDockerConfig)
		if err != nil {
			return nil, fmt.Errorf("load --base-docker-config %q: %w", opts.baseDockerConfig, err)
		}
	}

	destHost := destRepo.RegistryStr()
	baseHost := baseRef.Context().RegistryStr()
	sameRegistry := policy.NormalizeRegistry(baseHost) == policy.NormalizeRegistry(destHost)
	basePlainHTTP := opts.plainHTTP && sameRegistry
	baseNameOpts := []name.Option{}
	if basePlainHTTP {
		baseNameOpts = nameOptions(true)
		baseRef, err = name.ParseReference(opts.baseImage, baseNameOpts...)
		if err != nil {
			return nil, fmt.Errorf("parse base image %q: %w", opts.baseImage, err)
		}
	}

	destAuth, err := registryAuthenticatorWithKeychain(
		opts.username, opts.password, opts.repository, opts.plainHTTP, destKeychain,
	)
	if err != nil {
		return nil, err
	}
	destTransport := safeRegistryTransportWithTLS(
		destHost, opts.plainHTTP, opts.allowedInternal, tlsCfg, opts.allowLoopback,
	)
	destOpts, err := registryOptionsWithKeychain(
		opts.username, opts.password,
		commit.NewNonHeadCappedTransport(destTransport, commit.MaxRegistryMetadataBytes),
		destKeychain,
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
			baseTransport = safeRegistryTransportWithTLS(
				baseHost, basePlainHTTP, opts.allowedInternal, tlsCfg, opts.allowLoopback,
			)
		}
		canReuseDestForBase := destKeychainAllowsBasePull(
			destKeychain, opts.username, opts.password, baseRef.Context(),
		)
		switch {
		case baseFileKeychain != nil && canReuseDestForBase:
			// Honor --base-docker-config ahead of destination credentials (even
			// when push --username/--password are passed) to keep pull and push
			// credentials isolated, falling back to destKeychain on the same
			// registry only when --base-docker-config has no matching entry.
			effectiveBaseKC := authn.NewMultiKeychain(baseFileKeychain, destKeychain)
			baseOpts, err = registryOptionsWithKeychain("", "", nil, effectiveBaseKC)
		case baseFileKeychain != nil:
			baseOpts, err = registryOptionsWithKeychain("", "", nil, baseFileKeychain)
		case canReuseDestForBase:
			baseOpts, err = registryOptionsWithKeychain(opts.username, opts.password, nil, destKeychain)
		default:
			// Token-exchange destination JWT is scoped exclusively to the
			// destination repository; fall back to anonymous pull token
			// negotiation so public base images on the same registry succeed.
			baseOpts = []remote.Option{remote.WithAuth(authn.Anonymous)}
		}
		if err != nil {
			return nil, err
		}
	} else {
		// Isolate base registry reads from destination push credentials and
		// destination --plain-http so pulling an upstream HTTPS base image
		// (e.g. ubuntu:24.04) while pushing to a plain-HTTP in-cluster registry
		// still uses HTTPS and never sends destination credentials upstream.
		baseTransport = safeRegistryTransportWithTLS(baseHost, false, opts.allowedInternal, tlsCfg, opts.allowLoopback)
		effectiveBaseKC := destKeychain
		if baseFileKeychain != nil {
			// When --base-docker-config is explicitly supplied for a different
			// base registry, never fall back to destination push credentials.
			effectiveBaseKC = baseFileKeychain
		}
		if _, err := effectiveBaseKC.Resolve(baseRef.Context()); err != nil {
			return nil, fmt.Errorf("resolve base registry credentials for %q: %w", baseHost, err)
		}
		baseOpts = []remote.Option{
			remote.WithAuthFromKeychain(effectiveBaseKC),
		}
	}

	if opts.plainHTTP && !opts.allowInsecureCreds {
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

// destKeychainAllowsBasePull returns false when destKeychain resolves to a
// repository-scoped OCI RegistryToken JWT whose "access" claim does not grant
// pull permission on baseRepo, preventing Harbor/OCI 401 insufficient_scope
// failures when pulling a public base image on the same registry.
func destKeychainAllowsBasePull(
	destKC authn.Keychain, username, password string, baseRepo name.Repository,
) bool {
	if username != "" || password != "" || destKC == nil {
		return true
	}
	auth, err := destKC.Resolve(baseRepo)
	if err != nil || auth == nil || auth == authn.Anonymous {
		return true
	}
	cfg, err := auth.Authorization()
	if err != nil || cfg == nil {
		return true
	}
	if cfg.RegistryToken == "" || cfg.Username != "" || cfg.Password != "" || cfg.IdentityToken != "" {
		return true
	}
	return commitauth.TokenGrantsRepositoryPull(cfg.RegistryToken, baseRepo.RepositoryStr())
}

func safeRegistryTransport(registryHost string, plainHTTP bool) http.RoundTripper {
	return safeRegistryTransportWithAllowed(registryHost, plainHTTP, nil)
}

func safeRegistryTransportWithAllowed(registryHost string, plainHTTP bool, allowedInternal []string) http.RoundTripper {
	return safeRegistryTransportWithTLS(registryHost, plainHTTP, allowedInternal, nil, false)
}

func safeRegistryTransportWithTLS(
	registryHost string, plainHTTP bool, allowedInternal []string, tlsCfg *tls.Config, allowLoopback bool,
) http.RoundTripper {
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
		AllowedHosts:    allowed,
		AllowLoopback:   allowLoopback,
		RequireHTTPS:    !plainHTTP,
		TLSClientConfig: tlsCfg,
	})
}

const (
	maxDockerConfigFileBytes = 1 << 20
	maxRegistryCAFileBytes   = 4 << 20
)

func loadTLSConfigWithCA(caFile string) (*tls.Config, error) {
	caPath := strings.TrimSpace(caFile)
	if caPath == "" {
		return nil, nil
	}
	f, err := os.Open(caPath)
	if err != nil {
		return nil, fmt.Errorf("open --registry-ca-file %q: %w", caPath, err)
	}
	defer func() { _ = f.Close() }()
	pemBytes, err := io.ReadAll(io.LimitReader(f, maxRegistryCAFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read --registry-ca-file %q: %w", caPath, err)
	}
	if int64(len(pemBytes)) > maxRegistryCAFileBytes {
		return nil, fmt.Errorf(
			"--registry-ca-file %q exceeds maximum allowed size of %d bytes",
			caPath, maxRegistryCAFileBytes,
		)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("--registry-ca-file %q contains no valid PEM certificates", caPath)
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
	}, nil
}

type dockerConfigFileKeychain struct {
	auths map[string]authn.AuthConfig
}

func (k *dockerConfigFileKeychain) Resolve(target authn.Resource) (authn.Authenticator, error) {
	if k == nil || len(k.auths) == 0 || target == nil {
		return authn.Anonymous, nil
	}
	if cfg, ok := k.auths[policy.NormalizeRegistry(target.RegistryStr())]; ok {
		return authn.FromConfig(cfg), nil
	}
	return authn.Anonymous, nil
}

// defaultDockerConfigKeychain reads $DOCKER_CONFIG/config.json directly when
// present (preserving registrytoken / identitytoken / auth with canonical host
// matching) and falls back to authn.DefaultKeychain for credential helpers and
// standard workstation configs.
func defaultDockerConfigKeychain() (authn.Keychain, error) {
	if dir := strings.TrimSpace(os.Getenv("DOCKER_CONFIG")); dir != "" {
		cfgPath := filepath.Join(dir, "config.json")
		if info, err := os.Stat(cfgPath); err == nil && !info.IsDir() {
			fk, loadErr := loadDockerConfigKeychain(cfgPath)
			if loadErr != nil {
				return nil, fmt.Errorf("load DOCKER_CONFIG %q: %w", cfgPath, loadErr)
			}
			return authn.NewMultiKeychain(fk, authn.DefaultKeychain), nil
		}
	}
	return authn.DefaultKeychain, nil
}

func loadDockerConfigKeychain(configPath string) (authn.Keychain, error) {
	f, err := os.Open(configPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxDockerConfigFileBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxDockerConfigFileBytes {
		return nil, fmt.Errorf(
			"docker config %q exceeds maximum allowed size of %d bytes",
			configPath, maxDockerConfigFileBytes,
		)
	}
	var payload struct {
		Auths map[string]struct {
			Username      string `json:"username"`
			Password      string `json:"password"`
			Auth          string `json:"auth"`
			IdentityToken string `json:"identitytoken"`
			RegistryToken string `json:"registrytoken"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("parse docker config JSON: %w", err)
	}
	auths := make(map[string]authn.AuthConfig, len(payload.Auths))
	for rawHost, entry := range payload.Auths {
		norm := policy.NormalizeRegistry(rawHost)
		if norm == "" {
			continue
		}
		cfg := authn.AuthConfig{
			Username:      entry.Username,
			Password:      entry.Password,
			IdentityToken: entry.IdentityToken,
			RegistryToken: entry.RegistryToken,
		}
		if cfg.Username == "" && cfg.Password == "" && strings.TrimSpace(entry.Auth) != "" {
			decoded, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(entry.Auth))
			if decErr != nil {
				return nil, fmt.Errorf("decode auth entry for %q: %w", rawHost, decErr)
			}
			if u, p, ok := strings.Cut(string(decoded), ":"); ok {
				cfg.Username = u
				cfg.Password = p
			}
		}
		if cfg.Username == "" && cfg.Password == "" && cfg.IdentityToken == "" && cfg.RegistryToken == "" {
			continue
		}
		auths[norm] = cfg
	}
	return &dockerConfigFileKeychain{auths: auths}, nil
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
	return registryAuthenticatorWithKeychain(username, password, repository, plainHTTP, authn.DefaultKeychain)
}

func registryAuthenticatorWithKeychain(
	username, password, repository string, plainHTTP bool, kc authn.Keychain,
) (authn.Authenticator, error) {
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
		if kc == nil {
			kc = authn.DefaultKeychain
		}
		return kc.Resolve(repo)
	}
}

// registryOptions builds the request options shared with the destination registry.
func registryOptions(username, password string, rt http.RoundTripper) ([]remote.Option, error) {
	return registryOptionsWithKeychain(username, password, rt, authn.DefaultKeychain)
}

func registryOptionsWithKeychain(
	username, password string, rt http.RoundTripper, kc authn.Keychain,
) ([]remote.Option, error) {
	var opts []remote.Option
	switch {
	case username != "" && password != "":
		opts = append(opts, remote.WithAuth(&authn.Basic{Username: username, Password: password}))
	case username != "":
		return nil, fmt.Errorf("a username was given without a password")
	case password != "":
		opts = append(opts, remote.WithAuth(&authn.Bearer{Token: password}))
	default:
		// A build Job mounts the destination pull/push secret; go-containerregistry
		// reads it from DOCKER_CONFIG (or the supplied keychain).
		if kc == nil {
			kc = authn.DefaultKeychain
		}
		opts = append(opts, remote.WithAuthFromKeychain(kc))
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
		if cdata, cerr := json.Marshal(compact); cerr == nil {
			data = cdata
		}
		if errMsg, ok := compact["error"].(string); ok && len(data)+1 > maxTerminationLogBytes {
			limit := min(len(errMsg), maxTerminationLogBytes-128)
			for limit > 0 {
				trimmed := truncateUTF8(errMsg, limit) + "..."
				compact["error"] = trimmed
				if cdata, cerr := json.Marshal(compact); cerr == nil && len(cdata)+1 <= maxTerminationLogBytes {
					data = cdata
					break
				}
				limit /= 2
			}
		}
	}
	if err := os.WriteFile(resultPath, append(data, '\n'), 0o644); err != nil {
		_, _ = fmt.Fprintf(stderr, "devbox-commit: Could not write %s: %v\n", resultPath, err)
	}
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}

// printSummary shows the pushed references on stdout, which is what a developer
// running the binary by hand wants to read.
func printSummary(stdout *os.File, result *commit.PushResult) {
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintf(w, "MANIFEST\t%s\n", result.ManifestDigest.String())
	_, _ = fmt.Fprintf(w, "LAYER\t%s\t%d bytes\n", result.DiffID.String(), result.LayerSize)
	if result.OptimizedBaseLayers > 0 {
		_, _ = fmt.Fprintf(w, "OPTIMIZED_BASE_LAYERS\t%d\n", result.OptimizedBaseLayers)
	}
	for _, image := range result.Images {
		_, _ = fmt.Fprintf(w, "IMAGE\t%s\n", image)
	}
	if len(result.Stats.TopDirs) > 0 {
		parts := make([]string, 0, len(result.Stats.TopDirs))
		for _, d := range result.Stats.TopDirs {
			parts = append(parts, fmt.Sprintf("%s=%s", d.Path, formatHumanBytes(d.Bytes)))
		}
		_, _ = fmt.Fprintf(w, "TOP_DIRS\t%s\n", strings.Join(parts, ", "))
	}
	_ = w.Flush()
}

func formatHumanBytes(b int64) string {
	const (
		kib = int64(1) << 10
		mib = int64(1) << 20
		gib = int64(1) << 30
	)
	switch {
	case b >= gib:
		return fmt.Sprintf("%.1fGiB", float64(b)/float64(gib))
	case b >= mib:
		return fmt.Sprintf("%.1fMiB", float64(b)/float64(mib))
	case b >= kib:
		return fmt.Sprintf("%.1fKiB", float64(b)/float64(kib))
	default:
		return fmt.Sprintf("%dB", b)
	}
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
