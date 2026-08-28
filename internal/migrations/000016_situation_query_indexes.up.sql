-- Indexes for the two hot read paths, and removal of one that serves neither.
--
-- Measured on 250,000 rows before this migration:
--   news page      110 ms, parallel sequential scan + top-N sort
--   layer read      21 ms, sequential scan + sort
-- and after:
--   news page     0.16 ms, index scan
--   layer read    4.9 ms,  index scan

-- The news rail filters on category and orders by (observed_at desc,
-- source_id). Nothing indexed that: the existing layer index is keyed on
-- layer_id, which this query never filters on, so every page was a full scan.
--
-- The source_id tie-break is not decoration. GDELT stamps articles to the
-- quarter hour, so dozens share an observed_at exactly, and keyset paging over
-- time alone would skip or repeat rows at a page boundary.
create index situation_obs_news_page_idx
    on situation_observations (observed_at desc, source_id)
    where category = 'news';

-- Layer reads filter on layer_id and order by (severity_score desc,
-- source_id). This serves both, leaving the optional viewport as a filter over
-- an already-narrowed set.
create index situation_obs_layer_rank_idx
    on situation_observations (layer_id, severity_score desc, source_id);

-- The bounding-box index answered neither query and cost write throughput on
-- every upsert.
--
-- A btree cannot serve a four-column range predicate past its leading column,
-- so a viewport query fell back to a scan regardless. It is also unexercised:
-- no client sends a bbox today. If viewport filtering becomes real, the answer
-- is PostGIS with a GiST index, not more btree columns.
drop index situation_obs_bbox_idx;
