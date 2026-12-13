package spanemuboost

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestDatabaseFixture(t *testing.T) {
	lazy := NewLazyRuntime(BackendEmulator, EnableInstanceAutoConfigOnly())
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
	// Inject a pool size into the private transport to force a data-client
	// error after opening both admin clients. Session limits are ignored by
	// newer Spanner clients and cannot reliably trigger a failure here.
	db.state.transport = append(db.state.transport, option.WithGRPCConnectionPool(1))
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

	// Both the attached and started handles have finished provider selection.
	t.Setenv(testcontainersProviderEnv, "unsupported")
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
}

// Identical resource paths on two endpoints make path equality insufficient.
// Read the actual rows before and after closing the fixture.
func TestDatabaseFixtureEndpoint(t *testing.T) {
	a := SetupEmulator(t, EnableInstanceAutoConfigOnly())
	b := SetupEmulator(t, EnableInstanceAutoConfigOnly())
	ep, err := EndpointFromRuntime(a)
	if err != nil {
		t.Fatal(err)
	}
	spec := DatabaseSpec{Mode: TemporaryDatabase, ID: "same-path",
		DDLs: []string{"CREATE TABLE markers (id INT64 NOT NULL) PRIMARY KEY (id)"},
		DMLs: []spanner.Statement{spanner.NewStatement("INSERT INTO markers (id) VALUES (202)")}}
	other := SetupDatabase(t, b, spec)
	control := other.SetupClients(t, nil)
	overridden, err := NewAttachedRuntime(ep, WithClientOptionsForClient(option.WithEndpoint("passthrough:///"+b.URI())))
	if err != nil {
		t.Fatal(err)
	}
	spec.DMLs = []spanner.Statement{spanner.NewStatement("INSERT INTO markers (id) VALUES (101)")}
	if db, err := OpenDatabase(t.Context(), overridden, spec); db != nil || err == nil || !strings.Contains(err.Error(), "WithClientOptionsForClient") {
		t.Fatalf("expected endpoint override rejection, got %v", err)
	}
	assertFixtureMissing(t, a, spec.ID)
	t.Setenv("SPANNER_EMULATOR_HOST", b.URI())
	attached, err := NewAttachedRuntime(ep)
	if err != nil {
		t.Fatal(err)
	}
	db := SetupDatabase(t, attached, spec)
	if db.DatabasePath() != other.DatabasePath() {
		t.Fatal("expected identical paths")
	}
	check := func(c *Clients, want int64) {
		t.Helper()
		rows := c.Client.Single().Query(t.Context(), spanner.NewStatement("SELECT id FROM markers"))
		defer rows.Stop()
		var ids []int64
		err := rows.Do(func(row *spanner.Row) error {
			var id int64
			if err := row.Column(0, &id); err != nil {
				return err
			}
			ids = append(ids, id)
			return nil
		})
		if err != nil || len(ids) != 1 || ids[0] != want {
			t.Fatalf("markers = %v, %v, want [%d]", ids, err, want)
		}
	}
	first := db.SetupClients(t, nil)
	second := db.SetupClients(t, &spanner.ClientConfig{DisableNativeMetrics: true,
		QueryOptions: spanner.QueryOptions{Options: &sppb.ExecuteSqlRequest_QueryOptions{OptimizerVersion: "latest"}}})
	check(first, 101)
	check(second, 101)
	second.DatabaseID = "mutated"
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	first.DatabaseID = "mutated"
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	assertFixtureMissing(t, a, spec.ID)
	check(control, 202)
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
