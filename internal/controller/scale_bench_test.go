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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/initroot"
)

const (
	benchNamespace   = "bench-ns"
	benchTargetBox   = "devbox-0001"
	benchTargetNode  = "node-0"
	benchSidecarName = "bench-app"
)

func benchScheme(b *testing.B) *runtime.Scheme {
	b.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		b.Fatal(err)
	}
	if err := devpilotv1alpha1.AddToScheme(s); err != nil {
		b.Fatal(err)
	}
	if err := snapshotv1.AddToScheme(s); err != nil {
		b.Fatal(err)
	}
	return s
}

// indexedBenchClient pairs fake.Client with a real client-go cache.Indexer
// so List(..., client.MatchingFields{...}) uses O(1) hash-bucket lookups
// just like controller-runtime's production informer cache (fake.Client itself
// scans linearly on every List).
type indexedBenchClient struct {
	client.Client
	commitIdx toolscache.Indexer
	opIdx     toolscache.Indexer
}

func (c *indexedBenchClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	var listOpts client.ListOptions
	listOpts.ApplyOptions(opts)
	if listOpts.FieldSelector == nil {
		return c.Client.List(ctx, list, opts...)
	}
	reqs := listOpts.FieldSelector.Requirements()
	if len(reqs) != 1 {
		return c.Client.List(ctx, list, opts...)
	}
	req := reqs[0]
	switch typed := list.(type) {
	case *devpilotv1alpha1.DevBoxCommitList:
		items, err := c.commitIdx.ByIndex(req.Field, req.Value)
		if err != nil {
			return err
		}
		typed.Items = typed.Items[:0]
		for _, item := range items {
			cm := item.(*devpilotv1alpha1.DevBoxCommit)
			if listOpts.Namespace == "" || cm.Namespace == listOpts.Namespace {
				typed.Items = append(typed.Items, *cm.DeepCopy())
			}
		}
		return nil
	case *devpilotv1alpha1.DevBoxOperationList:
		items, err := c.opIdx.ByIndex(req.Field, req.Value)
		if err != nil {
			return err
		}
		typed.Items = typed.Items[:0]
		for _, item := range items {
			op := item.(*devpilotv1alpha1.DevBoxOperation)
			if listOpts.Namespace == "" || op.Namespace == listOpts.Namespace {
				typed.Items = append(typed.Items, *op.DeepCopy())
			}
		}
		return nil
	default:
		return c.Client.List(ctx, list, opts...)
	}
}

func benchIndexedFakeClient(s *runtime.Scheme, objs ...client.Object) client.Client {
	commitIdx := toolscache.NewIndexer(toolscache.MetaNamespaceKeyFunc, toolscache.Indexers{
		indexActiveCommitByDevBox: func(obj any) ([]string, error) {
			c, ok := obj.(*devpilotv1alpha1.DevBoxCommit)
			if !ok || !c.Active() || c.Spec.DevBoxName == "" {
				return nil, nil
			}
			return []string{c.Spec.DevBoxName}, nil
		},
	})
	opIdx := toolscache.NewIndexer(toolscache.MetaNamespaceKeyFunc, toolscache.Indexers{
		indexActiveOpByDevBox: func(obj any) ([]string, error) {
			op, ok := obj.(*devpilotv1alpha1.DevBoxOperation)
			if !ok || op.Spec.DevBoxName == "" {
				return nil, nil
			}
			if op.Status.Phase == devpilotv1alpha1.OperationPhaseSucceeded ||
				op.Status.Phase == devpilotv1alpha1.OperationPhaseFailed {
				return nil, nil
			}
			return []string{op.Spec.DevBoxName}, nil
		},
	})
	for _, o := range objs {
		switch v := o.(type) {
		case *devpilotv1alpha1.DevBoxCommit:
			_ = commitIdx.Add(v)
		case *devpilotv1alpha1.DevBoxOperation:
			_ = opIdx.Add(v)
		}
	}
	base := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(objs...).
		WithStatusSubresource(&devpilotv1alpha1.DevBox{}).
		Build()
	return &indexedBenchClient{Client: base, commitIdx: commitIdx, opIdx: opIdx}
}

type benchImageResolver struct {
	info ImageInfo
}

func (r benchImageResolver) Resolve(_ context.Context, _ string) (ImageInfo, error) {
	return r.info, nil
}

func BenchmarkCommitInProgress(b *testing.B) {
	for _, n := range []int{100, 10000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			s := benchScheme(b)
			objs := make([]client.Object, 0, n)
			now := time.Now().UTC()
			for i := range n - 1 {
				objs = append(objs, &devpilotv1alpha1.DevBoxCommit{
					ObjectMeta: metav1.ObjectMeta{
						Name:              fmt.Sprintf("commit-%05d", i),
						Namespace:         benchNamespace,
						CreationTimestamp: metav1.NewTime(now.Add(-time.Duration(i+1) * time.Minute)),
					},
					Spec: devpilotv1alpha1.DevBoxCommitSpec{
						DevBoxName: fmt.Sprintf("devbox-%04d", i%500),
						Destination: devpilotv1alpha1.CommitDestination{
							Repository: testCommitRepository,
							Tags:       []string{"v1"},
						},
					},
					Status: devpilotv1alpha1.DevBoxCommitStatus{
						Phase: devpilotv1alpha1.CommitPhaseSucceeded,
					},
				})
			}
			target := &devpilotv1alpha1.DevBoxCommit{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "commit-target",
					Namespace:         benchNamespace,
					CreationTimestamp: metav1.NewTime(now),
				},
				Spec: devpilotv1alpha1.DevBoxCommitSpec{
					DevBoxName: benchTargetBox,
					Destination: devpilotv1alpha1.CommitDestination{
						Repository: testCommitRepository,
						Tags:       []string{"v2"},
					},
				},
			}
			objs = append(objs, target)

			cl := benchIndexedFakeClient(s, objs...)
			r := &DevBoxCommitReconciler{Client: cl, Scheme: s, UseFieldIndex: true}
			ctx := context.Background()

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				busy, err := r.commitInProgress(ctx, target)
				if err != nil || busy {
					b.Fatalf("commitInProgress = (%v, %v), want (false, nil)", busy, err)
				}
			}
		})
	}
}

func BenchmarkOperationInProgress(b *testing.B) {
	for _, n := range []int{100, 10000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			s := benchScheme(b)
			objs := make([]client.Object, 0, n)
			now := time.Now().UTC()
			for i := range n - 1 {
				objs = append(objs, &devpilotv1alpha1.DevBoxOperation{
					ObjectMeta: metav1.ObjectMeta{
						Name:              fmt.Sprintf("op-%05d", i),
						Namespace:         benchNamespace,
						CreationTimestamp: metav1.NewTime(now.Add(-time.Duration(i+1) * time.Minute)),
					},
					Spec: devpilotv1alpha1.DevBoxOperationSpec{
						DevBoxName: fmt.Sprintf("devbox-%04d", i%500),
						Type:       devpilotv1alpha1.OperationTypeRestart,
					},
					Status: devpilotv1alpha1.DevBoxOperationStatus{
						Phase: devpilotv1alpha1.OperationPhaseSucceeded,
					},
				})
			}
			target := &devpilotv1alpha1.DevBoxOperation{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "op-target",
					Namespace:         benchNamespace,
					CreationTimestamp: metav1.NewTime(now),
				},
				Spec: devpilotv1alpha1.DevBoxOperationSpec{
					DevBoxName: benchTargetBox,
					Type:       devpilotv1alpha1.OperationTypeRestart,
				},
			}
			objs = append(objs, target)

			cl := benchIndexedFakeClient(s, objs...)
			r := &DevBoxOperationReconciler{Client: cl, Scheme: s, UseFieldIndex: true}
			ctx := context.Background()

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				busy, err := r.operationInProgress(ctx, target)
				if err != nil || busy {
					b.Fatalf("operationInProgress = (%v, %v), want (false, nil)", busy, err)
				}
			}
		})
	}
}

func BenchmarkHasActiveRestoreOperation(b *testing.B) {
	for _, n := range []int{100, 10000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			objs := make([]client.Object, 0, n)
			for i := range n {
				objs = append(objs, &devpilotv1alpha1.DevBoxOperation{
					ObjectMeta: metav1.ObjectMeta{
						Name:      fmt.Sprintf("op-%05d", i),
						Namespace: benchNamespace,
					},
					Spec: devpilotv1alpha1.DevBoxOperationSpec{
						DevBoxName:   fmt.Sprintf("devbox-%04d", i%500),
						Type:         devpilotv1alpha1.OperationTypeRestoreRootDisk,
						SnapshotName: "snap-1",
					},
					Status: devpilotv1alpha1.DevBoxOperationStatus{
						Phase: devpilotv1alpha1.OperationPhaseSucceeded,
					},
				})
			}
			box := &devpilotv1alpha1.DevBox{
				ObjectMeta: metav1.ObjectMeta{Name: benchTargetBox, Namespace: benchNamespace},
			}
			cl := benchIndexedFakeClient(benchScheme(b), objs...)
			ctx := context.Background()

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				active, err := hasActiveRestoreOperation(ctx, cl, box, client.MatchingFields{indexActiveOpByDevBox: box.Name})
				if err != nil || active {
					b.Fatalf("hasActiveRestoreOperation = (%v, %v), want (false, nil)", active, err)
				}
			}
		})
	}
}

func BenchmarkInspectImageCacheScheduledHit(b *testing.B) {
	for _, n := range []int{100, 10000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			s := benchScheme(b)
			objs := make([]client.Object, 0, n)
			const targetDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
			const targetImage = "nvcr.io/nvidia/pytorch:25.08-py3"
			for i := range n {
				imgs := make([]corev1.ContainerImage, 0, 20)
				for j := range 20 {
					imgs = append(imgs, corev1.ContainerImage{
						Names: []string{fmt.Sprintf("registry.example.com/team/img-%d:v1@sha256:%064x", j, j+1)},
					})
				}
				if i == n/2 {
					imgs[0].Names = append(imgs[0].Names, targetImage, "nvcr.io/nvidia/pytorch@"+targetDigest)
				}
				objs = append(objs, &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   fmt.Sprintf("node-%05d", i),
						Labels: map[string]string{corev1.LabelHostname: fmt.Sprintf("node-%05d", i)},
					},
					Status: corev1.NodeStatus{
						Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
						Images:     imgs,
					},
				})
			}
			box := &devpilotv1alpha1.DevBox{
				ObjectMeta: metav1.ObjectMeta{Name: "dbox-1", Namespace: benchNamespace},
				Spec:       devpilotv1alpha1.DevBoxSpec{Image: targetImage},
			}
			info := ImageInfo{ImageRef: targetImage, Digest: targetDigest}
			scheduledNode := fmt.Sprintf("node-%05d", n/2)

			cl := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
			r := &DevBoxReconciler{Client: cl, Scheme: s}
			ctx := context.Background()

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				sum, err := r.inspectImageCache(ctx, box, info, scheduledNode)
				if err != nil || !sum.TargetNodeCached {
					b.Fatalf("inspectImageCache = (%+v, %v), want TargetNodeCached=true", sum, err)
				}
			}
		})
	}
}

func BenchmarkDevBoxSteadyStateReconcile(b *testing.B) {
	for _, n := range []int{100, 10000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			s := benchScheme(b)
			info := ImageInfo{
				ImageRef: testDevBoxImage,
				Digest:   "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			}
			cfg := Config{InitImage: "devbox-init:v1", DefaultRootDiskStorageClass: testStorageClassNVMe}

			box := &devpilotv1alpha1.DevBox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "dbox-target",
					Namespace:  benchNamespace,
					UID:        types.UID("uid-target"),
					Generation: 1,
				},
				Spec: devpilotv1alpha1.DevBoxSpec{
					DesiredState: devpilotv1alpha1.DesiredStateRunning,
					Image:        testDevBoxImage,
					RootDisk: devpilotv1alpha1.RootDiskSpec{
						Size:             resource.MustParse("100Gi"),
						StorageClassName: testStorageClassNVMe,
					},
				},
				Status: devpilotv1alpha1.DevBoxStatus{
					ObservedGeneration: 1,
					Phase:              devpilotv1alpha1.PhaseRunning,
					ActiveImage:        testDevBoxImage,
					ActiveImageDigest:  info.Digest,
					RootDiskPVC:        "dbox-target" + RootDiskPVCSuffix,
					RootDisk:           &devpilotv1alpha1.RootDiskStatus{StorageClassName: testStorageClassNVMe},
					PodName:            "dbox-target",
					NodeName:           benchTargetNode,
					LastNodeName:       benchTargetNode,
					ImageCacheState:    devpilotv1alpha1.ImageCacheStateCacheHit,
				},
			}
			sc := testStorageClassNVMe
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dbox-target" + RootDiskPVCSuffix,
					Namespace: benchNamespace,
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: devpilotv1alpha1.GroupVersion.String(),
						Kind:       kindDevBox,
						Name:       box.Name,
						UID:        box.UID,
						Controller: new(true),
					}},
				},
				Spec: corev1.PersistentVolumeClaimSpec{
					StorageClassName: &sc,
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("100Gi")},
					},
				},
				Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
			}

			r := &DevBoxReconciler{
				Scheme: s,
				Config: cfg,
				Images: benchImageResolver{info: info},
			}
			pod, err := r.buildPod(context.Background(), box, pvc, info, false)
			if err != nil {
				b.Fatal(err)
			}
			pod.Spec.NodeName = benchTargetNode
			pod.Status = corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{{
					Type:   corev1.PodReady,
					Status: corev1.ConditionTrue,
				}},
			}

			objs := make([]client.Object, 0, n+3)
			objs = append(objs, box, pvc, pod)
			for i := range n {
				objs = append(objs, &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      fmt.Sprintf("other-pod-%05d", i),
						Namespace: benchNamespace,
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: benchSidecarName, Image: testDevBoxImage}},
					},
				})
			}

			cl := fake.NewClientBuilder().
				WithScheme(s).
				WithObjects(objs...).
				WithStatusSubresource(&devpilotv1alpha1.DevBox{}).
				Build()
			r.Client = cl
			r.APIReader = cl

			// Warm one reconcile so metering segment / conditions are settled.
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)}
			if _, err := r.Reconcile(context.Background(), req); err != nil {
				b.Fatal(err)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := r.Reconcile(context.Background(), req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkImagePrewarmNodeHeartbeat(b *testing.B) {
	for _, n := range []int{100, 10000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			s := benchScheme(b)
			objs := make([]client.Object, 0, n)
			for i := range n {
				objs = append(objs, &devpilotv1alpha1.ImagePrewarm{
					ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("ipw-%05d", i)},
					Spec:       devpilotv1alpha1.ImagePrewarmSpec{Image: testDevBoxImage},
					Status:     devpilotv1alpha1.ImagePrewarmStatus{DesiredNodes: 10},
				})
			}
			cl := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
			r := &ImagePrewarmReconciler{Client: cl, Scheme: s}

			oldNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: map[string]string{"accel": annotationValueTrue}},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{{
						Type:               corev1.NodeReady,
						Status:             corev1.ConditionTrue,
						LastHeartbeatTime:  metav1.Now(),
						LastTransitionTime: metav1.Now(),
					}},
				},
			}
			newNode := oldNode.DeepCopy()
			newNode.Status.Conditions[0].LastHeartbeatTime = metav1.NewTime(time.Now().Add(10 * time.Second))
			ev := event.UpdateEvent{ObjectOld: oldNode, ObjectNew: newNode}
			pred := imagePrewarmNodePredicate()

			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if pred.Update(ev) {
					if reqs := r.requestsForNode(ctx, newNode); len(reqs) != n {
						b.Fatalf("got %d requests, want %d", len(reqs), n)
					}
				}
			}
		})
	}
}

func makeRealisticClusterPod(i int) *corev1.Pod {
	env := make([]corev1.EnvVar, 0, 25)
	for j := range 25 {
		env = append(env, corev1.EnvVar{
			Name:  fmt.Sprintf("ENV_VAR_%02d", j),
			Value: fmt.Sprintf("some-reasonably-long-value-for-container-env-%02d", j),
		})
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("devbox-pod-%05d", i),
			Namespace: benchNamespace,
			Labels: map[string]string{
				LabelManagedBy:  ValueManagedBy,
				LabelDevBoxName: fmt.Sprintf("devbox-%05d", i),
				LabelPodRole:    PodRoleWorkload,
			},
			Annotations: map[string]string{
				AnnotationSpecHash: "abcdef0123456789",
				"kubectl.kubernetes.io/last-applied-configuration": `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"big-annotation-payload"}}`,
				"cni.projectcalico.org/podIP":                      "10.244.1.2/32",
			},
			ManagedFields: []metav1.ManagedFieldsEntry{{
				Manager:    "kube-controller-manager",
				Operation:  metav1.ManagedFieldsOperationUpdate,
				APIVersion: "v1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{}},"f:spec":{"f:containers":{"k:{\"name\":\"devbox\"}":{"f:env":{},"f:volumeMounts":{}}}}}`),
			}},
		},
		Spec: corev1.PodSpec{
			NodeName: fmt.Sprintf("node-%03d", i%100),
			InitContainers: []corev1.Container{{
				Name:  InitContainerName,
				Image: "ghcr.io/scclabs/devbox-init:0.8.2",
				VolumeMounts: []corev1.VolumeMount{{
					Name: InitVolumeName, MountPath: InitMountPath,
				}},
			}},
			Containers: []corev1.Container{{
				Name:  MainContainerName,
				Image: testTplImage,
				Env:   env,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("32Gi"),
					},
				},
				VolumeMounts: []corev1.VolumeMount{
					{Name: InitVolumeName, MountPath: InitMountPath},
					{Name: RootDiskVolumeName, MountPath: RootDiskMountPath},
					{Name: ShmVolumeName, MountPath: "/dev/shm"},
				},
			}},
			Volumes: []corev1.Volume{
				{Name: InitVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: RootDiskVolumeName, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: fmt.Sprintf("dbox-%05d-rootdisk", i)}}},
			},
		},
		Status: corev1.PodStatus{
			Phase:  corev1.PodRunning,
			PodIP:  "10.244.1.2",
			PodIPs: []corev1.PodIP{{IP: "10.244.1.2"}},
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			}},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:        MainContainerName,
				Ready:       true,
				ImageID:     "docker-pullable://nvcr.io/nvidia/pytorch@sha256:0123456789abcdef",
				ContainerID: "containerd://0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			}},
		},
	}
}

func makeRealisticClusterNode(i int) *corev1.Node {
	imgs := make([]corev1.ContainerImage, 0, 25)
	for j := range 25 {
		imgs = append(imgs, corev1.ContainerImage{
			Names: []string{
				fmt.Sprintf("registry.example.com/team/img-%d:v1", j),
				fmt.Sprintf("registry.example.com/team/img-%d@sha256:%064x", j, j+1),
			},
			SizeBytes: 1 << 30,
		})
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   fmt.Sprintf("node-%05d", i),
			Labels: map[string]string{corev1.LabelHostname: fmt.Sprintf("node-%05d", i)},
			Annotations: map[string]string{
				"volumes.kubernetes.io/controller-managed-attach-detach": annotationValueTrue,
				"node.alpha.kubernetes.io/ttl":                           "0",
			},
			ManagedFields: []metav1.ManagedFieldsEntry{{
				Manager:    "kubelet",
				Operation:  metav1.ManagedFieldsOperationUpdate,
				APIVersion: "v1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:status":{"f:images":{},"f:conditions":{},"f:allocatable":{}}}`),
			}},
		},
		Spec: corev1.NodeSpec{
			PodCIDR:  "10.244.0.0/24",
			PodCIDRs: []string{"10.244.0.0/24"},
		},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("64"),
				corev1.ResourceMemory: resource.MustParse("512Gi"),
			},
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("64"),
				corev1.ResourceMemory: resource.MustParse("512Gi"),
			},
			Addresses: []corev1.NodeAddress{
				{Type: corev1.NodeInternalIP, Address: "10.0.0.1"},
				{Type: corev1.NodeHostName, Address: fmt.Sprintf("node-%05d", i)},
			},
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse, LastHeartbeatTime: metav1.Now()},
				{Type: corev1.NodeDiskPressure, Status: corev1.ConditionFalse, LastHeartbeatTime: metav1.Now()},
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastHeartbeatTime: metav1.Now()},
			},
			Images: imgs,
		},
	}
}

func BenchmarkCacheTransformDeepCopy(b *testing.B) {
	for _, n := range []int{100, 10000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			pods := make([]*corev1.Pod, n)
			nodes := make([]*corev1.Node, max(1, n/10))
			for i := range n {
				transformed, err := TransformPod(makeRealisticClusterPod(i))
				if err != nil {
					b.Fatal(err)
				}
				pods[i] = transformed.(*corev1.Pod)
			}
			for i := range nodes {
				transformed, err := TransformNode(makeRealisticClusterNode(i))
				if err != nil {
					b.Fatal(err)
				}
				nodes[i] = transformed.(*corev1.Node)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				var totalBytes int
				for _, p := range pods {
					cp := p.DeepCopy()
					totalBytes += len(cp.Spec.Containers)
				}
				// Nodes use UnsafeDisableDeepCopy:true in ManagerCacheOptions(),
				// so read-only cache consumers avoid DeepCopy entirely.
				for _, nd := range nodes {
					totalBytes += len(nd.Status.Images)
				}
				if totalBytes == 0 {
					b.Fatal("unexpected zero")
				}
			}
		})
	}
}

func BenchmarkDevBoxStateCollectorScrape(b *testing.B) {
	for _, n := range []int{100, 10000} {
		s := benchScheme(b)
		now := time.Now().UTC()
		segs := make([]devpilotv1alpha1.UsageSegment, maxUsageSegments)
		for j := range maxUsageSegments {
			st := metav1.NewTime(now.Add(-time.Duration(j+2) * time.Hour))
			et := metav1.NewTime(now.Add(-time.Duration(j+1) * time.Hour))
			segs[j] = devpilotv1alpha1.UsageSegment{ID: int64(j + 1), StartTime: st, EndTime: &et}
		}
		objs := make([]client.Object, 0, n)
		boxes := make([]*devpilotv1alpha1.DevBox, 0, n)
		for i := range n {
			phase := devpilotv1alpha1.PhaseRunning
			stopReason := devpilotv1alpha1.StopReasonNone
			if i%3 == 0 {
				phase = devpilotv1alpha1.PhaseStopped
				stopReason = devpilotv1alpha1.StopReasonIdleTimeout
			}
			box := &devpilotv1alpha1.DevBox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("box-%05d", i),
					Namespace: fmt.Sprintf("ns-%02d", i%20),
				},
				Spec: devpilotv1alpha1.DevBoxSpec{
					Image: testDevBoxImage,
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("4"),
							corev1.ResourceMemory: resource.MustParse("16Gi"),
						},
					},
				},
				Status: devpilotv1alpha1.DevBoxStatus{
					Phase:      phase,
					StopReason: stopReason,
					Segments:   segs,
				},
			}
			objs = append(objs, box)
			boxes = append(boxes, box)
		}

		b.Run(fmt.Sprintf("ListBaseline/N=%d", n), func(b *testing.B) {
			cl := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
			col := NewDevBoxStateCollector(cl)
			ch := make(chan prometheus.Metric, 256)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				go func() {
					col.Collect(ch)
					ch <- nil
				}()
				for m := range ch {
					if m == nil {
						break
					}
				}
			}
		})

		b.Run(fmt.Sprintf("EventDriven/N=%d", n), func(b *testing.B) {
			col := NewEventDrivenDevBoxStateCollector()
			for _, box := range boxes {
				col.OnDevBoxAddOrUpdate(box)
			}
			ch := make(chan prometheus.Metric, 256)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				go func() {
					col.Collect(ch)
					ch <- nil
				}()
				for m := range ch {
					if m == nil {
						break
					}
				}
			}
		})
	}
}

func BenchmarkInspectImageCacheUnscheduled(b *testing.B) {
	const targetDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const targetImage = "nvcr.io/nvidia/pytorch:25.08-py3"

	for _, n := range []int{100, 1000} {
		s := benchScheme(b)
		objs := make([]client.Object, 0, n)
		idx := NewNodeImageIndex()
		for i := range n {
			raw := makeRealisticClusterNode(i)
			if i == n/2 {
				raw.Status.Images[0].Names = append(raw.Status.Images[0].Names, targetImage, "nvcr.io/nvidia/pytorch@"+targetDigest)
			}
			transformed, err := TransformNode(raw)
			if err != nil {
				b.Fatal(err)
			}
			nd := transformed.(*corev1.Node)
			objs = append(objs, nd)
			idx.OnNodeAddOrUpdate(nd)
		}
		box := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: "dbox-unsched", Namespace: benchNamespace},
			Spec:       devpilotv1alpha1.DevBoxSpec{Image: targetImage},
		}
		info := ImageInfo{ImageRef: targetImage, Digest: targetDigest}
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
		ctx := context.Background()

		b.Run(fmt.Sprintf("LinearScan/N=%d", n), func(b *testing.B) {
			r := &DevBoxReconciler{Client: cl, Scheme: s}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				sum, err := r.inspectImageCache(ctx, box, info, "")
				if err != nil || !sum.AnyEligibleCached {
					b.Fatalf("inspectImageCache(linear) = (%+v, %v), want AnyEligibleCached=true", sum, err)
				}
			}
		})

		b.Run(fmt.Sprintf("NodeImageIndex/N=%d", n), func(b *testing.B) {
			r := &DevBoxReconciler{Client: cl, Scheme: s, NodeIndex: idx}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				sum, err := r.inspectImageCache(ctx, box, info, "")
				if err != nil || !sum.AnyEligibleCached {
					b.Fatalf("inspectImageCache(indexed) = (%+v, %v), want AnyEligibleCached=true", sum, err)
				}
			}
		})
	}
}

type routeIndexedBenchClient struct {
	client.Client
	routeIdx map[schema.GroupVersionKind]toolscache.Indexer
}

func (c *routeIndexedBenchClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	ul, isUnstruct := list.(*unstructured.UnstructuredList)
	if !isUnstruct {
		return c.Client.List(ctx, list, opts...)
	}
	var listOpts client.ListOptions
	listOpts.ApplyOptions(opts)
	if listOpts.FieldSelector == nil {
		return c.Client.List(ctx, list, opts...)
	}
	reqs := listOpts.FieldSelector.Requirements()
	if len(reqs) != 1 || reqs[0].Field != indexRouteByDevBox {
		return c.Client.List(ctx, list, opts...)
	}
	gvk := ul.GroupVersionKind()
	gvk.Kind = strings.TrimSuffix(gvk.Kind, "List")
	idx, ok := c.routeIdx[gvk]
	if !ok {
		return c.Client.List(ctx, list, opts...)
	}
	items, err := idx.ByIndex(indexRouteByDevBox, reqs[0].Value)
	if err != nil {
		return err
	}
	ul.Items = ul.Items[:0]
	for _, item := range items {
		u := item.(*unstructured.Unstructured)
		if listOpts.Namespace == "" || u.GetNamespace() == listOpts.Namespace {
			ul.Items = append(ul.Items, *u.DeepCopy())
		}
	}
	return nil
}

type countingBenchReader struct {
	client.Reader
	gets atomic.Int64
}

func (r *countingBenchReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	r.gets.Add(1)
	return r.Reader.Get(ctx, key, obj, opts...)
}

func BenchmarkDevBoxSteadyStateReconcileFull(b *testing.B) {
	for _, n := range []int{100, 10000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			s := benchScheme(b)
			mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{
				httpRouteGVK.GroupVersion(),
				sshRouteGVK.GroupVersion(),
			})
			mapper.Add(httpRouteGVK, meta.RESTScopeNamespace)
			mapper.Add(grpcRouteGVK, meta.RESTScopeNamespace)
			mapper.Add(sshRouteGVK, meta.RESTScopeNamespace)

			info := ImageInfo{ImageRef: testDevBoxImage, Digest: overhaulDigest}
			tpl := &devpilotv1alpha1.DevBoxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "bench-tpl"},
				Spec: devpilotv1alpha1.DevBoxTemplateSpec{
					Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
						Image: testDevBoxImage,
					},
				},
			}
			box := &devpilotv1alpha1.DevBox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "dbox-full",
					Namespace:  benchNamespace,
					UID:        types.UID("uid-full"),
					Generation: 1,
				},
				Spec: devpilotv1alpha1.DevBoxSpec{
					DesiredState: devpilotv1alpha1.DesiredStateRunning,
					TemplateRef:  &devpilotv1alpha1.DevBoxTemplateRef{Name: tpl.Name},
					RootDisk: devpilotv1alpha1.RootDiskSpec{
						Size:             resource.MustParse("100Gi"),
						StorageClassName: testStorageClassNVMe,
					},
					Access: devpilotv1alpha1.DevBoxAccess{
						SSH: &devpilotv1alpha1.SSHAccess{AuthorizedKeys: []string{testUserKey}},
						Ports: []devpilotv1alpha1.DevBoxPort{
							{Name: testHTTPGateway, Port: 8080, Protocol: ProtocolHTTP},
							{Name: "api", Port: 9090, Protocol: ProtocolGRPC},
						},
					},
				},
				Status: devpilotv1alpha1.DevBoxStatus{
					ObservedGeneration: 1,
					Phase:              devpilotv1alpha1.PhaseRunning,
					ActiveImage:        testDevBoxImage,
					ActiveImageDigest:  info.Digest,
					RootDiskPVC:        "dbox-full" + RootDiskPVCSuffix,
					RootDisk:           &devpilotv1alpha1.RootDiskStatus{StorageClassName: testStorageClassNVMe},
					PodName:            "dbox-full",
					NodeName:           benchTargetNode,
					LastNodeName:       benchTargetNode,
					ImageCacheState:    devpilotv1alpha1.ImageCacheStateCacheHit,
					Diagnostics: &devpilotv1alpha1.DevBoxDiagnostics{
						SampledAt:       new(metav1.Now()),
						RootDiskPercent: 30,
					},
				},
			}
			sc := testStorageClassNVMe
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dbox-full" + RootDiskPVCSuffix,
					Namespace: benchNamespace,
					Labels:    map[string]string{LabelManagedBy: ValueManagedBy, LabelDevBoxName: box.Name},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: devpilotv1alpha1.GroupVersion.String(),
						Kind:       kindDevBox,
						Name:       box.Name,
						UID:        box.UID,
						Controller: new(true),
					}},
				},
				Spec: corev1.PersistentVolumeClaimSpec{
					StorageClassName: &sc,
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("100Gi")},
					},
				},
				Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
			}

			cfg := Config{
				InitImage:                   "devbox-init:v1",
				DefaultRootDiskStorageClass: testStorageClassNVMe,
				AccessDomain:                "dev.example.com",
				AccessHTTPGateway:           types.NamespacedName{Namespace: "gw", Name: "http"},
				AccessSSHGateway:            types.NamespacedName{Namespace: "gw", Name: AppProtocolSSH},
				AccessSSHHost:               "ssh.example.com:2222",
				DiagnosticsInterval:         5 * time.Minute,
			}

			var ssaWrites atomic.Int64
			routeIdx := map[schema.GroupVersionKind]toolscache.Indexer{}
			for _, gvk := range []schema.GroupVersionKind{httpRouteGVK, grpcRouteGVK, sshRouteGVK} {
				routeIdx[gvk] = toolscache.NewIndexer(toolscache.MetaNamespaceKeyFunc, toolscache.Indexers{
					indexRouteByDevBox: func(obj any) ([]string, error) {
						u := obj.(*unstructured.Unstructured)
						if name := u.GetLabels()[LabelDevBoxName]; name != "" {
							return []string{name}, nil
						}
						return nil, nil
					},
				})
			}

			objs := make([]client.Object, 0, n+4)
			objs = append(objs, tpl, box, pvc)
			for i := range n {
				otherRoute := &unstructured.Unstructured{Object: map[string]any{
					overhaulFieldAPIVersion: overhaulGatewayAPIVersion,
					overhaulFieldKind:       "HTTPRoute",
					overhaulFieldMetadata: map[string]any{
						fieldName:      fmt.Sprintf("other-box-%05d-web", i),
						fieldNamespace: benchNamespace,
						"labels":       map[string]any{LabelManagedBy: ValueManagedBy, LabelDevBoxName: fmt.Sprintf("other-box-%05d", i)},
					},
				}}
				objs = append(objs, otherRoute)
				_ = routeIdx[httpRouteGVK].Add(otherRoute)
			}

			base := fake.NewClientBuilder().
				WithScheme(s).
				WithRESTMapper(mapper).
				WithObjects(objs...).
				WithStatusSubresource(&devpilotv1alpha1.DevBox{}).
				WithInterceptorFuncs(interceptor.Funcs{
					Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
						ssaWrites.Add(1)
						return c.Apply(ctx, obj, opts...)
					},
				}).
				Build()
			indexedClient := &routeIndexedBenchClient{Client: base, routeIdx: routeIdx}
			apiReader := &countingBenchReader{Reader: base}

			diagPool := &DiagnosticsPool{
				Client:  indexedClient,
				Checker: &fakeDiagnosticsChecker{state: initroot.RuntimeState{RootDiskPercent: 30}},
			}
			diagPool.ensureInit()

			r := &DevBoxReconciler{
				Client:          indexedClient,
				APIReader:       apiReader,
				Scheme:          s,
				Config:          cfg,
				Images:          benchImageResolver{info: info},
				DiagnosticsPool: diagPool,
				UseFieldIndex:   true,
			}

			eff := applyDevBoxTemplateDefaults(box, &tpl.Spec.Defaults)
			pod, err := r.buildPod(context.Background(), eff, pvc, info, false)
			if err != nil {
				b.Fatal(err)
			}
			pod.Spec.NodeName = benchTargetNode
			pod.Status = corev1.PodStatus{
				Phase:      corev1.PodRunning,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			}
			if err := base.Create(context.Background(), pod); err != nil {
				b.Fatal(err)
			}

			// Warm-up reconcile creates Service, SSH Secret, and Routes, then indexes target routes.
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)}
			if _, err := r.Reconcile(context.Background(), req); err != nil {
				b.Fatal(err)
			}
			for _, gvk := range []schema.GroupVersionKind{httpRouteGVK, grpcRouteGVK, sshRouteGVK} {
				ul := &unstructured.UnstructuredList{}
				ul.SetGroupVersionKind(schema.GroupVersionKind{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind + "List"})
				if err := base.List(context.Background(), ul, client.InNamespace(benchNamespace)); err == nil {
					for i := range ul.Items {
						if ul.Items[i].GetLabels()[LabelDevBoxName] == box.Name {
							_ = routeIdx[gvk].Add(ul.Items[i].DeepCopy())
						}
					}
				}
			}
			// Second warm-up settles status conditions/RVFence.
			if _, err := r.Reconcile(context.Background(), req); err != nil {
				b.Fatal(err)
			}

			apiReader.gets.Store(0)
			ssaWrites.Store(0)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := r.Reconcile(context.Background(), req); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			if got := apiReader.gets.Load(); got != 0 {
				b.Fatalf("steady-state full reconcile performed %d APIReader GETs, want 0", got)
			}
			if got := ssaWrites.Load(); got != 0 {
				b.Fatalf("steady-state full reconcile performed %d SSA writes, want 0", got)
			}
		})
	}
}

func BenchmarkImagePrewarmNodeImageChurn(b *testing.B) {
	for _, n := range []int{100, 1000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			s := benchScheme(b)
			objs := make([]client.Object, 0, n)
			for i := range n {
				objs = append(objs, &devpilotv1alpha1.ImagePrewarm{
					ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("ipw-%05d", i)},
					Spec:       devpilotv1alpha1.ImagePrewarmSpec{Image: fmt.Sprintf("nvcr.io/nvidia/pytorch:25.%02d-py3", i%50)},
					Status: devpilotv1alpha1.ImagePrewarmStatus{
						DesiredNodes:   10,
						ResolvedDigest: fmt.Sprintf("sha256:%064x", i+1000),
					},
				})
			}
			var secretLists atomic.Int64
			cl := fake.NewClientBuilder().
				WithScheme(s).
				WithObjects(objs...).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, isSec := list.(*corev1.SecretList); isSec {
							secretLists.Add(1)
						}
						return c.List(ctx, list, opts...)
					},
				}).
				Build()
			r := &ImagePrewarmReconciler{Client: cl, APIReader: cl, Scheme: s}

			oldNode := makeRealisticClusterNode(1)
			newNode := oldNode.DeepCopy()
			// Simulate kubelet pulling an unrelated sidecar image.
			newNode.Status.Images = append(newNode.Status.Images, corev1.ContainerImage{
				Names: []string{"docker.io/library/busybox:1.36", "docker.io/library/busybox@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			})

			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				reqs := r.requestsForNodeUpdate(ctx, oldNode, newNode)
				if len(reqs) != 0 {
					b.Fatalf("unrelated node image churn enqueued %d ImagePrewarms, want 0", len(reqs))
				}
			}
			b.StopTimer()
			if got := secretLists.Load(); got != 0 {
				b.Fatalf("unrelated node image churn performed %d Secret LISTs, want 0", got)
			}
		})
	}
}
