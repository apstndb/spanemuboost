package spanemuboost

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/descriptorpb"
)

// DatabaseMode specifies how a [DatabaseFixture] acquires and releases its database.
type DatabaseMode uint8

const (
	// TemporaryDatabase creates a database and drops it on fixture close.
	TemporaryDatabase DatabaseMode = iota + 1
	// RetainedDatabase creates a database and leaves it in the runtime on close.
	// A failed setup still rolls back confirmed creation.
	RetainedDatabase
	// ExistingDatabase requires a database that already exists and never drops it.
	ExistingDatabase
)

// DatabaseSpec describes one database within the runtime's existing instance.
// For either create mode, an empty ID generates a random name. A supplied ID
// must be unused. The zero dialect inherits the runtime's database dialect.
// ExistingDatabase requires an ID and forbids dialect and setup fields.
// FileDescriptorSet requires setup DDL. DML runs once after schema creation.
type DatabaseSpec struct {
	Mode              DatabaseMode
	ID                string
	Dialect           databasepb.DatabaseDialect
	DDLs              []string
	FileDescriptorSet *descriptorpb.FileDescriptorSet
	DMLs              []spanner.Statement
}

// ErrFixtureClosed is returned when opening clients on a closing or closed fixture.
var ErrFixtureClosed = errors.New("spanemuboost: database fixture is closed")

// DatabaseFixture manages one database and the clients opened through it.
// The caller owns the runtime and must keep it alive until the fixture closes.
// Do not replace the database under the same name while the fixture is open.
type DatabaseFixture struct {
	state *databaseFixtureState
}

type databaseFixtureState struct {
	opts       *emulatorOptions
	uri        string
	transport  []option.ClientOption
	admin      *database.DatabaseAdminClient
	drop       bool
	children   fixtureChildren
	closeState closeState
}

// prepare validates caller input before resolving a potentially lazy runtime.
func (s DatabaseSpec) prepare() (*emulatorOptions, error) {
	switch s.Mode {
	case TemporaryDatabase, RetainedDatabase:
		if s.ID == "" {
			s.ID = generateRandomID()
		}
	case ExistingDatabase:
		if s.Dialect != 0 || len(s.DDLs) != 0 || s.FileDescriptorSet != nil || len(s.DMLs) != 0 {
			return nil, errors.New("spanemuboost: ExistingDatabase does not accept dialect, DDL, descriptors or DML")
		}
	default:
		return nil, fmt.Errorf("spanemuboost: invalid database mode %d", s.Mode)
	}
	if err := validateResourceID("database", s.ID, minDatabaseIDLength, maxDatabaseIDLength); err != nil {
		return nil, err
	}
	if s.Dialect != 0 && s.Dialect != databasepb.DatabaseDialect_GOOGLE_STANDARD_SQL && s.Dialect != databasepb.DatabaseDialect_POSTGRESQL {
		return nil, fmt.Errorf("spanemuboost: unsupported database dialect %d", s.Dialect)
	}
	for _, ddl := range s.DDLs {
		if strings.TrimSpace(ddl) == "" {
			return nil, errors.New("spanemuboost: empty fixture DDL")
		}
	}
	for _, dml := range s.DMLs {
		if strings.TrimSpace(dml.SQL) == "" {
			return nil, errors.New("spanemuboost: empty fixture DML")
		}
	}
	if s.FileDescriptorSet != nil && len(s.DDLs) == 0 {
		return nil, errors.New("spanemuboost: fixture descriptors require setup DDL")
	}
	opts := &emulatorOptions{
		databaseID:            s.ID,
		databaseDialect:       s.Dialect,
		disableCreateInstance: true,
		disableCreateDatabase: s.Mode == ExistingDatabase,
		setupDDLs:             s.DDLs,
		setupDMLs:             s.DMLs,
	}
	if err := WithSetupFileDescriptorSet(s.FileDescriptorSet)(opts); err != nil {
		return nil, err
	}
	return opts, nil
}

// Inherit connection settings only. In particular, attached runtimes can
// carry their own setup statements, random IDs and forced teardown policy.
func fixtureOptions(rt runtimeInstance, opts *emulatorOptions) (*emulatorOptions, error) {
	var source *emulatorOptions
	switch r := rt.(type) {
	case *Emulator:
		source = r.opts
	case *omniRuntime:
		source = r.opts
	case *AttachedRuntime:
		source = r.opts
	}
	if source == nil {
		return nil, errors.New("spanemuboost: fixture requires an initialized runtime")
	}
	// An opaque data-client option can redirect seeds and readers while
	// the admin client still creates and drops databases on the original host.
	if len(source.clientOptionsForClient) != 0 {
		return nil, errors.New("spanemuboost: database fixtures do not support WithClientOptionsForClient, which can override the runtime endpoint")
	}
	// The provider is already resolved. Keep backend validation below
	// without consulting launch-time environment settings a second time.
	opts.containerProviderSet = true
	opts.backend = backendForRuntime(rt)
	opts.projectID, opts.instanceID = source.projectID, source.instanceID
	opts.clientConfig = source.clientConfig
	opts.disableBackendGuardrails = source.disableBackendGuardrails
	if opts.databaseDialect == 0 {
		opts.databaseDialect = source.databaseDialect
	}
	if opts.backend == BackendOmni {
		return finalizeOmniOptions(opts)
	}
	return finalizeOptions(opts)
}

// OpenDatabase acquires a database without taking ownership of rt or its
// instance. Lazy handles start on first use, including their own bootstrap.
// A runtime configured with [WithClientOptionsForClient] is rejected before
// fixture database operations, even for options such as interceptors. These
// opaque options can redirect the data client away from the admin endpoint.
// The spec alone controls fixture initialization and cleanup. Creation fails
// with codes.AlreadyExists on collision. If creation cannot be confirmed,
// the error identifies the path and no database is dropped by name.
func OpenDatabase(ctx context.Context, rt RuntimeHandle, spec DatabaseSpec) (_ *DatabaseFixture, retErr error) {
	opts, err := spec.prepare()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r, err := resolveRuntime(ctx, rt)
	if err != nil {
		return nil, err
	}
	opts, err = fixtureOptions(r, opts)
	if err != nil {
		return nil, err
	}
	transport := r.ClientOptions()
	admin, err := database.NewDatabaseAdminClient(ctx, transport...)
	if err != nil {
		return nil, err
	}
	var created bool
	defer func() {
		if retErr != nil {
			if created {
				retErr = errors.Join(retErr, rollbackCreatedResources(nil, admin, opts, createdSchemaResources{database: true}))
			}
			retErr = errors.Join(retErr, admin.Close())
		}
	}()

	if spec.Mode == ExistingDatabase {
		if _, err := admin.GetDatabase(ctx, &databasepb.GetDatabaseRequest{Name: opts.DatabasePath()}); err != nil {
			return nil, fmt.Errorf("get database %s: %w", opts.DatabasePath(), err)
		}
	} else {
		result, err := createDatabase(ctx, opts, admin)
		created = result.created
		if err != nil {
			path := opts.DatabasePath()
			if result.operation != "" {
				path += " (operation " + result.operation + ")"
			}
			switch {
			case !result.submitted:
				return nil, fmt.Errorf("creation of %s not submitted: %w", path, err)
			case !created && status.Code(err) != codes.AlreadyExists:
				return nil, fmt.Errorf("creation of %s not confirmed, no drop attempted: %w", path, err)
			default:
				return nil, fmt.Errorf("initialize database %s: %w", path, err)
			}
		}
		if err := seedDatabase(ctx, opts, transport); err != nil {
			return nil, fmt.Errorf("seed database %s: %w", opts.DatabasePath(), err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Freeze the target for all children. Discard seed data and prevent
	// each OpenClients call from repeating any schema operations.
	base := inheritedRuntimeOptions(opts)
	base.disableBackendGuardrails = opts.disableBackendGuardrails
	return &DatabaseFixture{state: &databaseFixtureState{
		opts: base, uri: r.URI(), transport: transport, admin: admin,
		drop: created && spec.Mode == TemporaryDatabase,
	}}, nil
}

// SetupDatabase calls [OpenDatabase] and registers fixture cleanup with tb.
func SetupDatabase(tb testing.TB, rt RuntimeHandle, spec DatabaseSpec) *DatabaseFixture {
	tb.Helper()
	return setupWithCleanup(tb, func(ctx context.Context) (*DatabaseFixture, error) {
		return OpenDatabase(ctx, rt, spec)
	}, "database fixture")
}

// DatabasePath returns the resolved database resource path, even after close.
func (db *DatabaseFixture) DatabasePath() string {
	if db == nil || db.state == nil {
		return ""
	}
	return db.state.opts.DatabasePath()
}

// OpenClients opens independent clients for this database. A nil cfg uses
// the runtime defaults. A supplied cfg replaces the data client configuration
// subject to backend guardrails. Closing these clients leaves the DB intact.
// If fixture close starts before registration, the new clients are closed
// and the call returns [ErrFixtureClosed]. Coordinate use of registered
// clients with Close, which may close them immediately after registration.
func (db *DatabaseFixture) OpenClients(ctx context.Context, cfg *spanner.ClientConfig) (*Clients, error) {
	if db == nil || db.state == nil || !db.state.children.begin() {
		return nil, ErrFixtureClosed
	}
	s := db.state
	defer s.children.opening.Done()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	opts := *s.opts
	if cfg != nil {
		opts.clientConfig = cfg
		if opts.backend == BackendOmni {
			opts.clientConfig = finalizeManagedOmniClientConfig(cfg, opts.disableBackendGuardrails)
		}
	}
	c, err := bootstrapAndCreateClientsWithOptions(ctx, s.uri, &opts, s.transport)
	if err != nil {
		return nil, err
	}
	return s.children.publish(c)
}

// SetupClients calls [DatabaseFixture.OpenClients] and registers client cleanup with tb.
func (db *DatabaseFixture) SetupClients(tb testing.TB, cfg *spanner.ClientConfig) *Clients {
	tb.Helper()
	return setupWithCleanup(tb, func(ctx context.Context) (*Clients, error) {
		return db.OpenClients(ctx, cfg)
	}, "fixture clients")
}

// Close waits for pending opens, closes remaining clients, then drops a
// temporary database. Close is nil-safe and returns the first close result
// on subsequent calls. It never stops the runtime or deletes the instance.
func (db *DatabaseFixture) Close() error {
	if db == nil || db.state == nil {
		return nil
	}
	s := db.state
	return s.closeState.close(func() error {
		var errs []error
		for _, c := range s.children.drain() {
			errs = append(errs, c.Close())
		}
		if s.drop {
			ctx, cancel := newDropDatabaseContext()
			errs = append(errs, dropDatabaseWithRetry(ctx, s.admin, db.DatabasePath()))
			cancel()
		}
		errs = append(errs, s.admin.Close())
		return errors.Join(errs...)
	})
}

// Admission and closing share a mutex so Add cannot race Wait. Never hold
// the mutex across an RPC or a client Close, which calls remove itself.
type fixtureChildren struct {
	mu      sync.Mutex
	opening sync.WaitGroup
	closing bool
	live    map[*closeState]*Clients
}

func (f *fixtureChildren) begin() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closing {
		return false
	}
	f.opening.Add(1)
	return true
}

func (f *fixtureChildren) publish(c *Clients) (*Clients, error) {
	f.mu.Lock()
	if f.closing {
		f.mu.Unlock()
		// The open remains in the wait group until disposal finishes.
		if err := c.Close(); err != nil {
			return nil, errors.Join(ErrFixtureClosed, err)
		}
		return nil, ErrFixtureClosed
	}
	defer f.mu.Unlock()
	if f.live == nil {
		f.live = make(map[*closeState]*Clients)
	}
	c.closeState = &closeState{}
	c.fixture = f
	f.live[c.closeState] = c
	return c, nil
}

func (f *fixtureChildren) remove(key *closeState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.live, key)
}

func (f *fixtureChildren) drain() map[*closeState]*Clients {
	f.mu.Lock()
	f.closing = true
	f.mu.Unlock()
	f.opening.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	live := f.live
	f.live = nil
	return live
}
