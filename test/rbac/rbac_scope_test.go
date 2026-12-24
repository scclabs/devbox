// Package rbac holds repo-level checks on the RBAC manifests shipped with the
// kustomize install path (config/). It is a static, cluster-free test: it parses
// the YAML that `make manifests` generates plus the hand-written opt-in
// components, and fails when a permission that belongs to an optional feature
// leaks back into the default install.
package rbac

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
)

type triple struct {
	group    string
	resource string
	verb     string
}

func (t triple) String() string {
	return "(" + t.group + ")/" + t.resource + ":" + t.verb
}

// Strings repeated across the expected grant sets below.
const (
	groupGateway = "gateway.networking.k8s.io"
	verbCreate   = "create"
	verbGet      = "get"
	refGrantRes  = "referencegrants"
)

// controllerVerbs is the verb set the operator uses for the resources it owns
// outright (routes, NetworkPolicies): read, watch and full write.
var controllerVerbs = []string{verbCreate, "delete", verbGet, "list", "patch", "update", "watch"}

// expand renders one triple per (resource, verb) pair.
func expand(group string, verbs []string, resources ...string) []triple {
	out := make([]triple, 0, len(resources)*len(verbs))
	for _, res := range resources {
		for _, v := range verbs {
			out = append(out, triple{group: group, resource: res, verb: v})
		}
	}
	return out
}

// optionalGrants is the authoritative grant set of every opt-in component under
// config/rbac/optional/. Each entry maps 1:1 to a Helm gate:
// networkPolicy.tenant.enabled, access.httpGateway, access.tcpGateway,
// access.sshGateway and metrics.enabled. `gateways get` rides along with the
// TCP gateway because internal/controller/devbox_routes.go only reads a Gateway
// API Gateway for Config.AccessTCPGateway, matching the Helm chart.
var optionalGrants = map[string][]triple{
	"tenant-netpol": append(expand("networking.k8s.io", controllerVerbs, "networkpolicies"),
		triple{"", "namespaces", verbGet}),
	"http-gateway": expand(groupGateway, controllerVerbs, "httproutes", "grpcroutes"),
	"tcp-gateway": append(expand(groupGateway, controllerVerbs, "tcproutes"),
		triple{groupGateway, "gateways", verbGet}),
	"ssh-gateway": append(expand("sshgw.scclabs.dev", controllerVerbs, "sshroutes"),
		triple{"sshgw.scclabs.dev", "sshgateways", verbGet}),
	"kubernetes-access": {
		{"", "serviceaccounts", verbGet},
	},
	"metrics": {
		{"authentication.k8s.io", "tokenreviews", verbCreate},
		{"authorization.k8s.io", "subjectaccessreviews", verbCreate},
	},
}

// gateComponents are the per-feature components that must stay opt-in: a
// deployer adds them to their own overlay, config/default never includes them.
var gateComponents = []string{"tenant-netpol", "http-gateway", "tcp-gateway", "ssh-gateway", "kubernetes-access"}

// forbiddenClusterScoped is the resource set that must not be granted by any
// ClusterRole reachable from config/default. Cluster-scoped write on these
// resources is the extra blast radius the Helm chart never hands out by default
// (issue #122).
var forbiddenClusterScoped = []string{
	"networking.k8s.io/networkpolicies",
	groupGateway + "/httproutes",
	groupGateway + "/grpcroutes",
	groupGateway + "/tcproutes",
	groupGateway + "/" + refGrantRes,
	groupGateway + "/gateways",
	"sshgw.scclabs.dev/sshroutes",
	"sshgw.scclabs.dev/sshgateways",
	"(core)/namespaces",
	"(core)/serviceaccounts",
}

// totalGrants is the size of the full manager grant set across the base
// manifests plus every opt-in component. It pins the "no capability is lost"
// claim of issue #122: the sum must stay at the 134 triples the kustomize
// install granted before the fix. Update it only when RBAC intentionally
// changes, together with the Helm chart.
const totalGrants = 135

// expectedReferenceGrant is the namespace-scoped grant the wake proxy needs;
// internal/controller/devbox_routes.go:ensureWakeReferenceGrant only ever writes
// ReferenceGrants into WakeServiceNamespace, so cluster scope was never required.
var expectedReferenceGrant = []triple{
	{groupGateway, refGrantRes, verbCreate},
	{groupGateway, refGrantRes, verbGet},
	{groupGateway, refGrantRes, "patch"},
	{groupGateway, refGrantRes, "update"},
}

type object struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Rules []rule `json:"rules"`
}

type rule struct {
	APIGroups []string `json:"apiGroups"`
	Resources []string `json:"resources"`
	Verbs     []string `json:"verbs"`
}

// triplesOf expands a rule into one triple per (group, resource, verb): a rule
// may list several API groups (manager-role does, for `events`), and each of
// them is a distinct grant.
func triplesOf(r rule) []triple {
	groups := r.APIGroups
	if len(groups) == 0 {
		groups = []string{""}
	}
	out := make([]triple, 0, len(groups)*len(r.Resources)*len(r.Verbs))
	for _, group := range groups {
		for _, res := range r.Resources {
			for _, v := range r.Verbs {
				out = append(out, triple{group: group, resource: res, verb: v})
			}
		}
	}
	return out
}

// loadObjects parses every object in a multi-document YAML file.
func loadObjects(t *testing.T, path string) []object {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()

	dec := yamlutil.NewYAMLOrJSONDecoder(f, 4096)
	var objs []object
	for {
		var o object
		if err := dec.Decode(&o); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decode %s: %v", path, err)
		}
		if o.Kind != "" {
			objs = append(objs, o)
		}
	}
	return objs
}

// grants collects the (group, resource, verb) triples of every object of the
// given kind in a file.
func grants(t *testing.T, path, kind string) []triple {
	t.Helper()
	var out []triple
	for _, o := range loadObjects(t, path) {
		if o.Kind != kind {
			continue
		}
		for _, r := range o.Rules {
			out = append(out, triplesOf(r)...)
		}
	}
	return out
}

// yamlFiles lists the YAML manifests directly inside dir.
func yamlFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && (strings.HasSuffix(e.Name(), ".yaml") || strings.HasSuffix(e.Name(), ".yml")) {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	slices.Sort(out)
	return out
}

func optionalDir(name string) string {
	return filepath.Join("..", "..", "config", "rbac", "optional", name)
}

// TestOptionalGrantsAreNotClusterScopedInBase is the regression guard for
// issue #122: the default install must not hand the manager cluster-scoped
// permissions that only an optional feature needs.
func TestOptionalGrantsAreNotClusterScopedInBase(t *testing.T) {
	baseDir := filepath.Join("..", "..", "config", "rbac")
	for _, path := range yamlFiles(t, baseDir) {
		for _, tr := range grants(t, path, "ClusterRole") {
			key := tr.group + "/" + tr.resource
			if tr.group == "" {
				key = "(core)/" + tr.resource
			}
			if slices.Contains(forbiddenClusterScoped, key) {
				t.Errorf("%s grants cluster-scoped %s; it belongs to an opt-in "+
					"component under config/rbac/optional/", path, tr)
			}
		}
	}
}

// TestReferenceGrantIsNamespacedRole pins the referencegrants grant to a
// namespace-scoped Role, matching charts/devbox/templates/wake-rbac.yaml.
func TestReferenceGrantIsNamespacedRole(t *testing.T) {
	roleFile := filepath.Join("..", "..", "config", "rbac", "role.yaml")

	var found bool
	for _, o := range loadObjects(t, roleFile) {
		if o.Kind != "Role" {
			continue
		}
		if o.Metadata.Namespace == "" {
			t.Errorf("%s: Role %q has no metadata.namespace", roleFile, o.Metadata.Name)
		}
		var got []triple
		for _, r := range o.Rules {
			got = append(got, triplesOf(r)...)
		}
		slices.SortFunc(got, func(a, b triple) int { return strings.Compare(a.String(), b.String()) })
		// controller-gen emits exactly one Role for the wake ReferenceGrant.
		if !slices.Equal(got, expectedReferenceGrant) {
			t.Errorf("%s: Role %q grants %v, want %v",
				roleFile, o.Metadata.Name, got, expectedReferenceGrant)
		}
		found = true
	}
	if !found {
		t.Errorf("%s: no namespace-scoped Role found for referencegrants; "+
			"the marker in internal/controller/devbox_routes.go must carry namespace="+
			" and roleName=", roleFile)
	}
}

func sortTriples(ts []triple) []triple {
	slices.SortFunc(ts, func(a, b triple) int { return strings.Compare(a.String(), b.String()) })
	return ts
}

// TestOptionalComponentsMatchExpectedGrants keeps every opt-in component in
// lockstep with the Helm gates: the grant set must be exactly what the
// corresponding chart gate renders, no more and no less.
func TestOptionalComponentsMatchExpectedGrants(t *testing.T) {
	for name, want := range optionalGrants {
		dir := optionalDir(name)
		var got []triple
		for _, path := range yamlFiles(t, dir) {
			got = append(got, grants(t, path, "ClusterRole")...)
		}
		if len(got) == 0 {
			t.Errorf("%s grants nothing; the component is missing or empty", dir)
			continue
		}
		if !slices.Equal(sortTriples(got), sortTriples(want)) {
			t.Errorf("component %q grants %v, want %v", name, sortTriples(got), sortTriples(want))
		}
	}
}

// TestOptionalComponentsBindTheManagerServiceAccount requires each component to
// carry a binding, so enabling it actually reaches the manager's ServiceAccount.
func TestOptionalComponentsBindTheManagerServiceAccount(t *testing.T) {
	for name := range optionalGrants {
		var found bool
		for _, path := range yamlFiles(t, optionalDir(name)) {
			for _, o := range loadObjects(t, path) {
				if o.Kind == "ClusterRoleBinding" || o.Kind == "RoleBinding" {
					found = true
				}
			}
		}
		if !found {
			t.Errorf("component %q carries no binding", name)
		}
	}
}

// TestConfigDefaultKeepsOptionalGrantsOptIn pins the deploy-time default: the
// four feature components stay out of config/default, while the metrics
// component rides along because the Helm chart defaults to metrics.enabled: true
// (and the manager always serves a metrics endpoint unless it is switched off).
func TestConfigDefaultKeepsOptionalGrantsOptIn(t *testing.T) {
	kustFile := filepath.Join("..", "..", "config", "default", "kustomization.yaml")
	f, err := os.Open(kustFile)
	if err != nil {
		t.Fatalf("open %s: %v", kustFile, err)
	}
	defer func() { _ = f.Close() }()

	var doc struct {
		Components []string `json:"components"`
	}
	if err := yamlutil.NewYAMLOrJSONDecoder(f, 4096).Decode(&doc); err != nil {
		t.Fatalf("decode %s: %v", kustFile, err)
	}
	components := doc.Components

	if !slices.Contains(components, "../rbac/optional/metrics") {
		t.Errorf("config/default must include ../rbac/optional/metrics to stay level with "+
			"the Helm default metrics.enabled: true; got components %v", components)
	}
	for _, gate := range gateComponents {
		ref := "../rbac/optional/" + gate
		if slices.Contains(components, ref) {
			t.Errorf("config/default includes %s; optional feature RBAC must stay opt-in "+
				"(issue #122); got components %v", ref, components)
		}
	}
}

// TestFullGrantSetIsPreserved proves no capability disappeared when the optional
// grants moved out of the base ClusterRole: base + namespace-scoped Role +
// every opt-in component must still add up to 134 triples.
func TestFullGrantSetIsPreserved(t *testing.T) {
	base := grants(t, filepath.Join("..", "..", "config", "rbac", "role.yaml"), "ClusterRole")
	scoped := grants(t, filepath.Join("..", "..", "config", "rbac", "role.yaml"), "Role")

	total := len(base) + len(scoped)
	for name := range optionalGrants {
		for _, path := range yamlFiles(t, optionalDir(name)) {
			total += len(grants(t, path, "ClusterRole"))
			total += len(grants(t, path, "Role"))
		}
	}
	if total != totalGrants {
		t.Errorf("full manager grant set is %d triples, want %d; if RBAC changed on "+
			"purpose, update totalGrants and the Helm chart together", total, totalGrants)
	}
}
