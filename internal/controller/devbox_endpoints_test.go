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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const testAccessDomain = "dev.example.com"

func endpointTestBox(namespace, name string) *devpilotv1alpha1.DevBox {
	return &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Access: devpilotv1alpha1.DevBoxAccess{
				SSH: &devpilotv1alpha1.SSHAccess{AuthorizedKeys: []string{testUserKey}},
				Ports: []devpilotv1alpha1.DevBoxPort{
					{Name: "api", Port: 3000, Protocol: ProtocolHTTP},
					{Name: "infer", Port: 50051, Protocol: ProtocolGRPC},
				},
			},
		},
	}
}

func TestPublishedURLs(t *testing.T) {
	httpScheme, grpcScheme := publishedSchemes("")
	if httpScheme != DefaultAccessScheme || grpcScheme != "grpcs" {
		t.Fatalf("default schemes = %s/%s, want https/grpcs", httpScheme, grpcScheme)
	}
	httpScheme, grpcScheme = publishedSchemes(AppProtocolHTTP)
	if httpScheme != AppProtocolHTTP || grpcScheme != "grpc" {
		t.Fatalf("http schemes = %s/%s, want http/grpc", httpScheme, grpcScheme)
	}
	box := endpointTestBox("team-a", "demo")
	host := publishedHost(box, "api", testAccessDomain)
	if want := "api-demo-team-a.dev.example.com"; host != want {
		t.Fatalf("host = %q, want %q", host, want)
	}
	if got := publishedURL(host, 7443, DefaultAccessScheme); got != "https://api-demo-team-a.dev.example.com:7443/" {
		t.Fatalf("url = %q", got)
	}
	if got := publishedURL(host, 443, DefaultAccessScheme); got != "https://api-demo-team-a.dev.example.com/" {
		t.Fatalf("default https port not omitted: %q", got)
	}
	if got := publishedURL(host, 443, "http"); got != "http://api-demo-team-a.dev.example.com:443/" {
		t.Fatalf("non-default port omitted: %q", got)
	}
	if got := publishedSSHUsername(box); got != "demo-team-a" {
		t.Fatalf("ssh username = %q, want %q", got, "demo-team-a")
	}
	if got := publishedSSHEndpoint("demo-team-a", "ssh.example.com:2222"); got != "ssh://demo-team-a@ssh.example.com:2222" {
		t.Fatalf("ssh endpoint = %q", got)
	}
	if got := publishedSSHEndpoint("demo-team-a", "ssh.example.com:22"); got != "ssh://demo-team-a@ssh.example.com" {
		t.Fatalf("ssh default port endpoint = %q", got)
	}
	if got := publishedSSHEndpoint("demo-team-a", "ssh.example.com"); got != "ssh://demo-team-a@ssh.example.com" {
		t.Fatalf("ssh bare host endpoint = %q", got)
	}
}

func TestPublishedNamesAreBoundedAndStable(t *testing.T) {
	box := endpointTestBox(strings.Repeat("n", 40), strings.Repeat("d", 40))
	user := publishedSSHUsername(box)
	if len(user) > maxPublishedSSHUsernameLen {
		t.Fatalf("ssh username %q exceeds %d characters", user, maxPublishedSSHUsernameLen)
	}
	if !strings.HasPrefix(user, "ddd") {
		t.Fatalf("ssh username %q should preserve devbox name prefix over namespace", user)
	}
	if again := publishedSSHUsername(box); again != user {
		t.Fatalf("ssh username is not deterministic: %q vs %q", user, again)
	}
	label, _, _ := strings.Cut(publishedHost(box, "api", testAccessDomain), ".")
	if len(label) > maxPublishedDNSLabelLen {
		t.Fatalf("dns label %q exceeds %d characters", label, maxPublishedDNSLabelLen)
	}
}

const (
	testUserKey    = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIUserKey user@laptop"
	testGatewayKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGatewayKey sshgw"
)

// The gateway's key logs in to the backend, so it belongs in the devbox's
// authorized_keys; it must never become a client key on the SSHRoute, and a
// copy an earlier integration wrote into the spec must not be listed twice.
func TestGatewayKeysAreBackendOnly(t *testing.T) {
	box := endpointTestBox("team-a", "demo")
	box.Spec.Access.SSH.AuthorizedKeys = []string{testUserKey, testGatewayKey + " projected", testUserKey + " again"}

	if got := userAuthorizedKeys(box, []string{testGatewayKey}); len(got) != 1 || got[0] != testUserKey {
		t.Fatalf("user keys = %q, want only the user's key", got)
	}
	rendered := string(authorizedKeysData(box, []string{testGatewayKey}))
	lines := strings.Split(strings.TrimSuffix(rendered, "\n"), "\n")
	if len(lines) != 2 || lines[0] != testUserKey || !strings.HasPrefix(lines[1], testGatewayKey) {
		t.Fatalf("authorized_keys = %q, want the user key then the gateway key once", rendered)
	}
	emptyBox := endpointTestBox("team-a", "empty")
	emptyBox.Spec.Access.SSH = nil
	if authorizedKeysData(emptyBox, nil) != nil {
		t.Fatal("authorized_keys rendered without any key")
	}
}

func TestAuthorizedKeyLinesSkipsCommentsAndBlanks(t *testing.T) {
	got := authorizedKeyLines("# gateway\n\n  " + testGatewayKey + "  \n")
	if len(got) != 1 || got[0] != testGatewayKey {
		t.Fatalf("lines = %q", got)
	}
}

func routeWithStatus(parents ...any) *unstructured.Unstructured {
	route := &unstructured.Unstructured{Object: map[string]any{}}
	route.SetGroupVersionKind(httpRouteGVK)
	route.SetNamespace("team-a")
	route.SetName("demo-api")
	if len(parents) > 0 {
		route.Object["status"] = map[string]any{"parents": parents}
	}
	return route
}

func routeParent(name string, conditions ...any) map[string]any {
	return map[string]any{
		"parentRef":  map[string]any{fieldName: name, fieldNamespace: "gw"},
		"conditions": conditions,
	}
}

func routeCond(condType, status string) map[string]any {
	return map[string]any{"type": condType, "status": status, "reason": "Because", "message": "said so"}
}

func TestRouteAcceptance(t *testing.T) {
	gw := types.NamespacedName{Namespace: "gw", Name: testProfileMain}
	for name, tc := range map[string]struct {
		route  *unstructured.Unstructured
		ready  bool
		reason string
	}{
		"no status":     {routeWithStatus(), false, reasonRoutePending},
		"other gateway": {routeWithStatus(routeParent("other", routeCond("Accepted", "True"), routeCond("ResolvedRefs", "True"))), false, reasonRoutePending},
		"accepted only": {routeWithStatus(routeParent("main", routeCond("Accepted", "True"))), false, reasonRoutePending},
		"rejected":      {routeWithStatus(routeParent("main", routeCond("Accepted", "False"))), false, reasonRouteRejected},
		"refs broken":   {routeWithStatus(routeParent("main", routeCond("Accepted", "True"), routeCond("ResolvedRefs", "False"))), false, reasonRouteRejected},
		"ready":         {routeWithStatus(routeParent("main", routeCond("Accepted", "True"), routeCond("ResolvedRefs", "True"))), true, ""},
	} {
		got := routeAcceptance(tc.route, gw)
		if got.ready != tc.ready || got.reason != tc.reason {
			t.Errorf("%s: outcome = %+v, want ready=%v reason=%q", name, got, tc.ready, tc.reason)
		}
	}
}

func TestParseObjectRef(t *testing.T) {
	if ref, err := ParseObjectRef(""); err != nil || ref.Name != "" {
		t.Fatalf("empty ref = %v, %v", ref, err)
	}
	if ref, err := ParseObjectRef(" kubeport-system/devbox "); err != nil || ref.Namespace != "kubeport-system" || ref.Name != "devbox" {
		t.Fatalf("ref = %v, %v", ref, err)
	}
	for _, bad := range []string{"devbox", "/devbox", "ns/", "a/b/c"} {
		if _, err := ParseObjectRef(bad); err == nil {
			t.Errorf("%q accepted", bad)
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
	base = Config{InitImage: testInit, AccessHTTPGateway: types.NamespacedName{Namespace: "gw", Name: "main"}}
	if err := base.Validate(); err == nil {
		t.Fatal("HTTP gateway without a domain accepted")
	}
	base.AccessDomain = testAccessDomain
	if err := base.Validate(); err != nil {
		t.Fatalf("HTTP gateway with a domain rejected: %v", err)
	}
}
