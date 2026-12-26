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

package main

import (
	"flag"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/types"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/controller"
)

const (
	testInitImageArg   = "--devbox-init-image=ghcr.io/scclabs/devbox-init:v1"
	testSSHGWNamespace = "sshgw-system"
)

func TestManagerFlagsDefaultsAndNewHardeningFlags(t *testing.T) {
	t.Setenv("DEVBOX_WAKE_AUTH_TOKEN", "")
	t.Setenv("WAKE_AUTH_TOKEN", "")
	t.Setenv("DEVBOX_NAMESPACE", "")

	fs := flag.NewFlagSet("manager", flag.ContinueOnError)
	var flags managerFlags
	flags.bind(fs)

	if err := fs.Parse([]string{testInitImageArg}); err != nil {
		t.Fatalf("Parse(defaults) error = %v", err)
	}
	cfg, err := flags.buildOperatorConfig()
	if err != nil {
		t.Fatalf("buildOperatorConfig(defaults) error = %v", err)
	}
	if cfg.RetentionReclaimMode() != controller.ReclaimDelete {
		t.Fatalf("default RetentionReclaimMode = %q, want %q", cfg.RetentionReclaimMode(), controller.ReclaimDelete)
	}
	if cfg.EffectiveRetentionTrashLabel() != controller.LabelExpireAt {
		t.Fatalf("default EffectiveRetentionTrashLabel = %q, want %q",
			cfg.EffectiveRetentionTrashLabel(), controller.LabelExpireAt)
	}
	if cfg.EffectiveInstanceTypeLabel() != devpilotv1alpha1.LabelInstanceType {
		t.Fatalf("default EffectiveInstanceTypeLabel = %q, want %q",
			cfg.EffectiveInstanceTypeLabel(), devpilotv1alpha1.LabelInstanceType)
	}
	if cfg.WakeAuthToken != "" {
		t.Fatalf("default WakeAuthToken = %q, want empty", cfg.WakeAuthToken)
	}
	if fs.Lookup("commit-freeze-timeout") != nil {
		t.Fatal("deprecated --commit-freeze-timeout flag must be removed")
	}

	fs2 := flag.NewFlagSet("manager-custom", flag.ContinueOnError)
	var custom managerFlags
	custom.bind(fs2)
	err = fs2.Parse([]string{
		testInitImageArg,
		"--retention-reclaim=trash",
		"--retention-trash-label=custom.example.com/expire-at",
		"--target-arch=arm64",
		"--access-tcp-host=tcp.example.com",
		"--access-tcp-public-port=15432",
		"--allowed-internal-registries=registry.devbox.svc:5000,*.corp.internal",
		"--enable-tenant-network-policy=true",
		"--tenant-netpol-gateway-namespaces=gw-http,gw-ssh",
		"--tenant-netpol-gateway-pod-selector=app=gateway,tier=edge",
		"--tenant-netpol-blocked-cidrs=10.96.0.0/12",
		"--tenant-netpol-allowed-internal-cidrs=10.243.147.247/32",
		"--tenant-netpol-allowed-egress-namespaces=ingress-nginx,harbor",
		"--tenant-netpol-skip-namespace-label-keys=platform.example.com/netpol-managed",
		"--allowed-pod-labels=kueue.x-k8s.io/queue-name,team.example.com/tier",
		"--instance-type-label=flavor.example.com/type",
		"--rdma-allowed-networks=rdma-net,kube-system/roce-net",
	})
	if err != nil {
		t.Fatalf("Parse(custom) error = %v", err)
	}
	t.Setenv("DEVBOX_WAKE_AUTH_TOKEN", "env-secret-token")
	cfg2, err := custom.buildOperatorConfig()
	if err != nil {
		t.Fatalf("buildOperatorConfig(custom) error = %v", err)
	}
	if cfg2.RetentionReclaimMode() != controller.ReclaimTrash ||
		cfg2.EffectiveRetentionTrashLabel() != "custom.example.com/expire-at" ||
		cfg2.EffectiveArch() != "arm64" ||
		cfg2.AccessTCPHost != "tcp.example.com" ||
		cfg2.AccessTCPPublicPort != 15432 ||
		cfg2.WakeAuthToken != "env-secret-token" ||
		cfg2.EffectiveInstanceTypeLabel() != "flavor.example.com/type" ||
		!slices.Equal(cfg2.AllowedInternalRegistries, []string{"registry.devbox.svc:5000", "*.corp.internal"}) ||
		!slices.Equal(cfg2.TenantNetPolGatewayNamespaces, []string{"gw-http", "gw-ssh"}) ||
		cfg2.TenantNetPolGatewayPodSelector["app"] != "gateway" ||
		!slices.Equal(cfg2.TenantNetPolBlockedCIDRs, []string{"10.96.0.0/12"}) ||
		!slices.Equal(cfg2.TenantNetPolAllowedInternalCIDRs, []string{"10.243.147.247/32"}) ||
		!slices.Equal(cfg2.TenantNetPolAllowedEgressNamespaces, []string{"ingress-nginx", "harbor"}) ||
		!slices.Equal(cfg2.TenantNetPolSkipNamespaceLabelKeys, []string{"platform.example.com/netpol-managed"}) ||
		!slices.Equal(cfg2.AllowedPodLabels, []string{"kueue.x-k8s.io/queue-name", "team.example.com/tier"}) ||
		!slices.Equal(cfg2.RDMAAllowedNetworks, []string{"rdma-net", "kube-system/roce-net"}) {
		t.Fatalf("unexpected custom config: %+v", cfg2)
	}
}

func TestResolveWakeAuthTokenPrecedence(t *testing.T) {
	t.Setenv("DEVBOX_WAKE_AUTH_TOKEN", "primary-env")
	t.Setenv("WAKE_AUTH_TOKEN", "legacy-env")
	if got := resolveWakeAuthToken("flag-token"); got != "flag-token" {
		t.Fatalf("flag precedence = %q, want flag-token", got)
	}
	if got := resolveWakeAuthToken(""); got != "primary-env" {
		t.Fatalf("DEVBOX_WAKE_AUTH_TOKEN precedence = %q, want primary-env", got)
	}
	t.Setenv("DEVBOX_WAKE_AUTH_TOKEN", "")
	if got := resolveWakeAuthToken(""); got != "legacy-env" {
		t.Fatalf("WAKE_AUTH_TOKEN fallback = %q, want legacy-env", got)
	}
}

func TestManagerFlagsWakeCredentialScope(t *testing.T) {
	t.Setenv("DEVBOX_NAMESPACE", "")

	// Defaults: no legacy allowlist (fail-closed) and no scoped token Secret.
	fs := flag.NewFlagSet("manager-wake-defaults", flag.ContinueOnError)
	var defaults managerFlags
	defaults.bind(fs)
	if err := fs.Parse([]string{testInitImageArg}); err != nil {
		t.Fatalf("Parse(wake defaults) error = %v", err)
	}
	cfg, err := defaults.buildOperatorConfig()
	if err != nil {
		t.Fatalf("buildOperatorConfig(wake defaults) error = %v", err)
	}
	if len(cfg.WakeAuthTokenNamespaces) != 0 {
		t.Fatalf("default WakeAuthTokenNamespaces = %v, want empty (fail-closed)", cfg.WakeAuthTokenNamespaces)
	}
	if cfg.WakeScopedTokensSecretName != "" || cfg.WakeScopedTokensSecretNamespace != "" {
		t.Fatalf("default scoped token Secret = (%q, %q), want empty",
			cfg.WakeScopedTokensSecretName, cfg.WakeScopedTokensSecretNamespace)
	}

	// Explicit flags: the allowlist is trimmed and de-duplicated, and the
	// scoped token Secret keeps its explicit namespace.
	fs2 := flag.NewFlagSet("manager-wake-scope", flag.ContinueOnError)
	var scoped managerFlags
	scoped.bind(fs2)
	if err := fs2.Parse([]string{
		testInitImageArg,
		"--wake-auth-token-namespaces=team-a,team-b, team-a",
		"--wake-scoped-tokens-secret-name=devbox-wake-scoped-tokens",
		"--wake-scoped-tokens-secret-namespace=devbox-system",
	}); err != nil {
		t.Fatalf("Parse(wake scope) error = %v", err)
	}
	cfg2, err := scoped.buildOperatorConfig()
	if err != nil {
		t.Fatalf("buildOperatorConfig(wake scope) error = %v", err)
	}
	if !slices.Equal(cfg2.WakeAuthTokenNamespaces, []string{"team-a", "team-b"}) {
		t.Fatalf("WakeAuthTokenNamespaces = %v, want [team-a team-b]", cfg2.WakeAuthTokenNamespaces)
	}
	if cfg2.WakeScopedTokensSecretName != "devbox-wake-scoped-tokens" ||
		cfg2.WakeScopedTokensSecretNamespace != "devbox-system" {
		t.Fatalf("scoped token Secret = (%q, %q), want (devbox-wake-scoped-tokens, devbox-system)",
			cfg2.WakeScopedTokensSecretName, cfg2.WakeScopedTokensSecretNamespace)
	}
}

func TestWakeScopedTokensSecretNamespaceFollowsOperatorNamespace(t *testing.T) {
	t.Setenv("DEVBOX_NAMESPACE", "operator-ns")

	fs := flag.NewFlagSet("manager", flag.ContinueOnError)
	var flags managerFlags
	flags.bind(fs)
	if err := fs.Parse([]string{testInitImageArg, "--wake-scoped-tokens-secret-name=wake-scoped-tokens"}); err != nil {
		t.Fatalf("Parse(scoped tokens) error = %v", err)
	}
	cfg, err := flags.buildOperatorConfig()
	if err != nil {
		t.Fatalf("buildOperatorConfig(scoped tokens) error = %v", err)
	}
	if cfg.WakeScopedTokensSecretNamespace != "operator-ns" {
		t.Fatalf("WakeScopedTokensSecretNamespace = %q, want DEVBOX_NAMESPACE fallback %q",
			cfg.WakeScopedTokensSecretNamespace, "operator-ns")
	}

	fs2 := flag.NewFlagSet("manager-explicit", flag.ContinueOnError)
	var explicit managerFlags
	explicit.bind(fs2)
	if err := fs2.Parse([]string{
		testInitImageArg,
		"--wake-scoped-tokens-secret-name=wake-scoped-tokens",
		"--wake-scoped-tokens-secret-namespace=platform-system",
	}); err != nil {
		t.Fatalf("Parse(explicit scoped tokens namespace) error = %v", err)
	}
	cfg2, err := explicit.buildOperatorConfig()
	if err != nil {
		t.Fatalf("buildOperatorConfig(explicit scoped tokens namespace) error = %v", err)
	}
	if cfg2.WakeScopedTokensSecretNamespace != "platform-system" {
		t.Fatalf("WakeScopedTokensSecretNamespace = %q, want explicit flag value", cfg2.WakeScopedTokensSecretNamespace)
	}
}

func TestManagerFlagsSSHGatewaySectionAndTrustedKeys(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		args     []string
		wantSec  string
		wantKind string
		wantRef  types.NamespacedName
		wantErr  bool
	}{
		{
			name:     "secret prefix and section",
			args:     []string{"--access-ssh-section=ssh", "--ssh-gateway-trusted-keys=secret/sshgw-system/sshgw-identity"},
			wantSec:  "ssh",
			wantKind: controller.TrustedKeysKindSecret,
			wantRef:  types.NamespacedName{Namespace: testSSHGWNamespace, Name: "sshgw-identity"},
		},
		{
			name:     "configmap prefix",
			args:     []string{"--ssh-gateway-trusted-keys=configmap/sshgw-system/keys"},
			wantKind: controller.TrustedKeysKindConfigMap,
			wantRef:  types.NamespacedName{Namespace: testSSHGWNamespace, Name: "keys"},
		},
		{
			name:    "legacy unprefixed",
			args:    []string{"--ssh-gateway-trusted-keys=sshgw-system/keys"},
			wantRef: types.NamespacedName{Namespace: testSSHGWNamespace, Name: "keys"},
		},
		{
			name:    "invalid section",
			args:    []string{"--access-ssh-section=SSH_INVALID"},
			wantErr: true,
		},
		{
			name:    "invalid trusted keys prefix",
			args:    []string{"--ssh-gateway-trusted-keys=pod/sshgw-system/keys"},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fs := flag.NewFlagSet("manager-ssh", flag.ContinueOnError)
			var f managerFlags
			f.bind(fs)
			args := append([]string{testInitImageArg}, tc.args...)
			if err := fs.Parse(args); err != nil {
				t.Fatalf("Parse() error = %v", err)
			}
			cfg, err := f.buildOperatorConfig()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got cfg=%+v", cfg)
				}
				return
			}
			if err != nil {
				t.Fatalf("buildOperatorConfig() error = %v", err)
			}
			if cfg.AccessSSHSection != tc.wantSec ||
				cfg.SSHGatewayTrustedKeysKind != tc.wantKind ||
				cfg.SSHGatewayTrustedKeys != tc.wantRef {
				t.Fatalf("got (sec=%q, kind=%q, ref=%v), want (sec=%q, kind=%q, ref=%v)",
					cfg.AccessSSHSection, cfg.SSHGatewayTrustedKeysKind, cfg.SSHGatewayTrustedKeys,
					tc.wantSec, tc.wantKind, tc.wantRef)
			}
		})
	}
}

func TestManagerFlagsCommitTokenExchange(t *testing.T) {
	t.Parallel()

	fs := flag.NewFlagSet("manager-token-exchange", flag.ContinueOnError)
	var f managerFlags
	f.bind(fs)
	err := fs.Parse([]string{
		testInitImageArg,
		"--commit-push-auth-mode=token-exchange",
		"--commit-system-credentials-file=/etc/devbox/commit-push/.dockerconfigjson",
		"--commit-registry-ca-file=/etc/devbox/commit-ca/ca.crt",
		"--commit-pull-secret=imgbuild-registry-pull",
		"--commit-allowed-repositories=cr.example.com:7443/{namespace}/",
		"--commit-token-exchange-public-prefixes=cr.example.com:7443/public/",
	})
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	cfg, err := f.buildOperatorConfig()
	if err != nil {
		t.Fatalf("buildOperatorConfig() error = %v", err)
	}
	if cfg.EffectiveCommitPushAuthMode() != controller.CommitPushAuthModeTokenExchange ||
		cfg.CommitSystemCredentialsFile != "/etc/devbox/commit-push/.dockerconfigjson" ||
		cfg.CommitRegistryCAFile != "/etc/devbox/commit-ca/ca.crt" ||
		cfg.CommitPullSecret != "imgbuild-registry-pull" ||
		!slices.Equal(cfg.CommitAllowedRepositories, []string{"cr.example.com:7443/{namespace}/"}) ||
		!slices.Equal(cfg.CommitTokenExchangePublicPrefixes, []string{"cr.example.com:7443/public/"}) {
		t.Fatalf("unexpected token-exchange config: %+v", cfg)
	}

	// Fail-closed: token-exchange without {namespace} must fail startup validation.
	fsBad := flag.NewFlagSet("manager-token-exchange-bad", flag.ContinueOnError)
	var fBad managerFlags
	fBad.bind(fsBad)
	if err := fsBad.Parse([]string{
		testInitImageArg,
		"--commit-push-auth-mode=token-exchange",
		"--commit-system-credentials-file=/etc/devbox/commit-push/.dockerconfigjson",
		"--commit-allowed-repositories=cr.example.com:7443/shared/",
	}); err != nil {
		t.Fatalf("Parse(bad) error = %v", err)
	}
	if _, err := fBad.buildOperatorConfig(); err == nil {
		t.Fatal("expected buildOperatorConfig() to reject token-exchange without {namespace}")
	}
}

func TestManagerFlagsRegistryMirrors(t *testing.T) {
	t.Parallel()

	fs := flag.NewFlagSet("manager-mirrors", flag.ContinueOnError)
	var f managerFlags
	f.bind(fs)
	err := fs.Parse([]string{
		testInitImageArg,
		"--registry-mirrors=docker.io=cr.example.com:7443/proxy/docker.io,nvcr.io=https://cr.example.com:7443/proxy/nvcr.io/",
	})
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	cfg, err := f.buildOperatorConfig()
	if err != nil {
		t.Fatalf("buildOperatorConfig() error = %v", err)
	}
	got, mirrored := cfg.RewriteMirrorImage("nvcr.io/nvidia/pytorch:25.08-py3", false)
	if !mirrored || got != "cr.example.com:7443/proxy/nvcr.io/nvidia/pytorch:25.08-py3" {
		t.Fatalf("RewriteMirrorImage(nvcr) = (%q, %v)", got, mirrored)
	}
	gotDocker, mirroredDocker := cfg.RewriteMirrorImage("ubuntu:22.04", false)
	if !mirroredDocker || gotDocker != "cr.example.com:7443/proxy/docker.io/library/ubuntu:22.04" {
		t.Fatalf("RewriteMirrorImage(docker) = (%q, %v)", gotDocker, mirroredDocker)
	}

	fsBad := flag.NewFlagSet("manager-mirrors-bad", flag.ContinueOnError)
	var fBad managerFlags
	fBad.bind(fsBad)
	if err := fsBad.Parse([]string{
		testInitImageArg,
		"--registry-mirrors=nvcr.io=http://insecure.local/proxy/nvcr.io",
	}); err != nil {
		t.Fatalf("Parse(bad) error = %v", err)
	}
	if _, err := fBad.buildOperatorConfig(); err == nil {
		t.Fatal("expected buildOperatorConfig() to reject plain http:// registry mirror")
	}
}

func TestResolveLeaderElectionNamespace(t *testing.T) {
	t.Setenv("DEVBOX_NAMESPACE", "")
	if got := resolveLeaderElectionNamespace(); got != "" {
		t.Fatalf("resolveLeaderElectionNamespace() = %q, want empty", got)
	}

	t.Setenv("DEVBOX_NAMESPACE", "  devbox-system \n")
	if got := resolveLeaderElectionNamespace(); got != "devbox-system" {
		t.Fatalf("resolveLeaderElectionNamespace() = %q, want %q", got, "devbox-system")
	}
}

func TestManagerFlagsAutoPrewarmAndCommitOptimize(t *testing.T) {
	t.Parallel()

	fs := flag.NewFlagSet("manager-p1", flag.ContinueOnError)
	var f managerFlags
	f.bind(fs)
	err := fs.Parse([]string{
		testInitImageArg,
		"--auto-prewarm-enabled=true",
		"--auto-prewarm-mirror-only=false",
		"--auto-prewarm-min-size=8Gi",
		"--auto-prewarm-max-images=20",
		"--auto-prewarm-max-concurrency=4",
		"--auto-prewarm-ttl-hours=48",
		"--auto-prewarm-node-selector=pool=gpu,zone=az1",
		"--auto-prewarm-tolerations=nvidia.com/gpu:NoSchedule",
		"--commit-optimize-cpu-limit=6",
		"--commit-optimize-memory-limit=8Gi",
		"--commit-optimize-scratch-size-limit=200Gi",
	})
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	cfg, err := f.buildOperatorConfig()
	if err != nil {
		t.Fatalf("buildOperatorConfig() error = %v", err)
	}
	if !cfg.AutoPrewarmEnabled || cfg.EffectiveAutoPrewarmMirrorOnly() {
		t.Fatalf("unexpected auto prewarm flags: enabled=%v mirrorOnly=%v",
			cfg.AutoPrewarmEnabled, cfg.EffectiveAutoPrewarmMirrorOnly())
	}
	if cfg.EffectiveAutoPrewarmMinSizeBytes() != 8<<30 ||
		cfg.EffectiveAutoPrewarmMaxImages() != 20 ||
		cfg.EffectiveAutoPrewarmMaxConcurrency() != 4 ||
		cfg.EffectiveAutoPrewarmTTLHours() != 48 {
		t.Fatalf("unexpected auto prewarm sizing: %+v", cfg)
	}
	if cfg.AutoPrewarmNodeSelector["pool"] != "gpu" || cfg.AutoPrewarmNodeSelector["zone"] != "az1" {
		t.Fatalf("AutoPrewarmNodeSelector = %v", cfg.AutoPrewarmNodeSelector)
	}
	if len(cfg.AutoPrewarmTolerations) != 1 || cfg.AutoPrewarmTolerations[0].Key != "nvidia.com/gpu" {
		t.Fatalf("AutoPrewarmTolerations = %+v", cfg.AutoPrewarmTolerations)
	}
	optRes := cfg.EffectiveCommitResourcesForCommit(true)
	if optRes.Limits.Cpu().String() != "6" ||
		optRes.Limits.Memory().String() != "8Gi" ||
		optRes.Limits.StorageEphemeral().String() != "200Gi" {
		t.Fatalf("EffectiveCommitResourcesForCommit(true) = %+v", optRes.Limits)
	}
}
