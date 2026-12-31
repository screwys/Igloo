package db

type schemaTableLifecycle string

const (
	schemaLifecycleArchive         schemaTableLifecycle = "archive"
	schemaLifecycleUserState       schemaTableLifecycle = "user_state"
	schemaLifecycleQueue           schemaTableLifecycle = "queue"
	schemaLifecycleDerivedCache    schemaTableLifecycle = "derived_cache"
	schemaLifecycleMaintainedState schemaTableLifecycle = "maintained_state"
	schemaLifecycleDiagnostic      schemaTableLifecycle = "diagnostic"
	schemaLifecycleSecurityState   schemaTableLifecycle = "security_state"
)

var schemaTableLifecycles = map[string]schemaTableLifecycle{
	"analytics_events":            schemaLifecycleDiagnostic,
	"analytics_rollups_daily":     schemaLifecycleDiagnostic,
	"android_sync_health_reports": schemaLifecycleDiagnostic,
	"android_feed_retention":      schemaLifecycleMaintainedState,
	"android_sync_clock":          schemaLifecycleMaintainedState,
	"android_sync_heads":          schemaLifecycleMaintainedState,
	"assets":                      schemaLifecycleMaintainedState,
	"media_objects":               schemaLifecycleMaintainedState,
	"auth_refresh_tokens":         schemaLifecycleSecurityState,
	"auth_sessions":               schemaLifecycleSecurityState,
	"bookmark_categories":         schemaLifecycleUserState,
	"bookmarks":                   schemaLifecycleUserState,
	"category_create_receipts":    schemaLifecycleUserState,
	"channel_follows":             schemaLifecycleUserState,
	"channel_profiles":            schemaLifecycleArchive,
	"channel_settings":            schemaLifecycleUserState,
	"channel_stars":               schemaLifecycleUserState,
	"channels":                    schemaLifecycleArchive,
	"download_queue":              schemaLifecycleQueue,
	"temp_download_queue":         schemaLifecycleQueue,
	"video_metadata_jobs":         schemaLifecycleQueue,
	"youtube_recommendations":     schemaLifecycleDerivedCache,
	"discover_temp_downloads":     schemaLifecycleDerivedCache,
	"discover_generation":         schemaLifecycleDerivedCache,
	"discover_refresh_anchors":    schemaLifecycleQueue,
	"video_desires":               schemaLifecycleMaintainedState,
	"downloader_operations":       schemaLifecycleDiagnostic,
	"feed_item_sources":           schemaLifecycleArchive,
	"feed_items":                  schemaLifecycleArchive,
	"feed_likes":                  schemaLifecycleUserState,
	"feed_order_invalidations":    schemaLifecycleQueue,
	"feed_rank_snapshot":          schemaLifecycleDerivedCache,
	"feed_rank_snapshot_history":  schemaLifecycleDerivedCache,
	"feed_seen":                   schemaLifecycleUserState,
	"feed_share_account_affinity": schemaLifecycleDerivedCache,
	"feed_share_token_affinity":   schemaLifecycleDerivedCache,
	"feed_state_account_scores":   schemaLifecycleDerivedCache,
	"feed_sources":                schemaLifecycleArchive,
	"ingest_state":                schemaLifecycleQueue,
	"moment_views":                schemaLifecycleUserState,
	"moments_cursors":             schemaLifecycleUserState,
	"moments_order_counters":      schemaLifecycleMaintainedState,
	"moments_order_history":       schemaLifecycleMaintainedState,
	"mutation_clocks":             schemaLifecycleUserState,
	"muted_channels":              schemaLifecycleUserState,
	"profile_jobs":                schemaLifecycleQueue,
	"retweet_sources":             schemaLifecycleArchive,
	"search_channels_fts":         schemaLifecycleDerivedCache,
	"search_channels_fts_config":  schemaLifecycleDerivedCache,
	"search_channels_fts_content": schemaLifecycleDerivedCache,
	"search_channels_fts_data":    schemaLifecycleDerivedCache,
	"search_channels_fts_docsize": schemaLifecycleDerivedCache,
	"search_channels_fts_idx":     schemaLifecycleDerivedCache,
	"search_videos_fts":           schemaLifecycleDerivedCache,
	"search_videos_fts_config":    schemaLifecycleDerivedCache,
	"search_videos_fts_content":   schemaLifecycleDerivedCache,
	"search_videos_fts_data":      schemaLifecycleDerivedCache,
	"search_videos_fts_docsize":   schemaLifecycleDerivedCache,
	"search_videos_fts_idx":       schemaLifecycleDerivedCache,
	"schema_migrations":           schemaLifecycleMaintainedState,
	"settings":                    schemaLifecycleUserState,
	"youtube_broadcasts":          schemaLifecycleDerivedCache,
	"sponsorblock_checked":        schemaLifecycleArchive,
	"sponsorblock_segments":       schemaLifecycleArchive,
	"translation_jobs":            schemaLifecycleQueue,
	"translations":                schemaLifecycleDerivedCache,
	"video_comments":              schemaLifecycleArchive,
	"video_fetch_history":         schemaLifecycleArchive,
	"video_repost_sources":        schemaLifecycleArchive,
	"videos":                      schemaLifecycleArchive,
	"watch_history":               schemaLifecycleUserState,
	"web_video_streams":           schemaLifecycleArchive,

	"search_feed_text_fts":           schemaLifecycleDerivedCache,
	"search_feed_text_fts_config":    schemaLifecycleDerivedCache,
	"search_feed_text_fts_data":      schemaLifecycleDerivedCache,
	"search_feed_text_fts_idx":       schemaLifecycleDerivedCache,
	"search_profile_text_fts":        schemaLifecycleDerivedCache,
	"search_profile_text_fts_config": schemaLifecycleDerivedCache,
	"search_profile_text_fts_data":   schemaLifecycleDerivedCache,
	"search_profile_text_fts_idx":    schemaLifecycleDerivedCache,
}

// SchemaTableLifecycle returns the lifecycle classification for a schema table.
// Runtime audits include Goose's ledger alongside the application tables.
func SchemaTableLifecycle(table string) (string, bool) {
	switch table {
	case "unfollow_cleanup_jobs", "unfollow_cleanup_items", "unfollow_cleanup_files", "retention_jobs", "x_cookie_state":
		return string(schemaLifecycleQueue), true
	case "unfollow_cleanup_state":
		return string(schemaLifecycleMaintainedState), true
	}
	if table == "goose_db_version" {
		return string(schemaLifecycleMaintainedState), true
	}
	if table == "tiktok_lives" {
		return string(schemaLifecycleDerivedCache), true
	}
	lifecycle, ok := schemaTableLifecycles[table]
	if !ok {
		return "", false
	}
	return string(lifecycle), true
}
