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
	"context"
	"fmt"
	"os"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/log"
)

// mountContainersFS attempts to mount the "containers" virtiofs share at
// /run/containers. This share is added by the host shim when running in
// sandbox mode (CreateSandbox/StartSandbox) and exposes the assembled rootfs
// for each container under /run/containers/<id>/rootfs.
//
// /run is a tmpfs in the guest so the mount point directory can always be
// created, even though the erofs base rootfs is read-only.
//
// On the legacy single-container path the "containers" virtiofs tag is not
// registered by the host, so the mount will fail and init continues — the
// legacy path does not use this mount. The guest cannot tell that case from
// a sandbox whose share failed to mount, so the failure is always logged
// at warning level: in a sandbox it is the reason member containers will
// later fail to find their rootfs.
func mountContainersFS() {
	if err := mountContainersFSAt("/run/containers"); err != nil {
		log.G(context.Background()).WithError(err).Warn("containers virtiofs share not mounted; sandbox member containers will have no rootfs (expected on the single-container path)")
	}
}

// mountContainersFSAt creates target and mounts the "containers" virtiofs
// share on it.
func mountContainersFSAt(target string) error {
	// /run is a tmpfs so MkdirAll always succeeds for the real target.
	if err := os.MkdirAll(target, 0o755); err != nil {
		return fmt.Errorf("create mountpoint: %w", err)
	}

	return mount.All([]mount.Mount{{
		Type:   "virtiofs",
		Source: "containers",
		Target: target,
	}}, "/")
}
