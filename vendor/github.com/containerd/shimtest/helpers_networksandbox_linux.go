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

package shimtest

import (
	"golang.org/x/sys/unix"
)

// networkSandboxIsOpen returns true if the network sandbox file at path still
// exists and is stat-able.  Returns false if the path is empty, does not
// exist, or cannot be accessed.
func networkSandboxIsOpen(path string) bool {
	if path == "" {
		return false
	}
	var st unix.Stat_t
	return unix.Stat(path, &st) == nil
}
