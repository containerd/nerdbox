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

package libkrun

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// nsfsMagic is the filesystem magic number for Linux nsfs (the filesystem that
// backs namespace files under /proc/*/ns/).
const nsfsMagic = 0x6e736673

// vmcontextSetNetns enters the network namespace at path on the calling OS
// thread using setns(2).  It must be called from the locked OS thread that
// is about to call krun_start_enter (see vmInstance.Start in instance.go)
// so that all worker threads libkrun spawns from that thread (vCPU, virtio
// backends, vsock/TSI workers) inherit the namespace.
//
// The file descriptor is opened O_RDONLY|O_CLOEXEC, used for setns, and then
// closed — the netns is pinned by the bind-mount at path (managed by the CRI
// layer), not by this FD.
//
// The requested namespace is an isolation boundary, so every failure to
// enter it is returned and fails VM startup: a path that is not a namespace
// file (nsfs magic), and setns itself failing, including with EPERM when the
// shim lacks CAP_SYS_ADMIN. Continuing would boot a VM whose traffic uses
// the shim's own network namespace while the caller believes it joined the
// pod's.
func vmcontextSetNetns(path string) error {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open netns %q: %w", path, err)
	}
	defer f.Close()

	var sfs unix.Statfs_t
	if err := unix.Fstatfs(int(f.Fd()), &sfs); err != nil {
		return fmt.Errorf("statfs netns %q: %w", path, err)
	}
	if sfs.Type != nsfsMagic {
		return fmt.Errorf("netns %q is not a namespace file", path)
	}

	if err := unix.Setns(int(f.Fd()), unix.CLONE_NEWNET); err != nil {
		return fmt.Errorf("setns %q: %w", path, err)
	}
	return nil
}
