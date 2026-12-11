package spanemuboost

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestReadinessOptions(t *testing.T) {
	t.Setenv("SPANNER_EMULATOR_HOST", "")
	for _, optionSet := range [][]Option{
		{WithReadinessLog(" ")},
		{WithReadinessLog("ready"), WithListInstancesReadiness()},
		{WithListInstancesReadiness(), WithReadinessLog("ready")},
	} {
		if _, err := applyOptions(optionSet...); err == nil {
			t.Fatal("Emulator accepted invalid readiness options")
		}
		if _, err := applyOmniOptions(optionSet...); err == nil {
			t.Fatal("Omni accepted invalid readiness options")
		}
		if _, err := applyOptionsWithBase(&emulatorOptions{backend: BackendSpanBolt}, optionSet...); err == nil {
			t.Fatal("SpanBolt accepted invalid readiness options")
		}
	}
}

func TestParseServeReadiness(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		marker  string
		wantAPI bool
		wantErr string
	}{
		{name: "default"},
		{name: "probe", args: []string{"--readiness=api"}, wantAPI: true},
		{name: "log", args: []string{"--readiness", "log", "--ready-log", "version=ready"}, marker: "version=ready"},
		{name: "implicit log", args: []string{"--ready-log=version=ready"}, marker: "version=ready"},
		{name: "blank", args: []string{"--ready-log= "}, wantErr: "non-blank"},
		{name: "missing", args: []string{"--readiness", "--with-default-database"}, wantErr: "requires a value"},
		{name: "unknown", args: []string{"--readiness=unknown"}, wantErr: "use log or api"},
		{name: "conflict", args: []string{"--readiness", "api", "--ready-log=ready"}, wantErr: "cannot be combined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseServeArgs(append([]string{"emulator"}, tc.args...))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ParseServeArgs error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			opts, err := applyOptions(cfg.Options...)
			if err != nil {
				t.Fatal(err)
			}
			if opts.readinessLog != tc.marker || opts.listInstancesReadiness != tc.wantAPI {
				t.Fatalf("marker = %q, API = %t; want %q, %t", opts.readinessLog, opts.listInstancesReadiness, tc.marker, tc.wantAPI)
			}
		})
	}
}

type readinessTestClient struct {
	instancepb.InstanceAdminClient
	t        *testing.T
	results  []error
	requests int
}

func (c *readinessTestClient) ListInstances(ctx context.Context, req *instancepb.ListInstancesRequest, _ ...grpc.CallOption) (*instancepb.ListInstancesResponse, error) {
	c.t.Helper()
	if req.GetParent() != "projects/probe-project" || req.GetPageSize() != 1 {
		c.t.Fatalf("ListInstances request = %v", req)
	}
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > time.Second {
		c.t.Fatalf("ListInstances needs a short per-call deadline, got %v, %t", deadline, ok)
	}
	if c.requests >= len(c.results) {
		c.t.Fatal("unexpected ListInstances retry")
	}
	err := c.results[c.requests]
	c.requests++
	return &instancepb.ListInstancesResponse{}, err
}

func TestWaitForListInstances(t *testing.T) {
	t.Run("retries and accepts an empty response", func(t *testing.T) {
		client := &readinessTestClient{t: t, results: []error{
			status.Error(codes.Unavailable, "starting"),
			status.Error(codes.DeadlineExceeded, "starting"),
			nil,
		}}
		if err := waitForListInstances(t.Context(), client, "projects/probe-project"); err != nil || client.requests != 3 {
			t.Fatalf("probe err = %v, requests = %d", err, client.requests)
		}
	})
	t.Run("fails fast on unsupported RPC", func(t *testing.T) {
		client := &readinessTestClient{t: t, results: []error{status.Error(codes.Unimplemented, "unsupported")}}
		if err := waitForListInstances(t.Context(), client, "projects/probe-project"); status.Code(err) != codes.Unimplemented || client.requests != 1 {
			t.Fatalf("probe err = %v, requests = %d", err, client.requests)
		}
	})
	t.Run("propagates cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		client := &readinessTestClient{t: t, results: []error{status.Error(codes.Unavailable, "starting")}}
		if err := waitForListInstances(ctx, client, "projects/probe-project"); !errors.Is(err, context.Canceled) {
			t.Fatalf("probe err = %v; want context.Canceled", err)
		}
	})
}

// The real startup path exercises Testcontainers' strategy composition as
// well as the published port and RPC.
func TestListInstancesReadinessRuntime(t *testing.T) {
	if os.Getenv("SPANEMUBOOST_ENABLE_SPANBOLT_TESTS") != "1" {
		t.Skip("set SPANEMUBOOST_ENABLE_SPANBOLT_TESTS=1 to start SpanBolt")
	}
	t.Setenv("SPANNER_EMULATOR_HOST", "")
	runtime, err := Run(t.Context(), BackendSpanBolt, WithListInstancesReadiness())
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
}
