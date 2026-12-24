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
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	defaultListChunkSize int64 = 500
	maxListPreallocItems int64 = 100_000
)

func (a *app) cmdList(ctx context.Context, opts globalOptions, args []string) error {
	fs := a.newFlagSet("list", "list [flags]", &opts)
	var (
		allNamespaces bool
		selectorStr   string
		chunkSize     int64
	)
	fs.BoolVar(&allNamespaces, "A", false, "List DevBoxes across all namespaces")
	fs.BoolVar(&allNamespaces, "all-namespaces", false, "List DevBoxes across all namespaces")
	fs.StringVar(&selectorStr, "l", "", "Label selector to filter DevBoxes")
	fs.StringVar(&selectorStr, "selector", "", "Label selector to filter DevBoxes")
	fs.Int64Var(
		&chunkSize, "chunk-size", defaultListChunkSize,
		"Number of items per list page (0 disables pagination)",
	)

	posArgs, dashArgs, err := parseSubcommandFlags(fs, args)
	if err != nil {
		return err
	}
	posArgs = append(posArgs, dashArgs...)
	if len(posArgs) > 0 {
		return errUsage("list does not accept positional arguments, got %v", posArgs)
	}
	if chunkSize < 0 {
		return errUsage("--chunk-size must be >= 0")
	}
	if err := validateOutputFormat(opts.output); err != nil {
		return err
	}

	var listOpts []ctrlclient.ListOption
	if selectorStr != "" {
		sel, selErr := labels.Parse(selectorStr)
		if selErr != nil {
			return errUsage("invalid --selector %q: %v", selectorStr, selErr)
		}
		listOpts = append(listOpts, ctrlclient.MatchingLabelsSelector{Selector: sel})
	}

	cl, ns, err := a.clientFactory(opts)
	if err != nil {
		return err
	}
	if !allNamespaces {
		listOpts = append(listOpts, ctrlclient.InNamespace(ns))
	}

	list, err := listDevBoxes(ctx, cl, listOpts, chunkSize)
	if err != nil {
		return err
	}
	slices.SortFunc(list.Items, func(x, y devpilotv1alpha1.DevBox) int {
		if c := cmp.Compare(x.Namespace, y.Namespace); c != 0 {
			return c
		}
		return cmp.Compare(x.Name, y.Name)
	})

	if opts.output == outputJSON || opts.output == outputYAML {
		if list.Items == nil {
			list.Items = []devpilotv1alpha1.DevBox{}
		}
		return writeFormattedObject(a.stdout, opts.output, list)
	}

	if len(list.Items) == 0 {
		if allNamespaces {
			_, _ = fmt.Fprintln(a.stderr, "No DevBoxes found.")
		} else {
			_, _ = fmt.Fprintf(a.stderr, "No DevBoxes found in namespace %s.\n", ns)
		}
		return nil
	}

	now := a.getNow()
	w := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	if allNamespaces {
		_, _ = fmt.Fprintln(w, "NAMESPACE\tNAME\tPHASE\tREADY\tSTOP_REASON\tNODE\tSSH\tAGE")
	} else {
		_, _ = fmt.Fprintln(w, "NAME\tPHASE\tREADY\tSTOP_REASON\tNODE\tSSH\tAGE")
	}
	for i := range list.Items {
		box := &list.Items[i]
		row := fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s\t%s",
			box.Name,
			dashIfEmpty(string(box.Status.Phase)),
			readyConditionStatus(box.Status.Conditions),
			dashIfEmpty(string(box.Status.StopReason)),
			dashIfEmpty(box.Status.NodeName),
			dashIfEmpty(sshEndpointOf(box)),
			formatAge(box.CreationTimestamp.Time, now),
		)
		if allNamespaces {
			_, _ = fmt.Fprintf(w, "%s\t%s\n", box.Namespace, row)
		} else {
			_, _ = fmt.Fprintln(w, row)
		}
	}
	return w.Flush()
}

func listDevBoxes(
	ctx context.Context,
	cl ctrlclient.Client,
	baseOpts []ctrlclient.ListOption,
	chunkSize int64,
) (*devpilotv1alpha1.DevBoxList, error) {
	list := &devpilotv1alpha1.DevBoxList{}
	var (
		continueToken string
		retried       bool
	)
	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("list devboxes: %w", err)
		}
		page := &devpilotv1alpha1.DevBoxList{}
		pageOpts := make([]ctrlclient.ListOption, 0, len(baseOpts)+2)
		pageOpts = append(pageOpts, baseOpts...)
		if chunkSize > 0 {
			pageOpts = append(pageOpts, ctrlclient.Limit(chunkSize))
			if continueToken != "" {
				pageOpts = append(pageOpts, ctrlclient.Continue(continueToken))
			}
		}
		if err := cl.List(ctx, page, pageOpts...); err != nil {
			if continueToken != "" && !retried && apierrors.IsResourceExpired(err) {
				retried = true
				list = &devpilotv1alpha1.DevBoxList{}
				continueToken = ""
				continue
			}
			return nil, fmt.Errorf("list devboxes: %w", err)
		}
		if continueToken == "" && list.Items == nil &&
			page.RemainingItemCount != nil && *page.RemainingItemCount > 0 {
			rem := min(*page.RemainingItemCount, maxListPreallocItems)
			wantCap := min(int64(len(page.Items))+rem, maxListPreallocItems)
			if wantCap > int64(len(page.Items)) {
				list.Items = make([]devpilotv1alpha1.DevBox, 0, int(wantCap))
			}
		}
		if list.ResourceVersion == "" && page.ResourceVersion != "" {
			list.ResourceVersion = page.ResourceVersion
		}
		list.Items = append(list.Items, page.Items...)
		next := page.Continue
		if chunkSize == 0 || next == "" || next == continueToken {
			break
		}
		continueToken = next
	}
	return list, nil
}

func (a *app) cmdStatus(ctx context.Context, opts globalOptions, args []string) error {
	fs := a.newFlagSet(subcmdStatus, "status <name> [flags]", &opts)
	posArgs, dashArgs, err := parseSubcommandFlags(fs, args)
	if err != nil {
		return err
	}
	posArgs = append(posArgs, dashArgs...)
	if len(posArgs) != 1 {
		return errUsage("status requires exactly one DevBox name")
	}
	if err := validateOutputFormat(opts.output); err != nil {
		return err
	}

	cl, ns, err := a.clientFactory(opts)
	if err != nil {
		return err
	}
	box, err := getDevBox(ctx, cl, ns, posArgs[0])
	if err != nil {
		return err
	}

	if opts.output == outputJSON || opts.output == outputYAML {
		return writeFormattedObject(a.stdout, opts.output, box)
	}
	return a.renderDevBoxStatus(ctx, cl, box)
}

func (a *app) renderDevBoxStatus(ctx context.Context, cl ctrlclient.Client, box *devpilotv1alpha1.DevBox) error {
	now := a.getNow()
	w := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)

	writeKV := func(k, v string) {
		_, _ = fmt.Fprintf(w, "%s:\t%s\n", k, v)
	}

	writeKV("Name", box.Name)
	writeKV("Namespace", box.Namespace)
	if box.Spec.DisplayName != "" {
		writeKV("Display Name", box.Spec.DisplayName)
	}
	if hasTemplateRef(box) {
		writeKV("Template", box.Spec.TemplateRef.Name)
	}
	desired := string(box.Spec.DesiredState)
	if desired == "" {
		desired = string(devpilotv1alpha1.DesiredStateRunning)
	}
	writeKV("Desired State", desired)
	writeKV("Phase", dashIfEmpty(string(box.Status.Phase)))
	if box.Status.StartingStep != "" {
		writeKV("Starting Step", string(box.Status.StartingStep))
	}
	if box.Status.StopReason != "" {
		writeKV("Stop Reason", string(box.Status.StopReason))
	}
	writeKV("Ready", readyConditionStatus(box.Status.Conditions))
	if box.Status.Message != "" {
		writeKV("Message", box.Status.Message)
	}
	writeKV("Age", formatAge(box.CreationTimestamp.Time, now))

	renderImageSection(writeKV, box)
	renderStorageSection(ctx, cl, writeKV, box)
	renderRuntimeSection(writeKV, box)
	renderDiagnosticsSection(writeKV, box)
	renderMeteringSection(writeKV, box)
	renderRetentionSection(writeKV, box)
	if err := w.Flush(); err != nil {
		return err
	}

	a.renderEndpointsSection(box)
	a.renderConditionsSection(box)
	return nil
}

func renderImageSection(writeKV func(k, v string), box *devpilotv1alpha1.DevBox) {
	writeKV("Image", dashIfEmpty(box.Spec.Image))
	if box.Status.ActiveImage != "" {
		writeKV("Active Image", box.Status.ActiveImage)
	}
	if box.Status.ActiveImageDigest != "" {
		writeKV("Active Digest", box.Status.ActiveImageDigest)
	}
	if box.Status.PendingRebaseImage != "" {
		writeKV("Pending Rebase", box.Status.PendingRebaseImage)
	}
	if box.Status.ImageCacheState != "" {
		writeKV("Image Cache State", string(box.Status.ImageCacheState))
	}
	if box.Status.ImageSizeBytes > 0 {
		writeKV("Image Size", formatBytes(box.Status.ImageSizeBytes))
	}
	if box.Status.RebaseCount > 0 {
		writeKV("Rebase Count", fmt.Sprintf("%d", box.Status.RebaseCount))
	}
}

func renderStorageSection(
	ctx context.Context, cl ctrlclient.Client, writeKV func(k, v string), box *devpilotv1alpha1.DevBox,
) {
	hasTemplate := hasTemplateRef(box)
	sc := box.Spec.RootDisk.StorageClassName
	if box.Status.RootDisk != nil && box.Status.RootDisk.StorageClassName != "" {
		sc = box.Status.RootDisk.StorageClassName
	}
	sizeStr := resolveDiskSize(
		ctx, cl, box.Namespace, box.Status.RootDiskPVC,
		box.Spec.RootDisk.Size, hasTemplate, devpilotv1alpha1.DefaultRootDiskSize,
	)
	extra := ""
	if box.Spec.RootDisk.FromSnapshot != "" {
		extra = "fromSnapshot=" + box.Spec.RootDisk.FromSnapshot
	}
	writeKV("Root Disk", formatDiskSummary(box.Status.RootDiskPVC, sizeStr, sc, extra))

	if box.Status.DockerDiskPVC != "" || (box.Spec.Docker != nil && box.Spec.Docker.DataDisk != nil) {
		dsc := ""
		var dSpecSize resource.Quantity
		if box.Spec.Docker != nil && box.Spec.Docker.DataDisk != nil {
			dsc = box.Spec.Docker.DataDisk.StorageClassName
			dSpecSize = box.Spec.Docker.DataDisk.Size
		}
		if box.Status.DockerDisk != nil && box.Status.DockerDisk.StorageClassName != "" {
			dsc = box.Status.DockerDisk.StorageClassName
		}
		dsize := resolveDiskSize(
			ctx, cl, box.Namespace, box.Status.DockerDiskPVC,
			dSpecSize, hasTemplate, devpilotv1alpha1.DefaultDockerDiskSize,
		)
		writeKV("Docker Disk", formatDiskSummary(box.Status.DockerDiskPVC, dsize, dsc, ""))
	}
}

func hasTemplateRef(box *devpilotv1alpha1.DevBox) bool {
	return box != nil && box.Spec.TemplateRef != nil && box.Spec.TemplateRef.Name != ""
}

func resolveDiskSize(
	ctx context.Context,
	cl ctrlclient.Client,
	namespace, pvcName string,
	specSize resource.Quantity,
	hasTemplate bool,
	defaultSize string,
) string {
	if !specSize.IsZero() {
		return specSize.String()
	}
	if pvcSize := resolvePVCSize(ctx, cl, namespace, pvcName); pvcSize != "" {
		return pvcSize
	}
	if hasTemplate {
		return ""
	}
	return defaultSize
}

func resolvePVCSize(ctx context.Context, cl ctrlclient.Client, namespace, pvcName string) string {
	if cl == nil || namespace == "" || pvcName == "" {
		return ""
	}
	pvc := &corev1.PersistentVolumeClaim{}
	key := types.NamespacedName{Namespace: namespace, Name: pvcName}
	if err := cl.Get(ctx, key, pvc); err != nil {
		return ""
	}
	if capQty, ok := pvc.Status.Capacity[corev1.ResourceStorage]; ok && !capQty.IsZero() {
		return capQty.String()
	}
	if reqQty, ok := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; ok && !reqQty.IsZero() {
		return reqQty.String()
	}
	return ""
}

func formatDiskSummary(pvcName, sizeStr, storageClass, extra string) string {
	parts := make([]string, 0, 4)
	parts = append(parts, "pvc="+dashIfEmpty(pvcName))
	if sizeStr != "" {
		parts = append(parts, "size="+sizeStr)
	}
	parts = append(parts, "storageClass="+dashIfEmpty(storageClass))
	if extra != "" {
		parts = append(parts, extra)
	}
	return strings.Join(parts, " ")
}

func renderRuntimeSection(writeKV func(k, v string), box *devpilotv1alpha1.DevBox) {
	writeKV("Pod", dashIfEmpty(box.Status.PodName))
	writeKV("Node", dashIfEmpty(box.Status.NodeName))
	if box.Status.LastNodeName != "" && box.Status.LastNodeName != box.Status.NodeName {
		writeKV("Last Node", box.Status.LastNodeName)
	}
	if box.Status.ServiceName != "" {
		writeKV("Service", box.Status.ServiceName)
	}
}

func renderDiagnosticsSection(writeKV func(k, v string), box *devpilotv1alpha1.DevBox) {
	d := box.Status.Diagnostics
	if d == nil {
		return
	}
	diskPart := fmt.Sprintf("disk=%d%%", d.RootDiskPercent)
	if d.RootDiskTotalBytes > 0 {
		diskPart = fmt.Sprintf(
			"disk=%d%% (%s/%s)",
			d.RootDiskPercent,
			formatBytes(d.RootDiskUsedBytes),
			formatBytes(d.RootDiskTotalBytes),
		)
	}
	parts := make([]string, 0, 6)
	parts = append(
		parts,
		diskPart,
	)
	if d.RootDiskReadOnly {
		parts = append(parts, "rootDiskReadOnly=true")
	}
	parts = append(
		parts,
		fmt.Sprintf("oomKills=%d", d.OOMKills),
		fmt.Sprintf("gpuActive=%t", d.GPUActive),
	)
	if d.LastOOMAt != nil && !d.LastOOMAt.IsZero() {
		parts = append(parts, "lastOOM="+d.LastOOMAt.UTC().Format(time.RFC3339))
	}
	if d.SampledAt != nil && !d.SampledAt.IsZero() {
		parts = append(parts, "sampledAt="+d.SampledAt.UTC().Format(time.RFC3339))
	}
	writeKV("Diagnostics", strings.Join(parts, " "))
}

func renderMeteringSection(writeKV func(k, v string), box *devpilotv1alpha1.DevBox) {
	summary := formatUsageSeconds(box.Status.TotalUsageSeconds)
	var details []string
	if box.Status.ArchivedUsageSeconds > 0 {
		details = append(details, "archived="+formatUsageSeconds(box.Status.ArchivedUsageSeconds))
	}
	if box.Status.LastSegmentID > 0 {
		details = append(details, fmt.Sprintf("segments=%d", box.Status.LastSegmentID))
	} else if n := len(box.Status.Segments); n > 0 {
		details = append(details, fmt.Sprintf("segments=%d", n))
	}
	if n := len(box.Status.PendingSegments); n > 0 {
		details = append(details, fmt.Sprintf("pending=%d", n))
	}
	if seg := box.Status.ActiveSegment; seg != nil && seg.EndTime == nil && !seg.StartTime.IsZero() {
		details = append(details, "active since "+seg.StartTime.UTC().Format(time.RFC3339))
	} else if n := len(box.Status.Segments); n > 0 {
		last := box.Status.Segments[n-1]
		if last.EndTime == nil && !last.StartTime.IsZero() {
			details = append(details, "active since "+last.StartTime.UTC().Format(time.RFC3339))
		}
	}
	if len(details) > 0 {
		summary += " (" + strings.Join(details, ", ") + ")"
	}
	writeKV("Metering Total", summary)
}

func renderRetentionSection(writeKV func(k, v string), box *devpilotv1alpha1.DevBox) {
	if box.Status.StoppedAt != nil {
		writeKV("Stopped At", box.Status.StoppedAt.UTC().Format(time.RFC3339))
	}
	if box.Status.ScheduledReleaseTime != nil {
		writeKV("Scheduled Release", box.Status.ScheduledReleaseTime.UTC().Format(time.RFC3339))
	}
}

func (a *app) renderEndpointsSection(box *devpilotv1alpha1.DevBox) {
	if box.Status.Endpoints == nil || (box.Status.Endpoints.SSH == "" && len(box.Status.Endpoints.Ports) == 0) {
		return
	}
	_, _ = fmt.Fprintln(a.stdout, "Endpoints:")
	w := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	if box.Status.Endpoints.SSH != "" {
		_, _ = fmt.Fprintf(w, "  SSH:\t%s\n", box.Status.Endpoints.SSH)
	}
	for _, portName := range slices.Sorted(maps.Keys(box.Status.Endpoints.Ports)) {
		_, _ = fmt.Fprintf(w, "  Port %s:\t%s\n", portName, box.Status.Endpoints.Ports[portName])
	}
	_ = w.Flush()
}

func (a *app) renderConditionsSection(box *devpilotv1alpha1.DevBox) {
	if len(box.Status.Conditions) == 0 {
		return
	}
	_, _ = fmt.Fprintln(a.stdout, "Conditions:")
	w := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "  TYPE\tSTATUS\tREASON\tLAST_TRANSITION\tMESSAGE")
	for i := range box.Status.Conditions {
		c := &box.Status.Conditions[i]
		ts := dash
		if !c.LastTransitionTime.IsZero() {
			ts = c.LastTransitionTime.UTC().Format(time.RFC3339)
		}
		_, _ = fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\n",
			c.Type, c.Status, dashIfEmpty(c.Reason), ts, dashIfEmpty(c.Message))
	}
	_ = w.Flush()
}
