package feeds

import "github.com/SkyvisorInsights/skyvisor-api/internal/situation"

// Options carries the credentials and tuning the collectors need.
//
// Every credential is optional. A collector without one reports itself
// unavailable rather than failing, so an unconfigured deployment starts
// normally with a smaller catalog.
type Options struct {
	UserAgent string

	AviationWeatherBaseURL string
	USGSNotableFeedURL     string
	USGSDetailedFeedURL    string
	EONETURL               string

	// GDELTBaseURL and GDELTQueries override the news feed. Queries are one
	// request each, serialised ten seconds apart, so the list length is
	// directly the refresh latency of the rail.
	GDELTBaseURL string
	GDELTQueries []string

	GDACSURL string

	// FIRMSMapKey is optional. Without it the fire-detection layer reports
	// itself unavailable rather than failing, so an unconfigured deployment
	// starts normally with a smaller catalogue.
	FIRMSBaseURL string
	FIRMSMapKey  string

	NOTAMBaseURL      string
	NOTAMClientID     string
	NOTAMClientSecret string

	ReliefWebBaseURL string
	ReliefWebAppName string

	ACLEDBaseURL string
	ACLEDKey     string
	ACLEDEmail   string
}

// All builds every collector this deployment can run.
//
// This is the single wiring point: cmd/api hands the result to the registry and
// the scheduler, and adding a feed means adding one line here rather than
// touching main.
func All(options Options) []situation.Collector {
	userAgent := options.UserAgent
	if userAgent == "" {
		userAgent = "skyvisor-insight/1.0 (+https://skyvisor.app)"
	}

	return []situation.Collector{
		NewAviationWeather(options.AviationWeatherBaseURL, userAgent),
		NewUSGSNotable(options.USGSNotableFeedURL, userAgent),
		NewUSGSDetailed(options.USGSDetailedFeedURL, userAgent),
		NewEONET(options.EONETURL, userAgent),
		NewGDELT(options.GDELTBaseURL, options.GDELTQueries, userAgent),
		NewGDACS(options.GDACSURL, userAgent),
		NewFIRMS(options.FIRMSBaseURL, options.FIRMSMapKey, userAgent),
		NewNOTAM(options.NOTAMBaseURL, options.NOTAMClientID, options.NOTAMClientSecret, userAgent),
		NewReliefWeb(options.ReliefWebBaseURL, options.ReliefWebAppName, userAgent),
		NewACLED(options.ACLEDBaseURL, options.ACLEDKey, options.ACLEDEmail, userAgent),
	}
}
