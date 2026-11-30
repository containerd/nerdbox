//go:build linux

/*
   Copyright The containerd Authors.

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

package initd

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMountContainersFSAtReportsMissingShare verifies that a missing
// "containers" share is reported to the caller, which is what lets
// mountContainersFS log it. No such virtiofs tag exists outside a nerdbox
// VM, so the mount fails here whether or not the test runs as root.
func TestMountContainersFSAtReportsMissingShare(t *testing.T) {
	target := filepath.Join(t.TempDir(), "run", "containers")

	if err := mountContainersFSAt(target); err == nil {
		t.Fatal("expected an error mounting a share that does not exist, got nil")
	}
	if fi, err := os.Stat(target); err != nil || !fi.IsDir() {
		t.Fatalf("mountpoint %s was not created: %v", target, err)
	}
}

// TestMountContainersFSAtReportsMountpointFailure verifies that failing to
// create the mount point is reported rather than swallowed.
func TestMountContainersFSAtReportsMountpointFailure(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := mountContainersFSAt(filepath.Join(file, "containers")); err == nil {
		t.Fatal("expected an error creating a mountpoint under a regular file, got nil")
	}
}
