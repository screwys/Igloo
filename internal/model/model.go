// Package model defines stored content and client response types.
package model

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Channel represents a subscribed channel across all platforms.
type Channel struct {
	ID           int64
	ChannelID    string
	SourceID     string
	Name         string
	URL          string
	Platform     string
	IsSubscribed bool
	IsStarred    bool
	Quality      string
	LastChecked  *time.Time
	CreatedAt    time.Time
	// Handle is the platform @-style identifier joined from `channel_profiles`.
	// Twitter/TikTok populate this for ~100% of rows; YouTube ~95%. When
	// missing it's "" and the sidebar handle filter simply won't match on
	// this channel's handle (name filter still works). Used for sidebar
	// search so Latin-typed queries can find Japanese/unicode display names.
	Handle string
	// DisplayName is the pretty, human-facing name from `channel_profiles`.
	// For Twitter, 82% of rows have `channels.name == handle` (the handle
	// was stored there at ingest); the real display name is here instead
	// (e.g. "Example Display Name" for @sample_handle_ja). Use
	// ChannelDisplayName() to pick this when non-empty, Name otherwise.
	DisplayName string
	// Per-channel settings live in the `channel_settings` side table;
	// IncludeReposts is surfaced here because the feed enrich path joins
	// it in for retweeter visibility checks. NULL = inherit from global.
	IncludeReposts *bool
	// Computed fields (populated by queries, not stored). AvatarURL is the
	// /api/media/avatar/<channel_id> proxy URL; the cached file lives in the
	// conventional thumbnails/avatars/ disk cache.
	VideoCount int
	AvatarURL  string
}

// MutedAccount is the identity shape shown in settings.
type MutedAccount struct {
	ChannelID string
	Handle    string
	Platform  string
}

// Pager holds pagination state.
type Pager struct {
	Page    int
	PerPage int
	Total   int
}

func (p Pager) Pages() int {
	if p.Total <= 0 {
		return 1
	}
	return (p.Total + p.PerPage - 1) / p.PerPage
}

func (p Pager) HasPrev() bool { return p.Page > 1 }
func (p Pager) HasNext() bool { return p.Page < p.Pages() }
func (p Pager) Offset() int   { return max(0, (p.Page-1)*p.PerPage) }

// DBStats holds aggregate statistics for the sidebar.
type DBStats struct {
	TotalChannels  int
	TotalVideos    int
	TotalFeedItems int
	DatabaseSizeMB float64
}

// ChannelGroup holds a named group of channels for sidebar display.
type ChannelGroup struct {
	Title       string
	GroupID     string
	PlatformKey string
	StarIcon    bool
	Collapsed   bool
	Count       int
	Channels    []Channel
}

// SidebarContext holds all data needed to render the sidebar.
type SidebarContext struct {
	Username           string
	Channels           []Channel
	Groups             []ChannelGroup
	CurrentlyWatching  []Video
	CurrentlyAvailable []Video
	PinnedVideos       []Video
}

// FeedSource is a non-account source that can introduce feed items, such as an
// X list or community. Feed items keep their real author/source handles; this
// model records where the item was discovered.
type FeedSource struct {
	SourceID    string     `json:"source_id"`
	Platform    string     `json:"platform"`
	SourceType  string     `json:"source_type"`
	ExternalID  string     `json:"external_id"`
	Label       string     `json:"label"`
	URL         string     `json:"url"`
	Enabled     bool       `json:"enabled"`
	LastChecked *time.Time `json:"last_checked,omitempty"`
	LastOK      *time.Time `json:"last_ok,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	ItemCount   int        `json:"item_count,omitempty"`
	UnseenCount int        `json:"unseen_count,omitempty"`
}

// Flash holds a flash message with category.
type Flash struct {
	Category string
	Message  string
}

// Video represents stored video/post metadata. Binary availability and storage
// details belong to canonical assets.
type Video struct {
	ID             int64
	VideoID        string
	ChannelID      string
	OwnerKind      string
	MediaOwnerID   string
	MediaOwnerKind string
	Title          string
	Description    string
	Duration       int // seconds
	PublishedAt    *time.Time
	DownloadedAt   time.Time
	Watched        bool
	IsTemp         bool
	IsPinned       bool
	MetadataJSON   string
	// Joined/computed fields
	ChannelName        string
	Platform           string
	IsStarred          bool
	IsSubscribed       bool
	BookmarkCategoryID *int64
	AvatarURL          string
	ThumbnailURL       string
	IsShortForm        bool
	MediaKind          string // video|image|slideshow
	MediaSlideCount    int
	MediaTypes         []string        // image|video per slide for mixed local media
	TaggedAccounts     []RetweeterInfo // accounts tagged in an X post's shown photos
	SourceKind         string          // ""|story
	LiveStatus         string          `json:"-"`
	LiveRoomID         string          `json:"-"`
	LiveViewerCount    int64           `json:"-"`
	PlaybackPosition   float64
	EagerLoad          bool // skip loading="lazy" for above-the-fold images
	NextInLine         bool `json:"-"` // badge next-in-line indicator for player sidebar
	Metadata           *VideoMetadata
	// Repost fields are joined for Moments. A repost-introduced video still
	// appears once; RepostCount tells the UI how many followed sources surfaced it.
	ReposterChannelID        string
	ReposterHandle           string
	ReposterDisplayName      string
	RepostCount              int
	RepostIntroduced         bool
	EffectiveMomentAtMs      int64
	MomentsAllPosition       int64
	MomentsFollowingPosition int64
	StoryState               string
	StoryCount               int
	StoryUnseenCount         int
	StoryFirstVideoID        string
	StoryUnseen              bool
	// DeArrow fields — nullable pointers distinguish "unchecked" from "checked, no data".
	DearrowTitle       *string
	DearrowTitleCasual *string
	DearrowCheckedAtMs *int64
}

// DiscoveryVideo is lightweight external video metadata. It deliberately does
// not imply that canonical media exists; Ready selects the local player only
// after the normal video/asset owners have committed a playable stream.
type DiscoveryVideo struct {
	VideoID            string     `json:"video_id"`
	Title              string     `json:"title"`
	ChannelID          string     `json:"channel_id"`
	ChannelName        string     `json:"channel_name"`
	ChannelHandle      string     `json:"channel_handle,omitempty"`
	ChannelURL         string     `json:"channel_url,omitempty"`
	AvatarURL          string     `json:"avatar_url,omitempty"`
	ThumbnailURL       string     `json:"thumbnail_url"`
	Duration           int        `json:"duration,omitempty"`
	PublishedAt        *time.Time `json:"published_at,omitempty"`
	Source             string     `json:"source"`
	Rank               int        `json:"rank"`
	Ready              bool       `json:"-"`
	DearrowTitle       *string    `json:"-"`
	DearrowTitleCasual *string    `json:"-"`
}

// VideoRepostSource records a followed TikTok account that introduced a TikTok
// post through reposts. It is separate from videos so repost metadata can
// aggregate while the original post remains a single durable row.
type VideoRepostSource struct {
	VideoID             string `json:"video_id"`
	ReposterChannelID   string `json:"reposter_channel_id"`
	ReposterHandle      string `json:"reposter_handle"`
	ReposterDisplayName string `json:"reposter_display_name,omitempty"`
	RepostAuthorLabel   string `json:"repost_author_label,omitempty"`
	RepostedAtMs        int64  `json:"reposted_at_ms"`
	FirstSeenAtMs       int64  `json:"first_seen_at_ms"`
	UpdatedAtMs         int64  `json:"updated_at_ms"`
}

func RepostAuthorLabel(displayName, handle string) string {
	if name := strings.TrimSpace(displayName); name != "" {
		return name
	}
	handle = strings.TrimSpace(handle)
	if handle == "" {
		return ""
	}
	return "@" + strings.TrimPrefix(handle, "@")
}

const (
	StoryStateNone = "none"
	StoryStateSeen = "seen"
	StoryStateNew  = "new"
)

// StoryStatus is the channel-level ring state derived from active own Moments.
type StoryStatus struct {
	ChannelID          string
	State              string
	Count              int
	UnseenCount        int
	LatestAtMs         int64
	FirstVideoID       string
	FirstUnseenVideoID string
}

// StoryChannel is the Stories tab row for a followed TikTok/Instagram channel.
type StoryChannel struct {
	ChannelID          string
	Platform           string
	DisplayName        string
	Handle             string
	AvatarURL          string
	Count              int
	UnseenCount        int
	LatestAtMs         int64
	FirstVideoID       string
	FirstUnseenVideoID string
	State              string
	LiveRoomID         string
	LiveTitle          string
	LiveViewerCount    int64
}

type TikTokLive struct {
	ChannelID    string `json:"channel_id"`
	RoomID       string `json:"room_id"`
	Handle       string `json:"handle"`
	DisplayName  string `json:"display_name"`
	Title        string `json:"title"`
	ThumbnailURL string `json:"thumbnail_url,omitempty"`
	AvatarURL    string `json:"avatar_url"`
	ViewerCount  int64  `json:"viewer_count"`
	ObservedAtMs int64  `json:"observed_at_ms"`
}

// VideoMetadata holds parsed yt-dlp metadata fields.
type VideoMetadata struct {
	ViewCount      int64              `json:"view_count"`
	ViewCountLabel string             `json:"view_count_label"`
	LikeCount      int64              `json:"like_count"`
	LikeCountLabel string             `json:"like_count_label"`
	CommentCount   int64              `json:"comment_count"`
	Duration       int                `json:"duration"`
	Width          int                `json:"width"`
	Height         int                `json:"height"`
	WebpageURL     string             `json:"webpage_url"`
	UploadDate     string             `json:"upload_date"`
	Slides         []json.RawMessage  `json:"slides"`
	VCodec         string             `json:"vcodec"`
	LiveStatus     string             `json:"live_status,omitempty"`
	Coauthors      []InstagramAccount `json:"coauthors"`
	TaggedUsers    []InstagramAccount `json:"tagged_users"`
	Chapters       []VideoChapter     `json:"chapters,omitempty"`
}

// VideoChapter is one entry of yt-dlp's chapters list, in seconds.
type VideoChapter struct {
	StartTime float64 `json:"start_time"`
	EndTime   float64 `json:"end_time"`
	Title     string  `json:"title"`
}

// InstagramAccount is the compact account shape gallery-dl emits for
// collaborator and tagged accounts on Instagram posts.
type InstagramAccount struct {
	Username      string `json:"username"`
	FullName      string `json:"full_name"`
	ProfilePicURL string `json:"profile_pic_url"`
}

// SlideAsMap parses a single slide element into a map.
func (m *VideoMetadata) SlideAsMap(index int) map[string]any {
	if index < 0 || index >= len(m.Slides) {
		return nil
	}
	var s map[string]any
	if err := json.Unmarshal(m.Slides[index], &s); err != nil {
		return nil
	}
	return s
}

// SlidePath returns the "path" field from a slide, or the raw string value.
func (m *VideoMetadata) SlidePath(index int) string {
	if index < 0 || index >= len(m.Slides) {
		return ""
	}
	// Try as map with "path" key
	if s := m.SlideAsMap(index); s != nil {
		if p, ok := s["path"].(string); ok {
			return p
		}
	}
	// Try as bare string
	var s string
	if err := json.Unmarshal(m.Slides[index], &s); err == nil {
		return s
	}
	return ""
}

// Comment represents a video comment.
// JSON field names match Python's get_comments() output for JS compatibility.
// Relative time ("2h ago") is computed client-side from PublishedAt — no
// pre-formatted `time_text` string is carried.
type Comment struct {
	VideoID         string     `json:"video_id"`
	CommentID       string     `json:"id"`
	ParentID        string     `json:"parent"`
	AuthorName      string     `json:"author"`
	AuthorID        string     `json:"author_id"`
	AuthorThumbnail string     `json:"author_thumbnail"`
	Text            string     `json:"text"`
	LikeCount       int        `json:"like_count"`
	PublishedAt     *time.Time `json:"-"`
	PublishedAtMs   int64      `json:"published_at"` // unix millis (0 when unknown)
	Platform        string     `json:"platform"`
	FetchedAt       time.Time  `json:"-"`
}

// SetPublishedAtMs populates the unix-millis field from PublishedAt.
func (c *Comment) SetPublishedAtMs() {
	if c.PublishedAt != nil {
		c.PublishedAtMs = c.PublishedAt.UnixMilli()
	} else {
		c.PublishedAtMs = 0
	}
}

// ParseMetadata parses the MetadataJSON field into a VideoMetadata struct.
func (v *Video) ParseMetadata() *VideoMetadata {
	if v.Metadata != nil {
		return v.Metadata
	}
	if v.MetadataJSON == "" {
		return nil
	}
	var m VideoMetadata
	if err := json.Unmarshal([]byte(v.MetadataJSON), &m); err != nil {
		return nil
	}
	v.Metadata = &m
	return &m
}

// EnrichForCard populates computed fields for template rendering.
func (v *Video) EnrichForCard() {
	mediaOwnerID := v.VideoID
	mediaOwnerKind := v.OwnerKind
	if v.MediaOwnerID != "" {
		mediaOwnerID = v.MediaOwnerID
	}
	if v.MediaOwnerKind != "" {
		mediaOwnerKind = v.MediaOwnerKind
	}
	v.ThumbnailURL = "/api/media/thumbnail/" + mediaOwnerID
	if mediaOwnerKind == "tweet" {
		v.ThumbnailURL += "?owner_kind=tweet"
	}
	if v.ChannelID != "" {
		v.AvatarURL = "/api/media/avatar/" + v.ChannelID
	}

	if m := v.ParseMetadata(); m != nil {
		if v.LiveStatus == "" {
			v.LiveStatus = m.LiveStatus
		}
		if m.Duration > 0 && m.Duration <= 90 {
			v.IsShortForm = true
		}
		if m.Width > 0 && m.Height > 0 && float64(m.Height)/float64(m.Width) > 1.3 {
			v.IsShortForm = true
		}
	}

	// Clean up placeholder titles like "X post 12345"
	if xPostPlaceholder.MatchString(v.Title) {
		if v.Description != "" {
			v.Title = v.Description
		} else {
			v.Title = ""
		}
	}
}

var xPostPlaceholder = regexp.MustCompile(`(?i)^x\s+post\s+'?\d+'?$`)

func isImagePath(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg", ".png", ".webp":
		return true
	}
	return false
}

// StripVideoMetadata keeps only the fields used by VideoMetadata, dropping
// all other yt-dlp dump fields (formats, thumbnails, http_headers, etc.).
func StripVideoMetadata(raw map[string]any) map[string]any {
	if raw == nil {
		return nil
	}
	keep := []string{
		"live_status",
		"duration", "width", "height", "vcodec",
		"view_count", "view_count_label", "like_count", "like_count_label", "comment_count", "webpage_url", "upload_date", "slides",
		"coauthors", "tagged_users", "chapters",
	}
	stripped := make(map[string]any, len(keep))
	for _, k := range keep {
		if v, ok := raw[k]; ok {
			stripped[k] = v
		}
	}
	if len(stripped) == 0 {
		return nil
	}
	return stripped
}

// ComputeMediaKind determines media_kind and slide_count from metadata and file path.
func ComputeMediaKind(meta *VideoMetadata, filePath string) (string, int) {
	if meta != nil {
		if len(meta.Slides) > 1 {
			return "slideshow", len(meta.Slides)
		}
		if meta.Duration == 0 && len(meta.Slides) == 1 {
			return "image", 1
		}
		if meta.Duration == 0 && len(meta.Slides) == 0 && isImagePath(filePath) {
			return "image", 1
		}
	}
	if isImagePath(filePath) {
		return "image", 1
	}
	return "video", 0
}

// MediaMode is the canonical display mode for Android media rendering.
func MediaMode(mediaKind string, slideCount int) string {
	kind := strings.ToLower(strings.TrimSpace(mediaKind))
	switch {
	case slideCount > 1 || kind == "slideshow":
		return "slideshow"
	case kind == "image" || kind == "photo":
		return "image"
	default:
		return "video"
	}
}

// FeedItem represents an X/Twitter post from X ingest.
type FeedItem struct {
	TweetID                  string
	SourceHandle             string
	SourceChannelID          string
	AuthorHandle             string
	AuthorDisplayName        string
	AuthorAvatarURL          string
	AuthorAccountRegion      string
	AuthorAccountDetailsJSON string
	BodyText                 string
	ArticleTitle             string
	PollJSON                 string
	CommunityNote            string
	Lang                     string
	IsRetweet                bool
	RetweetedByHandle        string
	RetweetedByDisplayName   string
	QuoteTweetID             string
	QuoteAuthorHandle        string
	QuoteAuthorDisplayName   string
	QuoteAuthorAvatarURL     string
	QuoteAccountRegion       string
	QuoteAccountDetailsJSON  string
	QuoteBodyText            string
	QuoteArticleTitle        string
	QuotePollJSON            string
	QuoteCommunityNote       string
	QuoteLang                string
	QuoteMediaJSON           string
	MediaJSON                string
	CanonicalURL             string
	ReplyToHandle            string
	ReplyToStatus            string
	IsReply                  bool
	IsGhost                  bool
	QuotePublishedAt         *time.Time
	Views                    int64
	Likes                    int64
	Retweets                 int64
	PublishedAt              *time.Time
	FetchedAt                time.Time
	ContentHash              string
	CanonicalTweetID         string
	// Parsed at runtime
	Media          []MediaRef
	QuoteMedia     []MediaRef
	MentionHandles []string
	// Persisted role identities. Enrichment may attach follow/star state, but
	// these IDs are assigned transactionally when the feed row is ingested.
	ChannelID         string
	ReposterChannelID string
	QuoteChannelID    string
	ReplyChannelID    string
	// Enrichment fields (populated by feed.Enrich, not DB)
	IsLiked              bool
	IsSeen               bool
	IsBookmarked         bool
	QuoteIsLiked         bool
	QuoteIsBookmarked    bool
	ChannelIsFollowed    bool
	ChannelIsStarred     bool
	FollowTargetFollowed bool // whether the follow-button target is already followed (not inherited)
	QuoteChannelFollowed bool
	// ThreadChain is conversation-chain presentation data, ordered root → parent.
	// The leaf (this FeedItem itself) is NOT included. Populated by
	// feed.EnrichFeedItems for replies.
	ThreadChain []FeedItem
	// Thread totals cover the full stored reply tree, including sibling branches
	// omitted from the inline preview.
	ThreadPostCount   int
	ThreadPeopleCount int
	// ThreadDepth is presentation metadata for full thread views. Root posts are
	// depth 0; direct replies are depth 1.
	ThreadDepth int
	// Media enrichment
	MediaKind            string // video|image|slideshow
	MediaSlideCount      int
	MediaStatus          string // ready|pending|failed|pruned|cdn
	MediaPending         bool   `json:"-"`
	MediaStreamURL       string
	MediaPreviewURL      string
	MediaSlideURLs       []string
	QuoteMediaStreamURL  string
	QuoteMediaPreviewURL string
	QuoteMediaSlideURLs  []string
	QuoteMediaPending    bool `json:"-"`
	QuoteCanonicalURL    string
	// Translation
	BodyTranslation  string
	BodySourceLang   string
	QuoteTranslation string
	QuoteSourceLang  string
	// Ranking
	AlgoInterestScore float64
	AlgoFlags         map[string]any
	// Retweet grouping
	Retweeters []RetweeterInfo
}

// RetweeterInfo represents a retweeter or tagged account.
type RetweeterInfo struct {
	Handle      string `json:"handle"`
	DisplayName string `json:"display_name"`
	ChannelID   string `json:"channel_id"`
	AvatarURL   string `json:"avatar_url"`
	IsTagged    bool   `json:"is_tagged"`
}

// MediaRef represents a single media item (photo/video/gif).
type MediaRef struct {
	URL          string `json:"url"`
	Type         string `json:"type"`
	ThumbnailURL string `json:"thumbnail_url"`
	AltText      string `json:"alt_text"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	// Tagged lists the accounts tagged in an X photo.
	Tagged []MediaTag `json:"tagged,omitempty"`
}

// MediaTag is an account tagged in a photo.
type MediaTag struct {
	Handle string `json:"handle"`
	Name   string `json:"name,omitempty"`
}

// FeedLike represents a liked post projected from canonical feed content.
type FeedLike struct {
	TweetID           string
	LikedAt           time.Time
	SourceHandle      string
	AuthorHandle      string
	AuthorDisplayName string
	Link              string
	CanonicalXLink    string
	BodyText          string
	PublishedAt       *time.Time
	MediaURL          string
	AvatarURL         string
	MediaJSON         string
	Platform          string
	QuotePayloadJSON  string
}

// IngestState tracks per-handle X fetch health.
type IngestState struct {
	Handle         string
	FailCount      int
	NextRetryAt    float64 // unix timestamp
	LastSuccessAt  float64
	LastAttemptAt  float64
	LastError      string
	LastHTTPStatus int
	AvgLatencyMs   float64
	UpdatedAt      time.Time
}

// ParseMedia parses MediaJSON into the Media slice.
func (f *FeedItem) ParseMedia() {
	if f.MediaJSON != "" && f.Media == nil {
		_ = json.Unmarshal([]byte(f.MediaJSON), &f.Media)
	}
	if f.QuoteMediaJSON != "" && f.QuoteMedia == nil {
		_ = json.Unmarshal([]byte(f.QuoteMediaJSON), &f.QuoteMedia)
	}
}

// MediaJSONTaggedAccounts lists the accounts tagged in stored media JSON.
func MediaJSONTaggedAccounts(mediaJSON string) []RetweeterInfo {
	if !strings.Contains(mediaJSON, `"tagged"`) {
		return nil
	}
	var media []MediaRef
	if json.Unmarshal([]byte(mediaJSON), &media) != nil {
		return nil
	}
	return MediaTaggedAccounts(media)
}

// MediaTaggedAccounts lists the accounts tagged across a post's photos.
func MediaTaggedAccounts(media []MediaRef) []RetweeterInfo {
	var accounts []RetweeterInfo
	seen := make(map[string]bool)
	for _, ref := range media {
		for _, tag := range ref.Tagged {
			key := strings.ToLower(tag.Handle)
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			channelID := TwitterChannelIDFromHandle(tag.Handle)
			accounts = append(accounts, RetweeterInfo{
				Handle:      tag.Handle,
				DisplayName: tag.Name,
				ChannelID:   channelID,
				AvatarURL:   "/api/media/avatar/" + channelID,
				IsTagged:    true,
			})
		}
	}
	return accounts
}

// NewPosterAvatar represents one unique new poster surfaced in the
// feed "new posts" bar avatar stack.
type NewPosterAvatar struct {
	AuthorHandle      string
	AuthorDisplayName string
	AuthorAvatarURL   string
}

// FeedCursor holds cursor state for keyset pagination.
// BeforePublishedAtMs is unix milliseconds (0 means "no filter").
type FeedCursor struct {
	BeforePublishedAtMs int64
	BeforeTweetID       string
}

// ParseFeedCursor parses a cursor token "<millis>|<tweet_id>" into components.
// Falls back to parsing legacy "YYYY-MM-DD HH:MM:SS" style timestamps into
// millis so cursors emitted by older clients still resolve.
func ParseFeedCursor(token string) FeedCursor {
	if token == "" {
		return FeedCursor{}
	}
	parts := strings.SplitN(token, "|", 2)
	first := parts[0]
	var tweetID string
	if len(parts) == 2 {
		tweetID = parts[1]
	}
	if n, err := strconv.ParseInt(first, 10, 64); err == nil {
		return FeedCursor{BeforePublishedAtMs: n, BeforeTweetID: tweetID}
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05Z",
		time.RFC3339,
	} {
		if t, err := time.Parse(layout, first); err == nil {
			return FeedCursor{BeforePublishedAtMs: t.UnixMilli(), BeforeTweetID: tweetID}
		}
	}
	return FeedCursor{BeforeTweetID: tweetID}
}
