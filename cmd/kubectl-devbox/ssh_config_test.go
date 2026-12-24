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
	"sync"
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
			extra:    []string{"-v", "-L", testForwardSpec, "-i", testSSHKeyPath},
			wantOpts: []string{"-v", "-L", testForwardSpec, "-i", testSSHKeyPath},
		},
		{
			name:     "flags followed by remote command",
			extra:    []string{"-i", "/tmp/key", "-t", testCmdTmux, testCmdAttach},
			wantOpts: []string{"-i", "/tmp/key", "-t"},
			wantCmd:  []string{testCmdTmux, testCmdAttach},
		},
		{
			name:     "double dash stops option parsing",
			extra:    []string{"-v", "--", "-weird-cmd"},
			wantOpts: []string{"-v"},
			wantCmd:  []string{"-weird-cmd"},
		},
		{
			name:     "bundled short flags with separate value",
			extra:    []string{testFlagVL, testForwardSpec, testNvidiaSMI},
			wantOpts: []string{testFlagVL, testForwardSpec},
			wantCmd:  []string{testNvidiaSMI},
		},
		{
			name:     "bundled short flags with inline attached value",
			extra:    []string{testFlagVL + testForwardSpec, testNvidiaSMI},
			wantOpts: []string{testFlagVL + testForwardSpec},
			wantCmd:  []string{testNvidiaSMI},
		},
		{
			name:     "multi-flag bundle ending in identity flag",
			extra:    []string{"-vti", testSSHKeyPath, testCmdTmux, testCmdAttach},
			wantOpts: []string{"-vti", testSSHKeyPath},
			wantCmd:  []string{testCmdTmux, testCmdAttach},
		},
		{
			name:     "inline option value does not scan later flag letters",
			extra:    []string{"-oBatchMode=yes", "-i" + testSSHKeyPath, testCmdHostname},
			wantOpts: []string{"-oBatchMode=yes", "-i" + testSSHKeyPath},
			wantCmd:  []string{testCmdHostname},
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
	target1 := sshTarget{User: testSSHConfigUser, Host: testGWHost, Port: "2222"}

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
		"Host " + testHostAlias,
		"HostName gw.example.com",
		"Port 2222",
		"User ml-team-box-1234",
		"HostKeyAlias " + testHostAlias,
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
	if err := writeSSHConfigFile(cfgPath, "team-b", testBoxName, otherTarget); err != nil {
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
	if !strings.Contains(finalContent, "Host "+testHostAlias) ||
		!strings.Contains(finalContent, "HostName gw2.example.com") ||
		!strings.Contains(finalContent, "Port 2200") {
		t.Errorf("first devbox block not updated in place:\n%s", finalContent)
	}
	if strings.Contains(finalContent, testGWHost) {
		t.Errorf("stale host remained after update:\n%s", finalContent)
	}
	if !strings.Contains(finalContent, "# BEGIN DEVBOX team-b/pytorch") ||
		!strings.Contains(finalContent, "Host devbox.team-b.pytorch") ||
		!strings.Contains(finalContent, "Port 2223") {
		t.Errorf("second devbox block was clobbered or collided across namespaces:\n%s", finalContent)
	}
}

func TestSSHHostAliasBijective(t *testing.T) {
	t.Parallel()

	a1 := sshHostAlias("team-a", "dev")
	a2 := sshHostAlias("team", "a-dev")
	if a1 != "devbox.team-a.dev" || a2 != "devbox.team.a-dev" {
		t.Fatalf("unexpected aliases: got (%q, %q)", a1, a2)
	}
	if a1 == a2 {
		t.Fatalf("aliases collided: %q", a1)
	}

	cfgPath := filepath.Join(t.TempDir(), "config")
	t1 := sshTarget{User: "u1", Host: testGWHost, Port: "2222"}
	t2 := sshTarget{User: "u2", Host: testGWHost, Port: "2223"}
	if err := writeSSHConfigFile(cfgPath, "team-a", "dev", t1); err != nil {
		t.Fatalf("write team-a/dev: %v", err)
	}
	if err := writeSSHConfigFile(cfgPath, "team", "a-dev", t2); err != nil {
		t.Fatalf("write team/a-dev: %v", err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	content := string(raw)
	for _, want := range []string{
		"Host devbox.team-a.dev",
		"HostKeyAlias devbox.team-a.dev",
		"Host devbox.team.a-dev",
		"HostKeyAlias devbox.team.a-dev",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("config missing %q:\n%s", want, content)
		}
	}
}

func TestWriteSSHConfigFileSymlinkPreservation(t *testing.T) {
	t.Parallel()

	target := sshTarget{User: testSSHConfigUser, Host: testGWHost, Port: "2222"}

	t.Run("preserves relative symlink to existing target", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sshDir := filepath.Join(root, ".ssh")
		dotfilesDir := filepath.Join(root, "dotfiles")
		if err := os.MkdirAll(sshDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dotfilesDir, 0o700); err != nil {
			t.Fatal(err)
		}
		realPath := filepath.Join(dotfilesDir, "ssh_config")
		if err := os.WriteFile(realPath, []byte("Host existing\n  User git\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(sshDir, "config")
		if err := os.Symlink(filepath.Join("..", "dotfiles", "ssh_config"), linkPath); err != nil {
			t.Fatal(err)
		}

		if err := writeSSHConfigFile(linkPath, testNS, testBoxName, target); err != nil {
			t.Fatalf("writeSSHConfigFile via symlink: %v", err)
		}

		linkInfo, err := os.Lstat(linkPath)
		if err != nil {
			t.Fatalf("lstat link: %v", err)
		}
		if linkInfo.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected %s to remain a symlink after update", linkPath)
		}
		raw, err := os.ReadFile(realPath)
		if err != nil {
			t.Fatalf("read target file: %v", err)
		}
		content := string(raw)
		if !strings.Contains(content, "Host existing") ||
			!strings.Contains(content, "Host "+testHostAlias) {
			t.Errorf("unexpected target content:\n%s", content)
		}
	})

	t.Run("handles dangling relative symlink chain", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sshDir := filepath.Join(root, ".ssh")
		if err := os.MkdirAll(sshDir, 0o700); err != nil {
			t.Fatal(err)
		}
		hop1 := filepath.Join(sshDir, "config")
		hop2 := filepath.Join(sshDir, "config.next")
		if err := os.Symlink("config.next", hop1); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("..", "dotfiles", "nested", "ssh_config"), hop2); err != nil {
			t.Fatal(err)
		}

		if err := writeSSHConfigFile(hop1, testNS, testBoxName, target); err != nil {
			t.Fatalf("writeSSHConfigFile via dangling symlink chain: %v", err)
		}

		for _, lp := range []string{hop1, hop2} {
			info, err := os.Lstat(lp)
			if err != nil {
				t.Fatalf("lstat %s: %v", lp, err)
			}
			if info.Mode()&os.ModeSymlink == 0 {
				t.Errorf("expected %s to remain a symlink", lp)
			}
		}
		realPath := filepath.Join(root, "dotfiles", "nested", "ssh_config")
		raw, err := os.ReadFile(realPath)
		if err != nil {
			t.Fatalf("read newly created symlink target: %v", err)
		}
		if !strings.Contains(string(raw), "Host "+testHostAlias) {
			t.Errorf("unexpected content at dangling target:\n%s", string(raw))
		}
	})

	t.Run("rejects directory target directly and via symlink", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		dirTarget := filepath.Join(root, "adir")
		if err := os.MkdirAll(dirTarget, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeSSHConfigFile(dirTarget, testNS, testBoxName, target); err == nil ||
			!strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("direct directory error = %v, want not a regular file", err)
		}
		linkToDir := filepath.Join(root, "link-to-dir")
		if err := os.Symlink(dirTarget, linkToDir); err != nil {
			t.Fatal(err)
		}
		if err := writeSSHConfigFile(linkToDir, testNS, testBoxName, target); err == nil ||
			!strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("symlink to directory error = %v, want not a regular file", err)
		}
	})

	t.Run("rejects symlink cycle exceeding hop limit", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		linkA := filepath.Join(root, "a")
		linkB := filepath.Join(root, "b")
		if err := os.Symlink("b", linkA); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("a", linkB); err != nil {
			t.Fatal(err)
		}

		err := writeSSHConfigFile(linkA, testNS, testBoxName, target)
		if err == nil {
			t.Fatal("expected error for symlink cycle")
		}
		if !strings.Contains(err.Error(), "too many symlink hops") {
			t.Errorf("unexpected error: %v", err)
		}
	})
}

func TestParsePortForwardLine(t *testing.T) {
	t.Parallel()

	cases := []struct {
		line     string
		wantPort int
		wantOK   bool
	}{
		{line: "Forwarding from 127.0.0.1:43210 -> 22", wantPort: 43210, wantOK: true},
		{line: "Forwarding from 127.0.0.1:43210 -> 2222", wantPort: 43210, wantOK: true},
		{line: "Forwarding from 127.0.0.1:43210 -> 8080\r", wantPort: 43210, wantOK: true},
		{line: "Forwarding from [::1]:51234 -> 22\r", wantPort: 0, wantOK: false},
		{line: "Forwarding from 0.0.0.0:43210 -> 22", wantPort: 0, wantOK: false},
		{line: "Forwarding from 127.0.0.1:43210 -> 0", wantPort: 0, wantOK: false},
		{line: "Forwarding from 127.0.0.1:43210 -> 70000", wantPort: 0, wantOK: false},
		{line: "Forwarding from 127.0.0.1:43210 -> ssh", wantPort: 0, wantOK: false},
		{line: "Forwarding from 127.0.0.1:43210 -> +22", wantPort: 0, wantOK: false},
		{line: "Forwarding from 127.0.0.1:0 -> 22", wantPort: 0, wantOK: false},
		{line: "Forwarding from 127.0.0.1:70000 -> 22", wantPort: 0, wantOK: false},
		{line: "Handling connection for 43210", wantPort: 0, wantOK: false},
		{line: "", wantPort: 0, wantOK: false},
	}
	for _, tc := range cases {
		gotPort, gotOK := parsePortForwardLine(tc.line)
		if gotPort != tc.wantPort || gotOK != tc.wantOK {
			t.Errorf("parsePortForwardLine(%q) = (%d, %v), want (%d, %v)",
				tc.line, gotPort, gotOK, tc.wantPort, tc.wantOK)
		}
	}

	// portForwardPortWatcher skips non-IPv4 loopback lines and picks the IPv4 line with targetPort.
	w := newPortForwardPortWatcher()
	_, _ = w.Write([]byte("Forwarding from [::1]:51234 -> 2222\nForwarding from 127.0.0.1:43210 -> 2222\n"))
	select {
	case port := <-w.readyCh:
		if port != 43210 {
			t.Errorf("watcher port = %d, want 43210", port)
		}
	default:
		t.Fatal("expected watcher to report port 43210")
	}
}

func TestLockedBufferBoundedCap(t *testing.T) {
	t.Parallel()

	var buf lockedBuffer
	chunk := []byte(strings.Repeat("A", 10*1024))
	for range 10 {
		n, err := buf.Write(chunk)
		if err != nil || n != len(chunk) {
			t.Fatalf("Write() = (%d, %v), want (%d, nil)", n, err, len(chunk))
		}
	}
	if got := len(buf.String()); got != maxLockedBufferBytes {
		t.Fatalf("buffer len = %d, want %d", got, maxLockedBufferBytes)
	}

	// Subsequent writes past cap must succeed without growing the buffer.
	extra := []byte("trailing-discarded")
	n, err := buf.Write(extra)
	if err != nil || n != len(extra) {
		t.Fatalf("post-cap Write() = (%d, %v), want (%d, nil)", n, err, len(extra))
	}
	if strings.Contains(buf.String(), "trailing-discarded") || len(buf.String()) != maxLockedBufferBytes {
		t.Fatalf("buffer grew or overwrote past cap: len=%d", len(buf.String()))
	}

	// Concurrent writers and readers must be race-free and stay bounded.
	var conc lockedBuffer
	var wg sync.WaitGroup
	payload := []byte(strings.Repeat("x", 4096))
	for range 8 {
		wg.Go(func() {
			for range 10 {
				_, _ = conc.Write(payload)
				_ = conc.String()
			}
		})
	}
	wg.Wait()
	if got := len(conc.String()); got != maxLockedBufferBytes {
		t.Fatalf("concurrent buffer len = %d, want %d", got, maxLockedBufferBytes)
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

	for _, valid := range []string{"8080", testSSHForwardDefault, "0:8080", "65535:65535"} {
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

func TestBuildSSHProxyCommandEscapesPercentAndNormalizesRelativeKubeconfig(t *testing.T) {
	t.Parallel()
	cmd, err := buildSSHProxyCommand(globalOptions{
		kubeconfig: "./dev%20kube.yaml",
		context:    "team%h-ctx",
	}, "team-a", "box1", true)
	if err != nil {
		t.Fatalf("buildSSHProxyCommand: %v", err)
	}
	if !strings.Contains(cmd, "%%20kube.yaml") || !strings.Contains(cmd, "team%%h-ctx") {
		t.Fatalf("expected OpenSSH percent escaping (%%%%) in ProxyCommand, got: %s", cmd)
	}
	if strings.Contains(cmd, "'./") {
		t.Fatalf("expected relative --kubeconfig resolved to absolute path, got: %s", cmd)
	}
}
