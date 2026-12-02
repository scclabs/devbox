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
	"errors"
	"os"
	"path/filepath"
	"testing"
)

const (
	testLegacyFile    = "notes.txt"
	testLegacyContent = "legacy"
)

func writeLegacyFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func assertMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be gone, stat err = %v", path, err)
	}
}

func TestMigrateLegacyWorkspaceNothingToDo(t *testing.T) {
	root := newRootDisk(t)
	moved, err := MigrateLegacyWorkspace(root)
	if err != nil || moved != "" {
		t.Fatalf("MigrateLegacyWorkspace() = %q, %v; want no-op", moved, err)
	}
}

func TestMigrateLegacyWorkspaceRemovesEmptyDir(t *testing.T) {
	root := newRootDisk(t)
	if err := os.Mkdir(filepath.Join(root, LegacyWorkspaceDir), 0o755); err != nil {
		t.Fatal(err)
	}
	moved, err := MigrateLegacyWorkspace(root)
	if err != nil || moved != "" {
		t.Fatalf("MigrateLegacyWorkspace() = %q, %v; want no-op", moved, err)
	}
	assertMissing(t, filepath.Join(root, LegacyWorkspaceDir))
	assertMissing(t, filepath.Join(root, UpperDir, LegacyWorkspaceDir))
}

func TestMigrateLegacyWorkspaceMovesIntoUpper(t *testing.T) {
	root := newRootDisk(t)
	writeLegacyFile(t, filepath.Join(root, LegacyWorkspaceDir, "src"), testLegacyFile, testLegacyContent)

	moved, err := MigrateLegacyWorkspace(root)
	if err != nil {
		t.Fatalf("MigrateLegacyWorkspace() error = %v", err)
	}
	if want := filepath.Join(UpperDir, LegacyWorkspaceDir); moved != want {
		t.Fatalf("moved = %q, want %q", moved, want)
	}
	assertMissing(t, filepath.Join(root, LegacyWorkspaceDir))
	if got := readFile(t, filepath.Join(root, UpperDir, LegacyWorkspaceDir, "src", testLegacyFile)); got != testLegacyContent {
		t.Fatalf("migrated content = %q", got)
	}
}

func TestMigrateLegacyWorkspaceReplacesEmptyPlaceholder(t *testing.T) {
	root := newRootDisk(t)
	if err := os.Mkdir(filepath.Join(root, UpperDir, LegacyWorkspaceDir), 0o755); err != nil {
		t.Fatal(err)
	}
	writeLegacyFile(t, filepath.Join(root, LegacyWorkspaceDir), testLegacyFile, testLegacyContent)

	if _, err := MigrateLegacyWorkspace(root); err != nil {
		t.Fatalf("MigrateLegacyWorkspace() error = %v", err)
	}
	if got := readFile(t, filepath.Join(root, UpperDir, LegacyWorkspaceDir, testLegacyFile)); got != testLegacyContent {
		t.Fatalf("migrated content = %q", got)
	}
}

func TestMigrateLegacyWorkspaceNestsWhenUpperHasData(t *testing.T) {
	root := newRootDisk(t)
	upperWS := filepath.Join(root, UpperDir, LegacyWorkspaceDir)
	writeLegacyFile(t, upperWS, testLegacyFile, "overlay")
	writeLegacyFile(t, filepath.Join(root, LegacyWorkspaceDir), testLegacyFile, testLegacyContent)

	moved, err := MigrateLegacyWorkspace(root)
	if err != nil {
		t.Fatalf("MigrateLegacyWorkspace() error = %v", err)
	}
	if want := filepath.Join(UpperDir, LegacyWorkspaceDir, legacyWorkspaceConflictName); moved != want {
		t.Fatalf("moved = %q, want %q", moved, want)
	}
	if got := readFile(t, filepath.Join(upperWS, testLegacyFile)); got != "overlay" {
		t.Fatalf("existing upper content overwritten: %q", got)
	}
	if got := readFile(t, filepath.Join(upperWS, legacyWorkspaceConflictName, testLegacyFile)); got != testLegacyContent {
		t.Fatalf("nested legacy content = %q", got)
	}
}

func TestMigrateLegacyWorkspaceKeepsDataOnConflict(t *testing.T) {
	root := newRootDisk(t)
	upperWS := filepath.Join(root, UpperDir, LegacyWorkspaceDir)
	writeLegacyFile(t, filepath.Join(upperWS, legacyWorkspaceConflictName), testLegacyFile, "taken")
	writeLegacyFile(t, filepath.Join(root, LegacyWorkspaceDir), testLegacyFile, testLegacyContent)

	moved, err := MigrateLegacyWorkspace(root)
	if !errors.Is(err, ErrLegacyWorkspaceConflict) || moved != "" {
		t.Fatalf("MigrateLegacyWorkspace() = %q, %v; want conflict", moved, err)
	}
	if got := readFile(t, filepath.Join(root, LegacyWorkspaceDir, testLegacyFile)); got != testLegacyContent {
		t.Fatalf("legacy content changed on conflict: %q", got)
	}
}

func TestMigrateLegacyWorkspaceSurvivesRebase(t *testing.T) {
	root := newRootDisk(t)
	writeLegacyFile(t, filepath.Join(root, UpperDir, "etc"), "old.conf", "old")
	writeLegacyFile(t, filepath.Join(root, LegacyWorkspaceDir), testLegacyFile, testLegacyContent)

	// Boot order: the rebase clears upper/ first, then the migration runs.
	if _, err := RebaseUpper(root, testImageRefB, testImageDigestB); err != nil {
		t.Fatalf("RebaseUpper() error = %v", err)
	}
	if _, err := MigrateLegacyWorkspace(root); err != nil {
		t.Fatalf("MigrateLegacyWorkspace() error = %v", err)
	}
	assertMissing(t, filepath.Join(root, UpperDir, "etc"))
	if got := readFile(t, filepath.Join(root, UpperDir, LegacyWorkspaceDir, testLegacyFile)); got != testLegacyContent {
		t.Fatalf("legacy workspace lost across rebase: %q", got)
	}
}
