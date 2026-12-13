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

package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	sandboxAPI "github.com/containerd/containerd/api/runtime/sandbox/v1"
)

// TestStopSandboxRetriesFailedUnshare verifies that a host-side unmount
// failure during StopSandbox is reported and stays retryable: the sandbox is
// marked stopped (the VM is gone) but a later StopSandbox still retries the
// cleanup instead of treating the sandbox as fully torn down.
//
// Non-root only, for the same reason as TestUnshareRetainsFailedMountForRetry:
// that is what makes unmount(2) fail without a real mount to break.
func TestStopSandboxRetriesFailedUnshare(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires non-root: see TestUnshareRetainsFailedMountForRetry")
	}

	ctx := context.Background()
	s := newTestSandboxService(t, fakeSandbox{})
	if _, err := s.StartSandbox(ctx, &sandboxAPI.StartSandboxRequest{SandboxID: s.sandboxID}); err != nil {
		t.Fatalf("StartSandbox: %v", err)
	}

	const containerID = "test-container"
	target := filepath.Join(s.sharedFS.root, containerID, "rootfs")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	s.sharedFS.mu.Lock()
	s.sharedFS.mounts[containerID] = []string{target}
	s.sharedFS.mu.Unlock()

	if _, err := s.StopSandbox(ctx, &sandboxAPI.StopSandboxRequest{SandboxID: s.sandboxID}); err == nil {
		t.Fatal("StopSandbox: got nil error, want the unmount failure")
	}

	// The VM did stop, so the sandbox must be reported stopped and waiters
	// released even though cleanup is incomplete.
	if s.state != stateStopped {
		t.Fatalf("state = %d, want stateStopped", s.state)
	}
	select {
	case <-s.exitCh:
	default:
		t.Fatal("exitCh not closed after the VM stopped")
	}

	// Still failing: a retry must attempt the unmount again, not no-op.
	if _, err := s.ShutdownSandbox(ctx, &sandboxAPI.ShutdownSandboxRequest{SandboxID: s.sandboxID}); err == nil {
		t.Fatal("ShutdownSandbox: got nil error, want the retried unmount failure")
	}

	// Once the mount is gone the retry succeeds.
	s.sharedFS.mu.Lock()
	delete(s.sharedFS.mounts, containerID)
	s.sharedFS.mu.Unlock()
	if _, err := s.ShutdownSandbox(ctx, &sandboxAPI.ShutdownSandboxRequest{SandboxID: s.sandboxID}); err != nil {
		t.Fatalf("ShutdownSandbox after cleanup: %v", err)
	}
}
