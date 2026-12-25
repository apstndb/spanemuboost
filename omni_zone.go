package spanemuboost

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/testcontainers/testcontainers-go"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
)

// WithOmniSingleZone starts an experimental, joinable [BackendOmni] deployment
// with one root. Use [AddOmniNonRoot] after schema setup or seeding to compare
// one and two servers in the same zone. The default start-single-server mode
// cannot grow. The usual Omni project, instance and database options apply.
//
// This mode requires a local Docker engine, an Omni image with the deployment
// CLI, and memory for each server. It has been tested with 2026.r4-lts.5,
// 2026.r5.2 and 2026.r6.3 on linux/arm64. Other tags and linux/amd64 are
// untested. It creates a private bridge, publishes gRPC on loopback, and uses
// insecure mode for disposable tests.
// Readiness requires READY membership and ListInstances. Check the workload
// separately before timing it. The package controls networking, startup
// command and readiness, and rejects customizers that change them. Use
// [WithContainerCustomizers] for root resources and pass separate customizers
// to [AddOmniNonRoot].
func WithOmniSingleZone() Option {
	return func(opts *emulatorOptions) error {
		opts.omniSingleZone = true
		return nil
	}
}

// AddOmniNonRoot joins one non-root server to a [WithOmniSingleZone] root.
// The new endpoint inherits the root's image, platform and database identity.
// Use [OpenClients] on the returned runtime to access existing data. Schema
// bootstrap and seed DML do not run again. Close those clients before closing
// the root. The endpoint is borrowed: Close on it is a no-op. The root owns
// both containers and their network. Closing the root cancels a join that is
// still in progress and waits for its cleanup.
//
// This experimental operation accepts at most one join per deployment. If a
// launch fails, membership can be uncertain. Close the root and start a fresh
// deployment before attempting another join.
func AddOmniNonRoot(ctx context.Context, root Runtime, customizers ...testcontainers.ContainerCustomizer) (Runtime, error) {
	o, ok := root.(*omniRuntime)
	if !ok || o == nil || o.zone == nil {
		return nil, errors.New("spanemuboost: joining requires a running WithOmniSingleZone root")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	z := o.zone
	if !z.mu.TryLock() {
		return nil, errors.New("spanemuboost: Omni zone is busy")
	}
	defer z.mu.Unlock()
	if z.lifetime.Err() != nil || z.attempted {
		return nil, errors.New("spanemuboost: Omni zone is closed or a join has already been attempted")
	}
	req, err := z.launch.request(customizers)
	if err != nil {
		return nil, err
	}
	if req.ImagePlatform != z.launch.platform {
		return nil, errors.New("spanemuboost: a non-root must use its root's platform")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	member, err := z.join(ctx, func(ctx context.Context) (*omniRuntime, error) {
		member, err := startZoneServer(ctx, req, z.network.Name, o.container, o.opts)
		if err != nil {
			return nil, err
		}
		if err := o.opts.finishStartup(ctx, member, func() error { return ctx.Err() }); err != nil {
			return nil, err
		}
		return member, nil
	})
	if err != nil {
		return nil, fmt.Errorf("spanemuboost: join Omni non-root (close the root before retrying): %w", err)
	}
	return member, nil
}

var errOmniZoneClosed = errors.New("the Omni zone root was closed")

type omniZone struct {
	mu        sync.Mutex
	attempted bool
	network   *testcontainers.DockerNetwork
	launch    zoneLaunch
	member    *omniRuntime

	// lifetime ends when the root starts closing. It is separate from mu so
	// that close can interrupt a join, which holds mu until it has cleaned up.
	lifetime context.Context
	shutdown context.CancelFunc
}

func newOmniZone(n *testcontainers.DockerNetwork, launch zoneLaunch) *omniZone {
	z := &omniZone{network: n, launch: launch}
	z.lifetime, z.shutdown = context.WithCancel(context.Background())
	return z
}

// join runs the only launch attempt. The caller holds z.mu. On failure, launch
// must already have removed any server that it started.
func (z *omniZone) join(ctx context.Context, launch func(context.Context) (*omniRuntime, error)) (*omniRuntime, error) {
	ctx, cancel := context.WithTimeout(ctx, omniStartupTimeout)
	defer cancel()
	defer context.AfterFunc(z.lifetime, cancel)()
	z.attempted = true
	member, err := launch(ctx)
	if err != nil {
		if z.lifetime.Err() != nil {
			err = errors.Join(errOmniZoneClosed, err)
		}
		return nil, err
	}
	member.borrowed = true
	z.member = member
	return member, nil
}

type zoneLaunch struct {
	image, platform string
	provider        testcontainers.ProviderType
}

func startOmniZone(ctx context.Context, opts *emulatorOptions) (*omniRuntime, error) {
	ctx, cancel := context.WithTimeout(ctx, omniStartupTimeout)
	defer cancel()
	req, err := (zoneLaunch{image: opts.emulatorImage}).request(opts.containerCustomizers)
	if err != nil {
		return nil, err
	}
	n, err := tcnetwork.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("spanemuboost: create Omni zone network: %w", err)
	}
	root, err := startZoneServer(ctx, req, n.Name, nil, opts)
	if err != nil {
		return nil, errors.Join(err, removeZoneNetwork(n))
	}
	root.zone = newOmniZone(n, zoneLaunch{image: req.Image, platform: req.ImagePlatform, provider: req.ProviderType})
	return root, nil
}

func (z *omniZone) close(root testcontainers.Container) error {
	z.shutdown() // interrupt a join before waiting for its lock
	z.mu.Lock()
	defer z.mu.Unlock()
	// One slow server must not consume the cleanup budget of another.
	err := z.member.closeOwned()
	ctx, cancel := newCloseContext()
	defer cancel()
	return errors.Join(err, root.Terminate(ctx), removeZoneNetwork(z.network))
}

func removeZoneNetwork(n *testcontainers.DockerNetwork) error {
	if n == nil {
		return nil
	}
	ctx, cancel := newCloseContext()
	defer cancel()
	return n.Remove(ctx)
}

func (l zoneLaunch) request(customizers []testcontainers.ContainerCustomizer) (testcontainers.GenericContainerRequest, error) {
	req := testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{Image: l.image, ImagePlatform: l.platform},
		Started:          true, ProviderType: l.provider,
	}
	for i, customize := range customizers {
		if customize == nil {
			return req, fmt.Errorf("spanemuboost: Omni container customizer %d is nil", i)
		}
		if err := customize.Customize(&req); err != nil {
			return req, err
		}
	}
	switch {
	case req.ProviderType != testcontainers.ProviderDefault && req.ProviderType != testcontainers.ProviderDocker:
		return req, errors.New("spanemuboost: Omni single-zone mode requires Docker")
	case req.ProviderType == testcontainers.ProviderDefault && strings.Contains(os.Getenv("DOCKER_HOST"), "podman.sock"):
		// Testcontainers makes the same inference for ProviderDefault.
		return req, errors.New("spanemuboost: Omni single-zone mode requires Docker, but DOCKER_HOST selects Podman")
	case !req.Started || req.Reuse || req.ShouldBuildImage() || len(req.ImageSubstitutors) != 0 || req.Image != l.image:
		return req, errors.New("spanemuboost: Omni single-zone mode requires fresh servers with the configured image and platform")
	case req.ConfigModifier != nil || req.EndpointSettingsModifier != nil || req.WaitingFor != nil,
		len(req.Cmd) > 0 || len(req.Entrypoint) > 0 || len(req.Networks) > 0,
		len(req.ExposedPorts) > 0 || len(req.HostAccessPorts) > 0 || len(req.NetworkAliases) > 0,
		req.Hostname != "" || req.NetworkMode != "":
		return req, errZoneControls
	}
	return req, nil
}

var errZoneControls = errors.New("spanemuboost: Omni single-zone mode controls server commands, networking and readiness")

// configureZoneRequest adds the settings owned by the zone. Testcontainers
// copies its request-level User, WorkingDir, resource and host settings only
// when no modifier is set. This mode always needs modifiers, so copy those
// settings here instead of dropping them. A caller's HostConfigModifier runs
// afterwards and can override them.
func configureZoneRequest(req *testcontainers.GenericContainerRequest, bridge, host, role string) {
	req.Cmd = []string{"start", "--server-address=" + host, "--zone=" + zoneName, role, "--listen-addresses=0.0.0.0", "--log-errors-inline", "--stop-delay=2s"}
	req.Networks = []string{bridge}
	req.NetworkAliases = map[string][]string{bridge: {host}}
	req.ExposedPorts = []string{string(omniGRPCPort)}

	settings, customize := req.ContainerRequest, req.HostConfigModifier
	req.ConfigModifier = func(c *container.Config) {
		c.Hostname, c.User, c.WorkingDir = host, settings.User, settings.WorkingDir
	}
	var conflict error
	req.HostConfigModifier = func(h *container.HostConfig) {
		h.AutoRemove = settings.AutoRemove
		h.CapAdd, h.CapDrop = settings.CapAdd, settings.CapDrop
		h.Binds, h.ExtraHosts = settings.Binds, settings.ExtraHosts
		h.Resources, h.ShmSize = settings.Resources, settings.ShmSize
		h.Privileged = settings.Privileged
		if customize != nil {
			customize(h)
		}
		if h.NetworkMode != "" || h.PublishAllPorts || len(h.PortBindings) > 0 {
			conflict = errZoneControls
		}
		h.NetworkMode = container.NetworkMode(bridge)
		h.PublishAllPorts = false
		h.PortBindings = network.PortMap{network.MustParsePort(string(omniGRPCPort)): {{HostIP: netip.MustParseAddr("127.0.0.1")}}}
	}
	// A modifier cannot return an error. Testcontainers runs its own
	// pre-create hook, including the modifier, before these hooks, so this one
	// can still reject a conflict before Docker creates the container.
	req.LifecycleHooks = append(slices.Clip(req.LifecycleHooks), testcontainers.ContainerLifecycleHooks{
		PreCreates: []testcontainers.ContainerRequestHook{
			func(context.Context, testcontainers.ContainerRequest) error { return conflict },
		},
	})
}

func checkZoneImage(root testcontainers.Container) testcontainers.ContainerHook {
	return func(ctx context.Context, member testcontainers.Container) error {
		a, err := observeContainerImage(ctx, root, "")
		if err != nil {
			return fmt.Errorf("inspect Omni root: %w", err)
		}
		b, err := observeContainerImage(ctx, member, "")
		if err != nil {
			return fmt.Errorf("inspect Omni non-root: %w", err)
		}
		if a.ImageID == "" || a.ImageID != b.ImageID {
			return errors.New("spanemuboost: Omni servers must have the same observed image ID")
		}
		// Docker can use the multi-platform OCI index digest as the image
		// ID. Compare platform manifests too when the engine exposes both.
		if a.ManifestDigest != "" && b.ManifestDigest != "" && a.ManifestDigest != b.ManifestDigest {
			return errors.New("spanemuboost: Omni servers selected different platform manifests")
		}
		return nil
	}
}

func startZoneServer(ctx context.Context, req testcontainers.GenericContainerRequest, bridge string, root testcontainers.Container, opts *emulatorOptions) (*omniRuntime, error) {
	host, role := zoneRoot, "--root"
	if root != nil {
		host, role = zoneMember, "--join-servers="+zoneRoot+":15000"
		// A tag may have moved between startup and the join. Check the
		// actual image before the new process can register with the root.
		req.LifecycleHooks = append(slices.Clip(req.LifecycleHooks), testcontainers.ContainerLifecycleHooks{
			PreStarts: []testcontainers.ContainerHook{checkZoneImage(root)},
		})
	}
	configureZoneRequest(&req, bridge, host, role)
	server, err := testcontainers.GenericContainer(ctx, req)
	if err != nil {
		return nil, terminateContainerAfterStartupError(server, err)
	}
	if err := readyZoneServer(ctx, server, root, opts.ProjectPath()); err != nil {
		return nil, terminateContainerAfterStartupError(server, err)
	}
	uri, err := server.PortEndpoint(ctx, string(omniGRPCPort), "")
	if err != nil {
		return nil, terminateContainerAfterStartupError(server, err)
	}
	return &omniRuntime{container: server, opts: opts, uri: uri}, nil
}
