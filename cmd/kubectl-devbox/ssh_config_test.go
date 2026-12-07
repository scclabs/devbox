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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseSSHEndpoint(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		raw     string
		want    sshTarget
		wantErr bool
	}{
		{
			name: "gateway URI with custom port",
			raw:  "ssh://pytorch-ml-1234abcd@gw.example.com:2222",
			want: sshTarget{User: "pytorch-ml-1234abcd", Host: testGWHost, Port: "2222"},
		},
		{
			name: "gateway URI default port 22",
			raw:  "ssh://alice@gw.example.com",
			want: sshTarget{User: "alice", Host: testGWHost, Port: "22"},
		},
		{
			name: "gateway URI without user defaults to root",
			raw:  "ssh://gw.example.com:2200",
			want: sshTarget{User: defaultSSHUser, Host: testGWHost, Port: "2200"},
		},
		{
			name: "IPv6 host with port",
			raw:  "ssh://dev@[::1]:2222",
			want: sshTarget{User: testDevToken, Host: "::1", Port: "2222"},
		},
		{
			name: "schemeless user@host:port",
			raw:  "dev@10.0.0.5:2222",
			want: sshTarget{User: testDevToken, Host: "10.0.0.5", Port: "2222"},
		},
		{
			name:    "empty endpoint",
			raw:     "   ",
			wantErr: true,
		},
		{
			name:    "non-ssh scheme",
			raw:     "https://gw.example.com:443",
			wantErr: true,
		},
		{
			name:    "invalid port out of range",
			raw:     "ssh://root@gw.example.com:70000",
			wantErr: true,
		},
		{
			name:    "leading dash user rejected against option injection",
			raw:     "ssh://-oProxyCommand=id@gw.example.com:22",
			wantErr: true,
		},
		{
			name:    "leading dash host rejected against option injection",
			raw:     "ssh://root@-oProxyCommand=id:22",
			wantErr: true,
		},
		{
			name:    "newline injection rejected",
			raw:     "ssh://root@gw.example.com:22\nProxyCommand id",
			wantErr: true,
		},
		{
			name:    "url-encoded @ in user rejected",
			raw:     "ssh://alice%40evil.com@gw.example.com:22",
			wantErr: true,
		},
		{
			name:    "url-encoded percent token expansion in user rejected",
			raw:     "ssh://root%25h@gw.example.com:22",
			wantErr: true,
		},
		{
			name:    "url-encoded quote in user rejected",
			raw:     "ssh://root%22x@gw.example.com:22",
			wantErr: true,
		},
		{
			name:    "url-encoded wildcard in host rejected",
			raw:     "ssh://root@gw%2aexample.com:22",
			wantErr: true,
		},
		{
			name:    "non-ASCII user rejected",
			raw:     "ssh://%c3%bcser@gw.example.com:22",
			wantErr: true,
		},
		{
			name:    "plus sign in port rejected",
			raw:     "ssh://root@gw.example.com:+22",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseSSHEndpoint(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseSSHEndpoint(%q) = %+v, want error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseSSHEndpoint(%q): %v", tc.raw, err)
			}
			if got != tc.want {
				t.Errorf("parseSSHEndpoint(%q) = %+v, want %+v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestSplitSSHExtraArgs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		extra    []string
		wantOpts []string
		wantCmd  []string
	}{
		{
			name: "empty",
		},
		{
			name:    "remote command only",
			extra:   []string{testNvidiaSMI, "-L"},
			wantCmd: []string{testNvidiaSMI, "-L"},
		},
		{
			name:     "ssh flags only",
			extra:    []string{"-v", "-L", testForwardSpec, "-i", "/tmp/id_ed25519"},
			wantOpts: []string{"-v", "-L", testForwardSpec, "-i", "/tmp/id_ed25519"},
		},
		{
			name:     "flags followed by remote command",
			extra:    []string{"-i", "/tmp/key", "-t", "tmux", "attach"},
			wantOpts: []string{"-i", "/tmp/key", "-t"},
			wantCmd:  []string{"tmux", "attach"},
		},
		{
			name:     "double dash stops option parsing",
			extra:    []string{"-v", "--", "-weird-cmd"},
			wantOpts: []string{"-v"},
			wantCmd:  []string{"-weird-cmd"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotOpts, gotCmd := splitSSHExtraArgs(tc.extra)
			if !slices.Equal(gotOpts, tc.wantOpts) {
				t.Errorf("opts = %v, want %v", gotOpts, tc.wantOpts)
			}
			if !slices.Equal(gotCmd, tc.wantCmd) {
				t.Errorf("cmd = %v, want %v", gotCmd, tc.wantCmd)
			}
		})
	}
}

func TestSSHConfigBlockIdempotency(t *testing.T) {
	t.Parallel()

	cfgPath := filepath.Join(t.TempDir(), ".ssh", "config")
	target1 := sshTarget{User: "ml-team-box-1234", Host: testGWHost, Port: "2222"}

	// First write creates directory + file with 0600 permissions.
	if err := writeSSHConfigFile(cfgPath, testNS, testBoxName, target1); err != nil {
		t.Fatalf("first writeSSHConfigFile: %v", err)
	}
	firstBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read first config: %v", err)
	}
	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("stat config: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("file mode = %o, want 0600", perm)
	}
	content := string(firstBytes)
	for _, want := range []string{
		testBeginMarker,
		"Host devbox-pytorch",
		"HostName gw.example.com",
		"Port 2222",
		"User ml-team-box-1234",
		"HostKeyAlias devbox-ml-team-pytorch",
		"# END DEVBOX ml-team/pytorch",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("config missing %q:\n%s", want, content)
		}
	}

	// Second write with identical target must be byte-for-byte identical.
	if err := writeSSHConfigFile(cfgPath, testNS, testBoxName, target1); err != nil {
		t.Fatalf("second writeSSHConfigFile: %v", err)
	}
	secondBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read second config: %v", err)
	}
	if string(secondBytes) != content {
		t.Fatalf("second write was not idempotent:\ngot:\n%s\nwant:\n%s", string(secondBytes), content)
	}

	// Add an unrelated user host and a second DevBox block, then update the first in-place.
	customHost := "Host github.com\n  User git\n  IdentityFile ~/.ssh/id_ed25519\n"
	if err := os.WriteFile(cfgPath, append([]byte(customHost+"\n"), secondBytes...), 0o600); err != nil {
		t.Fatalf("seed custom host: %v", err)
	}

	otherTarget := sshTarget{User: defaultSSHUser, Host: loopbackAddr, Port: "2223"}
	if err := writeSSHConfigFile(cfgPath, "team-b", "trainer", otherTarget); err != nil {
		t.Fatalf("write second devbox: %v", err)
	}

	updatedTarget1 := sshTarget{User: "ml-team-box-9999", Host: "gw2.example.com", Port: "2200"}
	if err := writeSSHConfigFile(cfgPath, testNS, testBoxName, updatedTarget1); err != nil {
		t.Fatalf("update first devbox: %v", err)
	}

	finalRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read final config: %v", err)
	}
	finalContent := string(finalRaw)
	if strings.Count(finalContent, testBeginMarker) != 1 {
		t.Errorf("expected exactly 1 ml-team/pytorch block:\n%s", finalContent)
	}
	if !strings.Contains(finalContent, "Host github.com") {
		t.Errorf("unrelated Host github.com was lost:\n%s", finalContent)
	}
	if !strings.Contains(finalContent, "HostName gw2.example.com") || !strings.Contains(finalContent, "Port 2200") {
		t.Errorf("first devbox block not updated in place:\n%s", finalContent)
	}
	if strings.Contains(finalContent, testGWHost) {
		t.Errorf("stale host remained after update:\n%s", finalContent)
	}
	if !strings.Contains(finalContent, "# BEGIN DEVBOX team-b/trainer") ||
		!strings.Contains(finalContent, "Port 2223") {
		t.Errorf("second devbox block was clobbered:\n%s", finalContent)
	}
}

func TestSSHConfigRejectsMalformedMarkersAndInjection(t *testing.T) {
	t.Parallel()

	block, err := renderSSHConfigBlock(defaultNamespace, testDemoBox, sshTarget{
		User: defaultSSHUser, Host: loopbackAddr, Port: "2222",
	})
	if err != nil {
		t.Fatalf("renderSSHConfigBlock: %v", err)
	}

	// Unclosed begin marker must error rather than corrupting user config.
	unclosed := "Host foo\n# BEGIN DEVBOX default/demo\nHost devbox-demo\n"
	if _, err := upsertSSHConfigContent(unclosed, defaultNamespace, testDemoBox, block); err == nil {
		t.Fatalf("expected error on unclosed marker")
	}

	// Orphan end marker must error.
	orphanEnd := "# END DEVBOX default/demo\n"
	if _, err := upsertSSHConfigContent(orphanEnd, defaultNamespace, testDemoBox, block); err == nil {
		t.Fatalf("expected error on orphan end marker")
	}

	// Directive injection via newline in host must be rejected.
	if _, err := renderSSHConfigBlock(defaultNamespace, testDemoBox, sshTarget{
		User: defaultSSHUser, Host: "gw.example.com\nProxyCommand evil", Port: "22",
	}); err == nil {
		t.Fatalf("expected error on newline injection in host")
	}

	// Strict allowlists must reject SSH metacharacters and non-ASCII in user/host.
	for _, badUser := range []string{
		"a@b", "a%h", `a"b`, "a'b", "a=b", "a*b", "a?b", `a\b`, "a:b", "üser",
	} {
		if _, err := renderSSHConfigBlock(defaultNamespace, testDemoBox, sshTarget{
			User: badUser, Host: testGWHost, Port: "22",
		}); err == nil {
			t.Errorf("expected error for unsafe SSH user %q", badUser)
		}
	}
	for _, badHost := range []string{
		"a@b", "gw%h.com", `gw"x`, "gw'x", "gw=x", "gw*.com", "gw?.com", `gw\x`, "gw.exämple.com",
	} {
		if _, err := renderSSHConfigBlock(defaultNamespace, testDemoBox, sshTarget{
			User: defaultSSHUser, Host: badHost, Port: "22",
		}); err == nil {
			t.Errorf("expected error for unsafe SSH host %q", badHost)
		}
	}

	// Namespace and DevBox name must satisfy DNS-1123 validation.
	for _, badNS := range []string{"Default", "ns/evil", "ns*", "-ns", "a.b"} {
		if _, err := renderSSHConfigBlock(badNS, testDemoBox, sshTarget{
			User: defaultSSHUser, Host: testGWHost, Port: "22",
		}); err == nil {
			t.Errorf("expected error for non-DNS-1123 namespace %q", badNS)
		}
	}
	for _, badName := range []string{"Demo", "demo*", "demo%h", "-demo", "demo/bad"} {
		if _, err := renderSSHConfigBlock(defaultNamespace, badName, sshTarget{
			User: defaultSSHUser, Host: testGWHost, Port: "22",
		}); err == nil {
			t.Errorf("expected error for non-DNS-1123 devbox name %q", badName)
		}
	}
}

func TestValidatePortForwardSpec(t *testing.T) {
	t.Parallel()

	for _, valid := range []string{"8080", "2222:22", "0:8080", "65535:65535"} {
		if err := validatePortForwardSpec(valid); err != nil {
			t.Errorf("validatePortForwardSpec(%q) unexpected error: %v", valid, err)
		}
	}
	for _, invalid := range []string{
		"", ":80", "80:", "1:2:3", "--kubeconfig=/etc/shadow",
		"-1:80", "+80:80", "70000:80", "80:0", "80:70000", "80:http",
	} {
		if err := validatePortForwardSpec(invalid); err == nil {
			t.Errorf("validatePortForwardSpec(%q) = nil, want error", invalid)
		}
	}
}
