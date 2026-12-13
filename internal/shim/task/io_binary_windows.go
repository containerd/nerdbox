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

import (
	"context"
	"fmt"
	"net/url"
	"os"

	"github.com/containerd/errdefs"
)

type binaryLogger struct {
	stdout, stderr *os.File
}

func startBinaryLogger(_ context.Context, _ *url.URL, _ string) (*binaryLogger, error) {
	return nil, fmt.Errorf("binary logging is not supported on Windows: %w", errdefs.ErrNotImplemented)
}

func (l *binaryLogger) wait(_ context.Context) error {
	return nil
}
