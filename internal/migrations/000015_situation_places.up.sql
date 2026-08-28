-- Aerodrome reference data, for resolving a code to a position.
--
-- Holds only the rows that carry an ICAO or IATA code: the source has ~86,000
-- entries, of which ~74,000 are uncoded airstrips, heliports and closed fields
-- that nothing here can look up. Keeping them would be twelve megabytes of
-- table nobody queries.
create table situation_places (
    ident text primary key,
    icao text not null default '',
    iata text not null default '',
    name text not null default '',
    kind text not null default '',
    country_iso2 text not null default '',
    municipality text not null default '',
    lat double precision not null,
    lon double precision not null,
    updated_at timestamptz not null default now()
);

-- Partial, because most rows have one code or the other but rarely neither.
create index situation_places_icao_idx on situation_places (icao) where icao <> '';
create index situation_places_iata_idx on situation_places (iata) where iata <> '';
