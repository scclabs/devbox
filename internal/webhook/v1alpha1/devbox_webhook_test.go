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
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	// testPinnedDigest is what status.activeImageDigest holds once the root
	// disk exists.
	testPinnedDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	// testOtherImage is a base image that differs from the pinned one.
	testOtherImage = "nvidia/cuda:12.4.1-devel-ubuntu22.04"
	// testPortName is the name the access-port specs publish.
	testPortName = "api"
)

// newDevBox returns a minimal valid DevBox for the validator tests.
func newDevBox() *devpilotv1alpha1.DevBox {
	return &devpilotv1alpha1.DevBox{
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: "pytorch/pytorch:2.4.0-cuda12.1-cudnn9-runtime",
			RootDisk: devpilotv1alpha1.RootDiskSpec{
				Size:             apiresource.MustParse("100Gi"),
				StorageClassName: crdTestStorageNVMe,
			},
		},
	}
}

var _ = Describe("DevBox Webhook", func() {
	var (
		ctx       context.Context
		obj       *devpilotv1alpha1.DevBox
		validator DevBoxValidator
		defaulter DevBoxDefaulter
	)

	BeforeEach(func() {
		ctx = context.Background()
		obj = newDevBox()
		validator = DevBoxValidator{}
		defaulter = DevBoxDefaulter{}
	})

	Context("When defaulting", func() {
		It("fills the power state, prepull policy, and default rootDisk size", func() {
			obj.Spec.DesiredState = ""
			obj.Spec.Scheduling.Prepull = ""
			obj.Spec.RootDisk.Size = apiresource.Quantity{}
			Expect(defaulter.Default(ctx, obj)).To(Succeed())
			Expect(obj.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateRunning))
			Expect(obj.Spec.Scheduling.Prepull).To(Equal(devpilotv1alpha1.PrepullPolicyAuto))
			Expect(obj.Spec.RootDisk.Size).To(Equal(apiresource.MustParse(devpilotv1alpha1.DefaultRootDiskSize)))
		})

		It("never overrides an explicit stopped state, prepull policy, or rootDisk size", func() {
			obj.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
			obj.Spec.Scheduling.Prepull = devpilotv1alpha1.PrepullPolicyNever
			obj.Spec.RootDisk.Size = apiresource.MustParse("50Gi")
			Expect(defaulter.Default(ctx, obj)).To(Succeed())
			Expect(obj.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped))
			Expect(obj.Spec.Scheduling.Prepull).To(Equal(devpilotv1alpha1.PrepullPolicyNever))
			Expect(obj.Spec.RootDisk.Size).To(Equal(apiresource.MustParse("50Gi")))
		})

		It("defaults port protocol/visibility and cluster idle shutdown without overriding explicit or template-backed values", func() {
			defaulter.DefaultIdleShutdownMinutes = 120
			obj.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{
				{Name: crdTestPortWeb, Port: 8080},
				{Name: "db", Port: 5432, Protocol: devpilotv1alpha1.PortProtocolTCP, Visibility: devpilotv1alpha1.PortVisibilityPublic},
			}
			Expect(defaulter.Default(ctx, obj)).To(Succeed())
			Expect(obj.Spec.Access.Ports[0].Protocol).To(Equal(devpilotv1alpha1.PortProtocolHTTP))
			Expect(obj.Spec.Access.Ports[0].Visibility).To(Equal(devpilotv1alpha1.PortVisibilityPrivate))
			Expect(obj.Spec.Access.Ports[1].Protocol).To(Equal(devpilotv1alpha1.PortProtocolTCP))
			Expect(obj.Spec.Access.Ports[1].Visibility).To(Equal(devpilotv1alpha1.PortVisibilityPublic))
			Expect(obj.Spec.Lifecycle.IdleShutdownMinutes).To(Equal(int32(120)))

			tplBox := newDevBox()
			tplBox.Spec.RootDisk.Size = apiresource.Quantity{}
			tplBox.Spec.Scheduling.Prepull = ""
			tplBox.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: "gpu-pytorch"}
			Expect(defaulter.Default(ctx, tplBox)).To(Succeed())
			Expect(tplBox.Spec.Lifecycle.IdleShutdownMinutes).To(BeZero())
			Expect(tplBox.Spec.RootDisk.Size.IsZero()).To(BeTrue(), "template-backed DevBox must inherit template rootDisk.size")
			Expect(tplBox.Spec.Scheduling.Prepull).To(BeEmpty(), "template-backed DevBox must inherit template scheduling.prepull")
		})
	})

	Context("When creating", func() {
		It("admits a valid DevBox", func() {
			warnings, err := validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("rejects a missing base image", func() {
			obj.Spec.Image = " "
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(`spec.image: Required value`))
		})

		It("admits an omitted storage class so the operator default applies", func() {
			obj.Spec.RootDisk.StorageClassName = ""
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("rejects a zero root disk size", func() {
			obj.Spec.RootDisk.Size = apiresource.Quantity{}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("rootDisk.size"))
		})

		It("rejects a negative root disk size", func() {
			obj.Spec.RootDisk.Size = apiresource.MustParse("-10Gi")
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("rootDisk.size"))
		})

		It("rejects reserved and unsafe environment variables and managed secretKeyRef references", func() {
			for _, name := range []string{
				"DEVBOX_BASE_IMAGE_DIGEST",
				"NVIDIA_VISIBLE_DEVICES",
				"NVIDIA_DRIVER_CAPABILITIES",
				crdTestLDPreload,
				"LD_AUDIT",
				crdTestLDLibraryPath,
			} {
				obj.Spec.Env = []corev1.EnvVar{{Name: name, Value: "evil"}}
				_, err := validator.ValidateCreate(ctx, obj)
				Expect(err).To(HaveOccurred(), "expected %s to be rejected", name)
			}
			for _, secName := range []string{"other-hostkey", "devbox-registry"} {
				obj.Spec.Env = []corev1.EnvVar{{
					Name: "STOLEN",
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: secName},
							Key:                  crdTestHostKeyDataKey,
						},
					},
				}}
				_, err := validator.ValidateCreate(ctx, obj)
				Expect(err).To(HaveOccurred(), "expected secretKeyRef %q to be rejected", secName)
			}
		})

		It("rejects wildcard Exists and control-plane tolerations while allowing GPU tolerations", func() {
			for _, tol := range []corev1.Toleration{
				{Operator: corev1.TolerationOpExists},
				{Key: "", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
				{Key: "node-role.kubernetes.io/control-plane", Operator: corev1.TolerationOpExists},
				{Key: "node-role.kubernetes.io/master", Effect: corev1.TaintEffectNoSchedule},
			} {
				obj.Spec.Tolerations = []corev1.Toleration{tol}
				_, err := validator.ValidateCreate(ctx, obj)
				Expect(err).To(HaveOccurred(), "expected toleration %+v to be rejected", tol)
			}

			obj.Spec.Tolerations = []corev1.Toleration{
				{Key: crdTestGPUTaintKey, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
			}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("accepts a user variable that merely mentions the prefix", func() {
			obj.Spec.Env = []corev1.EnvVar{{Name: "MY_DEVBOX_FLAG", Value: "1"}}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("rejects a volume without a claim", func() {
			obj.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{Name: "data", MountPath: crdTestDataMount}}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("persistentVolumeClaim"))
		})

		It("rejects reserved volume names, duplicate mountPaths, and invalid shmSize", func() {
			obj.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
				Name:                  "rootdisk",
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: crdTestPVC},
				MountPath:             crdTestDataMount,
			}}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("reserved"))

			obj.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{
				{Name: "a", PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: crdTestPVC}, MountPath: crdTestDataMount},
				{Name: "b", PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "pvc-b"}, MountPath: crdTestDataMount},
			}
			_, err = validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("already used"))

			obj.Spec.Volumes = nil
			obj.Spec.ShmSizePercent = new(int32(101))
			_, err = validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("shmSizePercent"))

			obj.Spec.ShmSizePercent = nil
			for _, badPath := range []string{
				"/data/",
				"/run/./devbox",
				"/run",
				"/mnt",
				"/dev",
				"/proc",
				"/sys",
				crdTestSSHMountPath,
				"/run/devbox-docker",
				"/run/devbox-docker/bin",
			} {
				obj.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
					Name:                  "vol",
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: crdTestPVC},
					MountPath:             badPath,
				}}
				_, err = validator.ValidateCreate(ctx, obj)
				Expect(err).To(HaveOccurred(), "expected mountPath %q to be rejected", badPath)
			}
			for _, okPath := range []string{"/run2", "/dev2", "/mnt/dataset"} {
				obj.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
					Name:                  "vol",
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: crdTestPVC},
					MountPath:             okPath,
				}}
				_, err = validator.ValidateCreate(ctx, obj)
				Expect(err).NotTo(HaveOccurred(), "expected mountPath %q to be accepted", okPath)
			}
		})

		// The shared access Service carries this name, so a spec port that
		// reuses it would collide with SSH.
		It("rejects a port named after an operator port", func() {
			obj.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{{Name: "ssh", Port: 3000}}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(`"ssh" is reserved`))
		})

		It("rejects two ports on one number", func() {
			obj.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{
				{Name: testPortName, Port: 3000},
				{Name: crdTestPortWeb, Port: 3000},
			}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("port 3000 is already used by \"api\""))
		})

		It("rejects port 22 while the built-in SSH server runs", func() {
			obj.Spec.Access.SSH = &devpilotv1alpha1.SSHAccess{
				AuthorizedKeys: []string{crdTestSSHPubKey},
			}
			obj.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{{Name: testPortName, Port: 22}}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("port 22 is reserved"))
		})

		It("rejects a volume that shadows an operator path", func() {
			obj.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
				Name:                  "data",
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: crdTestPVC},
				MountPath:             crdTestSSHMountPath,
			}}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("a path the operator owns"))
		})

		It("admits a distinct set of access ports", func() {
			obj.Spec.Access.SSH = &devpilotv1alpha1.SSHAccess{
				AuthorizedKeys:             []string{crdTestSSHPubKey},
				Shell:                      "/bin/zsh",
				AllowAgentForwarding:       true,
				AllowReversePortForwarding: true,
			}
			obj.Spec.Access.AutoWake = true
			obj.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{
				{Name: testPortName, Port: 3000, Protocol: devpilotv1alpha1.PortProtocolHTTP, Visibility: devpilotv1alpha1.PortVisibilityPrivate},
				{Name: "inference", Port: 50051, Protocol: devpilotv1alpha1.PortProtocolGRPC, Visibility: devpilotv1alpha1.PortVisibilityPublic},
				{Name: "postgres", Port: 5432, Protocol: devpilotv1alpha1.PortProtocolTCP},
			}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("admits templateRef without image or rootDisk.size and enforces allowedImageRegistries", func() {
			obj.Spec.Image = ""
			obj.Spec.RootDisk.Size = apiresource.Quantity{}
			obj.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: "pytorch-h100"}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: " "}
			_, err = validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("templateRef.name"))

			restricted := DevBoxValidator{
				AllowedImageRegistries: []string{"nvcr.io", "ghcr.io/scclabs/", "docker.io/library"},
			}
			for _, allowedImg := range []string{
				"nvcr.io/nvidia/pytorch:25.08-py3",
				"ghcr.io/scclabs/devbox:v0.9.0",
				"ubuntu:24.04",
				"docker.io/library/alpine:3.20",
			} {
				box := newDevBox()
				box.Spec.Image = allowedImg
				_, err = restricted.ValidateCreate(ctx, box)
				Expect(err).NotTo(HaveOccurred(), "expected %q to be allowed", allowedImg)
			}
			for _, blockedImg := range []string{
				"nvcr.io.evil.com/nvidia/pytorch:25.08",
				"ghcr.io/scclabs-evil/devbox:v0.9.0",
				"quay.io/org/image:v1",
				"pytorch/pytorch:2.4.0",
			} {
				box := newDevBox()
				box.Spec.Image = blockedImg
				_, err = restricted.ValidateCreate(ctx, box)
				Expect(err).To(HaveOccurred(), "expected %q to be rejected", blockedImg)
				Expect(err.Error()).To(ContainSubstring("not from an allowed registry"))
			}
		})

		It("validates volumes with configMap, emptyDir, subPath, and spec.envFrom", func() {
			obj.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{
				{
					Name:      "cfg",
					ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "my-cfg"}},
					MountPath: "/etc/my-cfg",
					SubPath:   "app/config.yaml",
				},
				{
					Name:      "scratch",
					EmptyDir:  &corev1.EmptyDirVolumeSource{SizeLimit: new(apiresource.MustParse("2Gi"))},
					MountPath: "/tmp/scratch",
				},
			}
			obj.Spec.EnvFrom = []corev1.EnvFromSource{
				{Prefix: "APP_", ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "app-env"}}},
				{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "user-api-keys"}}},
			}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			By("rejecting multiple volume sources, empty configMap name, and bad subPaths")
			badMulti := newDevBox()
			badMulti.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
				Name:      "dual",
				ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cm"}},
				EmptyDir:  &corev1.EmptyDirVolumeSource{},
				MountPath: crdTestDataMount,
			}}
			_, err = validator.ValidateCreate(ctx, badMulti)
			Expect(err).To(HaveOccurred())

			badCM := newDevBox()
			badCM.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
				Name:      "empty-cm",
				ConfigMap: &corev1.ConfigMapVolumeSource{},
				MountPath: crdTestDataMount,
			}}
			_, err = validator.ValidateCreate(ctx, badCM)
			Expect(err).To(HaveOccurred())

			for _, badSub := range []string{"/abs", "../escape", "a/../b", "a//b", "a/./b", "dir/"} {
				box := newDevBox()
				box.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
					Name:      "sub",
					EmptyDir:  &corev1.EmptyDirVolumeSource{},
					MountPath: crdTestDataMount,
					SubPath:   badSub,
				}}
				_, err = validator.ValidateCreate(ctx, box)
				Expect(err).To(HaveOccurred(), "expected subPath %q to be rejected", badSub)
			}

			By("rejecting managed Secrets and reserved prefixes in spec.envFrom")
			for _, badSrc := range []corev1.EnvFromSource{
				{},
				{
					ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "a"}},
					SecretRef:    &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "b"}},
				},
				{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: crdTestHostKeySecret}}},
				{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "box-registry"}}},
				{Prefix: "DEVBOX_", ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cm"}}},
				{Prefix: "NVIDIA_", ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cm"}}},
				{Prefix: "LD_", ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cm"}}},
			} {
				box := newDevBox()
				box.Spec.EnvFrom = []corev1.EnvFromSource{badSrc}
				_, err = validator.ValidateCreate(ctx, box)
				Expect(err).To(HaveOccurred(), "expected envFrom %+v to be rejected", badSrc)
			}
		})

		It("validates workingDir, probes, security, ssh.shell, port protocol/visibility, and lifecycle schedule", func() {
			obj.Spec.WorkingDir = "/workspace/project"
			obj.Spec.ReadinessProbe = &devpilotv1alpha1.DevBoxProbe{
				HTTPGet:             &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(8080)},
				InitialDelaySeconds: 5,
				PeriodSeconds:       10,
				TimeoutSeconds:      2,
				SuccessThreshold:    2,
				FailureThreshold:    3,
			}
			obj.Spec.StartupProbe = &devpilotv1alpha1.DevBoxProbe{
				TCPSocket:        &corev1.TCPSocketAction{Port: intstr.FromInt32(8080), Host: "127.0.0.1"},
				SuccessThreshold: 1,
				FailureThreshold: 30,
			}
			obj.Spec.Security = &devpilotv1alpha1.DevBoxSecurity{
				RunAsUser:          new(int64(1000)),
				RunAsGroup:         new(int64(1000)),
				FSGroup:            new(int64(1000)),
				SupplementalGroups: []int64{44, 100},
			}
			obj.Spec.Lifecycle = devpilotv1alpha1.DevBoxLifecycle{
				IdleShutdownMinutes:   60,
				MaxRunDurationMinutes: 480,
				RetentionExempt:       true,
				DeletionProtection:    true,
				PostCreateCommand:     []string{crdTestShPath, "-c", "pip install -r requirements.txt"},
				PostStartCommand:      []string{crdTestShPath, "-c", "echo ready"},
				Schedule: &devpilotv1alpha1.DevBoxSchedule{
					StartCron: "0 9 * * MON-FRI",
					StopCron:  "30 22 * * 1-5",
					TimeZone:  "Asia/Shanghai",
				},
			}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			By("rejecting invalid workingDir and ssh.shell")
			for _, badDir := range []string{"workspace", "/workspace/", "/a//b", "/a/../b"} {
				box := newDevBox()
				box.Spec.WorkingDir = badDir
				_, err = validator.ValidateCreate(ctx, box)
				Expect(err).To(HaveOccurred(), "expected workingDir %q to be rejected", badDir)
			}
			for _, badShell := range []string{"bash", "/", "/bin/bash/", "/bin/../sh", "/bin/bash -i"} {
				box := newDevBox()
				box.Spec.Access.SSH = &devpilotv1alpha1.SSHAccess{Shell: badShell}
				_, err = validator.ValidateCreate(ctx, box)
				Expect(err).To(HaveOccurred(), "expected ssh.shell %q to be rejected", badShell)
			}

			By("rejecting invalid probes, security IDs, port protocol/visibility, max idle, and schedule")
			badProbe := newDevBox()
			badProbe.Spec.ReadinessProbe = &devpilotv1alpha1.DevBoxProbe{
				HTTPGet:   &corev1.HTTPGetAction{Port: intstr.FromInt32(8080)},
				TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8080)},
			}
			_, err = validator.ValidateCreate(ctx, badProbe)
			Expect(err).To(HaveOccurred())

			badProbeHost := newDevBox()
			badProbeHost.Spec.ReadinessProbe = &devpilotv1alpha1.DevBoxProbe{
				HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromInt32(80), Host: "169.254.169.254"},
			}
			_, err = validator.ValidateCreate(ctx, badProbeHost)
			Expect(err).To(HaveOccurred())

			badStartup := newDevBox()
			badStartup.Spec.StartupProbe = &devpilotv1alpha1.DevBoxProbe{
				TCPSocket:        &corev1.TCPSocketAction{Port: intstr.FromInt32(8080)},
				SuccessThreshold: 2,
			}
			_, err = validator.ValidateCreate(ctx, badStartup)
			Expect(err).To(HaveOccurred())

			badSec := newDevBox()
			badSec.Spec.Security = &devpilotv1alpha1.DevBoxSecurity{
				RunAsUser:          new(int64(-1)),
				SupplementalGroups: []int64{-5},
			}
			_, err = validator.ValidateCreate(ctx, badSec)
			Expect(err).To(HaveOccurred())

			badPort := newDevBox()
			badPort.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{{Name: "p1", Port: 9000, Protocol: "UDP", Visibility: "Internal"}}
			_, err = validator.ValidateCreate(ctx, badPort)
			Expect(err).To(HaveOccurred())

			cappedValidator := DevBoxValidator{MaxIdleShutdownMinutes: 120}
			overIdle := newDevBox()
			overIdle.Spec.Lifecycle.IdleShutdownMinutes = 180
			_, err = cappedValidator.ValidateCreate(ctx, overIdle)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("exceeds cluster maximum"))

			for _, badSched := range []*devpilotv1alpha1.DevBoxSchedule{
				{},
				{StartCron: "0 9 * *"},
				{StartCron: "60 9 * * *"},
				{StartCron: "0 25 * * *"},
				{StopCron: "*/0 * * * *"},
				{StopCron: "0 9 * * 5-2"},
				{StartCron: crdTestWeekdayStartCron, TimeZone: "Mars/Olympus"},
				{StartCron: crdTestWeekdayStartCron, TimeZone: "Local"},
			} {
				box := newDevBox()
				box.Spec.Lifecycle.Schedule = badSched
				_, err = validator.ValidateCreate(ctx, box)
				Expect(err).To(HaveOccurred(), "expected schedule %+v to be rejected", badSched)
			}
		})
	})

	Context("When updating", func() {
		var oldObj *devpilotv1alpha1.DevBox

		BeforeEach(func() {
			oldObj = newDevBox()
		})

		It("allows changing the image before the root disk exists", func() {
			obj.Spec.Image = testOtherImage
			_, err := validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("protects the image once a digest is pinned", func() {
			oldObj.Status.ActiveImage = oldObj.Spec.Image
			oldObj.Status.ActiveImageDigest = testPinnedDigest
			obj.Spec.Image = testOtherImage

			_, err := validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("DevBoxOperation"))
		})

		It("admits the operator's rebase onto the pending image", func() {
			committed := "registry.example.com/team/my-devbox@sha256:2222222222222222222222222222222222222222222222222222222222222222"
			oldObj.Status.ActiveImage = oldObj.Spec.Image
			oldObj.Status.ActiveImageDigest = testPinnedDigest
			oldObj.Status.PendingRebaseImage = committed
			obj.Spec.Image = committed
			obj.Status = oldObj.Status

			_, err := validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("still protects the image during a pending rebase", func() {
			oldObj.Status.ActiveImageDigest = testPinnedDigest
			oldObj.Status.PendingRebaseImage = "registry.example.com/team/my-devbox@sha256:2222"
			obj.Spec.Image = testOtherImage
			obj.Status = oldObj.Status

			_, err := validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("DevBoxOperation"))
		})

		It("allows unrelated edits while the image stays put", func() {
			oldObj.Status.ActiveImageDigest = testPinnedDigest
			obj.Spec.Resources.Limits = corev1.ResourceList{
				"nvidia.com/gpu": apiresource.MustParse("1"),
			}
			_, err := validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("rejects storage class changes while a root disk exists", func() {
			oldObj.Status.RootDiskPVC = "box-rootdisk"
			oldObj.Status.RootDisk = &devpilotv1alpha1.RootDiskStatus{StorageClassName: crdTestStorageNVMe}
			obj.Spec.RootDisk.StorageClassName = crdTestStorageVast
			_, err := validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("storageClassName is immutable"))
		})

		It("allows storage class backfill when omitted at creation and matching bound storageClass", func() {
			oldObj.Spec.RootDisk.StorageClassName = ""
			oldObj.Status.RootDiskPVC = "box-rootdisk"
			oldObj.Status.RootDisk = &devpilotv1alpha1.RootDiskStatus{StorageClassName: crdTestStorageNVMe}
			obj.Spec.RootDisk.StorageClassName = crdTestStorageNVMe
			_, err := validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("allows storage class changes after ResetRootDisk clears status.rootDiskPVC", func() {
			oldObj.Status.RootDiskPVC = ""
			oldObj.Status.RootDisk = nil
			obj.Spec.RootDisk.StorageClassName = crdTestStorageVast
			_, err := validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("rejects shrinking the root disk", func() {
			obj.Spec.RootDisk.Size = apiresource.MustParse("50Gi")
			_, err := validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("may only grow"))
		})

		It("allows growing the root disk", func() {
			obj.Spec.RootDisk.Size = apiresource.MustParse("200Gi")
			_, err := validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("protects docker.dataDisk from removal, shrinking, or storageClass change while status.dockerDiskPVC exists", func() {
			oldObj.Spec.Docker = &devpilotv1alpha1.DockerSpec{
				Enabled: true,
				DataDisk: &devpilotv1alpha1.DockerDiskSpec{
					Size: apiresource.MustParse("50Gi"),
				},
			}
			oldObj.Status.DockerDiskPVC = "box-docker"
			oldObj.Status.DockerDisk = &devpilotv1alpha1.RootDiskStatus{StorageClassName: crdTestStorageNVMe}

			By("rejecting removal of dataDisk while DockerDiskPVC exists")
			obj.Spec.Docker = &devpilotv1alpha1.DockerSpec{Enabled: true}
			_, err := validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("ResetRootDisk"))

			By("rejecting storageClassName change while DockerDiskPVC exists")
			obj.Spec.Docker = &devpilotv1alpha1.DockerSpec{
				Enabled: true,
				DataDisk: &devpilotv1alpha1.DockerDiskSpec{
					Size:             apiresource.MustParse("50Gi"),
					StorageClassName: crdTestStorageVast,
				},
			}
			_, err = validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("storageClassName is immutable"))

			By("allowing growth and storageClass backfill")
			obj.Spec.Docker.DataDisk.StorageClassName = crdTestStorageNVMe
			obj.Spec.Docker.DataDisk.Size = apiresource.MustParse("100Gi")
			_, err = validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("rejects mounting managed -rootdisk or -docker PVCs in spec.volumes", func() {
			for _, claim := range []string{"other-box-rootdisk", "other-box-docker"} {
				box := obj.DeepCopy()
				box.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
					Name:      "stolen",
					MountPath: "/mnt/stolen",
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
						ClaimName: claim,
					},
				}}
				_, err := validator.ValidateCreate(ctx, box)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("must not reference a managed DevBox rootdisk or docker PVC"))
			}
		})

		It("protects templateRef mutation once activeImageDigest is pinned when spec.image is empty", func() {
			oldObj.Spec.Image = ""
			oldObj.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: "tpl-a"}
			oldObj.Status.ActiveImageDigest = testPinnedDigest
			obj.Spec.Image = ""
			obj.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: "tpl-b"}

			_, err := validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("templateRef"))
		})
	})

	Context("When deleting", func() {
		It("allows deletion when deletionProtection is false", func() {
			obj.Spec.Lifecycle.DeletionProtection = false
			warnings, err := validator.ValidateDelete(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("rejects deletion with Forbidden when deletionProtection is true", func() {
			obj.Spec.Lifecycle.DeletionProtection = true
			_, err := validator.ValidateDelete(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsForbidden(err)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring("deletionProtection"))
		})
	})
})
