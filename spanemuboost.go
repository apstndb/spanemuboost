package spanemuboost

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	instance "cloud.google.com/go/spanner/admin/instance/apiv1"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	tcspanner "github.com/testcontainers/testcontainers-go/modules/gcloud/spanner"
	"google.golang.org/api/option"
)

const (
	DefaultProjectID  = "emulator-project"
	DefaultInstanceID = "emulator-instance"
	DefaultDatabaseID = "emulator-database"
)

// Clients holds Spanner clients and manages the lifecycle of schema resources
// (instances and databases) auto-created during bootstrap.
//
// By default, auto-created resources with fixed IDs are dropped on [Clients.Close],
// while resources with random IDs are not (since they never collide).
// Use [ForceSchemaTeardown] or [SkipSchemaTeardown] to override.
//
// For [RunEmulatorWithClients]/[SetupEmulatorWithClients], teardown is disabled
// because the emulator container owns the resource lifecycle;
// use [ForceSchemaTeardown] to override.
type Clients struct {
	// InstanceClient enables instance-level administrative operations.
	// For Omni, instance lifecycle operations are backend-limited and may fail.
	InstanceClient *instance.InstanceAdminClient
	DatabaseClient *database.DatabaseAdminClient
	Client         *spanner.Client

	ProjectID, InstanceID, DatabaseID string

	clientOpts []option.ClientOption
	uri        string

	dropDatabase bool
	dropInstance bool

	// Pointer-backed to avoid embedding a sync.Once copylock in the exported
	// Clients struct layout.
	closeState *closeState
	fixture    *fixtureChildren
}

func (c *Clients) ProjectPath() string  { return projectPath(c.ProjectID) }
func (c *Clients) InstancePath() string { return instancePath(c.ProjectID, c.InstanceID) }
func (c *Clients) DatabasePath() string { return databasePath(c.ProjectID, c.InstanceID, c.DatabaseID) }

// ClientOptions returns the [option.ClientOption] values used to connect to the
// emulator. This is useful when callers need to create additional gRPC clients
// (e.g., with custom interceptors) against the same emulator without holding a
// separate [*Emulator] reference.
func (c *Clients) ClientOptions() []option.ClientOption {
	return slices.Clone(c.clientOpts)
}

// URI returns the gRPC endpoint (host:port) of the emulator this [Clients]
// is connected to, suitable for use as SPANNER_EMULATOR_HOST.
func (c *Clients) URI() string {
	return c.uri
}

// Close closes all Spanner clients.
// By default, auto-created resources with fixed IDs are dropped during Close
// after the data client is closed and before the admin clients are closed.
// See [ForceSchemaTeardown] and [SkipSchemaTeardown].
// [spanner.Client.Close] does not return an error, so only admin client and
// resource cleanup errors are returned.
// Close is nil-safe and idempotent. After the first call, subsequent calls
// return the result of that first call.
func (c *Clients) Close() error {
	if c == nil {
		return nil
	}
	return ensureCloseState(&c.closeState).close(func() error {
		if c.fixture != nil {
			defer c.fixture.remove(c.closeState)
		}
		var errs []error
		if c.Client != nil {
			c.Client.Close()
		}

		if c.dropInstance {
			ctx, cancel := newCloseContext()
			// Deleting the instance also removes all databases within it,
			// so there is no need to drop the database separately.
			if c.InstanceClient == nil {
				errs = append(errs, fmt.Errorf("delete instance %s: instance admin client is nil", c.InstancePath()))
			} else if err := c.InstanceClient.DeleteInstance(ctx, &instancepb.DeleteInstanceRequest{
				Name: c.InstancePath(),
			}); err != nil {
				errs = append(errs, fmt.Errorf("delete instance %s: %w", c.InstancePath(), err))
			}
			cancel()
		} else if c.dropDatabase {
			ctx, cancel := newDropDatabaseContext()
			if c.DatabaseClient == nil {
				errs = append(errs, fmt.Errorf("drop database %s: database admin client is nil", c.DatabasePath()))
			} else if err := dropDatabaseWithRetry(ctx, c.DatabaseClient, c.DatabasePath()); err != nil {
				errs = append(errs, err)
			}
			cancel()
		}

		if c.DatabaseClient != nil {
			errs = append(errs, c.DatabaseClient.Close())
		}
		if c.InstanceClient != nil {
			errs = append(errs, c.InstanceClient.Close())
		}
		return errors.Join(errs...)
	})
}

// RunEmulator starts a Cloud Spanner Emulator container and performs any
// configured bootstrap (instance/database creation, DDL, DML).
// Call [Emulator.Close] to terminate the container when done.
// In tests, prefer [SetupEmulator] which handles cleanup automatically.
// In TestMain, use this function since [testing.M] does not implement [testing.TB].
func RunEmulator(ctx context.Context, options ...Option) (*Emulator, error) {
	return runEmulator(ctx, BackendEmulator, options...)
}

func runEmulator(ctx context.Context, backend Backend, options ...Option) (*Emulator, error) {
	opts, err := applyOptionsWithBase(&emulatorOptions{backend: backend}, options...)
	if err != nil {
		return nil, err
	}

	container, _, err := newEmulator(ctx, opts)
	if err != nil {
		return nil, err
	}

	emu := &Emulator{container: container, opts: opts}
	if err := opts.finishStartup(ctx, emu, func() error {
		return bootstrap(ctx, opts, emu.ClientOptions()...)
	}); err != nil {
		return nil, err
	}

	return emu, nil
}

// RunEmulatorWithClients starts a Cloud Spanner Emulator and opens Spanner clients.
// Call [Env.Close] to close clients and terminate the container.
// In tests, prefer [SetupEmulatorWithClients] which handles cleanup automatically.
func RunEmulatorWithClients(ctx context.Context, options ...Option) (*Env, error) {
	return runEmulatorWithClients(ctx, BackendEmulator, options...)
}

func runEmulatorWithClients(ctx context.Context, backend Backend, options ...Option) (*Env, error) {
	opts, err := applyOptionsWithBase(&emulatorOptions{backend: backend}, options...)
	if err != nil {
		return nil, err
	}

	container, _, err := newEmulator(ctx, opts)
	if err != nil {
		return nil, err
	}

	emu := &Emulator{container: container, opts: opts}
	_ = emu.captureImageProvenance(ctx)

	clients, err := bootstrapAndCreateClients(ctx, emu, opts)
	if err != nil {
		_ = emu.Close()
		return nil, err
	}

	// Env owns the emulator lifecycle — resources are cleaned up when the
	// container terminates, so disable schema teardown unless explicitly forced.
	disableSchemaTeardownUnlessForced(opts, clients)

	return &Env{Clients: clients, emulator: emu}, nil
}

// OpenClients connects to an existing [RuntimeHandle] and opens Spanner clients.
// Supported handles are [*Emulator], [*LazyRuntime], [*LazyEmulator], and the
// [Runtime] returned by [Run] or [Setup].
// When a lazy runtime is passed, it is started automatically on first use.
// The parameter type is intentionally limited to package-provided runtime values
// so callers can use lazy runtime handles without adding another startup method
// to the public [Runtime] interface.
// Options inherit the runtime's projectID, instanceID, and databaseID. When
// reopening against an existing runtime, automatic create and teardown behavior
// is disabled by default, so clients target the existing instance and database
// unless explicitly overridden where supported (for example via
// [EnableAutoConfig]).
// Call [Clients.Close] to close the clients when done.
// In tests, prefer [SetupClients] which handles cleanup automatically.
func OpenClients(ctx context.Context, runtime RuntimeHandle, options ...Option) (*Clients, error) {
	r, err := resolveRuntime(ctx, runtime)
	if err != nil {
		return nil, err
	}

	opts, err := r.inheritedOptions(options...)
	if err != nil {
		return nil, err
	}

	return bootstrapAndCreateClientsWithOptions(ctx, r.URI(), opts, r.ClientOptions())
}

// Deprecated: Use [SetupEmulator] (for tests) or [RunEmulator] instead.
//
// NewEmulator initializes Cloud Spanner Emulator.
// The emulator will be closed when teardown is called. You should call it.
func NewEmulator(ctx context.Context, options ...Option) (emulator *tcspanner.Container, teardown func(), err error) {
	opts, err := applyOptions(options...)
	if err != nil {
		return nil, nil, err
	}

	emulator, teardown, err = newEmulator(ctx, opts)
	if err != nil {
		return nil, nil, err
	}

	if err = bootstrap(ctx, opts, defaultClientOpts(emulator)...); err != nil {
		teardown()
		return nil, nil, err
	}

	return emulator, teardown, nil
}

// Deprecated: Use [SetupEmulatorWithClients] (for tests) or [RunEmulatorWithClients] instead.
//
// NewEmulatorWithClients initializes Cloud Spanner Emulator with Spanner clients.
// The emulator and clients will be closed when teardown is called. You should call it.
func NewEmulatorWithClients(ctx context.Context, options ...Option) (emulator *tcspanner.Container, clients *Clients, teardown func(), err error) {
	opts, err := applyOptions(options...)
	if err != nil {
		return nil, nil, nil, err
	}

	emulator, emulatorTeardown, err := newEmulator(ctx, opts)
	if err != nil {
		return nil, nil, nil, err
	}

	clients, err = bootstrapAndCreateClientsWithOptions(ctx, emulator.URI(), opts, defaultClientOpts(emulator))
	if err != nil {
		emulatorTeardown()
		return nil, nil, nil, err
	}
	disableSchemaTeardownUnlessForced(opts, clients)

	return emulator, clients, func() {
		if clients != nil {
			logCloseError("close clients", clients.Close())
		}
		emulatorTeardown()
	}, nil
}

// Deprecated: Use [SetupClients] (for tests) or [OpenClients] instead.
//
// NewClients setup existing Cloud Spanner Emulator with Spanner clients.
// The clients will be closed when teardown is called. You should call it.
func NewClients(ctx context.Context, emulator *tcspanner.Container, options ...Option) (clients *Clients, teardown func(), err error) {
	opts, err := applyOptions(options...)
	if err != nil {
		return nil, nil, err
	}

	clients, err = bootstrapAndCreateClientsWithOptions(ctx, emulator.URI(), opts, defaultClientOpts(emulator))
	if err != nil {
		return nil, nil, err
	}

	return clients, func() {
		if clients != nil {
			logCloseError("close clients", clients.Close())
		}
	}, nil
}
