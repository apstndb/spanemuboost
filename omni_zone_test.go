package spanemuboost

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
)

func TestOmniSingleZoneOptions(t *testing.T) {
	defaults, err := applyOmniOptions()
	if err != nil || defaults.omniSingleZone {
		t.Fatalf("changed default startup: %+v, %v", defaults, err)
	}
	opts, err := applyOmniOptions(WithOmniSingleZone(), WithListInstancesReadiness())
	if err != nil || !opts.omniSingleZone || opts.projectID != defaultOmniProjectID || opts.instanceID != defaultOmniInstanceID {
		t.Fatalf("options: %+v, %v", opts, err)
	}
	if _, err := applyOptions(WithOmniSingleZone()); err == nil {
		t.Fatal("accepted non-Omni backend")
	}
	if _, err := applyOmniOptions(WithOmniSingleZone(), WithProjectID("custom-project")); err == nil || !strings.Contains(err.Error(), "single-zone") {
		t.Fatalf("expected a single-zone guardrail error: %v", err)
	}
	if _, err := applyOmniOptions(WithOmniSingleZone(), WithReadinessLog("ready")); err == nil {
		t.Fatal("accepted conflicting readiness option")
	}
	if _, err := applyOmniOptionsWithBase(defaults, WithOmniSingleZone()); err == nil {
		t.Fatal("accepted configuration on existing runtime")
	}
}

func TestOmniZoneMembership(t *testing.T) {
	const single = "  zones/lab-local-a locations/lab-local false zones/lab-local-a/servers/omni-a:15000 READ_WRITE READY"
	if !zoneReady(single) || zoneReady(strings.Replace(single, "false", "true", 1)) || zoneReady(strings.Replace(single, "READY", "NOT_READY", 1)) {
		t.Fatal("zone readiness")
	}
	const root = "zones/lab-local-a/servers/omni-a:15000    omni-a    15000    true    READY\n"
	const peer = "zones/lab-local-a/servers/omni-b:15000    omni-b    15000    false   READY\n"
	const header = "NAME HOST PORT_BASE ROOT STATE\n"
	if !zoneMembersReady(header+root, false) || zoneMembersReady(root, true) || zoneMembersReady(root+peer, false) || !zoneMembersReady(header+peer+root, true) {
		t.Fatal("wrong cardinality or order")
	}
	for _, bad := range []string{
		header + peer, root + root, root + peer + peer,
		root + strings.Replace(peer, "lab-local-a", "lab-other-a", 1),
		root + strings.Replace(peer, "omni-b", "omni-a", 1),
		root + strings.Replace(peer, "false", "true", 1),
		root + strings.Replace(peer, "READY", "NOT_READY", 1),
		root + strings.Replace(peer, "15000", "15001", 1),
	} {
		if zoneMembersReady(bad, true) {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestOmniZoneJoinGuards(t *testing.T) {
	ctx := t.Context()
	for _, r := range []Runtime{nil, (*omniRuntime)(nil), &omniRuntime{}, &AttachedRuntime{}, &Emulator{}} {
		if _, err := AddOmniNonRoot(ctx, r); err == nil {
			t.Fatalf("accepted root %T", r)
		}
	}
	z := newOmniZone(nil, zoneLaunch{image: DefaultOmniImage, platform: "linux/arm64"})
	r := &omniRuntime{zone: z}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := AddOmniNonRoot(canceled, r); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled join: %v", err)
	}
	denied := errors.New("customization failed")
	_, err := AddOmniNonRoot(ctx, r, testcontainers.CustomizeRequestOption(func(_ *testcontainers.GenericContainerRequest) error { return denied }))
	if !errors.Is(err, denied) {
		t.Fatalf("customizer error: %v", err)
	}
	for _, opt := range []testcontainers.ContainerCustomizer{
		testcontainers.WithCmd("start-single-server"),
		testcontainers.WithImage("other"),
		testcontainers.WithImagePlatform("linux/amd64"),
		testcontainers.WithProvider(testcontainers.ProviderPodman),
		testcontainers.CustomizeRequestOption(func(req *testcontainers.GenericContainerRequest) error { req.Reuse = true; return nil }),
		testcontainers.CustomizeRequestOption(func(req *testcontainers.GenericContainerRequest) error { req.Hostname = "other"; return nil }),
		testcontainers.CustomizeRequestOption(func(req *testcontainers.GenericContainerRequest) error { req.NetworkMode = "host"; return nil }),
	} {
		if _, err := AddOmniNonRoot(ctx, r, opt); err == nil {
			t.Fatal("accepted a conflicting launch option")
		}
	}
	if _, err := AddOmniNonRoot(ctx, r, nil); err == nil || !strings.Contains(err.Error(), "customizer 0 is nil") {
		t.Fatalf("nil customizer: %v", err)
	}
	if z.attempted {
		t.Fatal("validation consumed join attempt")
	}
	z.mu.Lock()
	_, err = AddOmniNonRoot(ctx, r)
	z.mu.Unlock()
	if err == nil {
		t.Fatal("accepted concurrent join")
	}
	z.shutdown()
	if _, err := AddOmniNonRoot(ctx, r); err == nil {
		t.Fatal("accepted closed root")
	}
}

type inspectedZoneServer struct {
	testcontainers.Container
	info *container.InspectResponse
	err  error
}

func (s inspectedZoneServer) Inspect(context.Context) (*container.InspectResponse, error) {
	return s.info, s.err
}

func TestOmniZonePlatformManifest(t *testing.T) {
	// The Docker image ID can be the same OCI index on both containers.
	a := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: "sha256:manifest-a"}
	b := a
	b.Digest = "sha256:manifest-b"
	root := inspectedZoneServer{info: &container.InspectResponse{Image: "shared-index", ImageManifestDescriptor: &a}}
	other := inspectedZoneServer{info: &container.InspectResponse{Image: "shared-index", ImageManifestDescriptor: &b}}
	if err := checkZoneImage(root)(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	if err := checkZoneImage(root)(t.Context(), other); err == nil {
		t.Fatal("allowed different platform manifests under one image index")
	}
}

func TestOmniZoneImagePin(t *testing.T) {
	same := inspectedZoneServer{info: &container.InspectResponse{Image: "image-a"}}
	changed := inspectedZoneServer{info: &container.InspectResponse{Image: "image-b"}}
	if err := checkZoneImage(same)(t.Context(), same); err != nil {
		t.Fatal(err)
	}
	for _, other := range []inspectedZoneServer{
		{}, {info: &container.InspectResponse{}}, changed, {err: context.Canceled},
	} {
		if checkZoneImage(same)(t.Context(), other) == nil || checkZoneImage(other)(t.Context(), same) == nil {
			t.Fatal("allowed an unknown or mismatched image")
		}
	}
}

func TestOmniZoneRejectsInferredPodman(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///run/user/1000/podman/podman.sock")
	launch := zoneLaunch{image: DefaultOmniImage}
	if _, err := launch.request(nil); err == nil || !strings.Contains(err.Error(), "Podman") {
		t.Fatalf("inferred Podman: %v", err)
	}
	// An explicit provider overrides the inference, as in Testcontainers.
	if _, err := launch.request([]testcontainers.ContainerCustomizer{testcontainers.WithProvider(testcontainers.ProviderDocker)}); err != nil {
		t.Fatal(err)
	}
}

// configureZoneForTest applies the modifiers and pre-create hooks in the order
// used by Testcontainers.
func configureZoneForTest(t *testing.T, host string, customizers ...testcontainers.ContainerCustomizer) (container.Config, container.HostConfig, error) {
	t.Helper()
	t.Setenv("DOCKER_HOST", "")
	req, err := (zoneLaunch{image: DefaultOmniImage}).request(customizers)
	if err != nil {
		t.Fatal(err)
	}
	configureZoneRequest(&req, "bridge-a", host, "--root")
	var c container.Config
	var h container.HostConfig
	req.ConfigModifier(&c)
	req.HostConfigModifier(&h)
	for _, hooks := range req.LifecycleHooks {
		for _, hook := range hooks.PreCreates {
			if err := hook(t.Context(), req.ContainerRequest); err != nil {
				return c, h, err
			}
		}
	}
	return c, h, nil
}

func TestOmniZoneRequestSettings(t *testing.T) {
	legacy := testcontainers.CustomizeRequestOption(func(req *testcontainers.GenericContainerRequest) error {
		req.User, req.WorkingDir = "1000", "/work"
		req.Resources = container.Resources{Memory: 2 << 30, CPUQuota: 50_000}
		req.Binds, req.ExtraHosts = []string{"/a:/b"}, []string{"db:127.0.0.1"}
		req.CapAdd, req.CapDrop = []string{"NET_ADMIN"}, []string{"MKNOD"}
		req.ShmSize, req.Privileged, req.AutoRemove = 64<<20, true, true
		return nil
	})
	for _, host := range []string{zoneRoot, zoneMember} {
		wantConfig := container.Config{Hostname: host, User: "1000", WorkingDir: "/work"}
		_, base, err := configureZoneForTest(t, host)
		if err != nil {
			t.Fatal(err)
		}
		if base.NetworkMode != "bridge-a" || base.PublishAllPorts || len(base.PortBindings) != 1 {
			t.Fatalf("zone networking: %+v", base)
		}
		for _, bindings := range base.PortBindings {
			if len(bindings) != 1 || !bindings[0].HostIP.IsLoopback() {
				t.Fatalf("not loopback only: %+v", bindings)
			}
		}
		want := base
		want.Resources = container.Resources{Memory: 2 << 30, CPUQuota: 50_000}
		want.Binds, want.ExtraHosts = []string{"/a:/b"}, []string{"db:127.0.0.1"}
		want.CapAdd, want.CapDrop = []string{"NET_ADMIN"}, []string{"MKNOD"}
		want.ShmSize, want.Privileged, want.AutoRemove = 64<<20, true, true

		c, h, err := configureZoneForTest(t, host, legacy)
		if err != nil || !reflect.DeepEqual(c, wantConfig) || !reflect.DeepEqual(h, want) {
			t.Fatalf("request settings: %+v, %+v, %v", c, h, err)
		}
		// A modifier overrides one setting and keeps the others.
		want.Memory = 1 << 30
		_, h, err = configureZoneForTest(t, host, legacy, testcontainers.WithHostConfigModifier(func(h *container.HostConfig) { h.Memory = 1 << 30 }))
		if err != nil || !reflect.DeepEqual(h, want) {
			t.Fatalf("modifier and request settings: %+v, %v", h, err)
		}
	}
	for name, modify := range map[string]func(*container.HostConfig){
		"network": func(h *container.HostConfig) { h.NetworkMode = "host" },
		"publish": func(h *container.HostConfig) { h.PublishAllPorts = true },
		"ports": func(h *container.HostConfig) {
			h.PortBindings = network.PortMap{network.MustParsePort("15000/tcp"): {{HostPort: "15000"}}}
		},
	} {
		if _, _, err := configureZoneForTest(t, zoneRoot, testcontainers.WithHostConfigModifier(modify)); !errors.Is(err, errZoneControls) {
			t.Errorf("%s conflict: %v", name, err)
		}
	}
}

// scriptedZoneServer replaces the container calls used during startup.
type scriptedZoneServer struct {
	testcontainers.Container
	state     func() (*container.State, error)
	exec      func(ctx context.Context, cmd []string) (int, string, error)
	terminate func()
}

func (s scriptedZoneServer) State(ctx context.Context) (*container.State, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.state == nil {
		return &container.State{Running: true}, nil
	}
	return s.state()
}

func (s scriptedZoneServer) CopyToContainer(ctx context.Context, _ []byte, _ string, _ int64) error {
	return ctx.Err()
}

func (s scriptedZoneServer) Exec(ctx context.Context, cmd []string, options ...tcexec.ProcessOption) (int, io.Reader, error) {
	code, out, err := s.exec(ctx, cmd)
	return code, attachZoneOutput(cmd, bytes.NewReader(zoneFrame(stdcopy.Stdout, out)), options), err
}

// attachZoneOutput applies options before and after attaching, like Docker.
func attachZoneOutput(cmd []string, output io.Reader, options []tcexec.ProcessOption) io.Reader {
	o := tcexec.NewProcessOptions(cmd)
	for _, option := range options {
		option.Apply(o)
	}
	o.Reader = output
	for _, option := range options {
		option.Apply(o)
	}
	return o.Reader
}

// zoneFrame encodes a Docker stream frame: its type, three zero bytes, a
// length and the payload.
func zoneFrame(stream stdcopy.StdType, payload string) []byte {
	return append(binary.BigEndian.AppendUint32([]byte{byte(stream), 0, 0, 0}, uint32(len(payload))), payload...)
}

func (s scriptedZoneServer) Terminate(context.Context, ...testcontainers.TerminateOption) error {
	if s.terminate != nil {
		s.terminate()
	}
	return nil
}

type missingContainerError struct{}

func (missingContainerError) Error() string { return "no such container" }
func (missingContainerError) NotFound()     {}

func waitForCancel(ctx context.Context, _ []string) (int, string, error) {
	<-ctx.Done()
	return 0, "", ctx.Err()
}

func notReady(context.Context, []string) (int, string, error) { return 0, "NAME HOST\n", nil }

func TestOmniZoneStoppedServer(t *testing.T) {
	stopped := func() (*container.State, error) {
		return &container.State{ExitCode: 137, OOMKilled: true}, nil
	}
	for _, tt := range []struct {
		name         string
		server, root testcontainers.Container
		want         []string
	}{
		{"root during create", scriptedZoneServer{state: stopped, exec: waitForCancel}, nil, []string{zoneRoot, "exit code 137", "OOM killed true"}},
		{"root failed create", scriptedZoneServer{state: stopped, exec: func(context.Context, []string) (int, string, error) { return 1, "connection refused", nil }}, nil,
			[]string{zoneRoot, "exit code 137", "connection refused"}},
		{"joining server", scriptedZoneServer{state: stopped}, scriptedZoneServer{exec: notReady}, []string{zoneMember, "exit code 137"}},
		{"root during join", scriptedZoneServer{}, scriptedZoneServer{state: stopped, exec: notReady}, []string{zoneRoot, "exit code 137"}},
		{"removed", scriptedZoneServer{state: func() (*container.State, error) { return nil, missingContainerError{} }}, scriptedZoneServer{exec: notReady}, []string{zoneMember, "removed"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), omniStartupTimeout)
				defer cancel()
				start := time.Now()
				err := readyZoneServer(ctx, tt.server, tt.root, "projects/default")
				if _, ok := errors.AsType[*zoneServerStoppedError](err); !ok || errors.Is(err, context.Canceled) {
					t.Fatalf("want a stopped server, got %v", err)
				}
				for _, want := range tt.want {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q lacks %q", err, want)
					}
				}
				if elapsed := time.Since(start); elapsed > 2*zonePollInterval {
					t.Errorf("reported after %s", elapsed)
				}
			})
		})
	}
}

func TestOmniZoneReadinessInterrupted(t *testing.T) {
	// A failed inspection does not prove that a server stopped.
	unknown := func() (*container.State, error) { return nil, errors.New("engine unavailable") }
	for _, tt := range []struct {
		name         string
		server, root testcontainers.Container
	}{
		{"create", scriptedZoneServer{exec: waitForCancel}, nil},
		{"membership", scriptedZoneServer{state: unknown}, scriptedZoneServer{state: unknown, exec: notReady}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				time.AfterFunc(10*time.Second, cancel)
				start := time.Now()
				err := readyZoneServer(ctx, tt.server, tt.root, "projects/default")
				if _, stopped := errors.AsType[*zoneServerStoppedError](err); stopped || !errors.Is(err, context.Canceled) {
					t.Fatalf("want cancellation, got %v", err)
				}
				if elapsed := time.Since(start); elapsed != 10*time.Second {
					t.Errorf("returned after %s", elapsed)
				}
			})
		})
	}
}

func TestOmniZoneCloseInterruptsJoin(t *testing.T) {
	rootClosed := make(chan struct{})
	z := newOmniZone(nil, zoneLaunch{})
	root := &omniRuntime{zone: z, container: scriptedZoneServer{terminate: func() { close(rootClosed) }}}
	joining := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		z.mu.Lock()
		defer z.mu.Unlock()
		_, err := z.join(context.Background(), func(ctx context.Context) (*omniRuntime, error) {
			close(joining)
			<-ctx.Done()
			// The root must outlive cleanup of the interrupted join.
			select {
			case <-rootClosed:
				t.Error("closed the root before the join finished")
			case <-time.After(20 * time.Millisecond):
			}
			return nil, ctx.Err()
		})
		result <- err
	}()
	<-joining
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, errOmniZoneClosed) || !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted join: %v", err)
	}
	if _, err := AddOmniNonRoot(t.Context(), root); err == nil {
		t.Fatal("accepted a join after close")
	}
}

func TestOmniZoneCloseOwnsMember(t *testing.T) {
	var order []string
	z := newOmniZone(nil, zoneLaunch{})
	root := &omniRuntime{zone: z, container: scriptedZoneServer{terminate: func() { order = append(order, "root") }}}
	peer, err := z.join(t.Context(), func(context.Context) (*omniRuntime, error) {
		return &omniRuntime{container: scriptedZoneServer{terminate: func() { order = append(order, "peer") }}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(peer.Close(), peer.Close()); err != nil || len(order) != 0 {
		t.Fatalf("closed a borrowed server: %v, %v", order, err)
	}
	if err := errors.Join(root.Close(), root.Close()); err != nil || !reflect.DeepEqual(order, []string{"peer", "root"}) {
		t.Fatalf("close order: %v, %v", order, err)
	}
}

func TestOmniZoneCommandErrorIsBounded(t *testing.T) {
	server := scriptedZoneServer{exec: func(context.Context, []string) (int, string, error) {
		return 1, strings.Repeat("noise ", 100_000) + "final cause", nil
	}}
	_, err := zoneCommand(t.Context(), server, "create")
	if err == nil || len(err.Error()) > 2*zoneErrorLimit || !strings.Contains(err.Error(), "final cause") || !strings.Contains(err.Error(), "exit 1") {
		t.Fatalf("unexpected error length or content: %.200v", err)
	}
}

// pipedZoneServer runs a command whose output has no buffer. As in Docker,
// Exec returns only after the command has written everything.
type pipedZoneServer struct {
	testcontainers.Container
	output io.Reader
	exited chan struct{}
}

func (s pipedZoneServer) Exec(ctx context.Context, cmd []string, options ...tcexec.ProcessOption) (int, io.Reader, error) {
	output := attachZoneOutput(cmd, s.output, options)
	select {
	case <-s.exited:
		return 1, output, nil
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}
}

func TestOmniZoneCommandDrainsOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		r, w := io.Pipe()
		server := pipedZoneServer{output: r, exited: make(chan struct{})}
		go func() {
			for range 256 {
				_, _ = w.Write(zoneFrame(stdcopy.Stdout, strings.Repeat("o", 32<<10)))
				_, _ = w.Write(zoneFrame(stdcopy.Stderr, strings.Repeat("e", 32<<10)))
			}
			_, _ = w.Write(zoneFrame(stdcopy.Stderr, "final cause"))
			close(server.exited)
			_ = w.Close()
		}()
		output, err := zoneCommand(ctx, server, "create")
		if err == nil || !strings.Contains(err.Error(), "exit 1") || !strings.HasSuffix(err.Error(), "final cause") || len(err.Error()) > 3*zoneErrorLimit {
			t.Fatalf("unexpected error: %.200v", err)
		}
		if !output.truncated || len(output.buf) != zoneOutputKeep {
			t.Fatalf("kept %d bytes, truncated %t", len(output.buf), output.truncated)
		}
	})
}

func TestOmniZoneCommandCanceledWithOpenOutput(t *testing.T) {
	for _, exited := range []bool{false, true} {
		t.Run(fmt.Sprintf("exited=%t", exited), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				r, w := io.Pipe()
				defer func() {
					// This ends the reader, as stopping the container does.
					if err := w.Close(); err != nil {
						t.Error(err)
					}
				}()
				server := pipedZoneServer{output: r, exited: make(chan struct{})}
				if exited {
					close(server.exited)
				}
				if _, err := zoneCommand(ctx, server, "create"); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("want the deadline, got %v", err)
				}
			})
		})
	}
}

func TestOmniZoneTruncatedTableIsNotReady(t *testing.T) {
	const row = "zones/lab-local-a/servers/omni-a:15000 omni-a 15000 true READY\n"
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*zonePollInterval)
		defer cancel()
		server := scriptedZoneServer{exec: func(context.Context, []string) (int, string, error) {
			return 0, strings.Repeat("notice\n", zoneOutputKeep) + row, nil
		}}
		err := waitZoneTable(ctx, server, "servers", func(s string) bool { return zoneMembersReady(s, false) })
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("accepted a truncated table: %v", err)
		}
	})
}
