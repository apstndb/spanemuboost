package spanemuboost

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestRuntimeProfileValidation(t *testing.T) {
	pin := "sha256:" + strings.Repeat("a", 64)
	other := "sha256:" + strings.Repeat("b", 64)
	for _, tt := range []struct {
		p     RuntimeProfile
		image string
	}{
		{RuntimeProfile{Backend: BackendEmulator}, DefaultEmulatorImage},
		{RuntimeProfile{Backend: BackendOmni}, DefaultOmniImage},
		{RuntimeProfile{Backend: BackendSpanBolt}, DefaultSpanBoltImage},
		{RuntimeProfile{Backend: BackendOmni, Image: LatestLTSOmniImage, Platform: "linux/amd64", ManifestDigest: pin}, LatestLTSOmniImage + "@" + pin},
		{RuntimeProfile{Backend: BackendEmulator, Image: "localhost:5000/test:old@" + pin, Platform: "linux/arm64/v8", ManifestDigest: pin}, "localhost:5000/test:old@" + pin},
	} {
		if err := tt.p.Validate(); err != nil {
			t.Error(err)
		}
		if got, err := tt.p.launchImage(); err != nil || got != tt.image {
			t.Errorf("launch image = %q, %v, want %q", got, err, tt.image)
		}
	}
	for _, p := range []RuntimeProfile{
		{}, {Backend: "unknown"}, {Backend: BackendEmulator, Image: "invalid ref"},
		{Backend: BackendOmni, Image: "omni@sha256:abc"},
		{Backend: BackendEmulator, Platform: "linux"},
		{Backend: BackendEmulator, Platform: "linux//v8"},
		{Backend: BackendEmulator, Platform: "linux/amd64/"},
		{Backend: BackendEmulator, Platform: "linux/unknown"},
		{Backend: BackendEmulator, Platform: "linux/arm64/v8/extra"},
		{Backend: BackendEmulator, ManifestDigest: pin},
		{Backend: BackendOmni, Platform: "linux/arm64", ManifestDigest: "sha256:abcd"},
		{Backend: BackendOmni, Image: "test:v1@" + other, Platform: "linux/amd64", ManifestDigest: pin},
	} {
		if err := p.Validate(); !errors.Is(err, ErrInvalidProfile) {
			t.Errorf("Validate(%+v) = %v", p, err)
		}
	}
}

func TestRuntimeProfileEvidence(t *testing.T) {
	pin := "sha256:" + strings.Repeat("a", 64)
	other := "sha256:" + strings.Repeat("b", 64)
	const platform = "linux/arm64"
	for _, tt := range []struct {
		name, requested, observed, manifest string
		want                                error
	}{
		{"exact", platform, platform, pin, nil},
		{"extra variant", platform, platform + "/v8", pin, nil},
		{"missing variant", platform + "/v8", platform, pin, ErrInsufficientEvidence},
		{"variant changed", platform + "/v8", platform + "/v9", pin, ErrProfileMismatch},
		{"OS only", platform, "linux", pin, ErrInsufficientEvidence},
		{"architecture changed", platform, "linux/amd64", pin, ErrProfileMismatch},
		{"same tag different manifest", platform, platform, other, ErrProfileMismatch},
		{"index and config ID only", platform, platform, "", ErrInsufficientEvidence},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := RuntimeProfile{Backend: BackendEmulator, Image: "image:test", Platform: tt.requested, ManifestDigest: pin}
			prov := ImageProvenance{RequestedImage: p.Image, Platform: tt.observed, ImageID: pin, IndexDigest: pin, ManifestDigest: tt.manifest, Source: ImageProvenanceContainerInspect, ObservedByThisProcess: true}
			got, err := p.Check(t.Context(), &Emulator{provenance: &prov})
			if !errors.Is(err, tt.want) || got != prov {
				t.Fatalf("Check = %+v, %v, want original evidence and %v", got, err, tt.want)
			}
		})
	}
}

func TestRuntimeProfileCheck(t *testing.T) {
	p := RuntimeProfile{Backend: BackendOmni, Image: "image:tag"}
	owned := &omniRuntime{}
	attached := &AttachedRuntime{backend: BackendOmni}
	reported := &AttachedRuntime{backend: BackendOmni, reportedProvenance: &EndpointProvenance{Platform: "linux/amd64"}}
	for _, rt := range []Runtime{owned, attached, reported} {
		if _, err := p.Check(t.Context(), rt); err != nil {
			t.Error(err)
		}
		strict := p
		strict.Platform = "linux/amd64"
		got, err := strict.Check(t.Context(), rt)
		if !errors.Is(err, ErrInsufficientEvidence) || got.ObservedByThisProcess {
			t.Errorf("strict check: %+v, %v", got, err)
		}
		if rt == reported && (got.Platform != strict.Platform || got.Source != ImageProvenanceEndpointFile) {
			t.Errorf("lost reported metadata: %+v", got)
		}
	}
	if _, err := p.Check(t.Context(), &Emulator{}); !errors.Is(err, ErrProfileMismatch) {
		t.Error(err)
	}
	if _, err := p.Check(t.Context(), (*Emulator)(nil)); err == nil {
		t.Fatal("accepted nil runtime")
	}
	got, err := (RuntimeProfile{}).Check(t.Context(), reported)
	if !errors.Is(err, ErrInvalidProfile) || got.Source != ImageProvenanceEndpointFile {
		t.Errorf("invalid profile lost available evidence: %+v, %v", got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := p.Check(ctx, owned); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
}

func TestRuntimeProfileLocalEvidence(t *testing.T) {
	pin := "sha256:" + strings.Repeat("c", 64)
	p := RuntimeProfile{Backend: BackendSpanBolt, Image: "test:version", Platform: "linux/amd64", ManifestDigest: pin}
	prov := ImageProvenance{Platform: p.Platform, ManifestDigest: pin, Source: ImageProvenanceContainerInspect, ObservedByThisProcess: true}
	rt := &Emulator{opts: &emulatorOptions{backend: BackendSpanBolt}, provenance: &prov}
	if _, err := p.Check(t.Context(), rt); err != nil {
		t.Fatal(err)
	}
	attached := &AttachedRuntime{backend: BackendSpanBolt, reportedProvenance: &EndpointProvenance{Platform: p.Platform, ManifestDigest: pin}}
	got, err := p.Check(t.Context(), attached)
	if !errors.Is(err, ErrInsufficientEvidence) || got.ManifestDigest != pin || got.ObservedByThisProcess {
		t.Fatalf("matching remote claim: %+v, %v", got, err)
	}
	p.ManifestDigest = ""
	prov.ManifestDigest = ""
	if _, err := p.Check(t.Context(), rt); err != nil {
		t.Errorf("platform-only check: %v", err)
	}
}

func ExampleRuntimeProfile_Check() {
	rt, err := NewAttachedRuntime(Endpoint{Backend: BackendEmulator, URI: "localhost:9010", ProjectID: DefaultProjectID, InstanceID: DefaultInstanceID,
		Provenance: &EndpointProvenance{Platform: "linux/amd64"}})
	if err != nil {
		panic(err)
	}
	p := RuntimeProfile{Backend: BackendEmulator, Platform: "linux/amd64"}
	evidence, err := p.Check(context.Background(), rt)
	fmt.Println(evidence.Platform, evidence.ObservedByThisProcess, errors.Is(err, ErrInsufficientEvidence))
	// Output: linux/amd64 false true
}
