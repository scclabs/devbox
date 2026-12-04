//go:build !linux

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
	"fmt"
	"os"
)

// ErrUnsupported is returned by Linux-only operations on other platforms.
var ErrUnsupported = errors.New("operation is only supported on linux")

// Sync is a no-op outside Linux.
func Sync() error { return nil }

// VerifyOverlayRoot checks on non-Linux hosts (development/unit tests) that
// the raw root disk path is not present inside the container.
func VerifyOverlayRoot(root string) error {
	if _, err := os.Stat(root); err == nil {
		return fmt.Errorf(
			"overlay-nri did not intercept %s; refusing to start on ephemeral rootfs",
			root)
	}
	return nil
}
