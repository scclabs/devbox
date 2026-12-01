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
	"fmt"
	"maps"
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

	instanceTypeGroup   = "workspace.scclabs.dev"
	instanceTypeVersion = "v1alpha1"
	instanceTypeKind    = "InstanceType"
)

// instanceTypeGVK identifies the cluster-scoped flavor the operator reads.
var instanceTypeGVK = schema.GroupVersionKind{
	Group: instanceTypeGroup, Version: instanceTypeVersion, Kind: instanceTypeKind,
}

// instanceTypeShape is the subset of a workspace InstanceType that a DevBox
// inherits. A zero field means the flavor does not constrain it.
type instanceTypeShape struct {
	CPU          int64
	Memory       apiresource.Quantity
	GPUs         int32
	GPUModel     string
	SharedMemory apiresource.Quantity
	NodeSelector map[string]string
	Toleration   *corev1.Toleration
}

// resolveInstanceType reads the flavor named by spec.instanceTypeRef and
// records it in status. The returned shape is applied to a working copy of the
// DevBox by the caller, never to the object that is written back: the flavor is
// a read-only input, so a reconcile that changes spec.desiredState (an action
// annotation or an idle shutdown) must not persist the expansion into the
// user's spec.
func (r *DevBoxReconciler) resolveInstanceType(ctx context.Context, box *devpilotv1alpha1.DevBox) (*instanceTypeShape, error) {
	ref := strings.TrimSpace(box.Spec.InstanceTypeRef)
	if ref == "" {
		box.Status.InstanceType = ""
		return nil, nil
	}
	shape, err := r.readInstanceType(ctx, ref)
	if err != nil {
		return nil, err
	}
	box.Status.InstanceType = ref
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

// parseInstanceType maps the workspace InstanceType schema onto the DevBox
// shape. Unknown or absent fields leave the corresponding DevBox field alone.
func parseInstanceType(obj *unstructured.Unstructured) (*instanceTypeShape, error) {
	spec, _, _ := unstructured.NestedMap(obj.Object, "spec")
	shape := &instanceTypeShape{}

	shape.CPU, _, _ = unstructured.NestedInt64(spec, "cpu")
	if raw, _, _ := unstructured.NestedString(spec, "memory"); strings.TrimSpace(raw) != "" {
		q, err := apiresource.ParseQuantity(raw)
		if err != nil {
			return nil, fmt.Errorf("InstanceType %s has invalid spec.memory %q: %w", obj.GetName(), raw, err)
		}
		shape.Memory = q
	}
	if gpus, found, _ := unstructured.NestedInt64(spec, "gpu"); found {
		shape.GPUs = int32(gpus)
	}
	shape.GPUModel, _, _ = unstructured.NestedString(spec, "gpuType")
	if raw, _, _ := unstructured.NestedString(spec, "sharedMemory"); strings.TrimSpace(raw) != "" {
		if q, err := apiresource.ParseQuantity(raw); err == nil {
			shape.SharedMemory = q
		}
	}
	if sel, _, _ := unstructured.NestedStringMap(spec, "nodeSelector"); len(sel) > 0 {
		shape.NodeSelector = sel
	}
	if tol, found, _ := unstructured.NestedMap(spec, "toleration"); found && len(tol) > 0 {
		shape.Toleration = tolerationFromMap(tol)
	}
	return shape, nil
}

// tolerationFromMap converts the InstanceType toleration object.
func tolerationFromMap(raw map[string]any) *corev1.Toleration {
	key, _ := raw["key"].(string)
	if strings.TrimSpace(key) == "" {
		return nil
	}
	tol := &corev1.Toleration{Key: key}
	if op, ok := raw["operator"].(string); ok {
		tol.Operator = corev1.TolerationOperator(op)
	}
	tol.Value, _ = raw["value"].(string)
	if effect, ok := raw["effect"].(string); ok {
		tol.Effect = corev1.TaintEffect(effect)
	}
	return tol
}

// applyInstanceTypeShape writes the flavor into the in-memory DevBox spec.
// The flavor wins for resources; spec nodeSelector and tolerations win over
// the flavor's on conflict, and extra entries from both are kept.
func applyInstanceTypeShape(box *devpilotv1alpha1.DevBox, shape *instanceTypeShape) {
	if shape.CPU > 0 {
		box.Spec.Resources.CPU = *apiresource.NewQuantity(shape.CPU, apiresource.DecimalSI)
	}
	if !shape.Memory.IsZero() {
		box.Spec.Resources.Memory = shape.Memory.DeepCopy()
	}
	box.Spec.Resources.GPUs = shape.GPUs
	box.Spec.Resources.GPUModel = shape.GPUModel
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
	if shape.Toleration != nil {
		box.Spec.Tolerations = mergeTolerations(shape.Toleration, box.Spec.Tolerations)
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

// mergeTolerations prepends the flavor toleration unless the spec already
// carries an identical one.
func mergeTolerations(flavor *corev1.Toleration, explicit []corev1.Toleration) []corev1.Toleration {
	for _, tol := range explicit {
		if tolerationsEqual(&tol, flavor) {
			return explicit
		}
	}
	out := make([]corev1.Toleration, 0, len(explicit)+1)
	out = append(out, *flavor.DeepCopy())
	return append(out, explicit...)
}

func tolerationsEqual(a, b *corev1.Toleration) bool {
	return a.Key == b.Key && a.Operator == b.Operator && a.Value == b.Value && a.Effect == b.Effect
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
