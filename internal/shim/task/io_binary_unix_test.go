//go:build !windows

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
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/sys/reaper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBinaryLogger(t *testing.T) {
	dir := t.TempDir()
	// A logger following the containerd shim protocol: stdout on fd 3,
	// stderr on fd 4, readiness signalled by closing fd 5.
	script := filepath.Join(dir, "logger.sh")
	require.NoError(t, os.WriteFile(script, []byte(`#!/bin/sh
out="$2"
# Keep draining after the shim signals termination.
trap '' TERM
echo "$CONTAINER_NAMESPACE/$CONTAINER_ID" > "$out.env"
exec 5>&-
cat <&3 > "$out.stdout" &
cat <&4 > "$out.stderr"
wait
`), 0o755))

	out := filepath.Join(dir, "log")
	u := &url.URL{Scheme: "binary", Path: script, RawQuery: url.Values{"--out": {out}}.Encode()}
	ctx := namespaces.WithNamespace(context.Background(), "testns")

	l, err := startBinaryLogger(ctx, u, "ctr1")
	require.NoError(t, err)
	_, err = l.stdout.Write([]byte("hello stdout\n"))
	require.NoError(t, err)
	_, err = l.stderr.Write([]byte("hello stderr\n"))
	require.NoError(t, err)
	require.NoError(t, l.wait(ctx))

	for suffix, want := range map[string]string{
		".env":    "testns/ctr1\n",
		".stdout": "hello stdout\n",
		".stderr": "hello stderr\n",
	} {
		got, err := os.ReadFile(out + suffix)
		require.NoError(t, err)
		assert.Equal(t, want, string(got), suffix)
	}
}

func TestBinaryLoggerMissingBinary(t *testing.T) {
	ctx := namespaces.WithNamespace(context.Background(), "testns")
	_, err := startBinaryLogger(ctx, &url.URL{Scheme: "binary", Path: "/nonexistent/logger"}, "ctr1")
	assert.Error(t, err)
}

func TestBinaryLoggerStartCancel(t *testing.T) {
	// A logger which never signals that it is ready.
	script := filepath.Join(t.TempDir(), "logger.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755))

	ctx, cancel := context.WithTimeout(namespaces.WithNamespace(context.Background(), "testns"), 200*time.Millisecond)
	defer cancel()
	_, err := startBinaryLogger(ctx, &url.URL{Scheme: "binary", Path: script}, "ctr1")
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestBinaryLoggerTerminate(t *testing.T) {
	// A logger which only exits once signalled, not when its input closes.
	script := filepath.Join(t.TempDir(), "logger.sh")
	require.NoError(t, os.WriteFile(script, []byte(`#!/bin/sh
trap 'exit 0' TERM
exec 5>&-
while :; do sleep 0.05; done
`), 0o755))

	ctx := namespaces.WithNamespace(context.Background(), "testns")
	l, err := startBinaryLogger(ctx, &url.URL{Scheme: "binary", Path: script}, "ctr1")
	require.NoError(t, err)
	// Give the shell time to install its trap.
	time.Sleep(200 * time.Millisecond)

	start := time.Now()
	require.NoError(t, l.wait(ctx))
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestCopyToLoggerClosesPipes(t *testing.T) {
	dir := t.TempDir()
	// A logger which drains stdout to EOF before reading stderr.
	script := filepath.Join(dir, "logger.sh")
	require.NoError(t, os.WriteFile(script, []byte(`#!/bin/sh
trap '' TERM
exec 5>&-
cat <&3 > "$2.stdout"
cat <&4 > "$2.stderr"
`), 0o755))

	out := filepath.Join(dir, "log")
	u := &url.URL{Scheme: "binary", Path: script, RawQuery: url.Values{"--out": {out}}.Encode()}
	ctx := namespaces.WithNamespace(context.Background(), "testns")
	l, err := startBinaryLogger(ctx, u, "ctr1")
	require.NoError(t, err)

	// More stderr than fits in a pipe buffer.
	stderr := strings.Repeat("e", 1<<20)
	streams := [3]io.ReadWriteCloser{
		nil,
		readStream{strings.NewReader("hello stdout\n")},
		readStream{strings.NewReader(stderr)},
	}
	done := make(chan struct{})
	_, _, err = copyToLogger(ctx, streams, "", l, done)
	require.NoError(t, err)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out copying to logging binary")
	}
	require.NoError(t, l.wait(ctx))

	got, err := os.ReadFile(out + ".stdout")
	require.NoError(t, err)
	assert.Equal(t, "hello stdout\n", string(got))
	got, err = os.ReadFile(out + ".stderr")
	require.NoError(t, err)
	assert.Equal(t, len(stderr), len(got))
}

type readStream struct{ io.Reader }

func (readStream) Write(p []byte) (int, error) { return len(p), nil }
func (readStream) Close() error                { return nil }

func TestBinaryLoggerTerminatedBySignal(t *testing.T) {
	// A logger which is terminated by the SIGTERM sent on shutdown.
	script := filepath.Join(t.TempDir(), "logger.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nexec 5>&-\nexec sleep 60\n"), 0o755))

	ctx := namespaces.WithNamespace(context.Background(), "testns")
	l, err := startBinaryLogger(ctx, &url.URL{Scheme: "binary", Path: script}, "ctr1")
	require.NoError(t, err)
	assert.NoError(t, l.wait(ctx))
}

// TestBinaryLoggerReaped checks that the logger being collected by the SIGCHLD
// reaper of the shim is not reported as a logging failure.
func TestBinaryLoggerReaped(t *testing.T) {
	sig := make(chan os.Signal, 32)
	signal.Notify(sig, syscall.SIGCHLD)
	defer signal.Stop(sig)

	script := filepath.Join(t.TempDir(), "logger.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nexec 5>&-\ncat <&3 >/dev/null\n"), 0o755))

	ctx := namespaces.WithNamespace(context.Background(), "testns")
	l, err := startBinaryLogger(ctx, &url.URL{Scheme: "binary", Path: script}, "ctr1")
	require.NoError(t, err)

	// Let the logger exit and have the reaper collect it before wait.
	l.stdout.Close()
	select {
	case <-sig:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for logging binary to exit")
	}
	require.NoError(t, reaper.Reap())

	assert.NoError(t, l.wait(ctx))
}

func TestWaitErr(t *testing.T) {
	assert.NoError(t, waitErr(nil))
	assert.NoError(t, waitErr(os.NewSyscallError("wait", syscall.ECHILD)))
	assert.Error(t, waitErr(exec.Command("false").Run()))
}

// TestCopyToLoggerDrainsAfterLoggerExit checks that output keeps being
// consumed when the logger goes away, so that the writer is not blocked.
func TestCopyToLoggerDrainsAfterLoggerExit(t *testing.T) {
	// A logger which exits without reading anything.
	script := filepath.Join(t.TempDir(), "logger.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nexec 5>&-\nexec 3<&- 4<&-\n"), 0o755))

	ctx := namespaces.WithNamespace(context.Background(), "testns")
	l, err := startBinaryLogger(ctx, &url.URL{Scheme: "binary", Path: script}, "ctr1")
	require.NoError(t, err)

	// Unbuffered, as a full transport would be: writes only complete
	// when the copy reads them.
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	done := make(chan struct{})
	_, _, err = copyToLogger(ctx, [3]io.ReadWriteCloser{nil, readStream{outR}, readStream{errR}}, "", l, done)
	require.NoError(t, err)

	written := make(chan error, 2)
	for _, w := range []*io.PipeWriter{outW, errW} {
		go func() {
			// More than fits in a pipe buffer.
			_, err := w.Write(make([]byte, 1<<20))
			w.Close()
			written <- err
		}()
	}
	for range 2 {
		select {
		case err := <-written:
			assert.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("output blocked after logging binary exited")
		}
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for copy to finish")
	}
	l.wait(ctx) //nolint:errcheck
}
