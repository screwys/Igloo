package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"time"

	dbquery "github.com/screwys/igloo/internal/db/query"
)

const missingMediaBatchSize = 500

// RequeueMissingMedia withdraws published objects whose files are absent and
// returns each one to the worker that fetches or regenerates it. A restored
// database describes the files of the machine it was backed up on, and nothing
// downloads an object that is still published. Kept object timestamps make the
// workers take the newest media first.
func (db *DB) RequeueMissingMedia(ctx context.Context) (int, error) {
	published, err := db.queries().PublishedMediaFiles(ctx)
	if err != nil {
		return 0, err
	}
	var missing []string
	for _, object := range published {
		path, err := db.storage.Path(object.FilePath)
		if err != nil {
			return 0, err
		}
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			missing = append(missing, object.ObjectID)
		}
	}
	nowMs := time.Now().UnixMilli()
	for _, chunk := range stringChunks(missing, missingMediaBatchSize) {
		if err := db.requeueMissingMediaBatch(ctx, chunk, nowMs); err != nil {
			return 0, err
		}
	}
	return len(missing), nil
}

func (db *DB) requeueMissingMediaBatch(ctx context.Context, objectIDs []string, nowMs int64) error {
	objects, err := json.Marshal(objectIDs)
	if err != nil {
		return err
	}
	return db.withWriteContext(ctx, func(tx *sql.Tx) error {
		q := dbquery.New(tx)
		if err := q.WithdrawMissingMedia(ctx, objects); err != nil {
			return err
		}
		if err := q.AdvanceMissingAssets(ctx, dbquery.AdvanceMissingAssetsParams{ObjectIds: objects, NowMs: nowMs}); err != nil {
			return err
		}
		if err := q.RequestMissingProfileMedia(ctx, dbquery.RequestMissingProfileMediaParams{ObjectIds: objects, NowMs: nowMs}); err != nil {
			return err
		}
		thumbnails, err := q.MissingVideoThumbnails(ctx, objects)
		if err != nil {
			return err
		}
		for _, row := range thumbnails {
			asset := Asset{
				AssetID: row.AssetID, AssetKind: "post_thumbnail", OwnerKind: row.OwnerKind, OwnerID: row.OwnerID,
				MediaIndex: int(row.MediaIndex), ContentType: "image/jpeg", DownloadLane: DownloadLaneCurrent,
				RequiredReason: row.RequiredReason, UpdatedAtMs: row.UpdatedAtMs,
			}
			switch {
			case row.OwnerKind == "youtube_video":
				asset.SourceURL = "https://i.ytimg.com/vi/" + row.OwnerID + "/mqdefault.jpg"
			case row.SourceObjectID != "":
				asset.ObjectKey = VideoThumbnailObjectKey(row.SourceObjectID)
			default:
				continue
			}
			if err := upsertAssetTx(tx, normalizeAsset(asset, nowMs)); err != nil {
				return err
			}
		}
		return nil
	})
}
