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
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	clientscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

// ExecFlusher invokes devbox-init inside the DevBox pod so dirty pages in the
// overlay upper layer reach the root disk before a CSI snapshot is taken.
// Overlay-NRI pods execute InitBinaryPath with --sync (unprivileged sync());
// legacy pre-NRI pods fall back to /proc/1/exe with --flush.
type ExecFlusher struct {
	// Config builds the exec clients. Nil means rest.InClusterConfig is used
	// through a client built per cluster; the manager config is preferred.
	Config *rest.Config
	// Timeout bounds the flush. A hung exec must not stall the commit forever.
	Timeout time.Duration

	clients execClientCache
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
	if f == nil || f.Config == nil {
		return errors.New("no rest config for the flush exec")
	}
	if pod == nil || pod.Labels[LabelManagedBy] != ValueManagedBy || pod.Labels[LabelDevBoxName] == "" {
		return fmt.Errorf("%w: refusing to exec flush on unmanaged pod", errResourceNotOwned)
	}
	timeout := f.Timeout
	if timeout <= 0 {
		timeout = defaultFlushTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	exec, err := f.clients.executor(f.Config, pod, flushCommand(pod), false)
	if err != nil {
		return fmt.Errorf("open the flush exec: %w", err)
	}
	var stderr outputBuffer
	if err := exec.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdout: &stderr,
		Stderr: &stderr,
	}); err != nil {
		return fmt.Errorf("flush exec on pod %s: %w: %s", pod.Name, err, stderr.String())
	}
	return nil
}

type execClientCache struct {
	once   sync.Once
	client kubernetes.Interface
	err    error
}

func (e *execClientCache) executor(config *rest.Config, pod *corev1.Pod, argv []string, stdin bool) (remotecommand.Executor, error) {
	e.once.Do(func() {
		e.client, e.err = kubernetes.NewForConfig(config)
	})
	if e.err != nil {
		return nil, fmt.Errorf("build the exec client: %w", e.err)
	}
	return podExecutorWithClient(e.client, config, pod, argv, stdin)
}

func podExecutorWithClient(clientset kubernetes.Interface, config *rest.Config, pod *corev1.Pod, argv []string, stdin bool) (remotecommand.Executor, error) {
	req := clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(pod.Name).
		Namespace(pod.Namespace).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: MainContainerName,
			Command:   argv,
			Stdin:     stdin,
			Stdout:    true,
			Stderr:    true,
		}, clientscheme.ParameterCodec)
	return remotecommand.NewSPDYExecutor(config, "POST", req.URL())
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
	b.data = append(b.data, p...)
	if len(b.data) > limit {
		b.data = b.data[len(b.data)-limit:]
	}
	return len(p), nil
}

func (b *outputBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data)
}
