//go:build linux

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

package initroot

import (
	"bytes"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPrepareCommandWaitRejectsNonFileStdioAndReapsPipes(t *testing.T) {
	if _, err := PrepareCommandWait(nil, func() error { return nil }); err == nil {
		t.Fatal("expected PrepareCommandWait(nil) to fail")
	}

	startCalled := false
	bufCmd := exec.Command(testTrueBin)
	bufCmd.Stdout = &bytes.Buffer{}
	if _, err := PrepareCommandWait(bufCmd, func() error {
		startCalled = true
		return bufCmd.Start()
	}); err == nil {
		t.Fatal("expected PrepareCommandWait with non-*os.File Stdout to fail")
	}
	if startCalled {
		t.Fatal("start callback must not run when stdio validation fails")
	}

	// Explicit os.Pipe() with *os.File child end captures full output and exit status.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(testShellBin, "-c", "printf 'reaped-ok'; exit 9")
	cmd.Stdout = w
	waitFn, err := PrepareCommandWait(cmd, cmd.Start)
	_ = w.Close()
	if err != nil {
		_ = r.Close()
		t.Fatalf("PrepareCommandWait: %v", err)
	}
	out, readErr := io.ReadAll(r)
	_ = r.Close()
	if readErr != nil {
		t.Fatalf("read stdout pipe: %v", readErr)
	}
	if string(out) != "reaped-ok" {
		t.Fatalf("stdout = %q, want reaped-ok", string(out))
	}
	waitErr := waitFn()
	statusErr, ok := errors.AsType[interface {
		error
		ExitStatus() int
	}](waitErr)
	if !ok || statusErr.ExitStatus() != 9 {
		t.Fatalf("waitFn() = %v, want exit status 9", waitErr)
	}
	if !strings.Contains(waitErr.Error(), "exit status 9") {
		t.Fatalf("waitErr.Error() = %q, want exit status 9", waitErr.Error())
	}
}

func TestReapOnceAllReturnsOnECHILDWithoutSpinning(t *testing.T) {
	origWait4 := wait4Fn
	t.Cleanup(func() { wait4Fn = origWait4 })

	ch := make(chan unix.WaitStatus, 1)
	reapMu.Lock()
	reapWaiters[4242] = ch
	reapMu.Unlock()
	t.Cleanup(func() {
		reapMu.Lock()
		delete(reapWaiters, 4242)
		reapMu.Unlock()
	})

	calls := 0
	wait4Fn = func(pid int, wstatus *unix.WaitStatus, options int, rusage *unix.Rusage) (int, error) {
		calls++
		switch calls {
		case 1:
			return 0, unix.EINTR
		case 2:
			*wstatus = unix.WaitStatus(7 << 8)
			return 4242, nil
		case 3:
			return -1, unix.ECHILD
		default:
			t.Fatalf("reapOnceAll spun past ECHILD on call %d", calls)
			return 0, unix.ECHILD
		}
	}

	if reaped := reapOnceAll(); !reaped {
		t.Fatal("reapOnceAll() = false, want true")
	}
	if calls != 3 {
		t.Fatalf("wait4 calls = %d, want 3 (EINTR -> reaped pid -> ECHILD exit)", calls)
	}
	select {
	case ws := <-ch:
		if ws.ExitStatus() != 7 {
			t.Fatalf("delivered exit status = %d, want 7", ws.ExitStatus())
		}
	default:
		t.Fatal("expected reaped status to be delivered to waiter channel")
	}

	// Pure ECHILD with no children returns false in a single call.
	calls = 0
	wait4Fn = func(int, *unix.WaitStatus, int, *unix.Rusage) (int, error) {
		calls++
		return -1, unix.ECHILD
	}
	if reaped := reapOnceAll(); reaped {
		t.Fatal("reapOnceAll(ECHILD) = true, want false")
	}
	if calls != 1 {
		t.Fatalf("wait4 calls on ECHILD = %d, want 1", calls)
	}
}

func TestBuildCredentialNonRootFallbackGIDIsUID(t *testing.T) {
	unknownUID := int64(999993)
	cred, err := buildCredential(&unknownUID, nil, nil)
	if err != nil {
		t.Fatalf("buildCredential(non-root, nil group): %v", err)
	}
	if cred == nil {
		t.Fatal("expected non-nil credential for unknown non-root UID")
	}
	if cred.Uid != uint32(unknownUID) || cred.Gid != uint32(unknownUID) {
		t.Fatalf("cred = {Uid:%d Gid:%d}, want both %d (never root GID 0)", cred.Uid, cred.Gid, unknownUID)
	}

	// Explicit runAsGroup=0 must still be honored.
	zeroGID := int64(0)
	credExplicit, err := buildCredential(&unknownUID, &zeroGID, nil)
	if err != nil {
		t.Fatalf("buildCredential(explicit group 0): %v", err)
	}
	if credExplicit == nil || credExplicit.Gid != 0 {
		t.Fatalf("explicit runAsGroup=0 cred = %+v, want Gid=0", credExplicit)
	}
}

func stubLinuxProcCreds(t *testing.T, euid, egid int, groups []int) {
	t.Helper()
	origEUID := currentEUID
	origEGID := currentEGID
	origGroups := currentGroups
	origLookup := lookupUserID
	origAllPrctl := allThreadsPrctlNoNewPrivsFn
	origThreadPrctl := threadPrctlNoNewPrivsFn
	origAllFlag := noNewPrivsAllThreads.Load()
	t.Cleanup(func() {
		currentEUID = origEUID
		currentEGID = origEGID
		currentGroups = origGroups
		lookupUserID = origLookup
		allThreadsPrctlNoNewPrivsFn = origAllPrctl
		threadPrctlNoNewPrivsFn = origThreadPrctl
		noNewPrivsAllThreads.Store(origAllFlag)
	})
	currentEUID = func() int { return euid }
	currentEGID = func() int { return egid }
	currentGroups = func() ([]int, error) { return groups, nil }
	lookupUserID = func(string) (*user.User, error) { return nil, errors.New("not found") }
	noNewPrivsAllThreads.Store(false)
}

func TestBuildCredentialIdentityMatchFastPathAndPrimaryGID(t *testing.T) {
	// Root matching 0:0 [0] skips Credential (avoids failing setgroups when caps dropped).
	stubLinuxProcCreds(t, 0, 0, []int{0})
	cred, err := buildCredential(new(int64(0)), new(int64(0)), nil)
	if err != nil || cred != nil {
		t.Fatalf("buildCredential(matching root 0:0) = (%+v, %v), want (nil, nil)", cred, err)
	}

	// Root carrying extra group 50 with target [] MUST return Credential to drop group 50.
	stubLinuxProcCreds(t, 0, 0, []int{0, 50})
	cred, err = buildCredential(new(int64(0)), new(int64(0)), nil)
	if err != nil || cred == nil {
		t.Fatalf("buildCredential(root drop extra group 50) = (%+v, %v), want non-nil Credential", cred, err)
	}

	// Non-root 1000:1000 listing primary GID 1000 in supplementalGroups skips Credential even if getgroups omits 1000.
	stubLinuxProcCreds(t, 1000, 1000, []int{100})
	cred, err = buildCredential(new(int64(1000)), new(int64(1000)), []int64{1000, 100})
	if err != nil || cred != nil {
		t.Fatalf("buildCredential(non-root with primary GID in groups) = (%+v, %v), want (nil, nil)", cred, err)
	}

	// Non-root with missing supplemental group 200 still builds Credential.
	cred, err = buildCredential(new(int64(1000)), new(int64(1000)), []int64{1000, 200})
	if err != nil || cred == nil {
		t.Fatalf("buildCredential(non-root missing group 200) = (%+v, %v), want non-nil Credential", cred, err)
	}
}

func TestApplyNoNewPrivsAndCgoENOTSUPThreadFallback(t *testing.T) {
	// 1. Non-root EUID applies PR_SET_NO_NEW_PRIVS even when runAsUser is nil.
	stubLinuxProcCreds(t, 1000, 1000, []int{1000})
	var allCalls, threadCalls int
	allThreadsPrctlNoNewPrivsFn = func() error { allCalls++; return nil }
	threadPrctlNoNewPrivsFn = func() error { threadCalls++; return nil }

	if err := applyNoNewPrivs(nil); err != nil {
		t.Fatalf("applyNoNewPrivs(non-root euid, nil runAsUser): %v", err)
	}
	if allCalls != 1 || threadCalls != 0 || !noNewPrivsAllThreads.Load() {
		t.Fatalf("non-root applyNoNewPrivs: all=%d thread=%d flag=%v", allCalls, threadCalls, noNewPrivsAllThreads.Load())
	}

	// Once process-wide flag succeeded, withThreadNoNewPrivs skips redundant per-thread prctl.
	if err := withThreadNoNewPrivs(nil, func() error { return nil }); err != nil {
		t.Fatalf("withThreadNoNewPrivs after all-threads success: %v", err)
	}
	if threadCalls != 0 {
		t.Fatalf("redundant thread prctl called %d times after all-threads success", threadCalls)
	}

	// 2. Under cgo ENOTSUP fallback, applyNoNewPrivs falls back to thread prctl AND
	// leaves noNewPrivsAllThreads=false so every non-root child launch locks OS thread + prctl.
	stubLinuxProcCreds(t, 0, 0, []int{0})
	allCalls, threadCalls = 0, 0
	allThreadsPrctlNoNewPrivsFn = func() error { allCalls++; return syscall.ENOTSUP }
	threadPrctlNoNewPrivsFn = func() error { threadCalls++; return nil }

	uid1000 := int64(1000)
	if err := applyNoNewPrivs(&uid1000); err != nil {
		t.Fatalf("applyNoNewPrivs(ENOTSUP fallback): %v", err)
	}
	if allCalls != 1 || threadCalls != 1 || noNewPrivsAllThreads.Load() {
		t.Fatalf("ENOTSUP fallback: all=%d thread=%d flag=%v", allCalls, threadCalls, noNewPrivsAllThreads.Load())
	}

	launched := false
	if err := withThreadNoNewPrivs(&uid1000, func() error {
		if threadCalls != 2 {
			t.Fatalf("child launch ran before per-thread prctl (threadCalls=%d)", threadCalls)
		}
		launched = true
		return nil
	}); err != nil || !launched {
		t.Fatalf("withThreadNoNewPrivs(ENOTSUP) = (%v, launched=%v)", err, launched)
	}

	// 3. Root EUID with nil/0 runAsUser does not set PR_SET_NO_NEW_PRIVS.
	allCalls, threadCalls = 0, 0
	if err := applyNoNewPrivs(nil); err != nil {
		t.Fatalf("applyNoNewPrivs(root->root): %v", err)
	}
	if allCalls != 0 || threadCalls != 0 {
		t.Fatalf("root->root unexpectedly called prctl: all=%d thread=%d", allCalls, threadCalls)
	}
}

func TestVerifyOverlayRootUnescapesSpacesAndCleansPath(t *testing.T) {
	dir := t.TempDir()
	mountInfo := filepath.Join(dir, "mountinfo")
	lines := strings.Join([]string{
		"22 1 0:22 / / rw,relatime - overlay overlay rw",
		`901 22 253:1 / /mnt/my\040rootdisk/ rw,relatime - ext4 /dev/rbd0 rw`,
	}, "\n") + "\n"
	if err := os.WriteFile(mountInfo, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyOverlayRootFromMountInfo("/mnt/my rootdisk", mountInfo); err == nil {
		t.Fatal("verifyOverlayRootFromMountInfo missed escaped \\040 uncleaned mount path")
	}
	if err := verifyOverlayRootFromMountInfo("/mnt/other-rootdisk", mountInfo); err != nil {
		t.Fatalf("verifyOverlayRootFromMountInfo(unrelated) = %v, want nil", err)
	}
}

func TestComputeDiskUsageNoOverflowAbove184PiB(t *testing.T) {
	// 300 PiB total, 200 PiB used (> 184 PiB where used*100 overflows uint64).
	const (
		bsize       = uint64(4096)
		pibInBlocks = (1 << 50) / bsize
	)
	totalBlocks := 300 * pibInBlocks
	availBlocks := 100 * pibInBlocks
	used, total, pct := computeDiskUsage(totalBlocks, availBlocks, bsize)
	if total != totalBlocks*bsize || used != 200*pibInBlocks*bsize {
		t.Fatalf("computeDiskUsage(300PiB) used=%d total=%d", used, total)
	}
	if pct != 66 {
		t.Fatalf("computeDiskUsage(200PiB/300PiB) percent = %d, want 66 (no uint64 overflow)", pct)
	}

	// Exact full disk returns 100%.
	_, _, fullPct := computeDiskUsage(totalBlocks, 0, bsize)
	if fullPct != 100 {
		t.Fatalf("computeDiskUsage(full) percent = %d, want 100", fullPct)
	}

	// Huge block count saturating bytes still computes accurate percentage.
	_, satTotal, satPct := computeDiskUsage(math.MaxUint64, math.MaxUint64/4, bsize)
	if satTotal != math.MaxUint64 || satPct != 75 {
		t.Fatalf("computeDiskUsage(saturated) total=%d pct=%d, want (MaxUint64, 75)", satTotal, satPct)
	}
}

func TestReapOnceAllIgnoresStoppedTraceeWithoutClosingWaiter(t *testing.T) {
	origWait4 := wait4Fn
	t.Cleanup(func() { wait4Fn = origWait4 })

	const tracedPID = 9898
	ch := make(chan unix.WaitStatus, 1)
	reapMu.Lock()
	reapWaiters[tracedPID] = ch
	reapMu.Unlock()
	t.Cleanup(func() {
		reapMu.Lock()
		delete(reapWaiters, tracedPID)
		reapMu.Unlock()
	})

	calls := 0
	wait4Fn = func(_ int, wstatus *unix.WaitStatus, _ int, _ *unix.Rusage) (int, error) {
		calls++
		if calls == 1 {
			// WSTOPPED status: low byte 0x7f (e.g. SIGTRAP << 8 | 0x7f).
			*wstatus = unix.WaitStatus((int(unix.SIGTRAP) << 8) | 0x7f)
			return tracedPID, nil
		}
		return -1, unix.ECHILD
	}

	if reaped := reapOnceAll(); reaped {
		t.Fatal("reapOnceAll() = true on non-terminal WSTOPPED status, want false")
	}
	select {
	case ws := <-ch:
		t.Fatalf("waiter channel prematurely received non-terminal WSTOPPED status: %v", ws)
	default:
	}
}
