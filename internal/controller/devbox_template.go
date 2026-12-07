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

	if strings.TrimSpace(out.Spec.Image) == "" && strings.TrimSpace(d.Image) != "" {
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
	mergeTemplateRootDisk(&out.Spec.RootDisk, d.RootDisk)
	out.Spec.Volumes = mergeTemplateVolumes(out.Spec.Volumes, d.Volumes)
	mergeTemplateAccess(&out.Spec.Access, d.Access)
	mergeTemplateDocker(&out.Spec.Docker, d.Docker)
	mergeTemplateLifecycle(&out.Spec.Lifecycle, d.Lifecycle)
	out.Spec.NodeSelector = mergeTemplateNodeSelector(out.Spec.NodeSelector, d.NodeSelector)
	out.Spec.Tolerations = mergeTemplateTolerations(out.Spec.Tolerations, d.Tolerations)
	mergeTemplateScheduling(&out.Spec.Scheduling, d.Scheduling)
	mergeTemplateSecurity(&out.Spec.Security, d.Security)

	if out.Spec.ReadinessProbe == nil && d.ReadinessProbe != nil {
		out.Spec.ReadinessProbe = d.ReadinessProbe.DeepCopy()
	}
	if out.Spec.StartupProbe == nil && d.StartupProbe != nil {
		out.Spec.StartupProbe = d.StartupProbe.DeepCopy()
	}
	return out
}

func mergeTemplatePullSecrets(boxItems, tplItems []corev1.LocalObjectReference) []corev1.LocalObjectReference {
	if len(tplItems) == 0 {
		return boxItems
	}
	byName := make(map[string]corev1.LocalObjectReference, len(boxItems))
	for _, s := range boxItems {
		byName[s.Name] = s
	}
	emitted := make(map[string]struct{}, len(tplItems)+len(boxItems))
	out := make([]corev1.LocalObjectReference, 0, len(tplItems)+len(boxItems))
	for _, ts := range tplItems {
		if _, dup := emitted[ts.Name]; dup {
			continue
		}
		if bs, ok := byName[ts.Name]; ok {
			out = append(out, bs)
		} else {
			out = append(out, ts)
		}
		emitted[ts.Name] = struct{}{}
	}
	for _, bs := range boxItems {
		if _, dup := emitted[bs.Name]; dup {
			continue
		}
		out = append(out, bs)
		emitted[bs.Name] = struct{}{}
	}
	return out
}

func mergeTemplateEnv(boxEnv, tplEnv []corev1.EnvVar) []corev1.EnvVar {
	if len(tplEnv) == 0 {
		return boxEnv
	}
	byName := make(map[string]corev1.EnvVar, len(boxEnv))
	for _, e := range boxEnv {
		byName[e.Name] = e
	}
	emitted := make(map[string]struct{}, len(tplEnv)+len(boxEnv))
	out := make([]corev1.EnvVar, 0, len(tplEnv)+len(boxEnv))
	for i := range tplEnv {
		te := &tplEnv[i]
		if _, dup := emitted[te.Name]; dup {
			continue
		}
		if be, ok := byName[te.Name]; ok {
			out = append(out, *be.DeepCopy())
		} else {
			out = append(out, *te.DeepCopy())
		}
		emitted[te.Name] = struct{}{}
	}
	for i := range boxEnv {
		be := &boxEnv[i]
		if _, dup := emitted[be.Name]; dup {
			continue
		}
		out = append(out, *be.DeepCopy())
		emitted[be.Name] = struct{}{}
	}
	return out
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
	if len(tplItems) == 0 {
		return boxItems
	}
	byKey := make(map[string]corev1.EnvFromSource, len(boxItems))
	for _, src := range boxItems {
		byKey[envFromKey(src)] = src
	}
	emitted := make(map[string]struct{}, len(tplItems)+len(boxItems))
	out := make([]corev1.EnvFromSource, 0, len(tplItems)+len(boxItems))
	for i := range tplItems {
		ts := &tplItems[i]
		k := envFromKey(*ts)
		if _, dup := emitted[k]; dup {
			continue
		}
		if bs, ok := byKey[k]; ok {
			out = append(out, *bs.DeepCopy())
		} else {
			out = append(out, *ts.DeepCopy())
		}
		emitted[k] = struct{}{}
	}
	for i := range boxItems {
		bs := &boxItems[i]
		k := envFromKey(*bs)
		if _, dup := emitted[k]; dup {
			continue
		}
		out = append(out, *bs.DeepCopy())
		emitted[k] = struct{}{}
	}
	return out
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
				if lim, hasLim := origLimits[k]; hasLim && val.Cmp(lim) > 0 {
					val = lim.DeepCopy()
				}
				dst.Requests[k] = val
			}
		}
	}
	if len(dst.Claims) == 0 && len(tpl.Claims) > 0 {
		dst.Claims = slices.Clone(tpl.Claims)
	}
}

func mergeTemplateRootDisk(dst, tpl *devpilotv1alpha1.RootDiskSpec) {
	if tpl == nil {
		return
	}
	if dst.Size.IsZero() && !tpl.Size.IsZero() {
		dst.Size = tpl.Size.DeepCopy()
	}
	if strings.TrimSpace(dst.StorageClassName) == "" && strings.TrimSpace(tpl.StorageClassName) != "" {
		dst.StorageClassName = tpl.StorageClassName
	}
	if strings.TrimSpace(dst.FromSnapshot) == "" && strings.TrimSpace(tpl.FromSnapshot) != "" {
		dst.FromSnapshot = tpl.FromSnapshot
	}
}

func mergeTemplateVolumes(boxVols, tplVols []devpilotv1alpha1.DevBoxVolume) []devpilotv1alpha1.DevBoxVolume {
	if len(tplVols) == 0 {
		return boxVols
	}
	byName := make(map[string]devpilotv1alpha1.DevBoxVolume, len(boxVols))
	byMount := make(map[string]string, len(boxVols))
	for _, v := range boxVols {
		byName[v.Name] = v
		byMount[v.MountPath] = v.Name
	}
	emitted := make(map[string]struct{}, len(boxVols)+len(tplVols))
	out := make([]devpilotv1alpha1.DevBoxVolume, 0, len(tplVols)+len(boxVols))
	for i := range tplVols {
		tv := &tplVols[i]
		if bv, ok := byName[tv.Name]; ok {
			if _, done := emitted[bv.Name]; !done {
				out = append(out, *bv.DeepCopy())
				emitted[bv.Name] = struct{}{}
			}
			continue
		}
		if ownerName, conflict := byMount[tv.MountPath]; conflict {
			if _, done := emitted[ownerName]; !done {
				bv := byName[ownerName]
				out = append(out, *bv.DeepCopy())
				emitted[ownerName] = struct{}{}
			}
			continue
		}
		if _, done := emitted[tv.Name]; !done {
			out = append(out, *tv.DeepCopy())
			emitted[tv.Name] = struct{}{}
		}
	}
	for i := range boxVols {
		bv := &boxVols[i]
		if _, done := emitted[bv.Name]; !done {
			out = append(out, *bv.DeepCopy())
			emitted[bv.Name] = struct{}{}
		}
	}
	return out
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
	if len(tplPorts) == 0 {
		return boxPorts
	}
	byName := make(map[string]devpilotv1alpha1.DevBoxPort, len(boxPorts))
	byPort := make(map[int32]string, len(boxPorts))
	for _, p := range boxPorts {
		byName[p.Name] = p
		byPort[p.Port] = p.Name
	}
	emitted := make(map[string]struct{}, len(boxPorts)+len(tplPorts))
	out := make([]devpilotv1alpha1.DevBoxPort, 0, len(tplPorts)+len(boxPorts))
	for _, tp := range tplPorts {
		if bp, ok := byName[tp.Name]; ok {
			if _, done := emitted[bp.Name]; !done {
				out = append(out, bp)
				emitted[bp.Name] = struct{}{}
			}
			continue
		}
		if ownerName, conflict := byPort[tp.Port]; conflict {
			if _, done := emitted[ownerName]; !done {
				out = append(out, byName[ownerName])
				emitted[ownerName] = struct{}{}
			}
			continue
		}
		if _, done := emitted[tp.Name]; !done {
			out = append(out, tp)
			emitted[tp.Name] = struct{}{}
		}
	}
	for _, bp := range boxPorts {
		if _, done := emitted[bp.Name]; !done {
			out = append(out, bp)
			emitted[bp.Name] = struct{}{}
		}
	}
	return out
}

func mergeTemplateDocker(dst **devpilotv1alpha1.DockerSpec, tpl *devpilotv1alpha1.DockerSpec) {
	if tpl == nil {
		return
	}
	if *dst == nil {
		*dst = tpl.DeepCopy()
		return
	}
	if !(*dst).Enabled || tpl.DataDisk == nil {
		return
	}
	if (*dst).DataDisk == nil {
		(*dst).DataDisk = tpl.DataDisk.DeepCopy()
		return
	}
	if (*dst).DataDisk.Size.IsZero() && !tpl.DataDisk.Size.IsZero() {
		(*dst).DataDisk.Size = tpl.DataDisk.Size.DeepCopy()
	}
	if strings.TrimSpace((*dst).DataDisk.StorageClassName) == "" && strings.TrimSpace(tpl.DataDisk.StorageClassName) != "" {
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
	if !dst.DeletionProtection && tpl.DeletionProtection {
		dst.DeletionProtection = true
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
	if len(tplTols) == 0 {
		return boxTols
	}
	byKey := make(map[tolerationKey]corev1.Toleration, len(boxTols))
	for _, t := range boxTols {
		byKey[keyOfToleration(t)] = t
	}
	emitted := make(map[tolerationKey]struct{}, len(tplTols)+len(boxTols))
	out := make([]corev1.Toleration, 0, len(tplTols)+len(boxTols))
	for i := range tplTols {
		tt := &tplTols[i]
		k := keyOfToleration(*tt)
		if _, dup := emitted[k]; dup {
			continue
		}
		if bt, ok := byKey[k]; ok {
			out = append(out, *bt.DeepCopy())
		} else {
			out = append(out, *tt.DeepCopy())
		}
		emitted[k] = struct{}{}
	}
	for i := range boxTols {
		bt := &boxTols[i]
		k := keyOfToleration(*bt)
		if _, dup := emitted[k]; dup {
			continue
		}
		out = append(out, *bt.DeepCopy())
		emitted[k] = struct{}{}
	}
	return out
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
