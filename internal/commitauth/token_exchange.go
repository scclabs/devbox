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

// Package commitauth implements standard OCI Distribution v2 Bearer Token
// Exchange for DevBoxCommit so controller-only System Robot credentials never
// leave the operator namespace while each build Job receives a short-lived,
// single-repository Bearer JWT.
package commitauth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"

	"github.com/scclabs/devbox/internal/netutil"
	"github.com/scclabs/devbox/internal/policy"
)

const (
	defaultExchangeTimeout  = 30 * time.Second
	maxCredentialsFileBytes = 1 << 20 // 1 MiB
	maxCABundleBytes        = 4 << 20 // 4 MiB
	maxProbeBodyBytes       = 64 << 10
	maxTokenResponseBytes   = 1 << 20 // 1 MiB

	schemeHTTPS = "https"
)

var (
	// ErrRegistryProjectNotFound indicates the target Harbor/OCI project or
	// repository namespace does not exist (HTTP 404, NOT_FOUND/NAME_UNKNOWN,
	// or a Harbor JWT granting zero access to the requested repository).
	// Callers must never attempt to create a registry project in response.
	ErrRegistryProjectNotFound = errors.New("registry project not found")

	// ErrRegistryAuthFailed indicates the registry rejected authentication or
	// denied the requested repository push scope (HTTP 401/403, missing robot
	// credentials, or insufficient token claims).
	ErrRegistryAuthFailed = errors.New("registry authentication failed")
)

// ExchangeOptions configures a TokenExchanger talking to OCI Distribution v2
// registries over HTTPS with SSRF, redirect, same-origin realm, and TLS guards.
type ExchangeOptions struct {
	// CredentialsFile is the path to a dockerconfigjson file containing the
	// System Robot credentials (mounted read-only in devbox-system). It is
	// re-read on each MintRepoPushToken call so Secret rotations take effect
	// without restarting the controller.
	CredentialsFile string

	// CAFile optionally points to a PEM CA certificate bundle appended to the
	// system root CAs for registry and token service TLS verification.
	CAFile string

	// AllowedInternalHosts lists operator-configured registry host patterns
	// permitted to resolve to RFC1918/ULA private IPs or cluster-internal DNS.
	AllowedInternalHosts []string

	// Timeout bounds the full token exchange (probe + token fetch).
	// Zero defaults to 30s.
	Timeout time.Duration

	// AllowLoopback permits loopback registry hosts (127.0.0.1/::1/localhost).
	// Reserved for local unit tests against httptest.NewTLSServer; production
	// callers must leave this false.
	AllowLoopback bool

	// LookupIPAddr optionally overrides DNS resolution in tests.
	LookupIPAddr func(ctx context.Context, host string) ([]net.IPAddr, error)
}

// TokenRequest specifies the destination repository and optional same-registry
// read-only pull repositories to exchange into one short-lived Bearer JWT.
type TokenRequest struct {
	// Repository is the destination repository without tag or digest, for
	// example "cr.dev1.bz1.paratera.com:7443/team-a/my-devbox".
	Repository string

	// ExtraPullRepositories optionally lists additional repositories on the
	// SAME registry host (for example "cr.dev1.bz1.paratera.com:7443/team-a/base"
	// or "team-a/base") to request as ":pull" scopes alongside the destination
	// ":pull,push" scope. Callers must authorize every entry for the tenant
	// before calling MintRepoPushToken.
	ExtraPullRepositories []string
}

// TokenResult holds the minted short-lived OCI Bearer token and its scopes.
type TokenResult struct {
	Registry  string
	Token     string
	ExpiresIn time.Duration
	Scopes    []string
}

// Exchanger mints scoped, short-lived OCI Bearer tokens for DevBoxCommit Jobs.
type Exchanger interface {
	MintRepoPushToken(ctx context.Context, req TokenRequest) (*TokenResult, error)
}

// TokenExchanger exchanges controller-only System Robot Basic credentials for
// single-repository short-lived OCI Distribution v2 Bearer JWTs.
type TokenExchanger struct {
	credentialsFile string
	caFile          string
	timeout         time.Duration
	safeOpts        netutil.SafeTransportOptions
	httpClient      *http.Client
}

// NewTokenExchanger constructs a hardened OCI Distribution v2 TokenExchanger.
func NewTokenExchanger(opts ExchangeOptions) (*TokenExchanger, error) {
	credsFile := strings.TrimSpace(opts.CredentialsFile)
	if credsFile == "" {
		return nil, errors.New("commit system credentials file is required")
	}
	caFile := strings.TrimSpace(opts.CAFile)
	tlsCfg, err := buildTLSConfig(caFile)
	if err != nil {
		return nil, err
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultExchangeTimeout
	}

	safeOpts := netutil.SafeTransportOptions{
		AllowedInternalHosts:  slices.Clone(opts.AllowedInternalHosts),
		AllowLoopback:         opts.AllowLoopback,
		RequireHTTPS:          true,
		TLSClientConfig:       tlsCfg,
		ResponseHeaderTimeout: timeout,
		LookupIPAddr:          opts.LookupIPAddr,
	}
	tr := netutil.NewSafeTransport(safeOpts)
	client := &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 0 && strings.EqualFold(via[len(via)-1].URL.Scheme, schemeHTTPS) &&
				!strings.EqualFold(req.URL.Scheme, schemeHTTPS) {
				return fmt.Errorf("registry redirect to %q attempted HTTPS-to-HTTP downgrade",
					netutil.SanitizeURL(req.URL.String()))
			}
			if len(via) > 0 && !sameOriginURL(req.URL, via[0].URL) {
				return fmt.Errorf("registry cross-host redirect to %q is forbidden",
					netutil.SanitizeURL(req.URL.String()))
			}
			return fmt.Errorf("registry redirect to %q is forbidden during token exchange",
				netutil.SanitizeURL(req.URL.String()))
		},
	}

	return &TokenExchanger{
		credentialsFile: credsFile,
		caFile:          caFile,
		timeout:         timeout,
		safeOpts:        safeOpts,
		httpClient:      client,
	}, nil
}

// CloseIdleConnections closes idle HTTP connections held by the exchanger.
func (e *TokenExchanger) CloseIdleConnections() {
	if e == nil || e.httpClient == nil {
		return
	}
	if tr, ok := e.httpClient.Transport.(interface{ CloseIdleConnections() }); ok {
		tr.CloseIdleConnections()
	}
}

// MintRepoPushToken performs the OCI Distribution v2 /v2/ challenge probe and
// exchanges the controller's System Robot Basic credentials for a short-lived
// Bearer JWT scoped strictly to req.Repository (:pull,push) plus any explicitly
// authorized same-registry ExtraPullRepositories (:pull).
func (e *TokenExchanger) MintRepoPushToken(ctx context.Context, req TokenRequest) (*TokenResult, error) {
	if e == nil || e.httpClient == nil {
		return nil, errors.New("token exchanger is not initialized")
	}
	registry, repoPath, err := SplitRepository(req.Repository)
	if err != nil {
		return nil, err
	}
	scopes, err := buildTokenScopes(registry, repoPath, req.ExtraPullRepositories)
	if err != nil {
		return nil, err
	}
	username, password, err := loadSystemRobotCredentials(e.credentialsFile, registry)
	if err != nil {
		return nil, err
	}

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.timeout)
		defer cancel()
	}

	probeURL := &url.URL{
		Scheme: schemeHTTPS,
		Host:   registry,
		Path:   "/v2/",
	}
	if err := netutil.ValidateTargetURL(probeURL.String(), e.safeOpts); err != nil {
		return nil, fmt.Errorf("validate registry URL %q: %w", netutil.SanitizeURL(probeURL.String()), err)
	}

	realmURL, service, err := e.probeBearerChallenge(ctx, probeURL, req.Repository)
	if err != nil {
		return nil, err
	}

	token, expiresIn, err := e.fetchBearerToken(ctx, realmURL, service, scopes, username, password, req.Repository, repoPath)
	if err != nil {
		return nil, err
	}
	return &TokenResult{
		Registry:  registry,
		Token:     token,
		ExpiresIn: expiresIn,
		Scopes:    scopes,
	}, nil
}

func (e *TokenExchanger) probeBearerChallenge(
	ctx context.Context, probeURL *url.URL, destRepo string,
) (*url.URL, string, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL.String(), nil)
	if err != nil {
		return nil, "", fmt.Errorf("build registry probe request: %w", err)
	}
	resp, err := e.httpClient.Do(httpReq)
	if err != nil {
		return nil, "", fmt.Errorf("probe registry %q: %w", probeURL.Host, sanitizeError(err))
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxProbeBodyBytes))
	_ = resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusUnauthorized:
		realmRaw, service, ok := parseBearerChallenge(resp.Header.Values("WWW-Authenticate"))
		if !ok || strings.TrimSpace(realmRaw) == "" {
			return nil, "", fmt.Errorf("%w: registry %q did not return a valid Bearer WWW-Authenticate challenge",
				ErrRegistryAuthFailed, probeURL.Host)
		}
		realmURL, valErr := validateRealmURL(realmRaw, probeURL, e.safeOpts)
		if valErr != nil {
			return nil, "", valErr
		}
		return realmURL, service, nil
	case http.StatusNotFound:
		return nil, "", fmt.Errorf("%w: registry %q returned HTTP 404 during /v2/ probe for %q",
			ErrRegistryProjectNotFound, probeURL.Host, destRepo)
	case http.StatusForbidden:
		if isProjectNotFoundBody(body) {
			return nil, "", fmt.Errorf("%w: target repository %q project is not initialized (HTTP 403)",
				ErrRegistryProjectNotFound, destRepo)
		}
		return nil, "", fmt.Errorf("%w: registry %q rejected /v2/ probe (HTTP 403)",
			ErrRegistryAuthFailed, probeURL.Host)
	case http.StatusOK:
		return nil, "", fmt.Errorf("%w: registry %q returned HTTP 200 on /v2/ without a Bearer challenge",
			ErrRegistryAuthFailed, probeURL.Host)
	default:
		return nil, "", fmt.Errorf("registry %q returned unexpected HTTP %d during /v2/ probe",
			probeURL.Host, resp.StatusCode)
	}
}

func (e *TokenExchanger) fetchBearerToken(
	ctx context.Context,
	realmURL *url.URL,
	service string,
	scopes []string,
	username, password string,
	destRepo, targetRepoPath string,
) (string, time.Duration, error) {
	reqURL := *realmURL
	q := reqURL.Query()
	if service != "" {
		q.Set("service", service)
	}
	q.Del("scope")
	for _, sc := range scopes {
		q.Add("scope", sc)
	}
	reqURL.RawQuery = q.Encode()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL.String(), nil)
	if err != nil {
		return "", 0, fmt.Errorf("build token exchange request: %w", err)
	}
	httpReq.SetBasicAuth(username, password)
	httpReq.Header.Set("Accept", "application/json")

	resp, err := e.httpClient.Do(httpReq)
	if err != nil {
		return "", 0, fmt.Errorf("exchange registry token at %q: %w",
			netutil.SanitizeURL(realmURL.String()), sanitizeError(err))
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponseBytes+1))
	_ = resp.Body.Close()
	if readErr != nil {
		return "", 0, fmt.Errorf("read registry token response: %w", readErr)
	}
	if int64(len(body)) > maxTokenResponseBytes {
		return "", 0, fmt.Errorf("registry token response exceeds maximum allowed size of %d bytes", maxTokenResponseBytes)
	}

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return "", 0, fmt.Errorf("%w: target repository %q project is not initialized (HTTP 404)",
			ErrRegistryProjectNotFound, destRepo)
	case http.StatusUnauthorized, http.StatusForbidden:
		if isProjectNotFoundBody(body) {
			return "", 0, fmt.Errorf("%w: target repository %q project is not initialized (HTTP %d)",
				ErrRegistryProjectNotFound, destRepo, resp.StatusCode)
		}
		return "", 0, fmt.Errorf("%w: registry token service rejected credentials or scope for %q (HTTP %d)",
			ErrRegistryAuthFailed, destRepo, resp.StatusCode)
	default:
		return "", 0, fmt.Errorf("registry token service returned HTTP %d for %q", resp.StatusCode, destRepo)
	}

	var parsed struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", 0, fmt.Errorf("parse registry token response: %w", err)
	}
	tok := strings.TrimSpace(parsed.Token)
	if tok == "" {
		tok = strings.TrimSpace(parsed.AccessToken)
	}
	if tok == "" {
		return "", 0, fmt.Errorf("%w: registry token response contained no token for %q", ErrRegistryAuthFailed, destRepo)
	}
	if policy.HasWhitespaceOrControl(tok) {
		return "", 0, fmt.Errorf("%w: registry token response contained invalid token characters", ErrRegistryAuthFailed)
	}

	if err := verifyGrantedJWTAccess(tok, destRepo, targetRepoPath); err != nil {
		return "", 0, err
	}

	var ttl time.Duration
	if parsed.ExpiresIn > 0 {
		ttl = time.Duration(parsed.ExpiresIn) * time.Second
	}
	return tok, ttl, nil
}

// SplitRepository splits a tagless, digestless OCI repository reference (for
// example "cr.dev1.bz1.paratera.com:7443/team-a/my-devbox") into its canonical
// registry host (with optional port) and repository path ("team-a/my-devbox").
func SplitRepository(raw string) (registry, repoPath string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", errors.New("repository must not be empty")
	}
	if strings.Contains(trimmed, "..") || strings.Contains(trimmed, "://") ||
		strings.ContainsAny(trimmed, "?#@") || policy.HasWhitespaceOrControl(trimmed) {
		return "", "", fmt.Errorf("repository %q contains forbidden characters", raw)
	}
	if lastSlash := strings.LastIndex(trimmed, "/"); lastSlash >= 0 && strings.Contains(trimmed[lastSlash+1:], ":") {
		return "", "", fmt.Errorf("repository %q must not include a tag", raw)
	}
	parsed, err := name.NewRepository(trimmed)
	if err != nil {
		return "", "", fmt.Errorf("invalid repository %q: %w", raw, err)
	}
	reg := canonicalRegistryHost(parsed.RegistryStr())
	path := strings.Trim(parsed.RepositoryStr(), "/")
	if reg == "" || path == "" {
		return "", "", fmt.Errorf("repository %q must include both registry host and path", raw)
	}
	return reg, path, nil
}

func buildTokenScopes(destRegistry, destRepoPath string, extraPullRepos []string) ([]string, error) {
	scopes := []string{fmt.Sprintf("repository:%s:pull,push", destRepoPath)}
	seen := map[string]struct{}{destRepoPath: {}}
	for _, raw := range extraPullRepos {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		extraPath, err := normalizeSameRegistryPullRepo(destRegistry, entry)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[extraPath]; dup {
			continue
		}
		seen[extraPath] = struct{}{}
		scopes = append(scopes, fmt.Sprintf("repository:%s:pull", extraPath))
	}
	return scopes, nil
}

func normalizeSameRegistryPullRepo(destRegistry, raw string) (string, error) {
	if strings.Contains(raw, "..") || strings.Contains(raw, "://") ||
		strings.ContainsAny(raw, "?#@") || policy.HasWhitespaceOrControl(raw) {
		return "", fmt.Errorf("extra pull repository %q contains forbidden characters", raw)
	}
	// Accept either a full "<registry>/<project>/<repo>" reference (verifying
	// it matches destRegistry) or a bare "<project>/<repo>" repository path
	// when the first segment does not look like a registry host.
	firstSeg, _, hasSlash := strings.Cut(raw, "/")
	if !hasSlash {
		return "", fmt.Errorf("extra pull repository %q must contain a path segment", raw)
	}
	if strings.ContainsAny(firstSeg, ".:") || strings.EqualFold(firstSeg, "localhost") {
		reg, repoPath, err := SplitRepository(raw)
		if err != nil {
			return "", fmt.Errorf("parse extra pull repository %q: %w", raw, err)
		}
		if policy.NormalizeRegistry(reg) != policy.NormalizeRegistry(destRegistry) {
			return "", fmt.Errorf("extra pull repository %q belongs to registry %q, expected %q",
				raw, reg, destRegistry)
		}
		return repoPath, nil
	}
	if _, err := name.NewRepository(destRegistry + "/" + raw); err != nil {
		return "", fmt.Errorf("invalid extra pull repository %q: %w", raw, err)
	}
	return strings.Trim(raw, "/"), nil
}

// MarshalDockerConfigJSON packs a pre-exchanged OCI Bearer JWT into a minimal
// dockerconfigjson document using the "registrytoken" field so
// go-containerregistry sends "Authorization: Bearer <jwt>" directly without
// re-authenticating via Basic Auth.
func MarshalDockerConfigJSON(registry, bearerToken string) ([]byte, error) {
	reg := canonicalRegistryHost(registry)
	if reg == "" || strings.Contains(reg, "/") || policy.HasWhitespaceOrControl(reg) {
		return nil, fmt.Errorf("invalid registry host %q", registry)
	}
	tok := strings.TrimSpace(bearerToken)
	if tok == "" || policy.HasWhitespaceOrControl(tok) {
		return nil, errors.New("bearer token must be non-empty and contain no whitespace or control characters")
	}
	payload := struct {
		Auths map[string]struct {
			RegistryToken string `json:"registrytoken"`
		} `json:"auths"`
	}{
		Auths: map[string]struct {
			RegistryToken string `json:"registrytoken"`
		}{
			reg: {RegistryToken: tok},
		},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal dockerconfigjson: %w", err)
	}
	return data, nil
}

// LoadCAPEM reads and validates a PEM CA certificate bundle from caFile.
func LoadCAPEM(caFile string) ([]byte, error) {
	path := strings.TrimSpace(caFile)
	if path == "" {
		return nil, nil
	}
	data, err := readBoundedFile(path, maxCABundleBytes)
	if err != nil {
		return nil, fmt.Errorf("read registry CA file %q: %w", path, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("registry CA file %q contains no valid PEM certificates", path)
	}
	return data, nil
}

func buildTLSConfig(caFile string) (*tls.Config, error) {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if strings.TrimSpace(caFile) == "" {
		return tlsCfg, nil
	}
	pemData, err := LoadCAPEM(caFile)
	if err != nil {
		return nil, err
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemData) {
		return nil, fmt.Errorf("append PEM certificates from %q", caFile)
	}
	tlsCfg.RootCAs = pool
	return tlsCfg, nil
}

type dockerConfigFile struct {
	Auths map[string]struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Auth     string `json:"auth"`
	} `json:"auths"`
}

func loadSystemRobotCredentials(filePath, targetRegistry string) (username, password string, err error) {
	data, err := readBoundedFile(filePath, maxCredentialsFileBytes)
	if err != nil {
		return "", "", fmt.Errorf("read commit system credentials file %q: %w", filePath, err)
	}
	var cfg dockerConfigFile
	if err := json.Unmarshal(data, &cfg); err != nil {
		return "", "", fmt.Errorf("%w: parse commit system credentials file %q: %v", ErrRegistryAuthFailed, filePath, err)
	}
	wantNorm := policy.NormalizeRegistry(targetRegistry)
	for rawKey, entry := range cfg.Auths {
		if policy.NormalizeRegistry(rawKey) != wantNorm {
			continue
		}
		u, p := entry.Username, entry.Password
		if (u == "" || p == "") && strings.TrimSpace(entry.Auth) != "" {
			decoded, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(entry.Auth))
			if decErr != nil {
				return "", "", fmt.Errorf("%w: invalid base64 auth entry for registry %q", ErrRegistryAuthFailed, targetRegistry)
			}
			du, dp, ok := strings.Cut(string(decoded), ":")
			if !ok {
				return "", "", fmt.Errorf("%w: malformed auth entry for registry %q", ErrRegistryAuthFailed, targetRegistry)
			}
			if u == "" {
				u = du
			}
			if p == "" {
				p = dp
			}
		}
		if u == "" || p == "" {
			return "", "", fmt.Errorf("%w: empty system robot username or password for registry %q",
				ErrRegistryAuthFailed, targetRegistry)
		}
		return u, p, nil
	}
	return "", "", fmt.Errorf("%w: no system robot credentials found for registry %q",
		ErrRegistryAuthFailed, targetRegistry)
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file exceeds maximum allowed size of %d bytes", maxBytes)
	}
	return data, nil
}

// parseBearerChallenge parses one or more WWW-Authenticate header values and
// extracts realm and service from the first Bearer challenge.
func parseBearerChallenge(headers []string) (realm, service string, ok bool) {
	for _, raw := range headers {
		params, matched := parseSingleBearerHeader(raw)
		if !matched {
			continue
		}
		if r := strings.TrimSpace(params["realm"]); r != "" {
			return r, strings.TrimSpace(params["service"]), true
		}
	}
	return "", "", false
}

func parseSingleBearerHeader(header string) (map[string]string, bool) {
	s := strings.TrimSpace(header)
	if len(s) < len("bearer") || !strings.EqualFold(s[:len("bearer")], "bearer") {
		return nil, false
	}
	rest := s[len("bearer"):]
	if rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return nil, false
	}
	rest = strings.TrimSpace(rest)
	params := make(map[string]string)
	for len(rest) > 0 {
		rest = strings.TrimLeft(rest, " \t,")
		if rest == "" {
			break
		}
		eq := strings.IndexByte(rest, '=')
		if eq <= 0 {
			break
		}
		key := strings.ToLower(strings.TrimSpace(rest[:eq]))
		rest = strings.TrimLeft(rest[eq+1:], " \t")
		if rest == "" {
			break
		}
		var val string
		if rest[0] == '"' {
			var b strings.Builder
			escaped := false
			closed := false
			i := 1
			for ; i < len(rest); i++ {
				ch := rest[i]
				if escaped {
					b.WriteByte(ch)
					escaped = false
					continue
				}
				if ch == '\\' {
					escaped = true
					continue
				}
				if ch == '"' {
					closed = true
					i++
					break
				}
				b.WriteByte(ch)
			}
			if !closed {
				return nil, false
			}
			val = b.String()
			rest = rest[i:]
		} else {
			end := strings.IndexAny(rest, ", \t")
			if end < 0 {
				val = rest
				rest = ""
			} else {
				val = rest[:end]
				rest = rest[end:]
			}
		}
		params[key] = val
	}
	return params, true
}

func validateRealmURL(realmRaw string, probeURL *url.URL, safeOpts netutil.SafeTransportOptions) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(realmRaw))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid WWW-Authenticate realm %q: %v",
			ErrRegistryAuthFailed, netutil.SanitizeURL(realmRaw), err)
	}
	if !strings.EqualFold(parsed.Scheme, schemeHTTPS) {
		return nil, fmt.Errorf("%w: WWW-Authenticate realm %q must use https (HTTP downgrade forbidden)",
			ErrRegistryAuthFailed, netutil.SanitizeURL(realmRaw))
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("%w: WWW-Authenticate realm %q must not embed userinfo",
			ErrRegistryAuthFailed, netutil.SanitizeURL(realmRaw))
	}
	if !sameOriginURL(parsed, probeURL) {
		return nil, fmt.Errorf("%w: WWW-Authenticate realm %q does not match registry origin %q (cross-host token exchange forbidden)",
			ErrRegistryAuthFailed, netutil.SanitizeURL(realmRaw), probeURL.Host)
	}
	if err := netutil.ValidateTargetURL(parsed.String(), safeOpts); err != nil {
		return nil, fmt.Errorf("%w: WWW-Authenticate realm %q rejected: %v",
			ErrRegistryAuthFailed, netutil.SanitizeURL(realmRaw), err)
	}
	return parsed, nil
}

type jwtAccessEntry struct {
	Type    string   `json:"type"`
	Name    string   `json:"name"`
	Actions []string `json:"actions"`
}

// TokenGrantsRepositoryPull reports whether token allows pulling from
// targetRepoPath. Opaque non-JWT tokens and JWTs without an OCI "access" claim
// return true; OCI Distribution JWTs with an "access" array return true only
// when an entry for targetRepoPath (or "*") includes "pull" or "*".
func TokenGrantsRepositoryPull(token, targetRepoPath string) bool {
	entries, hasAccess := parseJWTAccessEntries(token)
	if !hasAccess {
		return true
	}
	repo := strings.Trim(strings.TrimSpace(targetRepoPath), "/")
	if repo == "" {
		return false
	}
	for _, entry := range entries {
		if entry.Type != "repository" || (entry.Name != repo && entry.Name != "*") {
			continue
		}
		for _, act := range entry.Actions {
			if act == "pull" || act == "*" {
				return true
			}
		}
	}
	return false
}

func parseJWTAccessEntries(token string) ([]jwtAccessEntry, bool) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		return nil, false
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, false
	}
	var claims map[string]json.RawMessage
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, false
	}
	rawAccess, hasAccess := claims["access"]
	if !hasAccess {
		return nil, false
	}
	var entries []jwtAccessEntry
	if strings.TrimSpace(string(rawAccess)) != "null" {
		if err := json.Unmarshal(rawAccess, &entries); err != nil {
			return nil, false
		}
	}
	return entries, true
}

// verifyGrantedJWTAccess inspects the standard OCI Distribution JWT "access"
// claim when present. Harbor returns HTTP 200 with an empty "access": [] (or
// without the target repository entry) when the target project does not exist.
// Opaque non-JWT tokens or JWTs without an "access" field are accepted as-is.
func verifyGrantedJWTAccess(token, destRepo, targetRepoPath string) error {
	entries, hasAccess := parseJWTAccessEntries(token)
	if !hasAccess {
		return nil
	}
	foundRepo := false
	hasAnyAction := false
	hasPull := false
	hasPush := false
	for _, entry := range entries {
		if entry.Type != "repository" || entry.Name != targetRepoPath {
			continue
		}
		foundRepo = true
		for _, act := range entry.Actions {
			if strings.TrimSpace(act) != "" {
				hasAnyAction = true
			}
			switch act {
			case "*":
				hasPull = true
				hasPush = true
			case "pull":
				hasPull = true
			case "push":
				hasPush = true
			}
		}
	}
	// Harbor v2.x returns either an empty access list or an entry for
	// targetRepoPath with actions: [] when the target project does not exist.
	if !foundRepo || !hasAnyAction {
		return fmt.Errorf("%w: token server granted no access for repository %q (target registry project may not be initialized)",
			ErrRegistryProjectNotFound, destRepo)
	}
	if !hasPush || !hasPull {
		return fmt.Errorf("%w: token server did not grant pull,push scope for repository %q",
			ErrRegistryAuthFailed, destRepo)
	}
	return nil
}

func isProjectNotFoundBody(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	lower := strings.ToLower(string(body))
	if strings.Contains(lower, "not_found") || strings.Contains(lower, "name_unknown") {
		return true
	}
	return strings.Contains(lower, "project") && strings.Contains(lower, "not found")
}

func canonicalRegistryHost(raw string) string {
	s := strings.TrimSpace(raw)
	if _, after, ok := strings.Cut(s, "://"); ok {
		s = after
	}
	if before, _, ok := strings.Cut(s, "/"); ok {
		s = before
	}
	s = strings.ToLower(strings.TrimSpace(s))
	if h, p, err := net.SplitHostPort(s); err == nil {
		h = strings.TrimRight(strings.Trim(h, "[]"), ".")
		if h == "" {
			return ""
		}
		return net.JoinHostPort(h, p)
	}
	h := strings.TrimRight(strings.Trim(s, "[]"), ".")
	if h != "" && strings.Contains(h, ":") {
		return "[" + h + "]"
	}
	return h
}

func sameOriginURL(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && normalizedHostPort(a) == normalizedHostPort(b)
}

func normalizedHostPort(u *url.URL) string {
	host := strings.ToLower(strings.TrimRight(strings.Trim(u.Hostname(), "[]"), "."))
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case schemeHTTPS:
			port = "443"
		case "http":
			port = "80"
		}
	}
	return net.JoinHostPort(host, port)
}

func sanitizeError(err error) error {
	if err == nil {
		return nil
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		cp := *urlErr
		cp.URL = netutil.SanitizeURL(cp.URL)
		return &cp
	}
	return err
}
