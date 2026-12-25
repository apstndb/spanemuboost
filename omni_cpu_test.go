package spanemuboost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
)

func TestSetOmniCPULimitRejectsInvalidInputs(t *testing.T) {
	for _, runtime := range []Runtime{nil, (*omniRuntime)(nil), &omniRuntime{}, &AttachedRuntime{}, &Emulator{}} {
		if err := SetOmniCPULimit(t.Context(), runtime, 500); err == nil {
			t.Errorf("accepted %T", runtime)
		}
	}
	r := &omniRuntime{container: &testcontainers.DockerContainer{}}
	for _, milli := range []int64{-1, math.MaxInt64} {
		if err := SetOmniCPULimit(t.Context(), r, milli); err == nil {
			t.Errorf("accepted %d milliCPU", milli)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := SetOmniCPULimit(ctx, r, 500); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled update: %v", err)
	}
	r.cpuMu.Lock()
	err := SetOmniCPULimit(t.Context(), r, 500)
	r.cpuMu.Unlock()
	if err == nil {
		t.Fatal("accepted overlapping update")
	}
	r.cpuClosed = true
	if err := SetOmniCPULimit(t.Context(), r, 500); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("closed runtime: %v", err)
	}
}

type fakeCPUEngine struct {
	before, after     container.InspectResponse
	failUpdate        error
	warnings          []string
	inspects, updates int
	got               client.ContainerUpdateOptions
}

func (e *fakeCPUEngine) ContainerInspect(_ context.Context, id string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if id != "server" {
		return client.ContainerInspectResult{}, fmt.Errorf("wrong container %q", id)
	}
	e.inspects++
	if e.inspects == 1 {
		return client.ContainerInspectResult{Container: e.before}, nil
	}
	return client.ContainerInspectResult{Container: e.after}, nil
}

func (e *fakeCPUEngine) ContainerUpdate(_ context.Context, id string, opts client.ContainerUpdateOptions) (client.ContainerUpdateResult, error) {
	if id != "server" {
		return client.ContainerUpdateResult{}, fmt.Errorf("wrong container %q", id)
	}
	e.updates++
	e.got = opts
	return client.ContainerUpdateResult{Warnings: e.warnings}, e.failUpdate
}

func runningOmniCPU(res container.Resources) container.InspectResponse {
	return container.InspectResponse{ID: "server", State: &container.State{Running: true}, HostConfig: &container.HostConfig{Resources: res}}
}

func TestOmniCPUUpdate(t *testing.T) {
	for _, tt := range []struct {
		name    string
		current container.Resources
		milli   int64
		want    container.Resources
	}{
		{"default", container.Resources{}, 1250, container.Resources{CPUQuota: 125000}},
		{"period", container.Resources{CPUPeriod: 20000, CPUQuota: 20000}, 750, container.Resources{CPUQuota: 15000}},
		{"clear", container.Resources{CPUQuota: 50000}, 0, container.Resources{CPUQuota: -1}},
		{"docker-cpus", container.Resources{NanoCPUs: 1e9}, 500, container.Resources{NanoCPUs: 5e8}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.current.Memory = 1 << 30
			tt.current.CpusetCpus = "1-2"
			applied := tt.current
			applied.NanoCPUs, applied.CPUQuota = tt.want.NanoCPUs, tt.want.CPUQuota
			engine := fakeCPUEngine{before: runningOmniCPU(tt.current), after: runningOmniCPU(applied)}
			if err := updateOmniCPU(t.Context(), &engine, "server", tt.milli); err != nil {
				t.Fatal(err)
			}
			if engine.updates != 1 || engine.inspects != 2 || !reflect.DeepEqual(engine.got, client.ContainerUpdateOptions{Resources: &tt.want}) {
				t.Fatalf("Docker calls: %+v, resources: %+v", engine, engine.got.Resources)
			}
		})
	}
}

func TestOmniCPUUpdateFailures(t *testing.T) {
	running := runningOmniCPU(container.Resources{})
	for _, tt := range []struct {
		name        string
		before      container.InspectResponse
		milli       int64
		warnings    []string
		fail        error
		wantUpdates int
	}{
		{"unknown", container.InspectResponse{}, 500, nil, nil, 0},
		{"too-small", running, 9, nil, nil, 0},
		{"nano-too-small", runningOmniCPU(container.Resources{NanoCPUs: 1e9}), 9, nil, nil, 0},
		{"mixed", runningOmniCPU(container.Resources{NanoCPUs: 1e9, CPUPeriod: 100000}), 500, nil, nil, 0},
		{"rounding", runningOmniCPU(container.Resources{CPUPeriod: 10001}), 501, nil, nil, 0},
		{"clear-nanos", runningOmniCPU(container.Resources{NanoCPUs: 1e9}), 0, nil, nil, 0},
		{"failed", running, 500, nil, context.DeadlineExceeded, 1},
		{"warning", running, 500, []string{"ignored quota"}, nil, 1},
		{"unchanged", running, 500, nil, nil, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			engine := fakeCPUEngine{before: tt.before, after: running, warnings: tt.warnings, failUpdate: tt.fail}
			err := updateOmniCPU(t.Context(), &engine, "server", tt.milli)
			if err == nil || (tt.fail != nil && !errors.Is(err, tt.fail)) || engine.updates != tt.wantUpdates {
				t.Fatalf("err=%v, updates=%d, want failure with %d updates", err, engine.updates, tt.wantUpdates)
			}
		})
	}
}

type stalledCPUEngine struct {
	fakeCPUEngine
	stall  string
	closed bool
}

func (e *stalledCPUEngine) ContainerInspect(ctx context.Context, id string, opts client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if e.stall == "inspect" {
		<-ctx.Done()
		return client.ContainerInspectResult{}, ctx.Err()
	}
	return e.fakeCPUEngine.ContainerInspect(ctx, id, opts)
}

func (e *stalledCPUEngine) ContainerUpdate(ctx context.Context, id string, opts client.ContainerUpdateOptions) (client.ContainerUpdateResult, error) {
	if e.stall == "update" {
		<-ctx.Done()
		return client.ContainerUpdateResult{}, ctx.Err()
	}
	return e.fakeCPUEngine.ContainerUpdate(ctx, id, opts)
}

func (e *stalledCPUEngine) Close() error {
	e.closed = true
	return nil
}

func TestOmniCPUUpdateIsBounded(t *testing.T) {
	for _, stall := range []string{"connect", "inspect", "update"} {
		for _, limit := range []time.Duration{0, time.Second} {
			t.Run(fmt.Sprintf("%s/%s", stall, limit), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, want := t.Context(), omniCPUTimeout
					if limit != 0 { // an earlier caller deadline still applies
						var cancel context.CancelFunc
						ctx, cancel = context.WithTimeout(ctx, limit)
						defer cancel()
						want = limit
					}
					engine := &stalledCPUEngine{stall: stall}
					engine.before = runningOmniCPU(container.Resources{})
					start := time.Now()
					err := changeOmniCPU(ctx, func(ctx context.Context) (omniCPUEngine, error) {
						if stall == "connect" {
							<-ctx.Done()
							return nil, ctx.Err()
						}
						return engine, nil
					}, "server", 500)
					if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != want {
						t.Fatalf("returned %v after %s, want deadline after %s", err, time.Since(start), want)
					}
					if engine.closed != (stall != "connect") {
						t.Fatalf("engine client closed = %t", engine.closed)
					}
				})
			})
		}
	}
}

func TestOmniCPULimit(t *testing.T) {
	if os.Getenv("SPANEMUBOOST_ENABLE_OMNI_TESTS") == "" {
		t.Skip("set SPANEMUBOOST_ENABLE_OMNI_TESTS=1 to run Spanner Omni tests")
	}
	for _, label := range []string{"default", "docker-cpus", "custom-period"} {
		t.Run(label, func(t *testing.T) {
			probeOmniCPU(t, DefaultOmniImage, label)
		})
	}
}

func probeOmniCPU(t *testing.T, image, mode string) {
	t.Helper()
	period := int64(100_000)
	if mode == "custom-period" {
		period = 25_000
	}
	ctx, cancel := context.WithTimeout(t.Context(), omniStartupTimeout)
	defer cancel()
	env := SetupWithClients(t, BackendOmni, WithContainerImage(image),
		WithRandomDatabaseID(),
		WithSetupDDLs([]string{"CREATE TABLE T (K INT64 NOT NULL, V STRING(32)) PRIMARY KEY (K)"}),
		WithSetupRawDMLs([]string{"INSERT INTO T (K, V) VALUES (7, 'before')"}),
		WithContainerCustomizers(testcontainers.WithHostConfigModifier(func(h *container.HostConfig) {
			h.PortBindings = network.PortMap{network.MustParsePort(string(omniGRPCPort)): {{HostIP: netip.MustParseAddr("127.0.0.1")}}}
			switch mode {
			case "docker-cpus":
				h.NanoCPUs = 1_000_000_000
			case "custom-period":
				h.CPUPeriod, h.CPUQuota = period, 2*period
			}
		})))
	r := env.Runtime().(*omniRuntime)
	initial, err := r.container.Inspect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	steps := []int64{1000, 500, 1000, 0}
	if mode == "docker-cpus" {
		if err := SetOmniCPULimit(ctx, r, 0); err == nil {
			t.Fatal("Docker does not clear a NanoCPUs limit on zero")
		}
		steps = []int64{500, 1000}
	}
	for _, milli := range steps {
		if err := SetOmniCPULimit(ctx, r, milli); err != nil {
			t.Fatalf("%d milliCPU: %v", milli, err)
		}
		info, err := r.container.Inspect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if info.ID != initial.ID || info.State.StartedAt != initial.State.StartedAt || info.RestartCount != initial.RestartCount ||
			info.HostConfig.Memory != initial.HostConfig.Memory || info.HostConfig.CpusetCpus != initial.HostConfig.CpusetCpus ||
			info.HostConfig.CPUPeriod != initial.HostConfig.CPUPeriod {
			t.Fatal("changed server, memory or affinity")
		}
		cpuMax := readOmniTestCPUMax(t, ctx, r)
		want := fmt.Sprintf("%d %d", milli*period/1000, period)
		if milli == 0 {
			want = fmt.Sprintf("max %d", period)
		}
		if cpuMax != "" && cpuMax != want {
			t.Fatalf("cpu.max = %q, want %q", cpuMax, want)
		}
		row, err := env.Client.Single().ReadRow(ctx, "T", spanner.Key{int64(7)}, []string{"V"})
		if err != nil {
			t.Fatal(err)
		}
		var v string
		if err := row.Column(0, &v); err != nil || v != "before" {
			t.Fatalf("read %q, err %v", v, err)
		}
		t.Logf("image=%s milliCPU=%d cpu.max=%q quota=%d nanoCPUs=%d same server and row", image, milli, cpuMax, info.HostConfig.CPUQuota, info.HostConfig.NanoCPUs)
	}
	if err := env.Close(); err != nil {
		t.Fatal(err)
	}
	if err := SetOmniCPULimit(ctx, r, 1000); err == nil {
		t.Fatal("accepted a closed runtime")
	}
}

func readOmniTestCPUMax(t *testing.T, ctx context.Context, r *omniRuntime) string {
	t.Helper()
	status, output, err := r.container.Exec(ctx, []string{"/bin/cat", "/sys/fs/cgroup/cpu.max"}, tcexec.Multiplexed())
	if err != nil {
		t.Fatal(err)
	}
	if status != 0 {
		t.Log("cgroup v2 cpu.max unavailable, checked engine readback only")
		return ""
	}
	b, err := io.ReadAll(output)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}
