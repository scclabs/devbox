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
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	// Enable exec, OIDC, and cloud auth plugins from kubeconfig.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/clientcmd"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	maxWatchReconnectErrors   = 3
	minHealthyWatchDuration   = time.Second
	watchReconnectBaseBackoff = 250 * time.Millisecond
	maxLockedBufferBytes      = 64 * 1024
)

var cliScheme = sync.OnceValue(func() *runtime.Scheme {
	sch := runtime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(sch))
	utilruntime.Must(devpilotv1alpha1.AddToScheme(sch))
	return sch
})

func loadKubeClient(opts globalOptions) (ctrlclient.Client, string, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	if opts.kubeconfig != "" {
		loadingRules.ExplicitPath = opts.kubeconfig
	}
	overrides := &clientcmd.ConfigOverrides{}
	if opts.context != "" {
		overrides.CurrentContext = opts.context
	}
	if opts.namespace != "" {
		overrides.Context.Namespace = opts.namespace
	}
	clientCfg := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, overrides)

	restCfg, err := clientCfg.ClientConfig()
	if err != nil {
		return nil, "", fmt.Errorf("load kubeconfig: %w", err)
	}
	ns := opts.namespace
	if ns == "" {
		resolved, _, nsErr := clientCfg.Namespace()
		if nsErr != nil || resolved == "" {
			ns = defaultNamespace
		} else {
			ns = resolved
		}
	}

	cl, err := ctrlclient.NewWithWatch(restCfg, ctrlclient.Options{Scheme: cliScheme()})
	if err != nil {
		return nil, "", fmt.Errorf("create kubernetes client: %w", err)
	}
	return cl, ns, nil
}

func buildKubectlBaseArgs(opts globalOptions, namespace string) []string {
	args := make([]string, 0, 3)
	if opts.kubeconfig != "" {
		args = append(args, "--kubeconfig="+opts.kubeconfig)
	}
	if opts.context != "" {
		args = append(args, "--context="+opts.context)
	}
	if namespace != "" {
		args = append(args, "--namespace="+namespace)
	}
	return args
}

// makeObjectName produces a valid DNS-1123 label name bounded to 63 chars:
// <truncated-devbox>-<kind>-<random-hex>.
func makeObjectName(devboxName, kind string) string {
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	suffix := hex.EncodeToString(buf[:])
	return formatObjectName(devboxName, kind, suffix)
}

func formatObjectName(devboxName, kind, suffix string) string {
	tail := "-" + kind + "-" + suffix
	maxPrefix := 63 - len(tail)
	raw := strings.ToLower(devboxName)
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	prefix := strings.Trim(b.String(), "-")
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
	}
	if prefix == "" {
		prefix = "devbox"
	}
	return prefix + tail
}

type osCommandRunner struct{}

func (osCommandRunner) RunInteractive(
	ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer,
) error {
	binPath, err := exec.LookPath(name)
	if err != nil {
		return fmt.Errorf("%s not found in PATH: %w", name, err)
	}
	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s exited with error: %w", name, err)
	}
	return nil
}

func (osCommandRunner) StartBackground(
	ctx context.Context, name string, args []string, stdout, stderr io.Writer,
) (backgroundProcess, error) {
	binPath, err := exec.LookPath(name)
	if err != nil {
		return nil, fmt.Errorf("%s not found in PATH: %w", name, err)
	}
	childCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(childCtx, binPath, args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	return &osBackgroundProcess{cmd: cmd, cancel: cancel}, nil
}

type osBackgroundProcess struct {
	cmd    *exec.Cmd
	cancel context.CancelFunc
}

func (p *osBackgroundProcess) Wait() error {
	return p.cmd.Wait()
}

func (p *osBackgroundProcess) Stop() error {
	p.cancel()
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Signal(os.Interrupt)
	}
	return nil
}

func getDevBox(
	ctx context.Context, cl ctrlclient.Client, namespace, name string,
) (*devpilotv1alpha1.DevBox, error) {
	box := &devpilotv1alpha1.DevBox{}
	key := types.NamespacedName{Namespace: namespace, Name: name}
	if err := cl.Get(ctx, key, box); err != nil {
		return nil, fmt.Errorf("get devbox %s/%s: %w", namespace, name, err)
	}
	return box, nil
}

type watchOutcome[T ctrlclient.Object] struct {
	obj      T
	done     bool
	resetRV  bool
	hadEvent bool
	fallback bool
}

// watchOrPoll waits for a single namespaced object to satisfy eval, preferring
// a Kubernetes Watch stream and falling back gracefully to polling when the
// client does not support Watch or Watch returns an error.
func watchOrPoll[T ctrlclient.Object, L ctrlclient.ObjectList](
	ctx context.Context,
	a *app,
	cl ctrlclient.Client,
	key types.NamespacedName,
	timeout time.Duration,
	kind string,
	newObj func() T,
	newList func() L,
	eval func(cur T) (bool, error),
	onTimeout func(err error) error,
) (T, error) {
	var zero T
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fetchAndEval := func(c context.Context) (T, bool, error) {
		cur := newObj()
		if err := cl.Get(c, key, cur); err != nil {
			if waitCtx.Err() != nil {
				return zero, false, onTimeout(waitCtx.Err())
			}
			return zero, false, fmt.Errorf("get %s %s/%s: %w", kind, key.Namespace, key.Name, err)
		}
		done, err := eval(cur)
		return cur, done, err
	}

	cur, done, err := fetchAndEval(waitCtx)
	if err != nil {
		return zero, err
	}
	if done {
		return cur, nil
	}

	wc, ok := cl.(ctrlclient.WithWatch)
	if !ok {
		return pollUntilDone(waitCtx, a.getPollInterval(), fetchAndEval, onTimeout)
	}

	rv := cur.GetResourceVersion()
	needRefresh := false
	consecutiveErrors := 0

	for {
		if waitCtx.Err() != nil {
			return zero, onTimeout(waitCtx.Err())
		}
		justRefreshed := false
		if needRefresh {
			cur, done, err = fetchAndEval(waitCtx)
			if err != nil {
				return zero, err
			}
			if done {
				return cur, nil
			}
			rv = cur.GetResourceVersion()
			needRefresh = false
			justRefreshed = true
		}

		watchOpts := []ctrlclient.ListOption{
			ctrlclient.InNamespace(key.Namespace),
			ctrlclient.MatchingFields{"metadata.name": key.Name},
			&ctrlclient.ListOptions{
				Raw: &metav1.ListOptions{
					ResourceVersion:     rv,
					AllowWatchBookmarks: true,
				},
			},
		}
		w, watchErr := wc.Watch(waitCtx, newList(), watchOpts...)
		if watchErr != nil {
			if waitCtx.Err() != nil {
				return zero, onTimeout(waitCtx.Err())
			}
			return pollUntilDone(waitCtx, a.getPollInterval(), fetchAndEval, onTimeout)
		}

		watchStart := a.getNow()
		skipPostWatchGet := justRefreshed && rv != ""
		outcome, err := consumeWatch(waitCtx, w, key, kind, &rv, skipPostWatchGet, fetchAndEval, eval, onTimeout)
		if err != nil {
			return zero, err
		}
		if outcome.done {
			return outcome.obj, nil
		}
		if outcome.fallback {
			return pollUntilDone(waitCtx, a.getPollInterval(), fetchAndEval, onTimeout)
		}
		if outcome.resetRV {
			rv = ""
			needRefresh = true
		}
		if outcome.hadEvent || a.getNow().Sub(watchStart) >= minHealthyWatchDuration {
			consecutiveErrors = 0
			continue
		}
		consecutiveErrors++
		if consecutiveErrors >= maxWatchReconnectErrors {
			return pollUntilDone(waitCtx, a.getPollInterval(), fetchAndEval, onTimeout)
		}
		backoff := min(a.getPollInterval(), watchReconnectBaseBackoff<<uint(consecutiveErrors-1))
		if err := sleepContext(waitCtx, backoff); err != nil {
			return zero, onTimeout(err)
		}
	}
}

func consumeWatch[T ctrlclient.Object](
	waitCtx context.Context,
	w watch.Interface,
	key types.NamespacedName,
	kind string,
	rv *string,
	skipPostWatchGet bool,
	fetchAndEval func(context.Context) (T, bool, error),
	eval func(T) (bool, error),
	onTimeout func(error) error,
) (watchOutcome[T], error) {
	defer w.Stop()

	if !skipPostWatchGet {
		// Post-watch Get closes any race window between the initial Get (or
		// reconnect) and the watch subscription becoming active.
		cur, done, err := fetchAndEval(waitCtx)
		if err != nil {
			return watchOutcome[T]{}, err
		}
		if done {
			return watchOutcome[T]{obj: cur, done: true}, nil
		}
		if newRV := cur.GetResourceVersion(); isNewerResourceVersion(newRV, *rv) {
			*rv = newRV
		}
	}

	var hadEvent bool
	for {
		select {
		case <-waitCtx.Done():
			return watchOutcome[T]{}, onTimeout(waitCtx.Err())
		case ev, open := <-w.ResultChan():
			if !open {
				return watchOutcome[T]{hadEvent: hadEvent}, nil
			}
			switch ev.Type {
			case watch.Added, watch.Modified:
				obj, ok := ev.Object.(T)
				if !ok || obj.GetName() != key.Name || obj.GetNamespace() != key.Namespace {
					continue
				}
				if newRV := obj.GetResourceVersion(); isNewerResourceVersion(newRV, *rv) {
					*rv = newRV
					hadEvent = true
				}
				done, err := eval(obj)
				if err != nil {
					return watchOutcome[T]{}, err
				}
				if done {
					return watchOutcome[T]{obj: obj, done: true}, nil
				}
			case watch.Deleted:
				if obj, ok := ev.Object.(T); ok &&
					(obj.GetName() != key.Name || obj.GetNamespace() != key.Namespace) {
					continue
				}
				return watchOutcome[T]{}, fmt.Errorf("%s %s/%s was deleted while waiting", kind, key.Namespace, key.Name)
			case watch.Bookmark:
				if obj, ok := ev.Object.(ctrlclient.Object); ok {
					if newRV := obj.GetResourceVersion(); isNewerResourceVersion(newRV, *rv) {
						*rv = newRV
					}
				}
			case watch.Error:
				if isWatchForbiddenOrUnsupported(ev.Object) {
					return watchOutcome[T]{fallback: true}, nil
				}
				return watchOutcome[T]{resetRV: true, hadEvent: hadEvent}, nil
			}
		}
	}
}

func isNewerResourceVersion(candidate, current string) bool {
	if candidate == "" || candidate == current {
		return false
	}
	if current == "" {
		return true
	}
	candNum, err1 := strconv.ParseUint(candidate, 10, 64)
	curNum, err2 := strconv.ParseUint(current, 10, 64)
	if err1 == nil && err2 == nil {
		return candNum > curNum
	}
	return true
}

func isWatchForbiddenOrUnsupported(obj runtime.Object) bool {
	if obj == nil {
		return false
	}
	err := apierrors.FromObject(obj)
	return apierrors.IsForbidden(err) || apierrors.IsMethodNotSupported(err)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func pollUntilDone[T ctrlclient.Object](
	ctx context.Context,
	interval time.Duration,
	fetchAndEval func(pollCtx context.Context) (T, bool, error),
	onTimeout func(err error) error,
) (T, error) {
	var zero T
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		cur, done, err := fetchAndEval(ctx)
		if err != nil {
			return zero, err
		}
		if done {
			return cur, nil
		}
		select {
		case <-ctx.Done():
			return zero, onTimeout(ctx.Err())
		case <-ticker.C:
		}
	}
}

type phaseWaitSpec[T ctrlclient.Object, L ctrlclient.ObjectList] struct {
	displayKind    string
	lowerKind      string
	succeededPhase string
	failedPhase    string
	defaultErrMsg  string
	newObj         func() T
	newList        func() L
	phaseAndMsg    func(T) (string, string)
}

func waitForTerminalPhase[T ctrlclient.Object, L ctrlclient.ObjectList](
	ctx context.Context,
	a *app,
	cl ctrlclient.Client,
	key types.NamespacedName,
	timeout time.Duration,
	spec phaseWaitSpec[T, L],
) (T, error) {
	var lastPhase string
	return watchOrPoll(
		ctx, a, cl, key, timeout, spec.lowerKind,
		spec.newObj, spec.newList,
		func(cur T) (bool, error) {
			phase, msg := spec.phaseAndMsg(cur)
			if phase != "" && phase != lastPhase {
				_, _ = fmt.Fprintf(a.stderr, "%s %s/%s: %s\n", spec.displayKind, key.Namespace, key.Name, phase)
				lastPhase = phase
			}
			switch phase {
			case spec.succeededPhase:
				return true, nil
			case spec.failedPhase:
				if msg == "" {
					msg = spec.defaultErrMsg
				}
				return false, fmt.Errorf("%s %s/%s failed: %s", spec.lowerKind, key.Namespace, key.Name, msg)
			default:
				return false, nil
			}
		},
		func(waitErr error) error {
			return fmt.Errorf(
				"timed out waiting for %s %s/%s (last phase: %s): %w",
				spec.lowerKind, key.Namespace, key.Name, dashIfEmpty(lastPhase), waitErr,
			)
		},
	)
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := maxLockedBufferBytes - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitForTCPReady(
	ctx context.Context, addr string, exited <-chan struct{}, getErr func() error,
) error {
	deadlineCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	dialer := &net.Dialer{Timeout: 250 * time.Millisecond}
	for {
		conn, err := dialer.DialContext(deadlineCtx, "tcp", addr)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		select {
		case <-exited:
			if exitErr := getErr(); exitErr != nil {
				return fmt.Errorf("port-forward exited before becoming ready: %w", exitErr)
			}
			return errors.New("port-forward exited unexpectedly before becoming ready")
		case <-deadlineCtx.Done():
			return fmt.Errorf("timed out waiting for port-forward on %s: %w", addr, deadlineCtx.Err())
		case <-ticker.C:
		}
	}
}
