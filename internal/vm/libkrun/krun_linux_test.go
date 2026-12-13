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
	"path/filepath"
	"reflect"
	"testing"
)

// testLibkrunPath locates a built libkrun using the same names as
// NewInstance, searching PATH, LIBKRUN_PATH and finally the repository's
// _output directory. It returns "" when no library is available.
func testLibkrunPath() string {
	arch := kernelArch()
	dirs := filepath.SplitList(os.Getenv("PATH"))
	dirs = append(dirs, filepath.SplitList(os.Getenv("LIBKRUN_PATH"))...)
	dirs = append(dirs, filepath.Join("..", "..", "..", "_output"))
	return findLibrary(dirs, [][]string{
		{fmt.Sprintf("libkrun-nerdbox-%s.so", arch), "libkrun-nerdbox.so"},
		{fmt.Sprintf("libkrun-%s.so", arch), "libkrun.so"},
	})
}

// TestOpenLibkrunResolvesAllBindings verifies that every symbol bound in the
// libkrun struct is exported by the library in use. openLibkrun binds all of
// them eagerly, so a single symbol dropped by a libkrun update (as
// krun_get_shutdown_eventfd was on Linux in v1.19.5) prevents any VM from
// being created.
func TestOpenLibkrunResolvesAllBindings(t *testing.T) {
	path := testLibkrunPath()
	if path == "" {
		t.Skip("libkrun not found in LIBKRUN_PATH, PATH or _output")
	}

	lib, handle, err := openLibkrun(path)
	if err != nil {
		t.Fatalf("openLibkrun(%q): %v", path, err)
	}
	t.Cleanup(func() {
		if err := dlClose(handle); err != nil {
			t.Errorf("dlClose: %v", err)
		}
	})

	v := reflect.ValueOf(lib).Elem()
	for i := 0; i < v.NumField(); i++ {
		f := v.Type().Field(i)
		if v.Field(i).IsNil() {
			t.Errorf("%s (%s) was not bound", f.Name, f.Tag.Get("C"))
		}
	}
}

// TestOpenLibkrunMissingLibrary verifies that a nonexistent path returns an
// error instead of panicking.
func TestOpenLibkrunMissingLibrary(t *testing.T) {
	if _, _, err := openLibkrun(filepath.Join(t.TempDir(), "libkrun-missing.so")); err == nil {
		t.Fatal("expected an error for a missing library, got nil")
	}
}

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
