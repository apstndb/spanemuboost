package spanemuboost

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestFixtureRejectsInvalidSpecBeforeLazyStart(t *testing.T) {
	started := false
	rt := NewLazyRuntime(BackendEmulator, func(*emulatorOptions) error {
		started = true
		return errors.New("unexpected runtime startup")
	})
	for _, spec := range []DatabaseSpec{
		{}, {Mode: 99},
		{Mode: TemporaryDatabase, ID: "BAD"},
		{Mode: RetainedDatabase, ID: "/"},
		{Mode: TemporaryDatabase, Dialect: -1},
		{Mode: TemporaryDatabase, DDLs: []string{" "}},
		{Mode: TemporaryDatabase, DMLs: []spanner.Statement{{}}},
		{Mode: TemporaryDatabase, FileDescriptorSet: exampleShippingFileDescriptorSet()},
		{Mode: ExistingDatabase},
		{Mode: ExistingDatabase, ID: "db", Dialect: databasepb.DatabaseDialect_POSTGRESQL},
		{Mode: ExistingDatabase, ID: "db", DDLs: []string{"CREATE TABLE t"}},
		{Mode: ExistingDatabase, ID: "db", DMLs: []spanner.Statement{spanner.NewStatement("DELETE FROM t")}},
		{Mode: ExistingDatabase, ID: "db", FileDescriptorSet: exampleShippingFileDescriptorSet()},
	} {
		if _, err := OpenDatabase(t.Context(), rt, spec); err == nil || started {
			t.Fatalf("spec %+v: error = %v, started = %v", spec, err, started)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := OpenDatabase(ctx, rt, DatabaseSpec{Mode: TemporaryDatabase}); !errors.Is(err, context.Canceled) || started {
		t.Fatalf("canceled open: error = %v, started = %v", err, started)
	}
}

func TestFixtureZeroValue(t *testing.T) {
	for _, db := range []*DatabaseFixture{nil, {}} {
		if db.DatabasePath() != "" || db.Close() != nil {
			t.Fatal("unexpected zero fixture state")
		}
		if _, err := db.OpenClients(t.Context(), nil); !errors.Is(err, ErrFixtureClosed) {
			t.Fatalf("open: %v", err)
		}
	}
}

func TestFixtureChildrenDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var children fixtureChildren
		if !children.begin() {
			t.Fatal("initial open rejected")
		}
		done := make(chan map[*closeState]*Clients, 1)
		go func() { done <- children.drain() }()
		synctest.Wait()
		if children.begin() {
			t.Fatal("admitted a new child while closing")
		}
		select {
		case <-done:
			t.Fatal("close did not wait for the pending open")
		default:
		}
		c := &Clients{}
		got, err := children.publish(c)
		if got != nil || !errors.Is(err, ErrFixtureClosed) {
			t.Fatalf("publication during close = %v, %v", got, err)
		}
		if c.closeState == nil {
			t.Fatal("unpublished child was not closed")
		}
		if err := c.closeState.close(func() error { return errors.New("close did not run") }); err != nil {
			t.Fatal(err)
		}
		children.opening.Done()
		if len(<-done) != 0 {
			t.Fatal("unpublished child entered registry")
		}

		// A copied client shares the same close state and must unregister
		// the original handle even when it closes first.
		var other fixtureChildren
		original := &Clients{}
		if _, err := other.publish(original); err != nil {
			t.Fatal(err)
		}
		copied := *original
		if err := copied.Close(); err != nil {
			t.Fatal(err)
		}
		if len(other.drain()) != 0 {
			t.Fatal("registry retained closed child")
		}
	})
}

// Count every RPC, including unexpected data calls after a failed create.
type fixtureProbe struct {
	createErr             error
	waitCode              codes.Code
	cancelSeed            context.CancelFunc
	creates, drops, other atomic.Int32
}

func (p *fixtureProbe) serve(_ any, stream grpc.ServerStream) error {
	method, _ := grpc.MethodFromServerStream(stream)
	switch {
	case strings.HasSuffix(method, "/CreateDatabase"):
		p.creates.Add(1)
		if err := stream.RecvMsg(&databasepb.CreateDatabaseRequest{}); err != nil {
			return err
		}
		if p.createErr != nil {
			return p.createErr
		}
		op := &longrunningpb.Operation{Name: "operations/test", Done: true}
		if p.waitCode != codes.OK {
			op.Result = &longrunningpb.Operation_Error{Error: status.New(p.waitCode, "operation failed").Proto()}
		} else {
			resp, err := anypb.New(&databasepb.Database{})
			if err != nil {
				return err
			}
			op.Result = &longrunningpb.Operation_Response{Response: resp}
		}
		return stream.SendMsg(op)
	case strings.HasSuffix(method, "/DropDatabase"):
		p.drops.Add(1)
		if err := stream.RecvMsg(&databasepb.DropDatabaseRequest{}); err != nil {
			return err
		}
		return stream.SendMsg(&emptypb.Empty{})
	default:
		p.other.Add(1)
		if p.cancelSeed != nil && strings.HasPrefix(method, "/google.spanner.v1.Spanner/") {
			p.cancelSeed()
			return status.Error(codes.Canceled, "canceled during seed")
		}
		return status.Error(codes.Unimplemented, "unexpected call")
	}
}

func (p *fixtureProbe) attach(t *testing.T, options ...Option) *AttachedRuntime {
	t.Helper()
	t.Setenv("SPANNER_EMULATOR_HOST", "")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.UnknownServiceHandler(p.serve))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	rt, err := NewAttachedRuntime(Endpoint{
		Backend: BackendEmulator, URI: listener.Addr().String(),
		ProjectID: DefaultProjectID, InstanceID: DefaultInstanceID,
	}, options...)
	if err != nil {
		t.Fatal(err)
	}
	return rt
}

func (p *fixtureProbe) check(t *testing.T, creates, drops int32) {
	t.Helper()
	if p.creates.Load() != creates || p.drops.Load() != drops || (p.cancelSeed == nil && p.other.Load() != 0) {
		t.Fatalf("creates = %d, drops = %d, other calls = %d, want %d creates and %d drops",
			p.creates.Load(), p.drops.Load(), p.other.Load(), creates, drops)
	}
}

func TestFixtureCreation(t *testing.T) {
	spec := DatabaseSpec{Mode: RetainedDatabase, ID: "controlled",
		DMLs: []spanner.Statement{spanner.NewStatement("DELETE FROM records WHERE TRUE")}}
	t.Run("opaque", func(t *testing.T) {
		p := &fixtureProbe{}
		rt := p.attach(t, WithClientOptionsForClient(option.WithUserAgent("opaque")))
		for _, mode := range []DatabaseMode{TemporaryDatabase, RetainedDatabase, ExistingDatabase} {
			_, err := OpenDatabase(t.Context(), rt, DatabaseSpec{Mode: mode, ID: spec.ID})
			if err == nil || !strings.Contains(err.Error(), "WithClientOptionsForClient") {
				t.Fatalf("mode %v: %v", mode, err)
			}
		}
		p.check(t, 0, 0)
	})
	t.Run("lock", func(t *testing.T) {
		p := &fixtureProbe{}
		rt := p.attach(t)
		lock := instanceAdminSemaphore(rt.InstancePath())
		if err := lock.Acquire(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		defer lock.Release(1)
		ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
		defer cancel()
		_, err := OpenDatabase(ctx, rt, spec)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "not submitted") {
			t.Fatalf("lock timeout: %v", err)
		}
		p.check(t, 0, 0)
	})
	for _, tc := range []struct {
		name               string
		rpcErr             error
		waitCode, wantCode codes.Code
	}{
		{"transport", status.Error(codes.Unknown, "lost response"), codes.OK, codes.Unknown},
		{"collision", status.Error(codes.AlreadyExists, "already exists"), codes.OK, codes.AlreadyExists},
		{"wait-collision", nil, codes.AlreadyExists, codes.AlreadyExists},
		{"wait-error", nil, codes.Unknown, codes.Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &fixtureProbe{createErr: tc.rpcErr, waitCode: tc.waitCode}
			rt := p.attach(t)
			db, err := OpenDatabase(t.Context(), rt, spec)
			if db != nil || err == nil || status.Code(err) != tc.wantCode || !strings.Contains(err.Error(), rt.InstancePath()+"/databases/"+spec.ID) {
				t.Fatalf("open = %v, %v, want %v with path", db, err, tc.wantCode)
			}
			if tc.rpcErr == nil && !strings.Contains(err.Error(), "operations/test") {
				t.Fatalf("missing operation: %v", err)
			}
			if tc.wantCode == codes.Unknown && !strings.Contains(err.Error(), "not confirmed") {
				t.Fatalf("missing uncertainty: %v", err)
			}
			p.check(t, 1, 0)
		})
	}
	t.Run("cancel-seed", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		p := &fixtureProbe{cancelSeed: cancel}
		_, err := OpenDatabase(ctx, p.attach(t), spec)
		if err == nil || !strings.Contains(err.Error(), "seed database") || !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatalf("seed cancellation: %v, parent: %v", err, ctx.Err())
		}
		p.check(t, 1, 1)
	})
	t.Run("close", func(t *testing.T) {
		p := &fixtureProbe{}
		rt := p.attach(t)
		// Provider selection belongs to runtime startup. Changing the environment
		// after attachment must not affect fixture acquisition or cleanup.
		t.Setenv(testcontainersProviderEnv, "unsupported")
		db := SetupDatabase(t, rt, DatabaseSpec{Mode: TemporaryDatabase})
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				if err := db.Close(); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		p.check(t, 1, 1)
	})
}

func TestFixtureConcurrentClose(t *testing.T) {
	emu := SetupEmulator(t, EnableInstanceAutoConfigOnly())
	db := SetupDatabase(t, emu, DatabaseSpec{Mode: TemporaryDatabase, ID: "concurrent"})
	child := db.SetupClients(t, nil)
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			c, err := db.OpenClients(t.Context(), nil)
			if errors.Is(err, ErrFixtureClosed) {
				return
			}
			if err != nil {
				t.Error(err)
				return
			}
			if err := c.Close(); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			if err := child.Close(); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			if err := db.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	assertFixtureMissing(t, emu, "concurrent")
	// Reusing the name after close must not let a second close drop the replacement.
	next := SetupDatabase(t, emu, DatabaseSpec{Mode: TemporaryDatabase, ID: "concurrent"})
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	mustConsumeQuery(t, next.SetupClients(t, nil), "SELECT 1")
}
