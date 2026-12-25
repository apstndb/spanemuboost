package spanemuboost

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
)

const (
	zoneName       = "lab-local-a"
	zoneRoot       = "omni-a"
	zoneMember     = "omni-b"
	zoneConfigPath = "/tmp/spanemuboost-deployment.yaml"

	// Only roots belong in the initial deployment. Both the deployment
	// and the zone must allow growth.
	zoneConfig = `name: lab
single_server: false
location:
  - name: lab-local
zone:
  - name: ` + zoneName + `
    location: lab-local
    single_server: false
    root_server:
      - host: ` + zoneRoot + `
deployment_settings:
  security_settings:
    insecure_mode: true
`
)

const (
	zonePollInterval   = 500 * time.Millisecond
	zoneInspectTimeout = 5 * time.Second
	zoneOutputKeep     = 64 << 10 // bytes kept from each CLI output stream
	zoneErrorLimit     = 2 << 10  // bytes of each stream included in an error
)

// readyZoneServer initializes server and waits until it can serve. It stops
// early if server, or the root that it joins, is no longer running.
func readyZoneServer(ctx context.Context, server, root testcontainers.Container, project string) error {
	servers := map[string]testcontainers.Container{zoneRoot: server}
	if root != nil {
		servers = map[string]testcontainers.Container{zoneRoot: root, zoneMember: server}
	}
	watched, stop := watchZoneServers(ctx, servers)
	err := initZoneServer(watched, server, root, project)
	stop()
	if stopped, ok := errors.AsType[*zoneServerStoppedError](context.Cause(watched)); ok {
		// The watcher canceled the operation. Report why, not the cancellation.
		return stopped
	}
	if err != nil && ctx.Err() == nil {
		// A command can fail before the watcher's next check.
		if stopped := stoppedZoneServer(ctx, servers); stopped != nil {
			return errors.Join(stopped, err)
		}
	}
	return err
}

type zoneServerStoppedError struct {
	host  string
	state *container.State // nil when Docker no longer has the container
}

func (e *zoneServerStoppedError) Error() string {
	if e.state == nil {
		return fmt.Sprintf("spanemuboost: Omni server %s was removed during startup", e.host)
	}
	return fmt.Sprintf("spanemuboost: Omni server %s stopped during startup (exit code %d, OOM killed %t)", e.host, e.state.ExitCode, e.state.OOMKilled)
}

// stoppedZoneServer reports a server that Docker says is not running. Other
// inspection failures are not evidence that a server stopped.
func stoppedZoneServer(ctx context.Context, servers map[string]testcontainers.Container) error {
	ctx, cancel := context.WithTimeout(ctx, zoneInspectTimeout)
	defer cancel()
	for host, server := range servers {
		state, err := server.State(ctx)
		if _, missing := errors.AsType[interface {
			error
			NotFound()
		}](err); missing {
			return &zoneServerStoppedError{host: host}
		}
		if err == nil && state != nil && !state.Running {
			return &zoneServerStoppedError{host: host, state: state}
		}
	}
	return nil
}

// watchZoneServers returns a context that is canceled with a
// zoneServerStoppedError when a server stops. The caller must call stop, which
// waits for the watcher to finish.
func watchZoneServers(ctx context.Context, servers map[string]testcontainers.Container) (watched context.Context, stop func()) {
	watched, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(zonePollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-watched.Done():
				return
			case <-ticker.C:
				if err := stoppedZoneServer(watched, servers); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	return watched, func() {
		cancel(nil)
		<-done
	}
}

func initZoneServer(ctx context.Context, server, root testcontainers.Container, project string) error {
	joining := root != nil
	if !joining {
		root = server
		if err := root.CopyToContainer(ctx, []byte(zoneConfig), zoneConfigPath, 0o644); err != nil {
			return fmt.Errorf("spanemuboost: stage Omni deployment: %w", err)
		}
		if _, err := zoneCommand(ctx, root, "create", "--config-file="+zoneConfigPath, "--server-health-check-timeout=120s"); err != nil {
			return fmt.Errorf("spanemuboost: create Omni deployment: %w", err)
		}
	}

	// Server membership and ListInstances can succeed while the zone is
	// still initializing. Wait for the zone before issuing schema RPCs.
	if !joining {
		if err := waitZoneTable(ctx, root, "zones", zoneReady); err != nil {
			return err
		}
	}
	if err := waitZoneTable(ctx, root, "servers", func(s string) bool { return zoneMembersReady(s, joining) }); err != nil {
		return err
	}
	probe := listInstancesProbe{port: string(omniGRPCPort), project: project}
	return probe.WaitUntilReady(ctx, server)
}

func waitZoneTable(ctx context.Context, root testcontainers.Container, resource string, ready func(string) bool) error {
	args := []string{resource, "list", "--timeout=5s"}
	if resource == "servers" {
		args = append(args, "--zone="+zoneName)
	}
	for {
		output, err := zoneCommand(ctx, root, args...)
		// A truncated table could hide a server that is not ready.
		if err == nil && !output.truncated && ready(output.String()) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("spanemuboost: waiting for Omni %s (last output %q): %w", resource, output.tail(), errors.Join(ctx.Err(), err))
		case <-time.After(zonePollInterval):
		}
	}
}

func zoneReady(output string) bool {
	for line := range strings.Lines(output) {
		f := strings.Fields(line)
		if len(f) >= 4 && f[0] == "zones/"+zoneName && f[2] == "false" && f[len(f)-1] == "READY" {
			return true
		}
	}
	return false
}

// The deployment CLI emits a table with NAME, HOST, PORT_BASE, ROOT, STATE.
// Match exact rows in any order, ignoring the header and license notices.
func zoneMembersReady(output string, joining bool) bool {
	var root, peer bool
	for line := range strings.Lines(output) {
		f := strings.Fields(line)
		if len(f) == 0 || !strings.HasPrefix(f[0], "zones/") {
			continue
		}
		if len(f) != 5 || f[0] != "zones/"+zoneName+"/servers/"+f[1]+":15000" || f[2] != "15000" || f[4] != "READY" {
			return false
		}
		switch {
		case !root && f[1] == zoneRoot && f[3] == "true":
			root = true
		case !peer && f[1] == zoneMember && f[3] == "false":
			peer = true
		default:
			return false
		}
	}
	return root && peer == joining
}

// zoneCommand returns the end of the command's standard output. Its error
// includes less of it, because commands can print server logs.
func zoneCommand(ctx context.Context, server testcontainers.Container, args ...string) (*zoneOutput, error) {
	cmd := append([]string{"/google/spanner/bin/spanner", "--suppress-license-warning", "deployment"}, args...)
	var stdout, stderr zoneOutput
	drained := make(chan error, 1)
	// Exec polls for the exit code before it returns the output, so a command
	// that fills the connection's buffers would never exit. Read concurrently.
	// The built-in Multiplexed option also reads early, but it blocks Exec
	// until the command ends and ignores ctx.
	drain := tcexec.ProcessOptionFunc(func(o *tcexec.ProcessOptions) {
		// Exec applies options twice. Only the second time has a stream.
		if output := o.Reader; output != nil {
			go func() {
				_, err := stdcopy.StdCopy(&stdout, &stderr, output)
				drained <- err
			}()
		}
	})
	code, _, err := server.Exec(ctx, cmd, drain)
	if err != nil {
		// The reader still owns the buffers. Exec does not expose the
		// connection, so the reader ends when the command or container does.
		return new(zoneOutput), err
	}
	select {
	case err = <-drained:
	case <-ctx.Done():
		return new(zoneOutput), ctx.Err()
	}
	if err != nil {
		return new(zoneOutput), fmt.Errorf("read spanner deployment output: %w", err)
	}
	if code != 0 {
		return &stdout, fmt.Errorf("spanner deployment %s (exit %d): %s %s", args[0], code, stdout.tail(), stderr.tail())
	}
	return &stdout, nil
}

// zoneOutput keeps the last zoneOutputKeep bytes written to it.
type zoneOutput struct {
	buf       []byte
	truncated bool
}

func (o *zoneOutput) Write(p []byte) (int, error) {
	n := len(p)
	if n > zoneOutputKeep {
		p, o.truncated = p[n-zoneOutputKeep:], true
	}
	if drop := len(o.buf) + len(p) - zoneOutputKeep; drop > 0 {
		o.buf, o.truncated = append(o.buf[:0], o.buf[drop:]...), true
	}
	o.buf = append(o.buf, p...)
	return n, nil
}

func (o *zoneOutput) String() string { return string(o.buf) }

// tail returns a short excerpt for an error message.
func (o *zoneOutput) tail() string {
	b, truncated := o.buf, o.truncated
	if len(b) > zoneErrorLimit {
		b, truncated = b[len(b)-zoneErrorLimit:], true
	}
	s := strings.ToValidUTF8(string(b), "")
	if truncated {
		return "[truncated] " + s
	}
	return s
}
