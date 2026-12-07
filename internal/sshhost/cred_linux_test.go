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

package sshhost

import (
	"errors"
	"math"
	"os/user"
	"testing"
)

func stubLinuxCredFns(t *testing.T, euid, egid int, groups []int) {
	t.Helper()
	origEUID := credGeteuid
	origEGID := credGetegid
	origGroups := credGetgroups
	origLookup := credLookupID
	origLchown := credLchown
	origPrctl := credPrctlNoNewPrivs
	t.Cleanup(func() {
		credGeteuid = origEUID
		credGetegid = origEGID
		credGetgroups = origGroups
		credLookupID = origLookup
		credLchown = origLchown
		credPrctlNoNewPrivs = origPrctl
	})
	credGeteuid = func() int { return euid }
	credGetegid = func() int { return egid }
	credGetgroups = func() ([]int, error) { return groups, nil }
	credLookupID = func(string) (*user.User, error) { return nil, errors.New("not found") }
}

func TestBuildCredentialNonRootFallbackGIDIsUID(t *testing.T) {
	stubLinuxCredFns(t, 0, 0, []int{0})

	uid := int64(999994)
	cred, err := buildCredential(&uid, nil, nil)
	if err != nil {
		t.Fatalf("buildCredential: %v", err)
	}
	if cred == nil || cred.Uid != 999994 || cred.Gid != 999994 {
		t.Fatalf("cred = %+v, want Uid=999994 Gid=999994 (never Gid=0)", cred)
	}

	// Explicit runAsGroup=0 must still be respected.
	zeroGID := int64(0)
	credZero, err := buildCredential(&uid, &zeroGID, nil)
	if err != nil {
		t.Fatalf("buildCredential(explicit gid 0): %v", err)
	}
	if credZero == nil || credZero.Gid != 0 {
		t.Fatalf("explicit gid 0 cred = %+v, want Gid=0", credZero)
	}
}

func TestNeedsCredentialDropOnlyWhenIdentityDiffers(t *testing.T) {
	stubLinuxCredFns(t, 0, 0, []int{0})

	// Matching root identity needs no SFTP subprocess fork.
	if needsCredentialDrop(Config{RunAsUser: new(int64(0)), RunAsGroup: new(int64(0))}) {
		t.Fatal("needsCredentialDrop(0:0 matching root) = true, want false")
	}
	if needsCredentialDrop(Config{RunAsUser: new(int64(0))}) {
		t.Fatal("needsCredentialDrop(uid=0 matching root) = true, want false")
	}

	// Differing UID, GID, or supplemental groups MUST fork.
	if !needsCredentialDrop(Config{RunAsUser: new(int64(1000))}) {
		t.Fatal("needsCredentialDrop(uid=1000 from root) = false, want true")
	}
	if !needsCredentialDrop(Config{RunAsUser: new(int64(0)), RunAsGroup: new(int64(100))}) {
		t.Fatal("needsCredentialDrop(gid=100 from root) = false, want true")
	}
	if !needsCredentialDrop(Config{RunAsUser: new(int64(0)), SupplementalGroups: []int64{100}}) {
		t.Fatal("needsCredentialDrop(extra group 100) = false, want true")
	}

	// Root carrying extra supplemental group 50 with target [] must fork to drop it.
	stubLinuxCredFns(t, 0, 0, []int{0, 50})
	if !needsCredentialDrop(Config{RunAsUser: new(int64(0))}) {
		t.Fatal("needsCredentialDrop(drop extra group 50) = false, want true")
	}

	// Non-root already running as 1000:1000 with group 100 needs no fork.
	stubLinuxCredFns(t, 1000, 1000, []int{100})
	if needsCredentialDrop(Config{
		RunAsUser:          new(int64(1000)),
		RunAsGroup:         new(int64(1000)),
		SupplementalGroups: []int64{100},
	}) {
		t.Fatal("needsCredentialDrop(matching non-root 1000:1000 [100]) = true, want false")
	}

	// Non-root listing its own primary GID in SupplementalGroups needs no fork
	// even when getgroups(2) omits the primary GID (avoids setgroups EPERM).
	if needsCredentialDrop(Config{
		RunAsUser:          new(int64(1000)),
		RunAsGroup:         new(int64(1000)),
		SupplementalGroups: []int64{1000, 100},
	}) {
		t.Fatal("needsCredentialDrop(non-root with primary GID in SupplementalGroups) = true, want false")
	}
	stubLinuxCredFns(t, 1000, 1000, nil)
	if needsCredentialDrop(Config{
		RunAsUser:          new(int64(1000)),
		RunAsGroup:         new(int64(1000)),
		SupplementalGroups: []int64{1000},
	}) {
		t.Fatal("needsCredentialDrop(non-root with only primary GID in SupplementalGroups) = true, want false")
	}
}

func TestStartWithNoNewPrivsForNonRootLaunches(t *testing.T) {
	stubLinuxCredFns(t, 0, 0, []int{0})
	var prctlCalls, startCalls int
	credPrctlNoNewPrivs = func() error {
		prctlCalls++
		return nil
	}

	// Root process launching root session skips PR_SET_NO_NEW_PRIVS.
	if err := startWithNoNewPrivs(Config{}, func() error { startCalls++; return nil }); err != nil {
		t.Fatalf("startWithNoNewPrivs(root->root): %v", err)
	}
	if prctlCalls != 0 || startCalls != 1 {
		t.Fatalf("root->root: prctl=%d start=%d, want (0, 1)", prctlCalls, startCalls)
	}

	// Root process launching non-root session applies PR_SET_NO_NEW_PRIVS on locked thread before start.
	if err := startWithNoNewPrivs(Config{RunAsUser: new(int64(1000))}, func() error {
		if prctlCalls != 1 {
			t.Fatalf("start ran before PR_SET_NO_NEW_PRIVS (prctlCalls=%d)", prctlCalls)
		}
		startCalls++
		return nil
	}); err != nil {
		t.Fatalf("startWithNoNewPrivs(root->non-root): %v", err)
	}
	if prctlCalls != 1 || startCalls != 2 {
		t.Fatalf("root->non-root: prctl=%d start=%d, want (1, 2)", prctlCalls, startCalls)
	}

	// Non-root process (euid > 0) always applies PR_SET_NO_NEW_PRIVS even with nil RunAsUser.
	stubLinuxCredFns(t, 1000, 1000, []int{1000})
	prctlCalls, startCalls = 0, 0
	credPrctlNoNewPrivs = func() error {
		prctlCalls++
		return nil
	}
	if err := startWithNoNewPrivs(Config{}, func() error { startCalls++; return nil }); err != nil {
		t.Fatalf("startWithNoNewPrivs(non-root euid): %v", err)
	}
	if prctlCalls != 1 || startCalls != 1 {
		t.Fatalf("non-root euid: prctl=%d start=%d, want (1, 1)", prctlCalls, startCalls)
	}

	// prctl failure fails closed without invoking start.
	credPrctlNoNewPrivs = func() error { return errors.New("prctl denied") }
	startCalled := false
	if err := startWithNoNewPrivs(Config{}, func() error { startCalled = true; return nil }); err == nil || startCalled {
		t.Fatalf("startWithNoNewPrivs(prctl error) = (err=%v, startCalled=%v), want (error, false)", err, startCalled)
	}
}

func TestChownPathIfRootHandlesLargeIDsAndRejectsMaxUint32(t *testing.T) {
	stubLinuxCredFns(t, 0, 0, []int{0})

	var gotPath string
	var gotUID, gotGID int
	credLchown = func(name string, uid, gid int) error {
		gotPath, gotUID, gotGID = name, uid, gid
		return nil
	}

	// UID > MaxInt32 (< MaxUint32) must be passed through to lchown with fallback GID=UID.
	largeUID := int64(3_000_000_000)
	if err := chownPathIfRoot("/tmp/test-sock", &largeUID, nil); err != nil {
		t.Fatalf("chownPathIfRoot(largeUID): %v", err)
	}
	if gotPath != "/tmp/test-sock" || uint32(gotUID) != 3_000_000_000 || uint32(gotGID) != 3_000_000_000 {
		t.Fatalf("lchown got (%q, %d, %d), want (\"/tmp/test-sock\", 3000000000, 3000000000)",
			gotPath, uint32(gotUID), uint32(gotGID))
	}

	// MaxUint32 (0xFFFFFFFF == (uid_t)-1 sentinel in chown(2)) must fail closed.
	maxUID := int64(math.MaxUint32)
	if err := chownPathIfRoot("/tmp/test-sock", &maxUID, nil); err == nil {
		t.Fatal("chownPathIfRoot(MaxUint32) succeeded, want error")
	}
	if err := chownPathIfRoot("/tmp/test-sock", new(int64(1000)), &maxUID); err == nil {
		t.Fatal("chownPathIfRoot(gid=MaxUint32) succeeded, want error")
	}
}
