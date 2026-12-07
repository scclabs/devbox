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
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	clientscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/transport/spdy"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

// SharedPodExecutor reuses a single Kubernetes clientset and SPDY
// RoundTripper/Upgrader pair across all pods/exec operations (commit flush,
// idle checks, and runtime diagnostics) so thousands of concurrent execs never
// construct per-call TLS transports or leak file descriptors.
type SharedPodExecutor struct {
	Config *rest.Config

	once      sync.Once
	clientset kubernetes.Interface
	transport http.RoundTripper
	upgrader  spdy.Upgrader
	initErr   error
}

// NewSharedPodExecutor creates a SharedPodExecutor backed by config.
func NewSharedPodExecutor(config *rest.Config) *SharedPodExecutor {
	return &SharedPodExecutor{Config: config}
}

func (e *SharedPodExecutor) init() error {
	e.once.Do(func() {
		if e.Config == nil {
			e.initErr = errors.New("no rest config for pod exec")
			return
		}
		cs, err := kubernetes.NewForConfig(e.Config)
		if err != nil {
			e.initErr = fmt.Errorf("build the exec client: %w", err)
			return
		}
		tr, upgrader, err := spdy.RoundTripperFor(e.Config)
		if err != nil {
			e.initErr = fmt.Errorf("build the SPDY exec transport: %w", err)
			return
		}
		e.clientset = cs
		e.transport = tr
		e.upgrader = upgrader
	})
	return e.initErr
}

// Run executes argv inside the main container of a DevBox-managed pod using
// the shared SPDY transport and returns bounded stdout/stderr tails.
func (e *SharedPodExecutor) Run(
	ctx context.Context,
	pod *corev1.Pod,
	argv []string,
	timeout time.Duration,
	opName string,
) (stdout, stderr string, err error) {
	if e == nil || e.Config == nil {
		return "", "", fmt.Errorf("no rest config for %s exec", opName)
	}
	if pod == nil || pod.Labels[LabelManagedBy] != ValueManagedBy || pod.Labels[LabelDevBoxName] == "" {
		return "", "", fmt.Errorf("%w: refusing to exec %s on unmanaged pod", errResourceNotOwned, opName)
	}
	if err := e.init(); err != nil {
		return "", "", err
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	req := e.clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(pod.Name).
		Namespace(pod.Namespace).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: MainContainerName,
			Command:   argv,
			Stdin:     false,
			Stdout:    true,
			Stderr:    true,
		}, clientscheme.ParameterCodec)
	exec, err := remotecommand.NewSPDYExecutorForTransports(e.transport, e.upgrader, "POST", req.URL())
	if err != nil {
		return "", "", fmt.Errorf("open %s exec: %w", opName, err)
	}
	var outBuf, errBuf outputBuffer
	if err := exec.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdout: &outBuf,
		Stderr: &errBuf,
	}); err != nil {
		return outBuf.String(), errBuf.String(), fmt.Errorf("%s exec on pod %s: %w: %s", opName, pod.Name, err, errBuf.String())
	}
	return outBuf.String(), errBuf.String(), nil
}

// ExecFlusher invokes devbox-init inside the DevBox pod so dirty pages in the
// overlay upper layer reach the root disk before a CSI snapshot is taken.
// Overlay-NRI pods execute InitBinaryPath with --sync (unprivileged sync());
// legacy pre-NRI pods fall back to /proc/1/exe with --flush.
type ExecFlusher struct {
	// Config builds the fallback SharedPodExecutor when Executor is nil.
	Config *rest.Config
	// Executor is the shared SPDY pod executor injected by cmd/main.go.
	Executor *SharedPodExecutor
	// Timeout bounds the flush. A hung exec must not stall the commit forever.
	Timeout time.Duration

	fallbackOnce sync.Once
	fallbackExec *SharedPodExecutor
}

func (f *ExecFlusher) podExecutor() *SharedPodExecutor {
	if f.Executor != nil {
		return f.Executor
	}
	f.fallbackOnce.Do(func() {
		if f.Config != nil {
			f.fallbackExec = NewSharedPodExecutor(f.Config)
		}
	})
	return f.fallbackExec
}

// legacySelfExePath reaches PID 1 (devbox-init) on legacy pre-NRI pods whose
// /run/devbox mount was hidden behind .old_root after pivot_root.
const legacySelfExePath = "/proc/1/exe"

// podUsesOverlayNRI reports whether pod was assembled by host-side overlay-nri
// rather than a legacy pre-NRI pivot_root container.
func podUsesOverlayNRI(pod *corev1.Pod) bool {
	return pod != nil && pod.Annotations[devpilotv1alpha1.AnnotationOverlayMount] != ""
}

// devboxExecBinary returns the devbox-init path invoked over pods/exec.
// Unprivileged overlay-nri pods drop CAP_SYS_PTRACE, so runc exec cannot stat
// /proc/1/exe, whereas InitBinaryPath (/run/devbox/devbox-init) lives in the
// merged rootfs and is hardened to 0:0 0755. Legacy pre-NRI pods without the
// overlay-nri annotation fall back to legacySelfExePath.
func devboxExecBinary(pod *corev1.Pod) string {
	if podUsesOverlayNRI(pod) {
		return InitBinaryPath
	}
	return legacySelfExePath
}

// flushCommand is the argv handed to the DevBox container.
// Pods assembled by overlay-nri invoke InitBinaryPath with --sync (unprivileged
// syncfs); pre-existing v0.7.x pods created before rolling upgrade have no
// overlay-nri annotation and continue using legacySelfExePath with --flush so
// their .meta/opaque-dirs.json is refreshed too.
func flushCommand(pod *corev1.Pod) []string {
	if podUsesOverlayNRI(pod) {
		return []string{InitBinaryPath, "--sync"}
	}
	return []string{legacySelfExePath, "--flush"}
}

// Flush runs the sync/flush helper in the main container of the pod. Anything
// other than a zero exit is reported so the commit fails instead of
// snapshotting a disk with unpublished writes.
func (f *ExecFlusher) Flush(ctx context.Context, pod *corev1.Pod) error {
	if f == nil {
		return errors.New("no rest config for the flush exec")
	}
	timeout := f.Timeout
	if timeout <= 0 {
		timeout = defaultFlushTimeout
	}
	_, _, err := f.podExecutor().Run(ctx, pod, flushCommand(pod), timeout, "flush")
	return err
}

// defaultFlushTimeout is generous against a large page cache but short enough
// that a broken helper does not look like a hung commit.
const defaultFlushTimeout = 60 * time.Second

// outputBuffer keeps the tail of the helper's output for the error message.
type outputBuffer struct {
	mu   sync.Mutex
	data []byte
}

func (b *outputBuffer) Write(p []byte) (int, error) {
	const limit = 2048
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) >= limit {
		b.data = append(b.data[:0], p[len(p)-limit:]...)
		return len(p), nil
	}
	if len(b.data)+len(p) > limit {
		keep := limit - len(p)
		copy(b.data, b.data[len(b.data)-keep:])
		b.data = b.data[:keep]
	}
	b.data = append(b.data, p...)
	return len(p), nil
}

func (b *outputBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data)
}
