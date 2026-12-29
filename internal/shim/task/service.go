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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	eventstypes "github.com/containerd/containerd/api/events"
	taskAPI "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/containerd/api/types"
	runcOptions "github.com/containerd/containerd/api/types/runc/options"
	"github.com/containerd/containerd/v2/core/runtime"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	ptypes "github.com/containerd/containerd/v2/pkg/protobuf/types"
	"github.com/containerd/containerd/v2/pkg/shim"
	"github.com/containerd/containerd/v2/pkg/shutdown"
	"github.com/containerd/containerd/v2/pkg/stdio"
	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/containerd/log"
	"github.com/containerd/ttrpc"
	"github.com/containerd/typeurl/v2"

	bundleAPI "github.com/containerd/nerdbox/api/services/bundle/v1"
	mountAPI "github.com/containerd/nerdbox/api/services/mount/v1"
	"github.com/containerd/nerdbox/api/services/vmevents/v1"
	"github.com/containerd/nerdbox/internal/nwcfg"
	"github.com/containerd/nerdbox/internal/shim/sandbox"
	"github.com/containerd/nerdbox/internal/shim/task/bundle"
)

var empty = &ptypes.Empty{}

// guestRuncOptions constructs a fresh runc Options message containing only the
// fields that are meaningful inside the VM guest, and returns it as a
// marshalled Any suitable for forwarding to vminitd.
//
// The runc Options proto conflates two distinct concerns:
//
//   - Host-side shim configuration: ShimCgroup, IoUid, IoGid, BinaryName, Root,
//     and TaskApiAddress. These reference host UID/GID values and host filesystem
//     paths and have no meaning inside the VM.
//
//   - Guest-side container configuration: NoPivotRoot, NoNewKeyring.
//     These affect how the OCI runtime inside the VM sets up the container
//     and are forwarded.
//
// Fields that are explicitly not forwarded, with a warning logged if set:
//
//   - SystemdCgroup: the VM has no systemd; the in-guest crun always uses the
//     cgroupsv2 fs driver.
//   - CriuImagePath / CriuWorkPath: host filesystem paths for checkpoint images;
//     checkpoint/restore is coordinated at the VM level by the shim.
//
// A new Options message is always constructed rather than filtering the incoming
// one, so that any unrecognised or future fields default to zero inside the guest.
// If opts is nil or empty, an empty Options is returned (zero values).
// If opts is not a runc Options message an error is returned; the shim knows the
// guest runtime and passing through an opaque blob would be unsafe.
func guestRuncOptions(ctx context.Context, opts *ptypes.Any) (*ptypes.Any, error) {
	out := &runcOptions.Options{}

	if opts.GetTypeUrl() != "" {
		v, err := typeurl.UnmarshalAny(opts)
		if err != nil {
			return nil, fmt.Errorf("%w: failed to decode task options: %w", errdefs.ErrInvalidArgument, err)
		}
		src, ok := v.(*runcOptions.Options)
		if !ok {
			return nil, fmt.Errorf("%w: unsupported options type %T, guest runtime only supports runc options", errdefs.ErrInvalidArgument, v)
		}

		// Allow-listed fields that are meaningful inside the VM.
		out.NoPivotRoot = src.NoPivotRoot
		out.NoNewKeyring = src.NoNewKeyring

		// Warn about fields that were set but will not be forwarded, so the
		// caller knows the guest will not honour them.
		if src.SystemdCgroup {
			log.G(ctx).Warn("task options: SystemdCgroup ignored — the VM guest has no systemd; crun uses the cgroupsv2 fs driver")
		}
		if src.CriuImagePath != "" {
			log.G(ctx).WithField("criu_image_path", src.CriuImagePath).Warn("task options: CriuImagePath ignored — checkpoint/restore is coordinated at the VM level")
		}
		if src.CriuWorkPath != "" {
			log.G(ctx).WithField("criu_work_path", src.CriuWorkPath).Warn("task options: CriuWorkPath ignored — checkpoint/restore is coordinated at the VM level")
		}
	}

	a, err := typeurl.MarshalAny(out)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal guest runc options: %w", err)
	}
	return typeurl.MarshalProto(a), nil
}

// NewTaskService creates a new instance of a task service
func NewTaskService(ctx context.Context, svc *sandbox.SandboxService, publisher shim.Publisher, sd shutdown.Service) (taskAPI.TTRPCTaskService, error) {
	var debug bool
	if opts, ok := ctx.Value(shim.OptsKey{}).(shim.Opts); ok {
		debug = opts.Debug
	}

	s := &service{
		context:          ctx,
		sb:               svc,
		svc:              svc,
		events:           make(chan any, 128),
		containers:       make(map[string]*container),
		socketForwards:   newSocketForwardHub(svc),
		debug:            debug,
		initiateShutdown: sd.Shutdown,
		shutdownDone:     sd.Done(),
		shutdownErr:      sd.Err,
	}
	sd.RegisterCallback(s.shutdown)

	if address, err := shim.ReadAddress("address"); err == nil {
		sd.RegisterCallback(func(context.Context) error {
			return shim.RemoveSocket(address)
		})
	}

	go s.forward(ctx, publisher)

	return s, nil
}

type container struct {
	ioShutdown func(context.Context) error
	// ioDone is closed when the host-side copy goroutines for the init
	// process have fully drained output to the destination FIFO.
	ioDone <-chan struct{}
	// stdinEOF, when non-nil, releases the host's own write reference on
	// the process' stdin (the O_WRONLY FIFO handle on Unix; the
	// reconnect-on-detach loop on Windows). It does not stop or truncate
	// the copy: the host stdin goroutine keeps draining until stdin
	// reaches a real EOF, and only then sends OP_SHUTDOWN(SEND) in-order
	// on the stdin stream. Called by CloseIO instead of forwarding the RPC
	// out-of-band, guaranteeing the EOF arrives after all in-flight stdin
	// bytes, and by container teardown as a safety net for callers that
	// never issue CloseIO.
	stdinEOF func() error

	// forwarder is this container's registration with the service's
	// socketForwardHub; nil when the container has no UDS forwards.
	forwarder *socketForwarder

	execShutdowns map[string]func(context.Context) error
	// execIODone holds the ioDone channel for each exec's host-side copy
	// goroutines. The host Wait handler blocks on this before returning so
	// that all output bytes are guaranteed to be in the destination FIFO
	// before the caller can issue Delete.
	execIODone map[string]<-chan struct{}
	// execStdinEOF holds the in-band stdin EOF sender per exec ID.
	execStdinEOF map[string]func() error

	// sharedFSID, when non-empty, is the container ID to unshare from the
	// sandbox SharedFS on Delete. Set only on the sandboxed path.
	sharedFSID string
}

// shutdown shuts down the container's IO streams, socket forwarding, and all
// exec IO streams.
func (c *container) shutdown(ctx context.Context) error {
	var errs []error
	if c.ioShutdown != nil {
		if err := c.ioShutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("io shutdown: %w", err))
		}
	}
	if c.forwarder != nil {
		if err := c.forwarder.shutdown(); err != nil {
			errs = append(errs, fmt.Errorf("socket forward shutdown: %w", err))
		}
	}
	for execID, ioShutdown := range c.execShutdowns {
		if err := ioShutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("exec %q io shutdown: %w", execID, err))
		}
	}
	return errors.Join(errs...)
}

// service is the shim implementation of a remote shim over GRPC
type service struct {
	mu sync.Mutex
	// lifecycleMu serializes initial-task creation with Shutdown. A shim service
	// must not admit another VM-backed initial task once it is retiring.
	lifecycleMu sync.Mutex
	retiring    bool

	// sb is the sandbox instance used to run the container (VM lifecycle +
	// TTRPC client). For the sandbox API path this is the SandboxService;
	// for the legacy single-container path it is a plain vm sandbox.
	sb sandbox.Sandbox

	// svc is the full SandboxService. It is non-nil when using the containerd
	// sandbox API path, and nil on the legacy single-container path.
	svc *sandbox.SandboxService

	context context.Context
	events  chan any

	containers map[string]*container

	// socketForwards dispatches forwarded UNIX socket connections from the
	// VM to the container that owns each forward.
	socketForwards *socketForwardHub

	// eventStreamOnce ensures the VM event stream is started exactly once,
	// regardless of how many containers are created in a sandboxed VM.
	eventStreamOnce sync.Once

	debug                bool
	initiateShutdown     func()
	initiateShutdownOnce sync.Once
	shutdownDone         <-chan struct{}
	shutdownErr          func() error
}

func (s *service) shutdown(ctx context.Context) error {
	s.lifecycleMu.Lock()
	s.retiring = true
	s.lifecycleMu.Unlock()

	// Detach all containers from tracking under the lock, then shut them down
	// outside of it. Each container shutdown can block until its host-side
	// copy goroutines drain and stdin reaches a real EOF (up to a 30 s ceiling
	// per process), so holding s.mu across them would stall every concurrent
	// RPC. Clearing the map first means no other RPC can reach a container we
	// are tearing down.
	s.mu.Lock()
	containers := s.containers
	s.containers = make(map[string]*container)
	s.mu.Unlock()

	var errs []error
	for id, c := range containers {
		if err := c.shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("container %q shutdown: %w", id, err))
		}
	}
	s.socketForwards.shutdown()

	// When using the containerd sandbox API (svc != nil and sandboxed), the
	// SandboxService owns VM lifetime. ShutdownSandbox will be called by the
	// sandbox controller, which triggers VM stop and SharedFS cleanup there.
	// We only stop the VM ourselves on the legacy single-container path
	// (svc == nil or not yet sandboxed via the API).
	sandboxOwned := s.svc != nil && s.svc.IsSandboxed()

	if s.sb != nil && !sandboxOwned {
		// Unmount all block volumes inside the guest before stopping the VM,
		// to flush ext4 journals and dirty pages to the virtio-blk devices.
		// Best-effort with a short retry for transient EBUSY.
		if vmc, err := s.sb.Client(); err != nil {
			log.G(ctx).WithError(err).Warn("failed to get VM client; skipping unmount of block volumes before VM shutdown")
		} else {
			if err := unmountAllWithRetry(ctx, mountAPI.NewTTRPCMountClient(vmc)); err != nil {
				log.G(ctx).WithError(err).Warn("failed to unmount all block volumes before VM shutdown")
			}
		}

		if err := s.sb.Stop(ctx); err != nil {
			errs = append(errs, fmt.Errorf("sandbox shutdown: %w", err))
		}
	}

	// Remove the rootfs directory on Windows so containerd's bundle cleanup
	// doesn't attempt a bind filter unmount (no-op on other platforms).
	removeRootfsDir(ctx)

	// Signal last event and stop forwarding
	s.events <- nil

	return errors.Join(errs...)
}

// unmountAllWithRetry asks the guest to unmount all tracked mounts, retrying
// briefly on transient failures (e.g. EBUSY). Permanent errors — including
// Unimplemented, connection errors, and context cancellation — stop the
// retry immediately.
func unmountAllWithRetry(ctx context.Context, mc mountAPI.TTRPCMountService) error {
	for {
		_, err := mc.UnmountAll(ctx, &mountAPI.UnmountAllRequest{})
		if err == nil {
			return nil
		}
		// Convert gRPC/TTRPC status errors to errdefs so IsNotImplemented works.
		native := errgrpc.ToNative(err)
		// Stop immediately on permanent errors: connection gone or method not
		// implemented. Only retry transient errors (e.g. EBUSY from the guest).
		if errors.Is(err, ttrpc.ErrClosed) || errors.Is(err, io.EOF) ||
			errdefs.IsNotImplemented(native) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Create a new initial process and container with the underlying OCI runtime
func (s *service) Create(ctx context.Context, r *taskAPI.CreateTaskRequest) (_ *taskAPI.CreateTaskResponse, err error) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.retiring {
		return nil, errgrpc.ToGRPC(fmt.Errorf("shim is shutting down: %w", errdefs.ErrUnavailable))
	}

	log.G(ctx).WithFields(log.Fields{
		"container_id": r.ID,
		"bundle":       r.Bundle,
		"rootfs":       r.Rootfs,
		"stdin":        r.Stdin,
		"stdout":       r.Stdout,
		"stderr":       r.Stderr,
	}).Info("creating container task")

	if r.Checkpoint != "" || r.ParentCheckpoint != "" {
		return nil, errgrpc.ToGRPC(fmt.Errorf("checkpoints not supported: %w", errdefs.ErrNotImplemented))
	}

	// When the containerd sandbox API is in use (svc.IsSandboxed()), the VM
	// is already running (StartSandbox booted it). We skip VM boot and use
	// the shared filesystem to serve the container rootfs. On the legacy
	// single-container path, we boot the VM here as before.
	if s.svc != nil && s.svc.IsSandboxed() {
		return s.createSandboxedContainer(ctx, r)
	}
	return s.createLegacyContainer(ctx, r)
}

// createSandboxedContainer handles Task.Create for a member container of an
// already-running sandbox VM. It resolves the rootfs on the host via the
// SharedFS (which exposes it into the VM over virtiofs), then drives the
// guest bundle/mount/task RPCs.
func (s *service) createSandboxedContainer(ctx context.Context, r *taskAPI.CreateTaskRequest) (_ *taskAPI.CreateTaskResponse, err error) {
	presetup := time.Now()

	// Only guest-safe runc options are forwarded, exactly as on the legacy
	// path: the caller's options carry host-side IDs and paths. Checked
	// first so that invalid options are rejected before anything is set up.
	guestOpts, err := guestRuncOptions(ctx, r.Options)
	if err != nil {
		return nil, errgrpc.ToGRPC(fmt.Errorf("invalid task options: %w", err))
	}

	fs := s.svc.FS()
	if fs == nil {
		return nil, errgrpc.ToGRPC(fmt.Errorf("sandbox shared filesystem not initialised: %w", errdefs.ErrFailedPrecondition))
	}

	// Fetch the pod's CRI config (if any) once up front so the transformers
	// below can use it. A nil/error result is never fatal here: pod config
	// is a best-effort, CRI-specific enhancement (DNS, hostname), not
	// something Task.Create can require — shimtest, `ctr` sandboxes, and
	// any other non-CRI caller never provide one at all.
	podCfg, err := decodePodSandboxConfig(s.svc.Options())
	if err != nil {
		log.G(ctx).WithError(err).Warn("failed to parse sandbox options as PodSandboxConfig; continuing without pod-level DNS/hostname config")
	}

	// Fetched here (rather than where the VM client is otherwise obtained
	// further below) because sanitizeNamespaces, run as part of bundle.Load
	// next, may need it to call the guest's SharedResources service if this
	// container's spec asks to share any namespace.
	vmc, err := s.sb.Client()
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	sharedRes := &sharedResources{client: vmc, sandboxID: s.svc.SandboxID()}

	// Load the OCI bundle and apply per-container transformers.
	var (
		ctrNetCfg ctrNetConfig
		devShm    = shareDevShmMounter{containerID: r.ID, getDevShmFn: sharedRes.getDevShm}
		svm       = sandboxVolumeMounter{fs: fs, containerID: r.ID}
		blockM    blockMounter
		sfpr      = socketForwardsProvider{containerID: r.ID}
	)

	// For the sandboxed path we use a dummy disk allocator since block
	// devices cannot be hotplugged. ext4 volumes are still supported via
	// the legacy path only.
	da := newDiskAllocator(s.sb.ReservedDisks())

	b, err := bundle.Load(ctx, r.Bundle,
		svm.FromBundle,
		// Must run after svm.FromBundle: svm only rewrites mounts that
		// already have Type "bind", and a /dev/shm mount is still "tmpfs"
		// until this runs, so the two never touch the same mount.
		devShm.FromBundle,
		ctrNetCfg.fromBundle,
		sfpr.FromBundle,
		func(ctx context.Context, b *bundle.Bundle) error {
			// fallbackToHostRC (copy the host's own resolv.conf) only makes
			// sense when this container has no dedicated NIC and so relies
			// on TSI for connectivity: with a NIC, the container has its
			// own real guest-side network stack and should get a
			// network-appropriate resolver, not the host's. ctrNetCfg is
			// already populated here — ctrNetCfg.fromBundle runs earlier in
			// this same transformer chain.
			return addResolvConf(ctx, b, len(ctrNetCfg.Networks) == 0, podCfg.GetDnsConfig())
		},
		func(ctx context.Context, b *bundle.Bundle) error {
			return addHostname(ctx, b, podCfg.GetHostname())
		},
		func(ctx context.Context, b *bundle.Bundle) error {
			return addSysctls(ctx, b, podCfg.GetLinux().GetSysctls())
		},
		func(ctx context.Context, b *bundle.Bundle) error {
			return sanitizeNamespaces(ctx, b, len(ctrNetCfg.Networks) > 0, sharedRes.get)
		},
		clearApparmorProfile,
	)
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}

	// UDS mounts are rewritten to bind mounts whose source is a socket
	// file inside the VM and whose destination is a path in the container
	// rootfs (e.g. /run/shared.sock). The OCI runtime requires the
	// destination to already exist as a regular file. See
	// udsPlaceholderSource's doc comment for why the correct target
	// depends on the shape of r.Rootfs: a read-only bind needs its
	// placeholder written to the still-writable Source before ShareRootfs
	// mounts it read-only; anything else (in particular the common
	// overlay/erofs assembly) needs it written to the assembled rootfs
	// itself, which is only available after ShareRootfs runs.
	placeholderSrc, placeholderBeforeAssembly := udsPlaceholderSource(r.Rootfs, fs.RootfsHostPath(r.ID))
	if placeholderBeforeAssembly {
		sfpr.CreateRootfsPlaceholders(ctx, placeholderSrc)
	}

	// Assemble the container rootfs on the host inside the shared dir.
	guestRootfs, err := fs.ShareRootfs(ctx, r.ID, r.Rootfs)
	if err != nil {
		fs.Unshare(ctx, r.ID) //nolint:errcheck
		return nil, errgrpc.ToGRPC(fmt.Errorf("share rootfs for %s: %w", r.ID, err))
	}

	if !placeholderBeforeAssembly {
		sfpr.CreateRootfsPlaceholders(ctx, placeholderSrc)
	}

	nwJSON, err := json.Marshal(ctrNetCfg)
	if err != nil {
		fs.Unshare(ctx, r.ID) //nolint:errcheck
		return nil, errgrpc.ToGRPC(fmt.Errorf("marshal container network config: %w", err))
	}
	b.AddExtraFile(nwcfg.Filename, nwJSON)

	// Process ext4 volume mounts in the OCI spec. Note: hotplug is not
	// supported so ext4 volumes are not usable in sandboxed mode; FromBundle
	// will return no-op if there are no ext4 mounts.
	if err := blockM.FromBundle(ctx, b, r.ID, &da); err != nil {
		fs.Unshare(ctx, r.ID) //nolint:errcheck
		return nil, errgrpc.ToGRPC(err)
	}

	// vmc was already fetched above (sharedRes needs it before bundle.Load
	// runs).

	// Start the VM event stream exactly once for this sandbox (subsequent
	// containers in the same VM reuse the same stream).
	s.startVMEventStream(vmc)

	bundleFiles, err := b.Files()
	if err != nil {
		fs.Unshare(ctx, r.ID) //nolint:errcheck
		return nil, errgrpc.ToGRPC(err)
	}

	bundleService := bundleAPI.NewTTRPCBundleClient(vmc)
	br, err := bundleService.Create(ctx, &bundleAPI.CreateRequest{
		ID:    r.ID,
		Files: bundleFiles,
	})
	if err != nil {
		fs.Unshare(ctx, r.ID) //nolint:errcheck
		return nil, errgrpc.ToGRPC(err)
	}

	// Tell the guest to bind-mount the assembled rootfs from the shared
	// virtiofs into the bundle rootfs location. Bind-mount volumes need no
	// entry here: sandboxVolumeMounter already exposed them inside the same
	// "containers" virtiofs share that guestRootfs lives in, so the guest
	// sees their content without any extra guest-side mount step.
	var mountSpecs []*mountAPI.MountSpec
	mountSpecs = append(mountSpecs, &mountAPI.MountSpec{
		Type:    "bind",
		Source:  guestRootfs,
		Target:  br.Bundle + "/rootfs",
		Options: []string{"rbind"},
	})
	for _, m := range blockM.VmMounts() {
		mountSpecs = append(mountSpecs, &mountAPI.MountSpec{
			Type:    m.Type,
			Source:  m.Source,
			Target:  m.Target,
			Options: m.Options,
		})
	}

	mc := mountAPI.NewTTRPCMountClient(vmc)
	if _, err := mc.MountAll(ctx, &mountAPI.MountAllRequest{Mounts: mountSpecs}); err != nil {
		fs.Unshare(ctx, r.ID) //nolint:errcheck
		return nil, errgrpc.ToGRPC(fmt.Errorf("guest MountAll: %w", err))
	}

	rio := stdio.Stdio{
		Stdin:    r.Stdin,
		Stdout:   r.Stdout,
		Stderr:   r.Stderr,
		Terminal: r.Terminal,
	}

	cio, ioShutdown, initIODone, initStdinEOF, err := s.forwardIO(ctx, s.sb, r.ID, r.ID, rio)
	if err != nil {
		fs.Unshare(ctx, r.ID) //nolint:errcheck
		return nil, errgrpc.ToGRPC(err)
	}

	if err := bindSockets(ctx, s.sb, sfpr.entries); err != nil {
		ioShutdown(ctx)       //nolint:errcheck
		fs.Unshare(ctx, r.ID) //nolint:errcheck
		return nil, errgrpc.ToGRPC(err)
	}

	setupTime := time.Since(presetup)
	preCreate := time.Now()

	c := &container{
		ioShutdown:    ioShutdown,
		ioDone:        initIODone,
		stdinEOF:      initStdinEOF,
		execShutdowns: make(map[string]func(context.Context) error),
		execIODone:    make(map[string]<-chan struct{}),
		execStdinEOF:  make(map[string]func() error),
		sharedFSID:    r.ID, // record for cleanup in Delete
	}

	// For the sandboxed path the rootfs mount specs presented to the guest
	// Task service are just a bind from the already-mounted shared path.
	guestRootfsMounts := []*types.Mount{{
		Type:    "bind",
		Source:  guestRootfs,
		Options: []string{"rbind"},
	}}

	tc := taskAPI.NewTTRPCTaskClient(vmc)
	resp, err := tc.Create(ctx, &taskAPI.CreateTaskRequest{
		ID:       r.ID,
		Bundle:   br.Bundle,
		Rootfs:   guestRootfsMounts,
		Terminal: cio.Terminal,
		Stdin:    cio.Stdin,
		Stdout:   cio.Stdout,
		Stderr:   cio.Stderr,
		Options:  guestOpts,
	})
	if err != nil {
		log.G(ctx).WithError(err).Error("failed to create sandboxed task")
		c.shutdown(ctx)       //nolint:errcheck
		fs.Unshare(ctx, r.ID) //nolint:errcheck
		return nil, errgrpc.ToGRPC(err)
	}

	fwder, err := s.socketForwards.start(sfpr.entries)
	if err != nil {
		log.G(ctx).WithError(err).Error("failed to start socket forwarding")
		c.shutdown(ctx)       //nolint:errcheck
		fs.Unshare(ctx, r.ID) //nolint:errcheck
		return nil, errgrpc.ToGRPC(err)
	}
	c.forwarder = fwder

	log.G(ctx).WithFields(log.Fields{
		"t_setup":  setupTime,
		"t_create": time.Since(preCreate),
	}).Info("sandboxed task successfully created")

	s.mu.Lock()
	s.containers[r.ID] = c
	s.mu.Unlock()

	return &taskAPI.CreateTaskResponse{Pid: resp.Pid}, nil
}

// createLegacyContainer is the original single-container path: boot a new VM
// per container. Preserved unchanged for non-sandboxed usage.
func (s *service) createLegacyContainer(ctx context.Context, r *taskAPI.CreateTaskRequest) (_ *taskAPI.CreateTaskResponse, err error) {
	presetup := time.Now()

	var (
		nwpr        networksProvider
		ctrNetCfg   ctrNetConfig
		resCfg      resourceConfig
		dumpInfoCfg dumpInfoConfig
		bm          bindMounter
		sfpr        = socketForwardsProvider{containerID: r.ID}
	)
	// Load the OCI bundle and apply transformers to get the bundle that'll be
	// set up on the VM side.
	b, err := bundle.Load(ctx, r.Bundle,
		bm.FromBundle,
		nwpr.FromBundle,
		ctrNetCfg.fromBundle,
		resCfg.FromBundle,
		dumpInfoCfg.FromBundle,
		sfpr.FromBundle,
		func(ctx context.Context, b *bundle.Bundle) error {
			// If there are no VM networks, try falling back to host's resolv.conf (for TSI).
			// The legacy path has no sandbox/pod config concept, so there is
			// no pod-level DNSConfig to consider.
			return addResolvConf(ctx, b, len(nwpr.nws) == 0, nil)
		},
		clearApparmorProfile,
	)
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}

	nwJSON, err := json.Marshal(ctrNetCfg)
	if err != nil {
		return nil, errgrpc.ToGRPC(fmt.Errorf("marshaling container networking config: %w", err))
	}
	b.AddExtraFile(nwcfg.Filename, nwJSON)

	// vmState directory should be a path under the current working directory, not specific to a single bundle
	vmState, err := filepath.Abs("vm")
	if err != nil {
		return nil, errgrpc.ToGRPCf(err, "failed to get absolute path for vm state directory")
	}
	if err := os.MkdirAll(vmState, 0700); err != nil {
		return nil, errgrpc.ToGRPCf(err, "failed to create vm state directory %q", vmState)
	}

	// da is shared across rootfs and volume disk allocation so that all
	// virtio-block devices within a container get unique, sequential letters.
	// Start after the disks the VM implementation reserves for its own use
	// (e.g. the erofs rootfs at /dev/vda in the libkrun backend).
	reservedDisks := s.sb.ReservedDisks()
	da := newDiskAllocator(reservedDisks)
	m, mountOpts, err := setupMounts(ctx, r.ID, r.Rootfs, b.Rootfs, filepath.Join(r.Bundle, "mounts"), &da, r.Bundle)
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}

	// Process ext4 volume mounts in the OCI spec after rootfs disks have been
	// allocated, so that rootfs disks always precede volume disks.
	var blockM blockMounter
	if err := blockM.FromBundle(ctx, b, r.ID, &da); err != nil {
		return nil, errgrpc.ToGRPC(err)
	}

	// Enforce the virtio-block letter limit (vda–vdz = 26 devices total).
	// count() reflects only container disks; add the reserved range to get
	// the true total and compare against the full alphabet.
	if total := reservedDisks + da.count(); total > 26 {
		return nil, errgrpc.ToGRPCf(errdefs.ErrNotImplemented, "exceeded maximum virtio disk count: %d > 26", total)
	}

	var opts []sandbox.Opt
	if s.debug {
		opts = append(opts, sandbox.WithInitArgs("-debug"))
	}

	opts = append(opts, sandbox.WithStateDir(vmState))
	opts = append(opts, mountOpts...)

	opts = append(opts, nwpr.SandboxOptions()...)
	opts = append(opts, sandbox.WithInitArgs(nwpr.InitArgs()...))

	opts = append(opts, bm.SandboxOpts()...)
	opts = append(opts, blockM.SandboxOpts()...)

	opts = append(opts, resCfg.SandboxOpts()...)
	opts = append(opts, dumpInfoCfg.SandboxOpts()...)

	premountTime := time.Since(presetup)

	prestart := time.Now()
	if err := s.sb.Start(ctx, opts...); err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	bootTime := time.Since(prestart)
	log.G(ctx).WithFields(log.Fields{
		"t_boot":     bootTime,
		"t_premount": premountTime,
	}).Info("VM started")

	vmc, err := s.sb.Client()
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}

	// Start forwarding events. Use the idempotent helper so the stream is
	// started exactly once. On the legacy path there is always exactly one
	// call, but using the same helper keeps the logic consistent.
	s.startVMEventStream(vmc)

	bundleFiles, err := b.Files()
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}

	bundleService := bundleAPI.NewTTRPCBundleClient(vmc)
	br, err := bundleService.Create(ctx, &bundleAPI.CreateRequest{
		ID:    r.ID,
		Files: bundleFiles,
	})
	if err != nil {
		return nil, err
	}

	var mountSpecs []*mountAPI.MountSpec
	for _, m := range append(bm.VmMounts(), blockM.VmMounts()...) {
		mountSpecs = append(mountSpecs, &mountAPI.MountSpec{
			Type:    m.Type,
			Source:  m.Source,
			Target:  m.Target,
			Options: m.Options,
		})
	}
	if len(mountSpecs) > 0 {
		if _, err := mountAPI.NewTTRPCMountClient(vmc).MountAll(ctx, &mountAPI.MountAllRequest{
			Mounts: mountSpecs,
		}); err != nil {
			return nil, errgrpc.ToGRPC(err)
		}
	}

	rio := stdio.Stdio{
		Stdin:    r.Stdin,
		Stdout:   r.Stdout,
		Stderr:   r.Stderr,
		Terminal: r.Terminal,
	}

	cio, ioShutdown, initIODone, initStdinEOF, err := s.forwardIO(ctx, s.sb, r.ID, r.ID, rio)
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}

	// Bind socket forwards on the VM before container creation so
	// that crun can bind-mount the listener sockets into the container.
	if err := bindSockets(ctx, s.sb, sfpr.entries); err != nil {
		if err := ioShutdown(ctx); err != nil {
			log.G(ctx).WithError(err).Error("failed to shutdown io after socket forwarding failure")
		}
		return nil, errgrpc.ToGRPC(err)
	}

	// setupTime is the total time to setup the VM and everything needed
	// to proxy the create task request. This measures the overall
	// overhead of creating the container inside the VM.
	setupTime := time.Since(presetup)

	preCreate := time.Now()
	c := &container{
		ioShutdown:    ioShutdown,
		ioDone:        initIODone,
		stdinEOF:      initStdinEOF,
		execShutdowns: make(map[string]func(context.Context) error),
		execIODone:    make(map[string]<-chan struct{}),
		execStdinEOF:  make(map[string]func() error),
	}

	guestOpts, err := guestRuncOptions(ctx, r.Options)
	if err != nil {
		if err := ioShutdown(ctx); err != nil {
			log.G(ctx).WithError(err).Error("failed to shutdown io after options error")
		}
		return nil, errgrpc.ToGRPC(fmt.Errorf("invalid task options: %w", err))
	}

	tc := taskAPI.NewTTRPCTaskClient(vmc)
	resp, err := tc.Create(ctx, &taskAPI.CreateTaskRequest{
		ID:       r.ID,
		Bundle:   br.Bundle,
		Rootfs:   m,
		Terminal: cio.Terminal,
		Stdin:    cio.Stdin,
		Stdout:   cio.Stdout,
		Stderr:   cio.Stderr,
		Options:  guestOpts,
	})
	if err != nil {
		log.G(ctx).WithError(err).Error("failed to create task")
		if err := c.shutdown(ctx); err != nil {
			log.G(ctx).WithError(err).Error("failed to shutdown container after create failure")
		}
		return nil, errgrpc.ToGRPC(err)
	}

	// Start the Accept stream after the container has been created so the
	// host can relay forwarded connections from the VM.
	fwder, err := s.socketForwards.start(sfpr.entries)
	if err != nil {
		log.G(ctx).WithError(err).Error("failed to start socket forwarding")
		if err := c.shutdown(ctx); err != nil {
			log.G(ctx).WithError(err).Error("failed to shutdown container after socket forwarding failure")
		}
		return nil, errgrpc.ToGRPC(err)
	}
	c.forwarder = fwder

	log.G(ctx).WithFields(log.Fields{
		"t_boot":   bootTime,
		"t_setup":  setupTime - bootTime,
		"t_create": time.Since(preCreate),
	}).Info("task successfully created")

	s.mu.Lock()
	s.containers[r.ID] = c
	s.mu.Unlock()

	return &taskAPI.CreateTaskResponse{
		Pid: resp.Pid,
	}, nil
}

// Start a process
func (s *service) Start(ctx context.Context, r *taskAPI.StartRequest) (*taskAPI.StartResponse, error) {
	log.G(ctx).WithFields(log.Fields{"container_id": r.ID, "exec_id": r.ExecID}).Info("starting container task")
	vmc, err := s.sb.Client()
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	tc := taskAPI.NewTTRPCTaskClient(vmc)
	resp, err := tc.Start(ctx, r)
	if err != nil && r.ExecID != "" {
		// On exec start failure the VM side did not launch the process, so it
		// will not close the exec's vsock streams on its own. The host-side
		// copy goroutines (stdout/stderr) are therefore blocked indefinitely,
		// which means the ioShutdown triggered by a subsequent Delete call
		// would block for its full 30 s timeout before closing the streams.
		//
		// To prevent that, remove the exec's IO shutdown from the container's
		// tracking and initiate it asynchronously here with a short timeout.
		// After the timeout ioShutdown closes the vsock connections, the copy
		// goroutines see a read error and exit, and the subsequent Delete call
		// finds no pending ioShutdown and returns promptly.
		s.mu.Lock()
		var execShutdown func(context.Context) error
		if c, ok := s.containers[r.ID]; ok {
			if f, ok := c.execShutdowns[r.ExecID]; ok {
				execShutdown = f
				delete(c.execShutdowns, r.ExecID)
				delete(c.execIODone, r.ExecID)
				delete(c.execStdinEOF, r.ExecID)
			}
		}
		s.mu.Unlock()
		if execShutdown != nil {
			go func() {
				shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				if serr := execShutdown(shutCtx); serr != nil && !errors.Is(serr, context.DeadlineExceeded) {
					log.G(ctx).WithError(serr).WithField("exec", r.ExecID).Error("failed to shutdown exec io after start failure")
				}
			}()
		}
	}
	return resp, err
}

// Delete the initial process and container
func (s *service) Delete(ctx context.Context, r *taskAPI.DeleteRequest) (*taskAPI.DeleteResponse, error) {
	log.G(ctx).WithFields(log.Fields{"container_id": r.ID, "exec_id": r.ExecID}).Info("deleting task")
	vmc, err := s.sb.Client()
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}

	tc := taskAPI.NewTTRPCTaskClient(vmc)
	resp, err := tc.Delete(ctx, r)
	if err == nil {
		// Detach the IO shutdown from the service's tracking under the lock,
		// then run it *outside* the lock. ioShutdown can block until the
		// host-side copy goroutines drain and the stdin FIFO reaches a real
		// EOF (up to its 30 s ceiling), so holding s.mu across it would stall
		// every other RPC -- including the CloseIO that releases stdin.
		// Removing the entry first means no concurrent RPC can observe or
		// re-run the shutdown we are about to perform.
		s.mu.Lock()
		var shutdown func(context.Context) error
		var sharedFSID string
		if c, ok := s.containers[r.ID]; ok {
			if r.ExecID != "" {
				if ioShutdown, ok := c.execShutdowns[r.ExecID]; ok {
					shutdown = ioShutdown
					delete(c.execShutdowns, r.ExecID)
					delete(c.execIODone, r.ExecID)
					delete(c.execStdinEOF, r.ExecID)
				}
			} else {
				shutdown = c.shutdown
				sharedFSID = c.sharedFSID
				delete(s.containers, r.ID)
			}
		}
		s.mu.Unlock()

		if shutdown != nil {
			if err := shutdown(ctx); err != nil {
				log.G(ctx).WithError(err).WithFields(log.Fields{
					"container_id": r.ID,
					"exec_id":      r.ExecID,
				}).Error("failed to shutdown io after delete")
			}
		}
		// Unshare the container's rootfs from the shared filesystem. This
		// unmounts the host-side overlay/bind and removes the container
		// subtree from <sandbox-state>/containers/<id>. Only set for the
		// init process on the sandboxed path.
		if sharedFSID != "" && s.svc != nil {
			if fs := s.svc.FS(); fs != nil {
				if err := fs.Unshare(ctx, sharedFSID); err != nil {
					log.G(ctx).WithError(err).WithField("id", sharedFSID).Warn("failed to unshare container rootfs on delete")
				}
			}
		}
	}
	return resp, err
}

// Exec an additional process inside the container
func (s *service) Exec(ctx context.Context, r *taskAPI.ExecProcessRequest) (*ptypes.Empty, error) {
	log.G(ctx).WithFields(log.Fields{"container_id": r.ID, "exec_id": r.ExecID}).Info("exec container")
	vmc, err := s.sb.Client()
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}

	rio := stdio.Stdio{
		Stdin:    r.Stdin,
		Stdout:   r.Stdout,
		Stderr:   r.Stderr,
		Terminal: r.Terminal,
	}

	cio, ioShutdown, ioDone, stdinEOF, err := s.forwardIO(ctx, s.sb, r.ID, r.ID+"-"+r.ExecID, rio)
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}

	s.mu.Lock()
	c, ok := s.containers[r.ID]
	if ok && ioShutdown != nil {
		c.execShutdowns[r.ExecID] = ioShutdown
		if ioDone != nil {
			c.execIODone[r.ExecID] = ioDone
		}
		if stdinEOF != nil {
			c.execStdinEOF[r.ExecID] = stdinEOF
		}
	}
	s.mu.Unlock()

	if !ok {
		// The container is gone, so nothing is tracking this exec's IO.
		// Shut it down here before sending back container not found.
		if ioShutdown != nil {
			if err := ioShutdown(ctx); err != nil {
				log.G(ctx).WithError(err).Error("failed to shutdown exec io after container not found")
			}
		}
		return nil, errgrpc.ToGRPCf(errdefs.ErrNotFound, "container %q not found", r.ID)
	}

	vr := &taskAPI.ExecProcessRequest{
		ID:       r.ID,
		ExecID:   r.ExecID,
		Terminal: cio.Terminal,
		Stdin:    cio.Stdin,
		Stdout:   cio.Stdout,
		Stderr:   cio.Stderr,
		Spec:     r.Spec,
	}
	resp, err := taskAPI.NewTTRPCTaskClient(vmc).Exec(ctx, vr)
	if err != nil {
		// Take the tracked shutdown out under the lock, but run it after
		// unlocking so a slow shutdown doesn't block other task operations.
		s.mu.Lock()
		var execShutdown func(context.Context) error
		if c, ok := s.containers[r.ID]; ok {
			if f, ok := c.execShutdowns[r.ExecID]; ok {
				execShutdown = f
				delete(c.execShutdowns, r.ExecID)
			}
		}
		s.mu.Unlock()
		if execShutdown != nil {
			if err := execShutdown(ctx); err != nil {
				log.G(ctx).WithError(err).Error("failed to shutdown exec io after exec failure")
			}
		}
		return nil, err
	}

	return resp, err
}

// ResizePty of a process
func (s *service) ResizePty(ctx context.Context, r *taskAPI.ResizePtyRequest) (*ptypes.Empty, error) {
	log.G(ctx).WithFields(log.Fields{"container_id": r.ID, "exec_id": r.ExecID}).Info("resize pty")
	vmc, err := s.sb.Client()
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	tc := taskAPI.NewTTRPCTaskClient(vmc)
	return tc.ResizePty(ctx, r)
}

// State returns runtime state information for a process
func (s *service) State(ctx context.Context, r *taskAPI.StateRequest) (*taskAPI.StateResponse, error) {
	vmc, err := s.sb.Client()
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	tc := taskAPI.NewTTRPCTaskClient(vmc)
	st, err := tc.State(ctx, r)
	if err != nil {
		log.G(ctx).WithError(err).WithFields(log.Fields{"container_id": r.ID, "exec_id": r.ExecID}).Info("state")
		return nil, err
	}
	log.G(ctx).WithFields(log.Fields{"status": st.Status, "container_id": r.ID, "exec_id": r.ExecID}).Info("state")

	return st, err
}

// Pause the container
func (s *service) Pause(ctx context.Context, r *taskAPI.PauseRequest) (*ptypes.Empty, error) {
	log.G(ctx).WithFields(log.Fields{"container_id": r.ID}).Info("pause")
	vmc, err := s.sb.Client()
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	tc := taskAPI.NewTTRPCTaskClient(vmc)
	return tc.Pause(ctx, r)
}

// Resume the container
func (s *service) Resume(ctx context.Context, r *taskAPI.ResumeRequest) (*ptypes.Empty, error) {
	log.G(ctx).WithFields(log.Fields{"container_id": r.ID}).Info("resume")
	vmc, err := s.sb.Client()
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	tc := taskAPI.NewTTRPCTaskClient(vmc)
	return tc.Resume(ctx, r)
}

// Kill a process with the provided signal
func (s *service) Kill(ctx context.Context, r *taskAPI.KillRequest) (*ptypes.Empty, error) {
	started := time.Now()
	fields := log.Fields{
		"container_id": r.ID,
		"exec_id":      r.ExecID,
		"signal":       r.Signal,
		"all":          r.All,
	}
	log.G(ctx).WithFields(fields).Info("kill requested")
	vmc, err := s.sb.Client()
	fields["duration_ms"] = time.Since(started).Milliseconds()
	if err != nil {
		log.G(ctx).WithError(err).WithFields(fields).Error("get VM client for kill")
		return nil, errgrpc.ToGRPC(err)
	}
	tc := taskAPI.NewTTRPCTaskClient(vmc)
	log.G(ctx).WithFields(fields).Info("kill dispatching to VM")
	resp, err := tc.Kill(ctx, r)
	fields["duration_ms"] = time.Since(started).Milliseconds()
	if err != nil {
		log.G(ctx).WithError(err).WithFields(fields).Error("VM kill completed")
		return nil, err
	}
	log.G(ctx).WithFields(fields).Info("VM kill completed")
	return resp, nil
}

// Pids returns all pids inside the container
func (s *service) Pids(ctx context.Context, r *taskAPI.PidsRequest) (*taskAPI.PidsResponse, error) {
	log.G(ctx).WithFields(log.Fields{"container_id": r.ID}).Info("all pids")
	vmc, err := s.sb.Client()
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	tc := taskAPI.NewTTRPCTaskClient(vmc)
	return tc.Pids(ctx, r)
}

// CloseIO of a process
func (s *service) CloseIO(ctx context.Context, r *taskAPI.CloseIORequest) (*ptypes.Empty, error) {
	log.G(ctx).WithFields(log.Fields{"container_id": r.ID, "exec_id": r.ExecID, "stdin": r.Stdin}).Info("close io")
	if r.Stdin {
		// Deliver stdin EOF in-band on the stream connection rather than
		// forwarding the RPC out-of-band. stdinEOF drops the host's own
		// write reference on the stdin FIFO (mirroring the reference
		// containerd runc shim), which lets the host's stdin copy
		// goroutine drain to a real FIFO EOF and then send an in-band
		// CloseWrite (OP_SHUTDOWN(SEND)) ordered after all buffered data.
		// This avoids the truncation an out-of-band RPC on a separate
		// vsock connection could cause by racing in-flight stdin bytes,
		// and it preserves the client-detach/re-attach semantics the FIFO
		// write reference is meant to provide: closing the client's own
		// FIFO write end alone (without CloseIO) does not deliver EOF.
		s.mu.Lock()
		var stdinEOF func() error
		if c, ok := s.containers[r.ID]; ok {
			if r.ExecID != "" {
				stdinEOF = c.execStdinEOF[r.ExecID]
			} else {
				stdinEOF = c.stdinEOF
			}
		}
		s.mu.Unlock()

		if stdinEOF != nil {
			if err := stdinEOF(); err != nil {
				log.G(ctx).WithError(err).WithFields(log.Fields{
					"container_id": r.ID,
					"exec_id":      r.ExecID,
				}).Error("failed to send stdin EOF")
				return nil, errgrpc.ToGRPC(err)
			}
			return empty, nil
		}
	}
	// Non-stdin CloseIO or no stream registered: forward to the guest.
	vmc, err := s.sb.Client()
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	tc := taskAPI.NewTTRPCTaskClient(vmc)
	return tc.CloseIO(ctx, r)
}

// Checkpoint the container
func (s *service) Checkpoint(ctx context.Context, r *taskAPI.CheckpointTaskRequest) (*ptypes.Empty, error) {
	log.G(ctx).WithFields(log.Fields{"container_id": r.ID}).Info("checkpoint")
	/*
		container, err := s.getContainer(r.ID)
		if err != nil {
			return nil, err
		}
		if err := container.Checkpoint(ctx, r); err != nil {
			return nil, errgrpc.ToGRPC(err)
		}
	*/
	return empty, nil
}

// Update a running container
func (s *service) Update(ctx context.Context, r *taskAPI.UpdateTaskRequest) (*ptypes.Empty, error) {
	log.G(ctx).WithFields(log.Fields{"container_id": r.ID}).Info("update")
	vmc, err := s.sb.Client()
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	tc := taskAPI.NewTTRPCTaskClient(vmc)
	return tc.Update(ctx, r)
}

// Wait for a process to exit
func (s *service) Wait(ctx context.Context, r *taskAPI.WaitRequest) (*taskAPI.WaitResponse, error) {
	log.G(ctx).WithFields(log.Fields{"container_id": r.ID, "exec_id": r.ExecID}).Info("wait")
	vmc, err := s.sb.Client()
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	tc := taskAPI.NewTTRPCTaskClient(vmc)
	resp, err := tc.Wait(ctx, r)
	if err != nil {
		return nil, err
	}
	// Block until the host-side copy goroutines have fully drained output
	// to the destination FIFO before returning the exit status to the
	// caller. This guarantees that by the time the caller sees the Wait
	// response, all process output is in the FIFO — so a subsequent
	// Delete cannot race with in-flight bytes still buffered in the
	// VM→host vsock transport.
	//
	// This mirrors the guarantee runc shims provide natively: with runc
	// the process output pipe is local, so EOF on the FIFO is synchronous
	// with process exit. With nerdbox the output travels through a
	// vsock→Unix socket bridge, introducing a transport lag that the
	// Wait response must account for.
	s.mu.Lock()
	var ioDone <-chan struct{}
	if c, ok := s.containers[r.ID]; ok {
		if r.ExecID != "" {
			ioDone = c.execIODone[r.ExecID]
		} else {
			ioDone = c.ioDone
		}
	}
	s.mu.Unlock()

	if ioDone != nil {
		drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		select {
		case <-ioDone:
		case <-drainCtx.Done():
			log.G(ctx).WithError(drainCtx.Err()).WithFields(log.Fields{
				"container_id": r.ID,
				"exec_id":      r.ExecID,
			}).Warn("timed out waiting for IO drain after wait")
		}
	}
	return resp, nil
}

// Connect returns shim information such as the shim's pid
func (s *service) Connect(ctx context.Context, r *taskAPI.ConnectRequest) (*taskAPI.ConnectResponse, error) {
	log.G(ctx).WithFields(log.Fields{"container_id": r.ID}).Info("connect")
	vmc, err := s.sb.Client()
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	tc := taskAPI.NewTTRPCTaskClient(vmc)
	vr, err := tc.Connect(ctx, r)
	if err != nil {
		return nil, err
	}

	return &taskAPI.ConnectResponse{
		ShimPid: uint32(os.Getpid()),
		TaskPid: vr.TaskPid,
	}, nil
}

func (s *service) Shutdown(ctx context.Context, r *taskAPI.ShutdownRequest) (*ptypes.Empty, error) {
	log.G(ctx).WithFields(log.Fields{"container_id": r.ID}).Info("shutdown")

	// TODO: Should we forward this to VM?
	// tc := taskAPI.NewTTRPCTaskClient(s.vm.Client())
	// return tc.Shutdown(ctx, r)

	s.lifecycleMu.Lock()
	s.retiring = true
	s.lifecycleMu.Unlock()
	s.initiateShutdownOnce.Do(s.initiateShutdown)

	select {
	case <-s.shutdownDone:
		if err := s.shutdownErr(); err != nil && !errors.Is(err, shutdown.ErrShutdown) {
			return nil, errgrpc.ToGRPC(fmt.Errorf("shim shutdown: %w", err))
		}
		return empty, nil
	case <-ctx.Done():
		return nil, errgrpc.ToGRPC(ctx.Err())
	}
}

func (s *service) Stats(ctx context.Context, r *taskAPI.StatsRequest) (*taskAPI.StatsResponse, error) {
	log.G(ctx).WithFields(log.Fields{"container_id": r.ID}).Info("stats")
	vmc, err := s.sb.Client()
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	tc := taskAPI.NewTTRPCTaskClient(vmc)
	return tc.Stats(ctx, r)
}

// startVMEventStream starts forwarding guest VM events to the host event
// publisher. It is idempotent — the stream is started at most once per
// sandbox regardless of how many containers are created. On the legacy path
// this is called from createLegacyContainer; on the sandboxed path it is
// called from createSandboxedContainer via eventStreamOnce.
func (s *service) startVMEventStream(vmc *ttrpc.Client) {
	s.eventStreamOnce.Do(func() {
		ctx := s.context
		sc, err := vmevents.NewTTRPCEventsClient(vmc).Stream(ctx, empty)
		if err != nil {
			log.G(ctx).WithError(err).Error("failed to start VM event stream")
			return
		}
		go func() {
			for {
				ev, err := sc.Recv()
				if err != nil {
					if errors.Is(err, io.EOF) || errors.Is(err, shutdown.ErrShutdown) || errors.Is(err, ttrpc.ErrClosed) {
						log.G(ctx).Info("vm event stream closed")
					} else {
						log.G(ctx).WithError(err).Error("vm event stream error")
					}
					return
				}
				s.send(ev)
			}
		}()
	})
}

func (s *service) send(evt interface{}) {
	s.events <- evt
}

func (s *service) forward(ctx context.Context, publisher shim.Publisher) {
	ns, _ := namespaces.Namespace(ctx)
	ctx = namespaces.WithNamespace(context.WithoutCancel(ctx), ns)
	for e := range s.events {
		if e == nil {
			break
		}
		switch e := e.(type) {
		case *types.Envelope:
			// TODO: Transform event fields?
			if err := publisher.Publish(ctx, e.Topic, e.Event); err != nil {
				log.G(ctx).WithError(err).Error("forward event")
			} else if e.Topic == runtime.TaskExitEventTopic {
				event, err := typeurl.UnmarshalAny(e.Event)
				if err != nil {
					log.G(ctx).WithError(err).Error("decode task exit event")
					continue
				}
				exit, ok := event.(*eventstypes.TaskExit)
				if !ok {
					log.G(ctx).WithField("event", event).Error("unexpected task exit event type")
					continue
				}
				fields := log.Fields{
					"container_id": exit.ContainerID,
					"exit_status":  exit.ExitStatus,
				}
				if exit.ID != "" {
					fields["exec_id"] = exit.ID
				}
				log.G(ctx).WithFields(fields).Info("task exit forwarded")
			}
		default:
			err := publisher.Publish(ctx, runtime.GetTopic(e), e)
			if err != nil {
				log.G(ctx).WithError(err).Error("post event")
			}
		}
	}
	publisher.Close()
	for e := range s.events {
		log.G(ctx).WithField("event", e).Error("ignored event after shutdown")
	}
}
