package spanemuboost

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSpanBoltConfiguration(t *testing.T) {
	t.Setenv("SPANNER_EMULATOR_HOST", "")
	base := &emulatorOptions{backend: BackendSpanBolt}
	opts, err := applyOptionsWithBase(base)
	if err != nil || opts.emulatorImage != DefaultSpanBoltImage {
		t.Fatalf("SpanBolt options = %v, %v", opts, err)
	}
	override := "ghcr.io/strise/spanbolt:main"
	opts, err = applyOptionsWithBase(base, WithContainerImage(override))
	if err != nil || opts.emulatorImage != override {
		t.Fatalf("SpanBolt override = %v, %v", opts, err)
	}
	if _, err := applyOptionsWithBase(base, EnableLogRequests()); err == nil || !strings.Contains(err.Error(), "unsupported on SpanBolt") {
		t.Fatalf("SpanBolt with an Emulator gateway flag: %v", err)
	}
	cfg, err := ParseServeArgs([]string{"spanbolt", "--image", override})
	if err != nil || cfg.Backend != BackendSpanBolt {
		t.Fatalf("ParseServeArgs(spanbolt) = %+v, %v", cfg, err)
	}
	t.Setenv("SPANNER_EMULATOR_HOST", "127.0.0.1:1")
	if _, err := applyOptionsWithBase(base); err == nil || !strings.Contains(err.Error(), "unset SPANNER_EMULATOR_HOST") {
		t.Fatalf("SpanBolt with SPANNER_EMULATOR_HOST: %v", err)
	}
}

func TestSpanBoltRuntime(t *testing.T) {
	if os.Getenv("SPANEMUBOOST_ENABLE_SPANBOLT_TESTS") != "1" {
		t.Skip("set SPANEMUBOOST_ENABLE_SPANBOLT_TESTS=1 to start SpanBolt")
	}
	t.Setenv("SPANNER_EMULATOR_HOST", "")
	runtime := NewLazyRuntime(BackendSpanBolt)
	t.Cleanup(func() {
		if err := runtime.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, tc := range []struct {
		name    string
		dialect databasepb.DatabaseDialect
		ddl     string
	}{
		{"GoogleSQL", databasepb.DatabaseDialect_GOOGLE_STANDARD_SQL, "CREATE TABLE singers (id INT64 NOT NULL) PRIMARY KEY (id)"},
		{"PostgreSQL", databasepb.DatabaseDialect_POSTGRESQL, "CREATE TABLE singers (id bigint PRIMARY KEY)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clients := SetupClients(t, runtime,
				WithRandomDatabaseID(),
				WithDatabaseDialect(tc.dialect),
				WithSetupDDLs([]string{tc.ddl}),
				WithSetupRawDMLs([]string{"INSERT INTO singers (id) VALUES (7)"}),
			)
			stmt := spanner.NewStatement("SELECT id FROM singers ORDER BY id")
			var rows []struct {
				ID int64 `spanner:"id"`
			}
			if err := spanner.SelectAll(clients.Client.Single().Query(t.Context(), stmt), &rows); err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].ID != 7 {
				t.Fatalf("rows = %+v, want [7]", rows)
			}
			plan, err := clients.Client.Single().AnalyzeQuery(t.Context(), stmt)
			if err != nil || !slices.ContainsFunc(plan.GetPlanNodes(), func(node *spannerpb.PlanNode) bool { return node.GetDisplayName() == "Scan" }) {
				t.Fatalf("AnalyzeQuery = %v, %v; want a Scan", plan, err)
			}
		})
	}
	started, err := runtime.Get(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	endpoint, err := EndpointFromRuntime(started)
	if err != nil || endpoint.Backend != BackendSpanBolt {
		t.Fatalf("EndpointFromRuntime = %+v, %v", endpoint, err)
	}
	path := filepath.Join(t.TempDir(), "endpoint.json")
	if err := SaveEndpoint(path, endpoint); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPANEMUBOOST_ENDPOINT_FILE", path)
	attached, err := NewLazyRuntimeFromEnvOrStart(BackendSpanBolt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = attached.Close() })
	startedAttached, err := attached.Get(t.Context())
	if err != nil || startedAttached.URI() != started.URI() {
		t.Fatalf("attach to SpanBolt: %v, %v", startedAttached, err)
	}
	clients := SetupClients(t, attached, DisableAutoConfig())
	const rejectedID = "rejected-setup"
	failed, err := OpenClients(t.Context(), runtime,
		WithDatabaseID(rejectedID),
		WithDatabaseDialect(databasepb.DatabaseDialect_POSTGRESQL),
		WithSetupDDLs([]string{"invalid ddl"}),
	)
	if failed != nil {
		_ = failed.Close()
	}
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("OpenClients with invalid PostgreSQL DDL: %v", err)
	}
	rejectedPath := started.InstancePath() + "/databases/" + rejectedID
	_, err = clients.DatabaseClient.GetDatabase(t.Context(), &databasepb.GetDatabaseRequest{Name: rejectedPath})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("GetDatabase after failed DDL: %v, want NotFound", err)
	}
}
