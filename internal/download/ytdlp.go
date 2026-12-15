package download

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	ytdlp "github.com/lrstanley/go-ytdlp"

	"github.com/screwys/igloo/internal/db"
	"github.com/screwys/igloo/internal/model"
)

const DefaultCommentFetchLimit = 500

// ChannelInfoResult holds the resolved channel identity from metadata.
type ChannelInfoResult struct {
	ID   string
	Name string
	URL  string
}

// ChannelInfo fetches channel metadata for the given URL without downloading any
// media. It uses --flat-playlist and limits to one item to minimise latency.
func (y *YtDlpWrapper) ChannelInfo(ctx context.Context, url string, opts Opts) (ChannelInfoResult, error) {
	start := time.Now()
	result, err := applyCookieAuth(ytdlp.New().
		FlatPlaylist().
		PlaylistItems("1:1").
		NoWarnings().
		DumpJSON(), opts).Run(ctx, url)
	if err != nil {
		y.recordYtDlpOperationWithCounts(ctx, "youtube.channel_info", url, start, err, opts, 0, 0, 0)
		return ChannelInfoResult{}, fmt.Errorf("yt-dlp channel info: %w", err)
	}

	infos, err := result.GetExtractedInfo()
	if err != nil {
		y.recordYtDlpOperationWithCounts(ctx, "youtube.channel_info", url, start, err, opts, 0, 0, 0)
		return ChannelInfoResult{}, fmt.Errorf("parse yt-dlp channel info: %w", err)
	}
	if len(infos) == 0 {
		y.recordYtDlpOperationWithCounts(ctx, "youtube.channel_info", url, start, fmt.Errorf("yt-dlp returned no info"), opts, 0, 0, 0)
		return ChannelInfoResult{}, fmt.Errorf("yt-dlp returned no info for %s", url)
	}

	info := infos[0]
	var res ChannelInfoResult
	if info.ChannelID != nil {
		res.ID = *info.ChannelID
	}
	if res.ID == "" && info.UploaderID != nil {
		res.ID = *info.UploaderID
	}
	if info.Channel != nil {
		res.Name = *info.Channel
	}
	if res.Name == "" && info.Uploader != nil {
		res.Name = *info.Uploader
	}
	if info.ChannelURL != nil {
		res.URL = *info.ChannelURL
	}
	if res.URL == "" && info.UploaderURL != nil {
		res.URL = *info.UploaderURL
	}
	if res.URL == "" && info.WebpageURL != nil && !isYouTubeURL(url) {
		res.URL = *info.WebpageURL
	}
	for _, log := range result.OutputLogs {
		if log.JSON == nil {
			continue
		}
		applyFlatPlaylistChannelInfo(&res, *log.JSON)
	}
	if isYouTubeURL(url) || isYouTubeURL(res.URL) {
		res.ID = CanonicalizeYouTubeChannelID(res.ID, res.URL, url)
		if res.URL == "" && strings.HasPrefix(res.ID, "youtube_UC") {
			res.URL = "https://www.youtube.com/channel/" + strings.TrimPrefix(res.ID, "youtube_")
		}
	}

	if res.ID == "" {
		y.recordYtDlpOperationWithCounts(ctx, "youtube.channel_info", url, start, fmt.Errorf("yt-dlp did not return a channel ID"), opts, 1, 0, 0)
		return res, fmt.Errorf("yt-dlp did not return a channel ID for %s", url)
	}
	y.recordYtDlpOperationWithCounts(ctx, "youtube.channel_info", url, start, nil, opts, 1, 0, 0)
	return res, nil
}

func applyFlatPlaylistChannelInfo(res *ChannelInfoResult, raw json.RawMessage) {
	var playlist struct {
		ChannelID  string `json:"playlist_channel_id"`
		Channel    string `json:"playlist_channel"`
		WebpageURL string `json:"playlist_webpage_url"`
	}
	if err := json.Unmarshal(raw, &playlist); err != nil {
		return
	}
	if res.ID == "" {
		res.ID = playlist.ChannelID
	}
	if res.Name == "" {
		res.Name = playlist.Channel
	}
	if res.URL == "" {
		res.URL = playlist.WebpageURL
	}
}

// CanonicalizeYouTubeChannelID normalizes yt-dlp's mixed YouTube identity
// outputs to the server's canonical youtube_UC... form when possible.
func CanonicalizeYouTubeChannelID(rawID string, urls ...string) string {
	id := strings.TrimSpace(strings.TrimPrefix(rawID, "youtube_"))
	if id == "" || id == "temp" {
		return rawID
	}
	if looksLikeYouTubeChannelID(id) {
		return "youtube_" + id
	}
	for _, candidate := range urls {
		if extracted := extractYouTubeChannelIDFromURL(candidate); extracted != "" {
			return "youtube_" + extracted
		}
	}
	id = strings.TrimPrefix(id, "@")
	if id == "" {
		return ""
	}
	return "youtube_" + id
}

func isYouTubeURL(raw string) bool {
	host, _, ok := httpURLParts(raw)
	return ok && hostMatches(host, "youtube.com", "youtu.be")
}

func looksLikeYouTubeChannelID(id string) bool {
	id = strings.TrimSpace(id)
	return strings.HasPrefix(id, "UC") && len(id) >= 10
}

func extractYouTubeChannelIDFromURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err == nil {
		pathParts := strings.Split(strings.Trim(u.Path, "/"), "/")
		for i := 0; i+1 < len(pathParts); i++ {
			if pathParts[i] == "channel" && looksLikeYouTubeChannelID(pathParts[i+1]) {
				return pathParts[i+1]
			}
		}
		if id := u.Query().Get("channel_id"); looksLikeYouTubeChannelID(id) {
			return id
		}
	}
	return ""
}

// VideoRef holds a video ID and title from a channel check.
type VideoRef struct {
	VideoID             string
	Title               string
	Duration            int
	LiveStatus          string
	URL                 string
	ChannelID           string
	AuthorHandle        string
	AuthorDisplayName   string
	AuthorAvatarURL     string
	IsRepost            bool
	PublishedAtMs       int64
	ReposterChannelID   string
	ReposterHandle      string
	ReposterDisplayName string
	ReposterAvatarURL   string
	RepostedAtMs        int64
}

const (
	SourceComponentDirect  = "direct"
	SourceComponentReplays = "replays"
	SourceComponentReels   = "reels"
	SourceComponentPosts   = "posts"
)

// SourceWindow keeps authority scoped to the producer surface that was
// actually observed. A failed sibling must not make a successful window
// non-authoritative.
type SourceWindow struct {
	Component string
	Refs      []VideoRef
	Profile   *model.ChannelProfile
	Complete  bool
}

type SourceSnapshot struct {
	Windows []SourceWindow
}

// FlattenRefs is for diagnostics that do not need component authority.
func (s SourceSnapshot) FlattenRefs(limit int) []VideoRef {
	var refs []VideoRef
	for _, window := range s.Windows {
		refs = append(refs, window.Refs...)
	}
	return mergeSourceRefs(refs, limit)
}

// ChannelCheck fetches recent video IDs from a channel URL.
// Returns up to limit VideoRef entries.
func (y *YtDlpWrapper) ChannelCheck(ctx context.Context, url string, limit int, includeMemberOnly bool) (SourceSnapshot, error) {
	start := time.Now()
	snapshot := SourceSnapshot{Windows: []SourceWindow{{Component: SourceComponentDirect}}}
	command := ytdlp.New().
		FlatPlaylist().
		SkipDownload().
		NoWarnings().
		PlaylistItems(fmt.Sprintf(":%d", limit)).
		DumpJSON()
	if isYouTubeURL(url) {
		command = command.ExtractorArgs("youtubetab:approximate_date")
	}
	result, err := command.Run(ctx, url)
	if err != nil {
		// Try to parse partial results even on error
		if result == nil {
			y.recordYtDlpOperationWithCounts(ctx, "channel.check", url, start, err, Opts{}, 0, 0, 0)
			return snapshot, fmt.Errorf("yt-dlp channel check: %w", err)
		}
	}

	infos, parseErr := result.GetExtractedInfo()
	if parseErr != nil {
		if err != nil {
			y.recordYtDlpOperationWithCounts(ctx, "channel.check", url, start, err, Opts{}, 0, 0, 0)
			return snapshot, fmt.Errorf("yt-dlp channel check: %w", err)
		}
		y.recordYtDlpOperationWithCounts(ctx, "channel.check", url, start, parseErr, Opts{}, 0, 0, 0)
		return snapshot, fmt.Errorf("parse yt-dlp channel check: %w", parseErr)
	}

	var refs []VideoRef
	for _, info := range infos {
		if !includeMemberOnly && info.Availability != nil && *info.Availability == ytdlp.ExtractedAvailabilitySubscriberOnly {
			continue
		}
		var r VideoRef
		r.VideoID = info.ID
		if r.VideoID == "" {
			continue
		}
		if info.Title != nil {
			r.Title = *info.Title
		}
		if info.Duration != nil {
			r.Duration = int(*info.Duration)
		}
		if info.LiveStatus != nil {
			r.LiveStatus = string(*info.LiveStatus)
		}
		if info.WebpageURL != nil {
			r.URL = *info.WebpageURL
		}
		if r.URL == "" && info.URL != nil {
			r.URL = *info.URL
		}
		if info.Timestamp != nil {
			r.PublishedAtMs = int64(*info.Timestamp * 1000)
		}
		refs = append(refs, r)
	}
	y.recordYtDlpOperationWithCounts(ctx, "channel.check", url, start, err, Opts{}, len(refs), 0, 0)
	snapshot.Windows[0].Refs = refs
	snapshot.Windows[0].Complete = err == nil
	if err != nil {
		return snapshot, fmt.Errorf("yt-dlp channel check: %w", err)
	}
	return snapshot, nil
}

// FetchYouTubeMix returns lightweight entries from YouTube's dynamic mix for
// one anchor video. It never downloads candidate media.
func (y *YtDlpWrapper) FetchYouTubeMix(ctx context.Context, videoID string, limit int, opts Opts) ([]VideoRef, error) {
	videoID = strings.TrimSpace(videoID)
	if videoID == "" {
		return nil, fmt.Errorf("youtube mix video id is empty")
	}
	if limit <= 0 {
		limit = 24
	}
	start := time.Now()
	mixURL := fmt.Sprintf("https://www.youtube.com/watch?v=%s&list=RD%s", url.QueryEscape(videoID), url.QueryEscape(videoID))
	cmd := applyCookieAuth(ytdlp.New().
		FlatPlaylist().
		SkipDownload().
		NoWarnings().
		PlaylistItems(fmt.Sprintf(":%d", limit)).
		DumpJSON(), opts)
	result, runErr := cmd.Run(ctx, mixURL)
	if result == nil {
		y.recordYtDlpOperationWithCounts(ctx, "youtube.mix", mixURL, start, runErr, opts, 0, 0, 0)
		return nil, fmt.Errorf("yt-dlp youtube mix: %w", runErr)
	}
	infos, parseErr := result.GetExtractedInfo()
	if parseErr != nil {
		err := parseErr
		if runErr != nil {
			err = runErr
		}
		y.recordYtDlpOperationWithCounts(ctx, "youtube.mix", mixURL, start, err, opts, 0, 0, 0)
		return nil, fmt.Errorf("parse youtube mix: %w", err)
	}
	refs := youtubeRefsFromExtractedInfo(infos, videoID)
	y.recordYtDlpOperationWithCounts(ctx, "youtube.mix", mixURL, start, runErr, opts, len(refs), 0, 0)
	if len(refs) == 0 && runErr != nil {
		return nil, fmt.Errorf("yt-dlp youtube mix: %w", runErr)
	}
	return refs, nil
}

// SearchYouTube returns flat metadata candidates without downloading media.
func (y *YtDlpWrapper) SearchYouTube(ctx context.Context, query string, limit int, opts Opts) ([]VideoRef, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("youtube search query is empty")
	}
	if limit <= 0 {
		limit = 20
	}
	start := time.Now()
	target := fmt.Sprintf("ytsearch%d:%s", limit, query)
	result, runErr := applyCookieAuth(ytdlp.New().FlatPlaylist().SkipDownload().NoWarnings().DumpJSON(), opts).Run(ctx, target)
	if result == nil {
		y.recordYtDlpOperationWithCounts(ctx, "youtube.recommendation_search", target, start, runErr, opts, 0, 0, 0)
		return nil, fmt.Errorf("yt-dlp youtube search: %w", runErr)
	}
	infos, parseErr := result.GetExtractedInfo()
	if parseErr != nil {
		y.recordYtDlpOperationWithCounts(ctx, "youtube.recommendation_search", target, start, parseErr, opts, 0, 0, 0)
		return nil, fmt.Errorf("parse youtube search: %w", parseErr)
	}
	refs := youtubeRefsFromExtractedInfo(infos, "")
	y.recordYtDlpOperationWithCounts(ctx, "youtube.recommendation_search", target, start, runErr, opts, len(refs), 0, 0)
	if len(refs) == 0 && runErr != nil {
		return nil, fmt.Errorf("yt-dlp youtube search: %w", runErr)
	}
	return refs, nil
}

func youtubeRefsFromExtractedInfo(infos []*ytdlp.ExtractedInfo, excludeVideoID string) []VideoRef {
	refs := make([]VideoRef, 0, len(infos))
	for _, info := range infos {
		if info == nil || strings.TrimSpace(info.ID) == "" || info.ID == excludeVideoID {
			continue
		}
		ref := VideoRef{VideoID: info.ID}
		if info.Title != nil {
			ref.Title = *info.Title
		}
		if info.Duration != nil {
			ref.Duration = int(*info.Duration)
		}
		if info.WebpageURL != nil {
			ref.URL = *info.WebpageURL
		}
		if ref.URL == "" {
			ref.URL = "https://www.youtube.com/watch?v=" + ref.VideoID
		}
		if info.ChannelID != nil {
			ref.ChannelID = CanonicalizeYouTubeChannelID(*info.ChannelID)
		}
		if info.Channel != nil {
			ref.AuthorDisplayName = *info.Channel
		} else if info.Uploader != nil {
			ref.AuthorDisplayName = *info.Uploader
		}
		if info.UploaderID != nil {
			ref.AuthorHandle = *info.UploaderID
			handle := strings.TrimLeft(strings.TrimSpace(*info.UploaderID), "@")
			if handle != "" {
				ref.AuthorAvatarURL = "https://unavatar.io/youtube/" + url.PathEscape(handle)
			}
		}
		if info.Timestamp != nil {
			ref.PublishedAtMs = int64(*info.Timestamp * 1000)
		}
		refs = append(refs, ref)
	}
	return refs
}

func firstOpts(opts []Opts) Opts {
	if len(opts) == 0 {
		return Opts{}
	}
	return opts[0]
}

func applyCookieAuth(cmd *ytdlp.Command, opts Opts) *ytdlp.Command {
	if opts.Cookies != "" {
		return cmd.Cookies(opts.Cookies)
	}
	if opts.CookiesFromBrowser != "" {
		return cmd.CookiesFromBrowser(opts.CookiesFromBrowser)
	}
	return cmd
}

func fetchInfoCommand(opts Opts) *ytdlp.Command {
	return applyCookieAuth(ytdlp.New().
		SkipDownload().
		NoWarnings().
		NoPlaylist().
		DumpJSON(), opts)
}

func commentExtractorArgs(maxComments int) string {
	if maxComments <= 0 {
		maxComments = DefaultCommentFetchLimit
	}
	maxRepliesPerThread := 100
	if maxComments < maxRepliesPerThread {
		maxRepliesPerThread = maxComments
	}
	return fmt.Sprintf("youtube:max_comments=%d,%d,%d,%d", maxComments, maxComments, maxComments, maxRepliesPerThread)
}

func fetchCommentsCommand(maxComments int, opts Opts) *ytdlp.Command {
	return applyCookieAuth(ytdlp.New().
		SkipDownload().
		NoWarnings().
		NoPlaylist().
		WriteComments().
		ExtractorArgs(commentExtractorArgs(maxComments)).
		DumpJSON(), opts)
}

// FetchInfo fetches metadata for a single URL without downloading.
func (y *YtDlpWrapper) FetchInfo(ctx context.Context, url string, opts ...Opts) (map[string]any, error) {
	start := time.Now()
	opt := firstOpts(opts)
	cmd := fetchInfoCommand(opt)
	if IsInstagramURL(url) {
		cmd = cmd.IgnoreNoFormatsError().SleepRequests(6)
	}
	result, err := runYtDlpCommand(ctx, cmd, url)
	if err != nil {
		y.recordYtDlpOperationWithCounts(ctx, "youtube.info", url, start, err, opt, 0, 0, 0)
		return nil, fmt.Errorf("yt-dlp info: %w", err)
	}

	infos, err := result.GetExtractedInfo()
	if err != nil || len(infos) == 0 {
		if err == nil {
			err = fmt.Errorf("yt-dlp info: no results")
		}
		y.recordYtDlpOperationWithCounts(ctx, "youtube.info", url, start, err, opt, 0, 0, 0)
		return nil, fmt.Errorf("yt-dlp info: no results")
	}

	// Convert to map via JSON round-trip.
	data, err := json.Marshal(infos[0])
	if err != nil {
		return nil, err
	}
	var m map[string]any
	_ = json.Unmarshal(data, &m)
	for _, output := range result.OutputLogs {
		var title struct {
			ID        string `json:"id"`
			FullTitle string `json:"fulltitle"`
		}
		if output.JSON != nil && json.Unmarshal(*output.JSON, &title) == nil && title.ID == infos[0].ID && title.FullTitle != "" {
			m["fulltitle"] = title.FullTitle
			m["title"] = title.FullTitle
			break
		}
	}
	y.recordYtDlpOperationWithCounts(ctx, "youtube.info", url, start, nil, opt, 1, 0, 0)
	return m, nil
}

func fetchPlaylistInfoCommand(opts Opts) *ytdlp.Command {
	return applyCookieAuth(ytdlp.New().
		FlatPlaylist().
		SkipDownload().
		NoWarnings().
		DumpJSON(), opts)
}

// FetchPlaylistInfo fetches playlist metadata without downloading.
func (y *YtDlpWrapper) FetchPlaylistInfo(ctx context.Context, url string, opts ...Opts) (map[string]any, error) {
	start := time.Now()
	opt := firstOpts(opts)
	result, err := runYtDlpCommand(ctx, fetchPlaylistInfoCommand(opt), url)
	if err != nil {
		y.recordYtDlpOperationWithCounts(ctx, "youtube.playlist_info", url, start, err, opt, 0, 0, 0)
		return nil, fmt.Errorf("yt-dlp playlist info: %w", err)
	}

	infos, err := result.GetExtractedInfo()
	if err != nil || len(infos) == 0 {
		if err == nil {
			err = fmt.Errorf("yt-dlp playlist info: no results")
		}
		y.recordYtDlpOperationWithCounts(ctx, "youtube.playlist_info", url, start, err, opt, 0, 0, 0)
		return nil, fmt.Errorf("yt-dlp playlist info: no results")
	}

	data, err := json.Marshal(infos[0])
	if err != nil {
		return nil, err
	}
	var m map[string]any
	_ = json.Unmarshal(data, &m)
	y.recordYtDlpOperationWithCounts(ctx, "youtube.playlist_info", url, start, nil, opt, 1, 0, 0)
	return m, nil
}

// YtDlpWrapper wraps the go-ytdlp library for downloading videos.
type YtDlpWrapper struct {
	// CookiesDir is a directory containing cookies files (e.g. cookies.txt).
	// When Opts.Cookies is set, it is used as the cookies file path directly.
	CookiesDir    string
	OperationSink OperationSink
}

// Download returns only the media paths from DownloadCompleted.
func (y *YtDlpWrapper) Download(ctx context.Context, url string, opts Opts) ([]string, error) {
	completed, err := y.DownloadCompleted(ctx, url, opts)
	return completed.MediaPaths, err
}

// DownloadCompleted returns every exact output owned by this yt-dlp run.
func (y *YtDlpWrapper) DownloadCompleted(ctx context.Context, url string, opts Opts) (CompletedDownload, error) {
	if IsInstagramURL(url) {
		// yt-dlp's request delay skips the first request of each CLI run.
		select {
		case <-ctx.Done():
			return CompletedDownload{}, ctx.Err()
		case <-time.After(6 * time.Second):
		}
	}
	// Output template: {outputDir}/{id}.%(ext)s
	// If the caller provided an ID, use it; otherwise let yt-dlp pick.
	template := fmt.Sprintf("%s/%%(id)s.%%(ext)s", opts.OutputDir)
	if opts.ID != "" {
		template = fmt.Sprintf("%s/%s.%%(ext)s", opts.OutputDir, sanitizeDownloadID(opts.ID))
	}
	if IsInstagramURL(url) {
		template = strings.TrimSuffix(template, ".%(ext)s") + ".%(playlist_index|0)03d.%(ext)s"
	}

	cmd := ytdlp.New().
		Output(template).
		NoPlaylist().
		PrintJSON().
		WriteThumbnail().
		ConvertThumbnails("jpg")

	if opts.Format != "" {
		cmd = cmd.Format(opts.Format)
	}
	cmd = cmd.FormatSort(videoFormatSort).MergeOutputFormat("mp4")

	// Subtitles are fetched in a separate yt-dlp pass below — bundling them
	// into the main download lets a transient subtitle error (e.g. YouTube
	// 429) abort the video download entirely.

	cmd = applyCookieAuth(cmd, opts)
	if IsInstagramURL(url) {
		cmd = cmd.SleepRequests(6).IgnoreNoFormatsError()
	}

	paths, metadata, err := runVideoDownload(ctx, cmd, url)
	if err != nil {
		return completedYtDlpOutputs(opts, paths, metadata), WithOperationContext(err, "yt-dlp", CookieLabel(opts.Cookies, opts.CookiesFromBrowser))
	}

	completed := completedYtDlpOutputs(opts, paths, metadata)
	if opts.Subtitles && len(paths) > 0 {
		subtitlePaths, subtitleErr := y.DownloadSubtitles(ctx, url, opts)
		if subtitleErr != nil {
			log.Printf("[ytdlp] subtitle fetch %s: %v", opts.ID, subtitleErr)
		} else {
			completed.SubtitlePaths = subtitlePaths
		}
	}

	return completed, nil
}

func completedYtDlpOutputs(opts Opts, paths []string, metadata map[string]any) CompletedDownload {
	completed := CompletedDownload{MediaPaths: uniquePaths(paths), Metadata: metadata}
	base := completedOutputBase(opts, completed.MediaPaths)
	if base == "" {
		return completed
	}
	completed.ThumbnailPath = regularPath(base + ".jpg")
	return completed
}

func completedOutputBase(opts Opts, paths []string) string {
	if len(paths) > 0 {
		return strings.TrimSuffix(paths[0], filepath.Ext(paths[0]))
	}
	if opts.ID != "" {
		return filepath.Join(opts.OutputDir, sanitizeDownloadID(opts.ID))
	}
	return ""
}

// runVideoDownload executes the main yt-dlp download and extracts output paths,
// with fallbacks for non-fatal exit codes and schema-mismatch parse errors.
func runVideoDownload(ctx context.Context, cmd *ytdlp.Command, url string) ([]string, map[string]any, error) {
	result := CommandRunner{}.RunBuilt(ctx, cmd.BuildCommand(ctx, url))
	paths, metadata := parseVideoDownloadOutput(result.Stdout)
	if result.Err != nil {
		// yt-dlp may exit non-zero for non-fatal errors while the video
		// was written. Try to salvage filenames if the files exist.
		var existing []string
		for _, p := range paths {
			if fi, statErr := os.Stat(p); statErr == nil && fi.Size() > 0 {
				existing = append(existing, p)
			}
		}
		expected := max(intFromAny(metadata["playlist_count"]), intFromAny(metadata["n_entries"]))
		if len(existing) > 0 && (!IsInstagramURL(url) || (len(existing) == len(paths) && len(existing) >= expected)) {
			return existing, metadata, nil
		}
		return nil, metadata, fmt.Errorf("yt-dlp: %w: %s", result.Err, strings.TrimSpace(string(result.Stderr)))
	}
	return paths, metadata, nil
}

func parseVideoDownloadOutput(output []byte) ([]string, map[string]any) {
	var paths []string
	var metadata map[string]any
	for _, payload := range JSONPayloads(output) {
		for _, raw := range FlattenJSONObjects(payload) {
			if filename, _ := raw["filename"].(string); filename != "" {
				if formats, ok := raw["formats"].([]any); ok && len(formats) == 0 && raw["extractor_key"] == "Instagram" {
					// yt-dlp writes a photo entry's source image as its thumbnail.
					filename = strings.TrimSuffix(filename, filepath.Ext(filename)) + ".jpg"
				}
				paths = append(paths, filename)
				metadata = raw
			}
		}
	}
	return paths, metadata
}

// DownloadSubtitles runs a skip-download pass and returns the exact VTT files
// produced by that invocation. Callers can publish these without inspecting
// the destination directory or deriving siblings from a video path.
func (y *YtDlpWrapper) DownloadSubtitles(ctx context.Context, url string, opts Opts) ([]string, error) {
	subtitleDir := strings.TrimSpace(opts.SubtitleDir)
	if subtitleDir == "" || opts.ID == "" {
		return nil, fmt.Errorf("subtitle download requires an explicit state directory and output id")
	}
	if err := os.MkdirAll(subtitleDir, 0o755); err != nil {
		return nil, err
	}
	outputPath := filepath.Join(subtitleDir, sanitizeDownloadID(opts.ID)+".en.vtt")
	tmpDir, err := os.MkdirTemp(subtitleDir, ".subtitle-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	template := filepath.Join(tmpDir, "subtitle.%(ext)s")
	cmd := ytdlp.New().
		Output(template).
		NoPlaylist().
		SkipDownload().
		IgnoreNoFormatsError().
		WriteSubs().
		WriteAutoSubs().
		SubLangs("en").
		SubFormat("vtt")

	cmd = applyCookieAuth(cmd, opts)

	if _, err := runYtDlpCommand(ctx, cmd, url); err != nil {
		return nil, err
	}
	tmpPath := regularPath(filepath.Join(tmpDir, "subtitle.en.vtt"))
	if tmpPath == "" {
		return nil, nil
	}
	if err := os.Rename(tmpPath, outputPath); err != nil {
		return nil, err
	}
	return []string{outputPath}, nil
}

// FetchVideoMetadata fetches changing video metadata and comments without
// re-downloading media. One yt-dlp call owns the consistent snapshot.
func (y *YtDlpWrapper) FetchVideoMetadata(ctx context.Context, url string, maxComments int, opts Opts) (db.VideoMetadataRefreshResult, error) {
	return y.fetchVideoMetadata(ctx, url, maxComments, opts, "youtube.metadata")
}

// FetchComments is the explicit comments-only API used by manual refresh and
// diagnostics. Normal background refresh uses FetchVideoMetadata.
func (y *YtDlpWrapper) FetchComments(ctx context.Context, url string, maxComments int, opts Opts) ([]db.CommentInput, error) {
	result, err := y.fetchVideoMetadata(ctx, url, maxComments, opts, "youtube.comments")
	return result.Comments, err
}

func (y *YtDlpWrapper) fetchVideoMetadata(ctx context.Context, url string, maxComments int, opts Opts, operation string) (db.VideoMetadataRefreshResult, error) {
	start := time.Now()
	result, err := runYtDlpCommand(ctx, fetchCommentsCommand(maxComments, opts), url)
	if err != nil {
		y.recordYtDlpOperationWithCounts(ctx, operation, url, start, err, opts, 0, 0, 0)
		return db.VideoMetadataRefreshResult{}, fmt.Errorf("yt-dlp metadata: %w", err)
	}

	infos, err := result.GetExtractedInfo()
	if err != nil || len(infos) == 0 {
		if err == nil {
			err = fmt.Errorf("yt-dlp metadata: no results")
		}
		y.recordYtDlpOperationWithCounts(ctx, operation, url, start, err, opts, 0, 0, 0)
		return db.VideoMetadataRefreshResult{}, fmt.Errorf("yt-dlp metadata: no results")
	}
	metadata := videoMetadataRefreshResult(infos[0])
	if metadata.CommentCount != nil && *metadata.CommentCount > 0 && len(metadata.Comments) == 0 {
		err := fmt.Errorf("yt-dlp metadata: expected comments but received none")
		y.recordYtDlpOperationWithCounts(ctx, operation, url, start, err, opts, 0, 0, 0)
		return db.VideoMetadataRefreshResult{}, err
	}
	y.recordYtDlpOperationWithCounts(ctx, operation, url, start, nil, opts, len(metadata.Comments), 0, 0)
	return metadata, nil
}

func videoMetadataRefreshResult(info *ytdlp.ExtractedInfo) db.VideoMetadataRefreshResult {
	var result db.VideoMetadataRefreshResult
	if info == nil {
		return result
	}
	if info.LiveStatus != nil {
		result.LiveStatus = string(*info.LiveStatus)
	}
	if info.ViewCount != nil {
		value := int64(*info.ViewCount)
		result.ViewCount = &value
	}
	if info.LikeCount != nil {
		value := int64(*info.LikeCount)
		result.LikeCount = &value
	}
	if info.CommentCount != nil {
		value := int64(*info.CommentCount)
		result.CommentCount = &value
	}
	for _, c := range info.Chapters {
		if c == nil || c.StartTime == nil || c.EndTime == nil || *c.EndTime <= *c.StartTime {
			continue
		}
		chapter := model.VideoChapter{StartTime: *c.StartTime, EndTime: *c.EndTime}
		if c.Title != nil {
			chapter.Title = *c.Title
		}
		result.Chapters = append(result.Chapters, chapter)
	}
	var out []db.CommentInput
	for _, c := range info.Comments {
		if c == nil {
			continue
		}
		ci := db.CommentInput{}
		if c.ID != nil {
			ci.CommentID = *c.ID
		}
		if c.Text != nil {
			ci.Text = *c.Text
		}
		if c.Author != nil {
			ci.Author = *c.Author
		}
		if c.AuthorID != nil {
			ci.AuthorID = *c.AuthorID
		}
		if c.AuthorThumbnail != nil {
			ci.AuthorThumbnail = *c.AuthorThumbnail
		}
		if c.Timestamp != nil {
			ci.Timestamp = int64(*c.Timestamp)
		}
		if c.LikeCount != nil {
			ci.LikeCount = int(*c.LikeCount)
		}
		if c.Parent != nil && *c.Parent != "root" {
			ci.ParentID = *c.Parent
		}
		if ci.CommentID == "" || ci.Text == "" {
			continue
		}
		out = append(out, ci)
	}
	result.Comments = out
	return result
}

func (y *YtDlpWrapper) recordYtDlpOperationWithCounts(ctx context.Context, operation, url string, start time.Time, err error, opts Opts, items, files int, bytes int64) {
	recordOperation(ctx, y.OperationSink, model.DownloaderOperation{
		Operation:   operation,
		Platform:    platformFromURL(url),
		Subject:     subjectForURL(url),
		Tool:        "yt-dlp",
		StartedAtMs: start.UnixMilli(),
		EndedAtMs:   time.Now().UnixMilli(),
		Status:      statusForError(err),
		ErrorKind:   ClassifyFailure(err, nil, 0).Kind,
		Error:       errorString(err, nil),
		CookieLabel: CookieLabel(opts.Cookies, opts.CookiesFromBrowser),
		ItemCount:   items,
		FileCount:   files,
		MediaCount:  files,
		Bytes:       bytes,
	})
}

// ParseCommentsDumpJSON maps yt-dlp --dump-json output into DB comment rows.
// yt-dlp can emit one JSON object per line; each object may carry comments.
func ParseCommentsDumpJSON(output []byte) ([]db.CommentInput, error) {
	var out []db.CommentInput
	decoder := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(output)))
	for {
		var info struct {
			Comments []map[string]any `json:"comments"`
		}
		if err := decoder.Decode(&info); err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}
		for _, ce := range info.Comments {
			ci := db.CommentInput{
				CommentID:       stringFromCommentField(ce["id"]),
				Author:          stringFromCommentField(ce["author"]),
				AuthorID:        stringFromCommentField(ce["author_id"]),
				AuthorThumbnail: stringFromCommentField(ce["author_thumbnail"]),
				Text:            stringFromCommentField(ce["text"]),
				ParentID:        stringFromCommentField(ce["parent"]),
				LikeCount:       intFromCommentField(ce["like_count"]),
				Timestamp:       int64FromCommentField(ce["timestamp"]),
			}
			if ci.ParentID == "root" {
				ci.ParentID = ""
			}
			if ci.CommentID == "" || ci.CommentID == "<nil>" || ci.Text == "" {
				continue
			}
			out = append(out, ci)
		}
	}
	return out, nil
}

func stringFromCommentField(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return ""
	default:
		return fmt.Sprint(x)
	}
}

func intFromCommentField(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	default:
		return 0
	}
}

func int64FromCommentField(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int:
		return int64(x)
	case int64:
		return x
	case json.Number:
		n, _ := x.Int64()
		return n
	default:
		return 0
	}
}
