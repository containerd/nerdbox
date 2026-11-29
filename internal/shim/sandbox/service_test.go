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

package sandbox

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	sandboxAPI "github.com/containerd/containerd/api/runtime/sandbox/v1"
	"github.com/containerd/ttrpc"
)

// fakeSandbox is a minimal Sandbox for exercising SandboxService's own
// lifecycle state machine independent of any real VM. The zero value never
// fails; set startErr or stopErr to make Start or Stop fail.
type fakeSandbox struct {
	startErr error
	stopErr  error
	// stops, when non-nil, counts Stop calls.
	stops *int
	// client, when non-nil, is returned by Client and closed by Stop, as
	// a real VM sandbox does.
	client *ttrpc.Client
}

func (f fakeSandbox) Start(context.Context, ...Opt) error { return f.startErr }
func (f fakeSandbox) Stop(context.Context) error {
	if f.stops != nil {
		*f.stops++
	}
	if f.client != nil {
		f.client.Close()
	}
	return f.stopErr
}
func (f fakeSandbox) Client() (*ttrpc.Client, error)                      { return f.client, nil }
func (fakeSandbox) StartStream(context.Context, string) (net.Conn, error) { return nil, nil }
func (fakeSandbox) ReservedDisks() int                                    { return 0 }

// newTestSandboxService builds a SandboxService in the "created" state
// without going through CreateSandbox, which does real filesystem I/O
// (creating a "vm" state dir relative to the process's current directory).
// Setting the fields directly is safe here: this test file is in the same
// package.
func newTestSandboxService(t *testing.T, sb Sandbox) *SandboxService {
	t.Helper()
	sharedFS, err := NewSharedFS(t.TempDir())
	if err != nil {
		t.Fatalf("NewSharedFS: %v", err)
	}
	s := NewSandboxService(sb)
	s.sandboxID = "test-sandbox"
	s.stateDir = t.TempDir()
	s.sharedFS = sharedFS
	s.networkSandbox = NoNetworkSandbox{}
	s.state = stateCreated
	return s
}

// TestStartSandboxAfterStopSandbox verifies that StartSandbox rejects a
// sandbox that has already been stopped, rather than panicking on
// s.networkSandbox.Path() — StopSandbox sets networkSandbox to nil, and
// prior to this test's fix, StartSandbox only rejected the already-ready
// state, not the already-stopped one, so a restart attempt would
// dereference that nil.
func TestStartSandboxAfterStopSandbox(t *testing.T) {
	ctx := context.Background()
	s := newTestSandboxService(t, fakeSandbox{})

	if _, err := s.StartSandbox(ctx, &sandboxAPI.StartSandboxRequest{SandboxID: s.sandboxID}); err != nil {
		t.Fatalf("first StartSandbox: %v", err)
	}
	if _, err := s.StopSandbox(ctx, &sandboxAPI.StopSandboxRequest{SandboxID: s.sandboxID}); err != nil {
		t.Fatalf("StopSandbox: %v", err)
	}

	// This must return a clean error, not panic.
	if _, err := s.StartSandbox(ctx, &sandboxAPI.StartSandboxRequest{SandboxID: s.sandboxID}); err == nil {
		t.Fatal("StartSandbox after StopSandbox: got nil error, want one")
	}
}

// TestShutdownSandboxPropagatesStopError verifies that ShutdownSandbox
// surfaces a StopSandbox failure to the caller instead of unconditionally
// reporting success. A caller that only ever sees success has no signal to
// retry, so a failed VM shutdown would otherwise go unnoticed.
func TestShutdownSandboxPropagatesStopError(t *testing.T) {
	ctx := context.Background()
	wantErr := errors.New("vm stop failed")
	s := newTestSandboxService(t, fakeSandbox{stopErr: wantErr})

	if _, err := s.StartSandbox(ctx, &sandboxAPI.StartSandboxRequest{SandboxID: s.sandboxID}); err != nil {
		t.Fatalf("StartSandbox: %v", err)
	}

	_, err := s.ShutdownSandbox(ctx, &sandboxAPI.ShutdownSandboxRequest{SandboxID: s.sandboxID})
	if err == nil {
		t.Fatal("ShutdownSandbox: got nil error, want one (Sandbox.Stop failed)")
	}
	if !strings.Contains(err.Error(), wantErr.Error()) {
		t.Fatalf("ShutdownSandbox error = %v, want it to mention %q", err, wantErr)
	}
}

// closeCountingNetworkSandbox records how many times it was closed.
type closeCountingNetworkSandbox struct {
	closed int
}

func (*closeCountingNetworkSandbox) Path() string { return "/fake/netns" }
func (n *closeCountingNetworkSandbox) Close() error {
	n.closed++
	return nil
}

// TestShutdownSandboxReleasesResourcesWhenNeverStarted verifies that a
// sandbox whose StartSandbox failed still has the resources CreateSandbox
// allocated released by ShutdownSandbox, without stopping a VM that never
// ran.
func TestShutdownSandboxReleasesResourcesWhenNeverStarted(t *testing.T) {
	ctx := context.Background()
	stops := 0
	s := newTestSandboxService(t, fakeSandbox{startErr: errors.New("vm start failed"), stops: &stops})
	ns := &closeCountingNetworkSandbox{}
	s.networkSandbox = ns

	if _, err := s.StartSandbox(ctx, &sandboxAPI.StartSandboxRequest{SandboxID: s.sandboxID}); err == nil {
		t.Fatal("StartSandbox: got nil error, want the VM start failure")
	}
	if _, err := s.ShutdownSandbox(ctx, &sandboxAPI.ShutdownSandboxRequest{SandboxID: s.sandboxID}); err != nil {
		t.Fatalf("ShutdownSandbox: %v", err)
	}

	if ns.closed != 1 {
		t.Fatalf("network sandbox closed %d times, want 1", ns.closed)
	}
	if stops != 0 {
		t.Fatalf("Sandbox.Stop called %d times for a VM that never started, want 0", stops)
	}
	select {
	case <-s.exitCh:
	default:
		t.Fatal("exitCh not closed: WaitSandbox would block forever on a sandbox that was shut down")
	}

	// The released sandbox must not be startable, and a repeated shutdown
	// must stay a no-op.
	if _, err := s.StartSandbox(ctx, &sandboxAPI.StartSandboxRequest{SandboxID: s.sandboxID}); err == nil {
		t.Fatal("StartSandbox after ShutdownSandbox: got nil error, want one")
	}
	if _, err := s.ShutdownSandbox(ctx, &sandboxAPI.ShutdownSandboxRequest{SandboxID: s.sandboxID}); err != nil {
		t.Fatalf("second ShutdownSandbox: %v", err)
	}
	if ns.closed != 1 {
		t.Fatalf("network sandbox closed %d times after second shutdown, want 1", ns.closed)
	}
}

// TestSandboxExitsWhenVMConnectionLost verifies that losing the TTRPC
// connection to the VM shuts the sandbox down: WaitSandbox returns with a
// non-zero exit status and the sandbox stops reporting ready.
func TestSandboxExitsWhenVMConnectionLost(t *testing.T) {
	ctx := context.Background()
	vmEnd, shimEnd := net.Pipe()
	client := ttrpc.NewClient(shimEnd)
	t.Cleanup(func() { client.Close() })

	stops := 0
	s := newTestSandboxService(t, fakeSandbox{client: client, stops: &stops})
	if _, err := s.StartSandbox(ctx, &sandboxAPI.StartSandboxRequest{SandboxID: s.sandboxID}); err != nil {
		t.Fatalf("StartSandbox: %v", err)
	}

	// The guest end of the connection goes away.
	if err := vmEnd.Close(); err != nil {
		t.Fatalf("closing VM end: %v", err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := s.WaitSandbox(waitCtx, &sandboxAPI.WaitSandboxRequest{SandboxID: s.sandboxID})
	if err != nil {
		t.Fatalf("WaitSandbox: %v (sandbox did not exit after losing the VM connection)", err)
	}
	if resp.ExitStatus != connectionLostExitStatus {
		t.Fatalf("ExitStatus = %d, want %d", resp.ExitStatus, connectionLostExitStatus)
	}

	status, err := s.SandboxStatus(ctx, &sandboxAPI.SandboxStatusRequest{SandboxID: s.sandboxID})
	if err != nil {
		t.Fatalf("SandboxStatus: %v", err)
	}
	if status.State != sandboxStatusNotReady {
		t.Fatalf("State = %q, want %q", status.State, sandboxStatusNotReady)
	}
	// SandboxStatus takes s.mu, so the watcher has finished by now.
	if stops != 1 {
		t.Fatalf("Sandbox.Stop called %d times, want 1", stops)
	}
}

// TestStopSandboxIsNotTreatedAsConnectionLoss verifies that the connection
// closing as part of an orderly StopSandbox is not mistaken for a lost VM.
func TestStopSandboxIsNotTreatedAsConnectionLoss(t *testing.T) {
	ctx := context.Background()
	vmEnd, shimEnd := net.Pipe()
	t.Cleanup(func() { vmEnd.Close() })
	client := ttrpc.NewClient(shimEnd)

	stops := 0
	s := newTestSandboxService(t, fakeSandbox{client: client, stops: &stops})
	if _, err := s.StartSandbox(ctx, &sandboxAPI.StartSandboxRequest{SandboxID: s.sandboxID}); err != nil {
		t.Fatalf("StartSandbox: %v", err)
	}
	if _, err := s.StopSandbox(ctx, &sandboxAPI.StopSandboxRequest{SandboxID: s.sandboxID}); err != nil {
		t.Fatalf("StopSandbox: %v", err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := client.UserOnCloseWait(waitCtx); err != nil {
		t.Fatalf("client did not close: %v", err)
	}
	resp, err := s.WaitSandbox(waitCtx, &sandboxAPI.WaitSandboxRequest{SandboxID: s.sandboxID})
	if err != nil {
		t.Fatalf("WaitSandbox: %v", err)
	}
	if resp.ExitStatus != 0 {
		t.Fatalf("ExitStatus = %d, want 0 for an orderly stop", resp.ExitStatus)
	}
	if stops != 1 {
		t.Fatalf("Sandbox.Stop called %d times, want 1", stops)
	}
}

// TestSandboxStoppedWhenVMConnectionLostAndStopFails verifies that a failed
// VM stop does not leave a sandbox whose connection is gone reported ready.
func TestSandboxStoppedWhenVMConnectionLostAndStopFails(t *testing.T) {
	ctx := context.Background()
	vmEnd, shimEnd := net.Pipe()
	client := ttrpc.NewClient(shimEnd)
	t.Cleanup(func() { client.Close() })

	s := newTestSandboxService(t, fakeSandbox{client: client, stopErr: errors.New("vm stop failed")})
	if _, err := s.StartSandbox(ctx, &sandboxAPI.StartSandboxRequest{SandboxID: s.sandboxID}); err != nil {
		t.Fatalf("StartSandbox: %v", err)
	}
	if err := vmEnd.Close(); err != nil {
		t.Fatalf("closing VM end: %v", err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := s.WaitSandbox(waitCtx, &sandboxAPI.WaitSandboxRequest{SandboxID: s.sandboxID}); err != nil {
		t.Fatalf("WaitSandbox: %v", err)
	}
	status, err := s.SandboxStatus(ctx, &sandboxAPI.SandboxStatusRequest{SandboxID: s.sandboxID})
	if err != nil {
		t.Fatalf("SandboxStatus: %v", err)
	}
	if status.State != sandboxStatusNotReady {
		t.Fatalf("State = %q, want %q", status.State, sandboxStatusNotReady)
	}
}
