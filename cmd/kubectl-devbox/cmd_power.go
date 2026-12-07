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
	"time"

	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

func (a *app) cmdPower(ctx context.Context, opts globalOptions, args []string, start bool) error {
	cmdName := "stop"
	desired := devpilotv1alpha1.DesiredStateStopped
	targetPhase := devpilotv1alpha1.PhaseStopped
	defaultTimeout := 5 * time.Minute
	if start {
		cmdName = "start"
		desired = devpilotv1alpha1.DesiredStateRunning
		targetPhase = devpilotv1alpha1.PhaseRunning
		defaultTimeout = 10 * time.Minute
	}

	fs := a.newFlagSet(cmdName, cmdName+" <name> [flags]", &opts)
	var (
		wait    bool
		timeout time.Duration
	)
	fs.BoolVar(&wait, flagWait, false, fmt.Sprintf("Wait until DevBox reaches phase %s", targetPhase))
	fs.DurationVar(&timeout, flagTimeout, defaultTimeout, "Maximum time to wait when --wait is set")

	posArgs, dashArgs, err := parseSubcommandFlags(fs, args)
	if err != nil {
		return err
	}
	posArgs = append(posArgs, dashArgs...)
	if len(posArgs) != 1 {
		return errUsage("%s requires exactly one DevBox name", cmdName)
	}
	if err := validateOutputFormat(opts.output); err != nil {
		return err
	}
	if err := validateWaitTimeout(wait, timeout); err != nil {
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
	key := types.NamespacedName{Namespace: ns, Name: posArgs[0]}

	patchBytes := fmt.Appendf(nil, `{"spec":{"desiredState":%q}}`, desired)
	if err := cl.Patch(ctx, box, ctrlclient.RawPatch(types.MergePatchType, patchBytes)); err != nil {
		return fmt.Errorf("patch devbox %s/%s desiredState=%s: %w", ns, posArgs[0], desired, err)
	}

	if wait {
		box, err = a.waitForDevBoxPhase(ctx, cl, key, targetPhase, box.Generation, timeout)
		if err != nil {
			return err
		}
	}

	if opts.output == outputJSON || opts.output == outputYAML {
		return writeFormattedObject(a.stdout, opts.output, box)
	}
	if wait {
		_, _ = fmt.Fprintf(a.stdout, "DevBox %s/%s is %s\n", ns, box.Name, box.Status.Phase)
	} else {
		_, _ = fmt.Fprintf(a.stdout, "DevBox %s/%s desiredState set to %s\n", ns, box.Name, desired)
	}
	return nil
}

func (a *app) waitForDevBoxPhase(
	ctx context.Context,
	cl ctrlclient.Client,
	key types.NamespacedName,
	target devpilotv1alpha1.DevBoxPhase,
	minGeneration int64,
	timeout time.Duration,
) (*devpilotv1alpha1.DevBox, error) {
	var (
		lastProgress string
		lastPhase    string
	)
	return watchOrPoll(
		ctx, a, cl, key, timeout, "devbox",
		func() *devpilotv1alpha1.DevBox { return &devpilotv1alpha1.DevBox{} },
		func() *devpilotv1alpha1.DevBoxList { return &devpilotv1alpha1.DevBoxList{} },
		func(cur *devpilotv1alpha1.DevBox) (bool, error) {
			lastPhase = string(cur.Status.Phase)
			progress := lastPhase
			if cur.Status.StartingStep != "" {
				progress += " (" + string(cur.Status.StartingStep) + ")"
			}
			if progress != "" && progress != lastProgress {
				_, _ = fmt.Fprintf(a.stderr, "DevBox %s/%s: %s\n", key.Namespace, key.Name, progress)
				lastProgress = progress
			}

			generationSynced := minGeneration == 0 || cur.Status.ObservedGeneration >= minGeneration
			if !generationSynced {
				return false, nil
			}
			if cur.Status.Phase == target {
				return true, nil
			}
			if cur.Status.Phase == devpilotv1alpha1.PhaseFailed {
				msg := cur.Status.Message
				if msg == "" {
					msg = "unknown failure"
				}
				return false, fmt.Errorf("devbox %s/%s entered Failed phase: %s", key.Namespace, key.Name, msg)
			}
			return false, nil
		},
		func(waitErr error) error {
			return fmt.Errorf(
				"timed out waiting for devbox %s/%s to reach %s (last phase: %s): %w",
				key.Namespace, key.Name, target, dashIfEmpty(lastPhase), waitErr,
			)
		},
	)
}
