package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	dbquery "github.com/screwys/igloo/internal/db/query"
	"github.com/screwys/igloo/internal/model"
)

var completedVideoPrimaryAssetKinds = []string{
	"video_stream",
	"post_media",
	"post_audio",
}

// CompletedVideo is content metadata committed with the producer's exact
// primary asset set. Canonical asset rows own file identity, readiness, and size.
type CompletedVideo struct {
	VideoID       string
	ChannelID     string
	OwnerKind     string
	Title         string
	Description   string
	Duration      int
	PublishedAtMs int64
	MetadataJSON  string
	MediaKind     string
	SlideCount    int
	IsTemp        bool
	SourceKind    string
	Assets        []Asset
}

type VideoPreviewCandidate struct {
	VideoID       string
	OwnerKind     string
	FilePath      string
	InputRevision int64
	Duration      int
	DownloadedAt  int64
}

// StoreCompletedVideo validates every producer-supplied primary file before
// committing content metadata and the complete canonical primary asset set
// together. Derived assets are published separately and remain available while
// a replacement is produced.
func (db *DB) StoreCompletedVideo(video CompletedVideo) error {
	_, err := db.storeCompletedVideo(video, nil, false)
	return err
}

// StoreTempDownloadVideo publishes only while this request still owns its lease.
// Finishing the queue in the same transaction makes cancellation preserve a
// video whose primary media was already committed.
func (db *DB) StoreTempDownloadVideo(work TempDownloadWork, video CompletedVideo, complete bool) (*TempDownloadBookmarkArchive, error) {
	return db.storeCompletedVideo(video, &work, complete)
}

func (db *DB) storeCompletedVideo(video CompletedVideo, work *TempDownloadWork, complete bool) (*TempDownloadBookmarkArchive, error) {
	video.VideoID = strings.TrimSpace(video.VideoID)
	video.ChannelID = strings.TrimSpace(video.ChannelID)
	video.OwnerKind = strings.TrimSpace(video.OwnerKind)
	if video.VideoID == "" {
		return nil, fmt.Errorf("completed video id is empty")
	}
	platform, ok := videoPlatformForOwnerKind(video.OwnerKind)
	if !ok || video.OwnerKind == "tweet" {
		return nil, fmt.Errorf("completed video %s has invalid non-X owner kind %q", video.VideoID, video.OwnerKind)
	}
	if len(video.Assets) == 0 {
		return nil, fmt.Errorf("completed video %s has no primary media", video.VideoID)
	}
	var instagramAccounts []model.InstagramAccount
	if platform == "instagram" {
		video.MetadataJSON, instagramAccounts = sanitizeInstagramVideoMetadata(video.MetadataJSON)
	}

	prepared, err := db.prepareCompletedVideoAssets(video, platform)
	if err != nil {
		return nil, err
	}
	hasPrimaryMedia := false
	for _, asset := range prepared {
		if asset.MediaIndex == 0 && (asset.AssetKind == "video_stream" || asset.AssetKind == "post_media" || asset.AssetKind == "post_audio") {
			hasPrimaryMedia = true
		}
	}
	if !hasPrimaryMedia {
		return nil, fmt.Errorf("completed video %s has no primary media asset", video.VideoID)
	}
	var bookmarkArchive *TempDownloadBookmarkArchive
	err = db.WithWrite(func(tx *sql.Tx) error {
		origin := ""
		if work != nil {
			if err := tx.QueryRow(bind(`SELECT origin FROM temp_download_queue WHERE url = ? AND request_id = ? AND status = 'processing' AND lease_owner = ?`), work.URL, work.RequestID, work.LeaseOwner).Scan(&origin); err != nil {
				if err == sql.ErrNoRows {
					return ErrTempDownloadInactive
				}
				return err
			}
		}
		if err := upsertVideoMetadataTx(tx, video); err != nil {
			return err
		}
		if err := observeInstagramVideoAccountsTx(tx, video.ChannelID, instagramAccounts, time.Now().UnixMilli()); err != nil {
			return err
		}
		if err := replaceVideoAssetsTx(
			tx, prepared[0].OwnerKind, video.VideoID, completedVideoPrimaryAssetKinds, prepared, 0,
		); err != nil {
			return err
		}
		if err := finishStreamCaptureTx(tx, video.VideoID); err != nil {
			return err
		}
		if work == nil {
			return nil
		}
		var err error
		bookmarkArchive, err = db.applyTempDownloadSaveIntentTx(tx, work.URL, video.VideoID)
		if err != nil {
			return err
		}
		if complete {
			if origin == "discover" {
				if _, err := tx.Exec(bind(`INSERT INTO discover_temp_downloads (video_id, downloaded_at_ms) VALUES (?, ?) ON CONFLICT(video_id) DO UPDATE SET downloaded_at_ms = excluded.downloaded_at_ms`), video.VideoID, time.Now().UnixMilli()); err != nil {
					return err
				}
			}
			_, err = tx.Exec(bind(`DELETE FROM temp_download_queue WHERE url = ? AND request_id = ? AND lease_owner = ?`), work.URL, work.RequestID, work.LeaseOwner)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return bookmarkArchive, nil
}

func sanitizeInstagramVideoMetadata(raw string) (string, []model.InstagramAccount) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	var metadata model.VideoMetadata
	if err := json.Unmarshal([]byte(raw), &metadata); err != nil {
		return raw, nil
	}
	accounts := append(append([]model.InstagramAccount{}, metadata.Coauthors...), metadata.TaggedUsers...)
	var document map[string]any
	if err := json.Unmarshal([]byte(raw), &document); err != nil {
		return raw, accounts
	}
	for _, key := range []string{"coauthors", "tagged_users"} {
		entries, _ := document[key].([]any)
		for _, entry := range entries {
			account, _ := entry.(map[string]any)
			for _, field := range []string{"profile_pic_url", "profile_pic_url_hd", "avatar_url", "profile_image_url"} {
				delete(account, field)
			}
		}
	}
	encoded, err := json.Marshal(document)
	if err != nil {
		return raw, accounts
	}
	return string(encoded), accounts
}

func observeInstagramVideoAccountsTx(tx *sql.Tx, primaryChannelID string, accounts []model.InstagramAccount, observedAt int64) error {
	seen := make(map[string]struct{}, len(accounts))
	for _, account := range accounts {
		channelID := model.InstagramChannelIDFromHandle(account.Username)
		if channelID == "" || channelID == primaryChannelID {
			continue
		}
		if _, exists := seen[channelID]; exists {
			continue
		}
		seen[channelID] = struct{}{}
		if err := observeProfileTx(tx, profileObservation{
			channelID: channelID, platform: "instagram",
			handle: account.Username, displayName: account.FullName,
			avatarURL: account.ProfilePicURL, observedAt: observedAt,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) prepareCompletedVideoAssets(video CompletedVideo, platform string) ([]Asset, error) {
	nowMs := time.Now().UnixMilli()
	inputs := make([]Asset, 0, len(video.Assets))
	seen := make(map[string]struct{}, len(video.Assets))
	for _, input := range video.Assets {
		input.AssetKind = strings.TrimSpace(input.AssetKind)
		if !isCompletedVideoAssetKind(input.AssetKind) {
			return nil, fmt.Errorf("unsupported completed video asset kind %q", input.AssetKind)
		}
		if input.MediaIndex < 0 {
			return nil, fmt.Errorf("negative media index for %s", input.AssetKind)
		}
		identity := fmt.Sprintf("%s:%d", input.AssetKind, input.MediaIndex)
		if _, ok := seen[identity]; ok {
			return nil, fmt.Errorf("duplicate completed video asset %s", identity)
		}
		seen[identity] = struct{}{}

		input.OwnerKind = video.OwnerKind
		input.OwnerID = video.VideoID
		input.AssetID = BuildAssetID(platform, video.OwnerKind, video.VideoID, input.AssetKind, input.MediaIndex)
		input.FilePath = strings.TrimSpace(input.FilePath)
		if input.FilePath == "" {
			return nil, fmt.Errorf("empty completed video asset path for %s", identity)
		}
		if input.RequiredReason == "" {
			input.RequiredReason = "retention"
		}
		input.State = AssetStateReady
		inputs = append(inputs, input)
	}
	prepared, err := db.prepareReadyAssetSetMetadata(inputs, nowMs)
	if err != nil {
		return nil, fmt.Errorf("prepare completed asset set for %s: %w", video.VideoID, err)
	}
	for i := range prepared {
		prepared[i] = normalizeAsset(prepared[i], nowMs)
	}
	sort.Slice(prepared, func(i, j int) bool {
		if prepared[i].AssetKind != prepared[j].AssetKind {
			return prepared[i].AssetKind < prepared[j].AssetKind
		}
		return prepared[i].MediaIndex < prepared[j].MediaIndex
	})
	return prepared, nil
}

func replaceVideoAssetsTx(
	tx *sql.Tx,
	ownerKind string,
	videoID string,
	kinds []string,
	assets []Asset,
	expectedStreamRevision int64,
) error {
	existing, err := readVideoAssetsTx(tx, ownerKind, videoID)
	if err != nil {
		return err
	}
	selected := make(map[string]struct{}, len(kinds)+2)
	for _, kind := range kinds {
		selected[kind] = struct{}{}
	}
	newIdentity := make(map[string]Asset, len(assets))
	for _, asset := range assets {
		if _, ok := selected[asset.AssetKind]; !ok {
			return fmt.Errorf("replacement asset kind %q is not selected", asset.AssetKind)
		}
		newIdentity[canonicalVideoAssetIdentity(asset)] = asset
	}

	oldStream, hadOldStream := primaryVideoStreamIdentity(existing)
	if expectedStreamRevision > 0 {
		var readyStreamRevision int64
		var ready bool
		for _, asset := range existing {
			if asset.AssetKind == "video_stream" && asset.MediaIndex == 0 && asset.State == AssetStateReady {
				readyStreamRevision, ready = asset.Revision, true
				break
			}
		}
		if !ready {
			return sql.ErrNoRows
		}
		if readyStreamRevision != expectedStreamRevision {
			return fmt.Errorf("preview input changed for %s", videoID)
		}
	}
	newStream, hasNewStream := primaryVideoStreamIdentity(assets)
	if _, replacesStream := selected["video_stream"]; replacesStream &&
		(hadOldStream != hasNewStream || hadOldStream && oldStream != newStream) {
		for _, kind := range []string{"preview_track_json", "preview_sprite"} {
			selected[kind] = struct{}{}
		}
	}

	retired := make(map[string]struct{})
	for _, old := range existing {
		if _, ok := selected[old.AssetKind]; !ok {
			continue
		}
		replacement, keep := newIdentity[canonicalVideoAssetIdentity(old)]
		if keep {
			if old.FilePath != "" && old.FilePath != replacement.FilePath {
				retired[old.FilePath] = struct{}{}
			}
			continue
		}
		if old.FilePath != "" {
			retired[old.FilePath] = struct{}{}
		}
		if _, err := tx.Exec(bind(`DELETE FROM assets WHERE id = ?`), old.ID); err != nil {
			return err
		}
	}
	for _, asset := range assets {
		if err := upsertAssetTx(tx, asset); err != nil {
			return err
		}
	}
	return queueRetiredFilesTx(tx, sortedSet(retired))
}

type videoStreamIdentity struct {
	FilePath    string
	SizeBytes   int64
	FileMtimeNs int64
}

func primaryVideoStreamIdentity(assets []Asset) (videoStreamIdentity, bool) {
	for _, asset := range assets {
		if asset.AssetKind == "video_stream" && asset.MediaIndex == 0 {
			return videoStreamIdentity{
				FilePath: asset.FilePath, SizeBytes: asset.SizeBytes, FileMtimeNs: asset.FileMtimeNs,
			}, true
		}
	}
	return videoStreamIdentity{}, false
}

func readVideoAssetsTx(tx *sql.Tx, ownerKind, videoID string) ([]Asset, error) {
	rows, err := tx.Query(bind(`SELECT `+assetProjectionSQL+assetJoinsSQL+`
		WHERE a.owner_kind = ? AND a.owner_id = ?
		ORDER BY a.id
	`), ownerKind, videoID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var assets []Asset
	for rows.Next() {
		asset, err := scanAsset(rows)
		if err != nil {
			return nil, err
		}
		assets = append(assets, asset)
	}
	return assets, rows.Err()
}

func canonicalVideoAssetIdentity(asset Asset) string {
	return fmt.Sprintf("%s:%d", asset.AssetKind, asset.MediaIndex)
}

func isCompletedVideoAssetKind(kind string) bool {
	for _, candidate := range completedVideoPrimaryAssetKinds {
		if kind == candidate {
			return true
		}
	}
	return false
}

// StoreVideoThumbnailAsset publishes one derived thumbnail for an existing
// video. The current thumbnail remains canonical until the replacement is
// validated and committed.
func (db *DB) StoreVideoThumbnailAsset(videoID string, asset Asset, nowMs int64) error {
	if asset.AssetKind != "" && asset.AssetKind != "post_thumbnail" {
		return fmt.Errorf("unexpected video thumbnail asset kind %q", asset.AssetKind)
	}
	if asset.MediaIndex != 0 {
		return fmt.Errorf("video thumbnail media index must be zero")
	}
	asset.AssetKind = "post_thumbnail"
	return db.storeVideoAssets(videoID, []string{"post_thumbnail"}, []Asset{asset}, 0, nowMs)
}

func upsertVideoMetadataTx(tx *sql.Tx, video CompletedVideo) error {
	if err := requireVideoOwnerKindTx(tx, video.VideoID, video.OwnerKind); err != nil {
		return err
	}
	// is_temp is not in the schema-maintained payload-trigger columns. Update it
	// first so an existing row's transition emits an explicit video head.
	tempChange, err := tx.Exec(bind(`
		UPDATE videos
		SET is_temp = ?
		WHERE video_id = ?
		  AND COALESCE(is_temp, 0) != ?
	`), boolToInt(video.IsTemp), video.VideoID, boolToInt(video.IsTemp))
	if err != nil {
		return err
	}
	tempChanged, err := tempChange.RowsAffected()
	if err != nil {
		return err
	}
	_, err = tx.Exec(bind(`
		INSERT INTO videos
			(video_id, channel_id, owner_kind, title, description, duration,
			 published_at, metadata_json, media_kind, slide_count, source_kind,
			 is_temp, downloaded_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, (EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::BIGINT)
		ON CONFLICT(video_id) DO UPDATE SET
			channel_id = CASE WHEN excluded.channel_id != '' THEN excluded.channel_id ELSE videos.channel_id END,
			owner_kind = excluded.owner_kind,
			title = CASE WHEN excluded.title != '' THEN excluded.title ELSE videos.title END,
			description = CASE WHEN excluded.description != '' THEN excluded.description ELSE videos.description END,
			duration = CASE WHEN excluded.duration > 0 THEN excluded.duration ELSE videos.duration END,
			published_at = CASE WHEN excluded.published_at > 0 THEN excluded.published_at ELSE videos.published_at END,
			metadata_json = CASE WHEN excluded.metadata_json != '' THEN excluded.metadata_json ELSE videos.metadata_json END,
			media_kind = CASE WHEN excluded.media_kind != '' THEN excluded.media_kind ELSE videos.media_kind END,
			slide_count = CASE
				WHEN excluded.slide_count > 0 THEN excluded.slide_count
				WHEN excluded.media_kind = 'slideshow' THEN videos.slide_count
				ELSE excluded.slide_count
			END,
			source_kind = CASE WHEN excluded.source_kind != '' THEN excluded.source_kind ELSE COALESCE(videos.source_kind, '') END,
			is_temp = excluded.is_temp,
			downloaded_at = excluded.downloaded_at
	`), video.VideoID, video.ChannelID, video.OwnerKind, video.Title, video.Description, video.Duration,
		video.PublishedAtMs, video.MetadataJSON, video.MediaKind, video.SlideCount,
		video.SourceKind, boolToInt(video.IsTemp))
	if err != nil {
		return err
	}
	platform, _ := videoPlatformForOwnerKind(video.OwnerKind)
	if platform == "youtube" {
		if err := syncYouTubeBroadcastStatusTx(tx, video.VideoID); err != nil {
			return err
		}
	}
	if platform == "instagram" || platform == "tiktok" {
		observedAt := time.Now().UnixMilli()
		for _, text := range []string{video.Title, video.Description} {
			for _, mention := range model.LinkableShortFormMentions(text) {
				if err := observeProfileTx(tx, profileObservation{
					channelID: platform + "_" + mention.Handle, platform: platform,
					handle: mention.Handle, observedAt: observedAt,
				}); err != nil {
					return err
				}
			}
		}
	}
	if tempChanged > 0 {
		return touchAndroidSyncHeadTx(tx, "video", video.VideoID)
	}
	return nil
}

func requireVideoOwnerKindTx(tx *sql.Tx, videoID, ownerKind string) error {
	var existing string
	err := tx.QueryRow(bind(`SELECT owner_kind FROM videos WHERE video_id = ?`), videoID).Scan(&existing)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if existing != ownerKind {
		return fmt.Errorf("video id %q is owned by %q, not %q", videoID, existing, ownerKind)
	}
	return nil
}

func readyVideoMediaExistsSQL(videoAlias string) string {
	return `EXISTS (
		SELECT 1
		FROM assets ready_video_media
		JOIN media_objects ready_video_object ON ready_video_object.object_id = ready_video_media.object_id
		WHERE ready_video_media.owner_kind = ` + videoAlias + `.owner_kind
		  AND ready_video_media.owner_id = ` + videoAlias + `.video_id
		  AND ready_video_media.asset_kind IN ('video_stream', 'post_media')
		  AND ready_video_object.published_revision > 0
		  AND ready_video_object.file_path != ''
	)`
}

// GetReadyVideoPrimaryAsset returns the preferred playable asset using the
// video's exact canonical owner identity.
func (db *DB) GetReadyVideoPrimaryAsset(videoID string) (*Asset, error) {
	row := db.conn.QueryRow(bind(`SELECT `+assetProjectionSQL+`
		FROM videos v
		JOIN assets a
		  ON a.owner_kind = v.owner_kind
		 AND a.owner_id = v.video_id
		JOIN media_objects current ON current.object_id = a.object_id
		JOIN media_objects desired ON desired.object_id = a.desired_object_id
		WHERE v.video_id = ?
		  AND a.asset_kind IN ('video_stream', 'post_media')
		  AND a.media_index = 0
		  AND current.published_revision > 0
		  AND current.file_path != ''
		ORDER BY CASE a.asset_kind
		           WHEN 'video_stream' THEN 1
		           WHEN 'post_media' THEN 2
		         END
		LIMIT 1
	`), videoID)
	asset, err := scanAsset(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &asset, nil
}

// StoreVideoPreviewAssets replaces the complete preview pair from exact paths.
func (db *DB) StoreVideoPreviewAssets(videoID string, inputRevision int64, trackPath, spritePath string, nowMs int64) error {
	if inputRevision <= 0 {
		return fmt.Errorf("preview input revision is invalid")
	}
	source := "revision:" + strconv.FormatInt(inputRevision, 10)
	assets := []Asset{
		{AssetKind: "preview_track_json", FilePath: trackPath, ContentType: "application/json", SourceURL: source},
		{AssetKind: "preview_sprite", FilePath: spritePath, ContentType: "image/jpeg", SourceURL: source},
	}
	return db.storeVideoAssets(videoID, []string{"preview_track_json", "preview_sprite"}, assets, inputRevision, nowMs)
}

func (db *DB) GetPendingVideoPreview(videoID string) (*VideoPreviewCandidate, error) {
	rows, err := db.listPendingVideoPreviews(strings.TrimSpace(videoID), 1)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

func (db *DB) ListPendingVideoPreviews(limit int) ([]VideoPreviewCandidate, error) {
	return db.listPendingVideoPreviews("", limit)
}

const pendingVideoPreviewFromSQL = `
	FROM videos v
	JOIN assets stream_asset
	  ON stream_asset.owner_kind = v.owner_kind
	 AND stream_asset.owner_id = v.video_id
	 AND stream_asset.asset_kind = 'video_stream'
	 AND stream_asset.media_index = 0
	 AND stream_asset.lifecycle_state = 'active'
	JOIN media_objects stream ON stream.object_id = stream_asset.object_id
	LEFT JOIN assets preview_track_asset
	  ON preview_track_asset.asset_kind = 'preview_track_json'
	 AND preview_track_asset.owner_kind = v.owner_kind
	 AND preview_track_asset.owner_id = v.video_id
	 AND preview_track_asset.media_index = 0
	LEFT JOIN media_objects preview_track ON preview_track.object_id = preview_track_asset.object_id
	LEFT JOIN assets preview_sprite_asset
	  ON preview_sprite_asset.asset_kind = 'preview_sprite'
	 AND preview_sprite_asset.owner_kind = v.owner_kind
	 AND preview_sprite_asset.owner_id = v.video_id
	 AND preview_sprite_asset.media_index = 0
	LEFT JOIN media_objects preview_sprite ON preview_sprite.object_id = preview_sprite_asset.object_id
	WHERE v.owner_kind = 'youtube_video'
	  AND stream.published_revision > 0
	  AND stream.file_path != ''
	  AND stream_asset.revision > 0
	  AND (LOWER(stream.file_path) ILIKE '%.mp4' COLLATE "C" ESCAPE ''
	    OR LOWER(stream.file_path) ILIKE '%.webm' COLLATE "C" ESCAPE ''
	    OR LOWER(stream.file_path) ILIKE '%.mkv' COLLATE "C" ESCAPE ''
	    OR LOWER(stream.file_path) ILIKE '%.mov' COLLATE "C" ESCAPE ''
	    OR LOWER(stream.file_path) ILIKE '%.m4v' COLLATE "C" ESCAPE '')
	  AND (COALESCE(preview_track_asset.lifecycle_state, '') != 'active'
	    OR COALESCE(preview_track.published_revision, 0) = 0
	    OR COALESCE(preview_track.file_path, '') = ''
	    OR COALESCE(preview_track.published_source_url, '') != 'revision:' || stream_asset.revision
	    OR COALESCE(preview_sprite_asset.lifecycle_state, '') != 'active'
	    OR COALESCE(preview_sprite.published_revision, 0) = 0
	    OR COALESCE(preview_sprite.file_path, '') = ''
	    OR COALESCE(preview_sprite.published_source_url, '') != 'revision:' || stream_asset.revision)`

func (db *DB) listPendingVideoPreviews(videoID string, limit int) ([]VideoPreviewCandidate, error) {
	if limit <= 0 {
		limit = 1
	}
	whereVideo := ""
	args := make([]any, 0, 2)
	if videoID != "" {
		whereVideo = " AND v.video_id = ?"
		args = append(args, videoID)
	}
	args = append(args, limit)
	rows, err := db.reader().Query(`
		SELECT v.video_id, v.owner_kind, stream.file_path, stream_asset.revision,
		       COALESCE(v.duration, 0), v.downloaded_at
		`+pendingVideoPreviewFromSQL+whereVideo+`
		ORDER BY v.downloaded_at DESC, v.published_at DESC, v.video_id
		LIMIT ?
	`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	candidates := make([]VideoPreviewCandidate, 0, limit)
	for rows.Next() {
		var candidate VideoPreviewCandidate
		if err := rows.Scan(
			&candidate.VideoID, &candidate.OwnerKind, &candidate.FilePath,
			&candidate.InputRevision, &candidate.Duration, &candidate.DownloadedAt,
		); err != nil {
			return nil, err
		}
		candidates = append(candidates, candidate)
	}
	return candidates, rows.Err()
}

func (db *DB) CountPendingVideoPreviews() (int, error) {
	var count int
	err := db.reader().QueryRow(`SELECT COUNT(*) ` + pendingVideoPreviewFromSQL).Scan(&count)
	return count, err
}

// StoreVideoSubtitleAssets validates and replaces the complete subtitle set
// supplied by a producer. The caller supplies exact logical storage keys and
// optional language metadata; this method performs no sibling discovery.
func (db *DB) StoreVideoSubtitleAssets(videoID string, assets []Asset, nowMs int64) error {
	assets = append([]Asset(nil), assets...)
	seen := make(map[int]struct{}, len(assets))
	for _, asset := range assets {
		if asset.AssetKind != "" && asset.AssetKind != "subtitle" {
			return fmt.Errorf("unexpected subtitle asset kind %q", asset.AssetKind)
		}
		if asset.MediaIndex < 0 {
			return fmt.Errorf("negative subtitle media index")
		}
		if _, ok := seen[asset.MediaIndex]; ok {
			return fmt.Errorf("duplicate subtitle media index %d", asset.MediaIndex)
		}
		seen[asset.MediaIndex] = struct{}{}
	}
	for i := range assets {
		assets[i].AssetKind = "subtitle"
		if assets[i].ContentType == "" {
			assets[i].ContentType = "text/vtt"
		}
	}
	return db.storeVideoAssets(videoID, []string{"subtitle"}, assets, 0, nowMs)
}

func (db *DB) storeVideoAssets(videoID string, kinds []string, assets []Asset, expectedStreamRevision int64, nowMs int64) error {
	videoID = strings.TrimSpace(videoID)
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	var ownerKind string
	if err := db.conn.QueryRow(bind(`SELECT owner_kind FROM videos WHERE video_id = ?`), videoID).Scan(&ownerKind); err != nil {
		return err
	}
	platform, ok := videoPlatformForOwnerKind(ownerKind)
	if !ok || ownerKind == "tweet" {
		return fmt.Errorf("video %s has invalid non-X owner kind %q", videoID, ownerKind)
	}
	prepared := make([]Asset, 0, len(assets))
	for i, asset := range assets {
		asset.OwnerKind = ownerKind
		asset.OwnerID = videoID
		asset.AssetID = BuildAssetID(platform, ownerKind, videoID, asset.AssetKind, asset.MediaIndex)
		asset.RequiredReason = "retention"
		asset.State = AssetStateReady
		ready, err := db.prepareReadyAssetMetadata(asset, nowMs)
		if err != nil {
			return fmt.Errorf("prepare %s asset %d: %w", videoID, i, err)
		}
		ready = normalizeAsset(ready, nowMs)
		prepared = append(prepared, ready)
	}
	return db.WithWrite(func(tx *sql.Tx) error {
		return replaceVideoAssetsTx(tx, ownerKind, videoID, kinds, prepared, expectedStreamRevision)
	})
}

// DeleteVideoWithFile deletes a video and its canonical non-X asset rows, and
// queues exactly the files those rows owned.
func (db *DB) DeleteVideoWithFile(videoID string) error {
	videoID = strings.TrimSpace(videoID)
	if videoID == "" {
		return fmt.Errorf("video id is empty")
	}
	owners, err := json.Marshal([]string{videoID})
	if err != nil {
		return err
	}
	return db.WithWrite(func(tx *sql.Tx) error {
		var ownerKind string
		if err := tx.QueryRow(bind(`SELECT owner_kind FROM videos WHERE video_id = ?`), videoID).Scan(&ownerKind); err != nil {
			if err == sql.ErrNoRows {
				return fmt.Errorf("video not found: %s", videoID)
			}
			return err
		}
		if _, ok := videoPlatformForOwnerKind(ownerKind); !ok || ownerKind == "tweet" {
			return fmt.Errorf("video not found: %s", videoID)
		}
		q := dbquery.New(tx)
		if err := q.QueueUnfollowVideoFiles(context.Background(), owners); err != nil {
			return err
		}
		if err := q.DeleteUnfollowVideoAssets(context.Background(), owners); err != nil {
			return err
		}
		_, err := tx.Exec(bind(`DELETE FROM videos WHERE video_id = ?`), videoID)
		return err
	})
}

func sortedSet(values map[string]struct{}) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
