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
	"fmt"
	"math"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	labelKueueQueueName      = "kueue.x-k8s.io/queue-name"
	annotationMultusNetworks = "k8s.v1.cni.cncf.io/networks"
)

func (a *app) cmdClone(ctx context.Context, opts globalOptions, args []string) error {
	fs := a.newFlagSet(
		"clone",
		"clone <source-name> <new-name> --snapshot <snapshot> [--image <image>] [flags]",
		&opts,
	)
	var (
		snapshot string
		image    string
		stopped  bool
		wait     bool
		timeout  time.Duration
	)
	fs.StringVar(&snapshot, subcmdSnapshot, "", "VolumeSnapshot name in the same namespace (required)")
	fs.StringVar(&image, "image", "", "Override base image (default pins source.status.activeImageDigest)")
	fs.BoolVar(&stopped, "stopped", false, "Create the cloned DevBox with desiredState=Stopped")
	fs.BoolVar(&wait, flagWait, false, "Wait until the cloned DevBox reaches its target phase")
	fs.DurationVar(&timeout, flagTimeout, 10*time.Minute, "Maximum time to wait when --wait is set")

	posArgs, dashArgs, err := parseSubcommandFlags(fs, args)
	if err != nil {
		return err
	}
	posArgs = append(posArgs, dashArgs...)
	if len(posArgs) != 2 {
		return errUsage("clone requires <source-name> and <new-name>")
	}
	if err := validateOutputFormat(opts.output); err != nil {
		return err
	}
	if err := validateWaitTimeout(wait, timeout); err != nil {
		return err
	}
	snapshot = strings.TrimSpace(snapshot)
	if snapshot == "" {
		return errUsage("clone requires --snapshot <name>")
	}

	sourceName, newName := posArgs[0], posArgs[1]
	cl, ns, err := a.clientFactory(opts)
	if err != nil {
		return err
	}

	source := &devpilotv1alpha1.DevBox{}
	sourceKey := types.NamespacedName{Namespace: ns, Name: sourceName}
	if err := cl.Get(ctx, sourceKey, source); err != nil {
		return fmt.Errorf("get source devbox %s/%s: %w", ns, sourceName, err)
	}

	var tpl *devpilotv1alpha1.DevBoxTemplate
	if hasTemplateRef(source) {
		tplName := strings.TrimSpace(source.Spec.TemplateRef.Name)
		if tplName != "" {
			fetched := &devpilotv1alpha1.DevBoxTemplate{}
			if getErr := cl.Get(ctx, types.NamespacedName{Name: tplName}, fetched); getErr == nil {
				tpl = fetched
			} else if !apierrors.IsNotFound(getErr) {
				return fmt.Errorf("get referenced devboxtemplate %s: %w", tplName, getErr)
			}
		}
	}

	cloned, err := buildClonedDevBoxWithTemplate(
		source, tpl, newName, snapshot, strings.TrimSpace(image), stopped, a.getNow(),
	)
	if err != nil {
		return err
	}
	if err := cl.Create(ctx, cloned); err != nil {
		return fmt.Errorf("create cloned devbox %s/%s: %w", ns, newName, err)
	}

	if wait {
		targetPhase := devpilotv1alpha1.PhaseRunning
		if stopped {
			targetPhase = devpilotv1alpha1.PhaseStopped
		}
		key := types.NamespacedName{Namespace: ns, Name: newName}
		cloned, err = a.waitForDevBoxPhase(ctx, cl, key, targetPhase, cloned.Generation, timeout)
		if err != nil {
			return err
		}
	}

	if opts.output == outputJSON || opts.output == outputYAML {
		return writeFormattedObject(a.stdout, opts.output, cloned)
	}
	displayImage := cloned.Spec.Image
	if displayImage == "" && tpl != nil && strings.TrimSpace(tpl.Spec.Defaults.Image) != "" {
		displayImage = strings.TrimSpace(tpl.Spec.Defaults.Image)
	}
	_, _ = fmt.Fprintf(
		a.stdout,
		"DevBox %s/%s cloned from %s (snapshot=%s, image=%s)\n",
		ns, cloned.Name, source.Name, snapshot, dashIfEmpty(displayImage),
	)
	return nil
}

func buildClonedDevBoxWithTemplate(
	source *devpilotv1alpha1.DevBox,
	tpl *devpilotv1alpha1.DevBoxTemplate,
	newName, snapshot, imageOverride string,
	stopped bool,
	now time.Time,
) (*devpilotv1alpha1.DevBox, error) {
	if newName == "" {
		return nil, errUsage("clone target name must not be empty")
	}
	if newName == source.Name {
		return nil, errUsage("clone target name %q must differ from source name", newName)
	}
	if snapshot == "" {
		return nil, errUsage("clone requires --snapshot <name>")
	}

	resolvedImage := resolveCloneImageWithTemplate(source, tpl, imageOverride)
	if resolvedImage == "" && !hasTemplateRef(source) {
		return nil, fmt.Errorf(
			"cannot determine base image from source devbox %s/%s; pass --image explicitly",
			source.Namespace, source.Name,
		)
	}

	specCopy := source.Spec.DeepCopy()
	specCopy.DisplayName = ""
	specCopy.Image = resolvedImage
	// Do not inherit deletion protection or expired one-shot autoStopAt on clones.
	// When referencing a DevBoxTemplate whose defaults set deletionProtection=true
	// (or when source explicitly opted out), explicitly set false instead of nil.
	tplProtected := tpl != nil && tpl.Spec.Defaults.Lifecycle != nil &&
		tpl.Spec.Defaults.Lifecycle.IsDeletionProtected()
	srcOptedOut := hasTemplateRef(source) &&
		source.Spec.Lifecycle.DeletionProtection != nil &&
		!*source.Spec.Lifecycle.DeletionProtection
	if tplProtected || srcOptedOut {
		specCopy.Lifecycle.DeletionProtection = new(false)
	} else {
		specCopy.Lifecycle.DeletionProtection = nil
	}
	if specCopy.Lifecycle.AutoStopAt != nil && !specCopy.Lifecycle.AutoStopAt.After(now) {
		specCopy.Lifecycle.AutoStopAt = nil
	}
	if stopped {
		specCopy.DesiredState = devpilotv1alpha1.DesiredStateStopped
	} else {
		specCopy.DesiredState = devpilotv1alpha1.DesiredStateRunning
	}
	specCopy.RootDisk.FromSnapshot = snapshot
	if specCopy.RootDisk.StorageClassName == "" &&
		source.Status.RootDisk != nil &&
		source.Status.RootDisk.StorageClassName != "" {
		specCopy.RootDisk.StorageClassName = source.Status.RootDisk.StorageClassName
	}

	meta := metav1.ObjectMeta{
		Name:        newName,
		Namespace:   source.Namespace,
		Labels:      copyAllowedKeys(source.Labels, devpilotv1alpha1.LabelInstanceType, labelKueueQueueName),
		Annotations: copyAllowedKeys(source.Annotations, devpilotv1alpha1.LabelInstanceType, annotationMultusNetworks),
	}

	return &devpilotv1alpha1.DevBox{
		TypeMeta: metav1.TypeMeta{
			APIVersion: devpilotv1alpha1.GroupVersion.String(),
			Kind:       "DevBox",
		},
		ObjectMeta: meta,
		Spec:       *specCopy,
	}, nil
}

func copyAllowedKeys(src map[string]string, keys ...string) map[string]string {
	var dst map[string]string
	for _, k := range keys {
		if v, ok := src[k]; ok && v != "" {
			if dst == nil {
				dst = make(map[string]string, len(keys))
			}
			dst[k] = v
		}
	}
	return dst
}

func resolveCloneImageWithTemplate(
	source *devpilotv1alpha1.DevBox, tpl *devpilotv1alpha1.DevBoxTemplate, imageOverride string,
) string {
	if imageOverride != "" {
		return imageOverride
	}
	base := source.Status.ActiveImage
	if base == "" {
		base = source.Spec.Image
	}
	if base == "" && tpl != nil {
		base = strings.TrimSpace(tpl.Spec.Defaults.Image)
	}
	return pinImageDigest(base, source.Status.ActiveImageDigest)
}

// pinImageDigest pins baseImage to activeDigest without losing registry ports
// (for example localhost:5000/team/app:v1 + sha256:... -> localhost:5000/team/app@sha256:...).
// When baseImage is non-empty, only the validated digest suffix of activeDigest
// is used so an @-containing activeDigest can never swap the registry/repository.
func pinImageDigest(baseImage, activeDigest string) string {
	rawDigest := strings.TrimSpace(activeDigest)
	base := strings.TrimSpace(baseImage)
	if rawDigest == "" {
		return base
	}
	digestPart := rawDigest
	if idx := strings.LastIndex(rawDigest, "@"); idx >= 0 {
		digestPart = strings.TrimSpace(rawDigest[idx+1:])
	}
	if !isValidOCIDigest(digestPart) {
		if base != "" {
			return base
		}
		return ""
	}
	if base == "" {
		return rawDigest
	}
	withoutDigest, _, _ := strings.Cut(base, "@")
	lastSlash := strings.LastIndex(withoutDigest, "/")
	lastColon := strings.LastIndex(withoutDigest, ":")
	repo := withoutDigest
	if lastColon > lastSlash {
		repo = withoutDigest[:lastColon]
	}
	return repo + "@" + digestPart
}

func isValidOCIDigest(d string) bool {
	alg, hexPart, ok := strings.Cut(d, ":")
	if !ok {
		return false
	}
	var wantLen int
	switch alg {
	case "sha256":
		wantLen = 64
	case "sha384":
		wantLen = 96
	case "sha512":
		wantLen = 128
	default:
		return false
	}
	if len(hexPart) != wantLen {
		return false
	}
	for i := range len(hexPart) {
		c := hexPart[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (a *app) cmdCommit(ctx context.Context, opts globalOptions, args []string) error {
	fs := a.newFlagSet(
		subcmdCommit,
		"commit <name> --repo <registry/proj/repo> --tag <tag> [flags]",
		&opts,
	)
	var (
		repo         string
		tagsFlag     stringSliceFlag
		consistency  string
		compression  string
		optimizeBase bool
		rebase       bool
		noCleanCache bool
		ttl          int
		wait         bool
		timeout      time.Duration
	)
	fs.StringVar(&repo, "repo", "", "Destination image repository without tag or digest (required)")
	fs.Var(&tagsFlag, "tag", "Destination image tag (repeatable or comma-separated, required)")
	fs.StringVar(&consistency, flagConsistency, "", "Snapshot consistency mode: Sync, Freeze, or OfflineOnly")
	fs.StringVar(&compression, "compression", "", "Layer compression: auto, zstd, gzip, or zstd:chunked")
	fs.BoolVar(&optimizeBase, "optimize-base", false,
		"Upgrade Docker Schema 2 bases to OCI 1.0 and convert legacy base layers (>= 64 MiB) to zstd:chunked")
	fs.BoolVar(&rebase, subcmdRebase, false, "Rebase DevBox onto the committed image after push")
	fs.BoolVar(&noCleanCache, "no-clean-package-cache", false, "Keep apt/pip/uv/npm caches in the committed layer")
	fs.IntVar(&ttl, "ttl", -1, "Optional ttlSecondsAfterFinished for the DevBoxCommit (>= 0)")
	fs.BoolVar(&wait, flagWait, false, "Wait for the DevBoxCommit to complete")
	fs.DurationVar(&timeout, flagTimeout, 30*time.Minute, "Maximum time to wait when --wait is set")

	posArgs, dashArgs, err := parseSubcommandFlags(fs, args)
	if err != nil {
		return err
	}
	posArgs = append(posArgs, dashArgs...)
	if len(posArgs) != 1 {
		return errUsage("commit requires exactly one DevBox name")
	}
	if err := validateOutputFormat(opts.output); err != nil {
		return err
	}
	if err := validateWaitTimeout(wait, timeout); err != nil {
		return err
	}

	commitOpts := commitBuildOptions{
		devboxName:   posArgs[0],
		repo:         strings.TrimSpace(repo),
		tags:         dedupeStrings(tagsFlag.values),
		consistency:  strings.TrimSpace(consistency),
		compression:  strings.TrimSpace(compression),
		optimizeBase: optimizeBase,
		rebase:       rebase,
		noCleanCache: noCleanCache,
		ttl:          ttl,
	}
	if err := validateCommitOptions(commitOpts); err != nil {
		return err
	}

	cl, ns, err := a.clientFactory(opts)
	if err != nil {
		return err
	}

	commitObj := buildDevBoxCommit(ns, commitOpts)
	if err := cl.Create(ctx, commitObj); err != nil {
		return fmt.Errorf("create devboxcommit for %s/%s: %w", ns, commitOpts.devboxName, err)
	}

	if wait {
		key := types.NamespacedName{Namespace: ns, Name: commitObj.Name}
		commitObj, err = a.waitForDevBoxCommit(ctx, cl, key, timeout)
		if err != nil {
			return err
		}
	}

	if opts.output == outputJSON || opts.output == outputYAML {
		return writeFormattedObject(a.stdout, opts.output, commitObj)
	}
	if wait {
		return a.renderCommitResult(commitObj)
	}
	_, _ = fmt.Fprintf(
		a.stdout,
		"DevBoxCommit %s/%s created (destination=%s:%s)\n",
		ns, commitObj.Name, commitOpts.repo, strings.Join(commitOpts.tags, ","),
	)
	return nil
}

type commitBuildOptions struct {
	devboxName   string
	repo         string
	tags         []string
	consistency  string
	compression  string
	optimizeBase bool
	rebase       bool
	noCleanCache bool
	ttl          int
}

func validateCommitOptions(o commitBuildOptions) error {
	if err := validateRepository(o.repo); err != nil {
		return err
	}
	if len(o.tags) == 0 {
		return errUsage("commit requires at least one --tag")
	}
	if len(o.tags) > 16 {
		return errUsage("commit accepts at most 16 tags, got %d", len(o.tags))
	}
	for _, tag := range o.tags {
		if !isValidImageTag(tag) {
			return errUsage("invalid --tag %q: must match ^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$", tag)
		}
	}
	if err := validateConsistency(o.consistency); err != nil {
		return err
	}
	if err := validateCompression(o.compression); err != nil {
		return err
	}
	if o.optimizeBase && o.compression != "" &&
		devpilotv1alpha1.CommitCompression(o.compression) != devpilotv1alpha1.CompressionAuto &&
		devpilotv1alpha1.CommitCompression(o.compression) != devpilotv1alpha1.CompressionZstdChunked {
		return errUsage("--optimize-base requires --compression to be auto or zstd:chunked (got %q)", o.compression)
	}
	if o.rebase && devpilotv1alpha1.CommitConsistency(o.consistency) == devpilotv1alpha1.ConsistencyFreeze {
		return errUsage("--rebase cannot be combined with --consistency=Freeze")
	}
	if o.ttl < -1 || o.ttl > math.MaxInt32 {
		return errUsage("--ttl must be between 0 and %d (or -1 to omit)", math.MaxInt32)
	}
	return nil
}

func validateRepository(repo string) error {
	if repo == "" {
		return errUsage("commit requires --repo <registry/project/repo>")
	}
	if len(repo) > 256 {
		return errUsage("--repo must be at most 256 characters")
	}
	if strings.Contains(repo, "@") {
		return errUsage("--repo %q must not include a digest", repo)
	}
	lastSlash := strings.LastIndex(repo, "/")
	if strings.Contains(repo[lastSlash+1:], ":") {
		return errUsage("--repo %q must not include a tag (use --tag instead)", repo)
	}
	return nil
}

func validateCompression(compression string) error {
	switch devpilotv1alpha1.CommitCompression(compression) {
	case "",
		devpilotv1alpha1.CompressionAuto,
		devpilotv1alpha1.CompressionZstd,
		devpilotv1alpha1.CompressionGzip,
		devpilotv1alpha1.CompressionZstdChunked:
		return nil
	default:
		return errUsage("invalid --compression %q: must be auto, zstd, gzip, or zstd:chunked", compression)
	}
}

func isValidImageTag(tag string) bool {
	if len(tag) == 0 || len(tag) > 128 {
		return false
	}
	for i := range len(tag) {
		c := tag[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !isAlphaNum && c != '_' {
				return false
			}
			continue
		}
		if !isAlphaNum && c != '_' && c != '.' && c != '-' {
			return false
		}
	}
	return true
}

func dedupeStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func buildDevBoxCommit(namespace string, o commitBuildOptions) *devpilotv1alpha1.DevBoxCommit {
	comp := devpilotv1alpha1.CommitCompression(o.compression)
	if o.optimizeBase && comp == "" {
		comp = devpilotv1alpha1.CompressionZstdChunked
	}
	spec := devpilotv1alpha1.DevBoxCommitSpec{
		DevBoxName: o.devboxName,
		Destination: devpilotv1alpha1.CommitDestination{
			Repository: o.repo,
			Tags:       o.tags,
		},
		Consistency:        devpilotv1alpha1.CommitConsistency(o.consistency),
		Compression:        comp,
		OptimizeBaseLayers: o.optimizeBase,
		RebaseDevBox:       o.rebase,
	}
	if o.noCleanCache {
		spec.CleanPackageCache = new(false)
	}
	if o.ttl >= 0 {
		spec.TTLSecondsAfterFinished = new(int32(o.ttl))
	}
	return &devpilotv1alpha1.DevBoxCommit{
		TypeMeta: metav1.TypeMeta{
			APIVersion: devpilotv1alpha1.GroupVersion.String(),
			Kind:       "DevBoxCommit",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      makeObjectName(o.devboxName, subcmdCommit),
			Namespace: namespace,
			Labels: map[string]string{
				devpilotv1alpha1.LabelDevBoxName: o.devboxName,
			},
		},
		Spec: spec,
	}
}

func (a *app) waitForDevBoxCommit(
	ctx context.Context,
	cl ctrlclient.Client,
	key types.NamespacedName,
	timeout time.Duration,
) (*devpilotv1alpha1.DevBoxCommit, error) {
	return waitForTerminalPhase(ctx, a, cl, key, timeout, phaseWaitSpec[
		*devpilotv1alpha1.DevBoxCommit, *devpilotv1alpha1.DevBoxCommitList,
	]{
		displayKind:    "DevBoxCommit",
		lowerKind:      "devboxcommit",
		succeededPhase: string(devpilotv1alpha1.CommitPhaseSucceeded),
		failedPhase:    string(devpilotv1alpha1.CommitPhaseFailed),
		defaultErrMsg:  "commit failed",
		newObj:         func() *devpilotv1alpha1.DevBoxCommit { return &devpilotv1alpha1.DevBoxCommit{} },
		newList:        func() *devpilotv1alpha1.DevBoxCommitList { return &devpilotv1alpha1.DevBoxCommitList{} },
		phaseAndMsg: func(cur *devpilotv1alpha1.DevBoxCommit) (string, string) {
			return string(cur.Status.Phase), cur.Status.Message
		},
	})
}

func (a *app) renderCommitResult(c *devpilotv1alpha1.DevBoxCommit) error {
	w := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintf(w, "Commit:\t%s/%s\n", c.Namespace, c.Name)
	_, _ = fmt.Fprintf(w, "Phase:\t%s\n", dashIfEmpty(string(c.Status.Phase)))
	if c.Status.Mode != "" {
		_, _ = fmt.Fprintf(w, "Mode:\t%s\n", c.Status.Mode)
	}
	if c.Status.Digest != "" {
		_, _ = fmt.Fprintf(w, "Digest:\t%s\n", c.Status.Digest)
	}
	if c.Status.LayerSize > 0 {
		_, _ = fmt.Fprintf(w, "Layer Size:\t%s\n", formatBytes(c.Status.LayerSize))
	}
	if c.Status.BaseImageDigest != "" {
		_, _ = fmt.Fprintf(w, "Base Digest:\t%s\n", c.Status.BaseImageDigest)
	}
	for _, img := range c.Status.Images {
		_, _ = fmt.Fprintf(w, "Image:\t%s\n", img)
	}
	return w.Flush()
}
