package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/screwys/igloo/internal/model"
	"github.com/screwys/igloo/internal/settings"
)

// IntSetting reads an integer setting for display or pacing, falling back to
// settings.Defaults[key] even when the read fails. Code that deletes stored
// content by a setting must use ReadIntSetting.
func (db *DB) IntSetting(key string) int {
	v, _ := db.GetSetting(key, "")
	return settings.IntValue(key, v)
}

// ReadIntSetting reads an integer setting, using settings.Defaults[key] when the
// row is absent or unparseable and reporting a failed read as an error.
func (db *DB) ReadIntSetting(key string) (int, error) {
	v, err := db.GetSetting(key, "")
	if err != nil {
		return 0, fmt.Errorf("read setting %s: %w", key, err)
	}
	return settings.IntValue(key, v), nil
}

// FloatSetting reads a float setting from the DB, falling back to fallback when
// the row is absent or unparseable.
func (db *DB) FloatSetting(key string, fallback float64) float64 {
	v, err := db.GetSetting(key, "")
	if err == nil && v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil {
			return n
		}
	}
	return fallback
}

// BoolSetting reads a boolean setting from the DB, falling back to
// settings.Defaults[key] when the row is absent, unparseable or unreadable.
func (db *DB) BoolSetting(key string) bool {
	v, _ := db.GetSetting(key, "")
	return settings.BoolValue(key, v)
}

func NormalizeMomentsTab(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "stories":
		return "stories"
	case "following":
		return "following"
	default:
		return "all"
	}
}

func NormalizeMomentsCursorScope(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "all":
		return "all", true
	case "following":
		return "following", true
	case "stories":
		return "stories", true
	default:
		return "", false
	}
}

func NormalizeStoriesWindowHours(hours int) int {
	if hours < 1 {
		return 1
	}
	if hours > 168 {
		return 168
	}
	return hours
}

func IsValidRetentionDays(days int) bool {
	switch days {
	case 0, 1, 2, 3, 7, 14, 30, 60, 90:
		return true
	default:
		return false
	}
}

func (db *DB) MomentsDefaultTab() string {
	v, _ := db.GetSetting("moments_default_tab", "")
	return NormalizeMomentsTab(v)
}

func (db *DB) StoriesWindowHours() int {
	return NormalizeStoriesWindowHours(db.IntSetting("stories_window_hours"))
}

func (db *DB) MomentsIncludeRepostsEnabled() bool {
	return db.BoolSetting("moments_include_reposts_default")
}

func (db *DB) MomentsIncludeRepostsForChannel(channelID string) (bool, error) {
	return db.introducedVideosEnabled("moments_include_reposts_default", channelID)
}

func (db *DB) InstagramIncludeTaggedEnabled() bool {
	return db.BoolSetting("instagram_include_tagged_default")
}

func (db *DB) InstagramIncludeTaggedForChannel(channelID string) (bool, error) {
	return db.introducedVideosEnabled("instagram_include_tagged_default", channelID)
}

// introducedVideosEnabled combines a global switch with the channel override.
// Turning either off retires the stored videos, so a failed read is an error.
func (db *DB) introducedVideosEnabled(key, channelID string) (bool, error) {
	v, err := db.GetSetting(key, "")
	if err != nil {
		return false, fmt.Errorf("read setting %s: %w", key, err)
	}
	if !settings.BoolValue(key, v) {
		return false, nil
	}
	var raw sql.NullInt64
	err = db.reader().QueryRow(`SELECT include_reposts FROM channel_settings WHERE channel_id = ?`, channelID).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	return !raw.Valid || raw.Int64 != 0, nil
}

// GetSetting returns a setting value, or fallback if not found or empty.
func (db *DB) GetSetting(key, fallback string) (string, error) {
	var val string
	err := db.reader().QueryRow(
		`SELECT COALESCE((SELECT NULLIF(value, '') FROM settings WHERE key = ?), ?)`,
		key, fallback,
	).Scan(&val)
	if err != nil {
		return fallback, err
	}
	return val, nil
}

// GetStats returns aggregate database statistics for the sidebar.
func (db *DB) GetStats() (model.DBStats, error) {
	var s model.DBStats
	var databaseBytes int64
	if err := db.reader().QueryRow(`
		SELECT (SELECT COUNT(*) FROM channel_follows),
		       (SELECT COUNT(*) FROM videos),
		       (SELECT COUNT(*) FROM feed_items),
		       pg_database_size(current_database())
	`).Scan(&s.TotalChannels, &s.TotalVideos, &s.TotalFeedItems, &databaseBytes); err != nil {
		return s, err
	}
	s.DatabaseSizeMB = float64(databaseBytes) / (1024 * 1024)

	return s, nil
}

// DatabaseStorage keeps database bytes separate from shared cluster WAL bytes.
type DatabaseStorage struct {
	DatabaseBytes int64
	BlockSize     int64
	// ClusterWALBytes is nil when the WAL size is unavailable.
	ClusterWALBytes *int64
}

// DatabaseStorage reports this database's size and optional cluster WAL size.
// PostgreSQL controls access to its WAL directory independently of table reads.
func (db *DB) DatabaseStorage() (DatabaseStorage, error) {
	var out DatabaseStorage
	if err := db.reader().QueryRow(`SELECT pg_database_size(current_database()), current_setting('block_size')::bigint`).Scan(&out.DatabaseBytes, &out.BlockSize); err != nil {
		return out, err
	}
	var walBytes sql.NullInt64
	if err := db.reader().QueryRow(`
		SELECT CASE WHEN has_function_privilege('pg_catalog.pg_ls_waldir()', 'EXECUTE')
		       THEN (SELECT COALESCE(SUM(size), 0) FROM pg_ls_waldir()) END
	`).Scan(&walBytes); err == nil && walBytes.Valid {
		out.ClusterWALBytes = &walBytes.Int64
	}
	return out, nil
}

// AuthUser represents a configured user from the auth_users setting.
type AuthUser struct {
	Username  string   `json:"username"`
	Password  string   `json:"password"`
	Role      string   `json:"role"`
	Platforms []string `json:"platforms"`
}

// GetAuthUsers returns the configured auth users from settings.
func (db *DB) GetAuthUsers() ([]AuthUser, error) {
	val, err := db.GetSetting("auth_users", "[]")
	if err != nil {
		return nil, err
	}
	var users []AuthUser
	if err := json.Unmarshal([]byte(val), &users); err != nil {
		return nil, err
	}
	return users, nil
}

// DeleteSetting removes a setting row.
func (db *DB) DeleteSetting(key string) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(bind("DELETE FROM settings WHERE key = ?"), key)
		return err
	})
}

// SetSetting sets a global setting value (upsert).
func (db *DB) SetSetting(key, value string) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(bind(`
			INSERT INTO settings (key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value
		`), key, value)
		return err
	})
}
