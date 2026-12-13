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
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/containerd/containerd/v2/pkg/stdio"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
)

type streamCreator interface {
	StartStream(ctx context.Context, streamID string) (net.Conn, error)
}

// generateStreamID creates a pseudo-random stream ID with the given prefix.
// The format is "{prefix}-{nanosecond}-{random}" to minimize collisions.
func generateStreamID(prefix string) string {
	var b [4]byte
	rand.Read(b[:])
	return fmt.Sprintf("%s-%d-%s", prefix, time.Now().UnixNano(), base64.RawURLEncoding.EncodeToString(b[:]))
}

// forwardIO connects the stdio of a process in the VM to the destinations
// given by sio. id is the container ID, idPrefix identifies the process.
func (s *service) forwardIO(ctx context.Context, ss streamCreator, id, idPrefix string, sio stdio.Stdio) (stdio.Stdio, func(ctx context.Context) error, <-chan struct{}, func() error, error) {
	pio := sio
	if pio.IsNull() {
		return pio, nil, nil, nil, nil
	}
	u, err := url.Parse(pio.Stdout)
	if err != nil {
		return stdio.Stdio{}, nil, nil, nil, fmt.Errorf("unable to parse stdout uri: %w", err)
	}
	if u.Scheme == "" {
		u.Scheme = defaultScheme
	}
	var (
		streams [3]io.ReadWriteCloser
		logger  *binaryLogger
	)
	switch u.Scheme {
	case "stream":
		// Pass through
		return pio, nil, nil, nil, nil
	case "fifo", "pipe":
		pio, streams, err = createStreams(ctx, ss, idPrefix, pio)
		if err != nil {
			return stdio.Stdio{}, nil, nil, nil, err
		}

		//pio.io, err = runc.NewPipeIO(ioUID, ioGID, withConditionalIO(stdio))
	case "file":
		filePath := u.Path
		if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
			return stdio.Stdio{}, nil, nil, nil, err
		}
		var f *os.File
		f, err = os.OpenFile(filePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err != nil {
			return stdio.Stdio{}, nil, nil, nil, err
		}
		f.Close()
		pio.Stdout = filePath
		pio.Stderr = filePath
		pio, streams, err = createStreams(ctx, ss, idPrefix, pio)
		if err != nil {
			return stdio.Stdio{}, nil, nil, nil, err
		}
	case "binary":
		logger, err = startBinaryLogger(ctx, u, id)
		if err != nil {
			return stdio.Stdio{}, nil, nil, nil, err
		}
		// The logger reads stdout and stderr from separate pipes, so they
		// need separate streams even though both carry the same URI.
		pio.Stdout, pio.Stderr = "binary-stdout", "binary-stderr"
		if pio.Terminal {
			pio.Stderr = ""
		}
		pio, streams, err = createStreams(ctx, ss, idPrefix, pio)
		if err != nil {
			logger.wait(ctx)
			return stdio.Stdio{}, nil, nil, nil, err
		}
	default:
		return stdio.Stdio{}, nil, nil, nil, fmt.Errorf("unsupported STDIO scheme %s: %w", u.Scheme, errdefs.ErrNotImplemented)
	}
	if err != nil {
		return stdio.Stdio{}, nil, nil, nil, err
	}

	defer func() {
		if err != nil {
			for i, c := range streams {
				if c != nil && (i != 2 || c != streams[1]) {
					c.Close()
				}
			}
			if logger != nil {
				logger.wait(ctx)
			}
		}
	}()
	ioDone := make(chan struct{})
	var (
		stdinEOF  func() error
		stdinDone <-chan struct{}
	)
	if logger != nil {
		stdinEOF, stdinDone, err = copyToLogger(ctx, streams, sio.Stdin, logger, ioDone)
	} else {
		stdinEOF, stdinDone, err = copyStreams(ctx, streams, sio.Stdin, sio.Stdout, sio.Stderr, ioDone)
	}
	if err != nil {
		return stdio.Stdio{}, nil, nil, nil, err
	}
	return pio, func(ctx context.Context) error {
		// Release our stdin FIFO write reference (if any) unconditionally,
		// as a safety net for callers that tear down the process without
		// ever issuing CloseIO (e.g. Kill+Delete). This is idempotent: it
		// is a no-op if CloseIO already released it. Dropping the
		// reference here only allows the host-side stdin copy to reach a
		// real EOF once the external client has also closed its own
		// write end; it does not force-close anything the client still
		// holds open.
		if stdinEOF != nil {
			if err := stdinEOF(); err != nil {
				log.G(ctx).WithError(err).Warn("error releasing stdin during io shutdown")
			}
		}

		// ioDone is expected to already be closed by the time ioShutdown
		// is called: the host Wait handler blocks until ioDone fires before
		// returning to the caller, ensuring all buffered bytes have been
		// drained to the FIFO before Delete is issued. This select is a
		// safety net for error paths (VM crash, vminitd hang) where Wait
		// may not have been called or ioDone may not have fired naturally.
		if _, ok := ctx.Deadline(); !ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
		}
		var err error
		select {
		case <-ioDone:
		case <-ctx.Done():
			err = ctx.Err()
		}
		// Wait for the stdin copy goroutine to finish draining and send
		// its in-band CloseWrite before we close the underlying stream
		// connection out from under it. Bounded by the same deadline as
		// ioDone above; if the external client never closes its own FIFO
		// write end, this times out and we force-close everything below,
		// same as the ioDone safety net.
		if stdinDone != nil {
			select {
			case <-stdinDone:
			case <-ctx.Done():
				if err == nil {
					err = ctx.Err()
				}
			}
		}
		for i, c := range streams {
			if c != nil && (i != 2 || c != streams[1]) {
				c.Close()
			}
		}
		if logger != nil {
			// Let the logger drain and exit before the task is reported deleted.
			if lerr := logger.wait(ctx); lerr != nil {
				log.G(ctx).WithError(lerr).Warn("logging binary exited with error")
			}
		}
		return err
	}, ioDone, stdinEOF, nil
}

// copyToLogger copies the stdout and stderr streams of a process into the pipes
// of a logging binary; done is closed once both are drained. stdin, if any, is
// still a FIFO provided by the client.
func copyToLogger(ctx context.Context, streams [3]io.ReadWriteCloser, stdin string, l *binaryLogger, done chan struct{}) (func() error, <-chan struct{}, error) {
	stdinEOF, stdinDone, err := copyStreams(ctx, streams, stdin, "", "", make(chan struct{}))
	if err != nil {
		return nil, nil, err
	}
	var wg sync.WaitGroup
	for _, c := range []struct {
		name string
		src  io.Reader
		dst  io.WriteCloser
	}{
		{"stdout", streams[1], l.stdout},
		{"stderr", streams[2], l.stderr},
	} {
		if c.src == nil {
			// Nothing will be written, let the logger see EOF right away.
			c.dst.Close()
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Close the pipe as soon as its stream is drained so that a
			// logger reading one pipe to EOF before the other is not
			// left waiting while the other pipe fills up.
			defer c.dst.Close()
			p := bufPool.Get().(*[]byte)
			defer bufPool.Put(p)
			if _, err := io.CopyBuffer(c.dst, c.src, *p); err != nil {
				log.G(ctx).WithError(err).Warnf("error copying %s to logging binary", c.name)
				// The logger may have exited or closed its pipe. Keep
				// draining the stream so that the process in the VM does
				// not block on its output and can still exit.
				c.dst.Close()
				io.CopyBuffer(io.Discard, c.src, *p) //nolint:errcheck
			}
		}()
	}
	go func() {
		wg.Wait()
		close(done)
	}()
	return stdinEOF, stdinDone, nil
}

func createStreams(ctx context.Context, ss streamCreator, idPrefix string, io stdio.Stdio) (_ stdio.Stdio, conns [3]io.ReadWriteCloser, err error) {
	defer func() {
		if err != nil {
			for i, c := range conns {
				if c != nil && (i != 2 || c != conns[1]) {
					c.Close()
				}
			}
		}
	}()
	if io.Stdin != "" {
		sid := generateStreamID(idPrefix + "-stdin")
		conn, err := ss.StartStream(ctx, sid)
		if err != nil {
			return io, conns, fmt.Errorf("failed to start stdin stream: %w", err)
		}
		io.Stdin = fmt.Sprintf("stream://%s", sid)
		conns[0] = conn
	}

	stdout := io.Stdout
	if stdout != "" {
		sid := generateStreamID(idPrefix + "-stdout")
		conn, err := ss.StartStream(ctx, sid)
		if err != nil {
			return io, conns, fmt.Errorf("failed to start stdout stream: %w", err)
		}
		io.Stdout = fmt.Sprintf("stream://%s", sid)
		conns[1] = conn
	}

	if io.Stderr != "" {
		if io.Stderr == stdout {
			io.Stderr = io.Stdout
			conns[2] = conns[1]
		} else {
			sid := generateStreamID(idPrefix + "-stderr")
			conn, err := ss.StartStream(ctx, sid)
			if err != nil {
				return io, conns, fmt.Errorf("failed to start stderr stream: %w", err)
			}
			io.Stderr = fmt.Sprintf("stream://%s", sid)
			conns[2] = conn
		}
	}
	return io, conns, nil
}

var bufPool = sync.Pool{
	New: func() interface{} {
		// setting to 4096 to align with PIPE_BUF
		// http://man7.org/linux/man-pages/man7/pipe.7.html
		buffer := make([]byte, 4096)
		return &buffer
	},
}

// countingWriteCloser masks io.Closer() until close has been invoked a certain number of times.
type countingWriteCloser struct {
	io.WriteCloser
	count atomic.Int64
}

func newCountingWriteCloser(c io.WriteCloser, count int64) *countingWriteCloser {
	cwc := &countingWriteCloser{
		c,
		atomic.Int64{},
	}
	cwc.bumpCount(count)
	return cwc
}

func (c *countingWriteCloser) bumpCount(delta int64) int64 {
	return c.count.Add(delta)
}

func (c *countingWriteCloser) Close() error {
	if c.bumpCount(-1) > 0 {
		return nil
	}
	return c.WriteCloser.Close()
}
