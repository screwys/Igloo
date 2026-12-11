package web

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/screwys/igloo/internal/db"
	"github.com/screwys/igloo/internal/model"
)

type androidSyncRetweetSourcesPayload struct {
	Rows []androidSyncRetweetSource `json:"rows"`
}

const (
	androidSyncFeedRankSnapshotOwnerKind = "feed_rank_snapshot"
	androidSyncFeedRankSnapshotOwnerID   = "main"
)

type androidSyncFeedRankSnapshotRow struct {
	TweetID      string `json:"tweet_id"`
	RankPosition int    `json:"rank_position"`
}

type androidSyncFeedRankSnapshotPayload struct {
	SnapshotAt int64                            `json:"snapshot_at"`
	Digest     string                           `json:"digest"`
	Rows       []androidSyncFeedRankSnapshotRow `json:"rows"`
}

type androidSyncMaterializationPlan struct {
	Desired                    db.AndroidSyncDesiredSets
	RequestedMediaVideos       map[string]struct{}
	AllRequestedVideosAreMedia bool
	RetweetHashes              map[string]struct{}
}

func newAndroidSyncMaterializationPlan(desired *db.AndroidSyncDesiredSets) *androidSyncMaterializationPlan {
	plan := &androidSyncMaterializationPlan{
		Desired:       emptyAndroidSyncDesiredSets(),
		RetweetHashes: make(map[string]struct{}),
	}
	if desired == nil {
		plan.AllRequestedVideosAreMedia = true
	} else {
		plan.RequestedMediaVideos = desired.MediaVideos
	}
	return plan
}

func (s *Server) buildAndroidSyncBootstrapSelection(
	database *db.DB,
	retention db.AndroidRetentionSettings,
	nowMs int64,
	version int,
) ([]model.AndroidSyncHead, db.AndroidSyncDesiredSets, error) {
	sets, err := database.ListAndroidSyncDesiredSetsForMode(retention, nowMs, androidSyncSelectionModeForVersion(version))
	if err != nil {
		return nil, db.AndroidSyncDesiredSets{}, err
	}
	retweetHashes, err := database.ListAndroidSyncRetweetSourceHashesForFeedIDs(sets.SortedTweets())
	if err != nil {
		return nil, db.AndroidSyncDesiredSets{}, err
	}
	assets, _, err := s.buildAndroidSyncAssets(database, sets)
	if err != nil {
		return nil, db.AndroidSyncDesiredSets{}, err
	}

	heads := make([]model.AndroidSyncHead, 0,
		len(sets.Tweets)+len(sets.Videos)+len(sets.Channels)+len(retweetHashes)+len(assets),
	)
	seen := make(map[string]struct{}, cap(heads))
	appendOwner := func(kind, id string) {
		kind = strings.TrimSpace(kind)
		id = strings.TrimSpace(id)
		if kind == "" || id == "" {
			return
		}
		key := kind + "\x00" + id
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		heads = append(heads, model.AndroidSyncHead{OwnerKind: kind, OwnerID: id})
	}
	appendOwners := func(kind string, ids []string) {
		for _, id := range ids {
			appendOwner(kind, id)
		}
	}

	// User state arrives first so protection and interaction state is present
	// before the larger content and asset mirror is filled.
	stateKeys, err := database.ListAndroidSyncStateKeys()
	if err != nil {
		return nil, db.AndroidSyncDesiredSets{}, err
	}
	for _, key := range stateKeys {
		if key.OwnerKind == "feed_seen" {
			if _, selected := sets.Tweets[key.OwnerID]; !selected {
				continue
			}
		}
		if key.OwnerKind == "moment_view" {
			if _, selected := sets.Videos[key.OwnerID]; !selected {
				continue
			}
		}
		appendOwner(key.OwnerKind, key.OwnerID)
	}

	appendOwners("feed", sets.SortedTweets())
	appendOwners("video", sets.SortedVideos())
	appendOwners("retweet_sources", retweetHashes)

	_, ranks, err := database.ListAndroidSyncFeedRankRows(sets.SortedTweets(), androidSyncFeedRankMaxRows)
	if err != nil {
		return nil, db.AndroidSyncDesiredSets{}, err
	}
	rankIDs := make([]string, 0, len(ranks))
	for _, rank := range ranks {
		rankIDs = append(rankIDs, rank.TweetID)
	}
	if version >= androidSyncFeedRankSnapshotModelVersion {
		sets.FeedRanks = stringSet(rankIDs)
		appendOwner(androidSyncFeedRankSnapshotOwnerKind, androidSyncFeedRankSnapshotOwnerID)
	} else {
		appendOwners("feed_rank", sortedNonEmpty(rankIDs))
	}
	appendOwners("channel", sets.SortedChannels())

	for _, key := range androidSyncRelevantSettingKeys() {
		row, err := database.GetAndroidSyncSetting(key)
		if err != nil {
			return nil, db.AndroidSyncDesiredSets{}, err
		}
		if row != nil {
			appendOwner("setting", key)
		}
	}
	for _, asset := range assets {
		appendOwner("asset", asset.AssetID)
	}
	return heads, sets, nil
}

func (s *Server) buildAndroidSyncBootstrapHeads(database *db.DB, retention db.AndroidRetentionSettings, nowMs int64) ([]model.AndroidSyncHead, error) {
	heads, _, err := s.buildAndroidSyncBootstrapSelection(database, retention, nowMs, androidSyncModelVersion)
	return heads, err
}

func (s *Server) buildAndroidSyncV3Selection(
	database *db.DB,
	retention db.AndroidRetentionSettings,
	nowMs int64,
	version int,
) (db.AndroidSyncDesiredSets, error) {
	sets, err := database.ListAndroidSyncDesiredSetsForMode(retention, nowMs, androidSyncSelectionModeForVersion(version))
	if err != nil {
		return db.AndroidSyncDesiredSets{}, err
	}
	_, ranks, err := database.ListAndroidSyncFeedRankRows(
		sets.SortedTweets(),
		androidSyncFeedRankMaxRows,
	)
	if err != nil {
		return db.AndroidSyncDesiredSets{}, err
	}
	rankIDs := make([]string, 0, len(ranks))
	for _, rank := range ranks {
		rankIDs = append(rankIDs, rank.TweetID)
	}
	sets.FeedRanks = stringSet(rankIDs)
	return sets, nil
}

func (s *Server) buildAndroidSyncChangeSelection(
	database *db.DB,
	retention db.AndroidRetentionSettings,
	nowMs int64,
	heads []model.AndroidSyncHead,
	version int,
) (db.AndroidSyncDesiredSets, error) {
	mode := androidSyncSelectionModeForVersion(version)
	byKind := make(map[string][]string)
	for _, head := range heads {
		byKind[head.OwnerKind] = append(byKind[head.OwnerKind], head.OwnerID)
	}
	if err := s.addAndroidSyncDependentVideoOwners(database, byKind); err != nil {
		return db.AndroidSyncDesiredSets{}, err
	}
	feedIDs := append(sortedNonEmpty(byKind["feed"]), byKind["feed_seen"]...)
	feedIDs = sortedNonEmpty(feedIDs)
	if len(feedIDs) > 0 {
		hydrated, err := database.ListAndroidSyncFeedHydrationIDs(feedIDs)
		if err != nil {
			return db.AndroidSyncDesiredSets{}, err
		}
		feedIDs = hydrated
	}
	videoIDs := append(sortedNonEmpty(byKind["video"]), byKind["moment_view"]...)
	videoIDs = sortedNonEmpty(videoIDs)
	selection, err := database.ListAndroidSyncDesiredContentAmongForMode(
		retention, nowMs, feedIDs, videoIDs, mode,
	)
	if err != nil {
		return db.AndroidSyncDesiredSets{}, err
	}
	if version >= androidSyncFeedRankSnapshotModelVersion && len(byKind[androidSyncFeedRankSnapshotOwnerKind]) > 0 {
		fullSelection, fullErr := database.ListAndroidSyncDesiredContentForMode(
			retention,
			nowMs,
			mode,
		)
		if fullErr != nil {
			return db.AndroidSyncDesiredSets{}, fullErr
		}
		_, ranks, rankErr := database.ListAndroidSyncFeedRankRows(
			fullSelection.SortedTweets(),
			androidSyncFeedRankMaxRows,
		)
		if rankErr != nil {
			return db.AndroidSyncDesiredSets{}, rankErr
		}
		rankIDs := make([]string, 0, len(ranks))
		for _, rank := range ranks {
			rankIDs = append(rankIDs, rank.TweetID)
		}
		selection.FeedRanks = stringSet(rankIDs)
	} else {
		selection.FeedRanks, err = database.ListAndroidSyncDesiredFeedRanksAmong(
			retention.FeedDays, nowMs, byKind["feed_rank"], androidSyncFeedRankMaxRows,
		)
	}
	if err != nil {
		return db.AndroidSyncDesiredSets{}, err
	}
	return selection, nil
}

func (s *Server) materializeAndroidSyncHeads(database *db.DB, heads []model.AndroidSyncHead, desired *db.AndroidSyncDesiredSets) ([]model.AndroidSyncChange, error) {
	return s.materializeAndroidSyncHeadsForVersion(
		database,
		heads,
		desired,
		androidSyncPreviousModelVersion,
	)
}

func (s *Server) materializeAndroidSyncHeadsForVersion(
	database *db.DB,
	heads []model.AndroidSyncHead,
	desired *db.AndroidSyncDesiredSets,
	version int,
) ([]model.AndroidSyncChange, error) {
	byKind := make(map[string][]string)
	for _, head := range heads {
		byKind[head.OwnerKind] = append(byKind[head.OwnerKind], head.OwnerID)
	}
	if err := s.addAndroidSyncDependentVideoOwners(database, byKind); err != nil {
		return nil, err
	}
	plan := newAndroidSyncMaterializationPlan(desired)

	retweetHeadHashes := sortedNonEmpty(byKind["retweet_sources"])

	changes := make([]model.AndroidSyncChange, 0)
	if desired != nil {
		feedRoots := sortedNonEmpty(byKind["feed"])
		if len(feedRoots) > 0 {
			expanded, err := database.ListAndroidSyncFeedHydrationIDs(feedRoots)
			if err != nil {
				return nil, err
			}
			byKind["feed"] = append(feedRoots, expanded...)
		}
		filterContent := func(kind string, selected map[string]struct{}) {
			kept := make([]string, 0, len(byKind[kind]))
			for _, id := range sortedNonEmpty(byKind[kind]) {
				if _, ok := selected[id]; ok {
					kept = append(kept, id)
				} else {
					changes = append(changes, androidSyncDeleteChange(kind, id))
				}
			}
			byKind[kind] = kept
		}
		filterContent("feed", desired.Tweets)
		filterContent("video", desired.Videos)
		filterContent("feed_seen", desired.Tweets)
		filterContent("moment_view", desired.Videos)
		if len(byKind["feed_rank"]) > 0 {
			selectedRanks := desired.FeedRanks
			if selectedRanks == nil {
				_, ranks, err := database.ListAndroidSyncFeedRankRows(
					desired.SortedTweets(), androidSyncFeedRankMaxRows,
				)
				if err != nil {
					return nil, err
				}
				selectedRanks = make(map[string]struct{}, len(ranks))
				for _, rank := range ranks {
					selectedRanks[rank.TweetID] = struct{}{}
				}
			}
			filterContent("feed_rank", selectedRanks)
		}
	}
	appendChanges := func(rows []model.AndroidSyncChange, err error) error {
		if err != nil {
			return err
		}
		changes = append(changes, rows...)
		return nil
	}
	if err := appendChanges(s.androidSyncFeedChanges(database, plan, byKind["feed"])); err != nil {
		return nil, err
	}
	if err := appendChanges(s.androidSyncVideoChanges(database, plan, byKind["video"])); err != nil {
		return nil, err
	}

	stateWanted := make(map[string]map[string]struct{})
	for _, kind := range androidSyncStateOwnerKinds() {
		if len(byKind[kind]) > 0 {
			stateWanted[kind] = stringSet(byKind[kind])
		}
	}
	if err := appendChanges(s.androidSyncStateChanges(database, plan, stateWanted)); err != nil {
		return nil, err
	}
	for _, hash := range retweetHeadHashes {
		plan.RetweetHashes[hash] = struct{}{}
	}
	if err := appendChanges(s.androidSyncRetweetSourceChanges(database, plan)); err != nil {
		return nil, err
	}
	if version >= androidSyncFeedRankSnapshotModelVersion && len(byKind[androidSyncFeedRankSnapshotOwnerKind]) > 0 {
		if err := appendChanges(s.androidSyncFeedRankSnapshotChange(database, desired)); err != nil {
			return nil, err
		}
	} else if err := appendChanges(s.androidSyncFeedRankChanges(database, byKind["feed_rank"])); err != nil {
		return nil, err
	}
	if err := appendChanges(s.androidSyncSettingChanges(database, byKind["setting"])); err != nil {
		return nil, err
	}
	if err := appendChanges(s.androidSyncChannelChanges(database, plan, byKind["channel"])); err != nil {
		return nil, err
	}
	var assetSelection *db.AndroidSyncDesiredSets
	if version >= androidSyncFeedRankSnapshotModelVersion {
		assetSelection = &plan.Desired
	}
	if err := appendChanges(s.androidSyncAssetChanges(database, byKind["asset"], assetSelection)); err != nil {
		return nil, err
	}
	assets, _, err := s.buildAndroidSyncAssets(database, plan.Desired)
	if err != nil {
		return nil, err
	}
	if err := appendChanges(marshalAndroidSyncAssetPayloads(assets)); err != nil {
		return nil, err
	}
	return dedupeAndroidSyncChanges(changes), nil
}

// materializeAndroidSyncBootstrapHeads materializes only the owners named by
// the frozen bootstrap inventory. Incremental pages use materializeAndroidSyncHeads
// because a changed owner still needs its current dependency closure.
func (s *Server) materializeAndroidSyncBootstrapHeads(
	database *db.DB,
	heads []model.AndroidSyncHead,
	desired *db.AndroidSyncDesiredSets,
	version int,
) ([]model.AndroidSyncChange, error) {
	byKind := make(map[string][]string)
	expected := make(map[string]struct{}, len(heads))
	for _, head := range heads {
		key := head.OwnerKind + "\x00" + head.OwnerID
		if _, exists := expected[key]; exists {
			return nil, fmt.Errorf("bootstrap inventory contains duplicate owners")
		}
		expected[key] = struct{}{}
		byKind[head.OwnerKind] = append(byKind[head.OwnerKind], head.OwnerID)
	}

	changes := make([]model.AndroidSyncChange, 0, len(heads))
	appendChanges := func(rows []model.AndroidSyncChange, err error) error {
		if err != nil {
			return err
		}
		changes = append(changes, rows...)
		return nil
	}

	if err := appendChanges(s.androidSyncFeedChanges(
		database,
		newAndroidSyncMaterializationPlan(desired),
		byKind["feed"],
	)); err != nil {
		return nil, err
	}
	if err := appendChanges(s.androidSyncVideoChanges(
		database,
		newAndroidSyncMaterializationPlan(desired),
		byKind["video"],
	)); err != nil {
		return nil, err
	}
	stateWanted := make(map[string]map[string]struct{})
	for _, kind := range androidSyncStateOwnerKinds() {
		if len(byKind[kind]) > 0 {
			stateWanted[kind] = stringSet(byKind[kind])
		}
	}
	if err := appendChanges(s.androidSyncStateChanges(
		database,
		newAndroidSyncMaterializationPlan(nil),
		stateWanted,
	)); err != nil {
		return nil, err
	}

	retweetPlan := newAndroidSyncMaterializationPlan(nil)
	for _, hash := range sortedNonEmpty(byKind["retweet_sources"]) {
		retweetPlan.RetweetHashes[hash] = struct{}{}
	}
	if err := appendChanges(s.androidSyncRetweetSourceChanges(database, retweetPlan)); err != nil {
		return nil, err
	}
	if version >= androidSyncFeedRankSnapshotModelVersion && len(byKind[androidSyncFeedRankSnapshotOwnerKind]) > 0 {
		if err := appendChanges(s.androidSyncFeedRankSnapshotChange(database, desired)); err != nil {
			return nil, err
		}
	} else if err := appendChanges(s.androidSyncFeedRankChanges(database, byKind["feed_rank"])); err != nil {
		return nil, err
	}
	if err := appendChanges(s.androidSyncSettingChanges(database, byKind["setting"])); err != nil {
		return nil, err
	}
	if err := appendChanges(s.androidSyncChannelChanges(
		database,
		newAndroidSyncMaterializationPlan(nil),
		byKind["channel"],
	)); err != nil {
		return nil, err
	}
	var assetSelection *db.AndroidSyncDesiredSets
	if version >= androidSyncFeedRankSnapshotModelVersion {
		assetSelection = desired
	}
	if err := appendChanges(s.androidSyncAssetChanges(database, byKind["asset"], assetSelection)); err != nil {
		return nil, err
	}
	for _, change := range changes {
		key := change.OwnerKind + "\x00" + change.OwnerID
		if _, ok := expected[key]; !ok {
			return nil, fmt.Errorf(
				"bootstrap materialized owner outside its frozen inventory: %s/%s",
				change.OwnerKind,
				change.OwnerID,
			)
		}
		delete(expected, key)
	}
	if len(expected) != 0 {
		return nil, fmt.Errorf("bootstrap did not materialize %d frozen owners", len(expected))
	}
	return changes, nil
}

func (s *Server) addAndroidSyncDependentVideoOwners(database *db.DB, byKind map[string][]string) error {
	assetVideoIDs, err := database.ListAndroidSyncVideoIDsForAssetIDs(byKind["asset"])
	if err != nil {
		return err
	}
	byKind["video"] = append(byKind["video"], assetVideoIDs...)
	return nil
}

func (s *Server) androidSyncFeedChanges(database *db.DB, plan *androidSyncMaterializationPlan, requested []string) ([]model.AndroidSyncChange, error) {
	requested = sortedNonEmpty(requested)
	if len(requested) == 0 {
		return nil, nil
	}
	ids := requested
	projection, err := database.ListAndroidSyncFeedProjection(ids)
	if err != nil {
		return nil, err
	}
	recency, err := database.ListAndroidSyncFeedEffectiveRecency(ids)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		plan.Desired.Tweets[id] = struct{}{}
		plan.Desired.TweetAssetOwners[id] = struct{}{}
		row, ok := projection.Rows[id]
		if !ok {
			continue
		}
		if quoteID := strings.TrimSpace(row.Item.QuoteTweetID); quoteID != "" {
			plan.Desired.TweetAssetOwners[quoteID] = struct{}{}
		}
		retweets := projection.RetweetSources[row.Item.ContentHash]
		addAndroidSyncFeedChannelRefs(plan.Desired.Channels, row.Item, retweets)
		if row.Item.ContentHash != "" {
			plan.RetweetHashes[row.Item.ContentHash] = struct{}{}
		}
	}

	emitted := make(map[string]struct{}, len(ids))
	changes := make([]model.AndroidSyncChange, 0, len(ids))
	for _, id := range ids {
		row, ok := projection.Rows[id]
		if !ok {
			continue
		}
		item := androidSyncFeedItemFromModel(row.Item)
		item.Profiles = row.Profiles
		change, err := marshalAndroidSyncChange("feed", id, "feed", recency[id], androidSyncFeedPayload{Item: item})
		if err != nil {
			return nil, err
		}
		changes = append(changes, change)
		emitted[id] = struct{}{}
	}
	for _, id := range requested {
		if _, ok := emitted[id]; !ok {
			changes = append(changes, androidSyncDeleteChange("feed", id))
		}
	}
	return changes, nil
}

func (s *Server) androidSyncVideoChanges(database *db.DB, plan *androidSyncMaterializationPlan, requested []string) ([]model.AndroidSyncChange, error) {
	requested = sortedNonEmpty(requested)
	if len(requested) == 0 {
		return nil, nil
	}
	projections, err := database.ListAndroidSyncVideoProjections(requested, youtubeCommentsCap)
	if err != nil {
		return nil, err
	}
	emitted := make(map[string]struct{}, len(projections))
	changes := make([]model.AndroidSyncChange, 0, len(projections))
	for _, projection := range projections {
		video := projection.Video
		plan.Desired.Videos[video.VideoID] = struct{}{}
		if plan.AllRequestedVideosAreMedia {
			plan.Desired.MediaVideos[video.VideoID] = struct{}{}
		} else if _, ok := plan.RequestedMediaVideos[video.VideoID]; ok {
			plan.Desired.MediaVideos[video.VideoID] = struct{}{}
		}
		if video.ChannelID != "" {
			plan.Desired.Channels[video.ChannelID] = struct{}{}
		}
		comments := make([]androidSyncComment, 0, len(projection.Comments))
		for _, comment := range projection.Comments {
			comments = append(comments, androidSyncCommentFromModel(comment))
		}
		segments := projection.SponsorBlockSegments
		if segments == nil {
			segments = []db.SponsorBlockSegment{}
		}
		reposts := make([]androidSyncVideoRepostSource, 0, len(projection.RepostSources))
		for _, source := range projection.RepostSources {
			reposts = append(reposts, androidSyncVideoRepostSource{
				ReposterChannelID: source.ReposterChannelID,
				RepostedAtMs:      source.RepostedAtMs,
				FirstSeenAtMs:     source.FirstSeenAtMs,
				UpdatedAtMs:       source.UpdatedAtMs,
			})
			if source.ReposterChannelID != "" {
				plan.Desired.Channels[source.ReposterChannelID] = struct{}{}
			}
		}
		var checked *androidSyncSponsorBlockCheck
		if projection.SponsorBlockChecked != nil {
			checked = &androidSyncSponsorBlockCheck{
				CheckedAtMs:     projection.SponsorBlockChecked.CheckedAtMs,
				VideoAgeAtCheck: projection.SponsorBlockChecked.VideoAgeAtCheck,
			}
		}
		payload := androidSyncVideoPayload{
			Item:                 androidSyncVideoItemFromProjection(projection),
			Comments:             comments,
			SponsorBlockSegments: segments,
			SponsorBlockChecked:  checked,
			RepostSources:        reposts,
		}
		change, err := marshalAndroidSyncChange(
			"video", video.VideoID, androidSyncVideoRetentionBucket(video),
			androidSyncVideoEffectiveRecency(projection), payload,
		)
		if err != nil {
			return nil, err
		}
		changes = append(changes, change)
		emitted[video.VideoID] = struct{}{}
	}
	for _, id := range requested {
		if _, ok := emitted[id]; !ok {
			changes = append(changes, androidSyncDeleteChange("video", id))
		}
	}
	return changes, nil
}

func (s *Server) androidSyncStateChanges(database *db.DB, plan *androidSyncMaterializationPlan, wanted map[string]map[string]struct{}) ([]model.AndroidSyncChange, error) {
	keys := make([]db.AndroidSyncStateKey, 0)
	for _, kind := range androidSyncStateOwnerKinds() {
		for _, id := range sortedMapKeys(wanted[kind]) {
			if !androidSyncStateOwnerSharedWithAndroid(kind, id) {
				continue
			}
			keys = append(keys, db.AndroidSyncStateKey{OwnerKind: kind, OwnerID: id})
		}
	}
	rows, err := database.ListAndroidSyncStateProjections(keys)
	if err != nil {
		return nil, err
	}
	rowByKey := make(map[string]db.AndroidSyncStateProjection, len(rows))
	for _, row := range rows {
		rowByKey[row.OwnerKind+"\x00"+row.OwnerID] = row
		if row.ChannelID != "" {
			plan.Desired.Channels[row.ChannelID] = struct{}{}
		}
	}
	changes := make([]model.AndroidSyncChange, 0)
	for _, kind := range androidSyncStateOwnerKinds() {
		for _, id := range sortedMapKeys(wanted[kind]) {
			if !androidSyncStateOwnerSharedWithAndroid(kind, id) {
				continue
			}
			row, ok := rowByKey[kind+"\x00"+id]
			if !ok {
				changes = append(changes, androidSyncDeleteChange(kind, id))
				continue
			}
			change, err := marshalAndroidSyncChange(row.OwnerKind, row.OwnerID, "", 0, row.Payload)
			if err != nil {
				return nil, err
			}
			changes = append(changes, change)
		}
	}
	return changes, nil
}

func (s *Server) androidSyncRetweetSourceChanges(database *db.DB, plan *androidSyncMaterializationPlan) ([]model.AndroidSyncChange, error) {
	hashes := sortedMapKeys(plan.RetweetHashes)
	if len(hashes) == 0 {
		return nil, nil
	}
	rows, err := database.GetRetweetSourceRows(hashes)
	if err != nil {
		return nil, err
	}
	changes := make([]model.AndroidSyncChange, 0, len(hashes))
	for _, hash := range hashes {
		group := androidSyncRetweetSources(rows[hash])
		if len(group) == 0 {
			changes = append(changes, androidSyncDeleteChange("retweet_sources", hash))
			continue
		}
		change, err := marshalAndroidSyncChange(
			"retweet_sources", hash, "", 0,
			androidSyncRetweetSourcesPayload{Rows: group},
		)
		if err != nil {
			return nil, err
		}
		changes = append(changes, change)
		for _, row := range rows[hash] {
			if row.RetweeterChannelID != "" {
				plan.Desired.Channels[row.RetweeterChannelID] = struct{}{}
			}
		}
	}
	return changes, nil
}

func (s *Server) androidSyncChannelChanges(database *db.DB, plan *androidSyncMaterializationPlan, requested []string) ([]model.AndroidSyncChange, error) {
	for _, id := range sortedNonEmpty(requested) {
		plan.Desired.Channels[id] = struct{}{}
	}
	ids := plan.Desired.SortedChannels()
	if len(ids) == 0 {
		return nil, nil
	}
	projections, err := database.ListAndroidSyncChannelProjections(ids)
	if err != nil {
		return nil, err
	}
	payloads := make(map[string]androidSyncChannelPayload, len(projections))
	for _, projection := range projections {
		payloads[projection.ChannelID] = androidSyncChannelPayloadFromProjection(projection)
	}
	changes := make([]model.AndroidSyncChange, 0, len(ids))
	for _, id := range ids {
		payload, ok := payloads[id]
		if !ok {
			changes = append(changes, androidSyncDeleteChange("channel", id))
			continue
		}
		change, err := marshalAndroidSyncChange("channel", id, "", 0, payload)
		if err != nil {
			return nil, err
		}
		changes = append(changes, change)
	}
	return changes, nil
}

func (s *Server) androidSyncFeedRankChanges(database *db.DB, ids []string) ([]model.AndroidSyncChange, error) {
	ids = sortedNonEmpty(ids)
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := database.ListAndroidSyncFeedRankProjections(ids)
	if err != nil {
		return nil, err
	}
	changes := make([]model.AndroidSyncChange, 0, len(ids))
	for _, id := range ids {
		row, ok := rows[id]
		if !ok {
			changes = append(changes, androidSyncDeleteChange("feed_rank", id))
			continue
		}
		change, err := marshalAndroidSyncChange("feed_rank", id, "", 0, row)
		if err != nil {
			return nil, err
		}
		changes = append(changes, change)
	}
	return changes, nil
}

func (s *Server) androidSyncFeedRankSnapshotChange(
	database *db.DB,
	desired *db.AndroidSyncDesiredSets,
) ([]model.AndroidSyncChange, error) {
	var tweetIDs []string
	if desired != nil {
		tweetIDs = sortedMapKeys(desired.FeedRanks)
	}
	snapshotAt, ranks, err := database.ListAndroidSyncFeedRankRows(
		tweetIDs,
		androidSyncFeedRankMaxRows,
	)
	if err != nil {
		return nil, err
	}
	if snapshotAt == 0 {
		return []model.AndroidSyncChange{
			androidSyncDeleteChange(
				androidSyncFeedRankSnapshotOwnerKind,
				androidSyncFeedRankSnapshotOwnerID,
			),
		}, nil
	}
	rows := make([]androidSyncFeedRankSnapshotRow, 0, len(ranks))
	for _, rank := range ranks {
		rows = append(rows, androidSyncFeedRankSnapshotRow{
			TweetID:      rank.TweetID,
			RankPosition: rank.RankPosition,
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].RankPosition != rows[j].RankPosition {
			return rows[i].RankPosition < rows[j].RankPosition
		}
		return rows[i].TweetID < rows[j].TweetID
	})
	change, err := marshalAndroidSyncChange(
		androidSyncFeedRankSnapshotOwnerKind,
		androidSyncFeedRankSnapshotOwnerID,
		"feed",
		snapshotAt,
		androidSyncFeedRankSnapshotPayload{
			SnapshotAt: snapshotAt,
			Digest:     androidSyncFeedRankSnapshotDigest(rows),
			Rows:       rows,
		},
	)
	if err != nil {
		return nil, err
	}
	return []model.AndroidSyncChange{change}, nil
}

func androidSyncFeedRankSnapshotDigest(rows []androidSyncFeedRankSnapshotRow) string {
	hash := sha256.New()
	for _, row := range rows {
		_, _ = hash.Write([]byte(row.TweetID))
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write([]byte(strconv.Itoa(row.RankPosition)))
		_, _ = hash.Write([]byte{'\n'})
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func (s *Server) androidSyncAssetChanges(
	database *db.DB,
	ids []string,
	desired *db.AndroidSyncDesiredSets,
) ([]model.AndroidSyncChange, error) {
	ids = sortedNonEmpty(ids)
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := database.ListAndroidSyncAssetsByIDs(ids)
	if err != nil {
		return nil, err
	}
	changes := make([]model.AndroidSyncChange, 0, len(ids))
	for _, id := range ids {
		row, ok := rows[id]
		if !ok || row.State == db.AssetStatePruned {
			changes = append(changes, androidSyncDeleteChange("asset", id))
			continue
		}
		asset := s.androidSyncAssetFromInventory(row)
		if desired != nil {
			asset.TransferRequired = androidSyncInventoryAssetTransferRequired(row, *desired)
		}
		change, err := marshalAndroidSyncChange("asset", id, "", 0, asset)
		if err != nil {
			return nil, err
		}
		changes = append(changes, change)
	}
	return changes, nil
}

func (s *Server) androidSyncSettingChanges(database *db.DB, keys []string) ([]model.AndroidSyncChange, error) {
	keys = sortedNonEmpty(keys)
	changes := make([]model.AndroidSyncChange, 0, len(keys))
	for _, key := range keys {
		row, err := database.GetAndroidSyncSetting(key)
		if err != nil {
			return nil, err
		}
		if row == nil {
			changes = append(changes, androidSyncDeleteChange("setting", key))
			continue
		}
		change, err := marshalAndroidSyncChange("setting", key, "", 0, row)
		if err != nil {
			return nil, err
		}
		changes = append(changes, change)
	}
	return changes, nil
}

func emptyAndroidSyncDesiredSets() db.AndroidSyncDesiredSets {
	return db.AndroidSyncDesiredSets{
		Tweets: map[string]struct{}{}, TweetAssetOwners: map[string]struct{}{},
		Videos: map[string]struct{}{}, MediaVideos: map[string]struct{}{}, Channels: map[string]struct{}{},
	}
}

func addAndroidSyncFeedChannelRefs(into map[string]struct{}, item model.FeedItem, retweets []db.RetweetSourceRow) {
	refs := []string{item.SourceChannelID, item.ChannelID, item.QuoteChannelID, item.ReplyChannelID, item.ReposterChannelID}
	for _, row := range retweets {
		refs = append(refs, row.RetweeterChannelID)
	}
	for _, id := range sortedNonEmpty(refs) {
		into[id] = struct{}{}
	}
}

func androidSyncRetweetSources(rows []db.RetweetSourceRow) []androidSyncRetweetSource {
	out := make([]androidSyncRetweetSource, 0, len(rows))
	for _, row := range rows {
		out = append(out, androidSyncRetweetSource{
			ContentHash:        row.ContentHash,
			RetweeterChannelID: row.RetweeterChannelID,
			TweetID:            row.TweetID,
			PublishedAt:        row.PublishedAt,
		})
	}
	return out
}

func marshalAndroidSyncAssetPayloads(assets []model.AndroidSyncAsset) ([]model.AndroidSyncChange, error) {
	seen := make(map[string]struct{}, len(assets))
	changes := make([]model.AndroidSyncChange, 0, len(assets))
	for _, asset := range assets {
		if _, ok := seen[asset.AssetID]; ok {
			continue
		}
		seen[asset.AssetID] = struct{}{}
		change, err := marshalAndroidSyncChange("asset", asset.AssetID, "", 0, asset)
		if err != nil {
			return nil, err
		}
		changes = append(changes, change)
	}
	return changes, nil
}

func androidSyncVideoRetentionBucket(video model.Video) string {
	if video.SourceKind == "story" {
		return "story"
	}
	if androidSyncPlatformForOwnerKind(video.OwnerKind) == "youtube" {
		// The Android client retains this metadata and independently prunes its
		// automatic primary binary.
		return "youtube"
	}
	return "moments"
}

func androidSyncVideoEffectiveRecency(projection db.AndroidSyncVideoProjection) int64 {
	if androidSyncVideoRetentionBucket(projection.Video) == "moments" {
		return projection.EffectiveRecencyMs
	}
	if projection.Video.PublishedAt != nil {
		return projection.Video.PublishedAt.UnixMilli()
	}
	return 0
}

func androidSyncStateOwnerKinds() []string {
	return []string{
		"feed_like", "bookmark", "bookmark_category", "feed_seen", "moment_view",
		"watch_history", "muted_channel", "channel_follow", "channel_star",
		"channel_setting", "moments_cursor",
	}
}

func androidSyncStateOwnerSharedWithAndroid(kind, id string) bool {
	return kind != "moments_cursor" || id == "all" || id == "following"
}

func androidSyncPriorityStateOwnerKinds() []string {
	return []string{
		"feed_like", "bookmark", "bookmark_category", "moment_view",
		"watch_history", "muted_channel", "channel_follow", "channel_star",
		"channel_setting", "moments_cursor",
	}
}

func androidSyncRelevantSettingKeys() []string {
	return []string{
		"moments_include_reposts_default", "instagram_include_tagged_default",
		"include_reposts_default", "translate_target_lang", "translate_skip_langs",
		"x_account_region_enabled",
		"x_community_notes_enabled",
	}
}

func stringSet(values []string) map[string]struct{} {
	out := make(map[string]struct{}, len(values))
	for _, value := range values {
		out[value] = struct{}{}
	}
	return out
}

func sortedMapKeys(values map[string]struct{}) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func sortedNonEmpty(values []string) []string {
	set := make(map[string]struct{}, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			set[value] = struct{}{}
		}
	}
	return sortedMapKeys(set)
}

func dedupeAndroidSyncChanges(changes []model.AndroidSyncChange) []model.AndroidSyncChange {
	seen := make(map[string]struct{}, len(changes))
	out := changes[:0]
	for _, change := range changes {
		key := change.OwnerKind + "\x00" + change.OwnerID
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, change)
	}
	return out
}
