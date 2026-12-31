package worker

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/screwys/igloo/internal/db"
	"github.com/screwys/igloo/internal/download"
	"github.com/screwys/igloo/internal/fetchprofile"
	"github.com/screwys/igloo/internal/model"
)

const (
	profileJobBatchSize      = 4
	profileJobInitialBackoff = time.Minute
	profileJobMaxBackoff     = 6 * time.Hour
	profileJobMissingBackoff = time.Hour
	profileJobMaxAttempts    = 8
)

// fetchFn is fetchprofile.Fetch, overridable by focused worker tests.
type fetchFn func(ctx context.Context, channelID string) (*fetchprofile.Profile, error)

// runProfileJobLoop is the sole normal profile-recovery path. The request and
// retry state lives in profile_jobs; the channel is only a coalescing wake-up
// signal. Each claimed revision fetches metadata and replacement identity
// media before publishing the successful parts of that same durable revision.
func (m *Manager) runProfileJobLoop(ctx context.Context) {
	log.Printf("[profile] durable identity worker started")
	for {
		if delay := m.externalRetryDelay(time.Now()); delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-m.profileKick:
				if !timer.Stop() {
					<-timer.C
				}
			case <-timer.C:
			}
			continue
		}
		profileWork := m.processProfileJobBatch(ctx, fetchprofile.Fetch)
		if ctx.Err() != nil {
			return
		}
		if profileWork {
			continue
		}
		delay, err := m.db.NextProfileJobDelay(time.Now().UnixMilli())
		if err != nil {
			log.Printf("[profile] next due: %v", err)
			delay = time.Minute
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-m.profileKick:
			if !timer.Stop() {
				<-timer.C
			}
		case <-timer.C:
		}
	}
}

func (m *Manager) processProfileJobBatch(ctx context.Context, fetch fetchFn) bool {
	if m == nil || m.db == nil || fetch == nil || ctx.Err() != nil {
		return false
	}
	limit := profileJobBatchSize
	if m.externalNetwork.isUnavailable() {
		limit = 1
	}
	jobs, err := m.db.ClaimProfileJobs(db.LeaseOptions{
		Owner: profileJobLeaseOwner(),
		Limit: limit,
	})
	if err != nil {
		log.Printf("[profile] ClaimProfileJobs: %v", err)
		return false
	}
	if len(jobs) == 0 {
		return false
	}
	if !m.externalWorkAllowed(time.Now()) {
		for _, job := range jobs {
			if err := m.db.ReleaseProfileJob(job, time.Now().UnixMilli()); err != nil {
				log.Printf("[profile] release %s while network probe is active: %v", job.ChannelID, err)
			}
		}
		return true
	}

	var wg sync.WaitGroup
	for _, job := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.processProfileJob(ctx, fetch, job)
		}()
	}
	wg.Wait()
	return true
}

func (m *Manager) processProfileJob(ctx context.Context, fetch fetchFn, job model.ProfileJob) {
	profile, err := m.storedProfileMissingMedia(job)
	if err == nil && profile.ChannelID == "" {
		profile, err = m.fetchProfileJob(ctx, fetch, job.ChannelID)
	}
	now := time.Now().UTC()
	if err != nil {
		if m.ReportExternalResult(err) {
			if releaseErr := m.db.ReleaseProfileJob(job, now.UnixMilli()); releaseErr != nil {
				log.Printf("[profile] release %s after network failure: %v", job.ChannelID, releaseErr)
			}
			return
		}
		if errors.Is(err, fetchprofile.ErrNotFound) && platformForChannelID(job.ChannelID) != "twitter" {
			profile = model.ChannelProfile{
				ChannelID: job.ChannelID,
				Platform:  platformForChannelID(job.ChannelID),
				Handle:    trimChannelIDPrefix(job.ChannelID),
				FetchedAt: &now,
				Tombstone: true,
			}
			if profile.Platform == "" {
				m.retryProfileJob(job, err, now)
				return
			}
		} else {
			m.retryProfileJob(job, err, now)
			return
		}
	}
	m.ReportExternalResult(nil)
	if err := m.ensureInstagramProfileAvatarSource(&profile); err != nil {
		m.retryProfileJob(job, err, now)
		return
	}

	replacements, stagedPaths, stageErr := m.stageProfileJobAssets(ctx, job, profile)
	stored, complete, err := m.db.CompleteProfileJob(job, profile, replacements, now.UnixMilli())
	if err != nil {
		m.removeMediaPaths(ctx, download.MediaLaneState, stagedPaths...)
		log.Printf("[profile] CompleteProfileJob %s: %v", job.ChannelID, err)
		m.retryProfileJob(job, err, now)
		return
	}
	if !stored {
		m.removeMediaPaths(ctx, download.MediaLaneState, stagedPaths...)
		log.Printf("[profile] discarded superseded revision %d for %s", job.RequestedRevision, job.ChannelID)
		m.KickProfileJobs()
		return
	}
	if complete {
		return
	}
	if stageErr == nil {
		stageErr = errors.New("declared profile media is not ready")
	}
	if m.ReportExternalResult(stageErr) {
		if releaseErr := m.db.ReleaseProfileJob(job, now.UnixMilli()); releaseErr != nil {
			log.Printf("[profile] release incomplete %s after network failure: %v", job.ChannelID, releaseErr)
		}
		return
	}
	m.retryProfileJob(job, stageErr, now)
}

// storedProfileMissingMedia returns the profile fetched earlier when only its
// avatar or banner file is absent, so the first attempt downloads from the
// recorded sources. A failed attempt leaves the retry to a full profile fetch.
func (m *Manager) storedProfileMissingMedia(job model.ProfileJob) (model.ChannelProfile, error) {
	if job.Attempts > 0 {
		return model.ChannelProfile{}, nil
	}
	profile, err := m.db.GetChannelProfile(job.ChannelID)
	if err != nil || profile == nil || profile.FetchedAt == nil {
		return model.ChannelProfile{}, err
	}
	for _, kind := range []string{"avatar", "banner"} {
		current, err := m.db.GetAssetByOwnerIdentity(kind, "channel", job.ChannelID, 0)
		if err != nil {
			return model.ChannelProfile{}, err
		}
		if current != nil && current.State != db.AssetStateReady && current.SourceURL != "" {
			return *profile, nil
		}
	}
	return model.ChannelProfile{}, nil
}

func (m *Manager) fetchProfileJob(ctx context.Context, fetch fetchFn, channelID string) (model.ChannelProfile, error) {
	if strings.HasPrefix(channelID, "instagram_") {
		profile, err := m.fetchInstagramProfile(ctx, channelID, strings.TrimPrefix(channelID, "instagram_"))
		if err != nil {
			return model.ChannelProfile{}, err
		}
		if profile == nil || strings.TrimSpace(profile.DisplayName) == "" {
			return model.ChannelProfile{}, fmt.Errorf("%w: %s has no display name", fetchprofile.ErrIncompleteProfile, channelID)
		}
		profile.ChannelID = channelID
		profile.Platform = "instagram"
		if profile.Handle == "" {
			profile.Handle = strings.TrimPrefix(channelID, "instagram_")
		}
		return *profile, nil
	}

	profile, err := fetch(ctx, channelID)
	if err != nil {
		return model.ChannelProfile{}, err
	}
	if err := fetchprofile.ValidateChannelIdentity(channelID, profile); err != nil {
		return model.ChannelProfile{}, err
	}
	return model.ChannelProfile{
		ChannelID:          channelID,
		Platform:           profile.Platform,
		Handle:             profile.Handle,
		DisplayName:        profile.DisplayName,
		Bio:                profile.Bio,
		Website:            profile.Website,
		Followers:          profile.Followers,
		Following:          profile.Following,
		Verified:           profile.Verified,
		VerifiedType:       profile.VerifiedType,
		Protected:          profile.Protected,
		AccountRegion:      profile.AccountRegion,
		AccountDetailsJSON: profile.AccountDetailsJSON,
		AvatarURL:          profile.AvatarURL,
		BannerURL:          profile.BannerURL,
	}, nil
}

func (m *Manager) fetchInstagramProfile(_ context.Context, channelID, handle string) (*model.ChannelProfile, error) {
	if m == nil || m.db == nil {
		return nil, errors.New("instagram profile storage unavailable")
	}
	profile, err := m.db.GetChannelProfile(channelID)
	if err != nil {
		return nil, err
	}
	if profile == nil {
		return nil, fetchprofile.ErrNotFound
	}
	requestedHandle := model.NormalizeInstagramHandle(handle)
	storedHandle := model.NormalizeInstagramHandle(profile.Handle)
	if storedHandle != "" && requestedHandle != "" && storedHandle != requestedHandle {
		return nil, fmt.Errorf("%w: requested @%s found @%s", fetchprofile.ErrIdentityMismatch, requestedHandle, storedHandle)
	}
	if storedHandle == "" {
		storedHandle = requestedHandle
	}
	profile.ChannelID = channelID
	profile.Platform = "instagram"
	profile.Handle = storedHandle
	if strings.TrimSpace(profile.DisplayName) == "" {
		profile.DisplayName = storedHandle
	}
	// Completion records when the observed identity and its media became ready,
	// not the timestamp of an older profile revision read from storage.
	profile.FetchedAt = nil
	return profile, nil
}

func (m *Manager) ensureInstagramProfileAvatarSource(profile *model.ChannelProfile) error {
	if m == nil || m.db == nil || profile == nil || profile.Platform != "instagram" {
		return nil
	}
	current, err := m.db.GetAssetByOwnerIdentity("avatar", "channel", profile.ChannelID, 0)
	if err != nil {
		return fmt.Errorf("read current avatar: %w", err)
	}
	fetchedSource := strings.TrimSpace(profile.AvatarURL)
	if current != nil {
		desiredSource := strings.TrimSpace(current.SourceURL)
		publishedSource := strings.TrimSpace(current.PublishedSourceURL)
		if fetchedSource == legacyInstagramAvatarURL(profile.Handle) {
			if current.State == db.AssetStateReady {
				profile.AvatarURL = publishedSource
			} else {
				profile.AvatarURL = ""
			}
			return nil
		}
		if fetchedSource != "" {
			if current.State == db.AssetStateReady && publishedSource != "" && sameInstagramAvatarSource(publishedSource, fetchedSource) {
				profile.AvatarURL = publishedSource
				return nil
			}
			if desiredSource != "" && sameInstagramAvatarSource(desiredSource, fetchedSource) {
				profile.AvatarURL = desiredSource
				return nil
			}
			profile.AvatarURL = fetchedSource
			return nil
		}
		if desiredSource != "" && desiredSource != publishedSource {
			profile.AvatarURL = desiredSource
			return nil
		}
		if current.State == db.AssetStateReady && publishedSource != "" {
			profile.AvatarURL = publishedSource
			return nil
		}
		if desiredSource != "" {
			profile.AvatarURL = desiredSource
			return nil
		}
	}
	profile.AvatarURL = ""
	return nil
}

func legacyInstagramAvatarURL(handle string) string {
	handle = model.NormalizeInstagramHandle(handle)
	if handle == "" {
		return ""
	}
	return "https://www.instagram.com/" + url.PathEscape(handle) + "/avatar"
}

func sameInstagramAvatarSource(current, fetched string) bool {
	currentURL, currentErr := url.Parse(strings.TrimSpace(current))
	fetchedURL, fetchedErr := url.Parse(strings.TrimSpace(fetched))
	if currentErr != nil || fetchedErr != nil || currentURL.Path == "" || fetchedURL.Path == "" {
		return strings.TrimSpace(current) == strings.TrimSpace(fetched)
	}
	currentHost := strings.ToLower(currentURL.Hostname())
	fetchedHost := strings.ToLower(fetchedURL.Hostname())
	sameCDN := (strings.HasSuffix(currentHost, ".cdninstagram.com") && strings.HasSuffix(fetchedHost, ".cdninstagram.com")) ||
		(strings.HasSuffix(currentHost, ".fbcdn.net") && strings.HasSuffix(fetchedHost, ".fbcdn.net"))
	return currentURL.Path == fetchedURL.Path && (currentHost == fetchedHost || sameCDN)
}

func (m *Manager) retryProfileJob(job model.ProfileJob, cause error, now time.Time) {
	if errors.Is(cause, context.Canceled) && !errors.Is(cause, context.DeadlineExceeded) {
		if err := m.db.ReleaseProfileJob(job, now.UnixMilli()); err != nil {
			log.Printf("[profile] ReleaseProfileJob %s: %v", job.ChannelID, err)
		}
		return
	}
	// fxtwitter reports real accounts as missing while it is failing, so a miss
	// waits out an outage and never ends the job of a followed channel.
	missing := errors.Is(cause, fetchprofile.ErrNotFound)
	initial := profileJobInitialBackoff
	if missing {
		initial = profileJobMissingBackoff
	}
	delay := profileJobRetryDelay(initial, job.Attempts+1)
	message := download.RedactText(cause.Error())
	if job.Attempts+1 >= profileJobMaxAttempts && (!missing || !m.db.IsChannelFollowed(job.ChannelID)) {
		if err := m.db.FailProfileJob(job, message, now.UnixMilli()); err != nil {
			log.Printf("[profile] FailProfileJob %s: %v", job.ChannelID, err)
			return
		}
		log.Printf("[profile] stopped %s after %d attempts: %s", job.ChannelID, job.Attempts+1, message)
		return
	}
	if err := m.db.RetryProfileJob(job, message, delay, now.UnixMilli()); err != nil {
		log.Printf("[profile] RetryProfileJob %s: %v", job.ChannelID, err)
		return
	}
	log.Printf("[profile] retry %s in %s: %s", job.ChannelID, delay, message)
}

func profileJobRetryDelay(initial time.Duration, attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := initial
	for i := 1; i < attempt && delay < profileJobMaxBackoff; i++ {
		delay *= 2
		if delay > profileJobMaxBackoff {
			delay = profileJobMaxBackoff
		}
	}
	return delay
}

func (m *Manager) stageProfileJobAssets(ctx context.Context, job model.ProfileJob, profile model.ChannelProfile) ([]db.Asset, []string, error) {
	if m == nil || m.db == nil || m.cfg == nil {
		return nil, nil, errors.New("profile media storage unavailable")
	}
	var replacements []db.Asset
	var stagedPaths []string
	var stageErrors []error
	for _, kind := range []string{"avatar", "banner"} {
		current, err := m.db.GetAssetByOwnerIdentity(kind, "channel", profile.ChannelID, 0)
		if err != nil {
			stageErrors = append(stageErrors, fmt.Errorf("read current %s: %w", kind, err))
			continue
		}
		sourceURL := profileMediaSource(profile, kind)
		if sourceURL == "" || db.ReadyAssetMatchesSource(current, sourceURL) {
			continue
		}
		replacement, path, err := m.downloadProfileJobAsset(ctx, job, profile, kind, sourceURL)
		if err != nil {
			stageErrors = append(stageErrors, fmt.Errorf("download %s: %w", kind, err))
			continue
		}
		replacements = append(replacements, replacement)
		stagedPaths = append(stagedPaths, path)
	}
	return replacements, stagedPaths, errors.Join(stageErrors...)
}

func profileMediaSource(profile model.ChannelProfile, kind string) string {
	if kind == "banner" {
		return strings.TrimSpace(profile.BannerURL)
	}
	return strings.TrimSpace(profile.AvatarURL)
}

func (m *Manager) downloadProfileJobAsset(ctx context.Context, job model.ProfileJob, profile model.ChannelProfile, kind, sourceURL string) (db.Asset, string, error) {
	if m.downloader == nil || m.downloader.HTTP == nil {
		return db.Asset{}, "", errors.New("profile media downloader unavailable")
	}
	var asset db.Asset
	var path string
	err := m.downloader.RunMedia(ctx, download.MediaLaneState, func() error {
		var err error
		asset, path, err = m.downloadProfileJobAssetAdmitted(ctx, job, profile, kind, sourceURL)
		return err
	})
	return asset, path, err
}

func (m *Manager) downloadProfileJobAssetAdmitted(ctx context.Context, job model.ProfileJob, profile model.ChannelProfile, kind, sourceURL string) (db.Asset, string, error) {
	dirName := "avatars"
	if kind == "banner" {
		dirName = "banners"
	}
	dir, err := m.cfg.Storage.WritePath(filepath.Join("thumbnails", dirName))
	if err != nil {
		return db.Asset{}, "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return db.Asset{}, "", err
	}
	if job.LeaseUntil == nil {
		return db.Asset{}, "", errors.New("profile media job has no lease token")
	}
	base := fmt.Sprintf(
		"%s-r%d-%d", profileMediaOwnerKey(profile.ChannelID), job.RequestedRevision, job.LeaseUntil.UnixMilli(),
	)
	downloadURL := sourceURL
	if kind == "avatar" && profile.Platform == "twitter" {
		downloadURL = upgradeTwimgURL(sourceURL)
	}
	tmpPath, err := m.downloader.HTTP.DownloadFile(ctx, downloadURL, dir, base+".download")
	if err != nil && downloadURL != sourceURL {
		tmpPath, err = m.downloader.HTTP.DownloadFile(ctx, sourceURL, dir, base+".download")
	}
	if err != nil {
		return db.Asset{}, "", err
	}
	finalPath, err := normalizeDownloadedImage(tmpPath, dir, base)
	if err != nil {
		_ = os.Remove(tmpPath)
		return db.Asset{}, "", err
	}
	fileKey, err := m.cfg.Storage.Key(finalPath)
	if err != nil {
		_ = os.Remove(finalPath)
		return db.Asset{}, "", err
	}
	contentType, err := sniffImageContentType(finalPath)
	if err != nil {
		_ = os.Remove(finalPath)
		return db.Asset{}, "", err
	}
	return db.Asset{
		AssetKind:      kind,
		SourceURL:      sourceURL,
		FilePath:       fileKey,
		ContentType:    contentType,
		State:          db.AssetStateReady,
		RequiredReason: "identity",
	}, finalPath, nil
}

func profileMediaOwnerKey(channelID string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(channelID)))
	return fmt.Sprintf("profile-%x", sum[:12])
}

func upgradeTwimgURL(rawURL string) string {
	return strings.Replace(rawURL, "_normal.", "_400x400.", 1)
}

func profileJobLeaseOwner() string {
	return processLeaseOwner("profile")
}

func processLeaseOwner(worker string) string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	return fmt.Sprintf("%s:%s:%d", worker, host, os.Getpid())
}

func platformForChannelID(channelID string) string {
	switch {
	case strings.HasPrefix(channelID, "twitter_"):
		return "twitter"
	case strings.HasPrefix(channelID, "youtube_"):
		return "youtube"
	case strings.HasPrefix(channelID, "tiktok_"):
		return "tiktok"
	case strings.HasPrefix(channelID, "instagram_"):
		return "instagram"
	default:
		return ""
	}
}

func trimChannelIDPrefix(channelID string) string {
	if idx := strings.IndexByte(channelID, '_'); idx >= 0 && idx+1 < len(channelID) {
		return channelID[idx+1:]
	}
	return channelID
}
