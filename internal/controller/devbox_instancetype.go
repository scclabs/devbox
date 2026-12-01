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
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	// LabelInstanceType stamps the resolved flavor on the pod so policy and
	// metering can attribute the workload without reading the DevBox.
	LabelInstanceType = "workspace.scclabs.dev/instance-type"

	// ConditionInstanceTypeWarning surfaces schema drift when an InstanceType
	// carries spec fields this version of devbox does not recognize.
	ConditionInstanceTypeWarning = "InstanceTypeWarning"

	reasonUnknownInstanceTypeFields = "UnknownInstanceTypeFields"

	instanceTypeGroup   = "workspace.scclabs.dev"
	instanceTypeVersion = "v1alpha1"
	instanceTypeKind    = "InstanceType"
)

// instanceTypeGVK identifies the cluster-scoped flavor the operator reads.
var instanceTypeGVK = schema.GroupVersionKind{
	Group: instanceTypeGroup, Version: instanceTypeVersion, Kind: instanceTypeKind,
}

// knownInstanceTypeSpecFields enumerates every workspace.scclabs.dev/v1alpha1
// InstanceType.spec field understood by this controller. Any extra key triggers
// ConditionInstanceTypeWarning so cross-repo schema drift is never silent.
var knownInstanceTypeSpecFields = map[string]struct{}{
	"displayName":      {},
	"cpu":              {},
	"memory":           {},
	"gpu":              {},
	"gpuModel":         {},
	"ephemeralStorage": {},
	"sharedMemory":     {},
	"rdma":             {},
	"nodeSelector":     {},
	"tolerations":      {},
}

// instanceTypeShape is the subset of a workspace InstanceType that a DevBox
// inherits. A zero field means the flavor does not constrain it.
type instanceTypeShape struct {
	CPU              apiresource.Quantity
	Memory           apiresource.Quantity
	EphemeralStorage apiresource.Quantity
	GPUs             int32
	GPUModel         string
	SharedMemory     apiresource.Quantity
	RDMA             bool
	NodeSelector     map[string]string
	Tolerations      []corev1.Toleration
	UnknownFields    []string
}

// resolveInstanceType reads the flavor named by spec.instanceTypeRef and
// records it in status. The returned shape is applied to a working copy of the
// DevBox by the caller, never to the object that is written back: the flavor is
// a read-only input, so the user's spec is never rewritten.
func (r *DevBoxReconciler) resolveInstanceType(ctx context.Context, box *devpilotv1alpha1.DevBox) (*instanceTypeShape, error) {
	ref := strings.TrimSpace(box.Spec.InstanceTypeRef)
	if ref == "" {
		box.Status.InstanceType = ""
		r.clearCondition(box, ConditionInstanceTypeWarning)
		return nil, nil
	}
	shape, err := r.readInstanceType(ctx, ref)
	if err != nil {
		return nil, err
	}
	box.Status.InstanceType = ref
	if len(shape.UnknownFields) > 0 {
		r.setCondition(box, ConditionInstanceTypeWarning, metav1ConditionTrue, reasonUnknownInstanceTypeFields,
			fmt.Sprintf("InstanceType %s has unrecognized spec fields: %s", ref, strings.Join(shape.UnknownFields, ", ")))
	} else {
		r.clearCondition(box, ConditionInstanceTypeWarning)
	}
	return shape, nil
}

// workloadBox returns the DevBox the workload path builds from: the input
// object itself when no flavor is referenced, otherwise a copy with the flavor
// applied. Status mutations on the copy are carried back by Reconcile.
func workloadBox(box *devpilotv1alpha1.DevBox, shape *instanceTypeShape) *devpilotv1alpha1.DevBox {
	if shape == nil {
		return box
	}
	work := box.DeepCopy()
	applyInstanceTypeShape(work, shape)
	return work
}

// readInstanceType fetches and parses one cluster-scoped flavor.
func (r *DevBoxReconciler) readInstanceType(ctx context.Context, name string) (*instanceTypeShape, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(instanceTypeGVK)
	err := r.reader().Get(ctx, types.NamespacedName{Name: name}, obj)
	if meta.IsNoMatchError(err) {
		return nil, fmt.Errorf("InstanceType API (%s/%s) is not installed in this cluster; "+
			"install the workspace operator or clear spec.instanceTypeRef", instanceTypeGroup, instanceTypeVersion)
	}
	if err != nil {
		return nil, fmt.Errorf("read InstanceType %s: %w", name, err)
	}
	return parseInstanceType(obj)
}

// parseInstanceType maps the workspace.scclabs.dev/v1alpha1 InstanceType schema
// onto the DevBox shape. Unrecognized spec keys are collected in UnknownFields
// so callers can surface schema drift via a Condition instead of ignoring them.
func parseInstanceType(obj *unstructured.Unstructured) (*instanceTypeShape, error) {
	spec, _, err := unstructured.NestedMap(obj.Object, "spec")
	if err != nil {
		return nil, fmt.Errorf("InstanceType %s has invalid spec: %w", obj.GetName(), err)
	}
	shape := &instanceTypeShape{}

	for key := range spec {
		if _, known := knownInstanceTypeSpecFields[key]; !known {
			shape.UnknownFields = append(shape.UnknownFields, key)
		}
	}
	slices.Sort(shape.UnknownFields)

	if q, found, err := parseQuantityField(spec, "cpu"); err != nil {
		return nil, fmt.Errorf("InstanceType %s has invalid spec.cpu: %w", obj.GetName(), err)
	} else if found {
		shape.CPU = q
	}
	if q, found, err := parseQuantityField(spec, "memory"); err != nil {
		return nil, fmt.Errorf("InstanceType %s has invalid spec.memory: %w", obj.GetName(), err)
	} else if found {
		shape.Memory = q
	}
	if q, found, err := parseQuantityField(spec, "ephemeralStorage"); err != nil {
		return nil, fmt.Errorf("InstanceType %s has invalid spec.ephemeralStorage: %w", obj.GetName(), err)
	} else if found {
		shape.EphemeralStorage = q
	}
	if q, found, err := parseQuantityField(spec, "sharedMemory"); err != nil {
		return nil, fmt.Errorf("InstanceType %s has invalid spec.sharedMemory: %w", obj.GetName(), err)
	} else if found {
		shape.SharedMemory = q
	}
	if gpus, found, err := parseInt64Field(spec, "gpu"); err != nil {
		return nil, fmt.Errorf("InstanceType %s has invalid spec.gpu: %w", obj.GetName(), err)
	} else if found {
		if gpus < 0 {
			return nil, fmt.Errorf("InstanceType %s has negative spec.gpu %d", obj.GetName(), gpus)
		}
		shape.GPUs = int32(gpus)
	}
	if model, found, err := unstructured.NestedString(spec, "gpuModel"); err != nil {
		return nil, fmt.Errorf("InstanceType %s has invalid spec.gpuModel: %w", obj.GetName(), err)
	} else if found {
		shape.GPUModel = model
	}
	if rdma, found, err := unstructured.NestedBool(spec, "rdma"); err != nil {
		return nil, fmt.Errorf("InstanceType %s has invalid spec.rdma: %w", obj.GetName(), err)
	} else if found {
		shape.RDMA = rdma
	}
	if sel, found, err := unstructured.NestedStringMap(spec, "nodeSelector"); err != nil {
		return nil, fmt.Errorf("InstanceType %s has invalid spec.nodeSelector: %w", obj.GetName(), err)
	} else if found && len(sel) > 0 {
		shape.NodeSelector = sel
	}
	if rawTols, found, err := unstructured.NestedSlice(spec, "tolerations"); err != nil {
		return nil, fmt.Errorf("InstanceType %s has invalid spec.tolerations: %w", obj.GetName(), err)
	} else if found && len(rawTols) > 0 {
		tols := make([]corev1.Toleration, 0, len(rawTols))
		for i, item := range rawTols {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("InstanceType %s has non-object spec.tolerations[%d]", obj.GetName(), i)
			}
			if tol := tolerationFromMap(m); tol != nil {
				tols = append(tols, *tol)
			}
		}
		shape.Tolerations = tols
	}
	return shape, nil
}

// parseQuantityField reads an int-or-string Kubernetes Quantity from an
// unstructured spec map (such as cpu: 16 or cpu: "500m").
func parseQuantityField(spec map[string]any, key string) (apiresource.Quantity, bool, error) {
	raw, exists := spec[key]
	if !exists || raw == nil {
		return apiresource.Quantity{}, false, nil
	}
	var text string
	switch v := raw.(type) {
	case string:
		text = strings.TrimSpace(v)
		if text == "" {
			return apiresource.Quantity{}, false, nil
		}
	case int64:
		text = strconv.FormatInt(v, 10)
	case int32:
		text = strconv.FormatInt(int64(v), 10)
	case int:
		text = strconv.Itoa(v)
	case float64:
		text = strconv.FormatFloat(v, 'f', -1, 64)
	case json.Number:
		text = v.String()
	default:
		return apiresource.Quantity{}, false, fmt.Errorf("unsupported type %T", raw)
	}
	q, err := apiresource.ParseQuantity(text)
	if err != nil {
		return apiresource.Quantity{}, false, fmt.Errorf("parse %q: %w", text, err)
	}
	if q.Sign() < 0 {
		return apiresource.Quantity{}, false, fmt.Errorf("quantity %q must not be negative", text)
	}
	return q, true, nil
}

// parseInt64Field reads an integer from an unstructured map, tolerating JSON
// float64 representations that carry exact integer values.
func parseInt64Field(spec map[string]any, key string) (int64, bool, error) {
	raw, exists := spec[key]
	if !exists || raw == nil {
		return 0, false, nil
	}
	switch v := raw.(type) {
	case int64:
		return v, true, nil
	case int32:
		return int64(v), true, nil
	case int:
		return int64(v), true, nil
	case float64:
		if float64(int64(v)) != v {
			return 0, false, fmt.Errorf("value %v is not an integer", v)
		}
		return int64(v), true, nil
	case json.Number:
		n, err := v.Int64()
		return n, err == nil, err
	default:
		return 0, false, fmt.Errorf("unsupported type %T", raw)
	}
}

// tolerationFromMap converts one InstanceType toleration entry.
func tolerationFromMap(raw map[string]any) *corev1.Toleration {
	key, _ := raw["key"].(string)
	op, _ := raw["operator"].(string)
	// A wildcard toleration has an empty key with operator Exists.
	if strings.TrimSpace(key) == "" && corev1.TolerationOperator(op) != corev1.TolerationOpExists {
		return nil
	}
	tol := &corev1.Toleration{Key: key}
	if op != "" {
		tol.Operator = corev1.TolerationOperator(op)
	}
	tol.Value, _ = raw["value"].(string)
	if effect, ok := raw["effect"].(string); ok {
		tol.Effect = corev1.TaintEffect(effect)
	}
	if secs, found, err := parseInt64Field(raw, "tolerationSeconds"); err == nil && found {
		tol.TolerationSeconds = &secs
	}
	return tol
}

// applyInstanceTypeShape writes the flavor into the in-memory DevBox spec.
// The flavor wins for resources; spec nodeSelector and tolerations win over
// the flavor's on conflict, and extra entries from both are kept.
func applyInstanceTypeShape(box *devpilotv1alpha1.DevBox, shape *instanceTypeShape) {
	if !shape.CPU.IsZero() {
		box.Spec.Resources.CPU = shape.CPU.DeepCopy()
	}
	if !shape.Memory.IsZero() {
		box.Spec.Resources.Memory = shape.Memory.DeepCopy()
	}
	if !shape.EphemeralStorage.IsZero() {
		ephemeral := shape.EphemeralStorage.DeepCopy()
		box.Spec.Resources.EphemeralStorage = &ephemeral
	}
	box.Spec.Resources.GPUs = shape.GPUs
	box.Spec.Resources.GPUModel = shape.GPUModel
	box.Spec.Resources.RDMA = shape.RDMA
	// A flavor with an explicit /dev/shm recommendation overrides the ratio
	// only when the ratio can be derived from the flavor's own memory.
	if !shape.SharedMemory.IsZero() && !shape.Memory.IsZero() {
		if ratio := shmRatioFor(shape.SharedMemory, shape.Memory); ratio != "" {
			box.Spec.Resources.ShmRatio = ratio
		}
	}
	if len(shape.NodeSelector) > 0 {
		merged := make(map[string]string, len(shape.NodeSelector)+len(box.Spec.NodeSelector))
		maps.Copy(merged, shape.NodeSelector)
		maps.Copy(merged, box.Spec.NodeSelector)
		box.Spec.NodeSelector = merged
	}
	if len(shape.Tolerations) > 0 {
		box.Spec.Tolerations = mergeTolerations(shape.Tolerations, box.Spec.Tolerations)
	}
}

// shmRatioFor renders sharedMemory/memory as a shmRatio within (0,1], rounded
// down to two decimals so the derived /dev/shm never exceeds the flavor's
// recommendation. It returns "" when the ratio is unusable.
func shmRatioFor(shared, memory apiresource.Quantity) string {
	mem := memory.Value()
	if mem <= 0 || shared.Value() <= 0 {
		return ""
	}
	ratio := float64(shared.Value()) / float64(mem)
	if ratio > 1 {
		ratio = 1
	}
	out := strconv.FormatFloat(ratio, 'f', 2, 64)
	if out == "0.00" {
		return ""
	}
	return out
}

// mergeTolerations prepends flavor tolerations that are not already present in
// the explicit spec list.
func mergeTolerations(flavor, explicit []corev1.Toleration) []corev1.Toleration {
	out := make([]corev1.Toleration, 0, len(flavor)+len(explicit))
	for i := range flavor {
		cand := &flavor[i]
		dup := false
		for j := range explicit {
			if tolerationsEqual(&explicit[j], cand) {
				dup = true
				break
			}
		}
		if !dup {
			for j := range out {
				if tolerationsEqual(&out[j], cand) {
					dup = true
					break
				}
			}
		}
		if !dup {
			out = append(out, *cand.DeepCopy())
		}
	}
	return append(out, explicit...)
}

func tolerationsEqual(a, b *corev1.Toleration) bool {
	if a.Key != b.Key || a.Operator != b.Operator || a.Value != b.Value || a.Effect != b.Effect {
		return false
	}
	if (a.TolerationSeconds == nil) != (b.TolerationSeconds == nil) {
		return false
	}
	if a.TolerationSeconds != nil && *a.TolerationSeconds != *b.TolerationSeconds {
		return false
	}
	return true
}

// devBoxesForInstanceType maps a flavor change to the DevBoxes that reference
// it. Flavor changes are rare, so a cluster-wide list is cheap.
func (r *DevBoxReconciler) devBoxesForInstanceType(ctx context.Context, obj client.Object) []reconcile.Request {
	list := &devpilotv1alpha1.DevBoxList{}
	if err := r.List(ctx, list); err != nil {
		return nil
	}
	var out []reconcile.Request
	for i := range list.Items {
		box := &list.Items[i]
		if strings.TrimSpace(box.Spec.InstanceTypeRef) != obj.GetName() {
			continue
		}
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{
			Namespace: box.Namespace, Name: box.Name,
		}})
	}
	return out
}

// instanceTypePodLabel stamps the resolved flavor on the pod, mirroring the
// gateway's label contract without mutating the DevBox metadata.
func instanceTypePodLabel(box *devpilotv1alpha1.DevBox) (string, string, bool) {
	ref := strings.TrimSpace(box.Spec.InstanceTypeRef)
	if ref == "" || box.Status.InstanceType != ref {
		return "", "", false
	}
	return LabelInstanceType, ref, true
}
