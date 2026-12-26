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

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	defaultPrewarmConcurrency = 5
	maxPrewarmConcurrency     = 200
)

type prewarmBuildOptions struct {
	name         string
	image        string
	nodeSelector map[string]string
	tolerations  []corev1.Toleration
	pullSecrets  []devpilotv1alpha1.PrewarmSecretReference
	concurrency  int
	ttlHours     int
	pinImage     bool
}

func (a *app) cmdPrewarm(ctx context.Context, opts globalOptions, args []string) error {
	fs := a.newFlagSet(
		subcmdPrewarm,
		"prewarm <image> [flags]",
		&opts,
	)
	var (
		name           string
		selectorFlags  stringSliceFlag
		tolerationFlag stringSliceFlag
		secretFlags    stringSliceFlag
		concurrency    int
		ttlHours       int
		pinImage       bool
		wait           bool
		timeout        time.Duration
	)
	fs.StringVar(&name, "name", "", "Optional ImagePrewarm object name (defaults to deterministic prewarm-<hash>)")
	fs.Var(&selectorFlags, "node-selector", "Node selector key=value (repeatable or comma-separated)")
	fs.Var(&tolerationFlag, "toleration", "Toleration key[=value][:Effect] (repeatable or comma-separated)")
	fs.Var(&secretFlags, "pull-secret", "Image pull Secret [namespace/]name (repeatable or comma-separated)")
	fs.IntVar(&concurrency, "concurrency", defaultPrewarmConcurrency, "Maximum concurrent pre-warm Pods (1-200)")
	fs.IntVar(&ttlHours, "ttl-hours", 0, "Hours after Completed before auto-deletion (0 disables expiration)")
	fs.BoolVar(&pinImage, "pin", false, "Keep a minimal 0-GPU sentinel Pod per node to prevent image GC eviction")
	fs.BoolVar(&wait, flagWait, false, "Wait for the ImagePrewarm rollout to complete")
	fs.DurationVar(&timeout, flagTimeout, 30*time.Minute, "Maximum time to wait when --wait is set")

	posArgs, dashArgs, err := parseSubcommandFlags(fs, args)
	if err != nil {
		return err
	}
	posArgs = append(posArgs, dashArgs...)
	if len(posArgs) != 1 {
		return errUsage("prewarm requires exactly one container image reference")
	}
	if err := validateOutputFormat(opts.output); err != nil {
		return err
	}
	if err := validateWaitTimeout(wait, timeout); err != nil {
		return err
	}

	nodeSelector, err := parsePrewarmNodeSelectors(selectorFlags.values)
	if err != nil {
		return err
	}
	tolerations, err := parsePrewarmTolerations(tolerationFlag.values)
	if err != nil {
		return err
	}

	cl, ns, err := a.clientFactory(opts)
	if err != nil {
		return err
	}
	pullSecrets, err := parsePrewarmPullSecrets(secretFlags.values, ns)
	if err != nil {
		return err
	}

	buildOpts := prewarmBuildOptions{
		name:         strings.TrimSpace(name),
		image:        strings.TrimSpace(posArgs[0]),
		nodeSelector: nodeSelector,
		tolerations:  tolerations,
		pullSecrets:  pullSecrets,
		concurrency:  concurrency,
		ttlHours:     ttlHours,
		pinImage:     pinImage,
	}
	if err := validatePrewarmOptions(buildOpts); err != nil {
		return err
	}

	ipw := buildImagePrewarm(buildOpts)
	if err := cl.Create(ctx, ipw); err != nil {
		return fmt.Errorf("create imageprewarm %s: %w", ipw.Name, err)
	}

	if wait {
		ipw, err = a.waitForImagePrewarm(ctx, cl, ipw.Name, timeout)
		if err != nil {
			return err
		}
	}

	if opts.output == outputJSON || opts.output == outputYAML {
		return writeFormattedObject(a.stdout, opts.output, ipw)
	}
	if wait {
		return a.renderPrewarmResult(ipw)
	}
	_, _ = fmt.Fprintf(
		a.stdout,
		"ImagePrewarm %s created (image=%s, maxConcurrency=%d, pin=%t)\n",
		ipw.Name, ipw.Spec.Image, ipw.Spec.MaxConcurrency, ipw.Spec.PinImage,
	)
	return nil
}

func validatePrewarmOptions(o prewarmBuildOptions) error {
	if o.image == "" {
		return errUsage("prewarm requires a non-empty image reference")
	}
	if o.name != "" {
		if errs := validation.IsDNS1123Subdomain(o.name); len(errs) > 0 {
			return errUsage("invalid --name %q: %s", o.name, strings.Join(errs, "; "))
		}
	}
	if o.concurrency < 1 || o.concurrency > maxPrewarmConcurrency {
		return errUsage("--concurrency must be between 1 and %d, got %d", maxPrewarmConcurrency, o.concurrency)
	}
	if o.ttlHours < 0 || o.ttlHours > math.MaxInt32 {
		return errUsage("--ttl-hours must be between 0 and %d, got %d", math.MaxInt32, o.ttlHours)
	}
	if len(o.tolerations) > 64 {
		return errUsage("prewarm accepts at most 64 tolerations, got %d", len(o.tolerations))
	}
	if len(o.pullSecrets) > 16 {
		return errUsage("prewarm accepts at most 16 pull secrets, got %d", len(o.pullSecrets))
	}
	return nil
}

func parsePrewarmNodeSelectors(raw []string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(raw))
	for _, item := range raw {
		k, v, ok := strings.Cut(strings.TrimSpace(item), "=")
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if !ok || k == "" || v == "" {
			return nil, errUsage("invalid --node-selector %q: want key=value", item)
		}
		out[k] = v
	}
	return out, nil
}

func parsePrewarmTolerations(raw []string) ([]corev1.Toleration, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]corev1.Toleration, 0, len(raw))
	for _, entry := range raw {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		keyVal, effectRaw, hasEffect := strings.Cut(entry, ":")
		keyVal = strings.TrimSpace(keyVal)
		effectRaw = strings.TrimSpace(effectRaw)
		var effect corev1.TaintEffect
		if hasEffect {
			switch corev1.TaintEffect(effectRaw) {
			case corev1.TaintEffectNoSchedule, corev1.TaintEffectPreferNoSchedule, corev1.TaintEffectNoExecute:
				effect = corev1.TaintEffect(effectRaw)
			default:
				return nil, errUsage("invalid --toleration %q: unsupported effect %q", entry, effectRaw)
			}
		}
		key, val, hasEq := strings.Cut(keyVal, "=")
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if key == "" {
			return nil, errUsage("invalid --toleration %q: key is required", entry)
		}
		if key == "node-role.kubernetes.io/control-plane" || key == "node-role.kubernetes.io/master" {
			return nil, errUsage("invalid --toleration %q: control-plane tolerations are forbidden", entry)
		}
		tol := corev1.Toleration{Key: key, Effect: effect}
		if hasEq {
			tol.Operator = corev1.TolerationOpEqual
			tol.Value = val
		} else {
			tol.Operator = corev1.TolerationOpExists
		}
		out = append(out, tol)
	}
	return out, nil
}

func parsePrewarmPullSecrets(raw []string, defaultNS string) ([]devpilotv1alpha1.PrewarmSecretReference, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]devpilotv1alpha1.PrewarmSecretReference, 0, len(raw))
	seen := make([]string, 0, len(raw))
	for _, item := range raw {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		var ns, name string
		if left, right, hasSlash := strings.Cut(item, "/"); hasSlash {
			ns = strings.TrimSpace(left)
			name = strings.TrimSpace(right)
		} else {
			ns = strings.TrimSpace(defaultNS)
			name = item
		}
		if name == "" || strings.Contains(name, "/") {
			return nil, errUsage("invalid --pull-secret %q: want [namespace/]name", item)
		}
		if strings.HasSuffix(name, "-hostkey") || strings.HasSuffix(name, "-registry") || strings.HasSuffix(name, "-auth") {
			return nil, errUsage("invalid --pull-secret %q: managed DevBox secrets are forbidden", item)
		}
		key := ns + "/" + name
		if slices.Contains(seen, key) {
			continue
		}
		seen = append(seen, key)
		out = append(out, devpilotv1alpha1.PrewarmSecretReference{
			Name:      name,
			Namespace: ns,
		})
	}
	return out, nil
}

func buildImagePrewarm(o prewarmBuildOptions) *devpilotv1alpha1.ImagePrewarm {
	objName := o.name
	if objName == "" {
		sum := sha256.Sum256([]byte(o.image))
		objName = "prewarm-" + hex.EncodeToString(sum[:6])
	}
	return &devpilotv1alpha1.ImagePrewarm{
		TypeMeta: metav1.TypeMeta{
			APIVersion: devpilotv1alpha1.GroupVersion.String(),
			Kind:       "ImagePrewarm",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: objName,
		},
		Spec: devpilotv1alpha1.ImagePrewarmSpec{
			Image:                 o.image,
			NodeSelector:          o.nodeSelector,
			Tolerations:           o.tolerations,
			ImagePullSecrets:      o.pullSecrets,
			MaxConcurrency:        int32(o.concurrency),
			PinImage:              o.pinImage,
			TTLHoursAfterComplete: int32(o.ttlHours),
		},
	}
}

func (a *app) waitForImagePrewarm(
	ctx context.Context, cl ctrlclient.Client, name string, timeout time.Duration,
) (*devpilotv1alpha1.ImagePrewarm, error) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	interval := a.pollInterval
	if interval <= 0 {
		interval = defaultPoll
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	key := types.NamespacedName{Name: name}
	for {
		ipw := &devpilotv1alpha1.ImagePrewarm{}
		if err := cl.Get(waitCtx, key, ipw); err != nil {
			return nil, fmt.Errorf("poll imageprewarm %s: %w", name, err)
		}
		if ipw.Status.Phase == devpilotv1alpha1.ImagePrewarmPhaseCompleted ||
			ipw.Status.Phase == devpilotv1alpha1.ImagePrewarmPhaseDegraded {
			return ipw, nil
		}
		select {
		case <-waitCtx.Done():
			return nil, fmt.Errorf("timed out waiting for ImagePrewarm %s (phase=%s, warmed=%d/%d): %w",
				name, ipw.Status.Phase, ipw.Status.WarmedNodes, ipw.Status.DesiredNodes, waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func (a *app) renderPrewarmResult(ipw *devpilotv1alpha1.ImagePrewarm) error {
	if ipw.Status.Phase == devpilotv1alpha1.ImagePrewarmPhaseDegraded {
		return fmt.Errorf("imageprewarm %s degraded (warmed=%d/%d, failed=%d): %s",
			ipw.Name, ipw.Status.WarmedNodes, ipw.Status.DesiredNodes, ipw.Status.FailedNodes, ipw.Status.Message)
	}
	_, _ = fmt.Fprintf(
		a.stdout,
		"ImagePrewarm %s completed (warmed=%d/%d, digest=%s)\n",
		ipw.Name, ipw.Status.WarmedNodes, ipw.Status.DesiredNodes, ipw.Status.ResolvedDigest,
	)
	return nil
}
