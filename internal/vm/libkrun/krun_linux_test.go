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
	"os"
	"path/filepath"
	"testing"
)

// TestVMContextSetNetnsRejectsNonNamespaceFile verifies that a path which is
// not a namespace file fails instead of being skipped: skipping would boot
// the VM in the shim's network namespace while reporting success.
func TestVMContextSetNetnsRejectsNonNamespaceFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-a-netns")
	if err := os.WriteFile(path, nil, 0o444); err != nil {
		t.Fatalf("create test file: %v", err)
	}
	if err := vmcontextSetNetns(path); err == nil {
		t.Fatal("expected an error for a plain file, got nil")
	}
}

// TestVMContextSetNetnsMissing verifies that a nonexistent path fails.
func TestVMContextSetNetnsMissing(t *testing.T) {
	if err := vmcontextSetNetns(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("expected an error for a missing path, got nil")
	}
}
