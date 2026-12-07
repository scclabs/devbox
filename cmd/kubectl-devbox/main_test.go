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
	"bytes"
	"context"
	"errors"
	"flag"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

func TestParseGlobalPrefix(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		args        []string
		wantOpts    globalOptions
		wantRest    []string
		wantHelp    bool
		wantVersion bool
		wantErr     bool
	}{
		{
			name:     "empty args shows help",
			args:     nil,
			wantOpts: globalOptions{output: outputTable},
			wantHelp: true,
		},
		{
			name: "global flags before subcommand",
			args: []string{
				"-n", testNS, "--context=prod", "--kubeconfig", "/tmp/kc",
				"-o", outputJSON, testSubcmdList, "-A",
			},
			wantOpts: globalOptions{namespace: testNS, context: "prod", kubeconfig: "/tmp/kc", output: outputJSON},
			wantRest: []string{testSubcmdList, "-A"},
		},
		{
			name:     "long namespace inline",
			args:     []string{"--namespace=team-b", subcmdStatus, testMyBox},
			wantOpts: globalOptions{namespace: "team-b", output: outputTable},
			wantRest: []string{subcmdStatus, testMyBox},
		},
		{
			name:     "help flag",
			args:     []string{testFlagHelp},
			wantOpts: globalOptions{output: outputTable},
			wantHelp: true,
		},
		{
			name:        "version flag",
			args:        []string{"--version"},
			wantOpts:    globalOptions{output: outputTable},
			wantVersion: true,
		},
		{
			name:    "unknown flag before subcommand",
			args:    []string{"--unknown", testSubcmdList},
			wantErr: true,
		},
		{
			name:    "missing value for namespace",
			args:    []string{"-n"},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts, rest, showHelp, showVersion, err := parseGlobalPrefix(tc.args)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if opts != tc.wantOpts {
				t.Errorf("opts = %+v, want %+v", opts, tc.wantOpts)
			}
			if !slices.Equal(rest, tc.wantRest) {
				t.Errorf("rest = %v, want %v", rest, tc.wantRest)
			}
			if showHelp != tc.wantHelp {
				t.Errorf("showHelp = %v, want %v", showHelp, tc.wantHelp)
			}
			if showVersion != tc.wantVersion {
				t.Errorf("showVersion = %v, want %v", showVersion, tc.wantVersion)
			}
		})
	}
}

func TestParseSubcommandFlagsReordering(t *testing.T) {
	t.Parallel()

	a := &app{stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}}
	opts := globalOptions{namespace: "initial", output: outputTable}
	fs := a.newFlagSet("test", "test <name> [flags]", &opts)

	var (
		wait bool
		tail int
		tags stringSliceFlag
	)
	fs.BoolVar(&wait, flagWait, false, "wait")
	fs.IntVar(&tail, "tail", 0, "tail")
	fs.Var(&tags, "tag", "tags")

	args := []string{
		testMyBox, testFlagWait, "-n", "override", "--tail", "-1",
		testFlagTag, "v1,v2", "--tag=v3", "-o", outputYAML,
		"--", "-L", testForwardSpec, "-n", "not-namespace",
	}
	pos, dashArgs, err := parseSubcommandFlags(fs, args)
	if err != nil {
		t.Fatalf("parseSubcommandFlags: %v", err)
	}
	if !slices.Equal(pos, []string{testMyBox}) {
		t.Errorf("pos = %v, want [mybox]", pos)
	}
	wantDash := []string{"-L", testForwardSpec, "-n", "not-namespace"}
	if !slices.Equal(dashArgs, wantDash) {
		t.Errorf("dashArgs = %v, want %v", dashArgs, wantDash)
	}
	if !wait {
		t.Errorf("wait = false, want true")
	}
	if tail != -1 {
		t.Errorf("tail = %d, want -1", tail)
	}
	if opts.namespace != "override" {
		t.Errorf("namespace = %q, want override", opts.namespace)
	}
	if opts.output != outputYAML {
		t.Errorf("output = %q, want yaml", opts.output)
	}
	if !slices.Equal(tags.values, []string{"v1", "v2", "v3"}) {
		t.Errorf("tags = %v, want [v1 v2 v3]", tags.values)
	}
}

func TestParseSubcommandFlagsHelpAndErrors(t *testing.T) {
	t.Parallel()

	a := &app{stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}}
	opts := globalOptions{output: outputTable}
	fs := a.newFlagSet(testSubcmdStart, "start <name>", &opts)

	_, _, err := parseSubcommandFlags(fs, []string{testMyBox, testFlagHelp})
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("expected flag.ErrHelp, got %v", err)
	}

	fs2 := a.newFlagSet(testSubcmdStart, "start <name>", &opts)
	_, _, err = parseSubcommandFlags(fs2, []string{testMyBox, "--nonexistent"})
	if err == nil {
		t.Fatalf("expected error for unknown flag")
	}
}

func TestRootHelpVersionAndUnknownCommand(t *testing.T) {
	t.Parallel()

	t.Run("root help", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		a := &app{stdout: &stdout, stderr: &stderr}
		if code := a.run(context.Background(), nil); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if !strings.Contains(stdout.String(), "kubectl-devbox") || !strings.Contains(stdout.String(), subcmdSnapshot) {
			t.Errorf("unexpected root usage: %s", stdout.String())
		}
	})

	t.Run("help subcommand", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		a := &app{stdout: &stdout, stderr: &stderr}
		if code := a.run(context.Background(), []string{testSubcmdHelp, sshBin}); code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%s", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "--write-ssh-config") ||
			!strings.Contains(stdout.String(), "devbox.<namespace>.<name>") {
			t.Errorf("expected ssh help text, got: %s", stdout.String())
		}

		stdout.Reset()
		stderr.Reset()
		if code := a.run(context.Background(), []string{testSubcmdHelp, subcmdCommit}); code != 0 {
			t.Fatalf("commit help exit code = %d, want 0; stderr=%s", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "Rebase DevBox onto the committed image after push") ||
			strings.Contains(stdout.String(), "offline only") {
			t.Errorf("unexpected commit --rebase help text: %s", stdout.String())
		}
	})

	t.Run("version subcommand", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		a := &app{stdout: &stdout, stderr: &stderr}
		if code := a.run(context.Background(), []string{testSubcmdVersion}); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if !strings.Contains(stdout.String(), "kubectl-devbox ") {
			t.Errorf("unexpected version output: %q", stdout.String())
		}
	})

	t.Run("unknown command exits 2", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		a := &app{stdout: &stdout, stderr: &stderr}
		if code := a.run(context.Background(), []string{"bogus"}); code != 2 {
			t.Fatalf("exit code = %d, want 2", code)
		}
		if !strings.Contains(stderr.String(), `unknown command "bogus"`) {
			t.Errorf("unexpected stderr: %q", stderr.String())
		}
	})
}

func TestFormattingHelpers(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	if got := formatAge(time.Time{}, now); got != dash {
		t.Errorf("zero age = %q, want %q", got, dash)
	}
	if got := formatAge(now.Add(-45*time.Second), now); got != "45s" {
		t.Errorf("45s age = %q", got)
	}
	if got := formatAge(now.Add(-15*time.Minute), now); got != "15m" {
		t.Errorf("15m age = %q", got)
	}
	if got := formatAge(now.Add(-5*time.Hour), now); got != "5h" {
		t.Errorf("5h age = %q", got)
	}
	if got := formatAge(now.Add(-72*time.Hour), now); got != "3d" {
		t.Errorf("3d age = %q", got)
	}

	if got := formatUsageSeconds(0); got != "0s" {
		t.Errorf("0s usage = %q", got)
	}
	if got := formatUsageSeconds(3665); got != "1h1m5s" {
		t.Errorf("3665s usage = %q", got)
	}
	if got := formatBytes(2 * 1024 * 1024 * 1024); got != "2.00GiB" {
		t.Errorf("2GiB = %q", got)
	}

	conds := []metav1.Condition{{Type: devpilotv1alpha1.ConditionReady, Status: metav1.ConditionTrue}}
	if got := readyConditionStatus(conds); got != "True" {
		t.Errorf("readyConditionStatus = %q, want True", got)
	}
	if got := readyConditionStatus(nil); got != dash {
		t.Errorf("empty readyConditionStatus = %q, want %q", got, dash)
	}
}

func TestFormatObjectNameBoundsDNS1123Length(t *testing.T) {
	t.Parallel()

	longName := strings.Repeat("a", 60)
	got := formatObjectName(longName, subcmdSnapshot, "1234abcd")
	if len(got) > 63 {
		t.Fatalf("name length = %d, want <= 63 (%q)", len(got), got)
	}
	if !strings.HasSuffix(got, "-snapshot-1234abcd") {
		t.Errorf("unexpected suffix: %q", got)
	}

	trailingDash := strings.Repeat("b", 44) + "---"
	got2 := formatObjectName(trailingDash, subcmdSnapshot, "1234abcd")
	if strings.Contains(got2, "--") {
		t.Errorf("name should not contain double hyphen at truncation boundary: %q", got2)
	}
}

func TestBuildKubectlBaseArgs(t *testing.T) {
	t.Parallel()

	got := buildKubectlBaseArgs(globalOptions{kubeconfig: "/etc/kc", context: testDevToken}, testNS)
	want := []string{"--kubeconfig=/etc/kc", "--context=dev", "--namespace=ml-team"}
	if !slices.Equal(got, want) {
		t.Errorf("buildKubectlBaseArgs = %v, want %v", got, want)
	}
}

func TestCLISchemeOnceValueMinimalTypes(t *testing.T) {
	t.Parallel()

	s1 := cliScheme()
	s2 := cliScheme()
	if s1 != s2 {
		t.Fatalf("cliScheme() did not return singleton instance")
	}
	for _, obj := range []struct {
		name string
		gvk  schema.GroupVersionKind
	}{
		{"PVC", corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaim")},
		{"DevBox", devpilotv1alpha1.GroupVersion.WithKind("DevBox")},
		{"DevBoxOperation", devpilotv1alpha1.GroupVersion.WithKind("DevBoxOperation")},
		{"DevBoxCommit", devpilotv1alpha1.GroupVersion.WithKind("DevBoxCommit")},
		{"DevBoxTemplate", devpilotv1alpha1.GroupVersion.WithKind("DevBoxTemplate")},
	} {
		if !s1.Recognizes(obj.gvk) {
			t.Errorf("cliScheme() missing expected type %s (%v)", obj.name, obj.gvk)
		}
	}
	appsDeploy := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	if s1.Recognizes(appsDeploy) {
		t.Errorf("cliScheme() unexpectedly registered full client-go type %v", appsDeploy)
	}
}
