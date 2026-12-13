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

package main

import (
	"errors"
	"testing"
)

func TestIsolateMounts(t *testing.T) {
	errIsolate := errors.New("mount failed")

	for _, tc := range []struct {
		name      string
		isolated  string
		isolate   error
		wantCalls int
		wantErr   error
	}{
		{name: "not isolated: nothing to do", isolated: "", isolate: errIsolate, wantCalls: 0},
		{name: "unexpected value: nothing to do", isolated: "0", isolate: errIsolate, wantCalls: 0},
		{name: "isolated: propagation isolated", isolated: "1", wantCalls: 1},
		{name: "isolated: failure is returned", isolated: "1", isolate: errIsolate, wantCalls: 1, wantErr: errIsolate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			err := isolateMounts(tc.isolated, func() error {
				calls++
				return tc.isolate
			})
			if calls != tc.wantCalls {
				t.Errorf("isolate called %d times, want %d", calls, tc.wantCalls)
			}
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Errorf("got error %v, want %v", err, tc.wantErr)
			}
		})
	}
}
