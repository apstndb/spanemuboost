package spanemuboost

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/testcontainers/testcontainers-go"
)

// Run starts a new owned container and verifies the profile after readiness,
// before creating an instance or database or applying DDL or DML. Close the
// returned runtime when done. Use [RuntimeProfile.Check] for borrowed runtimes.
//
// Set the image and platform on the profile. Run rejects [WithContainerImage],
// reuse, stopped containers, image builds, image substitution and low-level
// container ConfigModifier callbacks. With a Testcontainers Hub image prefix,
// use a registry from the built-in backend images to avoid implicit substitution.
// Provider, logging, readiness and bootstrap options still apply.
func (p RuntimeProfile) Run(ctx context.Context, opts ...Option) (Runtime, error) {
	image, err := p.launchImage()
	if err != nil {
		return nil, err
	}
	// Apply last, while the backend defaults are still unset.
	configure := func(o *emulatorOptions) error {
		if o.emulatorImage != "" {
			return fmt.Errorf("%w: WithContainerImage conflicts with the profile image %q", ErrInvalidProfile, image)
		}
		o.profile, o.emulatorImage = &p, image
		cs := []testcontainers.ContainerCustomizer{testcontainers.WithImagePlatform(p.Platform)}
		cs = append(cs, o.containerCustomizers...)
		o.containerCustomizers = append(cs, testcontainers.CustomizeRequestOption(func(req *testcontainers.GenericContainerRequest) error {
			return p.validateRequest(req, image)
		}))
		return nil
	}
	rt, err := Run(ctx, p.Backend, append(slices.Clip(opts), configure)...)
	if err != nil {
		// The Emulator path returns a concrete pointer, possibly a typed nil.
		return nil, err
	}
	return rt, nil
}

// Setup calls [RuntimeProfile.Run] with the test context, fails the test on
// error and registers runtime cleanup on success.
func (p RuntimeProfile) Setup(tb testing.TB, opts ...Option) Runtime {
	tb.Helper()
	return setupWithCleanup(tb, func(ctx context.Context) (Runtime, error) {
		return p.Run(ctx, opts...)
	}, "runtime")
}

// This is the final customizer on both the gcloud module and Omni paths.
// Testcontainers applies substitutors and ConfigModifier later, so checking
// only the request's Image would leave the effective launch image mutable.
func (p RuntimeProfile) validateRequest(req *testcontainers.GenericContainerRequest, image string) error {
	switch {
	case req.Reuse || !req.Started:
		return fmt.Errorf("%w: expected a fresh started container, got Reuse=%t Started=%t", ErrInvalidProfile, req.Reuse, req.Started)
	case req.Image != image:
		return fmt.Errorf("%w: image expected %q, got %q", ErrInvalidProfile, image, req.Image)
	case req.ImagePlatform != p.Platform:
		return fmt.Errorf("%w: platform expected %q, got %q", ErrInvalidProfile, p.Platform, req.ImagePlatform)
	case req.ShouldBuildImage() || len(req.ImageSubstitutors) != 0 || req.ConfigModifier != nil:
		return fmt.Errorf("%w: image builds, substitutors and ConfigModifier are unsupported", ErrInvalidProfile)
	case testcontainers.ReadConfig().Config.HubImageNamePrefix != "" && !backendImageRegistry(image):
		return fmt.Errorf("%w: disable the Testcontainers Hub image prefix for image %q", ErrInvalidProfile, image)
	}
	return nil
}

// Testcontainers appends a Hub substitutor after customization. Its registry
// detection is internal and differs from distribution/reference (even for
// explicit docker.io names). Limit the exemption to known non-Hub registries.
func backendImageRegistry(image string) bool {
	registry, _, qualified := strings.Cut(image, "/")
	if !qualified {
		return false
	}
	for _, ref := range []string{DefaultEmulatorImage, DefaultOmniImage, LatestLTSOmniImage, DefaultSpanBoltImage} {
		if strings.HasPrefix(ref, registry+"/") {
			return true
		}
	}
	return false
}

type startupRuntime interface {
	Runtime
	captureImageProvenance(context.Context) error
}

// The caller has acquired a new runtime. Close uses its own bounded context,
// even when inspection consumed the entire startup deadline.
func (o *emulatorOptions) finishStartup(ctx context.Context, rt startupRuntime, bootstrap func() error) error {
	inspectErr := rt.captureImageProvenance(ctx)
	if p := o.profile; p != nil {
		if _, err := p.Check(ctx, rt); err != nil {
			if cause := context.Cause(ctx); cause != nil && !errors.Is(err, cause) {
				err = errors.Join(err, cause)
			}
			return errors.Join(err, inspectErr, rt.Close())
		}
	}
	if err := bootstrap(); err != nil {
		if closeErr := rt.Close(); closeErr != nil {
			return errors.Join(err, closeErr)
		}
		return err
	}
	return nil
}
