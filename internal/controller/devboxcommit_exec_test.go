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
	"testing"
)

func TestFlushCommandUsesTheRunningHelper(t *testing.T) {
	argv := flushCommand()
	if len(argv) != 2 {
		t.Fatalf("flushCommand() = %v, want a path and --sync", argv)
	}
	if argv[0] != selfExePath {
		t.Errorf("flushCommand()[0] = %q, want %q", argv[0], selfExePath)
	}
	if argv[0] == InitBinaryPath {
		t.Errorf("flushCommand()[0] = %q, want %q", argv[0], selfExePath)
	}
	if argv[1] != "--sync" {
		t.Errorf("flushCommand()[1] = %q, want --sync", argv[1])
	}
}
