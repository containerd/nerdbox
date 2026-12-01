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

package task

import "testing"

func TestValidBundle(t *testing.T) {
	const root = "/run/bundles"
	for bundle, want := range map[string]bool{
		"/run/bundles/c1":       true,
		"":                      false,
		"/":                     false,
		"/run":                  false,
		"/run/bundles":          false,
		"/run/bundles/":         false,
		"/run/bundles/c1/":      false,
		"/run/bundles/c1/x":     false,
		"/run/bundles/../c1":    false,
		"/run/bundles/c1/..":    false,
		"/run/other/c1":         false,
		"run/bundles/c1":        false,
		"/run/bundles/./c1":     false,
		"/run/bundles/a/../c1":  false,
		"/run/bundlesevil/c1":   false,
		"/run/bundles/../../c1": false,
	} {
		if got := validBundle(root, bundle); got != want {
			t.Errorf("validBundle(%q, %q) = %v, want %v", root, bundle, got, want)
		}
	}

	// A trailing separator on the configured root must not defeat the check.
	if !validBundle("/run/bundles/", "/run/bundles/c1") {
		t.Error("validBundle rejected a valid bundle when root has a trailing separator")
	}
	// No configured root: nothing to check against.
	if !validBundle("", "/anywhere/c1") {
		t.Error("validBundle with an empty root should accept any bundle")
	}
}
