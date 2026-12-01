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
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/ttrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/emptypb"

	socketforward "github.com/containerd/nerdbox/api/services/socketforward/v1"
	"github.com/containerd/nerdbox/internal/shim/sandbox"
)

// fakeGuestSocketForward stands in for vminitd's SocketForward service. Like
// the real one, it hands each request to whichever Accept stream reads it
// first, so more than one stream would misdeliver.
type fakeGuestSocketForward struct {
	accepts  atomic.Int32
	requests chan *socketforward.ConnectRequest
	results  chan *socketforward.ConnectResult
}

func (f *fakeGuestSocketForward) Bind(context.Context, *socketforward.BindRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}

func (f *fakeGuestSocketForward) Accept(ctx context.Context, srv socketforward.TTRPCSocketForward_AcceptServer) error {
	f.accepts.Add(1)
	go func() {
		for {
			r, err := srv.Recv()
			if err != nil {
				return
			}
			f.results <- r
		}
	}()
	for {
		select {
		case req := <-f.requests:
			if err := srv.Send(req); err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// connect has the guest report a container connection to forwardID and
// returns the host's answer.
func (f *fakeGuestSocketForward) connect(t *testing.T, streamID, forwardID string) *socketforward.ConnectResult {
	t.Helper()
	f.requests <- &socketforward.ConnectRequest{StreamID: streamID, ForwardID: forwardID}
	select {
	case r := <-f.results:
		require.Equal(t, streamID, r.StreamID)
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("no ConnectResult from the host")
		return nil
	}
}

// hubTestSandbox is a sandbox.Sandbox whose Client talks to a fake guest and
// whose streams are in-memory pipes.
type hubTestSandbox struct {
	sandbox.Sandbox
	client *ttrpc.Client
}

func (s *hubTestSandbox) Client() (*ttrpc.Client, error) { return s.client, nil }

func (s *hubTestSandbox) StartStream(context.Context, string) (net.Conn, error) {
	host, guest := net.Pipe()
	go func() {
		// Drain so the relay's copy toward the guest never blocks.
		buf := make([]byte, 64)
		for {
			if _, err := guest.Read(buf); err != nil {
				return
			}
		}
	}()
	return host, nil
}

// shortTempDir returns a temporary directory with a short path, for unix
// sockets. t.TempDir embeds the test name, which on macOS pushes a socket
// path past the 104-byte sun_path limit and makes bind fail with EINVAL.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sf")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func newHubTest(t *testing.T) (*socketForwardHub, *fakeGuestSocketForward) {
	t.Helper()
	guest := &fakeGuestSocketForward{
		requests: make(chan *socketforward.ConnectRequest),
		results:  make(chan *socketforward.ConnectResult, 8),
	}
	server, err := ttrpc.NewServer()
	require.NoError(t, err)
	socketforward.RegisterTTRPCSocketForwardService(server, guest)

	l, err := net.Listen("unix", filepath.Join(shortTempDir(t), "vm.sock"))
	require.NoError(t, err)
	go server.Serve(context.Background(), l) //nolint:errcheck
	t.Cleanup(func() { server.Close() })

	conn, err := net.Dial("unix", l.Addr().String())
	require.NoError(t, err)
	client := ttrpc.NewClient(conn)
	t.Cleanup(func() { client.Close() })

	hub := newSocketForwardHub(&hubTestSandbox{client: client})
	t.Cleanup(hub.shutdown)
	return hub, guest
}

// hostSocket listens on a host-side target socket and reports each
// connection it accepts.
func hostSocket(t *testing.T, name string) (path string, accepted <-chan struct{}) {
	t.Helper()
	path = filepath.Join(shortTempDir(t), name)
	l, err := net.Listen("unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	ch := make(chan struct{}, 8)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			ch <- struct{}{}
			go func() {
				buf := make([]byte, 64)
				for {
					if _, err := c.Read(buf); err != nil {
						c.Close()
						return
					}
				}
			}()
		}
	}()
	return path, ch
}

func requireAccepted(t *testing.T, accepted <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-accepted:
	case <-time.After(10 * time.Second):
		t.Fatal(msg)
	}
}

func requireNotAccepted(t *testing.T, accepted <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-accepted:
		t.Fatal(msg)
	default:
	}
}

// TestSocketForwardHubRoutesToOwningContainer verifies that sibling
// containers in one VM share a single Accept stream and that a connection
// reaches the host socket of the container that owns the forward. With a
// stream per container, the guest could hand one container's request to the
// other's stream, which rejected it as an unknown forward.
func TestSocketForwardHubRoutesToOwningContainer(t *testing.T) {
	hub, guest := newHubTest(t)

	pathA, acceptedA := hostSocket(t, "a.sock")
	pathB, acceptedB := hostSocket(t, "b.sock")

	fwdA, err := hub.start([]socketForwardEntry{{id: "forward-a", hostPath: pathA}})
	require.NoError(t, err)
	fwdB, err := hub.start([]socketForwardEntry{{id: "forward-b", hostPath: pathB}})
	require.NoError(t, err)

	// Alternate between the two containers' forwards several times: each
	// request must be answered successfully and reach the right socket.
	for i := 0; i < 4; i++ {
		r := guest.connect(t, "stream-b", "forward-b")
		require.Empty(t, r.Error)
		requireAccepted(t, acceptedB, "container B's host socket was not dialed")
		requireNotAccepted(t, acceptedA, "container B's connection reached container A's host socket")

		r = guest.connect(t, "stream-a", "forward-a")
		require.Empty(t, r.Error)
		requireAccepted(t, acceptedA, "container A's host socket was not dialed")
		requireNotAccepted(t, acceptedB, "container A's connection reached container B's host socket")
	}

	require.EqualValues(t, 1, guest.accepts.Load(), "host must run exactly one Accept stream per VM")

	// Once A is gone its forward is refused, and B is unaffected.
	require.NoError(t, fwdA.shutdown())
	r := guest.connect(t, "stream-a2", "forward-a")
	require.Contains(t, r.Error, "unknown forward ID")
	requireNotAccepted(t, acceptedA, "a deleted container's host socket was dialed")

	r = guest.connect(t, "stream-b2", "forward-b")
	require.Empty(t, r.Error)
	requireAccepted(t, acceptedB, "container B stopped working after container A was shut down")

	require.NoError(t, fwdB.shutdown())
	require.NoError(t, fwdB.shutdown(), "shutdown must be idempotent")
	require.EqualValues(t, 1, guest.accepts.Load())
}

// TestSocketForwardHubNoForwards verifies that a container without UDS
// forwards neither gets a forwarder nor opens an Accept stream.
func TestSocketForwardHubNoForwards(t *testing.T) {
	hub, guest := newHubTest(t)

	fwd, err := hub.start(nil)
	require.NoError(t, err)
	require.Nil(t, fwd)
	require.NoError(t, fwd.shutdown())
	require.EqualValues(t, 0, guest.accepts.Load())
}

// TestSocketForwardHubRecreatedContainer verifies that shutting down a
// container's old forwarder does not unregister the forwards of a container
// re-created under the same ID, which have the same identifiers.
func TestSocketForwardHubRecreatedContainer(t *testing.T) {
	hub, guest := newHubTest(t)
	path, accepted := hostSocket(t, "a.sock")

	old, err := hub.start([]socketForwardEntry{{id: "forward-a", hostPath: path}})
	require.NoError(t, err)
	replacement, err := hub.start([]socketForwardEntry{{id: "forward-a", hostPath: path}})
	require.NoError(t, err)

	require.NoError(t, old.shutdown())

	r := guest.connect(t, "stream-a", "forward-a")
	require.Empty(t, r.Error)
	requireAccepted(t, accepted, "re-created container's host socket was not dialed")
	require.NoError(t, replacement.shutdown())
}
