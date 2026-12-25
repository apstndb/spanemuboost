package spanemuboost

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/docker/go-connections/nat"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"google.golang.org/api/option"
	"google.golang.org/api/option/internaloption"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

const (
	defaultOmniProjectID  = "default"
	defaultOmniInstanceID = "default"
	omniStartupTimeout    = 5 * time.Minute
)

// Recognize the pre-GA version in the tag without requiring a beta suffix.
// Token boundaries prevent r30 and later years from selecting legacy startup.
// A tag accompanying a digest is still a name hint; this does not inspect the
// resolved image. Existing container customizers can override the command.
var preGAOmniImageTag = regexp.MustCompile(`(?:^|[._-])2026[.-]r[1-3](?:$|[._-])`)

func defaultOmniStartArgs(image string) []string {
	image, _, _ = strings.Cut(image, "@")
	tagIndex := strings.LastIndex(image, ":")
	if tagIndex > strings.LastIndex(image, "/") && preGAOmniImageTag.MatchString(image[tagIndex+1:]) {
		return nil
	}
	return []string{"--listen-addresses=0.0.0.0"}
}

var omniGRPCPort = nat.Port("15000/tcp")

type omniRuntime struct {
	zone      *omniZone // only the root owns the deployment
	borrowed  bool      // a non-root server lives until the root closes
	container testcontainers.Container
	opts      *emulatorOptions
	uri       string

	closeState closeState

	// provenance is the startup container observation. Nil when inspect failed.
	provenance *ImageProvenance

	cpuMu     sync.Mutex
	cpuClosed bool
}

func (*omniRuntime) spanemuboostRuntime() {}

// URI returns the gRPC endpoint (host:port) of the Omni server.
func (o *omniRuntime) URI() string {
	return o.uri
}

// ClientOptions returns recommended [option.ClientOption] values for connecting
// to the Omni gRPC endpoint without authentication.
func (o *omniRuntime) ClientOptions() []option.ClientOption {
	return []option.ClientOption{
		option.WithEndpoint("passthrough:///" + o.URI()),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		internaloption.SkipDialSettingsValidation(),
	}
}

// RecommendedOmniClientConfig returns the recommended [spanner.ClientConfig]
// for a v1.82.0 Spanner data client connecting to the experimental Omni backend.
// For external clients using v1.94.0 or later, see the package client version
// policy for the Omni client type and endpoint transport settings.
// The helper remains part of the backend-neutral API surface, but its
// Omni-specific recommendations may evolve before v1.
func RecommendedOmniClientConfig() spanner.ClientConfig {
	return spanner.ClientConfig{
		DisableNativeMetrics: true,
		IsExperimentalHost:   true,
	}
}

func finalizeManagedOmniClientConfig(config *spanner.ClientConfig, disableBackendGuardrails bool) *spanner.ClientConfig {
	if config == nil {
		cfg := RecommendedOmniClientConfig()
		return &cfg
	}

	cfg := *config
	if !disableBackendGuardrails {
		// Guardrailed Omni managed clients must force the recommended transport
		// settings even when the caller supplied a custom ClientConfig.
		recommended := RecommendedOmniClientConfig()
		cfg.DisableNativeMetrics = recommended.DisableNativeMetrics
		cfg.IsExperimentalHost = recommended.IsExperimentalHost
	}
	return &cfg
}

// Close terminates the server and any zone resources that it owns.
func (o *omniRuntime) Close() error {
	if o != nil && o.borrowed {
		return nil
	}
	return o.closeOwned()
}

func (o *omniRuntime) closeOwned() error {
	if o == nil {
		return nil
	}
	return o.closeState.close(func() error {
		o.cpuMu.Lock()
		o.cpuClosed = true
		o.cpuMu.Unlock()
		if o.container == nil {
			return nil
		}
		if o.zone != nil {
			return o.zone.close(o.container)
		}
		ctx, cancel := newCloseContext()
		defer cancel()
		return o.container.Terminate(ctx)
	})
}

// ProjectID returns the project ID used by the Omni deployment.
func (o *omniRuntime) ProjectID() string { return o.opts.projectID }

// InstanceID returns the instance ID used by the Omni deployment.
func (o *omniRuntime) InstanceID() string { return o.opts.instanceID }

// DatabaseID returns the configured database ID.
func (o *omniRuntime) DatabaseID() string { return o.opts.databaseID }

// ProjectPath returns the project resource path.
func (o *omniRuntime) ProjectPath() string { return o.opts.ProjectPath() }

// InstancePath returns the instance resource path.
func (o *omniRuntime) InstancePath() string { return o.opts.InstancePath() }

// DatabasePath returns the database resource path.
func (o *omniRuntime) DatabasePath() string { return o.opts.DatabasePath() }

func runOmni(ctx context.Context, options ...Option) (Runtime, error) {
	opts, err := applyOmniOptions(options...)
	if err != nil {
		return nil, err
	}

	omni, err := startOmni(ctx, opts)
	if err != nil {
		return nil, err
	}
	if err := opts.finishStartup(ctx, omni, func() error {
		if err := bootstrapOmni(ctx, omni, opts); err != nil {
			return wrapOmniBootstrapError(err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return omni, nil
}

func runOmniWithClients(ctx context.Context, options ...Option) (*RuntimeEnv, error) {
	opts, err := applyOmniOptions(options...)
	if err != nil {
		return nil, err
	}

	omni, err := startOmni(ctx, opts)
	if err != nil {
		return nil, err
	}
	_ = omni.captureImageProvenance(ctx)
	clients, err := bootstrapAndCreateClientsWithOptions(ctx, omni.URI(), opts, omni.ClientOptions())
	if err != nil {
		closeErr := omni.Close()
		if closeErr != nil {
			return nil, errors.Join(wrapOmniBootstrapError(err), closeErr)
		}
		return nil, wrapOmniBootstrapError(err)
	}

	disableSchemaTeardownUnlessForced(opts, clients)

	return &RuntimeEnv{Clients: clients, runtime: omni}, nil
}

func (o *omniRuntime) inheritedOptions(options ...Option) (*emulatorOptions, error) {
	base := inheritedRuntimeOptions(o.opts)
	base.disableBackendGuardrails = o.opts.disableBackendGuardrails
	return applyOmniOptionsWithBase(base, options...)
}

func (o *omniRuntime) runtimePlatform(ctx context.Context) (string, error) {
	return containerPlatform(ctx, o.container)
}

func applyOmniOptions(options ...Option) (*emulatorOptions, error) {
	opts := &emulatorOptions{disableCreateInstance: true}
	for _, opt := range options {
		if err := opt(opts); err != nil {
			return nil, err
		}
	}
	return finalizeOmniOptions(opts)
}

func applyOmniOptionsWithBase(base *emulatorOptions, options ...Option) (*emulatorOptions, error) {
	opts := *base
	for _, opt := range options {
		if err := opt(&opts); err != nil {
			return nil, err
		}
	}
	if opts.omniSingleZone {
		return nil, errors.New("spanemuboost: WithOmniSingleZone requires a new owned Omni runtime")
	}
	return finalizeOmniOptions(&opts)
}

func finalizeOmniOptions(opts *emulatorOptions) (*emulatorOptions, error) {
	deployment := "Spanner Omni single-server"
	if opts.omniSingleZone {
		deployment = "Spanner Omni single-zone"
		if opts.readinessLog != "" {
			return nil, errors.New("spanemuboost: WithReadinessLog is incompatible with WithOmniSingleZone readiness checks")
		}
	}
	if err := opts.validateReadinessOptions(); err != nil {
		return nil, err
	}
	if opts.randomProjectID && opts.projectID != "" {
		return nil, fmt.Errorf("WithRandomProjectID() and WithProjectID() are mutually exclusive")
	}
	if opts.randomInstanceID && opts.instanceID != "" {
		return nil, fmt.Errorf("WithRandomInstanceID() and WithInstanceID() are mutually exclusive")
	}
	if opts.randomProjectID {
		if !opts.disableBackendGuardrails {
			return nil, omniGuardrailError("WithRandomProjectID() is unsupported for "+deployment+" because the deployment uses a fixed project", "use the built-in default project, or DisableBackendGuardrails() to bypass this validation")
		}
		opts.projectID = generateRandomID()
	}
	if opts.randomInstanceID {
		if !opts.disableBackendGuardrails {
			return nil, omniGuardrailError("WithRandomInstanceID() is unsupported for "+deployment+" because the deployment uses a fixed instance", "use the built-in default instance, or DisableBackendGuardrails() to bypass this validation")
		}
		opts.instanceID = generateRandomID()
	}
	if !opts.disableBackendGuardrails && opts.projectID != "" && opts.projectID != defaultOmniProjectID {
		return nil, omniGuardrailError(fmt.Sprintf("WithProjectID(%q) is unsupported for %s; only %q is known to work", opts.projectID, deployment, defaultOmniProjectID), "use the built-in default project, or DisableBackendGuardrails() to bypass this validation")
	}
	if !opts.disableBackendGuardrails && opts.instanceID != "" && opts.instanceID != defaultOmniInstanceID {
		return nil, omniGuardrailError(fmt.Sprintf("WithInstanceID(%q) is unsupported for %s; only %q is known to work", opts.instanceID, deployment, defaultOmniInstanceID), "use the built-in default instance, or DisableBackendGuardrails() to bypass this validation")
	}
	if !opts.disableCreateInstance && !opts.disableBackendGuardrails {
		return nil, omniGuardrailError("instance auto-configuration is unsupported for "+deployment+" because the built-in default instance cannot be created, updated, or deleted", "use the default behavior or EnableDatabaseAutoConfigOnly(), or DisableBackendGuardrails() to bypass this validation")
	}
	if len(opts.gatewayFlags) > 0 && !opts.disableBackendGuardrails {
		return nil, omniGuardrailError(fmt.Sprintf("emulator gateway flag options are unsupported for Spanner Omni; got %v", opts.gatewayFlags), "remove the emulator-only Option helpers (e.g. EnableFaultInjection, EnableLogRequests), or DisableBackendGuardrails() to bypass this validation")
	}
	if opts.randomDatabaseID && opts.databaseID != "" && !opts.randomDatabaseIDResolved {
		return nil, fmt.Errorf("WithRandomDatabaseID() and WithDatabaseID() are mutually exclusive")
	}
	if opts.randomDatabaseID && !opts.randomDatabaseIDResolved {
		opts.databaseID = generateRandomID()
		opts.randomDatabaseIDResolved = true
	}

	opts.emulatorImage = cmp.Or(opts.emulatorImage, DefaultOmniImage)
	opts.projectID = cmp.Or(opts.projectID, defaultOmniProjectID)
	opts.instanceID = cmp.Or(opts.instanceID, defaultOmniInstanceID)
	opts.databaseID = cmp.Or(opts.databaseID, DefaultDatabaseID)
	if err := validateResourceIDs(opts); err != nil {
		return nil, err
	}
	opts.clientConfig = finalizeManagedOmniClientConfig(opts.clientConfig, opts.disableBackendGuardrails)
	if err := applyContainerProviderEnv(opts); err != nil {
		return nil, err
	}
	if err := validateSetupFileDescriptorSet(opts); err != nil {
		return nil, err
	}
	return opts, nil
}

func omniGuardrailError(problem, suggestion string) error {
	return fmt.Errorf("spanemuboost: %s; %s", problem, suggestion)
}

func startOmni(ctx context.Context, opts *emulatorOptions) (*omniRuntime, error) {
	if opts.omniSingleZone {
		return startOmniZone(ctx, opts)
	}
	container, err := newOmni(ctx, opts)
	if err != nil {
		// Same as newEmulator: a failed GenericContainer start can still
		// return the container. Drop it before the caller discards the handle.
		return nil, terminateContainerAfterStartupError(container, err)
	}

	uri, err := container.PortEndpoint(ctx, string(omniGRPCPort), "")
	if err != nil {
		return nil, terminateContainerAfterStartupError(container, err)
	}

	omni := &omniRuntime{
		container: container,
		opts:      opts,
		uri:       uri,
	}
	return omni, nil
}

func wrapOmniBootstrapError(err error) error {
	message := "spanemuboost: bootstrap omni backend: %w"
	switch status.Code(err) {
	case codes.DeadlineExceeded, codes.Unavailable:
		return fmt.Errorf(message+"; verify that the environment satisfies the Spanner Omni software requirements: https://docs.cloud.google.com/spanner-omni/system-requirements#software-requirements", err)
	default:
		return fmt.Errorf(message, err)
	}
}

func newOmni(ctx context.Context, opts *emulatorOptions) (testcontainers.Container, error) {
	portWait := wait.ForExposedPort().SkipInternalCheck().WithStartupTimeout(omniStartupTimeout)
	probe := opts.startupProbe(string(omniGRPCPort), "Spanner is ready")
	strategies := []wait.Strategy{probe, portWait}
	if opts.listInstancesReadiness {
		strategies = []wait.Strategy{portWait, probe}
	}
	if logWait, ok := probe.(*wait.LogStrategy); ok {
		logWait.WithStartupTimeout(omniStartupTimeout)
	}
	req := testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        opts.emulatorImage,
			ExposedPorts: []string{string(omniGRPCPort)},
			Cmd:          append([]string{"start-single-server"}, defaultOmniStartArgs(opts.emulatorImage)...),
			WaitingFor: wait.ForAll(strategies...).
				WithStartupTimeoutDefault(omniStartupTimeout).
				WithDeadline(omniStartupTimeout),
		},
		Started: true,
	}
	automaticCmd := true
	for _, customizer := range opts.containerCustomizers {
		previousImage, previousCmd := req.Image, slices.Clone(req.Cmd)
		if err := customizer.Customize(&req); err != nil {
			return nil, err
		}
		// Once a customizer changes Cmd, it owns the command even if a later
		// customizer changes only Image. Clone above to observe in-place edits.
		if !slices.Equal(req.Cmd, previousCmd) {
			automaticCmd = false
		}
		if automaticCmd && req.Image != previousImage {
			req.Cmd = append([]string{"start-single-server"}, defaultOmniStartArgs(req.Image)...)
		}
	}
	return testcontainers.GenericContainer(ctx, req)
}

func bootstrapOmni(ctx context.Context, omni *omniRuntime, opts *emulatorOptions) error {
	return bootstrapWithManagedClientConfig(ctx, opts, omni.ClientOptions())
}
