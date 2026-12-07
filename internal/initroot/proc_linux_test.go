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
	"os"
	"os/exec"
	"strings"
	"testing"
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
