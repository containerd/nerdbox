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
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/containerd/containerd/api/types"
	"github.com/containerd/continuity/fs"
	"github.com/containerd/log"
	"github.com/opencontainers/runtime-spec/specs-go"

	socketforward "github.com/containerd/nerdbox/api/services/socketforward/v1"
	"github.com/containerd/nerdbox/internal/shim/sandbox"
	"github.com/containerd/nerdbox/internal/shim/task/bundle"
)

// socketForwardEntry describes a single UDS socket forward. The host-side
// socket is the target service; the container-side path is the listener
// socket created by vminitd so that container processes can connect to it.
type socketForwardEntry struct {
	// id is an opaque identifier for this forward, derived from
	// SHA256(containerID + ":" + destination). It is passed to vminitd so
	// the VM can reference the forward without knowing the host-side path.
	// The container ID is included so that the same socket mount on two
	// different containers within the same VM gets a distinct identifier.
	id string
	// hostPath is the path of the UNIX socket on the host. This value is
	// only used by the shim (host side) and is never sent to the VM.
	hostPath string
	// vmPath is the path of the UNIX listener socket in the VM's root
	// filesystem, set to /run/socketfwd/{id}.sock. It is the source of the
	// OCI bind mount that makes the socket visible inside the container at
	// containerPath. vminitd creates the socket here before container
	// creation so that crun can complete the bind mount.
	vmPath string
	// containerPath is the user-specified destination: where the socket
	// appears inside the container rootfs.
	containerPath string
	mode          uint32
	uid           uint32
	gid           uint32
}

// socketForwardsProvider parses OCI mounts with type "uds" and generates the
// init args and sandbox options needed for socket forwarding.
type socketForwardsProvider struct {
	// containerID must be set before calling FromBundle.
	containerID string
	entries     []socketForwardEntry
}

// FromBundle rewrites UDS mounts (type "uds") in the OCI bundle spec to
// ordinary bind mounts that crun can process. Non-UDS mounts are left
// untouched.
//
// UDS mount fields:
//   - Source: host-side UNIX socket path (the target service)
//   - Destination: container-side UNIX socket path
//   - Options: none, or uid=<numeric UID>,gid=<numeric GID> to create a
//     private (0600) guest listener owned by that user and group
//
// Each UDS mount is replaced in-place with a bind mount whose source is
// vmPath (/run/socketfwd/{id}.sock) and whose destination is the original
// container-side path. vminitd creates the listener socket at vmPath before
// container creation so that crun can complete the bind mount.
func (p *socketForwardsProvider) FromBundle(ctx context.Context, b *bundle.Bundle) error {
	for i, m := range b.Spec.Mounts {
		if m.Type != "uds" {
			continue
		}

		entry, err := parseUDSMount(p.containerID, m)
		if err != nil {
			return fmt.Errorf("parsing uds mount for %q: %w", m.Destination, err)
		}

		b.Spec.Mounts[i] = specs.Mount{
			Destination: entry.containerPath,
			Type:        "bind",
			Source:      entry.vmPath,
			Options:     []string{"bind"},
		}

		log.G(ctx).WithFields(log.Fields{
			"forward_id":  entry.id,
			"source":      entry.hostPath,
			"destination": entry.containerPath,
			"vm_path":     entry.vmPath,
		}).Debug("socketforward: added bind mount for UDS forward")

		p.entries = append(p.entries, entry)
	}
	return nil
}

func parseUDSMount(containerID string, m specs.Mount) (socketForwardEntry, error) {
	if m.Source == "" {
		return socketForwardEntry{}, fmt.Errorf("source (host path) is required")
	}
	if m.Destination == "" {
		return socketForwardEntry{}, fmt.Errorf("destination (container path) is required")
	}
	var mode uint32
	var uid, gid uint32
	if len(m.Options) != 0 {
		if len(m.Options) != 2 || !strings.HasPrefix(m.Options[0], "uid=") || !strings.HasPrefix(m.Options[1], "gid=") {
			return socketForwardEntry{}, fmt.Errorf("unknown option %q", strings.Join(m.Options, ", "))
		}
		parsedUID, err := strconv.ParseUint(strings.TrimPrefix(m.Options[0], "uid="), 10, 32)
		if err != nil {
			return socketForwardEntry{}, fmt.Errorf("invalid guest socket UID: %w", err)
		}
		if parsedUID == uint64(^uint32(0)) {
			return socketForwardEntry{}, fmt.Errorf("invalid guest socket UID: reserved chown no-change value")
		}
		parsedGID, err := strconv.ParseUint(strings.TrimPrefix(m.Options[1], "gid="), 10, 32)
		if err != nil {
			return socketForwardEntry{}, fmt.Errorf("invalid guest socket GID: %w", err)
		}
		if parsedGID == uint64(^uint32(0)) {
			return socketForwardEntry{}, fmt.Errorf("invalid guest socket GID: reserved chown no-change value")
		}
		mode, uid, gid = 0600, uint32(parsedUID), uint32(parsedGID)
	}

	hash := sha256.Sum256([]byte(containerID + ":" + m.Destination))
	return socketForwardEntry{
		id:            fmt.Sprintf("%x", hash),
		hostPath:      m.Source,
		vmPath:        fmt.Sprintf("/run/socketfwd/%x.sock", hash),
		containerPath: m.Destination,
		mode:          mode,
		uid:           uid,
		gid:           gid,
	}, nil
}

// CreateRootfsPlaceholders creates empty regular files for each UDS mount
// destination inside sourceRootfs.  The OCI runtime requires the bind mount
// destination to already exist as a file; since the container's rootfs is
// mounted read-only, the placeholders must be present in the source before
// the mount is applied.
//
// entry.containerPath is an OCI mount destination and is normally absolute
// (e.g. "/run/shared.sock"); it may also contain ".." components. Both
// fs.RootPath (rather than a plain filepath.Join, which would resolve
// ".." components and could walk right out of sourceRootfs) and symlinks
// already present inside sourceRootfs are resolved safely so the
// placeholder can never be created outside sourceRootfs.
//
// Errors are logged but not returned: a missing placeholder will cause the
// OCI runtime to fail at container creation, which is reported there.
func (p *socketForwardsProvider) CreateRootfsPlaceholders(ctx context.Context, sourceRootfs string) {
	for _, entry := range p.entries {
		destInRootfs, err := fs.RootPath(sourceRootfs, entry.containerPath)
		if err != nil {
			log.G(ctx).WithError(err).WithField("path", entry.containerPath).
				Warn("socketforward: failed to resolve UDS mount placeholder path")
			continue
		}
		if err := os.MkdirAll(filepath.Dir(destInRootfs), 0o755); err != nil {
			log.G(ctx).WithError(err).WithField("path", destInRootfs).
				Warn("socketforward: failed to create parent dirs for UDS mount placeholder")
			continue
		}
		f, err := os.OpenFile(destInRootfs, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil && !os.IsExist(err) {
			log.G(ctx).WithError(err).WithField("path", destInRootfs).
				Warn("socketforward: failed to create UDS mount placeholder")
			continue
		}
		if err == nil {
			f.Close()
		}
	}
}

// udsPlaceholderSource returns the writable directory where UDS mount
// placeholder files must be created for a container whose rootfs is
// assembled from rootfsMounts, and whether that directory is available
// before SharedFS.ShareRootfs assembles the rootfs (beforeAssembly) or only
// after (i.e. assembledRootfs, the host path SharedFS.RootfsHostPath
// returns once ShareRootfs has run).
//
// mountutil.All mounts every entry in rootfsMounts, but only the *last*
// entry ends up at the final assembled path — every other entry (lower
// layers, ext4 scratch devices, etc.) is mounted elsewhere purely to feed
// that last mount (e.g. as overlay lowerdir/upperdir sources). So the only
// mount spec that can tell us anything about the assembled rootfs itself is
// the last one:
//
//   - If it is a plain "bind" mount with the "ro" option, ShareRootfs will
//     mount its Source read-only at the assembled path, so placeholders
//     must be written into that still-writable Source *before* ShareRootfs
//     runs — writing into the assembled path afterward would fail with
//     EROFS.
//   - Otherwise — an overlay/erofs assembly with a writable upperdir, a
//     plain writable bind, or anything else mountutil.All supports — the
//     assembled path itself stays writable, and is in fact the *only*
//     correct target: for a multi-entry rootfs (the common overlay/erofs
//     case) no single entry's Source is the final tree, only the assembled
//     mountpoint is.
func udsPlaceholderSource(rootfsMounts []*types.Mount, assembledRootfs string) (path string, beforeAssembly bool) {
	if len(rootfsMounts) > 0 {
		last := rootfsMounts[len(rootfsMounts)-1]
		if last.Type == "bind" && last.Source != "" && slices.Contains(last.Options, "ro") {
			return last.Source, true
		}
	}
	return assembledRootfs, false
}

// bindSockets calls the Bind RPC on the VM to set up socket forward
// listener sockets. This must be called before container creation so that
// crun can bind-mount the listener sockets into the container.
func bindSockets(ctx context.Context, sb sandbox.Sandbox, entries []socketForwardEntry) error {
	if len(entries) == 0 {
		return nil
	}

	vmc, err := sb.Client()
	if err != nil {
		return fmt.Errorf("getting ttrpc client for socket forwarding: %w", err)
	}

	sockets := make([]*socketforward.Socket, 0, len(entries))
	for _, e := range entries {
		sockets = append(sockets, &socketforward.Socket{
			ForwardID:  e.id,
			SocketPath: e.vmPath,
			Mode:       e.mode,
			Uid:        e.uid,
			Gid:        e.gid,
		})
	}
	if _, err := socketforward.NewTTRPCSocketForwardClient(vmc).Bind(ctx, &socketforward.BindRequest{Sockets: sockets}); err != nil {
		return fmt.Errorf("bind RPC: %w", err)
	}
	return nil
}

// socketForwarder manages active UDS socket forwarding for a single container.
// It is started after the container is created and runs for the container
// lifetime.
type socketForwarder struct {
	sb          sandbox.Sandbox
	containerID string
	// entries maps a forward identifier to its entry.
	entries map[string]socketForwardEntry
	// closeCh is closed when the socket forwarder is shutting down.
	closeCh chan struct{}
}

// startSocketForwarding creates a socketForwarder and starts the Accept loop
// for forwarded connection notifications from the VM.
func startSocketForwarding(ctx context.Context, sb sandbox.Sandbox, containerID string, entries []socketForwardEntry) (*socketForwarder, error) {
	fwd := &socketForwarder{
		sb:          sb,
		containerID: containerID,
		entries:     make(map[string]socketForwardEntry, len(entries)),
		closeCh:     make(chan struct{}),
	}

	vmc, err := sb.Client()
	if err != nil {
		return nil, fmt.Errorf("getting ttrpc client for socket forwarding: %w", err)
	}
	sfClient := socketforward.NewTTRPCSocketForwardClient(vmc)

	for _, e := range entries {
		fwd.entries[e.id] = e
	}

	go fwd.acceptLoop(ctx, sb, sfClient)

	return fwd, nil
}

// acceptLoop connects to the Accept stream and dispatches forwarded
// connection notifications from the VM.
func (fwd *socketForwarder) acceptLoop(ctx context.Context, sb sandbox.Sandbox, sfClient socketforward.TTRPCSocketForwardClient) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := sfClient.Accept(ctx)
	if err != nil {
		log.G(ctx).WithError(err).Error("socketforward: Accept RPC failed")
		return
	}

	results := make(chan *socketforward.ConnectResult, 64)
	go func() {
		for {
			select {
			case r, ok := <-results:
				if !ok {
					return
				}
				if err := stream.Send(r); err != nil {
					log.G(ctx).WithError(err).Error("socketforward: sending ConnectResult")
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	go func() {
		for {
			req, err := stream.Recv()
			if err != nil {
				if !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
					log.G(ctx).WithError(err).Error("socketforward: Accept stream error")
				}
				return
			}
			select {
			case results <- fwd.handleConnection(ctx, sb, req):
			case <-fwd.closeCh:
				return
			}

		}
	}()

	<-fwd.closeCh
}

func (fwd *socketForwarder) handleConnection(ctx context.Context, sb sandbox.Sandbox, req *socketforward.ConnectRequest) *socketforward.ConnectResult {
	// Resolve the host path from local state. The VM only supplies the
	// forward identifier; the host never trusts a path from the VM.
	entry, ok := fwd.entries[req.ForwardID]
	if !ok {
		log.G(ctx).WithField("forward_id", req.ForwardID).Error("socketforward: unknown forward ID from VM")
		return &socketforward.ConnectResult{
			StreamID: req.StreamID,
			Error:    fmt.Sprintf("unknown forward ID: %s", req.ForwardID),
		}
	}

	log.G(ctx).WithFields(log.Fields{
		"stream_id":  req.StreamID,
		"forward_id": req.ForwardID,
		"host_path":  entry.hostPath,
	}).Debug("socketforward: new forwarded connection")

	// Dial the host-side target socket.
	hostConn, err := net.Dial("unix", entry.hostPath)
	if err != nil {
		log.G(ctx).WithError(err).WithField("host_path", entry.hostPath).Error("socketforward: failed to dial host socket")
		return &socketforward.ConnectResult{
			StreamID: req.StreamID,
			Error:    "failed to dial host socket",
		}
	}

	// Open a vsock stream so the VM side can associate it with the pending
	// connection and start relaying.
	vsockConn, err := sb.StartStream(ctx, req.StreamID)
	if err != nil {
		log.G(ctx).WithError(err).WithField("stream_id", req.StreamID).Error("socketforward: failed to open vsock stream")
		hostConn.Close()
		return &socketforward.ConnectResult{StreamID: req.StreamID, Error: err.Error()}
	}

	go relay(hostConn, vsockConn, fwd.closeCh)

	return &socketforward.ConnectResult{StreamID: req.StreamID}
}

// relay copies data bidirectionally between two connections until one side
// closes or errors. Both connections are closed when done.
func relay(a, b io.ReadWriteCloser, closeCh <-chan struct{}) {
	done := make(chan struct{}, 2)
	relayDone := make(chan struct{})
	cp := func(dst io.Writer, src io.Reader) {
		io.Copy(dst, src)
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-closeCh:
			a.Close()
			b.Close()
		case <-relayDone:
		}
	}()

	<-done // one side finished
	a.Close()
	b.Close()
	<-done // wait for the other
	close(relayDone)
	<-watcherDone
}

func (fwd *socketForwarder) shutdown() error {
	if fwd == nil {
		return nil
	}
	select {
	case <-fwd.closeCh:
		// already closed
	default:
		close(fwd.closeCh)
	}
	return nil
}
