package spanemuboost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"

	dcontainer "github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
)

func TestProfileRegistryWithHubPrefix(t *testing.T) {
	for _, image := range []string{DefaultEmulatorImage, DefaultOmniImage, LatestLTSOmniImage, DefaultSpanBoltImage} {
		if !backendImageRegistry(image) {
			t.Errorf("unexpected prefix restriction for %q", image)
		}
	}
	for _, image := range []string{"emulator", "org/image:tag", "docker.io/org/image", "gcr.io.example.org/other", "ghcr.io"} {
		if backendImageRegistry(image) {
			t.Errorf("unexpected prefix exemption for %q", image)
		}
	}
}

func TestProfileInvalidRequest(t *testing.T) {
	for _, backend := range []Backend{BackendEmulator, BackendSpanBolt, BackendOmni} {
		t.Run(string(backend), func(t *testing.T) {
			t.Setenv("SPANNER_EMULATOR_HOST", "")
			p := RuntimeProfile{Backend: backend}
			for name, opt := range map[string]Option{
				"image option": WithContainerImage(DefaultEmulatorImage),
				"build":        WithContainerCustomizers(testcontainers.WithDockerfile(testcontainers.FromDockerfile{Context: "."})),
				"reuse":        WithContainerCustomizers(testcontainers.WithReuseByName("existing")),
				"stopped":      WithContainerCustomizers(testcontainers.CustomizeRequestOption(func(r *testcontainers.GenericContainerRequest) error { r.Started = false; return nil })),
				"image":        WithContainerCustomizers(testcontainers.WithImage("other:v1")),
				"platform":     WithContainerCustomizers(testcontainers.WithImagePlatform("linux/arm64")),
				"modifier":     WithContainerCustomizers(testcontainers.WithConfigModifier(func(c *dcontainer.Config) { c.Image = "other:v1" })),
				"substitution": WithContainerCustomizers(testcontainers.WithImageSubstitutors(testcontainers.NewCustomHubSubstitutor("example.com"))),
			} {
				rt, err := p.Run(t.Context(), opt)
				if rt != nil || !errors.Is(err, ErrInvalidProfile) {
					t.Fatalf("%s: Run = %T, %v", name, rt, err)
				}
			}
		})
	}
}

type profileContainer struct {
	testcontainers.Container
	inspect   func(context.Context) (*dcontainer.InspectResponse, error)
	terminate func(context.Context) error
}

func (c profileContainer) Inspect(ctx context.Context) (*dcontainer.InspectResponse, error) {
	return c.inspect(ctx)
}

func (c profileContainer) Terminate(ctx context.Context, _ ...testcontainers.TerminateOption) error {
	return c.terminate(ctx)
}

func TestProfileBootstrapGate(t *testing.T) {
	inspectErr, cleanupErr, cause := errors.New("inspect failed"), errors.New("terminate failed"), errors.New("caller stopped")
	for _, tc := range []struct {
		name       string
		platform   string
		cancel     bool
		inspectErr error
		want       error
	}{
		{"best effort", "", false, inspectErr, nil},
		{"missing", "linux/arm64", false, inspectErr, ErrInsufficientEvidence},
		{"canceled", "linux/arm64", true, inspectErr, context.Canceled},
		{"mismatch", "linux/amd64", false, nil, ErrProfileMismatch},
		{"verified", "linux/arm64", false, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			var bootstrapCalls, closeCalls int
			opts := &emulatorOptions{profile: &RuntimeProfile{Backend: BackendOmni, Platform: tc.platform}}
			rt := &omniRuntime{opts: opts, container: profileContainer{
				inspect: func(context.Context) (*dcontainer.InspectResponse, error) {
					if tc.cancel {
						cancel(cause)
					}
					if tc.inspectErr != nil {
						return nil, tc.inspectErr
					}
					return &dcontainer.InspectResponse{Platform: "linux/arm64"}, nil
				},
				terminate: func(cleanup context.Context) error {
					closeCalls++
					if _, ok := cleanup.Deadline(); !ok || cleanup.Err() != nil {
						t.Error("expected fresh bounded cleanup")
					}
					return cleanupErr
				},
			}}
			err := opts.finishStartup(ctx, rt, func() error { bootstrapCalls++; return nil })
			if tc.want == nil {
				if err != nil || closeCalls != 0 || bootstrapCalls != 1 {
					t.Fatalf("err=%v close=%d bootstrap=%d", err, closeCalls, bootstrapCalls)
				}
				return
			}
			if closeCalls != 1 || bootstrapCalls != 0 {
				t.Fatalf("close=%d bootstrap=%d", closeCalls, bootstrapCalls)
			}
			for _, want := range []error{tc.want, cleanupErr, tc.inspectErr, context.Cause(ctx)} {
				if want != nil && !errors.Is(err, want) {
					t.Errorf("missing %v in %v", want, err)
				}
			}
		})
	}
}

func TestProfileEmulator(t *testing.T) {
	name := fmt.Sprintf("profile-sentinel-%d-%s", os.Getpid(), generateRandomID())
	p := RuntimeProfile{Backend: BackendEmulator}
	rt := p.Setup(t, EnableInstanceAutoConfigOnly(), WithContainerCustomizers(testcontainers.WithName(name)))
	// A borrowed runtime must remain running, including for an unpinned profile.
	if _, err := p.Run(t.Context(), WithContainerCustomizers(testcontainers.WithReuseByName(name))); !errors.Is(err, ErrInvalidProfile) {
		t.Fatalf("reuse returned %v", err)
	}
	db := SetupDatabase(t, rt, DatabaseSpec{Mode: TemporaryDatabase})
	db.SetupClients(t, nil)
	prov, err := p.Check(t.Context(), rt)
	if err != nil || prov.RequestedImage != DefaultEmulatorImage {
		t.Fatalf("Check = %+v, %v", prov, err)
	}
	t.Logf("platform=%q manifest=%q", prov.Platform, prov.ManifestDigest)
	if !concretePlatform(prov.Platform) || prov.ManifestDigest == "" {
		p.Platform = "linux/" + runtime.GOARCH
		if concretePlatform(prov.Platform) {
			p.Platform = prov.Platform
		}
		p.ManifestDigest = prov.ManifestDigest
		if p.ManifestDigest == "" {
			p.ManifestDigest = "sha256:" + strings.Repeat("a", 64)
		}
		if _, err := p.Check(t.Context(), rt); !errors.Is(err, ErrInsufficientEvidence) {
			t.Fatalf("missing evidence: %v", err)
		}
		if !concretePlatform(prov.Platform) {
			// An OS-only provider must reject even a platform-only launch.
			p.ManifestDigest = ""
			label := startupLabel(t)
			t.Cleanup(func() { removeLabeledContainers(t, label) })
			_, err := p.Run(t.Context(), WithContainerCustomizers(testcontainers.WithLabels(map[string]string{"spanemuboost.review": label})))
			if !errors.Is(err, ErrInsufficientEvidence) {
				t.Fatalf("strict launch with OS only: %v", err)
			}
			if ids := labeledContainerIDs(t, label); len(ids) != 0 {
				t.Fatalf("strict launch leaked containers %v", ids)
			}
		}
		return
	}
	p.Platform, p.ManifestDigest = prov.Platform, prov.ManifestDigest
	pinned := p.Setup(t, WithRandomDatabaseID())
	if _, err := p.Check(t.Context(), pinned); err != nil {
		t.Fatal(err)
	}
	SetupClients(t, pinned)
}

func TestProfileOmni(t *testing.T) {
	if os.Getenv("SPANEMUBOOST_ENABLE_OMNI_TESTS") == "" {
		t.Skip("Omni is opt-in")
	}
	for _, image := range []string{DefaultOmniImage, LatestLTSOmniImage} {
		t.Run(image, func(t *testing.T) {
			p := RuntimeProfile{Backend: BackendOmni, Image: image}
			rt := p.Setup(t, WithRandomDatabaseID())
			assertObservedRuntimeProvenance(t, rt, image)
			SetupClients(t, rt)
		})
	}
}

func TestProfileSpanBolt(t *testing.T) {
	if os.Getenv("SPANEMUBOOST_ENABLE_SPANBOLT_TESTS") != "1" {
		t.Skip("SpanBolt is opt-in")
	}
	t.Setenv("SPANNER_EMULATOR_HOST", "")
	rt := (RuntimeProfile{Backend: BackendSpanBolt}).Setup(t, DisableAutoConfig())
	assertObservedRuntimeProvenance(t, rt, DefaultSpanBoltImage)
}
