package db

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/screwys/igloo/internal/model"
)

// ChannelSettings holds merged channel + global settings for a channel.
type ChannelSettings struct {
	Quality            string `json:"quality"`
	MaxVideos          int    `json:"max_videos"`
	DownloadSubtitles  bool   `json:"download_subtitles"`
	MediaOnly          bool   `json:"media_only"`
	MediaDownloadLimit int    `json:"media_download_limit"`
	IncludeReposts     bool   `json:"include_reposts"`
	IncludeMemberOnly  bool   `json:"include_member_only"`
}

// GetSubscribedChannels returns followed channels, optionally limited to given IDs.
func (db *DB) GetSubscribedChannels(channelIDs ...string) ([]model.Channel, error) {
	where := ""
	if len(channelIDs) > 0 {
		where = "WHERE cf.channel_id IN (" + placeholders(len(channelIDs)) + ")"
	}
	// Sort uses the rendered display name (display_name if set, else
	// channels.name) via the same COALESCE so rows sort how they render —
	// no more "sample_handle_ja" landing in the k-block while being shown as
	// "Example Display Name". The sort ignores Latin case; unicode
	// names fall back to codepoint order which is good enough for the
	// sidebar (users scan visually, not alphabetically).
	rows, err := db.conn.Query(bind(`
		SELECT COALESCE(c.id, 0), cf.channel_id, COALESCE(c.source_id,''), COALESCE(c.name,''),
		       COALESCE(c.url,''), COALESCE(c.platform,''),
		       CASE WHEN cs2.channel_id IS NOT NULL THEN 1 ELSE 0 END AS is_starred,
		       COALESCE(c.quality,''),
		       c.last_checked, c.created_at,
		       cs.include_reposts,
		       COALESCE(cp.handle,'')       AS handle,
		       COALESCE(cp.display_name,'') AS display_name
		FROM channel_follows cf
		LEFT JOIN channels c          ON c.channel_id = cf.channel_id
		LEFT JOIN channel_stars cs2   ON cs2.channel_id = cf.channel_id
		LEFT JOIN channel_settings cs ON cs.channel_id = cf.channel_id
		LEFT JOIN channel_profiles cp ON cp.channel_id = cf.channel_id
		`+where+`
		ORDER BY LOWER(COALESCE(NULLIF(cp.display_name,''), NULLIF(c.name,''), NULLIF(cp.handle,''), cf.channel_id) COLLATE "C")
	`), stringsToAny(channelIDs)...)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = rows.Close()
	}()

	var channels []model.Channel
	for rows.Next() {
		var ch model.Channel
		var lastChecked, createdAt sql.NullInt64
		var includeReposts sql.NullBool
		err := rows.Scan(
			&ch.ID, &ch.ChannelID, &ch.SourceID, &ch.Name,
			&ch.URL, &ch.Platform,
			&ch.IsStarred,
			&ch.Quality,
			&lastChecked, &createdAt,
			&includeReposts,
			&ch.Handle,
			&ch.DisplayName,
		)
		if err != nil {
			return nil, err
		}
		// Any channel surfaced by GetSubscribedChannels is, by
		// construction, followed.
		ch.IsSubscribed = true
		if includeReposts.Valid {
			v := includeReposts.Bool
			ch.IncludeReposts = &v
		}
		ch.LastChecked = millisToTimePtr(lastChecked)
		if t := millisToTimePtr(createdAt); t != nil {
			ch.CreatedAt = *t
		}
		applyChannelIDDefaults(&ch)
		ch.Platform = detectPlatform(ch.Platform, ch.URL)
		channels = append(channels, ch)
	}
	return channels, rows.Err()
}

// NextSubscribedChannel returns the least-recently checked followed channel
// for one platform and the platform's total followed count.
func (db *DB) NextSubscribedChannel(platform string) (*model.Channel, int, error) {
	platform = strings.ToLower(strings.TrimSpace(platform))
	if platform == "" {
		return nil, 0, nil
	}
	row := db.reader().QueryRow(`
		SELECT COALESCE(c.id, 0), cf.channel_id, COALESCE(c.source_id, ''), COALESCE(c.name, ''),
		       COALESCE(c.url, ''), COALESCE(c.platform, ''),
		       CASE WHEN stars.channel_id IS NOT NULL THEN 1 ELSE 0 END,
		       COALESCE(c.quality, ''), c.last_checked, c.created_at,
		       settings.include_reposts, COALESCE(profile.handle, ''),
		       COALESCE(profile.display_name, ''), COUNT(*) OVER ()
		FROM channel_follows cf
		LEFT JOIN channels c ON c.channel_id = cf.channel_id
		LEFT JOIN channel_stars stars ON stars.channel_id = cf.channel_id
		LEFT JOIN channel_settings settings ON settings.channel_id = cf.channel_id
		LEFT JOIN channel_profiles profile ON profile.channel_id = cf.channel_id
		WHERE COALESCE(NULLIF(c.platform, ''), CASE
		        WHEN cf.channel_id LIKE 'youtube_%' THEN 'youtube'
		        WHEN cf.channel_id LIKE 'tiktok_%' THEN 'tiktok'
		        WHEN cf.channel_id LIKE 'instagram_%' THEN 'instagram'
		        WHEN cf.channel_id LIKE 'twitter_%' OR cf.channel_id LIKE 'x_%' THEN 'twitter'
		        ELSE '' END) = $1
		ORDER BY CASE WHEN COALESCE(c.last_checked, 0) <= 0 THEN 0 ELSE 1 END,
		         COALESCE(c.last_checked, 0), cf.channel_id
		LIMIT 1
	`, platform)
	var ch model.Channel
	var lastChecked, createdAt sql.NullInt64
	var includeReposts sql.NullBool
	var total int
	if err := row.Scan(
		&ch.ID, &ch.ChannelID, &ch.SourceID, &ch.Name,
		&ch.URL, &ch.Platform, &ch.IsStarred, &ch.Quality,
		&lastChecked, &createdAt, &includeReposts, &ch.Handle,
		&ch.DisplayName, &total,
	); err != nil {
		if err == sql.ErrNoRows {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	ch.IsSubscribed = true
	if includeReposts.Valid {
		value := includeReposts.Bool
		ch.IncludeReposts = &value
	}
	ch.LastChecked = millisToTimePtr(lastChecked)
	if created := millisToTimePtr(createdAt); created != nil {
		ch.CreatedAt = *created
	}
	applyChannelIDDefaults(&ch)
	ch.Platform = detectPlatform(ch.Platform, ch.URL)
	return &ch, total, nil
}

func applyChannelIDDefaults(ch *model.Channel) {
	sourceID, name, urlValue, platform := channelDefaultsFromID(ch.ChannelID)
	if ch.SourceID == "" {
		ch.SourceID = sourceID
	}
	if ch.Name == "" {
		switch {
		case ch.DisplayName != "":
			ch.Name = ch.DisplayName
		case ch.Handle != "":
			ch.Name = ch.Handle
		default:
			ch.Name = name
		}
	}
	if ch.URL == "" {
		ch.URL = urlValue
	}
	if ch.Platform == "" {
		ch.Platform = platform
	}
}

func isSafeChannelDerivedID(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	if strings.Contains(id, "/") || strings.Contains(id, "\\") {
		return false
	}
	if strings.Contains(id, "..") {
		return false
	}
	if filepath.Clean(id) != id {
		return false
	}
	return true
}

func channelDefaultsFromID(channelID string) (sourceID, name, urlValue, platform string) {
	channelID = strings.TrimSpace(channelID)
	name = channelID
	lower := strings.ToLower(channelID)
	switch {
	case strings.HasPrefix(lower, "twitter_"):
		handle := strings.TrimSpace(channelID[len("twitter_"):])
		sourceID, name, platform = handle, handle, "twitter"
		if handle != "" {
			urlValue = "https://x.com/" + strings.TrimPrefix(handle, "@")
		}
	case strings.HasPrefix(lower, "x_"):
		handle := strings.TrimSpace(channelID[len("x_"):])
		sourceID, name, platform = handle, handle, "twitter"
		if handle != "" {
			urlValue = "https://x.com/" + strings.TrimPrefix(handle, "@")
		}
	case strings.HasPrefix(lower, "tiktok_"):
		handle := strings.TrimSpace(channelID[len("tiktok_"):])
		sourceID, name, platform = handle, handle, "tiktok"
		if handle != "" {
			urlValue = "https://www.tiktok.com/@" + strings.TrimPrefix(handle, "@")
		}
	case strings.HasPrefix(lower, "instagram_"):
		handle := strings.TrimSpace(channelID[len("instagram_"):])
		sourceID, name, platform = handle, handle, "instagram"
		if handle != "" {
			urlValue = "https://www.instagram.com/" + strings.TrimPrefix(handle, "@") + "/"
		}
	case strings.HasPrefix(lower, "youtube_"):
		id := strings.TrimSpace(channelID[len("youtube_"):])
		sourceID, name, platform = id, id, "youtube"
		if id != "" {
			urlValue = "https://www.youtube.com/channel/" + id
		}
	}
	return sourceID, name, urlValue, platform
}

// GetAllVideoCountsByChannel returns a map of channel_id -> video count.
func (db *DB) GetAllVideoCountsByChannel() (map[string]int, error) {
	rows, err := db.conn.Query(`
		SELECT channel_id, COUNT(*) FROM videos GROUP BY channel_id
	`)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = rows.Close()
	}()

	counts := make(map[string]int)
	for rows.Next() {
		var chID string
		var count int
		if err := rows.Scan(&chID, &count); err != nil {
			return nil, err
		}
		counts[chID] = count
	}
	return counts, rows.Err()
}

// detectPlatform corrects the platform based on URL patterns.
func detectPlatform(platform, url string) string {
	u, err := urlpkgParseHTTP(url)
	if err != nil {
		return platform
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	switch {
	case host == "tiktok.com" || strings.HasSuffix(host, ".tiktok.com"):
		return "tiktok"
	case host == "instagram.com" || strings.HasSuffix(host, ".instagram.com"):
		return "instagram"
	case host == "x.com" || strings.HasSuffix(host, ".x.com") || host == "twitter.com" || strings.HasSuffix(host, ".twitter.com"):
		return "twitter"
	default:
		return platform
	}
}

func urlpkgParseHTTP(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("invalid URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("unsupported URL scheme")
	}
	return u, nil
}

// millisToTimePtr converts an INTEGER unix-millis DB column to a
// *time.Time. A zero or NULL value returns nil — the Go convention for
// "unset" — so existing consumers that compare against nil keep working.
func millisToTimePtr(ns sql.NullInt64) *time.Time {
	if !ns.Valid || ns.Int64 == 0 {
		return nil
	}
	t := time.UnixMilli(ns.Int64)
	return &t
}

// timePtrToMillis converts a *time.Time to a DB-suitable int64 millis
// value (0 for nil/zero), matching the `INTEGER NOT NULL DEFAULT 0`
// schema convention.
func timePtrToMillis(t *time.Time) int64 {
	if t == nil || t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// parseTimestampString converts a legacy string timestamp (as produced by
// Python-era exports) to unix-millis. Returns 0 for empty/unparsable
// input. Supports the common SQLite + RFC3339 + Twitter formats.
func parseTimestampString(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n > 1_000_000_000_000 {
			return n
		}
		if n > 0 {
			return n * 1000
		}
		return 0
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05Z",
		"2006-01-02T15:04:05",
		time.RFC3339,
		"Mon Jan 02 15:04:05 +0000 2006",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}

// ToggleChannelStar flips the star state in `channel_stars` for the single
// (server-side) user. Returns the new state.
func (db *DB) ToggleChannelStar(channelID string) (bool, error) {
	var newStarred bool
	err := db.WithWrite(func(tx *sql.Tx) error {
		nowMs := time.Now().UnixMilli()
		var exists int
		err := tx.QueryRow(
			"SELECT COUNT(*) FROM channel_stars WHERE channel_id = $1",
			channelID,
		).Scan(&exists)
		if err != nil {
			return fmt.Errorf("read channel_stars: %w", err)
		}
		action := "set"
		if exists > 0 {
			action = "clear"
		}
		result, err := mutateToggleTx(tx, "star", "channel_stars", "channel_id", channelID, action, nowMs)
		if err != nil {
			return err
		}
		newStarred = action == "set"
		if !result.Applied {
			return nil
		}
		return nil
	})
	return newStarred, err
}

func (db *DB) IsChannelStarred(channelID string) bool {
	var exists int
	err := db.conn.QueryRow(`
		SELECT 1
		FROM channel_stars
		WHERE channel_id = $1
		LIMIT 1
	`, channelID).Scan(&exists)
	return err == nil && exists == 1
}

// FollowChannel inserts a channel follow. Idempotent.
func (db *DB) FollowChannel(channelID string) error {
	_, err := db.MutateFollow(channelID, "set", 0)
	return err
}

// UnfollowChannel removes a channel follow.
func (db *DB) UnfollowChannel(channelID string) error {
	_, err := db.MutateFollow(channelID, "clear", 0)
	return err
}

// IsChannelFollowed reports whether the channel is followed.
func (db *DB) IsChannelFollowed(channelID string) bool {
	var n int
	_ = db.conn.QueryRow(
		"SELECT COUNT(*) FROM channel_follows WHERE channel_id = $1",
		channelID,
	).Scan(&n)
	return n > 0
}

// GetChannelSettings reads a channel's settings from the channel_settings
// side table, merging global defaults for every NULL field.
func (db *DB) GetChannelSettings(channelID string) (*ChannelSettings, error) {
	row := db.conn.QueryRow(`
		SELECT COALESCE(c.quality,''), COALESCE(c.platform,''),
		       cs.max_videos, cs.download_subtitles,
		       cs.media_only, cs.media_download_limit, cs.include_reposts,
		       cs.include_member_only
		FROM channels c
		LEFT JOIN channel_settings cs ON cs.channel_id = c.channel_id
		WHERE c.channel_id = $1
	`, channelID)

	var s ChannelSettings
	var platform string
	var maxVideos, downloadSubtitles sql.NullInt64
	var mediaOnly, includeReposts, includeMemberOnly sql.NullInt64
	var mediaDownloadLimit sql.NullInt64

	err := row.Scan(
		&s.Quality, &platform,
		&maxVideos, &downloadSubtitles,
		&mediaOnly, &mediaDownloadLimit, &includeReposts, &includeMemberOnly,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	// DownloadSubtitles: channel override if non-nil, else global default.
	if downloadSubtitles.Valid {
		s.DownloadSubtitles = downloadSubtitles.Int64 != 0
	} else {
		v, _ := db.GetSetting("download_subtitles", "false")
		s.DownloadSubtitles = v == "1" || v == "true"
	}

	// MaxVideos: NULL = use global. Pick the right global by platform.
	if maxVideos.Valid && maxVideos.Int64 > 0 {
		s.MaxVideos = int(maxVideos.Int64)
	} else {
		if s.MaxVideos, err = db.ReadIntSetting(channelMaxVideosSettingKey(platform)); err != nil {
			return nil, err
		}
	}

	// Media/repost settings: channel override if non-nil, else global default.
	parseBoolSetting := func(key, fallback string) bool {
		v, _ := db.GetSetting(key, fallback)
		return v == "1" || v == "true"
	}

	if mediaOnly.Valid {
		s.MediaOnly = mediaOnly.Int64 != 0
	} else {
		s.MediaOnly = parseBoolSetting("media_only_default", "0")
	}

	if mediaDownloadLimit.Valid {
		s.MediaDownloadLimit = int(mediaDownloadLimit.Int64)
	} else {
		if s.MediaDownloadLimit, err = db.ReadIntSetting("media_download_limit_default"); err != nil {
			return nil, err
		}
	}

	if includeReposts.Valid {
		s.IncludeReposts = includeReposts.Int64 != 0
	} else {
		s.IncludeReposts = parseBoolSetting("include_reposts_default", "1")
	}

	if includeMemberOnly.Valid {
		s.IncludeMemberOnly = includeMemberOnly.Int64 != 0
	} else if platform == "youtube" {
		s.IncludeMemberOnly = db.BoolSetting("youtube_include_member_only")
	}

	return &s, nil
}

func channelMaxVideosSettingKey(platform string) string {
	switch platform {
	case "tiktok":
		return "shorts_max_videos"
	case "instagram":
		return "instagram_max_videos"
	default:
		return "youtube_max_videos"
	}
}

// UpdateChannelSettings updates provided fields for a channel. Channel-level
// columns (quality) are written to `channels`; per-channel
// settings (max_videos, download_subtitles, media_only, media_download_limit,
// include_reposts, include_member_only) are UPSERTed into `channel_settings`.
func (db *DB) UpdateChannelSettings(channelID string, fields map[string]any) error {
	channelCols := map[string]bool{
		"quality": true,
	}
	settingCols := map[string]bool{
		"max_videos":           true,
		"download_subtitles":   true,
		"media_only":           true,
		"media_download_limit": true,
		"include_reposts":      true,
		"include_member_only":  true,
	}

	var chClauses []string
	var chArgs []any
	settingFields := make(map[string]any)
	for col, val := range fields {
		switch {
		case channelCols[col]:
			chClauses = append(chClauses, fmt.Sprintf("%s=?", col))
			chArgs = append(chArgs, val)
		case settingCols[col]:
			settingFields[col] = val
		default:
			return fmt.Errorf("UpdateChannelSettings: disallowed field %q", col)
		}
	}

	return db.WithWrite(func(tx *sql.Tx) error {
		if len(chClauses) > 0 {
			query := fmt.Sprintf(
				"UPDATE channels SET %s WHERE channel_id=?",
				strings.Join(chClauses, ", "),
			)
			args := append(chArgs, channelID)
			if _, err := tx.Exec(bind(query), args...); err != nil {
				return err
			}
		}
		if len(settingFields) > 0 {
			updatedAt := time.Now().UnixMilli()
			_, err := mutateChannelSettingsTx(tx, channelID, settingFields, updatedAt, false)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

var ErrChannelExists = errors.New("channel already exists")

// AddChannel inserts a new channel. Returns ErrChannelExists if channel_id already
// exists. Per-channel settings (max_videos, download_subtitles, media_*,
// include_reposts, include_member_only) are written to the channel_settings
// side table via UpdateChannelSettings once the channel exists.
func (db *DB) AddChannel(ch model.Channel) error {
	normalizeYouTubeChannelURL(&ch)
	nowMs := time.Now().UnixMilli()
	return db.WithWrite(func(tx *sql.Tx) error {
		var id int64
		if err := tx.QueryRow(`
			INSERT INTO channels
				(channel_id, source_id, name, url, platform,
				 quality)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT(channel_id) DO NOTHING
			RETURNING id
		`,
			ch.ChannelID,
			nilIfEmpty(ch.SourceID),
			ch.Name,
			nilIfEmpty(ch.URL),
			nilIfEmpty(ch.Platform),
			nilIfEmpty(ch.Quality),
		).Scan(&id); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrChannelExists
			}
			return err
		}
		if ch.IsSubscribed {
			followedAt, err := advanceMutationClockTx(tx, "follow", ch.ChannelID, "set", nowMs)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`
						INSERT INTO channel_follows (channel_id, followed_at)
						VALUES ($1, $2)
						ON CONFLICT(channel_id) DO UPDATE SET followed_at = excluded.followed_at
				`, ch.ChannelID, followedAt); err != nil {
				return err
			}
		}
		if ch.IsStarred {
			starredAt, err := advanceMutationClockTx(tx, "star", ch.ChannelID, "set", nowMs)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`
						INSERT INTO channel_stars (channel_id, starred_at)
						VALUES ($1, $2)
						ON CONFLICT(channel_id) DO UPDATE SET starred_at = excluded.starred_at
				`, ch.ChannelID, starredAt); err != nil {
				return err
			}
		}
		identity := ch
		if strings.TrimSpace(identity.DisplayName) == "" {
			identity.DisplayName = ch.Name
		}
		if err := observeChannelProfileTx(tx, identity, nowMs, false); err != nil {
			return err
		}
		return nil
	})
}

// ObserveChannels commits lightweight channel identity discovered outside the
// followed-source pipeline, such as YouTube search or recommendation results.
// Observation never follows a channel. YouTube observations record only the
// supplied identity and leave full profile fetching to following or refresh.
func (db *DB) ObserveChannels(channels []model.Channel) error {
	if len(channels) == 0 {
		return nil
	}
	nowMs := time.Now().UnixMilli()
	return db.WithWrite(func(tx *sql.Tx) error {
		seen := make(map[string]struct{}, len(channels))
		for _, channel := range channels {
			applyChannelIDDefaults(&channel)
			normalizeYouTubeChannelURL(&channel)
			channel.ChannelID = strings.TrimSpace(channel.ChannelID)
			channel.Platform = detectPlatform(channel.Platform, channel.URL)
			_, _, _, derivedPlatform := channelDefaultsFromID(channel.ChannelID)
			if channel.ChannelID == "" || derivedPlatform == "" || channel.Platform == "" {
				continue
			}
			if _, duplicate := seen[channel.ChannelID]; duplicate {
				continue
			}
			seen[channel.ChannelID] = struct{}{}

			if _, err := tx.Exec(`
				INSERT INTO channels
					(channel_id, source_id, name, url, platform, quality)
				VALUES ($1, $2, $3, $4, $5, $6)
				ON CONFLICT(channel_id) DO UPDATE SET
					source_id = COALESCE(NULLIF(channels.source_id, ''), excluded.source_id),
					name = CASE
						WHEN COALESCE(channels.name, '') = '' OR channels.name = channels.channel_id
						THEN excluded.name ELSE channels.name END,
					url = CASE WHEN channels.channel_id LIKE 'youtube_UC%' THEN excluded.url
					      ELSE COALESCE(NULLIF(channels.url, ''), excluded.url) END,
					platform = COALESCE(NULLIF(channels.platform, ''), excluded.platform)
			`, channel.ChannelID, nilIfEmpty(channel.SourceID), channel.Name,
				nilIfEmpty(channel.URL), channel.Platform, nilIfEmpty(channel.Quality)); err != nil {
				return err
			}
			if strings.TrimSpace(channel.DisplayName) == "" {
				channel.DisplayName = channel.Name
			}
			if err := observeChannelProfileTx(tx, channel, nowMs, channel.Platform == "youtube"); err != nil {
				return err
			}
		}
		return nil
	})
}

func normalizeYouTubeChannelURL(channel *model.Channel) {
	if strings.HasPrefix(channel.ChannelID, "youtube_UC") {
		channel.URL = "https://www.youtube.com/channel/" + strings.TrimPrefix(channel.ChannelID, "youtube_")
	}
}

// GetChannelByID returns a single channel by its channel_id.
// Returns sql.ErrNoRows (wrapped) if not found.
func (db *DB) GetChannelByID(channelID string) (model.Channel, error) {
	var ch model.Channel
	var lastChecked, createdAt sql.NullInt64
	var isSubscribed, isStarred int
	err := db.conn.QueryRow(`
		SELECT c.id, c.channel_id, COALESCE(c.source_id,''), c.name,
		       COALESCE(c.url,''), COALESCE(c.platform,'youtube'),
		       CASE WHEN cf.channel_id IS NOT NULL THEN 1 ELSE 0 END,
		       CASE WHEN cs.channel_id IS NOT NULL THEN 1 ELSE 0 END,
		       COALESCE(c.quality,''),
		       c.last_checked, c.created_at
		FROM channels c
		LEFT JOIN channel_follows cf ON cf.channel_id = c.channel_id
		LEFT JOIN channel_stars   cs ON cs.channel_id = c.channel_id
		WHERE c.channel_id = $1
	`, channelID).Scan(
		&ch.ID, &ch.ChannelID, &ch.SourceID, &ch.Name,
		&ch.URL, &ch.Platform,
		&isSubscribed, &isStarred,
		&ch.Quality,
		&lastChecked, &createdAt,
	)
	ch.IsSubscribed = isSubscribed != 0
	ch.IsStarred = isStarred != 0
	if err == sql.ErrNoRows {
		return ch, fmt.Errorf("channel not found: %s", channelID)
	}
	if err != nil {
		return ch, err
	}
	ch.LastChecked = millisToTimePtr(lastChecked)
	if t := millisToTimePtr(createdAt); t != nil {
		ch.CreatedAt = *t
	}
	ch.Platform = detectPlatform(ch.Platform, ch.URL)
	return ch, nil
}

// GetUnsubscribedChannelIDs returns channel_ids with no channel_follows row.
func (db *DB) GetUnsubscribedChannelIDs() ([]string, error) {
	rows, err := db.conn.Query(`
		SELECT c.channel_id
		FROM channels c
		LEFT JOIN channel_follows cf ON cf.channel_id = c.channel_id
		WHERE cf.channel_id IS NULL
	`)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = rows.Close()
	}()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// GetStarredChannelIDs returns the set of followed + starred channel_ids.
func (db *DB) GetStarredChannelIDs() (map[string]bool, error) {
	rows, err := db.conn.Query(`
		SELECT cs.channel_id
		FROM channel_stars cs
		INNER JOIN channel_follows cf ON cf.channel_id = cs.channel_id
	`)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = rows.Close()
	}()

	starred := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		starred[id] = true
	}
	return starred, rows.Err()
}

// ClearChannelSettings removes all per-channel overrides while retaining the
// row timestamp that rejects older offline settings writes.
func (db *DB) ClearChannelSettings(channelID string) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		changed, err := mutateChannelSettingsTx(tx, channelID, map[string]any{
			"media_only":           nil,
			"include_reposts":      nil,
			"media_download_limit": nil,
			"max_videos":           nil,
			"download_subtitles":   nil,
			"include_member_only":  nil,
		}, time.Now().UnixMilli(), false)
		if err != nil || !changed {
			return err
		}
		return nil
	})
}

// ResolveSubscribeURL returns the canonical URL to re-subscribe to a channel.
// Prefers channels.url if present; otherwise reconstructs from the platform prefix
// so Android clients never have to. Returns "" for unknown prefixes or empty input.
func (db *DB) ResolveSubscribeURL(channelID string) string {
	if channelID == "" {
		return ""
	}
	var url string
	if err := db.conn.QueryRow(`SELECT COALESCE(url, '') FROM channels WHERE channel_id = $1`, channelID).Scan(&url); err == nil && url != "" {
		return url
	}
	idx := strings.IndexByte(channelID, '_')
	if idx < 0 || idx == len(channelID)-1 {
		return ""
	}
	prefix, handle := channelID[:idx], channelID[idx+1:]
	switch prefix {
	case "twitter", "x":
		return "https://x.com/" + handle
	case "tiktok":
		return "https://tiktok.com/@" + handle
	case "instagram":
		return "https://instagram.com/" + handle
	case "youtube":
		return "https://youtube.com/channel/" + handle
	}
	return ""
}
