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

	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
		children.add(c)
		children.opening.Done()
		live := <-done
		if len(live) != 1 || live[c.closeState] != c {
			t.Fatal("lost the client that finished opening during close")
		}

		// A copied client shares the same close state and must unregister
		// the original handle even when it closes first.
		var other fixtureChildren
		original := &Clients{}
		other.add(original)
		copied := *original
		if err := copied.Close(); err != nil {
			t.Fatal(err)
		}
		if len(other.drain()) != 0 {
			t.Fatal("registry retained closed child")
		}
	})
}

// A transport error can leave the outcome of CreateDatabase unknown.
// Reject all admin requests and record whether cleanup tries a blind drop.
func TestFixtureUnconfirmedCreate(t *testing.T) {
	t.Setenv("SPANNER_EMULATOR_HOST", "")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var creates, drops atomic.Int32
	server := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		method, _ := grpc.MethodFromServerStream(stream)
		switch {
		case strings.HasSuffix(method, "/CreateDatabase"):
			creates.Add(1)
		case strings.HasSuffix(method, "/DropDatabase"):
			drops.Add(1)
		}
		return status.Error(codes.Unknown, "lost response")
	}))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	rt, err := NewAttachedRuntime(Endpoint{Backend: BackendEmulator, URI: listener.Addr().String(), ProjectID: DefaultProjectID, InstanceID: DefaultInstanceID})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err = OpenDatabase(ctx, rt, DatabaseSpec{Mode: TemporaryDatabase, ID: "uncertain"})
	if err == nil || !strings.Contains(err.Error(), rt.InstancePath()+"/databases/uncertain") || !strings.Contains(err.Error(), "not confirmed") {
		t.Fatalf("missing uncertain create path: %v", err)
	}
	if creates.Load() == 0 || drops.Load() != 0 {
		t.Fatalf("creates = %d, drops = %d", creates.Load(), drops.Load())
	}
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
