package spanemuboost

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestDatabaseFixture(t *testing.T) {
	lazy := NewLazyRuntime(BackendEmulator, EnableInstanceAutoConfigOnly(),
		WithClientOptionsForClient(option.WithGRPCConnectionPool(1)))
	t.Cleanup(func() {
		if err := lazy.Close(); err != nil {
			t.Error(err)
		}
	})
	spec := DatabaseSpec{
		Mode: TemporaryDatabase,
		DDLs: []string{"CREATE TABLE singers (id INT64 NOT NULL) PRIMARY KEY (id)"},
		DMLs: []spanner.Statement{spanner.NewStatement("INSERT INTO singers (id) VALUES (7)")},
	}
	db := SetupDatabase(t, lazy, spec)
	a := db.SetupClients(t, nil)
	b := db.SetupClients(t, &spanner.ClientConfig{DisableNativeMetrics: true, UserAgent: "fixture-test"})
	if a.DatabasePath() != db.DatabasePath() || b.DatabasePath() != db.DatabasePath() || a.Client == b.Client {
		t.Fatal("expected independent clients on the same database")
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if len(db.state.children.live) != 1 {
		t.Fatal("closed child still registered")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := db.OpenClients(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled client open: %v", err)
	}
	// The runtime fixes the transport pool at one channel. A contradictory
	// per-client config fails after admin clients have already been opened.
	conflict := &spanner.ClientConfig{DisableNativeMetrics: true, NumChannels: 2}
	if bad, err := db.OpenClients(t.Context(), conflict); err == nil || bad != nil {
		t.Fatal("expected conflicting channel counts to reject the data client")
	}
	c := db.SetupClients(t, nil)
	for _, child := range []*Clients{b, c} {
		if _, err := child.Client.Single().ReadRow(t.Context(), "singers", spanner.Key{int64(7)}, []string{"id"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.OpenClients(t.Context(), nil); !errors.Is(err, ErrFixtureClosed) {
		t.Fatalf("open after close: %v", err)
	}
	assertFixtureMissing(t, lazy, a.DatabaseID)
}

func assertFixtureMissing(t *testing.T, rt RuntimeHandle, id string) {
	t.Helper()
	db, err := OpenDatabase(t.Context(), rt, DatabaseSpec{Mode: ExistingDatabase, ID: id})
	if db != nil {
		_ = db.Close()
	}
	if status.Code(err) != codes.NotFound {
		t.Fatalf("open missing database %q: %v, want NotFound", id, err)
	}
}

func TestDatabaseFixtureAttached(t *testing.T) {
	emu := SetupEmulator(t, EnableInstanceAutoConfigOnly())
	exerciseAttachedFixtures(t, emu)
}

func TestDatabaseFixtureOmni(t *testing.T) {
	if os.Getenv("SPANEMUBOOST_ENABLE_OMNI_TESTS") == "" {
		t.Skip("set SPANEMUBOOST_ENABLE_OMNI_TESTS=1 to run Omni fixture tests")
	}
	rt := Setup(t, BackendOmni, DisableAutoConfig())
	exerciseAttachedFixtures(t, rt)
}

func exerciseAttachedFixtures(t *testing.T, rt Runtime) {
	t.Helper()
	endpoint, err := EndpointFromRuntime(rt)
	if err != nil {
		t.Fatal(err)
	}
	// None of this constructor's bootstrap or teardown policy may leak
	// into the fixture or be replayed when a child opens.
	attached, err := NewAttachedRuntime(endpoint, WithRandomDatabaseID(),
		ForceSchemaTeardown(), WithSetupDDLs([]string{"invalid ddl"}),
		WithSetupRawDMLs([]string{"invalid dml"}))
	if err != nil {
		t.Fatal(err)
	}

	const sentinel = "fixture-retain"
	keep := SetupDatabase(t, attached, DatabaseSpec{
		Mode: RetainedDatabase, ID: sentinel,
		DDLs: []string{"CREATE TABLE keepme (id INT64 NOT NULL) PRIMARY KEY (id)"},
	})
	if err := keep.Close(); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []DatabaseMode{TemporaryDatabase, RetainedDatabase} {
		collision, err := OpenDatabase(t.Context(), attached, DatabaseSpec{
			Mode: mode, ID: sentinel,
			DMLs: []spanner.Statement{spanner.NewStatement("INSERT INTO keepme (id) VALUES (1)")},
		})
		if collision != nil || status.Code(err) != codes.AlreadyExists {
			t.Fatalf("mode %d collision: %v, want AlreadyExists", mode, err)
		}
	}
	for range 2 {
		db := SetupDatabase(t, attached, DatabaseSpec{Mode: TemporaryDatabase})
		client := db.SetupClients(t, nil)
		mustConsumeQuery(t, client, "SELECT 1")
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		assertFixtureMissing(t, attached, client.DatabaseID)
	}
	for _, handle := range []RuntimeHandle{attached, rt} {
		db := SetupDatabase(t, handle, DatabaseSpec{Mode: ExistingDatabase, ID: sentinel})
		child := db.SetupClients(t, nil)
		_, err := child.Client.Single().ReadRow(t.Context(), "keepme", spanner.Key{int64(1)}, []string{"id"})
		if status.Code(err) != codes.NotFound {
			t.Fatalf("collision modified sentinel: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDatabaseFixtureRollback(t *testing.T) {
	rt := SetupEmulator(t, EnableInstanceAutoConfigOnly())
	for _, spec := range []DatabaseSpec{
		{Mode: TemporaryDatabase, ID: "bad-ddl", DDLs: []string{"invalid ddl"}},
		{Mode: RetainedDatabase, ID: "bad-dml", DMLs: []spanner.Statement{spanner.NewStatement("INSERT INTO missing (id) VALUES (1)")}},
	} {
		if _, err := OpenDatabase(t.Context(), rt, spec); err == nil {
			t.Fatalf("%s: expected setup failure", spec.ID)
		}
		assertFixtureMissing(t, rt, spec.ID)
	}

	// Cancel during a data RPC, after confirmed creation. Rollback must
	// get a fresh context even for retained databases.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ep, err := EndpointFromRuntime(rt)
	if err != nil {
		t.Fatal(err)
	}
	attached, err := NewAttachedRuntime(ep, WithClientOptionsForClient(option.WithGRPCDialOption(
		grpc.WithChainUnaryInterceptor(func(context.Context, string, any, any, *grpc.ClientConn, grpc.UnaryInvoker, ...grpc.CallOption) error {
			cancel()
			return status.Error(codes.Canceled, "canceled during seed")
		}))))
	if err != nil {
		t.Fatal(err)
	}
	spec := DatabaseSpec{Mode: RetainedDatabase, ID: "cancel-seed", DMLs: []spanner.Statement{spanner.NewStatement("DELETE FROM missing WHERE TRUE")}}
	_, err = OpenDatabase(ctx, attached, spec)
	if ctx.Err() == nil || err == nil || !strings.Contains(err.Error(), "seed database") {
		t.Fatalf("expected canceled seed, got %v", err)
	}
	assertFixtureMissing(t, rt, spec.ID)
}

func TestDatabaseFixtureProto(t *testing.T) {
	emu := SetupEmulator(t, EnableInstanceAutoConfigOnly())
	db := SetupDatabase(t, emu, DatabaseSpec{
		Mode: TemporaryDatabase, DDLs: []string{"CREATE PROTO BUNDLE (`examples.shipping.Order`)"},
		FileDescriptorSet: exampleShippingFileDescriptorSet(),
	})
	mustConsumeQuery(t, db.SetupClients(t, nil), "SELECT 1")
}

func TestDatabaseFixtureSpanBoltPostgreSQL(t *testing.T) {
	if os.Getenv("SPANEMUBOOST_ENABLE_SPANBOLT_TESTS") != "1" {
		t.Skip("set SPANEMUBOOST_ENABLE_SPANBOLT_TESTS=1 to start SpanBolt")
	}
	t.Setenv("SPANNER_EMULATOR_HOST", "")
	rt := Setup(t, BackendSpanBolt, EnableInstanceAutoConfigOnly())
	spec := DatabaseSpec{Mode: RetainedDatabase, ID: "pg-rollback", Dialect: databasepb.DatabaseDialect_POSTGRESQL, DDLs: []string{"invalid ddl"}}
	if _, err := OpenDatabase(t.Context(), rt, spec); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected PostgreSQL DDL failure, got %v", err)
	}
	assertFixtureMissing(t, rt, spec.ID)
	spec.DDLs = []string{"CREATE TABLE singers (id bigint PRIMARY KEY)"}
	spec.Mode = TemporaryDatabase
	db := SetupDatabase(t, rt, spec)
	mustConsumeQuery(t, db.SetupClients(t, nil), "SELECT id FROM singers")
}
