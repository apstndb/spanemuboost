package spanemuboost

import (
	"context"
	"log"
	"os"
	"testing"
)

// runTestMain runs tests, closes the emulator, logs any close error, and exits.
func runTestMain(m *testing.M, close func() error) {
	code := m.Run()
	if err := close(); err != nil {
		log.Printf("spanemuboost: failed to close: %v", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// TestMain runs m.Run(), closes the emulator, and calls os.Exit with the
// appropriate code. A close failure is logged and causes a non-zero exit code.
//
// Because TestMain calls os.Exit, it must be the last statement in your
// TestMain function. If you need additional cleanup, refer to the
// source of this method and write the logic manually.
//
// Usage in TestMain:
//
//	func TestMain(m *testing.M) {
//	    var err error
//	    emulator, err = spanemuboost.RunEmulator(context.Background(),
//	        spanemuboost.EnableInstanceAutoConfigOnly(),
//	    )
//	    if err != nil { log.Fatal(err) }
//	    emulator.TestMain(m)
//	}
func (e *Emulator) TestMain(m *testing.M) {
	runTestMain(m, e.Close)
}

// TestMain runs m.Run(), closes the lazy runtime, and calls os.Exit with the
// appropriate code. A close failure is logged and causes a non-zero exit code.
// If the runtime was never started, Close is a no-op.
//
// Because TestMain calls os.Exit, it must be the last statement in your
// TestMain function. If you need additional cleanup, refer to the
// source of this method and write the logic manually.
//
// Usage in TestMain:
//
//	var lazy = spanemuboost.NewLazyRuntime(
//	    spanemuboost.BackendEmulator,
//	    spanemuboost.EnableInstanceAutoConfigOnly(),
//	)
//
//	func TestMain(m *testing.M) { lazy.TestMain(m) }
func (lr *LazyRuntime) TestMain(m *testing.M) {
	runTestMain(m, lr.Close)
}

// TestMain runs m.Run(), closes the lazy emulator, and calls os.Exit with the
// appropriate code. A close failure is logged and causes a non-zero exit code.
// If the emulator was never started, Close is a no-op.
//
// Because TestMain calls os.Exit, it must be the last statement in your
// TestMain function. If you need additional cleanup, refer to the
// source of this method and write the logic manually.
//
// Usage in TestMain:
//
//	var lazyEmu = spanemuboost.NewLazyEmulator(spanemuboost.EnableInstanceAutoConfigOnly())
//
//	func TestMain(m *testing.M) { lazyEmu.TestMain(m) }
func (le *LazyEmulator) TestMain(m *testing.M) {
	runTestMain(m, le.Close)
}

func setupLazy[T any](tb testing.TB, get func(context.Context) (T, error)) T {
	tb.Helper()
	value, err := get(tb.Context())
	if err != nil {
		tb.Fatal(err)
	}
	return value
}

// Setup starts the selected backend on first call (thread-safe via [sync.Once])
// and returns the cached [Runtime] on subsequent calls.
// It may run concurrently with [LazyRuntime.Close]; see [LazyRuntime] for the
// lifecycle invariant.
// It calls [testing.TB.Fatal] if startup fails.
// For use with [SetupClients] or [OpenClients], you can pass [*LazyRuntime] directly
// without calling Setup.
func (lr *LazyRuntime) Setup(tb testing.TB) Runtime {
	return setupLazy(tb, lr.Get)
}

// Setup starts the emulator on first call (thread-safe via [sync.Once]) and
// returns the cached [*Emulator] on subsequent calls.
// It may run concurrently with [LazyEmulator.Close]; see [LazyEmulator] for the
// lifecycle invariant.
// It calls [testing.TB.Fatal] if startup fails.
// For use with [SetupClients] or [OpenClients], you can pass [*LazyEmulator] directly
// without calling Setup.
func (le *LazyEmulator) Setup(tb testing.TB) *Emulator {
	return setupLazy(tb, le.Get)
}

func setupWithCleanup[T interface{ Close() error }](tb testing.TB, start func(context.Context) (T, error), closeTarget string) T {
	tb.Helper()

	value, err := start(tb.Context())
	if err != nil {
		tb.Fatal(err)
	}

	tb.Cleanup(func() {
		if err := value.Close(); err != nil {
			tb.Errorf("spanemuboost: failed to close %s: %v", closeTarget, err)
		}
	})

	// Record only resources acquired by this call. Emulator wrappers delegate
	// to this helper, so the backend-neutral API emits each attribute once.
	switch v := any(value).(type) {
	case Runtime:
		tb.Attr("spanemuboost.uri", v.URI())
	case *Env:
		recordEnvAttributes(tb, v.Clients)
	case *RuntimeEnv:
		recordEnvAttributes(tb, v.Clients)
	case *Clients:
		tb.Attr("spanemuboost.database_id", v.DatabaseID)
	}
	return value
}

func recordEnvAttributes(tb testing.TB, clients *Clients) {
	tb.Attr("spanemuboost.uri", clients.URI())
	tb.Attr("spanemuboost.database_id", clients.DatabaseID)
}

// SetupEmulator starts a Cloud Spanner Emulator and registers cleanup via [testing.TB.Cleanup].
// It records the endpoint as the spanemuboost.uri test attribute.
// It calls [testing.TB.Fatal] on setup error.
// Use [RunEmulator] if you need a [context.Context] or are not in a test.
// Note that [testing.M] does not implement [testing.TB], so use [RunEmulator] in TestMain.
func SetupEmulator(tb testing.TB, options ...Option) *Emulator {
	return setupWithCleanup(tb, func(ctx context.Context) (*Emulator, error) {
		return RunEmulator(ctx, options...)
	}, "emulator")
}

func setupOmni(tb testing.TB, options ...Option) Runtime {
	return setupWithCleanup(tb, func(ctx context.Context) (Runtime, error) {
		return runOmni(ctx, options...)
	}, "omni")
}

func setupOmniWithClients(tb testing.TB, options ...Option) *RuntimeEnv {
	return setupWithCleanup(tb, func(ctx context.Context) (*RuntimeEnv, error) {
		return runOmniWithClients(ctx, options...)
	}, "omni env")
}

// SetupEmulatorWithClients starts a Cloud Spanner Emulator with clients and registers
// cleanup via [testing.TB.Cleanup]. It calls [testing.TB.Fatal] on setup error.
// It records the spanemuboost.uri and spanemuboost.database_id test attributes.
// Use [RunEmulatorWithClients] if you need a [context.Context] or are not in a test.
func SetupEmulatorWithClients(tb testing.TB, options ...Option) *Env {
	return setupWithCleanup(tb, func(ctx context.Context) (*Env, error) {
		return RunEmulatorWithClients(ctx, options...)
	}, "env")
}

// SetupClients opens Spanner clients against an existing [RuntimeHandle] and
// registers cleanup via [testing.TB.Cleanup]. It records the resolved database ID
// as the spanemuboost.database_id test attribute. It calls [testing.TB.Fatal] on
// setup error. Supported handles are [*Emulator], [*LazyRuntime],
// [*LazyEmulator], and the [Runtime] returned by [Run] or [Setup].
// When a lazy runtime is passed, it is started automatically on first use.
// The parameter type is intentionally limited to package-provided runtime values
// so callers can use lazy runtime handles without adding another startup method
// to the public [Runtime] interface.
// Options inherit the runtime's projectID, instanceID, and databaseID.
// Use [OpenClients] if you need a [context.Context] or are not in a test.
func SetupClients(tb testing.TB, runtime RuntimeHandle, options ...Option) *Clients {
	tb.Helper()

	return setupWithCleanup(tb, func(ctx context.Context) (*Clients, error) {
		return OpenClients(ctx, runtime, options...)
	}, "clients")
}
