package worker

import (
	"fmt"
	"log"
	"sort"
	"time"

	"github.com/screwys/igloo/internal/db"
)

func (m *Manager) reconcileXMediaRetentionChanges(changes map[string][]string) error {
	if m == nil || m.db == nil || len(changes) == 0 {
		return nil
	}
	channelIDs := make([]string, 0, len(changes))
	for channelID := range changes {
		channelIDs = append(channelIDs, channelID)
	}
	sort.Strings(channelIDs)
	m.xRetentionMu.Lock()
	defer m.xRetentionMu.Unlock()
	for _, channelID := range channelIDs {
		result, err := m.db.ReconcileXMediaRetentionChanges(channelID, changes[channelID], db.XMediaRetentionOptions{NowMs: time.Now().UnixMilli()})
		if err != nil {
			return fmt.Errorf("reconcile X media retention %s: %w", channelID, err)
		}
		m.finishXMediaRetention(result)
	}
	return nil
}

func (m *Manager) xMediaDownloadLimit() (int, error) {
	if m == nil || m.db == nil {
		return 1, nil
	}
	limit, err := m.db.ReadIntSetting("media_download_limit_default")
	return max(limit, 1), err
}

func (m *Manager) enforceXFeedSourceLimit(sourceID string, limit int) error {
	if m == nil || m.db == nil {
		return nil
	}
	m.xRetentionMu.Lock()
	defer m.xRetentionMu.Unlock()
	result, err := m.db.PruneXFeedSourceRetention(sourceID, limit, time.Now().UnixMilli())
	if err != nil {
		return fmt.Errorf("prune feed source %s: %w", sourceID, err)
	}
	m.finishXMediaRetention(result)
	return nil
}

func (m *Manager) EnforceXProfileHistoryRetentionForChannel(channelID string) error {
	if m == nil || m.db == nil {
		return nil
	}
	m.xRetentionMu.Lock()
	defer m.xRetentionMu.Unlock()
	if err := m.stopped(); err != nil {
		return err
	}
	limit, err := m.xProfileHistoryLimit()
	if err != nil {
		return err
	}
	result, err := m.db.PruneXProfileHistory(channelID, limit, time.Now().UnixMilli())
	if err != nil {
		return fmt.Errorf("prune X profile history %s: %w", channelID, err)
	}
	m.finishXMediaRetention(result)
	return nil
}

func (m *Manager) EnforceXProfileHistoryRetention() error {
	if m == nil || m.db == nil {
		return nil
	}
	channels, err := m.db.GetSubscribedChannels()
	if err != nil {
		return err
	}
	for _, channel := range channels {
		if channel.Platform != "twitter" {
			continue
		}
		if err := m.EnforceXProfileHistoryRetentionForChannel(channel.ChannelID); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) EnforceXMediaRetentionForChannel(channelID string) error {
	if m == nil || m.db == nil {
		return nil
	}
	m.xRetentionMu.Lock()
	defer m.xRetentionMu.Unlock()
	if err := m.stopped(); err != nil {
		return err
	}
	result, err := m.db.PruneXMediaRetentionForChannel(channelID, db.XMediaRetentionOptions{NowMs: time.Now().UnixMilli()})
	if err != nil {
		return err
	}
	m.finishXMediaRetention(result)
	return nil
}

func (m *Manager) EnforceXMediaRetention() error {
	if m == nil || m.db == nil {
		return nil
	}
	m.xRetentionMu.Lock()
	defer m.xRetentionMu.Unlock()
	if err := m.stopped(); err != nil {
		return err
	}
	result, err := m.db.PruneXMediaRetention(db.XMediaRetentionOptions{NowMs: time.Now().UnixMilli()})
	if err != nil {
		return err
	}
	m.finishXMediaRetention(result)
	return nil
}

func (m *Manager) ExpandXMediaRetentionForChannel(channelID string) error {
	if m == nil || m.db == nil {
		return nil
	}
	m.xRetentionMu.Lock()
	result, err := m.db.RestoreXMediaRetentionForChannel(channelID, time.Now().UnixMilli())
	m.xRetentionMu.Unlock()
	if err != nil {
		return err
	}
	m.finishXMediaRetention(result)
	m.TriggerChannelCheck(channelID)
	return nil
}

func (m *Manager) ExpandXMediaRetention() error {
	if err := m.EnforceXMediaRetention(); err != nil {
		return err
	}
	m.TriggerPlatformRefresh("twitter")
	return nil
}

func (m *Manager) ApplyAndroidFeedRetention(feedDays int) error {
	if m == nil || m.db == nil {
		return nil
	}
	if !db.IsValidRetentionDays(feedDays) {
		return fmt.Errorf("invalid Android feed retention: %d", feedDays)
	}
	current, err := m.androidFeedRetentionCurrent(feedDays)
	if err != nil || current {
		return err
	}
	m.xRetentionMu.Lock()
	defer m.xRetentionMu.Unlock()
	nowMs := time.Now().UnixMilli()
	current, err = m.androidFeedRetentionCurrent(feedDays)
	if err != nil || current {
		return err
	}
	result, err := m.db.RestoreXMediaForAndroidFeed(feedDays, nowMs)
	if err != nil {
		return err
	}
	if err := m.db.RecordAndroidFeedRetention(feedDays, nowMs); err != nil {
		return err
	}
	m.finishXMediaRetention(result)
	return nil
}

func (m *Manager) androidFeedRetentionCurrent(feedDays int) (bool, error) {
	state, err := m.db.GetAndroidFeedRetention()
	if err != nil || state == nil {
		return false, err
	}
	return state.FeedDays == feedDays, nil
}

func (m *Manager) finishXMediaRetention(result db.XMediaRetentionResult) {
	if result.AssetsRestored > 0 {
		m.KickMediaWork()
	}
	if result.PrunedItems == 0 && result.AssetsPruned == 0 && result.AssetsRestored == 0 {
		return
	}
	log.Printf("[x_ingest] reconciled X media retention: items=%d pruned=%d restored=%d files=%d bytes=%d",
		result.PrunedItems, result.AssetsPruned, result.AssetsRestored,
		result.CandidateFiles, result.CandidateFileBytes)
}
