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
	"fmt"
	"math"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

func newDevBoxTemplate() *devpilotv1alpha1.DevBoxTemplate {
	return &devpilotv1alpha1.DevBoxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "pytorch-standard"},
		Spec: devpilotv1alpha1.DevBoxTemplateSpec{
			DisplayName: "PyTorch Standard",
			Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
				Image:      crdTestImage,
				WorkingDir: crdTestWorkspaceDir,
				RootDisk: &devpilotv1alpha1.RootDiskSpec{
					Size:             apiresource.MustParse("100Gi"),
					StorageClassName: crdTestStorageNVMe,
				},
			},
		},
	}
}

var _ = Describe("DevBoxTemplate Webhook", func() {
	var (
		ctx       context.Context
		tpl       *devpilotv1alpha1.DevBoxTemplate
		validator DevBoxTemplateCustomValidator
	)

	BeforeEach(func() {
		ctx = context.Background()
		tpl = newDevBoxTemplate()
		validator = DevBoxTemplateCustomValidator{}
	})

	Context("When validating creation and updates", func() {
		It("admits an empty template and a full valid template", func() {
			empty := &devpilotv1alpha1.DevBoxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "empty-tpl"},
			}
			warnings, err := validator.ValidateCreate(ctx, empty)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())

			tpl.Spec.Defaults.ShmSizePercent = new(int32(50))
			tpl.Spec.Defaults.Env = []corev1.EnvVar{{Name: "HF_HOME", Value: "/workspace/cache"}}
			tpl.Spec.Defaults.EnvFrom = []corev1.EnvFromSource{{
				Prefix:       crdTestEnvFromPrefix,
				ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "app-cfg"}},
			}}
			tpl.Spec.Defaults.Tolerations = []corev1.Toleration{{
				Key:      crdTestGPUTaintKey,
				Operator: corev1.TolerationOpExists,
				Effect:   corev1.TaintEffectNoSchedule,
			}}
			tpl.Spec.Defaults.Volumes = []devpilotv1alpha1.DevBoxVolume{{
				Name:      crdTestCfgVolName,
				ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: crdTestCfgMapName}},
				MountPath: crdTestCfgMountPath,
				SubPath:   "app/config.yaml",
			}}
			tpl.Spec.Defaults.Docker = &devpilotv1alpha1.DockerSpec{
				Enabled: true,
				DataDisk: &devpilotv1alpha1.DockerDiskSpec{
					Size:             apiresource.MustParse("80Gi"),
					StorageClassName: crdTestStorageNVMe,
				},
			}
			tpl.Spec.Defaults.Access = &devpilotv1alpha1.DevBoxAccess{
				AutoWake: true,
				SSH: &devpilotv1alpha1.SSHAccess{
					AuthorizedKeys: []string{crdTestSSHPubKey},
					Shell:          crdTestZshPath,
				},
				Ports: []devpilotv1alpha1.DevBoxPort{
					{Name: crdTestPortWeb, Port: 8888, Protocol: devpilotv1alpha1.PortProtocolHTTP, Visibility: devpilotv1alpha1.PortVisibilityPrivate},
				},
			}
			tpl.Spec.Defaults.Lifecycle = &devpilotv1alpha1.DevBoxLifecycle{
				IdleShutdownMinutes:   120,
				MaxRunDurationMinutes: 480,
				DeletionProtection:    new(true),
				Schedule: &devpilotv1alpha1.DevBoxSchedule{
					StartCron: crdTestWeekdayStartCron,
					StopCron:  "0 22 * * 1-5",
					TimeZone:  "Asia/Shanghai",
				},
			}
			tpl.Spec.Defaults.Security = &devpilotv1alpha1.DevBoxSecurity{
				RunAsUser:          new(int64(1000)),
				RunAsGroup:         new(int64(1000)),
				FSGroup:            new(int64(1000)),
				SupplementalGroups: []int64{44},
			}
			tpl.Spec.Defaults.ReadinessProbe = &devpilotv1alpha1.DevBoxProbe{
				HTTPGet: &corev1.HTTPGetAction{Path: crdTestHealthzPath, Port: intstr.FromInt32(8888)},
			}
			tpl.Spec.Defaults.StartupProbe = &devpilotv1alpha1.DevBoxProbe{
				TCPSocket:        &corev1.TCPSocketAction{Port: intstr.FromInt32(8888)},
				SuccessThreshold: 1,
			}

			warnings, err = validator.ValidateCreate(ctx, tpl)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())

			By("allowing admins to lower defaults.rootDisk.size on update")
			updated := tpl.DeepCopy()
			updated.Spec.Defaults.RootDisk.Size = apiresource.MustParse("50Gi")
			warnings, err = validator.ValidateUpdate(ctx, tpl, updated)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("enforces AllowedImageRegistries when defaults.image is set and allows empty defaults.image", func() {
			restricted := DevBoxTemplateCustomValidator{
				AllowedImageRegistries: []string{"nvcr.io", "ghcr.io/scclabs/"},
			}

			By("allowing empty defaults.image even when AllowedImageRegistries is configured")
			noImg := newDevBoxTemplate()
			noImg.Spec.Defaults.Image = ""
			_, err := restricted.ValidateCreate(ctx, noImg)
			Expect(err).NotTo(HaveOccurred())

			By("rejecting whitespace-only and syntactically invalid defaults.image even without AllowedImageRegistries")
			for _, badImg := range []string{crdTestBlankSpaces, ":::invalid-ref", "nvcr.io/nvidia/pytorch:25.08\n"} {
				badImgTpl := newDevBoxTemplate()
				badImgTpl.Spec.Defaults.Image = badImg
				_, err = validator.ValidateCreate(ctx, badImgTpl)
				Expect(err).To(HaveOccurred(), "expected defaults.image %q to be rejected", badImg)
				Expect(err.Error()).To(ContainSubstring("spec.defaults.image"))
			}

			By("validating defaults.imagePullSecrets")
			for _, badSecrets := range [][]corev1.LocalObjectReference{
				{{Name: ""}},
				{{Name: crdTestHostKeySecret}},
				{{Name: crdTestRegistrySecret}},
			} {
				badPull := newDevBoxTemplate()
				badPull.Spec.Defaults.ImagePullSecrets = badSecrets
				_, err = validator.ValidateCreate(ctx, badPull)
				Expect(err).To(HaveOccurred(), "expected defaults.imagePullSecrets %+v to be rejected", badSecrets)
				Expect(err.Error()).To(ContainSubstring("spec.defaults.imagePullSecrets"))
			}
			tooManySecrets := make([]corev1.LocalObjectReference, maxImagePullSecrets+1)
			for i := range tooManySecrets {
				tooManySecrets[i] = corev1.LocalObjectReference{Name: fmt.Sprintf("regcred-%d", i)}
			}
			badPullCount := newDevBoxTemplate()
			badPullCount.Spec.Defaults.ImagePullSecrets = tooManySecrets
			_, err = validator.ValidateCreate(ctx, badPullCount)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.defaults.imagePullSecrets"))

			okPull := newDevBoxTemplate()
			okPull.Spec.Defaults.ImagePullSecrets = []corev1.LocalObjectReference{{Name: crdTestPullSecret}}
			_, err = validator.ValidateCreate(ctx, okPull)
			Expect(err).NotTo(HaveOccurred())

			By("allowing matching images and rejecting disallowed registries on create and update")
			_, err = restricted.ValidateCreate(ctx, tpl)
			Expect(err).NotTo(HaveOccurred())

			bad := tpl.DeepCopy()
			bad.Spec.Defaults.Image = "quay.io/untrusted/img:v1"
			_, err = restricted.ValidateCreate(ctx, bad)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.defaults.image"))

			_, err = restricted.ValidateUpdate(ctx, tpl, bad)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.defaults.image"))
		})

		It("enforces MaxIdleShutdownMinutes, cron expressions, and IANA timeZone", func() {
			capped := DevBoxTemplateCustomValidator{MaxIdleShutdownMinutes: 120}
			tpl.Spec.Defaults.Lifecycle = &devpilotv1alpha1.DevBoxLifecycle{IdleShutdownMinutes: 180}
			_, err := capped.ValidateCreate(ctx, tpl)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.defaults.lifecycle.idleShutdownMinutes"))

			for _, badSched := range []*devpilotv1alpha1.DevBoxSchedule{
				{},
				{StartCron: "invalid cron"},
				{StopCron: "99 0 * * *"},
				{StartCron: crdTestWeekdayStartCron, TimeZone: crdTestLocalTZ},
				{StartCron: crdTestWeekdayStartCron, TimeZone: "Mars/Olympus"},
			} {
				bad := newDevBoxTemplate()
				bad.Spec.Defaults.Lifecycle = &devpilotv1alpha1.DevBoxLifecycle{Schedule: badSched}
				_, err = validator.ValidateCreate(ctx, bad)
				Expect(err).To(HaveOccurred(), "expected schedule %+v to be rejected", badSched)
			}
		})

		It("validates volumes, L2 operator-owned mount paths, probes (H2), env/envFrom, tolerations, and SSH keys (H7)", func() {
			By("rejecting operator-owned mount paths including /var/lib/devbox, /etc/profile.d, and /run/devbox-state")
			for _, badPath := range []string{crdTestVarLibDevBoxPath, "/var/lib/devbox/state", crdTestProfileDPath, "/etc", crdTestSSHMountPath, crdTestStateMountPath, crdTestProcMountPath} {
				bad := newDevBoxTemplate()
				bad.Spec.Defaults.Volumes = []devpilotv1alpha1.DevBoxVolume{{
					Name:      "bad-vol",
					EmptyDir:  &corev1.EmptyDirVolumeSource{},
					MountPath: badPath,
				}}
				_, err := validator.ValidateCreate(ctx, bad)
				Expect(err).To(HaveOccurred(), "expected mountPath %q to be rejected", badPath)
				Expect(err.Error()).To(ContainSubstring("spec.defaults.volumes"))
			}

			By("rejecting non-empty probe host (H2) including loopback")
			for _, host := range []string{crdTestLoopbackIPv4, crdTestLocalhost, "169.254.169.254"} {
				badHTTP := newDevBoxTemplate()
				badHTTP.Spec.Defaults.ReadinessProbe = &devpilotv1alpha1.DevBoxProbe{
					HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromInt32(8080), Host: host},
				}
				_, err := validator.ValidateCreate(ctx, badHTTP)
				Expect(err).To(HaveOccurred(), "expected httpGet.host %q to be rejected", host)
				Expect(err.Error()).To(ContainSubstring("spec.defaults.readinessProbe.httpGet.host"))

				badTCP := newDevBoxTemplate()
				badTCP.Spec.Defaults.StartupProbe = &devpilotv1alpha1.DevBoxProbe{
					TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8080), Host: host},
				}
				_, err = validator.ValidateCreate(ctx, badTCP)
				Expect(err).To(HaveOccurred(), "expected tcpSocket.host %q to be rejected", host)
				Expect(err.Error()).To(ContainSubstring("spec.defaults.startupProbe.tcpSocket.host"))
			}

			By("rejecting forbidden env, envFrom, and tolerations")
			badEnv := newDevBoxTemplate()
			badEnv.Spec.Defaults.Env = []corev1.EnvVar{{Name: crdTestLDPreload, Value: "/evil.so"}}
			_, err := validator.ValidateCreate(ctx, badEnv)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.defaults.env"))

			badEnvFrom := newDevBoxTemplate()
			badEnvFrom.Spec.Defaults.EnvFrom = []corev1.EnvFromSource{{
				Prefix:       "LD_",
				ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cm"}},
			}}
			_, err = validator.ValidateCreate(ctx, badEnvFrom)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.defaults.envFrom"))

			badTol := newDevBoxTemplate()
			badTol.Spec.Defaults.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
			_, err = validator.ValidateCreate(ctx, badTol)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.defaults.tolerations"))

			By("rejecting invalid SSH authorizedKeys and OpenSSH options (H7)")
			for _, badKey := range []string{
				"not-a-valid-key",
				crdTestSSHPubKey + "\nsecond-line",
				`command="/bin/false" ` + crdTestSSHPubKey,
				`restrict ` + crdTestSSHPubKey,
			} {
				badSSH := newDevBoxTemplate()
				badSSH.Spec.Defaults.Access = &devpilotv1alpha1.DevBoxAccess{
					SSH: &devpilotv1alpha1.SSHAccess{AuthorizedKeys: []string{badKey}},
				}
				_, err = validator.ValidateCreate(ctx, badSSH)
				Expect(err).To(HaveOccurred(), "expected SSH key %q to be rejected", badKey)
				Expect(err.Error()).To(ContainSubstring("spec.defaults.access.ssh.authorizedKeys"))
			}
		})

		It("validates rootDisk and docker.dataDisk sizes, workingDir, shmSizePercent, and security", func() {
			By("allowing omitted size on rootDisk and docker.dataDisk")
			omittedSize := newDevBoxTemplate()
			omittedSize.Spec.Defaults.RootDisk = &devpilotv1alpha1.RootDiskSpec{StorageClassName: crdTestStorageNVMe}
			omittedSize.Spec.Defaults.Docker = &devpilotv1alpha1.DockerSpec{
				Enabled:  true,
				DataDisk: &devpilotv1alpha1.DockerDiskSpec{},
			}
			_, err := validator.ValidateCreate(ctx, omittedSize)
			Expect(err).NotTo(HaveOccurred())

			By("rejecting negative rootDisk.size and docker.dataDisk.size")
			badRoot := newDevBoxTemplate()
			badRoot.Spec.Defaults.RootDisk = &devpilotv1alpha1.RootDiskSpec{Size: apiresource.MustParse("-10Gi")}
			_, err = validator.ValidateCreate(ctx, badRoot)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.defaults.rootDisk.size"))

			badDocker := newDevBoxTemplate()
			badDocker.Spec.Defaults.Docker = &devpilotv1alpha1.DockerSpec{
				Enabled:  true,
				DataDisk: &devpilotv1alpha1.DockerDiskSpec{Size: apiresource.MustParse("-5Gi")},
			}
			_, err = validator.ValidateCreate(ctx, badDocker)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.defaults.docker.dataDisk.size"))

			By("rejecting invalid workingDir, shmSizePercent, and negative security IDs")
			badWD := newDevBoxTemplate()
			badWD.Spec.Defaults.WorkingDir = "relative/path"
			_, err = validator.ValidateCreate(ctx, badWD)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.defaults.workingDir"))

			badShm := newDevBoxTemplate()
			badShm.Spec.Defaults.ShmSizePercent = new(int32(0))
			_, err = validator.ValidateCreate(ctx, badShm)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.defaults.shmSizePercent"))

			badSec := newDevBoxTemplate()
			badSec.Spec.Defaults.Security = &devpilotv1alpha1.DevBoxSecurity{RunAsUser: new(int64(-1))}
			_, err = validator.ValidateCreate(ctx, badSec)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.defaults.security"))

			overSec := newDevBoxTemplate()
			overSec.Spec.Defaults.Security = &devpilotv1alpha1.DevBoxSecurity{FSGroup: new(int64(math.MaxInt32) + 1)}
			_, err = validator.ValidateCreate(ctx, overSec)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.defaults.security"))
		})

		It("always allows deletion", func() {
			warnings, err := validator.ValidateDelete(ctx, tpl)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("rejects CommitPullSecret references in template defaults", func() {
			v := DevBoxTemplateCustomValidator{CommitPullSecret: testCommitPullSecret}
			badTpl := newDevBoxTemplate()
			badTpl.Spec.Defaults.ImagePullSecrets = []corev1.LocalObjectReference{{Name: testCommitPullSecret}}
			_, err := v.ValidateCreate(ctx, badTpl)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(testCommitPullSecret))
		})
	})
})
