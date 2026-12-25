package spanemuboost

import (
	"context"
	"net/netip"
	"os"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"
)

func TestOmniSingleZoneJoin(t *testing.T) {
	if os.Getenv("SPANEMUBOOST_ENABLE_OMNI_TESTS") == "" {
		t.Skip("set SPANEMUBOOST_ENABLE_OMNI_TESTS=1 to run Spanner Omni tests")
	}
	probeOmniZone(t, DefaultOmniImage)
}

func zoneMemory(mib int64) testcontainers.ContainerCustomizer {
	return testcontainers.WithHostConfigModifier(func(h *container.HostConfig) {
		h.Memory = mib << 20
		h.MemorySwap = h.Memory
	})
}

func probeOmniZone(t *testing.T, image string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	start := time.Now()
	env, err := RunWithClients(ctx, BackendOmni,
		WithContainerImage(image), WithOmniSingleZone(), WithRandomDatabaseID(),
		WithSetupDDLs([]string{"CREATE TABLE T (K INT64 NOT NULL, V STRING(32)) PRIMARY KEY (K)"}),
		WithSetupRawDMLs([]string{"INSERT INTO T (K, V) VALUES (7, 'before')"}),
		WithContainerCustomizers(zoneMemory(2304)),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Close(); err != nil {
			t.Error(err)
		}
	})
	root := env.Runtime().(*omniRuntime)
	networkID := root.zone.network.ID
	read := func(c *spanner.Client, want string) {
		t.Helper()
		row, err := c.Single().ReadRow(ctx, "T", spanner.Key{int64(7)}, []string{"V"})
		if err != nil {
			t.Fatal(err)
		}
		var v string
		if err := row.Column(0, &v); err != nil || v != want {
			t.Fatalf("read %q, want %q, err %v", v, want, err)
		}
	}
	membership := func(wantPair bool) {
		t.Helper()
		out, err := zoneCommand(ctx, root.container, "servers", "list", "--zone="+zoneName, "--timeout=5s")
		if err != nil || !zoneMembersReady(out.String(), wantPair) {
			t.Fatalf("membership: %q, %v", out, err)
		}
		t.Logf("members:\n%s", out)
	}
	read(env.Client, "before")
	membership(false)
	t.Logf("image=%s root ready with data after %s", image, time.Since(start))
	initial, err := root.container.Inspect(ctx)
	if err != nil {
		t.Fatal(err)
	}

	start = time.Now()
	member, err := AddOmniNonRoot(ctx, root, zoneMemory(1792))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("non-root joined after %s", time.Since(start))
	membership(true)
	if member.DatabasePath() != root.DatabasePath() || member.URI() == root.URI() {
		t.Fatal("expected distinct endpoints on the same database")
	}
	peer := member.(*omniRuntime)
	for _, r := range []*omniRuntime{root, peer} {
		info, err := r.container.Inspect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if info.Image != initial.Image || !info.State.Running || info.RestartCount != 0 || info.State.OOMKilled {
			t.Fatal("unexpected image, restart or OOM")
		}
		if r == root && (info.ID != initial.ID || info.State.StartedAt != initial.State.StartedAt) {
			t.Fatal("root restarted")
		}
		if len(info.NetworkSettings.Networks) != 1 || len(info.NetworkSettings.Ports) != 1 {
			t.Fatalf("unexpected networks or ports: %+v", info.NetworkSettings)
		}
		for _, bindings := range info.NetworkSettings.Ports {
			if len(bindings) != 1 || bindings[0].HostIP != netip.MustParseAddr("127.0.0.1") {
				t.Fatalf("port bindings: %v", bindings)
			}
		}
	}
	// Closing a borrowed endpoint must leave both servers usable.
	if err := peer.Close(); err != nil {
		t.Fatal(err)
	}
	clients := SetupClients(t, peer)
	read(clients.Client, "before")
	if _, err := clients.Client.Apply(ctx, []*spanner.Mutation{spanner.Update("T", []string{"K", "V"}, []any{int64(7), "after"})}); err != nil {
		t.Fatal(err)
	}
	read(env.Client, "after")
	read(clients.Client, "after")
	t.Log("pre-join row read on peer, peer write observed on both endpoints")
	if _, err := AddOmniNonRoot(ctx, root); err == nil {
		t.Fatal("accepted a duplicate join")
	}
	if err := clients.Close(); err != nil {
		t.Fatal(err)
	}
	if err := env.Close(); err != nil {
		t.Fatal(err)
	}
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := AddOmniNonRoot(ctx, root); err == nil {
		t.Fatal("accepted join after close")
	}

	checkZoneRemoved(t, networkID, root.container.GetContainerID(), peer.container.GetContainerID())
}

func checkZoneRemoved(t *testing.T, networkID string, ids ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cli, err := testcontainers.NewDockerClientWithOpts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cli.Close(); err != nil {
			t.Error(err)
		}
	}()
	for _, id := range ids {
		servers, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: make(client.Filters).Add("id", id)})
		if err != nil || len(servers.Items) != 0 {
			t.Fatalf("want removed server, got %d matches, %v", len(servers.Items), err)
		}
	}
	networks, err := cli.NetworkList(ctx, client.NetworkListOptions{Filters: make(client.Filters).Add("id", networkID)})
	if err != nil || len(networks.Items) != 0 {
		t.Fatalf("want removed network, got %d matches, %v", len(networks.Items), err)
	}
	t.Log("servers and network removed")
}

func TestOmniSingleZoneCanceledJoin(t *testing.T) {
	if os.Getenv("SPANEMUBOOST_ENABLE_OMNI_TESTS") == "" {
		t.Skip("set SPANEMUBOOST_ENABLE_OMNI_TESTS=1 to run Spanner Omni tests")
	}
	root := Setup(t, BackendOmni, WithOmniSingleZone(), DisableAutoConfig(), WithContainerCustomizers(zoneMemory(2304))).(*omniRuntime)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var peerID string
	// Interrupt after Docker has started the second server, so cancellation
	// has to tear down a real container with a fresh cleanup context.
	hook := testcontainers.WithAdditionalLifecycleHooks(testcontainers.ContainerLifecycleHooks{
		PostStarts: []testcontainers.ContainerHook{func(_ context.Context, c testcontainers.Container) error {
			peerID = c.GetContainerID()
			cancel()
			return context.Canceled
		}},
	})
	label := startupLabel(t)
	member, err := AddOmniNonRoot(ctx, root, zoneMemory(1792), testcontainers.WithLabels(map[string]string{"spanemuboost.review": label}), hook)
	if err == nil || member != nil || peerID == "" {
		t.Fatalf("want interrupted non-root, got %v %v", member, err)
	}
	if ids := labeledContainerIDs(t, label); len(ids) != 0 {
		t.Fatalf("leaked a non-root: %v", ids)
	}
	info, err := root.container.Inspect(t.Context())
	if err != nil || !info.State.Running {
		t.Fatalf("root stopped after canceled join: %v", err)
	}
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	checkZoneRemoved(t, root.zone.network.ID, root.container.GetContainerID(), peerID)
}
