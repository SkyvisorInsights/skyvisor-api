package feeds

import (
	"context"
	"errors"
	"testing"

	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
)

// credentialedCase is one feed that needs a credential this deployment may not
// have.
type credentialedCase struct {
	name        string
	without     situation.Collector
	with        situation.Collector
	layerID     string
	attribution string
}

func credentialedFeeds() []credentialedCase {
	return []credentialedCase{
		{
			name:        "FIRMS",
			without:     NewFIRMS("", "", "test"),
			with:        NewFIRMS("", "a-map-key", "test"),
			layerID:     "fire.firms",
			attribution: "NASA FIRMS",
		},
		{
			name:        "FAA NOTAM",
			without:     NewNOTAM("", "", "", "test"),
			with:        NewNOTAM("", "an-id", "a-secret", "test"),
			layerID:     "notam.faa",
			attribution: "FAA",
		},
		{
			name:        "ReliefWeb",
			without:     NewReliefWeb("", "", "test"),
			with:        NewReliefWeb("", "an-appname", "test"),
			layerID:     "news.reliefweb",
			attribution: "ReliefWeb",
		},
		{
			name:        "ACLED",
			without:     NewACLED("", "", "", "test"),
			with:        NewACLED("", "a-key", "someone@example.com", "test"),
			layerID:     "conflict.acled",
			attribution: "ACLED",
		},
	}
}

func TestCredentialedFeedsReportThemselvesUnconfigured(t *testing.T) {
	for _, feed := range credentialedFeeds() {
		t.Run(feed.name, func(t *testing.T) {
			descriptor := feed.without.Descriptor()

			// Unconfigured is a distinct state from broken. The catalogue says
			// "not configured" rather than offering an upgrade that would not
			// help, and the scheduler skips the layer instead of retrying a key
			// that will never arrive on its own.
			if descriptor.Available {
				t.Error("Available = true with no credential")
			}
			if descriptor.LayerID != feed.layerID {
				t.Errorf("LayerID = %q, want %q", descriptor.LayerID, feed.layerID)
			}
		})
	}
}

func TestCredentialedFeedsRefuseToCollectWithoutACredential(t *testing.T) {
	for _, feed := range credentialedFeeds() {
		t.Run(feed.name, func(t *testing.T) {
			_, err := feed.without.Collect(context.Background(), situation.State{})

			// ErrUnavailable specifically, not a generic failure: the scheduler
			// treats it as a deployment choice and stops polling, where any
			// other error would back the layer off and retry forever.
			if !errors.Is(err, situation.ErrUnavailable) {
				t.Errorf("err = %v, want ErrUnavailable", err)
			}
		})
	}
}

func TestCredentialedFeedsBecomeAvailableWithACredential(t *testing.T) {
	for _, feed := range credentialedFeeds() {
		t.Run(feed.name, func(t *testing.T) {
			if !feed.with.Descriptor().Available {
				t.Error("Available = false with a credential configured")
			}
		})
	}
}

func TestCredentialedFeedsDeclareTheirTerms(t *testing.T) {
	for _, feed := range credentialedFeeds() {
		t.Run(feed.name, func(t *testing.T) {
			descriptor := feed.with.Descriptor()

			// Registry construction panics without these, so a feed missing
			// them takes the process down at boot rather than shipping
			// uncredited data.
			if descriptor.Attribution == "" {
				t.Error("Attribution is empty")
			}
			if descriptor.Licence == "" {
				t.Error("Licence is empty")
			}
			if descriptor.Interval <= 0 {
				t.Error("Interval is not positive")
			}
			if descriptor.TTL <= 0 {
				t.Error("TTL is not positive: observations would never expire")
			}
		})
	}
}

func TestCredentialedFeedsAreRegistrableWhetherOrNotConfigured(t *testing.T) {
	// The catalogue lists a layer nobody has a key for, marked unavailable, so
	// an operator can see what this deployment is missing.
	for _, feed := range credentialedFeeds() {
		t.Run(feed.name, func(t *testing.T) {
			situation.NewRegistry(feed.without)
			situation.NewRegistry(feed.with)
		})
	}
}
