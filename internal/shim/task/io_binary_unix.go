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
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/log"
)

// binaryLogger is a logging binary started on the host for a "binary://" stdio
// URI. It follows the same protocol as the containerd runc shim: the binary
// receives the read ends of the stdout and stderr pipes as fds 3 and 4, and
// closes fd 5 once it is ready to receive data.
type binaryLogger struct {
	cmd            *exec.Cmd
	stdout, stderr *os.File
}

// newBinaryCmd builds the logging command from the URI, passing query
// parameters as arguments, as done by the containerd runc shim.
func newBinaryCmd(u *url.URL, id, ns string) *exec.Cmd {
	var args []string
	for k, vs := range u.Query() {
		args = append(args, k)
		if len(vs) > 0 {
			args = append(args, vs[0])
		}
	}
	cmd := exec.Command(u.Path, args...)
	cmd.Env = append(cmd.Env,
		"CONTAINER_ID="+id,
		"CONTAINER_NAMESPACE="+ns,
	)
	return cmd
}

func startBinaryLogger(ctx context.Context, u *url.URL, id string) (_ *binaryLogger, retErr error) {
	ns, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return nil, err
	}

	var files []*os.File
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	pipe := func() (r, w *os.File, err error) {
		r, w, err = os.Pipe()
		if err == nil {
			files = append(files, r, w)
		}
		return r, w, err
	}

	outR, outW, err := pipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stdout pipe: %w", err)
	}
	errR, errW, err := pipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stderr pipe: %w", err)
	}
	readyR, readyW, err := pipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create ready pipe: %w", err)
	}

	cmd := newBinaryCmd(u, id, ns)
	cmd.ExtraFiles = []*os.File{outR, errR, readyW}
	// As in the containerd runc shim, the logger is not registered with the
	// reaper; see waitErr for how a racing reap is handled.
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("failed to start logging binary %q: %w", u.Path, err)
	}
	defer func() {
		if retErr != nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()

	// Our copies of the child's ends are no longer needed; closing readyW is
	// required to observe EOF once the logger closes its own copy.
	for _, f := range []*os.File{outR, errR, readyW} {
		f.Close()
	}
	files = []*os.File{readyR, outW, errW}

	// Closing the reader unblocks the read below if the request is cancelled
	// before the logger signals that it is ready.
	stop := context.AfterFunc(ctx, func() { readyR.Close() })
	defer stop()

	b := make([]byte, 1)
	if _, err := readyR.Read(b); err != nil && !errors.Is(err, io.EOF) {
		if cerr := ctx.Err(); cerr != nil {
			err = cerr
		}
		return nil, fmt.Errorf("failed to wait for logging binary: %w", err)
	}

	files = []*os.File{readyR}
	return &binaryLogger{cmd: cmd, stdout: outW, stderr: errW}, nil
}

// wait closes the write ends of the logger pipes, signals the logger to
// terminate and waits for it to flush and exit, as done by the containerd
// runc shim. The logger is killed if it does not exit before ctx is done.
func (l *binaryLogger) wait(ctx context.Context) error {
	l.stdout.Close()
	l.stderr.Close()

	// Loggers may keep running until asked to stop rather than exiting when
	// their input is closed.
	if err := l.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		log.G(ctx).WithError(err).WithField("binary", l.cmd.Path).Warn("failed to send SIGTERM to logging binary, killing it")
		l.cmd.Process.Kill()
		return waitErr(l.cmd.Wait())
	}

	exited := make(chan error, 1)
	go func() { exited <- l.cmd.Wait() }()
	select {
	case err := <-exited:
		return waitErr(err)
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
	}
	log.G(ctx).WithField("binary", l.cmd.Path).Warn("logging binary did not exit, killing it")
	l.cmd.Process.Kill()
	return waitErr(<-exited)
}

// waitErr filters the result of waiting for a logger which was signalled to
// terminate, dropping the results which do not indicate a logging failure.
func waitErr(err error) error {
	// The shim reaps its children on SIGCHLD and may collect the logger
	// first, in which case its exit status is not known.
	if errors.Is(err, syscall.ECHILD) {
		return nil
	}
	// Exiting due to the SIGTERM sent by wait is expected.
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signal() == syscall.SIGTERM {
			return nil
		}
	}
	return err
}
