package httpapi

import (
	"crypto/subtle"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// metricsUsersHandler returns the total account count for the portfolio
// dashboard at facorreia.com/apps. It uses the same length check and
// constant-time comparison as the admin token.
//
// The handler is only mounted when MetricsSecret is configured and long enough
// (reuses adminTokenUsable for consistency). The count is over the accounts
// table, which is the primary user identity store for skyvisor.
func metricsUsersHandler(pool *pgxpool.Pool, secret string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		presented, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		presented = strings.TrimSpace(presented)
		if !found || subtle.ConstantTimeCompare([]byte(presented), []byte(secret)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var count int64
		if err := pool.QueryRow(r.Context(), "SELECT COUNT(*) FROM accounts").Scan(&count); err != nil {
			http.Error(w, "query failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := fmt.Fprintf(w, `{"users":%d}`, count); err != nil {
			http.Error(w, "write failed", http.StatusInternalServerError)
		}
	}
}
