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

package commitauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testV2Path       = "/v2/"
	testTokenPath    = "/service/token"
	testClaimAccess  = "access"
	testClaimName    = "name"
	testClaimActions = "actions"
	testClaimType    = "type"
	testScopeRepo    = "repository"
	testActionPull   = "pull"
	testRepoPath     = "team-a/my-devbox"
)

func writeServerCAFile(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	cert := srv.Certificate()
	if cert == nil {
		t.Fatal("test server has no TLS certificate")
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: cert.Raw,
	})
	path := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatalf("write CA file: %v", err)
	}
	return path
}

func writeDockerConfigFile(t *testing.T, dir, registry, username, password string, useAuthField bool) string {
	t.Helper()
	entry := map[string]string{}
	if useAuthField {
		entry["auth"] = base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
	} else {
		entry["username"] = username
		entry["password"] = password
	}
	payload, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			registry: entry,
		},
	})
	if err != nil {
		t.Fatalf("marshal dockerconfigjson: %v", err)
	}
	path := filepath.Join(dir, ".dockerconfigjson")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatalf("write credentials file: %v", err)
	}
	return path
}

func makeFakeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal jwt claims: %v", err)
	}
	body := base64.RawURLEncoding.EncodeToString(raw)
	return hdr + "." + body + ".fake-signature"
}

func TestTokenExchangerSuccessAndMultiScopeAndRotation(t *testing.T) {
	var (
		gotProbeAuth atomic.Value
		gotScopes    atomic.Value
		gotService   atomic.Value
		gotUser      atomic.Value
		gotPass      atomic.Value
		jwtToReturn  atomic.Value
	)

	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case testV2Path:
			gotProbeAuth.Store(r.Header.Get("Authorization"))
			w.Header().Set("WWW-Authenticate",
				fmt.Sprintf(`Bearer realm="%s/service/token",service="harbor-registry"`, srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
		case testTokenPath:
			u, p, ok := r.BasicAuth()
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			gotUser.Store(u)
			gotPass.Store(p)
			gotService.Store(r.URL.Query().Get("service"))
			gotScopes.Store(slices.Clone(r.URL.Query()["scope"]))
			tok := jwtToReturn.Load().(string)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      tok,
				"expires_in": 1800,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	caFile := writeServerCAFile(t, srv)
	credDir := t.TempDir()
	credFile := writeDockerConfigFile(t, credDir, host, "robot$devbox-commit-robot", "initial-secret", true)

	exchanger, err := NewTokenExchanger(ExchangeOptions{
		CredentialsFile: credFile,
		CAFile:          caFile,
		AllowLoopback:   true,
	})
	if err != nil {
		t.Fatalf("NewTokenExchanger: %v", err)
	}
	defer exchanger.CloseIdleConnections()

	tok1 := makeFakeJWT(t, map[string]any{
		"sub": "robot$devbox-commit-robot",
		testClaimAccess: []map[string]any{
			{testClaimType: testScopeRepo, testClaimName: testRepoPath, testClaimActions: []string{testActionPull, "push"}},
			{testClaimType: testScopeRepo, testClaimName: "team-a/base-img", testClaimActions: []string{testActionPull}},
		},
	})
	jwtToReturn.Store(tok1)

	res, err := exchanger.MintRepoPushToken(context.Background(), TokenRequest{
		Repository: host + "/team-a/my-devbox",
		ExtraPullRepositories: []string{
			host + "/team-a/base-img",
			host + "/team-a/my-devbox", // duplicate of target -> deduped
			"team-a/base-img",          // duplicate -> deduped
		},
	})
	if err != nil {
		t.Fatalf("MintRepoPushToken: %v", err)
	}
	if gotProbeAuth.Load().(string) != "" {
		t.Fatalf("/v2/ probe must not send Authorization header, got %q", gotProbeAuth.Load())
	}
	if gotUser.Load().(string) != "robot$devbox-commit-robot" || gotPass.Load().(string) != "initial-secret" {
		t.Fatalf("unexpected Basic Auth: user=%q pass=%q", gotUser.Load(), gotPass.Load())
	}
	if gotService.Load().(string) != "harbor-registry" {
		t.Fatalf("service = %q, want harbor-registry", gotService.Load())
	}
	wantScopes := []string{
		"repository:team-a/my-devbox:pull,push",
		"repository:team-a/base-img:pull",
	}
	if !slices.Equal(gotScopes.Load().([]string), wantScopes) {
		t.Fatalf("scopes = %v, want %v", gotScopes.Load(), wantScopes)
	}
	if res.Registry != host || res.Token != tok1 || res.ExpiresIn != 1800*time.Second {
		t.Fatalf("unexpected TokenResult: %+v", res)
	}

	// Verify MarshalDockerConfigJSON emits exact registrytoken structure.
	cfgBytes, err := MarshalDockerConfigJSON(res.Registry, res.Token)
	if err != nil {
		t.Fatalf("MarshalDockerConfigJSON: %v", err)
	}
	var decoded struct {
		Auths map[string]map[string]string `json:"auths"`
	}
	if err := json.Unmarshal(cfgBytes, &decoded); err != nil {
		t.Fatalf("unmarshal dockerconfigjson: %v", err)
	}
	entry := decoded.Auths[host]
	if entry["registrytoken"] != tok1 || len(entry) != 1 {
		t.Fatalf("unexpected auths[%q] = %#v, want only registrytoken", host, entry)
	}

	// Verify live rotation of the mounted credentials file (with https:// key form).
	writeDockerConfigFile(t, credDir, "https://"+host+"/v1/", "robot$devbox-commit-robot", "rotated-secret", false)
	if _, err := exchanger.MintRepoPushToken(context.Background(), TokenRequest{
		Repository: host + "/team-a/my-devbox",
	}); err != nil {
		t.Fatalf("MintRepoPushToken after rotation: %v", err)
	}
	if gotPass.Load().(string) != "rotated-secret" {
		t.Fatalf("expected rotated password to be picked up live, got %q", gotPass.Load())
	}
}

func TestTokenExchangerErrorClassifications(t *testing.T) {
	cases := []struct {
		name           string
		tokenStatus    int
		tokenBody      string
		wantSentinel   error
		wantRetryable  bool
		extraPullRepos []string
	}{
		{
			name:         "http 404 project not found",
			tokenStatus:  http.StatusNotFound,
			tokenBody:    `{"errors":[{"code":"NOT_FOUND","message":"project team-a not found"}]}`,
			wantSentinel: ErrRegistryProjectNotFound,
		},
		{
			name:         "http 403 with harbor project not found body",
			tokenStatus:  http.StatusForbidden,
			tokenBody:    `{"errors":[{"code":"NOT_FOUND","message":"project team-a not found"}]}`,
			wantSentinel: ErrRegistryProjectNotFound,
		},
		{
			name:        "http 200 harbor empty access jwt means project not found",
			tokenStatus: http.StatusOK,
			tokenBody: fmt.Sprintf(`{"token":%q}`, makeFakeJWT(t, map[string]any{
				testClaimAccess: []any{},
			})),
			wantSentinel: ErrRegistryProjectNotFound,
		},
		{
			name:        "http 200 harbor target repo with empty actions means project not found",
			tokenStatus: http.StatusOK,
			tokenBody: fmt.Sprintf(`{"token":%q}`, makeFakeJWT(t, map[string]any{
				testClaimAccess: []map[string]any{
					{testClaimType: testScopeRepo, testClaimName: testRepoPath, testClaimActions: []string{}},
				},
			})),
			wantSentinel: ErrRegistryProjectNotFound,
		},
		{
			name:        "http 200 multi-scope jwt missing target repo means project not found",
			tokenStatus: http.StatusOK,
			tokenBody: fmt.Sprintf(`{"token":%q}`, makeFakeJWT(t, map[string]any{
				testClaimAccess: []map[string]any{
					{testClaimType: testScopeRepo, testClaimName: "public/base", testClaimActions: []string{testActionPull}},
				},
			})),
			extraPullRepos: []string{"public/base"},
			wantSentinel:   ErrRegistryProjectNotFound,
		},
		{
			name:         "http 401 unauthorized",
			tokenStatus:  http.StatusUnauthorized,
			tokenBody:    `{"details":"invalid credentials"}`,
			wantSentinel: ErrRegistryAuthFailed,
		},
		{
			name:         "http 403 forbidden without not found",
			tokenStatus:  http.StatusForbidden,
			tokenBody:    `{"errors":[{"code":"DENIED","message":"requested access to the resource is denied"}]}`,
			wantSentinel: ErrRegistryAuthFailed,
		},
		{
			name:        "http 200 jwt with pull only denies push",
			tokenStatus: http.StatusOK,
			tokenBody: fmt.Sprintf(`{"token":%q}`, makeFakeJWT(t, map[string]any{
				testClaimAccess: []map[string]any{
					{testClaimType: testScopeRepo, testClaimName: testRepoPath, testClaimActions: []string{testActionPull}},
				},
			})),
			wantSentinel: ErrRegistryAuthFailed,
		},
		{
			name:          "http 503 transient error is retryable",
			tokenStatus:   http.StatusServiceUnavailable,
			tokenBody:     `upstream unavailable`,
			wantRetryable: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var srv *httptest.Server
			srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case testV2Path:
					w.Header().Set("WWW-Authenticate",
						fmt.Sprintf(`Bearer realm="%s/service/token",service="harbor-registry"`, srv.URL))
					w.WriteHeader(http.StatusUnauthorized)
				case testTokenPath:
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.tokenStatus)
					_, _ = w.Write([]byte(tc.tokenBody))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			host := strings.TrimPrefix(srv.URL, "https://")
			caFile := writeServerCAFile(t, srv)
			credFile := writeDockerConfigFile(t, t.TempDir(), host, "robot$devbox", "secret", true)

			ex, err := NewTokenExchanger(ExchangeOptions{
				CredentialsFile: credFile,
				CAFile:          caFile,
				AllowLoopback:   true,
			})
			if err != nil {
				t.Fatalf("NewTokenExchanger: %v", err)
			}
			defer ex.CloseIdleConnections()

			_, err = ex.MintRepoPushToken(context.Background(), TokenRequest{
				Repository:            host + "/team-a/my-devbox",
				ExtraPullRepositories: tc.extraPullRepos,
			})
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if tc.wantSentinel != nil && !errors.Is(err, tc.wantSentinel) {
				t.Fatalf("err = %v, want errors.Is(_, %v)", err, tc.wantSentinel)
			}
			if tc.wantRetryable && (errors.Is(err, ErrRegistryProjectNotFound) || errors.Is(err, ErrRegistryAuthFailed)) {
				t.Fatalf("expected retryable error, got sentinel error: %v", err)
			}
		})
	}
}

func TestTokenExchangerRejectsDowngradeCrossHostRealmAndRedirects(t *testing.T) {
	var evilHits atomic.Int32
	evilSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		evilHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	t.Run("rejects HTTP downgrade in WWW-Authenticate realm", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			httpRealm := strings.Replace(srv.URL, "https://", "http://", 1) + "/service/token"
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s",service="harbor"`, httpRealm))
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()

		host := strings.TrimPrefix(srv.URL, "https://")
		ex, err := NewTokenExchanger(ExchangeOptions{
			CredentialsFile: writeDockerConfigFile(t, t.TempDir(), host, "robot", "pw", true),
			CAFile:          writeServerCAFile(t, srv),
			AllowLoopback:   true,
		})
		if err != nil {
			t.Fatalf("NewTokenExchanger: %v", err)
		}
		_, err = ex.MintRepoPushToken(context.Background(), TokenRequest{Repository: host + "/team-a/app"})
		if !errors.Is(err, ErrRegistryAuthFailed) || !strings.Contains(err.Error(), "https") {
			t.Fatalf("expected HTTP downgrade rejection, got %v", err)
		}
	})

	t.Run("rejects cross-host realm without leaking credentials", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/service/token",service="harbor"`, evilSrv.URL))
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()

		host := strings.TrimPrefix(srv.URL, "https://")
		ex, err := NewTokenExchanger(ExchangeOptions{
			CredentialsFile: writeDockerConfigFile(t, t.TempDir(), host, "robot", "pw", true),
			CAFile:          writeServerCAFile(t, srv),
			AllowLoopback:   true,
		})
		if err != nil {
			t.Fatalf("NewTokenExchanger: %v", err)
		}
		_, err = ex.MintRepoPushToken(context.Background(), TokenRequest{Repository: host + "/team-a/app"})
		if !errors.Is(err, ErrRegistryAuthFailed) || !strings.Contains(err.Error(), "cross-host") {
			t.Fatalf("expected cross-host realm rejection, got %v", err)
		}
		if evilHits.Load() != 0 {
			t.Fatalf("cross-host realm server was contacted %d times; credentials must never be sent cross-host", evilHits.Load())
		}
	})

	t.Run("rejects cross-host redirect on /service/token without leaking credentials", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case testV2Path:
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/service/token",service="harbor"`, srv.URL))
				w.WriteHeader(http.StatusUnauthorized)
			case testTokenPath:
				http.Redirect(w, r, evilSrv.URL+"/steal", http.StatusFound)
			}
		}))
		defer srv.Close()

		host := strings.TrimPrefix(srv.URL, "https://")
		ex, err := NewTokenExchanger(ExchangeOptions{
			CredentialsFile: writeDockerConfigFile(t, t.TempDir(), host, "robot", "pw", true),
			CAFile:          writeServerCAFile(t, srv),
			AllowLoopback:   true,
		})
		if err != nil {
			t.Fatalf("NewTokenExchanger: %v", err)
		}
		_, err = ex.MintRepoPushToken(context.Background(), TokenRequest{Repository: host + "/team-a/app"})
		if err == nil || !strings.Contains(err.Error(), "redirect") {
			t.Fatalf("expected redirect rejection, got %v", err)
		}
		if evilHits.Load() != 0 {
			t.Fatalf("redirect target was contacted %d times", evilHits.Load())
		}
	})

	t.Run("rejects HTTPS-to-HTTP redirect on /v2/", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpTarget := strings.Replace(srv.URL, "https://", "http://", 1) + "/v2/"
			http.Redirect(w, r, httpTarget, http.StatusMovedPermanently)
		}))
		defer srv.Close()

		host := strings.TrimPrefix(srv.URL, "https://")
		ex, err := NewTokenExchanger(ExchangeOptions{
			CredentialsFile: writeDockerConfigFile(t, t.TempDir(), host, "robot", "pw", true),
			CAFile:          writeServerCAFile(t, srv),
			AllowLoopback:   true,
		})
		if err != nil {
			t.Fatalf("NewTokenExchanger: %v", err)
		}
		_, err = ex.MintRepoPushToken(context.Background(), TokenRequest{Repository: host + "/team-a/app"})
		if err == nil || !strings.Contains(err.Error(), "downgrade") {
			t.Fatalf("expected HTTPS-to-HTTP downgrade rejection, got %v", err)
		}
	})

	t.Run("blocks loopback when AllowLoopback is false", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()

		host := strings.TrimPrefix(srv.URL, "https://")
		ex, err := NewTokenExchanger(ExchangeOptions{
			CredentialsFile: writeDockerConfigFile(t, t.TempDir(), host, "robot", "pw", true),
			CAFile:          writeServerCAFile(t, srv),
			AllowLoopback:   false,
		})
		if err != nil {
			t.Fatalf("NewTokenExchanger: %v", err)
		}
		_, err = ex.MintRepoPushToken(context.Background(), TokenRequest{Repository: host + "/team-a/app"})
		if err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Fatalf("expected loopback rejection, got %v", err)
		}
	})

	t.Run("rejects untrusted TLS cert when CAFile is omitted and rejects invalid CAFile", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()

		host := strings.TrimPrefix(srv.URL, "https://")
		credFile := writeDockerConfigFile(t, t.TempDir(), host, "robot", "pw", true)

		ex, err := NewTokenExchanger(ExchangeOptions{
			CredentialsFile: credFile,
			AllowLoopback:   true,
		})
		if err != nil {
			t.Fatalf("NewTokenExchanger: %v", err)
		}
		if _, err := ex.MintRepoPushToken(context.Background(), TokenRequest{Repository: host + "/team-a/app"}); err == nil {
			t.Fatal("expected TLS verification error without CAFile")
		}

		badCA := filepath.Join(t.TempDir(), "bad.crt")
		if err := os.WriteFile(badCA, []byte("not-a-pem-cert"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewTokenExchanger(ExchangeOptions{
			CredentialsFile: credFile,
			CAFile:          badCA,
		}); err == nil {
			t.Fatal("expected error for invalid CAFile")
		}
	})

	t.Run("rejects cross-registry ExtraPullRepositories", func(t *testing.T) {
		ex, err := NewTokenExchanger(ExchangeOptions{
			CredentialsFile: writeDockerConfigFile(t, t.TempDir(), "cr.example.com:7443", "robot", "pw", true),
		})
		if err != nil {
			t.Fatalf("NewTokenExchanger: %v", err)
		}
		_, err = ex.MintRepoPushToken(context.Background(), TokenRequest{
			Repository:            "cr.example.com:7443/team-a/app",
			ExtraPullRepositories: []string{"other.example.com/team-a/base"},
		})
		if err == nil || !strings.Contains(err.Error(), "belongs to registry") {
			t.Fatalf("expected cross-registry ExtraPullRepositories error, got %v", err)
		}
	})
}

func TestSplitRepositoryAndMarshalDockerConfigJSON(t *testing.T) {
	reg, path, err := SplitRepository("cr.dev1.bz1.paratera.com:7443/team-a/my-devbox")
	if err != nil {
		t.Fatalf("SplitRepository: %v", err)
	}
	if reg != "cr.dev1.bz1.paratera.com:7443" || path != testRepoPath {
		t.Fatalf("got (%q, %q), want (cr.dev1.bz1.paratera.com:7443, team-a/my-devbox)", reg, path)
	}

	for _, bad := range []string{
		"",
		"cr.example.com/team-a/app:v1",
		"cr.example.com/team-a/app@sha256:1234",
		"cr.example.com/team-a/../team-b/app",
		"https://cr.example.com/team-a/app",
		"cr.example.com/team-a/app?foo=bar",
	} {
		if _, _, err := SplitRepository(bad); err == nil {
			t.Errorf("SplitRepository(%q) = nil, want error", bad)
		}
	}

	if _, err := MarshalDockerConfigJSON("", "tok"); err == nil {
		t.Error("expected error for empty registry")
	}
	if _, err := MarshalDockerConfigJSON("cr.example.com", ""); err == nil {
		t.Error("expected error for empty token")
	}
	if _, err := MarshalDockerConfigJSON("cr.example.com", "tok\nwith-newline"); err == nil {
		t.Error("expected error for control char in token")
	}
}

func TestTokenGrantsRepositoryPullAndIPv6CanonicalHost(t *testing.T) {
	makeJWT := func(payload string) string {
		hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
		body := base64.RawURLEncoding.EncodeToString([]byte(payload))
		return hdr + "." + body + ".sig"
	}

	singleRepoPushJWT := makeJWT(`{"access":[{"type":"repository","name":"team-a/my-app","actions":["pull","push"]}]}`)
	if !TokenGrantsRepositoryPull(singleRepoPushJWT, "team-a/my-app") {
		t.Fatal("expected TokenGrantsRepositoryPull=true for matching repository")
	}
	if TokenGrantsRepositoryPull(singleRepoPushJWT, "library/pytorch") {
		t.Fatal("expected TokenGrantsRepositoryPull=false for unrelated public base repository on same registry")
	}
	if !TokenGrantsRepositoryPull("opaque-non-jwt-token", "library/pytorch") {
		t.Fatal("expected opaque non-JWT token to assume pull allowed conservatively")
	}

	if got := canonicalRegistryHost("https://[fd00::1]/v2/"); got != "[fd00::1]" {
		t.Fatalf("canonicalRegistryHost(portless IPv6) = %q, want [fd00::1]", got)
	}
	if got := canonicalRegistryHost("[fd00::1]:5000"); got != "[fd00::1]:5000" {
		t.Fatalf("canonicalRegistryHost(IPv6:5000) = %q, want [fd00::1]:5000", got)
	}
}
