package feeds

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// The NOTAM, ReliefWeb and ACLED wire shapes could not be verified: each needs
// a credential this deployment does not have, and none publishes a reachable
// schema. Their parsers are therefore written to refuse anything unexpected
// rather than to cope.
//
// That refusal is the property that makes an unverified parser safe to ship, and
// unlike the shapes themselves it is fully testable. A lenient parser that
// guessed wrong would put confident nonsense on a map; a strict one shows up as
// a failing layer an operator can see and fix.

func unverifiedParsers() map[string]func([]byte) error {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	return map[string]func([]byte) error{
		"notam": func(body []byte) error {
			_, err := parseNOTAM(body, "KJFK", now)
			return err
		},
		"reliefweb": func(body []byte) error {
			_, err := parseReliefWeb(body, now)
			return err
		},
		"acled": func(body []byte) error {
			_, err := parseACLED(body, now)
			return err
		},
	}
}

func TestUnverifiedParsersRefuseNonJSON(t *testing.T) {
	// An HTML error page or a plain-text scolding is what an outage, a proxy or
	// a revoked key actually returns.
	bodies := map[string]string{
		"html":       "<html><body>502 Bad Gateway</body></html>",
		"prose":      "Your API key has expired.",
		"empty":      "",
		"whitespace": "   \n  ",
	}

	for name, parse := range unverifiedParsers() {
		for shape, body := range bodies {
			t.Run(name+"/"+shape, func(t *testing.T) {
				if err := parse([]byte(body)); err == nil {
					t.Errorf("%s accepted a %s body", name, shape)
				}
			})
		}
	}
}

func TestUnverifiedParsersRefuseAnUnexpectedEnvelope(t *testing.T) {
	// Valid JSON in the wrong shape is the dangerous case: it decodes cleanly
	// into a struct of zero values, and a lenient parser would report an empty
	// but successful poll — indistinguishable from a quiet day.
	for name, parse := range unverifiedParsers() {
		t.Run(name, func(t *testing.T) {
			err := parse([]byte(`{"results":[{"something":"else"}]}`))
			if err == nil {
				t.Fatalf("%s accepted an envelope it does not recognise", name)
			}
			// The message has to say what was wrong, or an operator sees a
			// failing layer with nothing to act on.
			if !strings.Contains(err.Error(), name) {
				t.Errorf("error does not name the feed: %v", err)
			}
		})
	}
}

func TestUnverifiedParsersAcceptTheirDocumentedShape(t *testing.T) {
	// The shapes below are the ones the parsers were written against. They are
	// inferred from documentation rather than observed, which is exactly why
	// they are pinned here: when someone finally registers a key and the real
	// response differs, this is the file that says what was assumed.
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)

	t.Run("notam", func(t *testing.T) {
		body := []byte(`{"items":[{"properties":{"coreNOTAMData":{"notam":{
            "id":"NOTAM_1","number":"A1234/26","type":"N","classification":"INTL",
            "icaoLocation":"KJFK","effectiveStart":"2026-08-28T00:00:00Z",
            "effectiveEnd":"2026-08-29T00:00:00Z","text":"RWY 04L/22R CLSD",
            "coordinates":"403839N 0734648W"}}}}]}`)

		observations, err := parseNOTAM(body, "KJFK", now)
		if err != nil {
			t.Fatalf("parseNOTAM: %v", err)
		}
		if len(observations) != 1 {
			t.Fatalf("got %d observations, want 1", len(observations))
		}
		if observations[0].SourceID != "NOTAM_1" {
			t.Errorf("SourceID = %q", observations[0].SourceID)
		}
		// The packed sexagesimal position is the fiddliest part of this format.
		if len(observations[0].Geometry) == 0 {
			t.Error("the coordinates were not decoded")
		}
		box := observations[0].BBox
		if box.MinLat < 40.6 || box.MinLat > 40.7 || box.MinLon > -73.7 || box.MinLon < -73.8 {
			t.Errorf("position = %v,%v, want roughly 40.64,-73.78", box.MinLat, box.MinLon)
		}
	})

	t.Run("reliefweb", func(t *testing.T) {
		body := []byte(`{"data":[{"id":52801,"fields":{
            "name":"Philippines: Tropical Cyclone","url":"https://reliefweb.int/disaster/tc-2026-000123-phl",
            "status":"ongoing","date":{"created":"2026-08-20T10:00:00+00:00"},
            "primary_country":{"iso3":"PHL","location":{"lat":12.75,"lon":122.73}},
            "type":[{"name":"Tropical Cyclone"}]}}]}`)

		observations, err := parseReliefWeb(body, now)
		if err != nil {
			t.Fatalf("parseReliefWeb: %v", err)
		}
		if len(observations) != 1 {
			t.Fatalf("got %d observations, want 1", len(observations))
		}
		if observations[0].SourceID != "52801" {
			t.Errorf("SourceID = %q", observations[0].SourceID)
		}
		if observations[0].BBox.MinLat != 12.75 {
			t.Errorf("position = %+v", observations[0].BBox)
		}
	})

	t.Run("acled", func(t *testing.T) {
		// Numeric fields arrive as strings in this API, which is the detail a
		// naively-typed struct would fail on.
		body := []byte(`{"data":[{"event_id_cnty":"UKR12345","event_date":"2026-08-27",
            "event_type":"Battles","sub_event_type":"Armed clash","country":"Ukraine",
            "location":"Kherson","latitude":"46.6354","longitude":"32.6169",
            "fatalities":"3","notes":"Reported shelling.","source":"Local media"}]}`)

		observations, err := parseACLED(body, now)
		if err != nil {
			t.Fatalf("parseACLED: %v", err)
		}
		if len(observations) != 1 {
			t.Fatalf("got %d observations, want 1", len(observations))
		}
		if got := observations[0].Metrics["fatalities"]; got != 3 {
			t.Errorf("fatalities = %v, want 3", got)
		}
		if observations[0].SeverityScore < 70 {
			t.Errorf("a battle scored %d, want it ranked high", observations[0].SeverityScore)
		}
	})
}

func TestUnverifiedParsersSkipUnusableRecordsWithinAGoodEnvelope(t *testing.T) {
	// A recognised envelope with one broken record is a different case from an
	// unrecognised envelope: the shape is right, so one bad row costs one row.
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)

	observations, err := parseACLED([]byte(`{"data":[
        {"event_id_cnty":"BAD1","event_date":"2026-08-27","latitude":"notanumber","longitude":"1"},
        {"event_id_cnty":"BAD2","event_date":"nonsense","latitude":"1","longitude":"2"},
        {"event_id_cnty":"GOOD","event_date":"2026-08-27","event_type":"Protests","latitude":"1","longitude":"2"}
    ]}`), now)
	if err != nil {
		t.Fatalf("parseACLED: %v", err)
	}
	if len(observations) != 1 || observations[0].SourceID != "GOOD" {
		t.Errorf("got %+v, want only the usable record", observations)
	}
}

func TestACLEDRedactsItsKeyFromErrors(t *testing.T) {
	// ACLED takes its credential as a query parameter and offers no header
	// alternative, so fetch errors carry it in the URL. Without redaction the
	// key lands in the scheduler's warning log and then in whatever aggregates
	// that.
	key := "super-secret-key"
	err := redactACLED(errors.New(
		"get https://api.acleddata.com/acled/read?key="+key+"&email=x: unexpected status 403"), key)

	if strings.Contains(err.Error(), key) {
		t.Fatalf("the key survived redaction: %v", err)
	}
	if !strings.Contains(err.Error(), "REDACTED") {
		t.Errorf("err = %v, want the redaction to be visible", err)
	}
	// The rest of the message has to survive, or the operator loses the status
	// code that explains the failure.
	if !strings.Contains(err.Error(), "403") {
		t.Errorf("err = %v, want the status preserved", err)
	}
}

func TestACLEDRedactsAURLEncodedKey(t *testing.T) {
	// A key containing characters the query encoder escapes would otherwise
	// slip through a plain string replace.
	key := "abc+def/ghi"
	err := redactACLED(errors.New("get https://api.acleddata.com/acled/read?key=abc%2Bdef%2Fghi: boom"), key)

	if strings.Contains(err.Error(), "abc%2Bdef%2Fghi") {
		t.Errorf("the encoded key survived redaction: %v", err)
	}
}
