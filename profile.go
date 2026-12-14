package spanemuboost

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
)

var (
	// ErrInvalidProfile indicates an invalid backend, reference, platform or pin.
	ErrInvalidProfile = errors.New("spanemuboost: invalid runtime profile")
	// ErrProfileMismatch indicates a known difference from the required target.
	ErrProfileMismatch = errors.New("spanemuboost: runtime profile mismatch")
	// ErrInsufficientEvidence indicates a missing or unverifiable local observation.
	ErrInsufficientEvidence = errors.New("spanemuboost: insufficient image evidence")
)

// RuntimeProfile describes one backend and optional image constraints.
// Image selects a launch reference. Only Platform and ManifestDigest require
// local inspection evidence. Omni and SpanBolt remain experimental.
type RuntimeProfile struct {
	Backend        Backend
	Image          string
	Platform       string // os/arch or os/arch/variant
	ManifestDigest string // Digest of a platform manifest, requires Platform.
}

// Validate checks the profile without contacting a registry or container daemon.
func (p RuntimeProfile) Validate() error {
	_, err := p.launchImage()
	return err
}

// Keep the tag for Omni version selection even when pinning the manifest.
func (p RuntimeProfile) launchImage() (string, error) {
	var fallback string
	switch p.Backend {
	case BackendEmulator:
		fallback = DefaultEmulatorImage
	case BackendOmni:
		fallback = DefaultOmniImage
	case BackendSpanBolt:
		fallback = DefaultSpanBoltImage
	default:
		return "", fmt.Errorf("%w: backend %q", ErrInvalidProfile, p.Backend)
	}
	image := p.Image
	if image == "" {
		image = fallback
	}
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return "", fmt.Errorf("%w: image %q: %v", ErrInvalidProfile, image, err)
	}
	if p.Platform != "" && !concretePlatform(p.Platform) {
		return "", fmt.Errorf("%w: platform %q must be os/arch or os/arch/variant", ErrInvalidProfile, p.Platform)
	}
	if p.ManifestDigest == "" {
		return image, nil
	}
	if p.Platform == "" {
		return "", fmt.Errorf("%w: manifest digest requires a platform", ErrInvalidProfile)
	}
	pin, err := digest.Parse(p.ManifestDigest)
	if err != nil {
		return "", fmt.Errorf("%w: manifest digest %q: %v", ErrInvalidProfile, p.ManifestDigest, err)
	}
	if existing, ok := named.(reference.Digested); ok {
		if existing.Digest() != pin {
			return "", fmt.Errorf("%w: image digest %s conflicts with manifest digest %s", ErrInvalidProfile, existing.Digest(), pin)
		}
		return image, nil
	}
	return image + "@" + pin.String(), nil
}

var platformPart = regexp.MustCompile("^[a-z0-9][a-z0-9._-]*$")

// Do not let a platform parser infer omitted fields from the host.
func concretePlatform(platform string) bool {
	parts := strings.Split(platform, "/")
	if len(parts) != 2 && len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if part == "unknown" || !platformPart.MatchString(part) {
			return false
		}
	}
	return true
}

// Check compares a started runtime's captured evidence without changing or
// closing the runtime. Resolve lazy handles with Get first. Attached endpoints
// can report evidence but cannot satisfy local inspection requirements.
// Check returns available evidence even if the profile is invalid or does
// not match. Image alone makes no assertion about the observed digest.
func (p RuntimeProfile) Check(ctx context.Context, rt Runtime) (ImageProvenance, error) {
	r, err := resolveRuntime(ctx, rt)
	if err != nil {
		return ImageProvenance{}, err
	}
	prov, observationErr := RuntimeImageProvenance(ctx, r)
	if observationErr != nil {
		prov.Source = ImageProvenanceUnverified
	}
	if err := ctx.Err(); err != nil {
		return prov, err
	}
	if err := p.Validate(); err != nil {
		return prov, err
	}
	err = p.checkEvidence(backendForRuntime(r), prov)
	if errors.Is(err, ErrInsufficientEvidence) && observationErr != nil {
		err = errors.Join(err, observationErr)
	}
	return prov, err
}

func (p RuntimeProfile) checkEvidence(backend Backend, prov ImageProvenance) error {
	if backend != p.Backend {
		return fmt.Errorf("%w: backend expected %q, got %q", ErrProfileMismatch, p.Backend, backend)
	}
	if p.Platform == "" && p.ManifestDigest == "" {
		return nil
	}
	if prov.Source != ImageProvenanceContainerInspect || !prov.ObservedByThisProcess {
		return fmt.Errorf("%w: platform %q requires local inspection, got source %q", ErrInsufficientEvidence, p.Platform, prov.Source)
	}
	// Report a definite mismatch even if another requested field is missing.
	if p.ManifestDigest != "" && prov.ManifestDigest != "" && prov.ManifestDigest != p.ManifestDigest {
		return fmt.Errorf("%w: manifest expected %q, got %q", ErrProfileMismatch, p.ManifestDigest, prov.ManifestDigest)
	}
	if !concretePlatform(prov.Platform) {
		return fmt.Errorf("%w: platform expected %q, got %q", ErrInsufficientEvidence, p.Platform, prov.Platform)
	}
	want, got := strings.Split(p.Platform, "/"), strings.Split(prov.Platform, "/")
	if want[0] != got[0] || want[1] != got[1] || (len(want) == 3 && len(got) == 3 && want[2] != got[2]) {
		return fmt.Errorf("%w: platform expected %q, got %q", ErrProfileMismatch, p.Platform, prov.Platform)
	}
	if len(want) > len(got) {
		return fmt.Errorf("%w: missing variant for platform %q, got %q", ErrInsufficientEvidence, p.Platform, prov.Platform)
	}
	if p.ManifestDigest != "" && prov.ManifestDigest == "" {
		return fmt.Errorf("%w: missing platform manifest, expected %q", ErrInsufficientEvidence, p.ManifestDigest)
	}
	return nil
}
