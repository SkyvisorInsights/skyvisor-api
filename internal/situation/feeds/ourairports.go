package feeds

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation/fetch"
)

// Place is one aerodrome, reduced to what a code lookup needs.
type Place = situation.Place

const (
	ourAirportsLayerID = "places.ourairports"

	// ourAirportsInterval is daily. The file changes slowly and, because the
	// host honours conditional requests, a poll that finds nothing new costs a
	// 304 rather than twelve megabytes.
	ourAirportsInterval = 24 * time.Hour
	ourAirportsTimeout  = 120 * time.Second
	ourAirportsLimit    = 64 << 20

	// ourAirportsMinRows guards a wholesale replace against a truncated
	// download. The real file yields ~11,700 coded aerodromes; anything near
	// zero means the fetch went wrong, and replacing on that would delete the
	// table rather than refresh it.
	ourAirportsMinRows = 1000
)

// DefaultOurAirportsURL is the published CSV.
const DefaultOurAirportsURL = "https://davidmegginson.github.io/ourairports-data/airports.csv"

// parseOurAirports reads the airports file, keeping only what can be looked up.
//
// The source has around 86,000 rows, of which roughly 74,000 are uncoded
// airstrips, heliports and closed fields. Nothing in this product can resolve
// those, so keeping them would be twelve megabytes of table nobody queries.
func parseOurAirports(body []byte) ([]Place, error) {
	return parseOurAirportsAtLeast(body, ourAirportsMinRows)
}

// parseOurAirportsAtLeast takes the floor as a parameter so the guard can be
// exercised without a twelve-megabyte fixture.
func parseOurAirportsAtLeast(body []byte, minRows int) ([]Place, error) {
	reader := csv.NewReader(strings.NewReader(string(body)))
	// Quoted names containing commas are ordinary here, which is why this goes
	// through a real CSV reader rather than a split.
	reader.FieldsPerRecord = -1

	header, err := reader.Read()
	if err != nil {
		return nil, fmt.Errorf("read airports header: %w", err)
	}

	columns := map[string]int{}
	for index, name := range header {
		columns[strings.ToLower(strings.TrimSpace(name))] = index
	}
	for _, required := range []string{"ident", "type", "name", "latitude_deg", "longitude_deg", "icao_code", "iata_code"} {
		if _, ok := columns[required]; !ok {
			return nil, fmt.Errorf("airports csv has no %q column: %v", required, header)
		}
	}

	at := func(record []string, name string) string {
		index, ok := columns[name]
		if !ok || index >= len(record) {
			return ""
		}
		return strings.TrimSpace(record[index])
	}

	places := make([]Place, 0, 12000)
	for {
		record, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			// A truncated final line is survivable; the row count check below
			// is what catches a download that failed properly.
			continue
		}

		icao := strings.ToUpper(at(record, "icao_code"))
		iata := strings.ToUpper(at(record, "iata_code"))
		if icao == "" && iata == "" {
			continue
		}
		if at(record, "type") == "closed" {
			continue
		}

		latitude, errLat := strconv.ParseFloat(at(record, "latitude_deg"), 64)
		longitude, errLon := strconv.ParseFloat(at(record, "longitude_deg"), 64)
		if errLat != nil || errLon != nil {
			// Without a position there is nothing to resolve to, and a zero
			// would put the aerodrome in the Gulf of Guinea.
			continue
		}

		places = append(places, Place{
			Ident:        at(record, "ident"),
			ICAO:         icao,
			IATA:         iata,
			Name:         at(record, "name"),
			Kind:         at(record, "type"),
			Country:      strings.ToUpper(at(record, "iso_country")),
			Municipality: at(record, "municipality"),
			Latitude:     latitude,
			Longitude:    longitude,
		})
	}

	// This table is replaced wholesale, so a short file is not a small update —
	// it is a deletion. A CDN error page or a truncated download both land here.
	if len(places) < minRows {
		return nil, fmt.Errorf(
			"airports file yielded only %d coded aerodromes, expected at least %d: refusing to replace the table",
			len(places), minRows)
	}
	return places, nil
}

// OurAirports loads aerodrome reference data.
//
// Not a Collector: it produces reference rows rather than observations, and
// forcing it into that shape would mean a collector that returns an empty batch
// and writes somewhere else as a side effect.
type OurAirports struct {
	feedURL string
	client  *fetch.Client
}

func NewOurAirports(feedURL, userAgent string) *OurAirports {
	if feedURL == "" {
		feedURL = DefaultOurAirportsURL
	}
	return &OurAirports{feedURL: feedURL, client: fetch.New(ourAirportsTimeout, userAgent)}
}

func (o *OurAirports) LayerID() string         { return ourAirportsLayerID }
func (o *OurAirports) Interval() time.Duration { return ourAirportsInterval }
func (o *OurAirports) Attribution() string     { return "OurAirports" }

// Load fetches the file and returns the aerodromes worth keeping.
//
// Conditional: the file is twelve megabytes and the host honours
// If-None-Match, so a daily poll that finds nothing new transfers nothing at
// all. This is where that machinery earns the most.
func (o *OurAirports) Load(ctx context.Context, prev situation.State) ([]Place, situation.State, error) {
	now := time.Now().UTC()

	result, err := o.client.GetConditional(ctx, o.feedURL, fetch.Validators{
		ETag:         prev.ETag,
		LastModified: prev.LastModified,
		ContentHash:  prev.ContentHash,
	}, ourAirportsLimit)
	if err != nil {
		return nil, situation.State{}, err
	}
	if result.NotModified {
		return nil, situation.State{}, situation.ErrNotModified
	}

	places, err := parseOurAirports(result.Body)
	if err != nil {
		return nil, situation.State{}, err
	}

	return places, situation.State{
		ETag:         result.Validators.ETag,
		LastModified: result.Validators.LastModified,
		ContentHash:  result.Validators.ContentHash,
		FetchedAt:    now,
	}, nil
}

var _ situation.PlaceLoader = (*OurAirports)(nil)
