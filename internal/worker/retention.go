package worker

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/screwys/igloo/internal/db"
	"github.com/screwys/igloo/internal/model"
)

const retentionRetryDelay = time.Minute

// WakeRetention starts the trims queued by a settings change.
func (m *Manager) WakeRetention() {
	select {
	case m.retentionKick <- struct{}{}:
	default:
	}
}

func (m *Manager) runRetentionLoop(ctx context.Context) {
	for {
		var retry <-chan time.Time
		if err := m.RunRetentionJobs(ctx); err != nil && ctx.Err() == nil {
			log.Printf("[retention] %v", err)
			retry = time.After(retentionRetryDelay)
		}
		select {
		case <-ctx.Done():
			return
		case <-m.retentionKick:
		case <-retry:
		}
	}
}

// RunRetentionJobs applies every queued trim. A job is cleared only after its
// trim finishes, so shutdown or a failure leaves it for the next run.
func (m *Manager) RunRetentionJobs(ctx context.Context) error {
	jobs, err := m.db.RetentionJobs(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, job := range jobs {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		if err := m.applyRetention(ctx, job); err != nil {
			failures = append(failures, fmt.Errorf("apply %s limit %q: %w", job.Kind, job.Target, err))
			continue
		}
		if err := m.db.FinishRetentionJob(ctx, job); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (m *Manager) applyRetention(ctx context.Context, job db.RetentionJob) error {
	switch job.Kind {
	case db.RetentionVideos:
		if slices.Contains(discoveryPlatforms(), job.Target) {
			return m.enforceVideoRetentionForPlatform(ctx, job.Target)
		}
		return m.enforceVideoRetentionForChannel(ctx, job.Target)
	case db.RetentionXMedia:
		return m.applyXMediaLimit(ctx, job.Target)
	case db.RetentionXProfileHistory:
		return m.enforceXProfileHistoryRetention(ctx)
	}
	return fmt.Errorf("unknown retention kind %q", job.Kind)
}

func (m *Manager) enforceVideoRetentionForChannel(ctx context.Context, channelID string) error {
	channel, err := m.db.GetChannel(channelID)
	if err != nil {
		return err
	}
	if channel == nil {
		return nil
	}
	return m.enforceVideoRetention(ctx, []model.Channel{*channel})
}

func (m *Manager) enforceVideoRetentionForPlatform(ctx context.Context, platform string) error {
	channels, err := m.db.GetSubscribedChannels()
	if err != nil {
		return err
	}
	selected := make([]model.Channel, 0, len(channels))
	for _, channel := range channels {
		if strings.EqualFold(channel.Platform, platform) {
			selected = append(selected, channel)
		}
	}
	return m.enforceVideoRetention(ctx, selected)
}

func (m *Manager) enforceVideoRetention(ctx context.Context, channels []model.Channel) error {
	var enforceErrors []error
	for _, channel := range channels {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(enforceErrors, err)...)
		}
		settings, err := m.db.GetChannelSettings(channel.ChannelID)
		if err != nil {
			enforceErrors = append(enforceErrors, fmt.Errorf("read %s retention: %w", channel.ChannelID, err))
			continue
		}
		if settings == nil {
			continue
		}
		repostLimit, err := m.getChannelRepostMaxVideos(channel)
		if err != nil {
			enforceErrors = append(enforceErrors, err)
			continue
		}
		if err := m.db.EnforceVideoDesireLimits(channel.ChannelID, settings.MaxVideos, repostLimit); err != nil {
			enforceErrors = append(enforceErrors, fmt.Errorf("enforce %s retention: %w", channel.ChannelID, err))
		}
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(append(enforceErrors, err)...)
	}
	if _, err := m.db.MaintainVideoRetention(time.Now().UnixMilli()); err != nil {
		enforceErrors = append(enforceErrors, fmt.Errorf("collect video retention: %w", err))
	}
	return errors.Join(enforceErrors...)
}
