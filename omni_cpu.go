package spanemuboost

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"
)

// omniCPUTimeout bounds one limit change. [omniRuntime.Close] waits for a
// change in progress, so an unresponsive engine must not hold it indefinitely.
const omniCPUTimeout = 30 * time.Second

// SetOmniCPULimit changes the CPU ceiling of one running [BackendOmni]
// container without restarting it. Pass the [Runtime] from [Run], [Setup]
// or [RuntimeEnv.Runtime]. Attached endpoints are not eligible.
//
// The experimental control requires a Docker-compatible Linux engine with
// live CPU quota support. It has been tested with Docker on linux/arm64, not
// with Podman. It uses the engine selected by the Testcontainers environment,
// which must be the one that started the server.
//
// 1000 milliCPU is one CPU's worth of time, shared across eligible CPUs.
// Zero removes the quota on a normally started server. If a customizer
// started the container with NanoCPUs (Docker --cpus), use positive limits
// and restore the initial value explicitly. Docker ignores a zero NanoCPUs
// update. If a customizer set a CPU quota, zero removes that quota too, so
// pass its original value to restore it. The existing CPU period and cpuset
// are preserved.
//
// The operation checks Docker's reported settings. A warning or a readback
// failure can occur after an update has taken effect. One change, including
// the connection to the engine, takes at most 30 seconds or until ctx ends.
// Serialize changes per server and finish them before measuring queries.
func SetOmniCPULimit(ctx context.Context, runtime Runtime, milliCPU int64) error {
	o, ok := runtime.(*omniRuntime)
	if !ok || o == nil || o.container == nil {
		return errors.New("spanemuboost: CPU limits require a started, container-backed Omni runtime")
	}
	if milliCPU < 0 || milliCPU > math.MaxInt64/1_000_000 {
		return fmt.Errorf("spanemuboost: invalid CPU limit %d milliCPU", milliCPU)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !o.cpuMu.TryLock() {
		return errors.New("spanemuboost: Omni CPU limit change already in progress")
	}
	defer o.cpuMu.Unlock()
	if o.cpuClosed {
		return errors.New("spanemuboost: Omni runtime is closed")
	}

	return changeOmniCPU(ctx, func(ctx context.Context) (omniCPUEngine, error) {
		return testcontainers.NewDockerClientWithOpts(ctx)
	}, o.container.GetContainerID(), milliCPU)
}

type omniCPUEngine interface {
	omniCPUClient
	Close() error
}

func changeOmniCPU(ctx context.Context, connect func(context.Context) (omniCPUEngine, error), id string, milliCPU int64) error {
	ctx, cancel := context.WithTimeout(ctx, omniCPUTimeout)
	defer cancel()
	cli, err := connect(ctx)
	if err != nil {
		return fmt.Errorf("spanemuboost: connect to container engine: %w", err)
	}
	err = updateOmniCPU(ctx, cli, id, milliCPU)
	return errors.Join(err, cli.Close())
}

type omniCPUClient interface {
	ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error)
	ContainerUpdate(context.Context, string, client.ContainerUpdateOptions) (client.ContainerUpdateResult, error)
}

func updateOmniCPU(ctx context.Context, cli omniCPUClient, id string, milliCPU int64) error {
	inspect := func() (*container.HostConfig, error) {
		result, err := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			return nil, fmt.Errorf("spanemuboost: inspect Omni CPU settings: %w", err)
		}
		c := result.Container
		if id == "" || c.ID != id || c.State == nil || !c.State.Running || c.HostConfig == nil {
			return nil, errors.New("spanemuboost: cannot identify the running Omni container or its CPU settings")
		}
		return c.HostConfig, nil
	}
	before, err := inspect()
	if err != nil {
		return err
	}
	change, err := omniCPUChange(before, milliCPU)
	if err != nil {
		return err
	}
	// Never replay the full HostConfig. Memory, affinity and restart policy
	// are independent controls and may have changed since the inspection.
	result, err := cli.ContainerUpdate(ctx, id, client.ContainerUpdateOptions{Resources: &change})
	if err != nil {
		return fmt.Errorf("spanemuboost: update Omni CPU limit: %w", err)
	}
	if len(result.Warnings) > 0 {
		return fmt.Errorf("spanemuboost: Omni CPU update warning: %s", strings.Join(result.Warnings, ", "))
	}
	after, err := inspect()
	if err != nil {
		return err
	}
	if after.CPUPeriod != before.CPUPeriod || after.NanoCPUs != change.NanoCPUs || after.CPUQuota != change.CPUQuota {
		return fmt.Errorf("spanemuboost: cannot confirm %d milliCPU after update (NanoCPUs=%d, quota=%d, period=%d)",
			milliCPU, after.NanoCPUs, after.CPUQuota, after.CPUPeriod)
	}
	return nil
}

func omniCPUChange(host *container.HostConfig, milliCPU int64) (container.Resources, error) {
	var change container.Resources
	if host.NanoCPUs != 0 {
		if milliCPU == 0 || host.CPUPeriod != 0 || host.CPUQuota != 0 {
			return change, errors.New("spanemuboost: Docker --cpus requires a positive limit and no explicit CPU quota or period")
		}
		if milliCPU < 10 {
			return change, errors.New("spanemuboost: Docker --cpus requires at least 10 milliCPU")
		}
		change.NanoCPUs = milliCPU * 1_000_000
		return change, nil
	}
	if milliCPU == 0 {
		change.CPUQuota = -1
		return change, nil
	}

	// Docker uses a 100 ms CFS period when none is set. Preserve custom
	// periods and reject limits that would require rounding microseconds.
	period := host.CPUPeriod
	if period == 0 {
		period = 100_000
	}
	if period < 1_000 || period > 1_000_000 || milliCPU*period < 1_000_000 || milliCPU*period%1_000 != 0 {
		return change, fmt.Errorf("spanemuboost: cannot represent %d milliCPU at a %d us period with at least 1000 us of quota", milliCPU, period)
	}
	change.CPUQuota = milliCPU * period / 1_000
	return change, nil
}
