// Package spanemuboost starts Cloud Spanner Emulator and experimental Spanner
// Omni and SpanBolt runtimes for tests. It bootstraps instances, databases,
// schema, and Spanner clients.
//
// The emulator path is the default and stable path. Use
// [SetupEmulatorWithClients] for simple tests. Use [SetupDatabase] to
// initialize a database once and open several clients against it.
//
// The Omni path uses [BackendOmni] through the backend-neutral APIs such as
// [Setup], [Run], [SetupWithClients], [RunWithClients], [OpenClients],
// [SetupClients], and [NewLazyRuntime]. Omni support is experimental. The
// shared-runtime pattern is especially important for Omni because each
// server runs in its own container. The default starts one server. A local
// Docker runtime started with [WithOmniSingleZone] can add one non-root
// server later with [AddOmniNonRoot].
//
// # Database fixtures
//
// [OpenDatabase] uses an existing instance. For tests with the Emulator,
// start it with [EnableInstanceAutoConfigOnly]. For experimental Omni,
// use the built-in instance. A lazy handle runs its own startup first.
//
//	db := spanemuboost.SetupDatabase(t, runtime, spanemuboost.DatabaseSpec{
//		Mode: spanemuboost.TemporaryDatabase,
//		DDLs: ddls,
//	})
//	first := db.SetupClients(t, nil)
//	second := db.SetupClients(t, &config)
//
// A [TemporaryDatabase] is dropped on fixture close, even with a random
// ID. A [RetainedDatabase] survives until explicitly dropped or its runtime
// stops. Both modes require a fresh database. Use [ExistingDatabase] to
// connect without applying setup statements or acquiring deletion rights.
//
// Fixtures use the same runtime endpoint for administration, seed DML and
// data clients. They reject [WithClientOptionsForClient] because even a
// single opaque option can change the endpoint. Pass a spanner.ClientConfig
// to [DatabaseFixture.OpenClients] for per-client query settings.
//
// The test helpers register cleanup automatically. Otherwise close the
// clients, then the fixture, then the runtime. Closing a fixture closes any
// remaining clients it opened. Package-level [OpenClients] and [SetupClients]
// keep their existing reuse and teardown behavior.
//
// # Verifying an image before bootstrap
//
// To migrate from [Run] or [Setup], move the backend and [WithContainerImage]
// value into a [RuntimeProfile]. Call [RuntimeProfile.Run] or
// [RuntimeProfile.Setup] with the remaining options. Set Platform to require
// a local OS and architecture observation. Add ManifestDigest for an exact
// platform manifest. Keep the descriptive tag in Image for Omni. If the
// image already pins a multi-platform index (such as [DefaultSpanBoltImage]),
// select a per-platform reference before requiring a manifest digest.
//
// A tag alone selects an image. For survey records, call [RuntimeProfile.Check]
// and require a locally observed platform and manifest before saving the result.
// Providers that omit these fields can still run unconstrained profiles.
// For an existing runtime, Check leaves cleanup to its owner. An attached
// endpoint's reported metadata cannot satisfy local inspection requirements.
//
// # Spanner Go client version policy
//
// The package requires cloud.google.com/go/spanner v1.82.0 so that adding
// experimental Omni support to a test suite preserves the option to use regular
// sessions with the Emulator or in production. Go selects one version of the
// Spanner client for the consuming module, even if only its tests import
// spanemuboost.
//
// With v1.82.0, [RecommendedOmniClientConfig] sets IsExperimentalHost, which
// enables multiplexed sessions for Omni. The managed Omni smoke tests cover
// the minimum client version. A consuming module may select a newer version.
// For external clients using v1.94.0
// or later, follow the [Spanner Omni Go guide]: set Type to spanner.OMNI and
// configure the transport for your endpoint. UsePlainText is appropriate for
// the local plaintext container.
//
// Before raising the requirement, weigh the Omni client features needed
// against support for multiplexed sessions on Emulator images and custom
// endpoints used downstream. With v1.94.0, the data client always uses
// multiplexed sessions. MinOpened and MaxOpened no longer size a session pool,
// including for temporary bootstrap clients and downstream production clients.
//
// # Startup readiness
//
// Startup readiness for owned containers defaults to each backend's port and
// startup log check (with a 60s startup deadline on Emulator and SpanBolt, and
// 5m on Omni). Use [WithReadinessLog] (or --ready-log in spanemuboost serve)
// to replace the startup log marker with a literal, non-blank substring. Use
// [WithListInstancesReadiness] (or --readiness=api in spanemuboost serve) to
// wait for a read-only ListInstances RPC (page size 1) over the published gRPC
// endpoint before database bootstrap instead of matching a log line. The RPC
// establishes admin endpoint readiness. The two options are mutually
// exclusive. Attaching to an existing endpoint performs no startup check.
//
// [WithOmniSingleZone] checks the deployment CLI's zone and server tables
// and always probes ListInstances, so it cannot use [WithReadinessLog].
// Verify a table read after seeding before timing data operations.
//
// # Omni image selection
//
// [BackendOmni] defaults to [DefaultOmniImage]. Use
// WithContainerImage(LatestLTSOmniImage) to select the latest known LTS image.
// Both constants pin versions known to this spanemuboost release; they do not
// query the registry at runtime. Omni support remains experimental.
//
// For default single-server startup, tags containing 2026.r1 through r3 (also spelled
// 2026-r1 through r3) use the flagless start-single-server command. The suffix
// need not be beta, and a tag is used even when followed by a digest. All
// other references use --listen-addresses=0.0.0.0 for container port forwarding.
// Later beta releases use these GA defaults too. Omni support remains
// experimental regardless of the upstream image's release designation.
//
// Select another image with [WithContainerImage]:
//
//	env, err := RunWithClients(ctx, BackendOmni,
//		WithContainerImage("us-docker.pkg.dev/spanner-omni/images/spanner-omni:2026.r3-beta"),
//	)
//
// The CLI equivalent is serve omni --image IMAGE. Startup uses the image's
// native entrypoint without running help probes or injecting a shell wrapper.
// Digest-only references and unrecognized tags use GA defaults. Selection uses
// the tag's name without inspecting the resolved image. A named tag may be
// retained before @sha256:... to select startup for a pinned older image.
// [WithContainerCustomizers] can override container commands when needed.
// Image selection affects new containers only; attached endpoints and reopened
// clients are unchanged.
//
// # Live CPU limits on Omni (experimental)
//
// Call [SetOmniCPULimit] after setup to adjust one running Omni Docker
// server without restarting it. A limit of 1000 milliCPU permits one CPU's
// worth of time across the same eligible CPUs. Pass zero to clear the
// quota on a default launch. For a container started with its own CPU limit,
// restore the original positive value explicitly. A limit set with Docker
// --cpus cannot be cleared.
//
// # SpanBolt (experimental)
//
// [BackendSpanBolt] defaults to [DefaultSpanBoltImage]. Use
// [WithContainerImage] or serve spanbolt --image IMAGE to select another
// image. Unset SPANNER_EMULATOR_HOST before selecting SpanBolt.
//
// [Spanner Omni Go guide]: https://docs.cloud.google.com/spanner-omni/go
package spanemuboost
