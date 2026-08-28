package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/services"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
	"github.com/go-chi/chi/v5"
)

func situationLayersHandler(service *services.Situation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		if service == nil {
			writeError(w, http.StatusServiceUnavailable, "situation_unavailable", "Global situation monitoring is not enabled")
			return
		}

		layers, err := service.Catalog(r.Context(), account.Entitlements(0).Plan)
		if err != nil {
			slog.ErrorContext(r.Context(), "situation catalog", "error", err)
			writeError(w, http.StatusBadGateway, "provider_error", "Unable to load the situation catalog")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": layers})
	}
}

func situationLayerGeoJSONHandler(service *services.Situation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		if service == nil {
			writeError(w, http.StatusServiceUnavailable, "situation_unavailable", "Global situation monitoring is not enabled")
			return
		}

		entitlements := account.Entitlements(0)
		// The route captures the whole path segment rather than using a
		// {layer}.geojson pattern: chi splits such a pattern at the first dot,
		// and every layer ID contains one, so "sigmet.intl.geojson" would never
		// match. The extension is part of the public URL, so it is stripped
		// here instead.
		layerID := strings.TrimSuffix(chi.URLParam(r, "layer"), ".geojson")

		query, err := parseSituationQuery(r)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid_query", err.Error())
			return
		}

		body, err := service.LayerGeoJSON(r.Context(), entitlements.Plan, layerID, query)
		switch {
		case errors.Is(err, services.ErrUnknownSituationLayer):
			writeError(w, http.StatusUnprocessableEntity, "unknown_layer", "No such situation layer. Read /v1/situation/layers for the catalogue.")
			return
		case errors.Is(err, services.ErrSituationLayerRequiresUpgrade):
			writeJSON(w, http.StatusPaymentRequired, map[string]any{
				"error": map[string]string{
					"code":    "situation_layer_requires_upgrade",
					"message": "This situation layer requires a higher plan.",
				},
				"entitlements": entitlements,
			})
			return
		case err != nil:
			slog.ErrorContext(r.Context(), "situation layer", "error", err, "layer", layerID)
			writeError(w, http.StatusBadGateway, "provider_error", "Unable to load the situation layer")
			return
		}

		// A weak validator over the payload lets the browser's own conditional
		// GET absorb most of the 60-second poll, which is the difference
		// between a live map and a needless megabyte a minute.
		digest := sha256.Sum256(body)
		etag := `W/"` + hex.EncodeToString(digest[:])[:16] + `"`
		w.Header().Set("ETag", etag)
		if strings.Contains(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}

		w.Header().Set("Content-Type", "application/geo+json")
		w.Header().Set("Cache-Control", "private, max-age=30")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write(body); err != nil {
			slog.DebugContext(r.Context(), "write situation layer", "error", err, "layer", layerID)
		}
	}
}

// parseSituationQuery reads the viewport and history window off the request.
//
// A malformed value is rejected rather than ignored: silently serving the whole
// world for a mistyped bbox looks like the filter is broken.
func parseSituationQuery(r *http.Request) (situation.LayerQuery, error) {
	values := r.URL.Query()
	query := situation.LayerQuery{}

	if raw := strings.TrimSpace(values.Get("bbox")); raw != "" {
		box, err := parseBBox(raw)
		if err != nil {
			return situation.LayerQuery{}, err
		}
		query.BBox = &box
	}
	if raw := strings.TrimSpace(values.Get("since")); raw != "" {
		since, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return situation.LayerQuery{}, fmt.Errorf("since must be an RFC3339 timestamp")
		}
		query.Since = since.UTC()
	}
	if raw := strings.TrimSpace(values.Get("limit")); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 {
			return situation.LayerQuery{}, fmt.Errorf("limit must be a positive integer")
		}
		query.Limit = limit
	}
	return query, nil
}

func parseBBox(raw string) (situation.BBox, error) {
	parts := strings.Split(raw, ",")
	if len(parts) != 4 {
		return situation.BBox{}, fmt.Errorf("bbox must be minLon,minLat,maxLon,maxLat")
	}

	corners := make([]float64, 4)
	for index, part := range parts {
		value, err := strconv.ParseFloat(strings.TrimSpace(part), 64)
		if err != nil {
			return situation.BBox{}, fmt.Errorf("bbox must be four numbers")
		}
		corners[index] = value
	}

	box := situation.BBox{MinLon: corners[0], MinLat: corners[1], MaxLon: corners[2], MaxLat: corners[3]}
	if box.MinLon > box.MaxLon || box.MinLat > box.MaxLat {
		return situation.BBox{}, fmt.Errorf("bbox corners are inverted")
	}
	return box, nil
}

func situationNewsHandler(service *services.Situation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		if service == nil {
			writeError(w, http.StatusServiceUnavailable, "situation_unavailable", "Global situation monitoring is not enabled")
			return
		}

		query, err := parseSituationNewsQuery(r)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid_query", err.Error())
			return
		}

		page, err := service.News(r.Context(), account.Entitlements(0).Plan, query)
		switch {
		case errors.Is(err, situation.ErrInvalidCursor):
			writeError(w, http.StatusUnprocessableEntity, "invalid_cursor", "That paging cursor could not be read. Start again without one.")
			return
		case err != nil:
			slog.ErrorContext(r.Context(), "situation news", "error", err)
			writeError(w, http.StatusBadGateway, "provider_error", "Unable to load the news rail")
			return
		}
		writeJSON(w, http.StatusOK, page)
	}
}

func parseSituationNewsQuery(r *http.Request) (situation.NewsQuery, error) {
	values := r.URL.Query()
	query := situation.NewsQuery{
		Cursor:     strings.TrimSpace(values.Get("cursor")),
		Categories: splitList(values.Get("categories")),
		Countries:  splitList(values.Get("countries")),
		Languages:  splitList(values.Get("languages")),
	}

	if raw := strings.TrimSpace(values.Get("limit")); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 {
			return situation.NewsQuery{}, fmt.Errorf("limit must be a positive integer")
		}
		query.Limit = limit
	}
	return query, nil
}

// splitList reads a comma-separated filter, dropping empty entries so a
// trailing comma is not read as a filter that matches nothing.
func splitList(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	parts := strings.Split(trimmed, ",")
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		if cleaned := strings.TrimSpace(part); cleaned != "" {
			values = append(values, cleaned)
		}
	}
	return values
}

func situationPointHandler(service *services.Situation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		if service == nil {
			writeError(w, http.StatusServiceUnavailable, "situation_unavailable", "Global situation monitoring is not enabled")
			return
		}

		query, err := parseSituationPointQuery(r)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid_query", err.Error())
			return
		}

		point, err := service.Point(r.Context(), account.Entitlements(0).Plan, query)
		switch {
		case errors.Is(err, services.ErrInvalidPoint):
			writeError(w, http.StatusUnprocessableEntity, "invalid_point", err.Error())
			return
		case errors.Is(err, services.ErrUnknownPlace):
			writeError(w, http.StatusUnprocessableEntity, "unknown_place", "No aerodrome with that code. Try lat and lon instead.")
			return
		case errors.Is(err, services.ErrPointUnavailable):
			writeError(w, http.StatusServiceUnavailable, "point_unavailable", "Point conditions are not enabled in this environment")
			return
		case err != nil:
			slog.ErrorContext(r.Context(), "situation point", "error", err)
			writeError(w, http.StatusBadGateway, "provider_error", "Unable to read conditions for that place")
			return
		}
		writeJSON(w, http.StatusOK, point)
	}
}

func parseSituationPointQuery(r *http.Request) (services.PointQuery, error) {
	values := r.URL.Query()
	query := services.PointQuery{ICAO: strings.TrimSpace(values.Get("icao"))}

	// A half-given position is a mistake worth reporting: silently ignoring a
	// lone lat would answer about the wrong place.
	rawLat := strings.TrimSpace(values.Get("lat"))
	rawLon := strings.TrimSpace(values.Get("lon"))
	if (rawLat == "") != (rawLon == "") {
		return services.PointQuery{}, fmt.Errorf("give both lat and lon, or neither")
	}

	if rawLat != "" {
		latitude, err := strconv.ParseFloat(rawLat, 64)
		if err != nil {
			return services.PointQuery{}, fmt.Errorf("lat must be a number")
		}
		longitude, err := strconv.ParseFloat(rawLon, 64)
		if err != nil {
			return services.PointQuery{}, fmt.Errorf("lon must be a number")
		}
		query.Latitude, query.Longitude = latitude, longitude
	}
	return query, nil
}
