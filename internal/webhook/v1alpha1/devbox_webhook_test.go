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
	"errors"
	"fmt"
	"math"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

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
	// testCommitPullSecret is the operator-configured commit pull secret name.
	testCommitPullSecret = "imgbuild-registry-pull"
	testUnlabeledSA      = "unlabeled-sa"
	testTeamBNS          = "team-b"
)

type failingTemplateReader struct {
	err error
}

func (f failingTemplateReader) Get(_ context.Context, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return f.err
}

func (f failingTemplateReader) List(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	return f.err
}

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

func newFakeTemplateReader(objs ...client.Object) client.Reader {
	s := runtime.NewScheme()
	Expect(devpilotv1alpha1.AddToScheme(s)).To(Succeed())
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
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

		It("defaults docker.dataDisk.size only when docker is enabled and no templateRef is set", func() {
			obj.Spec.Docker = &devpilotv1alpha1.DockerSpec{
				Enabled:  true,
				DataDisk: &devpilotv1alpha1.DockerDiskSpec{},
			}
			Expect(defaulter.Default(ctx, obj)).To(Succeed())
			Expect(obj.Spec.Docker.DataDisk.Size).To(Equal(apiresource.MustParse(devpilotv1alpha1.DefaultDockerDiskSize)))

			By("not overriding an explicit docker.dataDisk.size")
			explicitBox := newDevBox()
			explicitBox.Spec.Docker = &devpilotv1alpha1.DockerSpec{
				Enabled:  true,
				DataDisk: &devpilotv1alpha1.DockerDiskSpec{Size: apiresource.MustParse("80Gi")},
			}
			Expect(defaulter.Default(ctx, explicitBox)).To(Succeed())
			Expect(explicitBox.Spec.Docker.DataDisk.Size).To(Equal(apiresource.MustParse("80Gi")))

			By("not defaulting docker.dataDisk.size when docker.enabled is false")
			disabledBox := newDevBox()
			disabledBox.Spec.Docker = &devpilotv1alpha1.DockerSpec{
				Enabled:  false,
				DataDisk: &devpilotv1alpha1.DockerDiskSpec{},
			}
			Expect(defaulter.Default(ctx, disabledBox)).To(Succeed())
			Expect(disabledBox.Spec.Docker.DataDisk.Size.IsZero()).To(BeTrue())

			By("not defaulting docker.dataDisk.size when templateRef is set so template defaults are inherited")
			tplDockerBox := newDevBox()
			tplDockerBox.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: crdTestGPUDockerTpl}
			tplDockerBox.Spec.Docker = &devpilotv1alpha1.DockerSpec{
				Enabled:  true,
				DataDisk: &devpilotv1alpha1.DockerDiskSpec{},
			}
			Expect(defaulter.Default(ctx, tplDockerBox)).To(Succeed())
			Expect(tplDockerBox.Spec.Docker.DataDisk.Size.IsZero()).To(BeTrue(),
				"template-backed DevBox must inherit template docker.dataDisk.size")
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

		It("validates docker.dataDisk.size with and without templateRef", func() {
			By("rejecting zero docker.dataDisk.size when templateRef is not set")
			obj.Spec.Docker = &devpilotv1alpha1.DockerSpec{
				Enabled:  true,
				DataDisk: &devpilotv1alpha1.DockerDiskSpec{},
			}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("docker.dataDisk.size"))

			By("admitting zero docker.dataDisk.size when templateRef is set")
			obj.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: crdTestGPUDockerTpl}
			_, err = validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			By("still rejecting negative docker.dataDisk.size even when templateRef is set")
			obj.Spec.Docker.DataDisk.Size = apiresource.MustParse("-5Gi")
			_, err = validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("docker.dataDisk.size"))

			By("admitting zero docker.dataDisk.size when docker.enabled is false so Default and ValidateCreate agree")
			disabledBox := newDevBox()
			disabledBox.Spec.Docker = &devpilotv1alpha1.DockerSpec{
				Enabled:  false,
				DataDisk: &devpilotv1alpha1.DockerDiskSpec{},
			}
			Expect(defaulter.Default(ctx, disabledBox)).To(Succeed())
			_, err = validator.ValidateCreate(ctx, disabledBox)
			Expect(err).NotTo(HaveOccurred())

			disabledBox.Spec.Docker.DataDisk.Size = apiresource.MustParse("-1Gi")
			_, err = validator.ValidateCreate(ctx, disabledBox)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("docker.dataDisk.size"))
		})

		It("validates image syntax and control chars even without AllowedImageRegistries, plus imagePullSecrets", func() {
			for _, badImg := range []string{
				":::invalid-ref",
				"nvcr.io/nvidia/pytorch:25.08\n",
				" nvcr.io/nvidia/pytorch:25.08 ",
				"nvcr.io/nvidia/pytorch@sha256:short",
			} {
				box := newDevBox()
				box.Spec.Image = badImg
				_, err := validator.ValidateCreate(ctx, box)
				Expect(err).To(HaveOccurred(), "expected invalid image %q to be rejected", badImg)
				Expect(err.Error()).To(ContainSubstring("spec.image"))
			}

			tplBlankImg := newDevBox()
			tplBlankImg.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: "tpl"}
			tplBlankImg.Spec.Image = crdTestBlankSpaces
			_, err := validator.ValidateCreate(ctx, tplBlankImg)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.image"))

			By("rejecting empty, oversized, and managed imagePullSecrets")
			for _, badSecrets := range [][]corev1.LocalObjectReference{
				{{Name: ""}},
				{{Name: crdTestBlankSpaces}},
				{{Name: crdTestHostKeySecret}},
				{{Name: crdTestRegistrySecret}},
			} {
				box := newDevBox()
				box.Spec.ImagePullSecrets = badSecrets
				_, err = validator.ValidateCreate(ctx, box)
				Expect(err).To(HaveOccurred(), "expected imagePullSecrets %+v to be rejected", badSecrets)
				Expect(err.Error()).To(ContainSubstring("imagePullSecrets"))
			}

			tooManySecrets := make([]corev1.LocalObjectReference, maxImagePullSecrets+1)
			for i := range tooManySecrets {
				tooManySecrets[i] = corev1.LocalObjectReference{Name: fmt.Sprintf("regcred-%d", i)}
			}
			boxTooMany := newDevBox()
			boxTooMany.Spec.ImagePullSecrets = tooManySecrets
			_, err = validator.ValidateCreate(ctx, boxTooMany)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("imagePullSecrets"))

			okSecrets := newDevBox()
			okSecrets.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: crdTestPullSecret}}
			_, err = validator.ValidateCreate(ctx, okSecrets)
			Expect(err).NotTo(HaveOccurred())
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

		It("rejects empty-key and control-plane tolerations while allowing GPU tolerations", func() {
			for _, tol := range []corev1.Toleration{
				{Operator: corev1.TolerationOpExists},
				{Key: "", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
				{Key: "", Operator: corev1.TolerationOpEqual, Value: "x"},
				{Key: crdTestBlankSpaces, Operator: corev1.TolerationOpEqual},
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

		It("rejects reserved volume names, duplicate names/mountPaths, volume caps, bad emptyDir media, operator-owned paths, and invalid shmSize", func() {
			for _, reservedName := range []string{"rootdisk", "devbox-state"} {
				obj.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
					Name:                  reservedName,
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: crdTestPVC},
					MountPath:             crdTestDataMount,
				}}
				_, err := validator.ValidateCreate(ctx, obj)
				Expect(err).To(HaveOccurred(), "expected reserved volume name %q to be rejected", reservedName)
				Expect(err.Error()).To(ContainSubstring("reserved"))
			}

			obj.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{
				{Name: "dup", PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: crdTestPVC}, MountPath: "/data1"},
				{Name: "dup", PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "pvc-b"}, MountPath: "/data2"},
			}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("Duplicate value"))

			tooManyVols := make([]devpilotv1alpha1.DevBoxVolume, maxVolumes+1)
			for i := range tooManyVols {
				tooManyVols[i] = devpilotv1alpha1.DevBoxVolume{
					Name:      fmt.Sprintf("vol-%d", i),
					EmptyDir:  &corev1.EmptyDirVolumeSource{},
					MountPath: fmt.Sprintf("/data/v%d", i),
				}
			}
			obj.Spec.Volumes = tooManyVols
			_, err = validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("volumes"))

			for _, badEmptyDir := range []*corev1.EmptyDirVolumeSource{
				{Medium: corev1.StorageMediumHugePages},
				{Medium: corev1.StorageMedium("HugePages-2Mi")},
				{Medium: corev1.StorageMediumMemory},
				{Medium: corev1.StorageMediumMemory, SizeLimit: new(apiresource.MustParse("0"))},
				{Medium: corev1.StorageMedium("CustomMedium")},
			} {
				obj.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
					Name:      crdTestScratchVol,
					EmptyDir:  badEmptyDir,
					MountPath: crdTestDataMount,
				}}
				_, err = validator.ValidateCreate(ctx, obj)
				Expect(err).To(HaveOccurred(), "expected emptyDir %+v to be rejected", badEmptyDir)
			}
			obj.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
				Name:      crdTestScratchVol,
				EmptyDir:  &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: new(apiresource.MustParse("1Gi"))},
				MountPath: crdTestDataMount,
			}}
			_, err = validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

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
				crdTestProcMountPath,
				"/sys",
				crdTestSSHMountPath,
				"/run/devbox-docker",
				"/run/devbox-docker/bin",
				crdTestStateMountPath,
				"/run/devbox-state/ready",
				"/var",
				"/var/lib",
				crdTestVarLibDevBoxPath,
				"/var/lib/devbox/.post-create-done",
				"/etc",
				crdTestProfileDPath,
				"/etc/profile.d/zz-devbox-docker.sh",
			} {
				obj.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
					Name:                  "vol",
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: crdTestPVC},
					MountPath:             badPath,
				}}
				_, err = validator.ValidateCreate(ctx, obj)
				Expect(err).To(HaveOccurred(), "expected mountPath %q to be rejected", badPath)
			}
			for _, okPath := range []string{"/run2", "/dev2", "/mnt/dataset", crdTestCfgMountPath, "/var/lib/devbox-other"} {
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

		It("rejects two ports on one number, duplicate or invalid port names, and >16 ports", func() {
			obj.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{
				{Name: testPortName, Port: 3000},
				{Name: crdTestPortWeb, Port: 3000},
			}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("port 3000 is already used by \"api\""))

			obj.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{
				{Name: testPortName, Port: 3000},
				{Name: testPortName, Port: 3001},
			}
			_, err = validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("Duplicate value"))

			for _, badName := range []string{"", "UPPER", "bad_name", "-leading", "this-port-name-is-too-long"} {
				obj.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{{Name: badName, Port: 3000}}
				_, err = validator.ValidateCreate(ctx, obj)
				Expect(err).To(HaveOccurred(), "expected port name %q to be rejected", badName)
			}

			tooManyPorts := make([]devpilotv1alpha1.DevBoxPort, maxAccessPorts+1)
			for i := range tooManyPorts {
				tooManyPorts[i] = devpilotv1alpha1.DevBoxPort{Name: fmt.Sprintf("p%d", i), Port: int32(8000 + i)}
			}
			obj.Spec.Access.Ports = tooManyPorts
			_, err = validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("access.ports"))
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

		It("validates SSH authorizedKeys syntax, control characters, and rejects unsupported OpenSSH key options (H7)", func() {
			for _, badKey := range []string{
				"",
				crdTestBlankSpaces,
				"# comment only",
				"ssh-ed25519 not-valid-base64",
				"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleKey truncated@host",
				crdTestSSHPubKey + "\n" + crdTestSSHPubKey,
				crdTestSSHPubKey + "\r\n",
				crdTestSSHPubKey + "\x00comment",
				crdTestSSHPubKey + "\tcomment",
				`command="/bin/false" ` + crdTestSSHPubKey,
				`restrict ` + crdTestSSHPubKey,
				`from="10.0.0.0/8",no-port-forwarding ` + crdTestSSHPubKey,
			} {
				box := newDevBox()
				box.Spec.Access.SSH = &devpilotv1alpha1.SSHAccess{
					AuthorizedKeys: []string{badKey},
				}
				_, err := validator.ValidateCreate(ctx, box)
				Expect(err).To(HaveOccurred(), "expected SSH key %q to be rejected", badKey)
				Expect(err.Error()).To(ContainSubstring("authorizedKeys"))
			}

			obj.Spec.Access.SSH = &devpilotv1alpha1.SSHAccess{
				AuthorizedKeys: []string{crdTestSSHPubKey},
			}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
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
				Shell:                      crdTestZshPath,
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
				AllowedImageRegistries: []string{"nvcr.io", "ghcr.io/scclabs/", "docker.io/library", "*.corp.example.com/ml"},
			}
			for _, allowedImg := range []string{
				"nvcr.io/nvidia/pytorch:25.08-py3",
				"nvcr.io/nvidia/pytorch@" + testPinnedDigest,
				"ghcr.io/scclabs/devbox:v0.9.0",
				"ubuntu:24.04",
				"docker.io/library/alpine:3.20",
				"harbor.corp.example.com/ml/trainer:v1",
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
				"harbor.corp.example.com/other/trainer:v1",
			} {
				box := newDevBox()
				box.Spec.Image = blockedImg
				_, err = restricted.ValidateCreate(ctx, box)
				Expect(err).To(HaveOccurred(), "expected %q to be rejected", blockedImg)
				Expect(err.Error()).To(ContainSubstring("not permitted by allowed image registries"))
			}
		})

		It("validates volumes with configMap, emptyDir, subPath, and spec.envFrom", func() {
			obj.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{
				{
					Name:      crdTestCfgVolName,
					ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: crdTestCfgMapName}},
					MountPath: crdTestCfgMountPath,
					SubPath:   "app/config.yaml",
				},
				{
					Name:      crdTestScratchVol,
					EmptyDir:  &corev1.EmptyDirVolumeSource{SizeLimit: new(apiresource.MustParse("2Gi"))},
					MountPath: "/tmp/scratch",
				},
			}
			obj.Spec.EnvFrom = []corev1.EnvFromSource{
				{Prefix: crdTestEnvFromPrefix, ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "app-env"}}},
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
				{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: crdTestRegistrySecret}}},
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

		It("validates workingDir, probes (H2 empty host), security, ssh.shell, port protocol/visibility, and lifecycle schedule", func() {
			obj.Spec.WorkingDir = "/workspace/project"
			obj.Spec.ReadinessProbe = &devpilotv1alpha1.DevBoxProbe{
				HTTPGet:             &corev1.HTTPGetAction{Path: crdTestHealthzPath, Port: intstr.FromInt32(8080)},
				InitialDelaySeconds: 5,
				PeriodSeconds:       10,
				TimeoutSeconds:      2,
				SuccessThreshold:    2,
				FailureThreshold:    3,
			}
			obj.Spec.StartupProbe = &devpilotv1alpha1.DevBoxProbe{
				TCPSocket:        &corev1.TCPSocketAction{Port: intstr.FromInt32(8080)},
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
				DeletionProtection:    new(true),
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

			By("rejecting invalid probes and any non-empty probe host including loopback (H2)")
			badProbe := newDevBox()
			badProbe.Spec.ReadinessProbe = &devpilotv1alpha1.DevBoxProbe{
				HTTPGet:   &corev1.HTTPGetAction{Port: intstr.FromInt32(8080)},
				TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8080)},
			}
			_, err = validator.ValidateCreate(ctx, badProbe)
			Expect(err).To(HaveOccurred())

			for _, host := range []string{crdTestLoopbackIPv4, crdTestLocalhost, "::1", "169.254.169.254", " "} {
				badHTTP := newDevBox()
				badHTTP.Spec.ReadinessProbe = &devpilotv1alpha1.DevBoxProbe{
					HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromInt32(80), Host: host},
				}
				_, err = validator.ValidateCreate(ctx, badHTTP)
				Expect(err).To(HaveOccurred(), "expected httpGet.host %q to be rejected", host)
				Expect(err.Error()).To(ContainSubstring("SSRF"))

				badTCP := newDevBox()
				badTCP.Spec.StartupProbe = &devpilotv1alpha1.DevBoxProbe{
					TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8080), Host: host},
				}
				_, err = validator.ValidateCreate(ctx, badTCP)
				Expect(err).To(HaveOccurred(), "expected tcpSocket.host %q to be rejected", host)
				Expect(err.Error()).To(ContainSubstring("SSRF"))
			}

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

			overInt32 := int64(math.MaxInt32) + 1
			for _, sec := range []*devpilotv1alpha1.DevBoxSecurity{
				{RunAsUser: &overInt32},
				{RunAsGroup: &overInt32},
				{FSGroup: &overInt32},
				{SupplementalGroups: []int64{overInt32}},
			} {
				overSec := newDevBox()
				overSec.Spec.Security = sec
				_, err = validator.ValidateCreate(ctx, overSec)
				Expect(err).To(HaveOccurred(), "expected security %+v > MaxInt32 to be rejected", sec)
			}
			maxSec := newDevBox()
			maxSec.Spec.Security = &devpilotv1alpha1.DevBoxSecurity{
				RunAsUser:          new(int64(math.MaxInt32)),
				RunAsGroup:         new(int64(math.MaxInt32)),
				FSGroup:            new(int64(math.MaxInt32)),
				SupplementalGroups: []int64{math.MaxInt32},
			}
			_, err = validator.ValidateCreate(ctx, maxSec)
			Expect(err).NotTo(HaveOccurred())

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
				{StartCron: crdTestWeekdayStartCron, TimeZone: crdTestLocalTZ},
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

		It("still protects the image during a pending rebase and ignores spoofed newObj.status.pendingRebaseImage", func() {
			oldObj.Status.ActiveImageDigest = testPinnedDigest
			oldObj.Status.PendingRebaseImage = "registry.example.com/team/my-devbox@sha256:2222"
			obj.Spec.Image = testOtherImage
			obj.Status = oldObj.Status

			_, err := validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("DevBoxOperation"))

			By("rejecting spoofed newObj.status.pendingRebaseImage when oldObj has none")
			spoofOld := newDevBox()
			spoofOld.Status.ActiveImageDigest = testPinnedDigest
			spoofNew := newDevBox()
			spoofNew.Spec.Image = testOtherImage
			spoofNew.Status.ActiveImageDigest = testPinnedDigest
			spoofNew.Status.PendingRebaseImage = testOtherImage
			_, err = validator.ValidateUpdate(ctx, spoofOld, spoofNew)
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

			By("rejecting disabling docker while DockerDiskPVC exists")
			obj.Spec.Docker.Enabled = false
			_, err = validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("docker cannot be disabled"))
		})

		It("protects template-inherited Docker disk even when oldObj.Spec.Docker is nil", func() {
			tplOld := newDevBox()
			tplOld.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: crdTestGPUDockerTpl}
			tplOld.Spec.Docker = nil
			tplOld.Status.DockerDiskPVC = "box-docker"
			tplOld.Status.DockerDisk = &devpilotv1alpha1.RootDiskStatus{StorageClassName: crdTestStorageNVMe}

			By("rejecting disabling docker when status.dockerDiskPVC exists")
			disableNew := tplOld.DeepCopy()
			disableNew.Spec.Docker = &devpilotv1alpha1.DockerSpec{Enabled: false}
			_, err := validator.ValidateUpdate(ctx, tplOld, disableNew)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("docker cannot be disabled"))

			By("rejecting changing storageClassName to a different class")
			wrongSCNew := tplOld.DeepCopy()
			wrongSCNew.Spec.Docker = &devpilotv1alpha1.DockerSpec{
				Enabled: true,
				DataDisk: &devpilotv1alpha1.DockerDiskSpec{
					Size:             apiresource.MustParse("80Gi"),
					StorageClassName: crdTestStorageVast,
				},
			}
			_, err = validator.ValidateUpdate(ctx, tplOld, wrongSCNew)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("storageClassName is immutable"))

			By("allowing empty storageClassName or matching bound storageClassName")
			okSCNew := tplOld.DeepCopy()
			okSCNew.Spec.Docker = &devpilotv1alpha1.DockerSpec{
				Enabled: true,
				DataDisk: &devpilotv1alpha1.DockerDiskSpec{
					Size:             apiresource.MustParse("80Gi"),
					StorageClassName: crdTestStorageNVMe,
				},
			}
			_, err = validator.ValidateUpdate(ctx, tplOld, okSCNew)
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
		It("allows deletion when deletionProtection is nil or explicitly false", func() {
			obj.Spec.Lifecycle.DeletionProtection = nil
			warnings, err := validator.ValidateDelete(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())

			obj.Spec.Lifecycle.DeletionProtection = new(false)
			warnings, err = validator.ValidateDelete(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("rejects deletion with Forbidden when deletionProtection is explicitly true", func() {
			obj.Spec.Lifecycle.DeletionProtection = new(true)
			_, err := validator.ValidateDelete(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsForbidden(err)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring("deletionProtection"))
		})

		It("enforces template-inherited deletionProtection and allows explicit false opt-out", func() {
			protectedTpl := &devpilotv1alpha1.DevBoxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "protected-tpl"},
				Spec: devpilotv1alpha1.DevBoxTemplateSpec{
					Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
						Lifecycle: &devpilotv1alpha1.DevBoxLifecycle{
							DeletionProtection: new(true),
						},
					},
				},
			}
			unprotectedTpl := &devpilotv1alpha1.DevBoxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "unprotected-tpl"},
				Spec: devpilotv1alpha1.DevBoxTemplateSpec{
					Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
						Lifecycle: &devpilotv1alpha1.DevBoxLifecycle{
							DeletionProtection: new(false),
						},
					},
				},
			}
			v := DevBoxValidator{
				Reader: newFakeTemplateReader(protectedTpl, unprotectedTpl),
			}

			By("blocking deletion when DevBox omits deletionProtection and inherits true from template")
			obj.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: protectedTpl.Name}
			obj.Spec.Lifecycle.DeletionProtection = nil
			_, err := v.ValidateDelete(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsForbidden(err)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring(protectedTpl.Name))

			By("allowing deletion when DevBox explicitly sets deletionProtection=false to opt out of template")
			obj.Spec.Lifecycle.DeletionProtection = new(false)
			warnings, err := v.ValidateDelete(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())

			By("allowing deletion when template does not enable deletionProtection")
			obj.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: unprotectedTpl.Name}
			obj.Spec.Lifecycle.DeletionProtection = nil
			_, err = v.ValidateDelete(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			By("allowing deletion when the referenced template is not found")
			obj.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: "deleted-tpl"}
			_, err = v.ValidateDelete(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			By("gracefully allowing deletion when Reader is nil")
			noReaderValidator := DevBoxValidator{}
			obj.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: protectedTpl.Name}
			_, err = noReaderValidator.ValidateDelete(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			By("failing closed when Reader returns an unexpected API error")
			errValidator := DevBoxValidator{Reader: failingTemplateReader{err: errors.New("apiserver unavailable")}}
			_, err = errValidator.ValidateDelete(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInternalError(err)).To(BeTrue())
		})
	})

	Context("Operator secret isolation and template-resolved constraints", func() {
		It("rejects mounting or referencing CommitPullSecret on DevBox", func() {
			v := DevBoxValidator{CommitPullSecret: testCommitPullSecret}

			volBox := newDevBox()
			volBox.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
				Name:      "steal-pull",
				MountPath: "/mnt/pull",
				Secret:    &corev1.SecretVolumeSource{SecretName: testCommitPullSecret},
			}}
			_, err := v.ValidateCreate(ctx, volBox)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(testCommitPullSecret))

			pullBox := newDevBox()
			pullBox.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: testCommitPullSecret}}
			_, err = v.ValidateCreate(ctx, pullBox)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(testCommitPullSecret))
		})

		It("enforces template-inherited KubernetesSARequiredLabel, SSH port 22 conflict, and Docker disk detach immutability", func() {
			saTpl := &devpilotv1alpha1.DevBoxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "k8s-access-tpl"},
				Spec: devpilotv1alpha1.DevBoxTemplateSpec{
					Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
						KubernetesAccess: &devpilotv1alpha1.DevBoxKubernetesAccess{
							ServiceAccountName: testUnlabeledSA,
						},
						Access: &devpilotv1alpha1.DevBoxAccess{
							SSH: &devpilotv1alpha1.SSHAccess{
								AuthorizedKeys: []string{crdTestSSHPubKey},
							},
						},
						Docker: &devpilotv1alpha1.DockerSpec{
							Enabled: true,
							DataDisk: &devpilotv1alpha1.DockerDiskSpec{
								Size:             apiresource.MustParse("80Gi"),
								StorageClassName: crdTestStorageNVMe,
							},
						},
					},
				},
			}
			plainTpl := &devpilotv1alpha1.DevBoxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "no-docker-tpl"},
			}
			unlabeledSA := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: testUnlabeledSA, Namespace: "team-a"},
			}
			labeledSA := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testUnlabeledSA,
					Namespace: testTeamBNS,
					Labels:    map[string]string{"devbox.scclabs.dev/sa-allowed": "true"},
				},
			}
			s := runtime.NewScheme()
			Expect(corev1.AddToScheme(s)).To(Succeed())
			Expect(devpilotv1alpha1.AddToScheme(s)).To(Succeed())
			reader := fake.NewClientBuilder().WithScheme(s).WithObjects(saTpl, plainTpl, unlabeledSA, labeledSA).Build()

			v := DevBoxValidator{
				Reader:                    reader,
				EnableKubernetesAccess:    true,
				KubernetesSARequiredLabel: "devbox.scclabs.dev/sa-allowed=true",
			}

			By("rejecting unlabeled ServiceAccount inherited from template")
			badSABox := newDevBox()
			badSABox.Namespace = "team-a"
			badSABox.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: saTpl.Name}
			_, err := v.ValidateCreate(ctx, badSABox)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("devbox.scclabs.dev/sa-allowed"))

			By("rejecting user port 22 when built-in SSH is inherited from template")
			port22Box := newDevBox()
			port22Box.Namespace = testTeamBNS
			port22Box.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: saTpl.Name}
			port22Box.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{{
				Name:     "custom-ssh",
				Port:     22,
				Protocol: devpilotv1alpha1.PortProtocolTCP,
			}}
			_, err = v.ValidateCreate(ctx, port22Box)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("22"))

			By("rejecting template switch that detaches an already-provisioned Docker data disk")
			oldBox := newDevBox()
			oldBox.Namespace = testTeamBNS
			oldBox.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: saTpl.Name}
			oldBox.Status.DockerDiskPVC = "mybox-docker"

			newBox := oldBox.DeepCopy()
			newBox.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: plainTpl.Name}
			_, err = v.ValidateUpdate(ctx, oldBox, newBox)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("docker.dataDisk cannot be removed while a Docker disk exists"))
		})
	})
})
