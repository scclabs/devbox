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
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxtemplates,verbs=get;list;watch

// ResolveEffectiveDevBox returns a DeepCopy of box with defaults from its
// referenced cluster-scoped DevBoxTemplate merged in. Explicit fields on
// box.Spec always take precedence over template defaults, and the original box
// is never mutated. When box.Spec.TemplateRef is omitted or empty, box is
// returned as-is.
func ResolveEffectiveDevBox(
	ctx context.Context,
	reader client.Reader,
	box *devpilotv1alpha1.DevBox,
) (*devpilotv1alpha1.DevBox, error) {
	if box == nil || box.Spec.TemplateRef == nil {
		return box, nil
	}
	tplName := strings.TrimSpace(box.Spec.TemplateRef.Name)
	if tplName == "" {
		return box, nil
	}
	if reader == nil {
		return nil, fmt.Errorf("resolve DevBoxTemplate %q: client reader is nil", tplName)
	}

	tpl := &devpilotv1alpha1.DevBoxTemplate{}
	if err := reader.Get(ctx, client.ObjectKey{Name: tplName}, tpl); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("DevBoxTemplate %q not found: %w", tplName, err)
		}
		return nil, fmt.Errorf("get DevBoxTemplate %q: %w", tplName, err)
	}
	return applyDevBoxTemplateDefaults(box, &tpl.Spec.Defaults), nil
}

func applyDevBoxTemplateDefaults(box *devpilotv1alpha1.DevBox, d *devpilotv1alpha1.DevBoxTemplateDefaults) *devpilotv1alpha1.DevBox {
	out := box.DeepCopy()
	if d == nil {
		return out
	}

	if strings.TrimSpace(out.Spec.Image) == "" && strings.TrimSpace(d.Image) != "" &&
		strings.TrimSpace(out.Status.ActiveImageDigest) == "" {
		out.Spec.Image = d.Image
	}
	out.Spec.ImagePullSecrets = mergeTemplatePullSecrets(out.Spec.ImagePullSecrets, d.ImagePullSecrets)

	boxHadCommand := len(out.Spec.Command) > 0
	if !boxHadCommand && len(d.Command) > 0 {
		out.Spec.Command = slices.Clone(d.Command)
	}
	if !boxHadCommand && len(out.Spec.Args) == 0 && len(d.Args) > 0 {
		out.Spec.Args = slices.Clone(d.Args)
	}
	if strings.TrimSpace(out.Spec.WorkingDir) == "" && strings.TrimSpace(d.WorkingDir) != "" {
		out.Spec.WorkingDir = d.WorkingDir
	}

	out.Spec.Env = mergeTemplateEnv(out.Spec.Env, d.Env)
	out.Spec.EnvFrom = mergeTemplateEnvFrom(out.Spec.EnvFrom, d.EnvFrom)
	mergeTemplateResources(&out.Spec.Resources, d.Resources)

	if out.Spec.ShmSizePercent == nil && d.ShmSizePercent != nil {
		out.Spec.ShmSizePercent = new(*d.ShmSizePercent)
	}
	rootDiskBound := strings.TrimSpace(out.Status.RootDiskPVC) != "" ||
		(out.Status.RootDisk != nil && strings.TrimSpace(out.Status.RootDisk.StorageClassName) != "")
	mergeTemplateRootDisk(&out.Spec.RootDisk, d.RootDisk, rootDiskBound)
	out.Spec.Volumes = mergeTemplateVolumes(out.Spec.Volumes, d.Volumes)
	mergeTemplateAccess(&out.Spec.Access, d.Access)
	dockerDiskBound := strings.TrimSpace(out.Status.DockerDiskPVC) != ""
	mergeTemplateDocker(&out.Spec.Docker, d.Docker, dockerDiskBound)
	mergeTemplateLifecycle(&out.Spec.Lifecycle, d.Lifecycle)
	out.Spec.NodeSelector = mergeTemplateNodeSelector(out.Spec.NodeSelector, d.NodeSelector)
	out.Spec.Tolerations = mergeTemplateTolerations(out.Spec.Tolerations, d.Tolerations)
	mergeTemplateScheduling(&out.Spec.Scheduling, d.Scheduling)
	mergeTemplateSecurity(&out.Spec.Security, d.Security)
	if out.Spec.KubernetesAccess == nil && d.KubernetesAccess != nil {
		out.Spec.KubernetesAccess = d.KubernetesAccess.DeepCopy()
	}

	if out.Spec.ReadinessProbe == nil && d.ReadinessProbe != nil {
		out.Spec.ReadinessProbe = d.ReadinessProbe.DeepCopy()
	}
	if out.Spec.StartupProbe == nil && d.StartupProbe != nil {
		out.Spec.StartupProbe = d.StartupProbe.DeepCopy()
	}
	return out
}

func mergeByKey[T any, K comparable](
	boxItems, tplItems []T, keyFn func(T) K, cloneFn func(T) T,
) []T {
	if len(tplItems) == 0 {
		return boxItems
	}
	byKey := make(map[K]T, len(boxItems))
	for _, item := range boxItems {
		byKey[keyFn(item)] = item
	}
	emitted := make(map[K]struct{}, len(tplItems)+len(boxItems))
	out := make([]T, 0, len(tplItems)+len(boxItems))
	for _, item := range tplItems {
		k := keyFn(item)
		if _, dup := emitted[k]; dup {
			continue
		}
		if override, ok := byKey[k]; ok {
			out = append(out, cloneFn(override))
		} else {
			out = append(out, cloneFn(item))
		}
		emitted[k] = struct{}{}
	}
	for _, item := range boxItems {
		k := keyFn(item)
		if _, dup := emitted[k]; dup {
			continue
		}
		out = append(out, cloneFn(item))
		emitted[k] = struct{}{}
	}
	return out
}

func mergeByDualKey[T any, K1, K2 comparable](
	boxItems, tplItems []T, primaryFn func(T) K1, secondaryFn func(T) K2, cloneFn func(T) T,
) []T {
	if len(tplItems) == 0 {
		return boxItems
	}
	byPrimary := make(map[K1]T, len(boxItems))
	bySecondary := make(map[K2]K1, len(boxItems))
	for _, item := range boxItems {
		p := primaryFn(item)
		byPrimary[p] = item
		bySecondary[secondaryFn(item)] = p
	}
	emitted := make(map[K1]struct{}, len(boxItems)+len(tplItems))
	out := make([]T, 0, len(tplItems)+len(boxItems))
	emit := func(item T) {
		p := primaryFn(item)
		if _, done := emitted[p]; done {
			return
		}
		out = append(out, cloneFn(item))
		emitted[p] = struct{}{}
	}
	for _, item := range tplItems {
		if override, ok := byPrimary[primaryFn(item)]; ok {
			emit(override)
			continue
		}
		if ownerPrimary, conflict := bySecondary[secondaryFn(item)]; conflict {
			emit(byPrimary[ownerPrimary])
			continue
		}
		emit(item)
	}
	for _, item := range boxItems {
		emit(item)
	}
	return out
}

func mergeTemplatePullSecrets(boxItems, tplItems []corev1.LocalObjectReference) []corev1.LocalObjectReference {
	return mergeByKey(boxItems, tplItems,
		func(s corev1.LocalObjectReference) string { return s.Name },
		func(s corev1.LocalObjectReference) corev1.LocalObjectReference { return s },
	)
}

func mergeTemplateEnv(boxEnv, tplEnv []corev1.EnvVar) []corev1.EnvVar {
	return mergeByKey(boxEnv, tplEnv,
		func(e corev1.EnvVar) string { return e.Name },
		func(e corev1.EnvVar) corev1.EnvVar { return *e.DeepCopy() },
	)
}

func envFromKey(src corev1.EnvFromSource) string {
	switch {
	case src.ConfigMapRef != nil:
		return "cm:" + src.Prefix + ":" + src.ConfigMapRef.Name
	case src.SecretRef != nil:
		return "secret:" + src.Prefix + ":" + src.SecretRef.Name
	default:
		return "other:" + src.Prefix
	}
}

func mergeTemplateEnvFrom(boxItems, tplItems []corev1.EnvFromSource) []corev1.EnvFromSource {
	return mergeByKey(boxItems, tplItems, envFromKey,
		func(s corev1.EnvFromSource) corev1.EnvFromSource { return *s.DeepCopy() },
	)
}

func mergeTemplateResources(dst, tpl *corev1.ResourceRequirements) {
	if tpl == nil {
		return
	}
	origLimits := dst.Limits.DeepCopy()
	origRequests := dst.Requests.DeepCopy()

	if len(tpl.Limits) > 0 {
		if dst.Limits == nil {
			dst.Limits = make(corev1.ResourceList, len(tpl.Limits))
		}
		for k, v := range tpl.Limits {
			if _, exists := dst.Limits[k]; !exists {
				val := v.DeepCopy()
				if req, hasReq := origRequests[k]; hasReq && val.Cmp(req) < 0 {
					val = req.DeepCopy()
				}
				dst.Limits[k] = val
			}
		}
	}
	if len(tpl.Requests) > 0 {
		if dst.Requests == nil {
			dst.Requests = make(corev1.ResourceList, len(tpl.Requests))
		}
		for k, v := range tpl.Requests {
			if _, exists := dst.Requests[k]; !exists {
				val := v.DeepCopy()
				if lim, hasLim := origLimits[k]; hasLim {
					// Mirror explicit box limits when:
					// - limits < template requests (must never produce request > limit),
					// - k is an extended resource (GPU/RDMA) where K8s requires request == limit, or
					// - the template itself was Guaranteed for k (tpl.Limits[k] == tpl.Requests[k]).
					tplLim, hasTplLim := tpl.Limits[k]
					if val.Cmp(lim) > 0 || !isNativeComputeResource(k) || (hasTplLim && tplLim.Cmp(v) == 0) {
						val = lim.DeepCopy()
					}
				}
				dst.Requests[k] = val
			}
		}
	}
	// If dst.Requests is populated (e.g. from the template) and the DevBox added
	// an explicit limit for an extended resource (such as nvidia.com/gpu) without
	// specifying a matching request, mirror the limit to keep request == limit.
	if len(dst.Requests) > 0 && len(origLimits) > 0 {
		for k, lim := range origLimits {
			if isNativeComputeResource(k) {
				continue
			}
			if _, exists := dst.Requests[k]; !exists {
				dst.Requests[k] = lim.DeepCopy()
			}
		}
	}
	if len(dst.Claims) == 0 && len(tpl.Claims) > 0 {
		dst.Claims = slices.Clone(tpl.Claims)
	}
}

func isNativeComputeResource(name corev1.ResourceName) bool {
	switch name {
	case corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage, corev1.ResourceStorage:
		return true
	default:
		return false
	}
}

func mergeTemplateRootDisk(dst, tpl *devpilotv1alpha1.RootDiskSpec, bound bool) {
	if tpl == nil {
		return
	}
	if dst.Size.IsZero() && !tpl.Size.IsZero() {
		dst.Size = tpl.Size.DeepCopy()
	}
	if !bound && strings.TrimSpace(dst.StorageClassName) == "" && strings.TrimSpace(tpl.StorageClassName) != "" {
		dst.StorageClassName = tpl.StorageClassName
	}
	if strings.TrimSpace(dst.FromSnapshot) == "" && strings.TrimSpace(tpl.FromSnapshot) != "" {
		dst.FromSnapshot = tpl.FromSnapshot
	}
}

func mergeTemplateVolumes(boxVols, tplVols []devpilotv1alpha1.DevBoxVolume) []devpilotv1alpha1.DevBoxVolume {
	return mergeByDualKey(boxVols, tplVols,
		func(v devpilotv1alpha1.DevBoxVolume) string { return v.Name },
		func(v devpilotv1alpha1.DevBoxVolume) string { return v.MountPath },
		func(v devpilotv1alpha1.DevBoxVolume) devpilotv1alpha1.DevBoxVolume { return *v.DeepCopy() },
	)
}

func mergeTemplateAccess(dst, tpl *devpilotv1alpha1.DevBoxAccess) {
	if tpl == nil {
		return
	}
	if tpl.SSH != nil {
		if dst.SSH == nil {
			dst.SSH = tpl.SSH.DeepCopy()
		} else {
			if len(dst.SSH.AuthorizedKeys) == 0 && len(tpl.SSH.AuthorizedKeys) > 0 {
				dst.SSH.AuthorizedKeys = slices.Clone(tpl.SSH.AuthorizedKeys)
			}
			if strings.TrimSpace(dst.SSH.Shell) == "" && strings.TrimSpace(tpl.SSH.Shell) != "" {
				dst.SSH.Shell = tpl.SSH.Shell
			}
			if dst.SSH.AllowLocalPortForwarding == nil && tpl.SSH.AllowLocalPortForwarding != nil {
				dst.SSH.AllowLocalPortForwarding = new(*tpl.SSH.AllowLocalPortForwarding)
			}
			if !dst.SSH.AllowAgentForwarding && tpl.SSH.AllowAgentForwarding {
				dst.SSH.AllowAgentForwarding = true
			}
			if !dst.SSH.AllowReversePortForwarding && tpl.SSH.AllowReversePortForwarding {
				dst.SSH.AllowReversePortForwarding = true
			}
		}
	}
	dst.Ports = mergeTemplatePorts(dst.Ports, tpl.Ports)
	if !dst.AutoWake && tpl.AutoWake {
		dst.AutoWake = true
	}
}

func mergeTemplatePorts(boxPorts, tplPorts []devpilotv1alpha1.DevBoxPort) []devpilotv1alpha1.DevBoxPort {
	return mergeByDualKey(boxPorts, tplPorts,
		func(p devpilotv1alpha1.DevBoxPort) string { return p.Name },
		func(p devpilotv1alpha1.DevBoxPort) int32 { return p.Port },
		func(p devpilotv1alpha1.DevBoxPort) devpilotv1alpha1.DevBoxPort { return *p.DeepCopy() },
	)
}

func mergeTemplateDocker(dst **devpilotv1alpha1.DockerSpec, tpl *devpilotv1alpha1.DockerSpec, bound bool) {
	if tpl == nil {
		return
	}
	if *dst == nil {
		*dst = tpl.DeepCopy()
		if bound && (*dst).DataDisk != nil {
			(*dst).DataDisk.StorageClassName = ""
		}
		return
	}
	if !(*dst).Enabled || tpl.DataDisk == nil {
		return
	}
	if (*dst).DataDisk == nil {
		(*dst).DataDisk = tpl.DataDisk.DeepCopy()
		if bound {
			(*dst).DataDisk.StorageClassName = ""
		}
		return
	}
	if (*dst).DataDisk.Size.IsZero() && !tpl.DataDisk.Size.IsZero() {
		(*dst).DataDisk.Size = tpl.DataDisk.Size.DeepCopy()
	}
	if !bound && strings.TrimSpace((*dst).DataDisk.StorageClassName) == "" && strings.TrimSpace(tpl.DataDisk.StorageClassName) != "" {
		(*dst).DataDisk.StorageClassName = tpl.DataDisk.StorageClassName
	}
}

func mergeTemplateLifecycle(dst, tpl *devpilotv1alpha1.DevBoxLifecycle) {
	if tpl == nil {
		return
	}
	if dst.IdleShutdownMinutes == 0 && tpl.IdleShutdownMinutes > 0 {
		dst.IdleShutdownMinutes = tpl.IdleShutdownMinutes
	}
	if dst.MaxRunDurationMinutes == 0 && tpl.MaxRunDurationMinutes > 0 {
		dst.MaxRunDurationMinutes = tpl.MaxRunDurationMinutes
	}
	if dst.AutoStopAt == nil && tpl.AutoStopAt != nil {
		dst.AutoStopAt = tpl.AutoStopAt.DeepCopy()
	}
	if tpl.Schedule != nil {
		if dst.Schedule == nil {
			dst.Schedule = tpl.Schedule.DeepCopy()
		} else {
			if strings.TrimSpace(dst.Schedule.StartCron) == "" && strings.TrimSpace(tpl.Schedule.StartCron) != "" {
				dst.Schedule.StartCron = tpl.Schedule.StartCron
			}
			if strings.TrimSpace(dst.Schedule.StopCron) == "" && strings.TrimSpace(tpl.Schedule.StopCron) != "" {
				dst.Schedule.StopCron = tpl.Schedule.StopCron
			}
			if strings.TrimSpace(dst.Schedule.TimeZone) == "" && strings.TrimSpace(tpl.Schedule.TimeZone) != "" {
				dst.Schedule.TimeZone = tpl.Schedule.TimeZone
			}
		}
	}
	if !dst.RetentionExempt && tpl.RetentionExempt {
		dst.RetentionExempt = true
	}
	if dst.DeletionProtection == nil && tpl.DeletionProtection != nil {
		dst.DeletionProtection = new(*tpl.DeletionProtection)
	}
	if len(dst.PostCreateCommand) == 0 && len(tpl.PostCreateCommand) > 0 {
		dst.PostCreateCommand = slices.Clone(tpl.PostCreateCommand)
	}
	if len(dst.PostStartCommand) == 0 && len(tpl.PostStartCommand) > 0 {
		dst.PostStartCommand = slices.Clone(tpl.PostStartCommand)
	}
}

func mergeTemplateNodeSelector(boxSel, tplSel map[string]string) map[string]string {
	if len(tplSel) == 0 {
		return boxSel
	}
	out := make(map[string]string, len(tplSel)+len(boxSel))
	maps.Copy(out, tplSel)
	maps.Copy(out, boxSel)
	return out
}

type tolerationKey struct {
	key      string
	operator corev1.TolerationOperator
	value    string
	effect   corev1.TaintEffect
}

func keyOfToleration(t corev1.Toleration) tolerationKey {
	return tolerationKey{
		key:      t.Key,
		operator: t.Operator,
		value:    t.Value,
		effect:   t.Effect,
	}
}

func mergeTemplateTolerations(boxTols, tplTols []corev1.Toleration) []corev1.Toleration {
	return mergeByKey(boxTols, tplTols, keyOfToleration,
		func(t corev1.Toleration) corev1.Toleration { return *t.DeepCopy() },
	)
}

func mergeTemplateScheduling(dst, tpl *devpilotv1alpha1.DevBoxScheduling) {
	if tpl == nil {
		return
	}
	if dst.StickyNodeAffinity == nil && tpl.StickyNodeAffinity != nil {
		dst.StickyNodeAffinity = new(*tpl.StickyNodeAffinity)
	}
	if dst.Prepull == "" && tpl.Prepull != "" {
		dst.Prepull = tpl.Prepull
	}
	if dst.Affinity == nil && tpl.Affinity != nil {
		dst.Affinity = tpl.Affinity.DeepCopy()
	}
}

func mergeTemplateSecurity(dst **devpilotv1alpha1.DevBoxSecurity, tpl *devpilotv1alpha1.DevBoxSecurity) {
	if tpl == nil {
		return
	}
	if *dst == nil {
		*dst = tpl.DeepCopy()
		return
	}
	if (*dst).RunAsUser == nil && tpl.RunAsUser != nil {
		(*dst).RunAsUser = new(*tpl.RunAsUser)
	}
	if (*dst).RunAsGroup == nil && tpl.RunAsGroup != nil {
		(*dst).RunAsGroup = new(*tpl.RunAsGroup)
	}
	if (*dst).FSGroup == nil && tpl.FSGroup != nil {
		(*dst).FSGroup = new(*tpl.FSGroup)
	}
	if len((*dst).SupplementalGroups) == 0 && len(tpl.SupplementalGroups) > 0 {
		(*dst).SupplementalGroups = slices.Clone(tpl.SupplementalGroups)
	}
}
