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

// TestResolveNetNS_FirstCallRecords verifies that the first call records
// whatever namespace (including empty, i.e. host-network) was requested.
func TestResolveNetNS_FirstCallRecords(t *testing.T) {
	v := &vmInstance{}
	if err := v.resolveNetNS("/run/netns/foo"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !v.netnsSet || v.netns != "/run/netns/foo" {
		t.Fatalf("netns not recorded: netnsSet=%v netns=%q", v.netnsSet, v.netns)
	}
}

// TestResolveNetNS_SameIsNoop verifies that repeating the same namespace
// after it was already recorded succeeds without changing anything.
func TestResolveNetNS_SameIsNoop(t *testing.T) {
	v := &vmInstance{}
	if err := v.resolveNetNS("/run/netns/foo"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := v.resolveNetNS("/run/netns/foo"); err != nil {
		t.Fatalf("repeating the same netns should be a no-op, got error: %v", err)
	}
	if v.netns != "/run/netns/foo" {
		t.Fatalf("netns changed unexpectedly: %q", v.netns)
	}
}

// TestResolveNetNS_EmptyIsNoop verifies that an empty (host-network) request
// after a real namespace was already recorded is ignored rather than
// clearing the recorded namespace.
func TestResolveNetNS_EmptyIsNoop(t *testing.T) {
	v := &vmInstance{}
	if err := v.resolveNetNS("/run/netns/foo"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := v.resolveNetNS(""); err != nil {
		t.Fatalf("an empty netns request should be a no-op, got error: %v", err)
	}
	if v.netns != "/run/netns/foo" {
		t.Fatalf("netns cleared unexpectedly: %q", v.netns)
	}
}

// TestResolveNetNS_ConflictErrors verifies that a genuinely different,
// non-empty namespace after one was already recorded is rejected.
func TestResolveNetNS_ConflictErrors(t *testing.T) {
	v := &vmInstance{}
	if err := v.resolveNetNS("/run/netns/foo"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := v.resolveNetNS("/run/netns/bar"); err == nil {
		t.Fatalf("expected error when requesting a different netns")
	}
	if v.netns != "/run/netns/foo" {
		t.Fatalf("netns changed despite conflict: %q", v.netns)
	}
}

// TestResolveNetNS_EmptyFirstThenNonEmptyErrors verifies that a namespace
// requested after host-network was already recorded (the empty string) is
// treated as a genuine conflict, not a no-op.
func TestResolveNetNS_EmptyFirstThenNonEmptyErrors(t *testing.T) {
	v := &vmInstance{}
	if err := v.resolveNetNS(""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := v.resolveNetNS("/run/netns/foo"); err == nil {
		t.Fatalf("expected error when requesting a netns after host-network was recorded")
	}
}

// TestFindLibrary verifies the variant → directory → name search order used
// to locate the libkrun shared library.
func TestFindLibrary(t *testing.T) {
	variants := [][]string{
		{"libkrun-nerdbox-x86_64.so", "libkrun-nerdbox.so"},
		{"libkrun-x86_64.so", "libkrun.so"},
	}

	for _, tc := range []struct {
		name string
		// files lists the libraries present, as "<dir>/<name>" where <dir>
		// is one of the search directories "a", "b" (searched in that order).
		files []string
		// want is the expected result in the same form, "" for not found.
		want string
	}{
		{
			name: "NothingFound",
		},
		{
			name:  "UnrelatedFilesIgnored",
			files: []string{"a/libkrun-efi.so", "b/libkrun.so.1"},
		},
		{
			name:  "GenericName",
			files: []string{"b/libkrun.so"},
			want:  "b/libkrun.so",
		},
		{
			name:  "ArchNamePreferredWithinDirectory",
			files: []string{"a/libkrun-nerdbox.so", "a/libkrun-nerdbox-x86_64.so"},
			want:  "a/libkrun-nerdbox-x86_64.so",
		},
		{
			name:  "EarlierDirectoryBeatsArchNameInLaterDirectory",
			files: []string{"a/libkrun-nerdbox.so", "b/libkrun-nerdbox-x86_64.so"},
			want:  "a/libkrun-nerdbox.so",
		},
		{
			name:  "EarlierDirectoryBeatsArchNameForStockVariant",
			files: []string{"a/libkrun.so", "b/libkrun-x86_64.so"},
			want:  "a/libkrun.so",
		},
		{
			name:  "NerdboxVariantBeatsStockInEarlierDirectory",
			files: []string{"a/libkrun-x86_64.so", "a/libkrun.so", "b/libkrun-nerdbox.so"},
			want:  "b/libkrun-nerdbox.so",
		},
		{
			name:  "NerdboxVariantBeatsStockInSameDirectory",
			files: []string{"a/libkrun.so", "a/libkrun-nerdbox.so"},
			want:  "a/libkrun-nerdbox.so",
		},
		{
			name:  "FallsBackToStockVariant",
			files: []string{"b/libkrun.so", "b/libkrun-x86_64.so"},
			want:  "b/libkrun-x86_64.so",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dirs := []string{filepath.Join(root, "a"), filepath.Join(root, "b")}
			for _, dir := range dirs {
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for _, f := range tc.files {
				if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(f)), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}

			var want string
			if tc.want != "" {
				want = filepath.Join(root, filepath.FromSlash(tc.want))
			}
			if got := findLibrary(dirs, variants); got != want {
				t.Fatalf("findLibrary() = %q, want %q", got, want)
			}
		})
	}
}

// TestFindLibrary_MissingDirectorySkipped verifies that search directories
// which do not exist are skipped rather than ending the search.
func TestFindLibrary_MissingDirectorySkipped(t *testing.T) {
	root := t.TempDir()
	want := filepath.Join(root, "libkrun.so")
	if err := os.WriteFile(want, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	dirs := []string{filepath.Join(root, "missing"), root}
	if got := findLibrary(dirs, [][]string{{"libkrun.so"}}); got != want {
		t.Fatalf("findLibrary() = %q, want %q", got, want)
	}
}

// TestFindLibrary_EmptyDirectoryIsCurrent verifies that an empty search path
// element is treated as the current directory, following shell semantics.
func TestFindLibrary_EmptyDirectoryIsCurrent(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("libkrun.so", nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if got := findLibrary([]string{""}, [][]string{{"libkrun.so"}}); got != "libkrun.so" {
		t.Fatalf("findLibrary() = %q, want %q", got, "libkrun.so")
	}
}

// TestFindLibrary_NoInputs verifies that empty directory and variant lists
// report nothing found.
func TestFindLibrary_NoInputs(t *testing.T) {
	if got := findLibrary(nil, [][]string{{"libkrun.so"}}); got != "" {
		t.Fatalf("findLibrary() with no directories = %q, want empty", got)
	}
	if got := findLibrary([]string{t.TempDir()}, nil); got != "" {
		t.Fatalf("findLibrary() with no variants = %q, want empty", got)
	}
}
