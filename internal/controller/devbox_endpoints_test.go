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
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const testAccessDomain = "dev.example.com"

func endpointTestBox(namespace, name string) *devpilotv1alpha1.DevBox {
	return &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Access: devpilotv1alpha1.DevBoxAccess{
				SSH: &devpilotv1alpha1.SSHAccess{Enabled: true, Username: "root"},
				Ports: []devpilotv1alpha1.DevBoxPort{
					{Name: "api", Port: 3000, Protocol: ProtocolHTTP},
					{Name: "infer", Port: 50051, Protocol: ProtocolGRPC},
				},
			},
		},
	}
}

func TestAccessEndpointsRequirePublicConfiguration(t *testing.T) {
	box := endpointTestBox("team-a", "demo")
	if got := accessEndpointsFor(box, Config{InitImage: testInit}); got != nil {
		t.Fatalf("empty access config published %+v, want nil", got)
	}
	if got := accessEndpointsFor(box, Config{AccessDomain: testAccessDomain}); got == nil || got.SSH != "" || len(got.Ports) != 2 {
		t.Fatalf("domain-only config = %+v, want ports without ssh", got)
	}
}

func TestAccessEndpointsPublishSSHAndPorts(t *testing.T) {
	box := endpointTestBox("team-a", "demo")
	got := accessEndpointsFor(box, Config{
		AccessDomain:     testAccessDomain,
		AccessScheme:     "https",
		AccessPublicPort: 7443,
		AccessSSHHost:    "gw.example.com:2222",
	})
	if got == nil {
		t.Fatal("accessEndpointsFor returned nil")
	}
	if want := "team-a-demo@gw.example.com:2222"; got.SSH != want {
		t.Fatalf("ssh = %q, want %q", got.SSH, want)
	}
	if want := "https://api-demo-team-a.dev.example.com:7443/"; got.Ports["api"] != want {
		t.Fatalf("api = %q, want %q", got.Ports["api"], want)
	}
	if want := "grpcs://infer-demo-team-a.dev.example.com:7443/"; got.Ports["infer"] != want {
		t.Fatalf("infer = %q, want %q", got.Ports["infer"], want)
	}
}

func TestAccessEndpointsHTTPAndDefaultPorts(t *testing.T) {
	box := endpointTestBox("team-a", "demo")
	got := accessEndpointsFor(box, Config{AccessDomain: testAccessDomain, AccessScheme: "http", AccessPublicPort: 443})
	if got.Ports["api"] != "http://api-demo-team-a.dev.example.com:443/" {
		t.Fatalf("api = %q", got.Ports["api"])
	}
	got = accessEndpointsFor(box, Config{AccessDomain: testAccessDomain, AccessPublicPort: 443})
	if got.Ports["api"] != "https://api-demo-team-a.dev.example.com/" {
		t.Fatalf("default https port not omitted: %q", got.Ports["api"])
	}
}

func TestAccessEndpointsAreBoundedAndStable(t *testing.T) {
	box := endpointTestBox(strings.Repeat("n", 40), strings.Repeat("d", 40))
	got := accessEndpointsFor(box, Config{
		AccessDomain:  testAccessDomain,
		AccessSSHHost: "gw.example.com",
	})
	if len(got.SSH) > maxPublishedSSHUsernameLen+len("@gw.example.com") {
		t.Fatalf("ssh endpoint %q exceeds the username bound", got.SSH)
	}
	if again := accessEndpointsFor(box, Config{AccessDomain: testAccessDomain, AccessSSHHost: "gw.example.com"}); again.SSH != got.SSH {
		t.Fatalf("ssh endpoint is not deterministic: %q vs %q", got.SSH, again.SSH)
	}
	for _, url := range got.Ports {
		host, _, _ := strings.Cut(strings.TrimPrefix(url, DefaultAccessScheme+"://"), ":")
		label, _, _ := strings.Cut(host, ".")
		if len(label) > maxPublishedDNSLabelLen {
			t.Fatalf("dns label %q exceeds %d characters", label, maxPublishedDNSLabelLen)
		}
	}
}

func TestConfigValidatesAccessFlags(t *testing.T) {
	base := Config{InitImage: testInit, AccessScheme: "ftp"}
	if err := base.Validate(); err == nil {
		t.Fatal("invalid access scheme accepted")
	}
	base = Config{InitImage: testInit, AccessPublicPort: 70000}
	if err := base.Validate(); err == nil {
		t.Fatal("out-of-range public port accepted")
	}
	base = Config{InitImage: testInit, AccessDomain: "https://dev.example.com"}
	if err := base.Validate(); err == nil {
		t.Fatal("access domain with scheme accepted")
	}
	base = Config{InitImage: testInit, AccessSSHHost: "ssh://gw.example.com"}
	if err := base.Validate(); err == nil {
		t.Fatal("access SSH host with scheme accepted")
	}
}
