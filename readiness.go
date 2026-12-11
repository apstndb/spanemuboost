package spanemuboost

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"github.com/testcontainers/testcontainers-go/wait"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// WithReadinessLog replaces the startup log marker for an owned container.
// The marker is a literal, non-blank substring. This option cannot be combined
// with [WithListInstancesReadiness]. Attaching to an existing endpoint does not
// run startup checks.
func WithReadinessLog(marker string) Option {
	return func(opts *emulatorOptions) error {
		if strings.TrimSpace(marker) == "" {
			return errors.New("spanemuboost: WithReadinessLog requires a non-blank marker")
		}
		opts.readinessLog = marker
		return nil
	}
}

// WithListInstancesReadiness waits for a successful Spanner ListInstances RPC
// over the published gRPC port instead of a startup log. The RPC runs before
// bootstrap and needs neither a database nor a data session. This option
// cannot be combined with [WithReadinessLog].
func WithListInstancesReadiness() Option {
	return func(opts *emulatorOptions) error {
		opts.listInstancesReadiness = true
		return nil
	}
}

func (o *emulatorOptions) validateReadinessOptions() error {
	if o.listInstancesReadiness && o.readinessLog != "" {
		return errors.New("spanemuboost: WithReadinessLog and WithListInstancesReadiness are mutually exclusive")
	}
	return nil
}

func (o *emulatorOptions) startupProbe(port, defaultMarker string) wait.Strategy {
	if o.listInstancesReadiness {
		// Testcontainers' MultiStrategy expects pointer strategies.
		return &listInstancesProbe{port: port, project: o.ProjectPath()}
	}
	if o.readinessLog != "" {
		return wait.ForLog(o.readinessLog)
	}
	return wait.ForLog(defaultMarker)
}

type listInstancesProbe struct {
	port    string
	project string
}

func (p *listInstancesProbe) WaitUntilReady(ctx context.Context, target wait.StrategyTarget) error {
	host, err := target.Host(ctx)
	if err != nil {
		return fmt.Errorf("resolve ListInstances probe host: %w", err)
	}
	port, err := target.MappedPort(ctx, p.port)
	if err != nil {
		return fmt.Errorf("resolve ListInstances probe port: %w", err)
	}
	endpoint := net.JoinHostPort(host, port.Port())
	conn, err := grpc.NewClient("passthrough:///"+endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return fmt.Errorf("open ListInstances probe connection to %s: %w", endpoint, err)
	}
	defer func() {
		// The probe result is determined by the RPC. Closing its private
		// connection does not change readiness.
		_ = conn.Close()
	}()

	err = waitForListInstances(ctx, instancepb.NewInstanceAdminClient(conn), p.project)
	if err != nil {
		return fmt.Errorf("ListInstances readiness at %s for %s: %w", endpoint, p.project, err)
	}
	return nil
}

func waitForListInstances(ctx context.Context, client instancepb.InstanceAdminClient, parent string) error {
	const attemptTimeout = time.Second
	const retryDelay = 100 * time.Millisecond

	req := &instancepb.ListInstancesRequest{Parent: parent, PageSize: 1}
	for {
		attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		_, err := client.ListInstances(attemptCtx, req)
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), err)
		}
		switch status.Code(err) {
		case codes.Unavailable, codes.DeadlineExceeded:
		default:
			return err
		}
		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Join(ctx.Err(), err)
		case <-timer.C:
		}
	}
}
