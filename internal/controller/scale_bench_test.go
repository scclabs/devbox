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
	"testing"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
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
				Image: "nvcr.io/nvidia/pytorch:25.08-py3",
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
