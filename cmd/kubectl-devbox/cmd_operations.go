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
	"bufio"
	"context"
	"flag"
	"fmt"
	"math"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const kindDevBoxOperation = "DevBoxOperation"

type opCommonFlags struct {
	wait    bool
	timeout time.Duration
	ttl     int
}

func bindOpCommonFlags(fs *flag.FlagSet, f *opCommonFlags, defaultTimeout time.Duration) {
	fs.BoolVar(&f.wait, flagWait, false, "Wait for the DevBoxOperation to complete")
	fs.DurationVar(&f.timeout, flagTimeout, defaultTimeout, "Maximum time to wait when --wait is set")
	fs.IntVar(&f.ttl, "ttl", -1, "Optional ttlSecondsAfterFinished for the DevBoxOperation (>= 0)")
}

func (f *opCommonFlags) ttlPtr() (*int32, error) {
	if f.ttl < -1 || f.ttl > math.MaxInt32 {
		return nil, errUsage("--ttl must be between 0 and %d (or -1 to omit)", math.MaxInt32)
	}
	if f.ttl < 0 {
		return nil, nil
	}
	return new(int32(f.ttl)), nil
}

func (a *app) cmdRestart(ctx context.Context, opts globalOptions, args []string) error {
	fs := a.newFlagSet(subcmdRestart, "restart <name> [flags]", &opts)
	var common opCommonFlags
	bindOpCommonFlags(fs, &common, 5*time.Minute)

	posArgs, dashArgs, err := parseSubcommandFlags(fs, args)
	if err != nil {
		return err
	}
	posArgs = append(posArgs, dashArgs...)
	if len(posArgs) != 1 {
		return errUsage("restart requires exactly one DevBox name")
	}
	spec := devpilotv1alpha1.DevBoxOperationSpec{
		DevBoxName: posArgs[0],
		Type:       devpilotv1alpha1.OperationTypeRestart,
	}
	return a.createTypedOperation(ctx, opts, common, subcmdRestart, spec)
}

func (a *app) cmdRebase(ctx context.Context, opts globalOptions, args []string) error {
	fs := a.newFlagSet(subcmdRebase, "rebase <name> [--image <image>] [flags]", &opts)
	var (
		common opCommonFlags
		image  string
	)
	bindOpCommonFlags(fs, &common, 5*time.Minute)
	fs.StringVar(&image, "image", "", "Target base image reference (defaults to re-resolving spec.image)")

	posArgs, dashArgs, err := parseSubcommandFlags(fs, args)
	if err != nil {
		return err
	}
	posArgs = append(posArgs, dashArgs...)
	if len(posArgs) != 1 {
		return errUsage("rebase requires exactly one DevBox name")
	}
	spec := devpilotv1alpha1.DevBoxOperationSpec{
		DevBoxName:  posArgs[0],
		Type:        devpilotv1alpha1.OperationTypeRebase,
		TargetImage: strings.TrimSpace(image),
	}
	return a.createTypedOperation(ctx, opts, common, subcmdRebase, spec)
}

func (a *app) cmdResetRootDisk(ctx context.Context, opts globalOptions, args []string) error {
	fs := a.newFlagSet("reset-rootdisk", "reset-rootdisk <name> [--yes] [flags]", &opts)
	var (
		common opCommonFlags
		yes    bool
	)
	bindOpCommonFlags(fs, &common, 5*time.Minute)
	fs.BoolVar(&yes, "yes", false, "Confirm destructive root disk reset without prompting")
	fs.BoolVar(&yes, "y", false, "Confirm destructive root disk reset without prompting")

	posArgs, dashArgs, err := parseSubcommandFlags(fs, args)
	if err != nil {
		return err
	}
	posArgs = append(posArgs, dashArgs...)
	if len(posArgs) != 1 {
		return errUsage("reset-rootdisk requires exactly one DevBox name")
	}
	if err := validateOutputFormat(opts.output); err != nil {
		return err
	}
	if err := validateWaitTimeout(common.wait, common.timeout); err != nil {
		return err
	}
	ttlPtr, err := common.ttlPtr()
	if err != nil {
		return err
	}

	cl, ns, err := a.clientFactory(opts)
	if err != nil {
		return err
	}
	if !yes {
		if err := a.confirmResetRootDisk(ctx, ns, posArgs[0]); err != nil {
			return err
		}
	}

	op := buildTypedOperation(ns, "reset", devpilotv1alpha1.DevBoxOperationSpec{
		DevBoxName:              posArgs[0],
		Type:                    devpilotv1alpha1.OperationTypeResetRootDisk,
		TTLSecondsAfterFinished: ttlPtr,
	})
	return a.submitTypedOperation(ctx, cl, opts, common, op)
}

func (a *app) confirmResetRootDisk(ctx context.Context, namespace, name string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("aborted reset-rootdisk for %s/%s: %w", namespace, name, err)
	}
	_, _ = fmt.Fprintf(
		a.stderr,
		"WARNING: This permanently deletes the root disk PVC (and any persistent Docker data disk PVC) of DevBox %s/%s.\n"+
			"Type %q or \"yes\" to confirm: ",
		namespace, name, name,
	)
	if a.stdin == nil {
		return fmt.Errorf("aborted reset-rootdisk for %s/%s (pass --yes to skip confirmation)", namespace, name)
	}

	lineCh := make(chan string, 1)
	go func() {
		reader := bufio.NewReader(a.stdin)
		line, _ := reader.ReadString('\n')
		lineCh <- line
	}()

	select {
	case <-ctx.Done():
		_, _ = fmt.Fprintln(a.stderr)
		return fmt.Errorf("aborted reset-rootdisk for %s/%s: %w", namespace, name, ctx.Err())
	case line := <-lineCh:
		answer := strings.TrimSpace(line)
		if answer == name || strings.EqualFold(answer, "yes") {
			return nil
		}
		return fmt.Errorf("aborted reset-rootdisk for %s/%s (pass --yes to skip confirmation)", namespace, name)
	}
}

func (a *app) cmdRestore(ctx context.Context, opts globalOptions, args []string) error {
	fs := a.newFlagSet(subcmdRestore, "restore <name> --snapshot <snapshot> [flags]", &opts)
	var (
		common   opCommonFlags
		snapshot string
	)
	bindOpCommonFlags(fs, &common, 10*time.Minute)
	fs.StringVar(&snapshot, subcmdSnapshot, "", "VolumeSnapshot name in the same namespace to restore from (required)")

	posArgs, dashArgs, err := parseSubcommandFlags(fs, args)
	if err != nil {
		return err
	}
	posArgs = append(posArgs, dashArgs...)
	if len(posArgs) != 1 {
		return errUsage("restore requires exactly one DevBox name")
	}
	snapshot = strings.TrimSpace(snapshot)
	if snapshot == "" {
		return errUsage("restore requires --snapshot <name>")
	}
	spec := devpilotv1alpha1.DevBoxOperationSpec{
		DevBoxName:   posArgs[0],
		Type:         devpilotv1alpha1.OperationTypeRestoreRootDisk,
		SnapshotName: snapshot,
	}
	return a.createTypedOperation(ctx, opts, common, subcmdRestore, spec)
}

func (a *app) cmdSnapshot(ctx context.Context, opts globalOptions, args []string) error {
	fs := a.newFlagSet(
		subcmdSnapshot,
		"snapshot <name> [--name <snapshot>] [--consistency Sync|Freeze|OfflineOnly] [flags]",
		&opts,
	)
	var (
		common      opCommonFlags
		snapName    string
		consistency string
	)
	bindOpCommonFlags(fs, &common, 10*time.Minute)
	fs.StringVar(&snapName, "name", "", "Optional explicit VolumeSnapshot name")
	fs.StringVar(&consistency, flagConsistency, "", "Snapshot consistency mode: Sync, Freeze, or OfflineOnly")

	posArgs, dashArgs, err := parseSubcommandFlags(fs, args)
	if err != nil {
		return err
	}
	posArgs = append(posArgs, dashArgs...)
	if len(posArgs) != 1 {
		return errUsage("snapshot requires exactly one DevBox name")
	}
	consistency = strings.TrimSpace(consistency)
	if err := validateConsistency(consistency); err != nil {
		return err
	}
	spec := devpilotv1alpha1.DevBoxOperationSpec{
		DevBoxName:   posArgs[0],
		Type:         devpilotv1alpha1.OperationTypeSnapshot,
		SnapshotName: strings.TrimSpace(snapName),
		Consistency:  devpilotv1alpha1.CommitConsistency(consistency),
	}
	return a.createTypedOperation(ctx, opts, common, subcmdSnapshot, spec)
}

func buildTypedOperation(
	namespace, suffix string, spec devpilotv1alpha1.DevBoxOperationSpec,
) *devpilotv1alpha1.DevBoxOperation {
	return &devpilotv1alpha1.DevBoxOperation{
		TypeMeta: metav1.TypeMeta{
			APIVersion: devpilotv1alpha1.GroupVersion.String(),
			Kind:       kindDevBoxOperation,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      makeObjectName(spec.DevBoxName, suffix),
			Namespace: namespace,
			Labels: map[string]string{
				devpilotv1alpha1.LabelDevBoxName: spec.DevBoxName,
			},
		},
		Spec: spec,
	}
}

func (a *app) createTypedOperation(
	ctx context.Context,
	opts globalOptions,
	common opCommonFlags,
	suffix string,
	spec devpilotv1alpha1.DevBoxOperationSpec,
) error {
	if err := validateOutputFormat(opts.output); err != nil {
		return err
	}
	if err := validateWaitTimeout(common.wait, common.timeout); err != nil {
		return err
	}
	ttlPtr, err := common.ttlPtr()
	if err != nil {
		return err
	}
	spec.TTLSecondsAfterFinished = ttlPtr

	cl, ns, err := a.clientFactory(opts)
	if err != nil {
		return err
	}
	op := buildTypedOperation(ns, suffix, spec)
	return a.submitTypedOperation(ctx, cl, opts, common, op)
}

func (a *app) submitTypedOperation(
	ctx context.Context,
	cl ctrlclient.Client,
	opts globalOptions,
	common opCommonFlags,
	op *devpilotv1alpha1.DevBoxOperation,
) error {
	if err := cl.Create(ctx, op); err != nil {
		return fmt.Errorf("create %s operation for %s/%s: %w", op.Spec.Type, op.Namespace, op.Spec.DevBoxName, err)
	}

	if common.wait {
		key := types.NamespacedName{Namespace: op.Namespace, Name: op.Name}
		var err error
		op, err = a.waitForTypedOperation(ctx, cl, key, common.timeout)
		if err != nil {
			return err
		}
	}

	if opts.output == outputJSON || opts.output == outputYAML {
		return writeFormattedObject(a.stdout, opts.output, op)
	}
	if common.wait {
		if op.Spec.Type == devpilotv1alpha1.OperationTypeSnapshot {
			resolvedSnap := op.Status.SnapshotName
			if resolvedSnap == "" {
				resolvedSnap = op.Spec.SnapshotName
			}
			if resolvedSnap != "" {
				_, _ = fmt.Fprintf(a.stdout, "DevBoxOperation %s/%s succeeded (snapshot: %s)\n",
					op.Namespace, op.Name, resolvedSnap)
				return nil
			}
		}
		if op.Status.Message != "" {
			_, _ = fmt.Fprintf(a.stdout, "DevBoxOperation %s/%s succeeded: %s\n",
				op.Namespace, op.Name, op.Status.Message)
		} else {
			_, _ = fmt.Fprintf(a.stdout, "DevBoxOperation %s/%s succeeded\n", op.Namespace, op.Name)
		}
		return nil
	}
	_, _ = fmt.Fprintf(a.stdout, "DevBoxOperation %s/%s created (type=%s)\n",
		op.Namespace, op.Name, op.Spec.Type)
	return nil
}

func (a *app) waitForTypedOperation(
	ctx context.Context,
	cl ctrlclient.Client,
	key types.NamespacedName,
	timeout time.Duration,
) (*devpilotv1alpha1.DevBoxOperation, error) {
	return waitForTerminalPhase(ctx, a, cl, key, timeout, phaseWaitSpec[
		*devpilotv1alpha1.DevBoxOperation, *devpilotv1alpha1.DevBoxOperationList,
	]{
		displayKind:    kindDevBoxOperation,
		lowerKind:      "devboxoperation",
		succeededPhase: string(devpilotv1alpha1.OperationPhaseSucceeded),
		failedPhase:    string(devpilotv1alpha1.OperationPhaseFailed),
		defaultErrMsg:  "operation failed",
		newObj:         func() *devpilotv1alpha1.DevBoxOperation { return &devpilotv1alpha1.DevBoxOperation{} },
		newList:        func() *devpilotv1alpha1.DevBoxOperationList { return &devpilotv1alpha1.DevBoxOperationList{} },
		phaseAndMsg: func(cur *devpilotv1alpha1.DevBoxOperation) (string, string) {
			return string(cur.Status.Phase), cur.Status.Message
		},
	})
}

func validateConsistency(consistency string) error {
	switch devpilotv1alpha1.CommitConsistency(consistency) {
	case "",
		devpilotv1alpha1.ConsistencySync,
		devpilotv1alpha1.ConsistencyFreeze,
		devpilotv1alpha1.ConsistencyOfflineOnly:
		return nil
	default:
		return errUsage("invalid --consistency %q: must be Sync, Freeze, or OfflineOnly", consistency)
	}
}
