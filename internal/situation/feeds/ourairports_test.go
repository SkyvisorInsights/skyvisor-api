package feeds

import "testing"

const airportsCSV = `id,ident,type,name,latitude_deg,longitude_deg,elevation_ft,continent,iso_country,iso_region,municipality,scheduled_service,icao_code,iata_code,gps_code,local_code,home_link,wikipedia_link,keywords
1,LPPT,large_airport,Humberto Delgado Airport,38.7813,-9.13592,374,EU,PT,PT-11,Lisbon,yes,LPPT,LIS,LPPT,,,,
2,00AK,small_airport,Lowell Field,59.947,-151.692,450,NA,US,US-AK,Anchor Point,no,,,00AK,,,,
3,KJFK,large_airport,John F Kennedy International Airport,40.639447,-73.779317,13,NA,US,US-NY,New York,yes,KJFK,JFK,KJFK,,,,
4,XX-0001,closed,Disused Field,10.0,20.0,,AF,ZA,ZA-GT,Nowhere,no,FAXX,,,,,,
5,SPLIT,medium_airport,"Comma, Quoted Name",43.5,16.3,79,EU,HR,HR-19,Split,yes,LDSP,SPU,LDSP,,,,
6,BADCOORD,small_airport,Broken,notanumber,5.0,,EU,FR,FR-A,Somewhere,no,LFXX,,,,,,
`

func TestParseOurAirportsKeepsOnlyCodedAerodromes(t *testing.T) {
	places, err := parseOurAirportsAtLeast([]byte(airportsCSV), 1)
	if err != nil {
		t.Fatalf("parseOurAirports: %v", err)
	}

	// The source carries ~86,000 rows and ~74,000 of them are uncoded
	// airstrips and heliports that nothing here can look up. Loading them is
	// twelve megabytes of table nobody queries.
	byIdent := map[string]bool{}
	for _, place := range places {
		byIdent[place.Ident] = true
	}
	if byIdent["00AK"] {
		t.Error("an uncoded airfield was kept")
	}
	if byIdent["XX-0001"] {
		t.Error("a closed aerodrome was kept")
	}
	if !byIdent["LPPT"] || !byIdent["KJFK"] || !byIdent["SPLIT"] {
		t.Errorf("a coded aerodrome was dropped: %v", byIdent)
	}
}

func TestParseOurAirportsReadsBothCodes(t *testing.T) {
	places, err := parseOurAirportsAtLeast([]byte(airportsCSV), 1)
	if err != nil {
		t.Fatalf("parseOurAirports: %v", err)
	}

	var lisbon situationPlaceFinder = places
	place, ok := lisbon.find("LPPT")
	if !ok {
		t.Fatal("LPPT is missing")
	}
	if place.IATA != "LIS" {
		t.Errorf("IATA = %q", place.IATA)
	}
	if place.Latitude != 38.7813 || place.Longitude != -9.13592 {
		t.Errorf("position = %v,%v", place.Latitude, place.Longitude)
	}
	if place.Country != "PT" {
		t.Errorf("country = %q", place.Country)
	}
	if place.Name == "" {
		t.Error("name is empty")
	}
}

func TestParseOurAirportsHandlesQuotedFields(t *testing.T) {
	// A name containing a comma is the ordinary case in this file and the
	// reason it must go through a real CSV reader rather than a split.
	places, err := parseOurAirportsAtLeast([]byte(airportsCSV), 1)
	if err != nil {
		t.Fatalf("parseOurAirports: %v", err)
	}

	var finder situationPlaceFinder = places
	place, ok := finder.find("LDSP")
	if !ok {
		t.Fatal("LDSP is missing")
	}
	if place.Name != "Comma, Quoted Name" {
		t.Errorf("name = %q", place.Name)
	}
}

func TestParseOurAirportsSkipsUnreadableCoordinates(t *testing.T) {
	places, err := parseOurAirportsAtLeast([]byte(airportsCSV), 1)
	if err != nil {
		t.Fatalf("parseOurAirports: %v", err)
	}

	// A row with no usable position would resolve to the Gulf of Guinea, which
	// looks like real data.
	for _, place := range places {
		if place.Ident == "BADCOORD" {
			t.Fatal("a row with an unreadable latitude was kept")
		}
	}
}

func TestParseOurAirportsRejectsSomethingThatIsNotTheFile(t *testing.T) {
	// A CDN error page is what an outage actually returns, and accepting it as
	// an empty file would wipe the reference table.
	if _, err := parseOurAirportsAtLeast([]byte("<html>404</html>"), 1); err == nil {
		t.Fatal("an HTML error page was accepted as the airports file")
	}
	if _, err := parseOurAirportsAtLeast([]byte("wrong,header,entirely\n1,2,3"), 1); err == nil {
		t.Fatal("a CSV with the wrong columns was accepted")
	}
}

func TestParseOurAirportsRefusesAnImplausiblySmallFile(t *testing.T) {
	// This table is replaced wholesale. A truncated download that parsed to a
	// handful of rows would silently delete eleven thousand aerodromes.
	if _, err := parseOurAirports([]byte(airportsCSV)); err == nil {
		t.Fatal("a six-row file was accepted for a wholesale replace")
	}
	// The default floor is what production uses; a caller may lower it, and the
	// full file clears it comfortably at ~11,700 rows.
	if _, err := parseOurAirportsAtLeast([]byte(airportsCSV), 1); err != nil {
		t.Fatalf("a lowered floor still rejected the file: %v", err)
	}
}

// situationPlaceFinder is a test convenience for looking a place up by either
// code.
type situationPlaceFinder []Place

func (f situationPlaceFinder) find(code string) (Place, bool) {
	for _, place := range f {
		if place.ICAO == code || place.IATA == code || place.Ident == code {
			return place, true
		}
	}
	return Place{}, false
}
