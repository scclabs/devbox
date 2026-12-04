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
	"os"
	"path/filepath"
	"testing"
)

func TestReadBaseImageMetaAndOpaqueIndex(t *testing.T) {
	root := t.TempDir()
	metaDir := filepath.Join(root, MetaDir)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}

	metaJSON := `{"imageRef":"ubuntu:24.04","imageDigest":"sha256:abc","rebaseCount":2,"xattrNamespace":"user"}`
	if err := os.WriteFile(filepath.Join(metaDir, BaseImageFile), []byte(metaJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	meta, err := ReadBaseImageMeta(root)
	if err != nil {
		t.Fatalf("ReadBaseImageMeta: %v", err)
	}
	if meta.ImageRef != "ubuntu:24.04" || meta.ImageDigest != "sha256:abc" || meta.RebaseCount != 2 || meta.XattrNamespace != "user" {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	if err := os.WriteFile(filepath.Join(metaDir, OpaqueIndexFile), []byte(`["etc/app","var/cache"]`), 0o644); err != nil {
		t.Fatal(err)
	}
	dirs, err := ReadOpaqueIndex(root)
	if err != nil {
		t.Fatalf("ReadOpaqueIndex: %v", err)
	}
	if len(dirs) != 2 || dirs[0] != "etc/app" || dirs[1] != "var/cache" {
		t.Fatalf("unexpected opaque dirs: %v", dirs)
	}
}
