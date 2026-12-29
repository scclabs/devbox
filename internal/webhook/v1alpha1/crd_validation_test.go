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

package v1alpha1

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	crdTestStorageNVMe      = "block-nvme"
	crdTestStorageVast      = "block-vast-cs"
	crdTestBoxName          = "some-box"
	crdTestImage            = "nvcr.io/nvidia/pytorch:25.08-py3"
	crdTestRepo             = "registry.example.com/team/devbox"
	crdTestDataMount        = "/data"
	crdTestPVC              = "pvc-1"
	crdTestGPUTaintKey      = "nvidia.com/gpu"
	crdTestLDPreload        = "LD_PRELOAD"
	crdTestLDLibraryPath    = "LD_LIBRARY_PATH"
	crdTestSSHMountPath     = "/run/devbox-ssh"
	crdTestSSHPubKey        = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl devbox-example"
	crdTestShPath           = "/bin/sh"
	crdTestWeekdayStartCron = "0 9 * * 1-5"
	crdTestHostKeySecret    = "box-hostkey"
	crdTestHostKeyDataKey   = "ssh_host_ed25519_key"
	crdTestFieldAPIVersion  = "apiVersion"
	crdTestFieldKind        = "kind"
	crdTestKindDevBox       = "DevBox"
	crdTestFieldMetadata    = "metadata"
	crdTestFieldName        = "name"
	crdTestFieldNamespace   = "namespace"
	crdTestFieldSpec        = "spec"
	crdTestPortWeb          = "web"
	crdTestProcMountPath    = "/proc"
	crdTestVarLibDevBoxPath = "/var/lib/devbox"
	crdTestProfileDPath     = "/etc/profile.d"
	crdTestCfgMountPath     = "/etc/my-cfg"
	crdTestWorkspaceDir     = "/workspace"
	crdTestEnvFromPrefix    = "APP_"
	crdTestCfgVolName       = "cfg"
	crdTestCfgMapName       = "my-cfg"
	crdTestZshPath          = "/bin/zsh"
	crdTestHealthzPath      = "/healthz"
	crdTestLoopbackIPv4     = "127.0.0.1"
	crdTestLocalhost        = "localhost"
	crdTestLocalTZ          = "Local"
	crdTestStateMountPath   = "/run/devbox-state"
	crdTestRegistrySecret   = "box-registry"
	crdTestPullSecret       = "team-regcred"
	crdTestBlankSpaces      = "   "
	crdTestInvalidImageRef  = ":::invalid-ref"
	crdTestGPUDockerTpl     = "gpu-docker"
	crdTestScratchVol       = "scratch"
)

var crdTestCounter int

func newMinimalDevBox(name, ns string) *devpilotv1alpha1.DevBox {
	return &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: crdTestImage,
			RootDisk: devpilotv1alpha1.RootDiskSpec{
				Size:             apiresource.MustParse("50Gi"),
				StorageClassName: crdTestStorageNVMe,
			},
		},
	}
}

func newMinimalCommit(name, ns string) *devpilotv1alpha1.DevBoxCommit {
	return &devpilotv1alpha1.DevBoxCommit{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: devpilotv1alpha1.DevBoxCommitSpec{
			DevBoxName: crdTestBoxName,
			Destination: devpilotv1alpha1.CommitDestination{
				Repository: crdTestRepo,
				Tags:       []string{"v1"},
			},
		},
	}
}

var _ = Describe("CRD OpenAPI, CEL and Shipped Examples Admission", func() {
	var namespace string

	BeforeEach(func() {
		crdTestCounter++
		namespace = fmt.Sprintf("crd-%d-%d", GinkgoRandomSeed(), crdTestCounter)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		})).To(Succeed())
	})

	AfterEach(func() {
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		}))).To(Succeed())
	})

	Context("Shipped examples and samples", func() {
		It("admits every YAML manifest in deploy/examples and config/samples via API server dry-run", func() {
			dirs := []string{
				filepath.Join("..", "..", "..", "deploy", "examples"),
				filepath.Join("..", "..", "..", "config", "samples"),
			}

			validatedFiles := 0
			for _, dir := range dirs {
				entries, err := os.ReadDir(dir)
				Expect(err).NotTo(HaveOccurred())
				for _, entry := range entries {
					if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") || entry.Name() == "kustomization.yaml" {
						continue
					}
					path := filepath.Join(dir, entry.Name())
					f, openErr := os.Open(path)
					Expect(openErr).NotTo(HaveOccurred(), "open %s", path)

					decoder := k8syaml.NewYAMLOrJSONDecoder(f, 4096)
					docsInFile := 0
					for {
						obj := &unstructured.Unstructured{}
						decodeErr := decoder.Decode(obj)
						if errors.Is(decodeErr, io.EOF) {
							break
						}
						Expect(decodeErr).NotTo(HaveOccurred(), "decode %s", path)
						if len(obj.Object) == 0 {
							continue
						}
						Expect(obj.GetAPIVersion()).To(Equal(devpilotv1alpha1.GroupVersion.String()), "apiVersion in %s", path)

						// ImagePrewarm and DevBoxTemplate are cluster-scoped; other resources live in a namespace.
						if obj.GetKind() != "ImagePrewarm" && obj.GetKind() != "DevBoxTemplate" {
							obj.SetNamespace(namespace)
						} else {
							obj.SetName(fmt.Sprintf("%s-%d", obj.GetName(), crdTestCounter))
						}

						Expect(k8sClient.Create(ctx, obj, client.DryRunAll, client.FieldValidation("Strict"))).To(Succeed(),
							"manifest %s doc %d should pass CRD schema, CEL and webhooks", path, docsInFile)
						docsInFile++
					}
					Expect(f.Close()).To(Succeed())
					Expect(docsInFile).To(BeNumerically(">=", 1), "expected at least one document in %s", path)
					validatedFiles++
				}
			}
			Expect(validatedFiles).To(BeNumerically(">=", 8))
		})
	})

	Context("DevBox API server schema, CEL and webhook enforcement", func() {
		It("populates CRD schema and webhook defaults for a minimal DevBox", func() {
			raw := &unstructured.Unstructured{
				Object: map[string]any{
					crdTestFieldAPIVersion: devpilotv1alpha1.GroupVersion.String(),
					crdTestFieldKind:       crdTestKindDevBox,
					crdTestFieldMetadata: map[string]any{
						crdTestFieldName:      "defaults-box",
						crdTestFieldNamespace: namespace,
					},
					crdTestFieldSpec: map[string]any{
						"image": crdTestImage,
					},
				},
			}
			Expect(k8sClient.Create(ctx, raw)).To(Succeed())

			got := &devpilotv1alpha1.DevBox{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "defaults-box"}, got)).To(Succeed())
			Expect(got.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateRunning))
			Expect(got.Spec.RootDisk.Size).To(Equal(apiresource.MustParse(devpilotv1alpha1.DefaultRootDiskSize)))
			Expect(got.Spec.Resources.Limits).To(BeEmpty())
			Expect(got.Spec.Resources.Requests).To(BeEmpty())
			Expect(got.Spec.Scheduling.Prepull).To(Equal(devpilotv1alpha1.PrepullPolicyAuto))

			By("also defaulting rootDisk.size to 100Gi when only storageClassName is set")
			rawSCOnly := &unstructured.Unstructured{
				Object: map[string]any{
					crdTestFieldAPIVersion: devpilotv1alpha1.GroupVersion.String(),
					crdTestFieldKind:       crdTestKindDevBox,
					crdTestFieldMetadata: map[string]any{
						crdTestFieldName:      "defaults-sc-only",
						crdTestFieldNamespace: namespace,
					},
					crdTestFieldSpec: map[string]any{
						"image": crdTestImage,
						"rootDisk": map[string]any{
							"storageClassName": crdTestStorageNVMe,
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, rawSCOnly)).To(Succeed())
			gotSCOnly := &devpilotv1alpha1.DevBox{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "defaults-sc-only"}, gotSCOnly)).To(Succeed())
			Expect(gotSCOnly.Spec.RootDisk.Size).To(Equal(apiresource.MustParse(devpilotv1alpha1.DefaultRootDiskSize)))
			Expect(gotSCOnly.Spec.RootDisk.StorageClassName).To(Equal(crdTestStorageNVMe))
		})

		It("admits a DevBox with omitted rootDisk.storageClassName, allows backfill, and enforces immutability while bound", func() {
			box := newMinimalDevBox("default-sc-box", namespace)
			box.Spec.RootDisk.StorageClassName = ""
			Expect(k8sClient.Create(ctx, box)).To(Succeed())

			key := client.ObjectKeyFromObject(box)
			updated := &devpilotv1alpha1.DevBox{}
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			updated.Status.RootDiskPVC = "default-sc-box-rootdisk"
			updated.Status.RootDisk = &devpilotv1alpha1.RootDiskStatus{StorageClassName: crdTestStorageNVMe}
			Expect(k8sClient.Status().Update(ctx, updated)).To(Succeed())

			By("rejecting mutation to a different storageClass while bound")
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			updated.Spec.RootDisk.StorageClassName = crdTestStorageVast
			Expect(k8sClient.Update(ctx, updated)).NotTo(Succeed())

			By("allowing explicit backfill matching the bound storageClass")
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			updated.Spec.RootDisk.StorageClassName = crdTestStorageNVMe
			Expect(k8sClient.Update(ctx, updated)).To(Succeed())

			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			updated.Spec.RootDisk.Size = apiresource.MustParse("80Gi")
			Expect(k8sClient.Update(ctx, updated)).To(Succeed())
		})

		It("rejects invalid user inputs via OpenAPI and CEL rules", func() {
			By("rejecting reserved DEVBOX_*, NVIDIA_*, and LD_* env variables")
			for i, name := range []string{
				"DEVBOX_ROOT_DISK", "NVIDIA_VISIBLE_DEVICES", crdTestLDPreload, "LD_AUDIT", crdTestLDLibraryPath,
			} {
				envBox := newMinimalDevBox(fmt.Sprintf("bad-env-%d", i), namespace)
				envBox.Spec.Env = []corev1.EnvVar{{Name: name, Value: "/bad"}}
				Expect(k8sClient.Create(ctx, envBox)).NotTo(Succeed(), "expected env %s to be rejected by CRD CEL/webhook", name)
			}

			By("rejecting empty-key and control-plane tolerations while allowing GPU tolerations")
			for i, tol := range []corev1.Toleration{
				{Operator: corev1.TolerationOpExists},
				{Key: "", Operator: corev1.TolerationOpExists},
				{Key: "", Operator: corev1.TolerationOpEqual, Value: "x"},
				{Key: "node-role.kubernetes.io/control-plane", Operator: corev1.TolerationOpExists},
				{Key: "node-role.kubernetes.io/master", Effect: corev1.TaintEffectNoSchedule},
			} {
				tolBox := newMinimalDevBox(fmt.Sprintf("bad-tol-%d", i), namespace)
				tolBox.Spec.Tolerations = []corev1.Toleration{tol}
				Expect(k8sClient.Create(ctx, tolBox)).NotTo(Succeed(), "expected toleration %+v to be rejected", tol)
			}
			okTolBox := newMinimalDevBox("ok-gpu-tol", namespace)
			okTolBox.Spec.Tolerations = []corev1.Toleration{
				{Key: crdTestGPUTaintKey, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
			}
			Expect(k8sClient.Create(ctx, okTolBox)).To(Succeed())

			By("rejecting reserved port names and duplicate port numbers")
			reservedPortBox := newMinimalDevBox("bad-port-name", namespace)
			reservedPortBox.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{{Name: "ssh", Port: 2222}}
			Expect(k8sClient.Create(ctx, reservedPortBox)).NotTo(Succeed())

			dupPortBox := newMinimalDevBox("dup-port-num", namespace)
			dupPortBox.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{
				{Name: crdTestPortWeb, Port: 8080},
				{Name: "metrics", Port: 8080},
			}
			Expect(k8sClient.Create(ctx, dupPortBox)).NotTo(Succeed())

			By("rejecting reserved volume names, duplicate mountPaths, root/traversal paths, and out-of-range shmSizePercent")
			for i, reservedVol := range []string{"shm", "devbox-state"} {
				badVolName := newMinimalDevBox(fmt.Sprintf("bad-vol-name-%d", i), namespace)
				badVolName.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
					Name:                  reservedVol,
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: crdTestPVC},
					MountPath:             crdTestDataMount,
				}}
				Expect(k8sClient.Create(ctx, badVolName)).NotTo(Succeed(), "expected reserved volume name %q to be rejected", reservedVol)
			}

			dupVolPath := newMinimalDevBox("dup-vol-path", namespace)
			dupVolPath.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{
				{Name: "a", PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: crdTestPVC}, MountPath: crdTestDataMount},
				{Name: "b", PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "pvc-2"}, MountPath: crdTestDataMount},
			}
			Expect(k8sClient.Create(ctx, dupVolPath)).NotTo(Succeed())

			traversalPath := newMinimalDevBox("bad-vol-traversal", namespace)
			for _, badPath := range []string{
				"/data/../dev/shm", "/run/./devbox", "/data/", "/run", "/mnt", "/dev", crdTestProcMountPath, "/sys",
				crdTestSSHMountPath, "/run/devbox-docker", "/run/devbox-docker/bin",
				crdTestStateMountPath, "/run/devbox-state/ready",
				"/mnt/.devbox-docker", "/mnt/.devbox-docker/overlay2",
				crdTestVarLibDevBoxPath, "/var/lib/devbox/state", crdTestProfileDPath, "/etc/profile.d/zz.sh",
			} {
				traversalPath.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
					Name:                  "a",
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: crdTestPVC},
					MountPath:             badPath,
				}}
				Expect(k8sClient.Create(ctx, traversalPath)).NotTo(Succeed(), "expected mountPath %q to be rejected", badPath)
			}

			for i, envName := range []string{"NVIDIA_DRIVER_CAPABILITIES", crdTestLDPreload, crdTestLDLibraryPath} {
				badCommitEnv := newMinimalCommit(fmt.Sprintf("bad-commit-env-%d", i), namespace)
				badCommitEnv.Spec.Changes = &devpilotv1alpha1.CommitChanges{
					Env: []devpilotv1alpha1.NameValue{{Name: envName, Value: "evil"}},
				}
				Expect(k8sClient.Create(ctx, badCommitEnv)).NotTo(Succeed(), "expected CommitChanges.Env %s to be rejected", envName)
			}

			badShm := newMinimalDevBox("bad-shm", namespace)
			badShm.Spec.ShmSizePercent = new(int32(0))
			Expect(k8sClient.Create(ctx, badShm)).NotTo(Succeed())
			badShm.Spec.ShmSizePercent = new(int32(101))
			Expect(k8sClient.Create(ctx, badShm)).NotTo(Succeed())
		})

		It("enforces update immutability and allows rootDisk expansion and post-reset storageClass change", func() {
			box := newMinimalDevBox("immutable-box", namespace)
			Expect(k8sClient.Create(ctx, box)).To(Succeed())
			key := client.ObjectKeyFromObject(box)

			updated := &devpilotv1alpha1.DevBox{}
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			updated.Status.RootDiskPVC = "immutable-box-rootdisk"
			updated.Status.RootDisk = &devpilotv1alpha1.RootDiskStatus{StorageClassName: crdTestStorageNVMe}
			Expect(k8sClient.Status().Update(ctx, updated)).To(Succeed())

			By("rejecting storageClassName mutation while rootDiskPVC exists")
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			updated.Spec.RootDisk.StorageClassName = crdTestStorageVast
			Expect(k8sClient.Update(ctx, updated)).NotTo(Succeed())

			By("rejecting rootDisk shrinking")
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			updated.Spec.RootDisk.Size = apiresource.MustParse("20Gi")
			Expect(k8sClient.Update(ctx, updated)).NotTo(Succeed())

			By("allowing rootDisk growth")
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			updated.Spec.RootDisk.Size = apiresource.MustParse("100Gi")
			Expect(k8sClient.Update(ctx, updated)).To(Succeed())

			By("allowing storageClassName change once ResetRootDisk clears status.rootDiskPVC")
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			updated.Status.RootDiskPVC = ""
			updated.Status.RootDisk = nil
			Expect(k8sClient.Status().Update(ctx, updated)).To(Succeed())

			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			updated.Spec.RootDisk.StorageClassName = crdTestStorageVast
			Expect(k8sClient.Update(ctx, updated)).To(Succeed())

			By("protecting spec.image once activeImageDigest is pinned")
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			updated.Status.ActiveImage = crdTestImage
			updated.Status.ActiveImageDigest = testPinnedDigest
			Expect(k8sClient.Status().Update(ctx, updated)).To(Succeed())

			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			updated.Spec.Image = testOtherImage
			err := k8sClient.Update(ctx, updated)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("DevBoxOperation"))

			By("enforcing docker.dataDisk default size and monotonic growth via CEL")
			dockerPersistBox := newMinimalDevBox("docker-persist-cel", namespace)
			dockerPersistBox.Spec.Docker = &devpilotv1alpha1.DockerSpec{
				Enabled:  true,
				DataDisk: &devpilotv1alpha1.DockerDiskSpec{},
			}
			Expect(k8sClient.Create(ctx, dockerPersistBox)).To(Succeed())
			Expect(dockerPersistBox.Spec.Docker.DataDisk.Size.Cmp(apiresource.MustParse("50Gi"))).To(Equal(0))

			dockerPersistKey := client.ObjectKeyFromObject(dockerPersistBox)
			Expect(k8sClient.Get(ctx, dockerPersistKey, dockerPersistBox)).To(Succeed())
			dockerPersistBox.Spec.Docker.DataDisk.Size = apiresource.MustParse("20Gi")
			Expect(k8sClient.Update(ctx, dockerPersistBox)).NotTo(Succeed())

			Expect(k8sClient.Get(ctx, dockerPersistKey, dockerPersistBox)).To(Succeed())
			dockerPersistBox.Spec.Docker.DataDisk.Size = apiresource.MustParse("80Gi")
			Expect(k8sClient.Update(ctx, dockerPersistBox)).To(Succeed())

			By("preserving zero docker.dataDisk.size on template-backed DevBoxes so template defaults inherit")
			tplDockerBox := &devpilotv1alpha1.DevBox{
				ObjectMeta: metav1.ObjectMeta{Name: "tpl-docker-inherit", Namespace: namespace},
				Spec: devpilotv1alpha1.DevBoxSpec{
					TemplateRef: &devpilotv1alpha1.DevBoxTemplateRef{Name: "gpu-docker-tpl"},
					Docker: &devpilotv1alpha1.DockerSpec{
						Enabled:  true,
						DataDisk: &devpilotv1alpha1.DockerDiskSpec{},
					},
				},
			}
			Expect(k8sClient.Create(ctx, tplDockerBox)).To(Succeed())
			Expect(tplDockerBox.Spec.Docker.DataDisk.Size.IsZero()).To(BeTrue())
		})

		It("admits v0.9.0 DevBox fields, enforces deletionProtection on DELETE, and rejects invalid CEL inputs", func() {
			By("admitting a template-backed DevBox without spec.image and rejecting one with neither")
			tplBox := &unstructured.Unstructured{
				Object: map[string]any{
					crdTestFieldAPIVersion: devpilotv1alpha1.GroupVersion.String(),
					crdTestFieldKind:       crdTestKindDevBox,
					crdTestFieldMetadata: map[string]any{
						crdTestFieldName:      "from-template",
						crdTestFieldNamespace: namespace,
					},
					crdTestFieldSpec: map[string]any{
						"templateRef": map[string]any{
							crdTestFieldName: "pytorch-default",
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, tplBox)).To(Succeed())

			neither := &unstructured.Unstructured{
				Object: map[string]any{
					crdTestFieldAPIVersion: devpilotv1alpha1.GroupVersion.String(),
					crdTestFieldKind:       crdTestKindDevBox,
					crdTestFieldMetadata: map[string]any{
						crdTestFieldName:      "no-image-or-tpl",
						crdTestFieldNamespace: namespace,
					},
					crdTestFieldSpec: map[string]any{},
				},
			}
			Expect(k8sClient.Create(ctx, neither)).NotTo(Succeed())

			By("admitting full v0.9.0 spec fields, status.diagnostics, and deletionProtection")
			now := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
			autoStop := metav1.NewTime(now.Add(2 * time.Hour))
			fullBox := newMinimalDevBox("v090-full", namespace)
			fullBox.Spec.WorkingDir = crdTestWorkspaceDir
			fullBox.Spec.EnvFrom = []corev1.EnvFromSource{
				{Prefix: crdTestEnvFromPrefix, ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "app-cfg"}}},
			}
			fullBox.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{
				{
					Name:      crdTestCfgVolName,
					ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: crdTestCfgMapName}},
					MountPath: crdTestCfgMountPath,
					SubPath:   "conf/app.yaml",
				},
				{
					Name:      "tmp-scratch",
					EmptyDir:  &corev1.EmptyDirVolumeSource{SizeLimit: new(apiresource.MustParse("1Gi"))},
					MountPath: "/tmp/scratch",
				},
			}
			fullBox.Spec.Access = devpilotv1alpha1.DevBoxAccess{
				AutoWake: true,
				SSH: &devpilotv1alpha1.SSHAccess{
					AuthorizedKeys:             []string{crdTestSSHPubKey},
					Shell:                      crdTestZshPath,
					AllowAgentForwarding:       true,
					AllowReversePortForwarding: true,
				},
				Ports: []devpilotv1alpha1.DevBoxPort{
					{Name: crdTestPortWeb, Port: 8080},
					{Name: "tcp-app", Port: 9000, Protocol: devpilotv1alpha1.PortProtocolTCP, Visibility: devpilotv1alpha1.PortVisibilityPublic},
				},
			}
			fullBox.Spec.Lifecycle = devpilotv1alpha1.DevBoxLifecycle{
				IdleShutdownMinutes:   30,
				MaxRunDurationMinutes: 240,
				AutoStopAt:            &autoStop,
				Schedule: &devpilotv1alpha1.DevBoxSchedule{
					StartCron: crdTestWeekdayStartCron,
					StopCron:  "0 21 * * 1-5",
					TimeZone:  "UTC",
				},
				RetentionExempt:    true,
				DeletionProtection: new(true),
				PostCreateCommand:  []string{crdTestShPath, "-c", "echo init"},
				PostStartCommand:   []string{crdTestShPath, "-c", "echo start"},
			}
			fullBox.Spec.Security = &devpilotv1alpha1.DevBoxSecurity{
				RunAsUser:          new(int64(1000)),
				RunAsGroup:         new(int64(1000)),
				FSGroup:            new(int64(1000)),
				SupplementalGroups: []int64{44},
			}
			fullBox.Spec.ReadinessProbe = &devpilotv1alpha1.DevBoxProbe{
				HTTPGet:       &corev1.HTTPGetAction{Path: crdTestHealthzPath, Port: intstr.FromInt32(8080)},
				PeriodSeconds: 10,
			}
			fullBox.Spec.StartupProbe = &devpilotv1alpha1.DevBoxProbe{
				TCPSocket:        &corev1.TCPSocketAction{Port: intstr.FromInt32(8080)},
				SuccessThreshold: 1,
				FailureThreshold: 30,
			}
			Expect(k8sClient.Create(ctx, fullBox)).To(Succeed())

			key := client.ObjectKeyFromObject(fullBox)
			got := &devpilotv1alpha1.DevBox{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			Expect(got.Spec.Access.Ports[0].Protocol).To(Equal(devpilotv1alpha1.PortProtocolHTTP))
			Expect(got.Spec.Access.Ports[0].Visibility).To(Equal(devpilotv1alpha1.PortVisibilityPrivate))
			Expect(got.Spec.Access.Ports[1].Protocol).To(Equal(devpilotv1alpha1.PortProtocolTCP))
			Expect(got.Spec.Access.Ports[1].Visibility).To(Equal(devpilotv1alpha1.PortVisibilityPublic))

			got.Status.StopReason = devpilotv1alpha1.StopReasonMaxRunDuration
			got.Status.Diagnostics = &devpilotv1alpha1.DevBoxDiagnostics{
				RootDiskPercent:    72,
				RootDiskUsedBytes:  72 << 30,
				RootDiskTotalBytes: 100 << 30,
				OOMKills:           1,
				LastOOMAt:          &now,
				GPUActive:          true,
				SampledAt:          &now,
			}
			Expect(k8sClient.Status().Update(ctx, got)).To(Succeed())

			By("blocking DELETE via webhook while deletionProtection is true, then allowing once cleared")
			Expect(k8sClient.Delete(ctx, got)).NotTo(Succeed())
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			got.Spec.Lifecycle.DeletionProtection = new(false)
			Expect(k8sClient.Update(ctx, got)).To(Succeed())
			Expect(k8sClient.Delete(ctx, got)).To(Succeed())

			By("blocking DELETE when deletionProtection is inherited from a DevBoxTemplate and allowing explicit false opt-out")
			delTplName := fmt.Sprintf("tpl-del-protect-%d", crdTestCounter)
			delTpl := &devpilotv1alpha1.DevBoxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: delTplName},
				Spec: devpilotv1alpha1.DevBoxTemplateSpec{
					Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
						Image: crdTestImage,
						Lifecycle: &devpilotv1alpha1.DevBoxLifecycle{
							DeletionProtection: new(true),
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, delTpl)).To(Succeed())
			DeferCleanup(func() {
				_ = client.IgnoreNotFound(k8sClient.Delete(ctx, delTpl))
			})

			inheritedBox := &devpilotv1alpha1.DevBox{
				ObjectMeta: metav1.ObjectMeta{Name: "tpl-del-protected-box", Namespace: namespace},
				Spec: devpilotv1alpha1.DevBoxSpec{
					TemplateRef: &devpilotv1alpha1.DevBoxTemplateRef{Name: delTplName},
				},
			}
			Expect(k8sClient.Create(ctx, inheritedBox)).To(Succeed())
			err := k8sClient.Delete(ctx, inheritedBox)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsForbidden(err)).To(BeTrue())

			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(inheritedBox), inheritedBox)).To(Succeed())
			inheritedBox.Spec.Lifecycle.DeletionProtection = new(false)
			Expect(k8sClient.Update(ctx, inheritedBox)).To(Succeed())
			Expect(k8sClient.Delete(ctx, inheritedBox)).To(Succeed())

			By("rejecting invalid v0.9.0 fields via CEL and webhook")
			badSub := newMinimalDevBox("bad-subpath", namespace)
			badSub.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
				Name:      "s",
				EmptyDir:  &corev1.EmptyDirVolumeSource{},
				MountPath: crdTestDataMount,
				SubPath:   "../escape",
			}}
			Expect(k8sClient.Create(ctx, badSub)).NotTo(Succeed())

			badEnvFrom := newMinimalDevBox("bad-envfrom", namespace)
			badEnvFrom.Spec.EnvFrom = []corev1.EnvFromSource{{
				SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: crdTestHostKeySecret}},
			}}
			Expect(k8sClient.Create(ctx, badEnvFrom)).NotTo(Succeed())

			badSecretKeyRef := newMinimalDevBox("bad-env-secretref", namespace)
			badSecretKeyRef.Spec.Env = []corev1.EnvVar{{
				Name: "STOLEN",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: crdTestHostKeySecret},
						Key:                  crdTestHostKeyDataKey,
					},
				},
			}}
			Expect(k8sClient.Create(ctx, badSecretKeyRef)).NotTo(Succeed())

			badProbe := newMinimalDevBox("bad-probe", namespace)
			badProbe.Spec.StartupProbe = &devpilotv1alpha1.DevBoxProbe{
				TCPSocket:        &corev1.TCPSocketAction{Port: intstr.FromInt32(8080)},
				SuccessThreshold: 2,
			}
			Expect(k8sClient.Create(ctx, badProbe)).NotTo(Succeed())

			badSec := newMinimalDevBox("bad-sec", namespace)
			badSec.Spec.Security = &devpilotv1alpha1.DevBoxSecurity{RunAsUser: new(int64(-1))}
			Expect(k8sClient.Create(ctx, badSec)).NotTo(Succeed())

			badSecMax := newMinimalDevBox("bad-sec-max", namespace)
			badSecMax.Spec.Security = &devpilotv1alpha1.DevBoxSecurity{RunAsUser: new(int64(2147483648))}
			Expect(k8sClient.Create(ctx, badSecMax)).NotTo(Succeed())

			badSecSuppMax := newMinimalDevBox("bad-sec-supp-max", namespace)
			badSecSuppMax.Spec.Security = &devpilotv1alpha1.DevBoxSecurity{SupplementalGroups: []int64{2147483648}}
			Expect(k8sClient.Create(ctx, badSecSuppMax)).NotTo(Succeed())

			By("rejecting empty and managed imagePullSecrets via CEL and admitting valid ones")
			for i, badSecName := range []string{"", crdTestHostKeySecret, crdTestRegistrySecret} {
				badPull := newMinimalDevBox(fmt.Sprintf("bad-pull-%d", i), namespace)
				badPull.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: badSecName}}
				Expect(k8sClient.Create(ctx, badPull)).NotTo(Succeed(), "expected imagePullSecret %q to be rejected", badSecName)
			}
			okPull := newMinimalDevBox("ok-pull", namespace)
			okPull.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: crdTestPullSecret}}
			Expect(k8sClient.Create(ctx, okPull)).To(Succeed())

			By("admitting disabled docker with zero dataDisk.size through Default, CEL, and ValidateCreate")
			disabledDockerBox := newMinimalDevBox("disabled-docker-box", namespace)
			disabledDockerBox.Spec.Docker = &devpilotv1alpha1.DockerSpec{
				Enabled:  false,
				DataDisk: &devpilotv1alpha1.DockerDiskSpec{},
			}
			Expect(k8sClient.Create(ctx, disabledDockerBox)).To(Succeed())

			badWorkdir := newMinimalDevBox("bad-wd", namespace)
			badWorkdir.Spec.WorkingDir = "relative/path"
			Expect(k8sClient.Create(ctx, badWorkdir)).NotTo(Succeed())

			By("rejecting non-empty probe hosts (H2) including loopback via CEL and webhook")
			for i, host := range []string{crdTestLoopbackIPv4, crdTestLocalhost} {
				badProbeHost := newMinimalDevBox(fmt.Sprintf("bad-probe-host-%d", i), namespace)
				badProbeHost.Spec.ReadinessProbe = &devpilotv1alpha1.DevBoxProbe{
					HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromInt32(8080), Host: host},
				}
				Expect(k8sClient.Create(ctx, badProbeHost)).NotTo(Succeed())
			}

			By("rejecting invalid SSH authorizedKeys and OpenSSH options (H7) via webhook")
			for i, badKey := range []string{
				"ssh-ed25519 not-valid",
				`command="/bin/false" ` + crdTestSSHPubKey,
				`restrict ` + crdTestSSHPubKey,
			} {
				badSSHBox := newMinimalDevBox(fmt.Sprintf("bad-ssh-%d", i), namespace)
				badSSHBox.Spec.Access.SSH = &devpilotv1alpha1.SSHAccess{
					AuthorizedKeys: []string{badKey},
				}
				Expect(k8sClient.Create(ctx, badSSHBox)).NotTo(Succeed())
			}
		})
	})

	Context("DevBoxOperation CRD validation", func() {
		It("enforces immutability, targetImage, snapshotName, and consistency rules", func() {
			op := &devpilotv1alpha1.DevBoxOperation{
				ObjectMeta: metav1.ObjectMeta{Name: "reset-op", Namespace: namespace},
				Spec: devpilotv1alpha1.DevBoxOperationSpec{
					DevBoxName: crdTestBoxName,
					Type:       devpilotv1alpha1.OperationTypeResetRootDisk,
				},
			}
			Expect(k8sClient.Create(ctx, op)).To(Succeed())

			got := &devpilotv1alpha1.DevBoxOperation{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(op), got)).To(Succeed())
			got.Spec.Type = devpilotv1alpha1.OperationTypeRebase
			err := k8sClient.Update(ctx, got)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("DevBoxOperation spec is immutable"))

			badReset := &devpilotv1alpha1.DevBoxOperation{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-reset-op", Namespace: namespace},
				Spec: devpilotv1alpha1.DevBoxOperationSpec{
					DevBoxName:  crdTestBoxName,
					Type:        devpilotv1alpha1.OperationTypeResetRootDisk,
					TargetImage: crdTestImage,
				},
			}
			Expect(k8sClient.Create(ctx, badReset)).NotTo(Succeed())

			rebaseOp := &devpilotv1alpha1.DevBoxOperation{
				ObjectMeta: metav1.ObjectMeta{Name: "rebase-op", Namespace: namespace},
				Spec: devpilotv1alpha1.DevBoxOperationSpec{
					DevBoxName:  crdTestBoxName,
					Type:        devpilotv1alpha1.OperationTypeRebase,
					TargetImage: crdTestImage,
				},
			}
			Expect(k8sClient.Create(ctx, rebaseOp)).To(Succeed())

			restartOp := &devpilotv1alpha1.DevBoxOperation{
				ObjectMeta: metav1.ObjectMeta{Name: "restart-op", Namespace: namespace},
				Spec: devpilotv1alpha1.DevBoxOperationSpec{
					DevBoxName: crdTestBoxName,
					Type:       devpilotv1alpha1.OperationTypeRestart,
				},
			}
			Expect(k8sClient.Create(ctx, restartOp)).To(Succeed())

			badRestart := &devpilotv1alpha1.DevBoxOperation{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-restart-op", Namespace: namespace},
				Spec: devpilotv1alpha1.DevBoxOperationSpec{
					DevBoxName:  crdTestBoxName,
					Type:        devpilotv1alpha1.OperationTypeRestart,
					TargetImage: crdTestImage,
				},
			}
			Expect(k8sClient.Create(ctx, badRestart)).NotTo(Succeed())

			By("supporting Snapshot operations with optional snapshotName and consistency")
			snapAuto := &devpilotv1alpha1.DevBoxOperation{
				ObjectMeta: metav1.ObjectMeta{Name: "snap-auto-op", Namespace: namespace},
				Spec: devpilotv1alpha1.DevBoxOperationSpec{
					DevBoxName: crdTestBoxName,
					Type:       devpilotv1alpha1.OperationTypeSnapshot,
				},
			}
			Expect(k8sClient.Create(ctx, snapAuto)).To(Succeed())

			snapNamed := &devpilotv1alpha1.DevBoxOperation{
				ObjectMeta: metav1.ObjectMeta{Name: "snap-named-op", Namespace: namespace},
				Spec: devpilotv1alpha1.DevBoxOperationSpec{
					DevBoxName:   crdTestBoxName,
					Type:         devpilotv1alpha1.OperationTypeSnapshot,
					SnapshotName: "checkpoint-1",
					Consistency:  devpilotv1alpha1.ConsistencyFreeze,
				},
			}
			Expect(k8sClient.Create(ctx, snapNamed)).To(Succeed())
			snapNamed.Status.SnapshotName = "checkpoint-1"
			Expect(k8sClient.Status().Update(ctx, snapNamed)).To(Succeed())

			badConsistency := &devpilotv1alpha1.DevBoxOperation{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-consistency-op", Namespace: namespace},
				Spec: devpilotv1alpha1.DevBoxOperationSpec{
					DevBoxName:  crdTestBoxName,
					Type:        devpilotv1alpha1.OperationTypeRestart,
					Consistency: devpilotv1alpha1.ConsistencySync,
				},
			}
			Expect(k8sClient.Create(ctx, badConsistency)).NotTo(Succeed())

			badRestoreMissingSnap := &devpilotv1alpha1.DevBoxOperation{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-restore-op", Namespace: namespace},
				Spec: devpilotv1alpha1.DevBoxOperationSpec{
					DevBoxName: crdTestBoxName,
					Type:       devpilotv1alpha1.OperationTypeRestoreRootDisk,
				},
			}
			Expect(k8sClient.Create(ctx, badRestoreMissingSnap)).NotTo(Succeed())

			badRestartWithSnap := &devpilotv1alpha1.DevBoxOperation{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-restart-snap-op", Namespace: namespace},
				Spec: devpilotv1alpha1.DevBoxOperationSpec{
					DevBoxName:   crdTestBoxName,
					Type:         devpilotv1alpha1.OperationTypeRestart,
					SnapshotName: "unexpected",
				},
			}
			Expect(k8sClient.Create(ctx, badRestartWithSnap)).NotTo(Succeed())
		})
	})

	Context("DevBoxTemplate CRD validation", func() {
		It("admits cluster-scoped templates, allows updating defaults.rootDisk.size, and enforces CEL rules", func() {
			tplName := fmt.Sprintf("tpl-pytorch-%d", crdTestCounter)
			tpl := &devpilotv1alpha1.DevBoxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: tplName},
				Spec: devpilotv1alpha1.DevBoxTemplateSpec{
					DisplayName: "PyTorch GPU",
					Description: "Standard PyTorch training image with 200Gi root disk",
					Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
						Image:      crdTestImage,
						WorkingDir: crdTestWorkspaceDir,
						RootDisk: &devpilotv1alpha1.RootDiskSpec{
							Size:             apiresource.MustParse("200Gi"),
							StorageClassName: crdTestStorageNVMe,
						},
						Security: &devpilotv1alpha1.DevBoxSecurity{
							RunAsUser: new(int64(1000)),
						},
						ReadinessProbe: &devpilotv1alpha1.DevBoxProbe{
							TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8888)},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, tpl)).To(Succeed())
			DeferCleanup(func() {
				_ = client.IgnoreNotFound(k8sClient.Delete(ctx, tpl))
			})

			got := &devpilotv1alpha1.DevBoxTemplate{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tpl), got)).To(Succeed())
			Expect(got.Spec.Defaults.Image).To(Equal(crdTestImage))

			By("allowing admins to lower defaults.rootDisk.size on an existing template")
			got.Spec.Defaults.RootDisk.Size = apiresource.MustParse("100Gi")
			Expect(k8sClient.Update(ctx, got)).To(Succeed())

			By("rejecting reserved env variables and managed secretKeyRef in template defaults")
			badTpl := &devpilotv1alpha1.DevBoxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("tpl-bad-%d", crdTestCounter)},
				Spec: devpilotv1alpha1.DevBoxTemplateSpec{
					Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
						Env: []corev1.EnvVar{{Name: "DEVBOX_ROOT_DISK", Value: "/evil"}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, badTpl)).NotTo(Succeed())

			badTplSecret := &devpilotv1alpha1.DevBoxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("tpl-bad-sec-%d", crdTestCounter)},
				Spec: devpilotv1alpha1.DevBoxTemplateSpec{
					Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
						Env: []corev1.EnvVar{{
							Name: "LEAKED_KEY",
							ValueFrom: &corev1.EnvVarSource{
								SecretKeyRef: &corev1.SecretKeySelector{
									LocalObjectReference: corev1.LocalObjectReference{Name: crdTestHostKeySecret},
									Key:                  crdTestHostKeyDataKey,
								},
							},
						}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, badTplSecret)).NotTo(Succeed())

			By("enforcing DevBoxTemplate validating webhook for cron, timezone, probe host (H2), SSH keys (H7), and L2 mounts")
			badTplCron := &devpilotv1alpha1.DevBoxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("tpl-bad-cron-%d", crdTestCounter)},
				Spec: devpilotv1alpha1.DevBoxTemplateSpec{
					Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
						Lifecycle: &devpilotv1alpha1.DevBoxLifecycle{
							Schedule: &devpilotv1alpha1.DevBoxSchedule{
								StartCron: "bad cron",
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, badTplCron)).NotTo(Succeed())

			badTplTZ := &devpilotv1alpha1.DevBoxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("tpl-bad-tz-%d", crdTestCounter)},
				Spec: devpilotv1alpha1.DevBoxTemplateSpec{
					Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
						Lifecycle: &devpilotv1alpha1.DevBoxLifecycle{
							Schedule: &devpilotv1alpha1.DevBoxSchedule{
								StartCron: crdTestWeekdayStartCron,
								TimeZone:  crdTestLocalTZ,
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, badTplTZ)).NotTo(Succeed())

			badTplProbe := &devpilotv1alpha1.DevBoxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("tpl-bad-probe-%d", crdTestCounter)},
				Spec: devpilotv1alpha1.DevBoxTemplateSpec{
					Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
						ReadinessProbe: &devpilotv1alpha1.DevBoxProbe{
							HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromInt32(8080), Host: crdTestLoopbackIPv4},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, badTplProbe)).NotTo(Succeed())

			badTplSSH := &devpilotv1alpha1.DevBoxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("tpl-bad-ssh-%d", crdTestCounter)},
				Spec: devpilotv1alpha1.DevBoxTemplateSpec{
					Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
						Access: &devpilotv1alpha1.DevBoxAccess{
							SSH: &devpilotv1alpha1.SSHAccess{
								AuthorizedKeys: []string{`restrict ` + crdTestSSHPubKey},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, badTplSSH)).NotTo(Succeed())

			badTplMount := &devpilotv1alpha1.DevBoxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("tpl-bad-mount-%d", crdTestCounter)},
				Spec: devpilotv1alpha1.DevBoxTemplateSpec{
					Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
						Volumes: []devpilotv1alpha1.DevBoxVolume{{
							Name:      "bad-mount",
							EmptyDir:  &corev1.EmptyDirVolumeSource{},
							MountPath: crdTestVarLibDevBoxPath,
						}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, badTplMount)).NotTo(Succeed())
		})
	})

	Context("DevBoxCommit and ImagePrewarm CRD validation", func() {
		It("applies defaults and rejects post-create DevBoxCommit spec edits", func() {
			commit := newMinimalCommit("commit-immutable", namespace)
			Expect(k8sClient.Create(ctx, commit)).To(Succeed())

			got := &devpilotv1alpha1.DevBoxCommit{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(commit), got)).To(Succeed())
			Expect(got.Spec.Consistency).To(Equal(devpilotv1alpha1.ConsistencySync))
			Expect(got.Spec.Compression).To(Equal(devpilotv1alpha1.CompressionAuto))
			Expect(got.Spec.CleanPackageCache).NotTo(BeNil())
			Expect(*got.Spec.CleanPackageCache).To(BeTrue())

			got.Spec.Destination.Tags = []string{"v2"}
			err := k8sClient.Update(ctx, got)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("DevBoxCommit spec is immutable"))
		})

		It("validates DevBoxCommit required fields, destination format, cross-field rules, and enums", func() {
			badCommit := newMinimalCommit("commit-bad-enum", namespace)
			badCommit.Spec.Compression = "lz4"
			Expect(k8sClient.Create(ctx, badCommit)).NotTo(Succeed())

			emptyRepo := newMinimalCommit("commit-no-repo", namespace)
			emptyRepo.Spec.Destination.Repository = ""
			Expect(k8sClient.Create(ctx, emptyRepo)).NotTo(Succeed())

			repoWithTag := newMinimalCommit("commit-repo-tag", namespace)
			repoWithTag.Spec.Destination.Repository = crdTestRepo + ":v1"
			Expect(k8sClient.Create(ctx, repoWithTag)).NotTo(Succeed())

			repoWithPort := newMinimalCommit("commit-repo-port", namespace)
			repoWithPort.Spec.Destination.Repository = "registry.local:5000/team/devbox"
			Expect(k8sClient.Create(ctx, repoWithPort)).To(Succeed())

			badTag := newMinimalCommit("commit-bad-tag", namespace)
			badTag.Spec.Destination.Tags = []string{"-invalid"}
			Expect(k8sClient.Create(ctx, badTag)).NotTo(Succeed())

			badRebaseFreeze := newMinimalCommit("commit-rebase-freeze", namespace)
			badRebaseFreeze.Spec.RebaseDevBox = true
			badRebaseFreeze.Spec.Consistency = devpilotv1alpha1.ConsistencyFreeze
			Expect(k8sClient.Create(ctx, badRebaseFreeze)).NotTo(Succeed())

			badChangeEnv := newMinimalCommit("commit-bad-env", namespace)
			badChangeEnv.Spec.Changes = &devpilotv1alpha1.CommitChanges{
				Env: []devpilotv1alpha1.NameValue{{Name: "DEVBOX_BASE_IMAGE", Value: "bad"}},
			}
			Expect(k8sClient.Create(ctx, badChangeEnv)).NotTo(Succeed())
		})

		It("defaults ImagePrewarm maxConcurrency, supports namespaced pullSecrets, and rejects invalid values", func() {
			name := fmt.Sprintf("ipw-valid-%d", crdTestCounter)
			ipw := &devpilotv1alpha1.ImagePrewarm{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec: devpilotv1alpha1.ImagePrewarmSpec{
					Image:    crdTestImage,
					PinImage: true,
					ImagePullSecrets: []devpilotv1alpha1.PrewarmSecretReference{
						{Name: "local-regcred"},
						{Name: crdTestPullSecret, Namespace: namespace},
					},
				},
			}
			Expect(k8sClient.Create(ctx, ipw)).To(Succeed())
			DeferCleanup(func() {
				_ = client.IgnoreNotFound(k8sClient.Delete(ctx, ipw))
			})

			got := &devpilotv1alpha1.ImagePrewarm{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ipw), got)).To(Succeed())
			Expect(got.Spec.MaxConcurrency).To(Equal(int32(5)))
			Expect(got.Spec.ImagePullSecrets).To(HaveLen(2))
			Expect(got.Spec.ImagePullSecrets[1].Namespace).To(Equal(namespace))

			badIPW := &devpilotv1alpha1.ImagePrewarm{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("ipw-bad-%d", crdTestCounter)},
				Spec: devpilotv1alpha1.ImagePrewarmSpec{
					Image: "",
				},
			}
			Expect(k8sClient.Create(ctx, badIPW)).NotTo(Succeed())
		})
	})
})
