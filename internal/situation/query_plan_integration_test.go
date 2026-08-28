//go:build integration

package situation

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The two hot read paths must be served by an index rather than a scan.
//
// Measured before the indexes existed, on 250,000 rows: the news page took
// 110 ms in a parallel sequential scan and the layer read 21 ms. Both are
// invisible at the few hundred rows a fresh deployment holds, which is exactly
// why this is asserted rather than eyeballed — the regression would only show
// up in production, months later, as the table filled.
func TestNewsPageIsServedByAnIndex(t *testing.T) {
	assertIndexed(t, `
        select layer_id, source_id, headline, observed_at
        from situation_observations
        where category = 'news' and expires_at >= now()
        order by observed_at desc, source_id
        limit 51`)
}

func TestLayerReadIsServedByAnIndex(t *testing.T) {
	assertIndexed(t, `
        select source_id, severity_score
        from situation_observations
        where layer_id = 'gdacs' and expires_at >= now()
        order by severity_score desc, source_id
        limit 2000`)
}

// assertIndexed seeds enough rows for the planner to prefer an index, then
// checks it did.
//
// The row count matters: below a few thousand rows a sequential scan is
// genuinely cheaper and the planner is right to choose it, so a test on an
// empty table would assert nothing.
func assertIndexed(t *testing.T, query string) {
	t.Helper()
	ctx := context.Background()
	pool := testPool(t)
	store := NewPostgresStore(pool)
	now := time.Now().UTC()

	const rows = 20000
	batch := make([]Observation, 0, rows)
	for index := range rows {
		observation := point("gdacs", "seed-"+strconv.Itoa(index), "fp-"+strconv.Itoa(index), now.Add(-time.Duration(index)*time.Second))
		observation.SeverityScore = index % 100
		if index%5 == 0 {
			observation.LayerID = "news.gdelt"
			observation.Category = CategoryNews
		}
		batch = append(batch, observation)
	}
	if _, err := store.Apply(ctx, Batch{LayerID: "gdacs", Observations: batch, ObservedAt: now}, false); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := pool.Exec(ctx, `analyze situation_observations`); err != nil {
		t.Fatalf("analyze: %v", err)
	}

	explained, err := pool.Query(ctx, "explain (costs off) "+query)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer explained.Close()

	var plan strings.Builder
	for explained.Next() {
		var line string
		if err := explained.Scan(&line); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan.WriteString(line)
		plan.WriteString("\n")
	}
	if err := explained.Err(); err != nil {
		t.Fatalf("read plan: %v", err)
	}

	if strings.Contains(plan.String(), "Seq Scan") {
		t.Errorf("query falls back to a sequential scan:\n%s", plan.String())
	}
	if !strings.Contains(plan.String(), "Index Scan") && !strings.Contains(plan.String(), "Index Only Scan") {
		t.Errorf("query is not served by an index:\n%s", plan.String())
	}
}
