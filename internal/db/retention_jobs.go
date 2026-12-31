package db

import (
	"context"
	"database/sql"
	"errors"
	"time"

	dbquery "github.com/screwys/igloo/internal/db/query"
	appsettings "github.com/screwys/igloo/internal/settings"
)

const (
	RetentionVideos          = "videos"
	RetentionXMedia          = "x_media"
	RetentionXProfileHistory = "x_profile_history"
)

// RetentionJob is a trim that a saved setting still owes. It applies the limits
// stored when it runs, not those at the time it was queued.
type RetentionJob = dbquery.RetentionJob

var globalRetentionLimits = map[string]struct{ kind, target string }{
	"youtube_max_videos":           {RetentionVideos, "youtube"},
	"shorts_max_videos":            {RetentionVideos, "tiktok"},
	"tiktok_repost_max_videos":     {RetentionVideos, "tiktok"},
	"instagram_max_videos":         {RetentionVideos, "instagram"},
	"instagram_repost_max_videos":  {RetentionVideos, "instagram"},
	"media_download_limit_default": {RetentionXMedia, ""},
	"x_profile_history_limit":      {RetentionXProfileHistory, ""},
}

var channelRetentionLimits = map[string]string{
	"max_videos":           RetentionVideos,
	"media_download_limit": RetentionXMedia,
}

func (db *DB) RetentionJobs(ctx context.Context) ([]RetentionJob, error) {
	return db.queries().ListRetentionJobs(ctx)
}

// FinishRetentionJob keeps a job that was requested again while it ran.
func (db *DB) FinishRetentionJob(ctx context.Context, job RetentionJob) error {
	return db.withWriteContext(ctx, func(tx *sql.Tx) error {
		return dbquery.New(tx).FinishRetentionJob(ctx, dbquery.FinishRetentionJobParams(job))
	})
}

func queueRetentionJobTx(tx *sql.Tx, kind, target string) error {
	return dbquery.New(tx).QueueRetentionJob(context.Background(), dbquery.QueueRetentionJobParams{
		Kind: kind, Target: target, RequestedAtMs: time.Now().UnixMilli(),
	})
}

// queueGlobalRetentionTx runs before the new values are written. Lowered limits
// need a trim; a raised X media limit restores the media it covers again.
func queueGlobalRetentionTx(tx *sql.Tx, values map[string]string) error {
	for key, job := range globalRetentionLimits {
		value, ok := values[key]
		if !ok {
			continue
		}
		var stored sql.NullString
		if err := tx.QueryRow(`SELECT value FROM settings WHERE key = $1`, key).Scan(&stored); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		previous, next := appsettings.IntValue(key, stored.String), appsettings.IntValue(key, value)
		if next < previous || next > previous && job.kind == RetentionXMedia {
			if err := queueRetentionJobTx(tx, job.kind, job.target); err != nil {
				return err
			}
		}
	}
	return nil
}
