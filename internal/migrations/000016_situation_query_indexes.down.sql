drop index situation_obs_layer_rank_idx;
drop index situation_obs_news_page_idx;

create index situation_obs_bbox_idx
    on situation_observations (layer_id, min_lon, max_lon, min_lat, max_lat)
    where geometry is not null;
