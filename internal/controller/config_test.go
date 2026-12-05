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

package controller

import (
	"reflect"
	"testing"
	"time"
)

const testInitImage = "ghcr.io/scclabs/devbox-init:v0.1.0"

func TestParseSnapshotClassMapping(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		raw     string
		want    map[string]string
		wantErr bool
	}{
		{
			name: "empty input yields empty map",
			raw:  "",
			want: map[string]string{},
		},
		{
			name: "blank input yields empty map",
			raw:  "   ",
			want: map[string]string{},
		},
		{
			name: "single pair",
			raw:  "block-nvme=csi-rbdplugin-snapclass",
			want: map[string]string{testStorageClassNVMe: testSnapshotClassRBD},
		},
		{
			name: "multiple pairs with whitespace and trailing comma",
			raw:  " block-nvme = csi-rbdplugin-snapclass , block-vast-cs=vast-snapshot-cs , ",
			want: map[string]string{
				testStorageClassNVMe: testSnapshotClassRBD,
				testStorageClassVast: testSnapshotClassVast,
			},
		},
		{
			name: "duplicate identical pair is accepted",
			raw:  "block-nvme=csi-rbdplugin-snapclass,block-nvme=csi-rbdplugin-snapclass",
			want: map[string]string{testStorageClassNVMe: testSnapshotClassRBD},
		},
		{
			name:    "missing separator is rejected",
			raw:     testStorageClassNVMe,
			wantErr: true,
		},
		{
			name:    "empty storage class is rejected",
			raw:     "=csi-rbdplugin-snapclass",
			wantErr: true,
		},
		{
			name:    "empty snapshot class is rejected",
			raw:     "block-nvme=",
			wantErr: true,
		},
		{
			name:    "conflicting mappings for one storage class are rejected",
			raw:     "block-nvme=a,block-nvme=b",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseSnapshotClassMapping(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ParseSnapshotClassMapping(%q) = %v, want error", tt.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseSnapshotClassMapping(%q) returned unexpected error: %v", tt.raw, err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("ParseSnapshotClassMapping(%q) = %v, want %v", tt.raw, got, tt.want)
			}
		})
	}
}

func TestConfigSnapshotClass(t *testing.T) {
	t.Parallel()

	cfg := Config{DefaultSnapshotClasses: map[string]string{testStorageClassNVMe: testSnapshotClassRBD}}

	got, err := cfg.SnapshotClass(testStorageClassNVMe)
	if err != nil {
		t.Fatalf("SnapshotClass("+testStorageClassNVMe+") returned unexpected error: %v", err)
	}
	if got != testSnapshotClassRBD {
		t.Fatalf("SnapshotClass("+testStorageClassNVMe+") = %q, want %q", got, testSnapshotClassRBD)
	}

	if _, err := cfg.SnapshotClass(testStorageClassVast); err == nil {
		t.Fatal("SnapshotClass(block-vast-cs) = nil error, want error for unconfigured storage class")
	}
	if _, err := cfg.SnapshotClass(""); err == nil {
		t.Fatal("SnapshotClass(\"\") = nil error, want error for empty storage class")
	}
}

func TestConfigSnapshotClassMappingIsStable(t *testing.T) {
	t.Parallel()

	cfg := Config{DefaultSnapshotClasses: map[string]string{
		testStorageClassVast: testSnapshotClassVast,
		testStorageClassNVMe: testSnapshotClassRBD,
	}}
	want := "block-nvme=csi-rbdplugin-snapclass,block-vast-cs=vast-snapshot-cs"
	for range 20 {
		if got := cfg.SnapshotClassMapping(); got != want {
			t.Fatalf("SnapshotClassMapping() = %q, want %q", got, want)
		}
	}
}

func TestConfigValidate(t *testing.T) {
	t.Parallel()

	if err := (Config{InitImage: testInitImage}).Validate(); err != nil {
		t.Fatalf("Validate() with init image returned unexpected error: %v", err)
	}
	if err := (Config{InitImage: "  "}).Validate(); err == nil {
		t.Fatal("Validate() without init image returned nil error, want error")
	}
}

func TestConfigBuildNamespaceSuffix(t *testing.T) {
	t.Parallel()

	if got := (Config{}).BuildNamespaceSuffixMode(); got != "" {
		t.Fatalf("BuildNamespaceSuffixMode() = %q, want empty when isolation is off", got)
	}
	if got := (Config{BuildNamespaceSuffix: "  "}).BuildNamespaceSuffixMode(); got != "" {
		t.Fatalf("BuildNamespaceSuffixMode() = %q, want empty for blank input", got)
	}
	if got := (Config{BuildNamespaceSuffix: BuildNamespaceSuffixDefault}).BuildNamespaceSuffixMode(); got != BuildNamespaceSuffixDefault {
		t.Fatalf("BuildNamespaceSuffixMode() = %q, want %q", got, BuildNamespaceSuffixDefault)
	}

	base := Config{InitImage: testInitImage}
	for _, suffix := range []string{BuildNamespaceSuffixDefault, "-ci", "build"} {
		withSuffix := base
		withSuffix.BuildNamespaceSuffix = suffix
		if err := withSuffix.Validate(); err != nil {
			t.Fatalf("Validate() with suffix %q returned unexpected error: %v", suffix, err)
		}
	}
	for _, suffix := range []string{"-build/extra", " build", "foo:bar"} {
		withSuffix := base
		withSuffix.BuildNamespaceSuffix = suffix
		if err := withSuffix.Validate(); err == nil {
			t.Fatalf("Validate() with suffix %q returned nil error, want error", suffix)
		}
	}
}

func TestConfigPrewarmNamespaceOrDefault(t *testing.T) {
	t.Setenv("DEVBOX_NAMESPACE", "")
	if got := (Config{}).PrewarmNamespaceOrDefault(); got != DefaultPrewarmNamespace {
		t.Fatalf("PrewarmNamespaceOrDefault() = %q, want %q", got, DefaultPrewarmNamespace)
	}

	t.Setenv("DEVBOX_NAMESPACE", "operator-ns")
	if got := (Config{}).PrewarmNamespaceOrDefault(); got != "operator-ns" {
		t.Fatalf("PrewarmNamespaceOrDefault() = %q, want operator-ns", got)
	}

	if got := (Config{PrewarmNamespace: "custom-prewarm"}).PrewarmNamespaceOrDefault(); got != "custom-prewarm" {
		t.Fatalf("PrewarmNamespaceOrDefault() = %q, want custom-prewarm", got)
	}
}

func TestParsePrepullThreshold(t *testing.T) {
	t.Parallel()

	tests := []struct {
		raw     string
		want    int64
		wantErr bool
	}{
		{raw: "", want: 0},
		{raw: "0", want: 0},
		{raw: "20Gi", want: 20 << 30},
		{raw: "512Mi", want: 512 << 20},
		{raw: "-1Gi", wantErr: true},
		{raw: "not-a-size", wantErr: true},
	}
	for _, tc := range tests {
		got, err := ParsePrepullThreshold(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("ParsePrepullThreshold(%q) = %d, want error", tc.raw, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParsePrepullThreshold(%q) error = %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("ParsePrepullThreshold(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}

	cfg := Config{InitImage: testInitImage, PrepullThresholdBytes: -1}
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate() accepted negative PrepullThresholdBytes")
	}
}

func TestConfigCommitFreezeWindow(t *testing.T) {
	if got := (Config{}).CommitFreezeWindow(); got != DefaultCommitFreezeTimeout {
		t.Errorf("CommitFreezeWindow() = %s, want the %s default", got, DefaultCommitFreezeTimeout)
	}
	if got := (Config{CommitFreezeTimeout: 5 * time.Second}).CommitFreezeWindow(); got != 5*time.Second {
		t.Errorf("CommitFreezeWindow() = %s, want 5s", got)
	}
	if err := (Config{InitImage: "init", CommitFreezeTimeout: -time.Second}).Validate(); err == nil {
		t.Error("Validate() accepted a negative freeze timeout")
	}
}

func TestConfigRetentionDays(t *testing.T) {
	t.Parallel()

	if got := (Config{}).RetentionDays(); got != DefaultRetentionDays {
		t.Fatalf("RetentionDays() default = %d, want %d", got, DefaultRetentionDays)
	}
	zero := int32(0)
	if got := (Config{RetentionDaysAfterStop: &zero}).RetentionDays(); got != 0 {
		t.Fatalf("RetentionDays(0) = %d, want 0", got)
	}
	seven := int32(7)
	if got := (Config{RetentionDaysAfterStop: &seven}).RetentionDays(); got != 7 {
		t.Fatalf("RetentionDays(7) = %d, want 7", got)
	}
	if err := (Config{InitImage: testInitImage, RetentionDaysAfterStop: &zero}).Validate(); err != nil {
		t.Fatalf("Validate() rejected 0 retention days: %v", err)
	}
	neg := int32(-1)
	if err := (Config{InitImage: testInitImage, RetentionDaysAfterStop: &neg}).Validate(); err == nil {
		t.Fatal("Validate() accepted negative retentionDaysAfterStop")
	}
}

const (
	testRootOnlyPingGroupRange = "0 0"
	testDockerLabelKey         = "devbox.scclabs.dev/docker"
	testDockerLabelVal         = "enabled"
	testGPUModelVal            = "a100"
)

func TestConfigPingGroupRange(t *testing.T) {
	t.Parallel()

	if got := (Config{}).EffectivePingGroupRange(); got != DefaultPingGroupRange {
		t.Fatalf("EffectivePingGroupRange() default = %q, want %q", got, DefaultPingGroupRange)
	}

	tests := []struct {
		raw     string
		want    string
		wantErr bool
	}{
		{raw: "", want: ""},
		{raw: "   ", want: ""},
		{raw: testRootOnlyPingGroupRange, want: testRootOnlyPingGroupRange},
		{raw: DisablePingGroupRange, want: DisablePingGroupRange},
		{raw: "  1   0 ", want: DisablePingGroupRange},
		{raw: DefaultPingGroupRange, want: DefaultPingGroupRange},
		{raw: "  0   65534 ", want: "0 65534"},
		{raw: "1000", wantErr: true},
		{raw: "0 1 2", wantErr: true},
		{raw: "-1 0", wantErr: true},
		{raw: "2 0", wantErr: true},
		{raw: "100 50", wantErr: true},
		{raw: "0 2147483648", wantErr: true},
		{raw: "root wheel", wantErr: true},
	}
	for _, tc := range tests {
		got, err := ParsePingGroupRange(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("ParsePingGroupRange(%q) = %q, want error", tc.raw, got)
			}
			raw := tc.raw
			cfg := Config{InitImage: testInitImage, PingGroupRange: &raw}
			if err := cfg.Validate(); err == nil {
				t.Fatalf("Validate() accepted invalid PingGroupRange %q", tc.raw)
			}
			if eff := cfg.EffectivePingGroupRange(); eff != "" {
				t.Fatalf("EffectivePingGroupRange(%q) = %q, want empty fail-safe", tc.raw, eff)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParsePingGroupRange(%q) error = %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("ParsePingGroupRange(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		raw := tc.raw
		cfg := Config{InitImage: testInitImage, PingGroupRange: &raw}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate() rejected valid PingGroupRange %q: %v", tc.raw, err)
		}
		if eff := cfg.EffectivePingGroupRange(); eff != tc.want {
			t.Fatalf("EffectivePingGroupRange(%q) = %q, want %q", tc.raw, eff, tc.want)
		}
	}
}

func TestConfigDockerOptions(t *testing.T) {
	t.Parallel()

	if got := (Config{}).EffectiveDockerStorageLimit(); got != DefaultDockerStorageLimit {
		t.Fatalf("EffectiveDockerStorageLimit() default = %q, want %q", got, DefaultDockerStorageLimit)
	}
	if got := (Config{DockerStorageLimit: " 80Gi "}).EffectiveDockerStorageLimit(); got != "80Gi" {
		t.Fatalf("EffectiveDockerStorageLimit(80Gi) = %q, want 80Gi", got)
	}
	for _, bad := range []string{"not-a-quantity", "0", "-10Gi"} {
		if err := (Config{InitImage: testInitImage, DockerStorageLimit: bad}).Validate(); err == nil {
			t.Fatalf("Validate() accepted invalid DockerStorageLimit %q", bad)
		}
	}

	sel, err := ParseNodeSelector(" " + testDockerLabelKey + " = " + testDockerLabelVal + " , gpu=" + testGPUModelVal + " ")
	if err != nil {
		t.Fatalf("ParseNodeSelector() error = %v", err)
	}
	want := map[string]string{testDockerLabelKey: testDockerLabelVal, "gpu": testGPUModelVal}
	if !reflect.DeepEqual(sel, want) {
		t.Fatalf("ParseNodeSelector() = %v, want %v", sel, want)
	}
	if empty, err := ParseNodeSelector("   "); err != nil || empty != nil {
		t.Fatalf("ParseNodeSelector(blank) = (%v, %v), want (nil, nil)", empty, err)
	}
	for _, bad := range []string{"missing-equals", "=val", "key=", "a=1,a=2"} {
		if _, err := ParseNodeSelector(bad); err == nil {
			t.Fatalf("ParseNodeSelector(%q) succeeded, want error", bad)
		}
	}
}
