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
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestTrimAndExecRejectsInvalidCommands(t *testing.T) {
	if os.Getenv("GO_WANT_TRIM_HELPER") == "1" {
		return
	}
	for _, argv := range [][]string{nil, {""}, {"/nonexistent/devbox-init-test-binary"}} {
		if err := TrimAndExec(argv); err == nil {
			t.Errorf("TrimAndExec(%v) succeeded, want error", argv)
		}
	}
}

func TestTrimAndExecDropsSysAdminAndKeepsUserCaps(t *testing.T) {
	if os.Getenv("GO_WANT_TRIM_HELPER") == "1" {
		if err := TrimAndExec([]string{"/bin/sh", "-c", "cat /proc/self/status"}); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "TrimAndExec failed: %v\n", err)
			os.Exit(126)
		}
		return
	}

	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var current [2]unix.CapUserData
	if err := unix.Capget(&hdr, &current[0]); err != nil {
		t.Skipf("cannot read current capabilities: %v", err)
	}
	const sysAdminBit = uint32(1) << unix.CAP_SYS_ADMIN
	if current[0].Effective&sysAdminBit == 0 {
		t.Skip("test requires CAP_SYS_ADMIN in current process")
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestTrimAndExecDropsSysAdminAndKeepsUserCaps$")
	cmd.Env = append(os.Environ(), "GO_WANT_TRIM_HELPER=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helper failed: %v\n%s", err, string(out))
	}

	fields := parseProcStatus(string(out))
	if got := fields["NoNewPrivs"]; got != "1" {
		t.Errorf("NoNewPrivs = %q, want 1", got)
	}
	for _, key := range []string{"CapEff", "CapPrm"} {
		val, err := strconv.ParseUint(fields[key], 16, 64)
		if err != nil {
			t.Fatalf("parse %s=%q: %v", key, fields[key], err)
		}
		if val&uint64(sysAdminBit) != 0 {
			t.Errorf("%s = %016x still has CAP_SYS_ADMIN", key, val)
		}
		for _, keep := range []int{unix.CAP_SETGID, unix.CAP_SETUID, unix.CAP_SYS_CHROOT} {
			bit := uint32(1) << keep
			if current[0].Effective&bit != 0 && val&uint64(bit) == 0 {
				t.Errorf("%s = %016x unexpectedly dropped cap %d", key, val, keep)
			}
		}
	}
	if amb, err := strconv.ParseUint(fields["CapAmb"], 16, 64); err != nil || amb != 0 {
		t.Errorf("CapAmb = %q (err=%v), want 0", fields["CapAmb"], err)
	}
}

func parseProcStatus(content string) map[string]string {
	out := make(map[string]string)
	for line := range strings.SplitSeq(content, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out
}
