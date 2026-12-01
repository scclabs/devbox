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
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

func instanceTypeObject(spec map[string]any) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": instanceTypeGroup + "/" + instanceTypeVersion,
		"kind":       instanceTypeKind,
		"metadata":   map[string]any{fieldName: "h100-1x"},
		"spec":       spec,
	}}
	return obj
}

func TestParseInstanceType(t *testing.T) {
	shape, err := parseInstanceType(instanceTypeObject(map[string]any{
		"cpu":                     int64(32),
		instanceTypeSpecKeyMemory: testFlavorMemory,
		instanceTypeSpecKeyGPU:    int64(1),
		"gpuType":                 testFlavorGPUType,
		"sharedMemory":            testFlavorSharedMemory,
		"nodeSelector":            map[string]any{DefaultGPUNodeLabel: testFlavorGPUType},
		"toleration": map[string]any{
			"key": string(GPUResourceName), "operator": "Exists", "effect": "NoSchedule",
		},
	}))
	if err != nil {
		t.Fatalf("parseInstanceType: %v", err)
	}
	if shape.CPU != testFlavorCPU || shape.GPUs != 1 || shape.GPUModel != testFlavorGPUType {
		t.Fatalf("shape = %+v", shape)
	}
	if shape.Memory.String() != testFlavorMemory || shape.SharedMemory.String() != testFlavorSharedMemory {
		t.Fatalf("memory = %s shared = %s", shape.Memory.String(), shape.SharedMemory.String())
	}
	if shape.NodeSelector[DefaultGPUNodeLabel] != testFlavorGPUType {
		t.Fatalf("nodeSelector = %v", shape.NodeSelector)
	}
	if shape.Toleration == nil || shape.Toleration.Key != string(GPUResourceName) ||
		shape.Toleration.Operator != corev1.TolerationOpExists || shape.Toleration.Effect != corev1.TaintEffectNoSchedule {
		t.Fatalf("toleration = %+v", shape.Toleration)
	}
}

func TestParseInstanceTypeRejectsInvalidMemory(t *testing.T) {
	if _, err := parseInstanceType(instanceTypeObject(map[string]any{instanceTypeSpecKeyMemory: "lots"})); err == nil {
		t.Fatal("invalid spec.memory accepted")
	}
}

func TestApplyInstanceTypeShape(t *testing.T) {
	box := &devpilotv1alpha1.DevBox{
		Spec: devpilotv1alpha1.DevBoxSpec{
			Resources: devpilotv1alpha1.DevBoxResources{
				CPU:      apiresource.MustParse("2"),
				Memory:   apiresource.MustParse("4Gi"),
				ShmRatio: testShmQuarter,
			},
			NodeSelector: map[string]string{"scclabs.dev/gpu": "explicit", "zone": "z1"},
			Tolerations:  []corev1.Toleration{{Key: testMaintenanceTaint, Operator: corev1.TolerationOpExists}},
		},
	}
	applyInstanceTypeShape(box, &instanceTypeShape{
		CPU:          testFlavorCPU,
		Memory:       apiresource.MustParse(testFlavorMemory),
		GPUs:         1,
		GPUModel:     testFlavorGPUType,
		SharedMemory: apiresource.MustParse(testFlavorSharedMemory),
		NodeSelector: map[string]string{DefaultGPUNodeLabel: testFlavorGPUType, "pool": testFlavorPool},
		Toleration:   &corev1.Toleration{Key: testFlavorTaintKey, Operator: corev1.TolerationOpExists},
	})

	if got := box.Spec.Resources.CPU.String(); got != "32" {
		t.Fatalf("cpu = %s, want 32", got)
	}
	if got := box.Spec.Resources.Memory.String(); got != testFlavorMemory {
		t.Fatalf("memory = %s, want 256Gi", got)
	}
	if box.Spec.Resources.GPUs != 1 || box.Spec.Resources.GPUModel != testFlavorGPUType {
		t.Fatalf("gpu = %d/%s", box.Spec.Resources.GPUs, box.Spec.Resources.GPUModel)
	}
	if got := box.Spec.Resources.ShmRatio; got != testShmQuarter {
		t.Fatalf("shmRatio = %s, want the explicit 0.25 kept", got)
	}
	// Spec entries win on conflict; flavor-only keys are added.
	if box.Spec.NodeSelector[DefaultGPUNodeLabel] != "explicit" || box.Spec.NodeSelector["pool"] != testFlavorPool {
		t.Fatalf("nodeSelector = %v", box.Spec.NodeSelector)
	}
	if len(box.Spec.Tolerations) != 2 || box.Spec.Tolerations[0].Key != testFlavorTaintKey || box.Spec.Tolerations[1].Key != testMaintenanceTaint {
		t.Fatalf("tolerations = %+v", box.Spec.Tolerations)
	}
}

func TestApplyInstanceTypeShapeDeduplicatesToleration(t *testing.T) {
	tol := corev1.Toleration{Key: testFlavorTaintKey, Operator: corev1.TolerationOpExists}
	box := &devpilotv1alpha1.DevBox{
		Spec: devpilotv1alpha1.DevBoxSpec{Tolerations: []corev1.Toleration{tol}},
	}
	applyInstanceTypeShape(box, &instanceTypeShape{Toleration: tol.DeepCopy()})
	if len(box.Spec.Tolerations) != 1 {
		t.Fatalf("tolerations = %+v, want the identical entry once", box.Spec.Tolerations)
	}
}

func TestShmRatioFor(t *testing.T) {
	tests := []struct {
		name   string
		shared string
		mem    string
		want   string
	}{
		{name: "quarter", shared: "64Gi", mem: "256Gi", want: "0.25"},
		{name: "clamped", shared: "512Gi", mem: "256Gi", want: "1.00"},
		{name: "rounded down", shared: "1Gi", mem: "3Gi", want: "0.33"},
		{name: "too small", shared: "1Mi", mem: "1Ti", want: ""},
		{name: "zero memory", shared: "1Gi", mem: "0", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := shmRatioFor(apiresource.MustParse(tt.shared), apiresource.MustParse(tt.mem))
			if got != tt.want {
				t.Fatalf("shmRatioFor(%s, %s) = %q, want %q", tt.shared, tt.mem, got, tt.want)
			}
		})
	}
}
