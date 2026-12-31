package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/screwys/igloo/internal/db"
	"github.com/screwys/igloo/internal/download"
	"github.com/screwys/igloo/internal/model"
)

func TestYouTubeDiscoveryDoesNotRetryUsablePartialWindow(t *testing.T) {
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	script := `#!/bin/sh
printf 'call\n' >> "$IGLOO_YTDLP_CALLS"
printf '{"_type":"url","id":"sample_partial","title":"Partial item"}\n'
printf 'source stopped before the full window was read\n' >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(bin, "yt-dlp"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	database := newTestWorkerDB(t)
	// Opening the database moves common tool folders ahead of PATH, so add the fake tool afterwards.
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("IGLOO_YTDLP_CALLS", calls)

	if err := database.SetSetting("youtube_broadcasts_enabled", "false"); err != nil {
		t.Fatal(err)
	}
	if err := database.SetSetting("youtube_check_replays", "false"); err != nil {
		t.Fatal(err)
	}
	if err := database.ExecRaw(`
		INSERT INTO channels (channel_id, name, url, platform, created_at)
		VALUES ('youtube_sample_source', 'Sample Source',
		        'https://www.youtube.com/channel/UCEXAMPLE000000000000001', 'youtube', 1)
	`); err != nil {
		t.Fatal(err)
	}
	manager := &Manager{
		db:         database,
		downloader: &download.Downloader{YtDlp: &download.YtDlpWrapper{}},
	}
	_, _ = manager.checkChannel(context.Background(), model.Channel{
		ChannelID: "youtube_sample_source",
		Platform:  "youtube",
		URL:       "https://www.youtube.com/channel/UCEXAMPLE000000000000001",
	})
	rawCalls, readErr := os.ReadFile(calls)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(rawCalls) != "call\n" {
		t.Fatalf("yt-dlp calls = %q, want one call", rawCalls)
	}
}

func TestSuccessfulEmptyInstagramCheckPreservesExistingWindow(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gallery-dl"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	database := newTestWorkerDB(t)
	// Opening the database moves common tool folders ahead of PATH, so add the fake tool afterwards.
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	const sourceID = "instagram_sample_source"
	if err := database.ExecRaw(`INSERT INTO channels (channel_id, source_id, name, url, platform, created_at)
		VALUES ($1, 'sample_source', 'Sample Source',
		        'https://www.instagram.com/sample_source/', 'instagram', 1)`, sourceID); err != nil {
		t.Fatal(err)
	}
	if err := database.ExecRaw(`INSERT INTO channel_follows (channel_id, followed_at) VALUES ($1, 1)`, sourceID); err != nil {
		t.Fatal(err)
	}
	manager := &Manager{
		db:         database,
		cfg:        testCfg(t.TempDir()),
		downloader: &download.Downloader{GalleryDL: &download.GalleryDLWrapper{}},
	}
	channel := model.Channel{
		ChannelID: sourceID,
		SourceID:  "sample_source",
		Name:      "Sample Source",
		Platform:  "instagram",
		URL:       "https://www.instagram.com/sample_source/",
	}
	if _, err := manager.reconcileSourceWindow(channel, download.SourceWindow{
		Component: download.SourceComponentPosts,
		Complete:  true,
		Refs:      []download.VideoRef{{VideoID: "instagram_post_sample"}},
	}); err != nil {
		t.Fatal(err)
	}

	snapshot, err := manager.checkChannel(context.Background(), channel)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.applyDiscoverySnapshot(channel, snapshot); err != nil {
		t.Fatal(err)
	}
	items := desireWindow(t, database, sourceID, download.SourceComponentPosts)
	if got := fmt.Sprint(desireIDs(items)); got != "[instagram_post_sample]" {
		t.Fatalf("posts after empty Instagram check = %s", got)
	}
}

func TestInstagramDiscoveryUsesDetailedProfileSetting(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			bin := t.TempDir()
			calls := filepath.Join(bin, "calls")
			script := `#!/bin/sh
printf 'call\n' >> "$IGLOO_INSTAGRAM_CALLS"
for arg in "$@"; do
  case "$arg" in
    extractor.instagram.user-strategy=*) strategy="$arg" ;;
  esac
done
case "$strategy" in
  extractor.instagram.user-strategy=info,search,web)
    printf '[2, "", {"username":"sample_source","post_shortcode":"sample_post","user":{"username":"sample_source","biography":"Profile biography","external_url":"https://example.com","count_followed":42,"count_follow":7,"profile_pic_url_hd":"https://cdn.example/avatar.jpg"}}]\n'
    ;;
  extractor.instagram.user-strategy=search,web)
    printf '[2, "", {"username":"sample_source","post_shortcode":"sample_post","user":{"username":"sample_source","full_name":"Sample Source"}}]\n'
    ;;
  *) exit 2 ;;
esac
`
			if err := os.WriteFile(filepath.Join(bin, "gallery-dl"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			database := newTestWorkerDB(t)
			// Opening the database moves common tool folders ahead of PATH, so add the fake tool afterwards.
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("IGLOO_INSTAGRAM_CALLS", calls)
			if err := database.SetSetting("instagram_profile_details", fmt.Sprint(enabled)); err != nil {
				t.Fatal(err)
			}
			if err := database.SetSetting("instagram_include_tagged_default", "false"); err != nil {
				t.Fatal(err)
			}
			manager := &Manager{
				db: database, cfg: testCfg(t.TempDir()),
				downloader: &download.Downloader{GalleryDL: &download.GalleryDLWrapper{}},
			}
			snapshot, err := manager.checkChannel(context.Background(), model.Channel{
				ChannelID: "instagram_sample_source", SourceID: "sample_source", Platform: "instagram",
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, window := range snapshot.Windows[:2] {
				profile := window.Profile
				if !window.Complete || profile == nil || profile.ChannelID != "instagram_sample_source" {
					t.Fatalf("source profile missing: %+v", window)
				}
				if enabled {
					if profile.Bio != "Profile biography" || profile.Website != "https://example.com" || profile.Followers != 42 || profile.Following != 7 || profile.AvatarURL != "https://cdn.example/avatar.jpg" {
						t.Fatalf("detailed profile metadata lost: %+v", profile)
					}
				} else if profile.Bio != "" || profile.DisplayName != "Sample Source" {
					t.Fatalf("basic profile metadata changed: %+v", profile)
				}
			}
			rawCalls, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			if string(rawCalls) != "call\ncall\n" {
				t.Fatalf("gallery-dl calls = %q, want existing reels and posts discovery only", rawCalls)
			}
		})
	}
}

func TestYouTubeDiscoveryIncludesMemberOnlyVideosOnlyWhenEnabled(t *testing.T) {
	bin := t.TempDir()
	script := `#!/bin/sh
printf '{"_type":"url","id":"sample_public","title":"Public item","availability":"public"}\n'
printf '{"_type":"url","id":"sample_member","title":"Member item","availability":"subscriber_only"}\n'
`
	if err := os.WriteFile(filepath.Join(bin, "yt-dlp"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	database := newTestWorkerDB(t)
	// Opening the database moves common tool folders ahead of PATH, so add the fake tool afterwards.
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	manager := &Manager{
		db:         database,
		downloader: &download.Downloader{YtDlp: &download.YtDlpWrapper{}},
	}
	channel := model.Channel{
		ChannelID: "youtube_sample_source",
		Platform:  "youtube",
		URL:       "https://www.youtube.com/channel/UCEXAMPLE000000000000001",
	}
	if err := database.ExecRaw(`
		INSERT INTO channels (channel_id, name, url, platform, created_at)
		VALUES ($1, 'Sample Source', $2, 'youtube', 1)
	`, channel.ChannelID, channel.URL); err != nil {
		t.Fatal(err)
	}

	snapshot, err := manager.checkChannel(context.Background(), channel)
	if err != nil {
		t.Fatalf("default YouTube discovery: %v", err)
	}
	refs := snapshot.FlattenRefs(0)
	if len(refs) != 1 || refs[0].VideoID != "sample_public" {
		t.Fatalf("default YouTube refs = %#v", refs)
	}

	if err := database.SetSetting("youtube_include_member_only", "true"); err != nil {
		t.Fatal(err)
	}
	snapshot, err = manager.checkChannel(context.Background(), channel)
	if err != nil {
		t.Fatalf("enabled YouTube discovery: %v", err)
	}
	refs = snapshot.FlattenRefs(0)
	if len(refs) != 2 || refs[1].VideoID != "sample_member" {
		t.Fatalf("enabled YouTube refs = %#v", refs)
	}

	if err := database.UpdateChannelSettings(channel.ChannelID, map[string]any{"include_member_only": 0}); err != nil {
		t.Fatal(err)
	}
	snapshot, err = manager.checkChannel(context.Background(), channel)
	if err != nil {
		t.Fatalf("disabled channel override discovery: %v", err)
	}
	refs = snapshot.FlattenRefs(0)
	if len(refs) != 1 || refs[0].VideoID != "sample_public" {
		t.Fatalf("disabled channel override refs = %#v", refs)
	}

	if err := database.SetSetting("youtube_include_member_only", "false"); err != nil {
		t.Fatal(err)
	}
	if err := database.UpdateChannelSettings(channel.ChannelID, map[string]any{"include_member_only": 1}); err != nil {
		t.Fatal(err)
	}
	snapshot, err = manager.checkChannel(context.Background(), channel)
	if err != nil {
		t.Fatalf("enabled channel override discovery: %v", err)
	}
	refs = snapshot.FlattenRefs(0)
	if len(refs) != 2 || refs[1].VideoID != "sample_member" {
		t.Fatalf("enabled channel override refs = %#v", refs)
	}
}

func TestDiscoveryReadyAtSpacesPlatformChecksAcrossCycle(t *testing.T) {
	checked := time.Unix(100, 0)
	lastStart := time.Unix(135, 0)
	channel := model.Channel{LastChecked: &checked}

	got := discoveryReadyAt(channel, 4, 10*time.Second, lastStart)
	want := time.Unix(145, 0)
	if !got.Equal(want) {
		t.Fatalf("ready at = %s, want %s", got, want)
	}

	channel.LastChecked = nil
	got = discoveryReadyAt(channel, 4, 10*time.Second, lastStart)
	if !got.Equal(want) {
		t.Fatalf("never-checked channel ready at = %s, want start spacing %s", got, want)
	}
}

func TestFailedReconcileStillRotatesDiscoveryChannel(t *testing.T) {
	database := newTestWorkerDB(t)
	if err := database.ExecRaw(`
		INSERT INTO channels (channel_id, name, platform, last_checked, created_at)
		VALUES
			('youtube_sample_first', 'First', 'youtube', 1, 1),
			('youtube_sample_second', 'Second', 'youtube', 2, 1);
		INSERT INTO channel_follows (channel_id, followed_at)
		VALUES
			('youtube_sample_first', 1),
			('youtube_sample_second', 1)
	`); err != nil {
		t.Fatal(err)
	}
	manager := &Manager{db: database, cfg: testCfg(t.TempDir())}
	channel := model.Channel{ChannelID: "youtube_sample_first", Name: "First", Platform: "youtube"}
	snapshot := download.SourceSnapshot{Windows: []download.SourceWindow{
		{Component: "uploads", Complete: true},
		{Component: "uploads", Complete: true},
	}}

	if _, err := manager.applyDiscoverySnapshot(channel, snapshot); err == nil {
		t.Fatal("duplicate source component unexpectedly reconciled")
	}
	next, count, err := database.NextSubscribedChannel("youtube")
	if err != nil {
		t.Fatal(err)
	}
	if next == nil || next.ChannelID != "youtube_sample_second" || count != 2 {
		t.Fatalf("next channel = %+v, count = %d", next, count)
	}
}

func TestCompleteMultiComponentSnapshotKeepsTimestampFreeNewHeadAtLimit(t *testing.T) {
	database := newTestWorkerDB(t)
	const sourceID = "instagram_sample_source"
	if err := database.ExecRaw(`INSERT INTO channels (channel_id, source_id, name, url, platform, created_at)
		VALUES ($1, 'sample_source', 'Sample Source', 'https://www.instagram.com/sample_source/', 'instagram', 1)`, sourceID); err != nil {
		t.Fatalf("seed source: %v", err)
	}
	if err := database.ExecRaw(`INSERT INTO channel_follows (channel_id, followed_at) VALUES ($1, 1)`, sourceID); err != nil {
		t.Fatalf("seed source: %v", err)
	}
	if err := database.SetSetting("instagram_max_videos", "1"); err != nil {
		t.Fatalf("set retention limit: %v", err)
	}
	manager := &Manager{db: database, cfg: testCfg(t.TempDir())}
	channel := model.Channel{ChannelID: sourceID, Name: "Sample Source", Platform: "instagram"}
	if _, err := manager.reconcileSourceSnapshot(channel, download.SourceSnapshot{Windows: []download.SourceWindow{{
		Component: download.SourceComponentPosts,
		Complete:  true,
		Refs:      []download.VideoRef{{VideoID: "instagram_sample_old", PublishedAtMs: 100}},
	}}}); err != nil {
		t.Fatalf("seed old head: %v", err)
	}
	multi := download.SourceSnapshot{Windows: []download.SourceWindow{
		{Component: download.SourceComponentReels, Complete: true, Refs: []download.VideoRef{{VideoID: "instagram_sample_new"}}},
		{Component: download.SourceComponentPosts, Complete: true, Refs: []download.VideoRef{{VideoID: "instagram_sample_old", PublishedAtMs: 100}}},
	}}
	for pass := 1; pass <= 2; pass++ {
		if _, err := manager.reconcileSourceSnapshot(channel, multi); err != nil {
			t.Fatalf("reconcile multi-component snapshot pass %d: %v", pass, err)
		}
	}
	if got := desireIDs(desireWindow(t, database, sourceID, download.SourceComponentReels)); fmt.Sprint(got) != "[instagram_sample_new]" {
		t.Fatalf("retained reels = %v", got)
	}
	if got := desireWindow(t, database, sourceID, download.SourceComponentPosts); len(got) != 0 {
		t.Fatalf("older timestamped post survived global limit: %#v", got)
	}
}

func TestInitialMultiComponentRetentionUsesContentTime(t *testing.T) {
	database := newTestWorkerDB(t)
	const sourceID = "instagram_sample_source"
	if err := database.ExecRaw(`INSERT INTO channels (channel_id, source_id, name, url, platform, created_at)
		VALUES ($1, 'sample_source', 'Sample Source', 'https://www.instagram.com/sample_source/', 'instagram', 1)`, sourceID); err != nil {
		t.Fatal(err)
	}
	if err := database.ExecRaw(`INSERT INTO channel_follows (channel_id, followed_at) VALUES ($1, 1)`, sourceID); err != nil {
		t.Fatal(err)
	}
	if err := database.SetSetting("instagram_max_videos", "1"); err != nil {
		t.Fatal(err)
	}
	manager := &Manager{db: database, cfg: testCfg(t.TempDir())}
	channel := model.Channel{ChannelID: sourceID, Name: "Sample Source", Platform: "instagram"}
	if _, err := manager.reconcileSourceSnapshot(channel, download.SourceSnapshot{Windows: []download.SourceWindow{
		{Component: download.SourceComponentReels, Complete: true, Refs: []download.VideoRef{{VideoID: "instagram_sample_new", PublishedAtMs: 200}}},
		{Component: download.SourceComponentPosts, Complete: true, Refs: []download.VideoRef{{VideoID: "instagram_sample_old", PublishedAtMs: 100}}},
	}}); err != nil {
		t.Fatal(err)
	}
	if got := desireIDs(desireWindow(t, database, sourceID, download.SourceComponentReels)); fmt.Sprint(got) != "[instagram_sample_new]" {
		t.Fatalf("newer component item = %v", got)
	}
	if got := desireWindow(t, database, sourceID, download.SourceComponentPosts); len(got) != 0 {
		t.Fatalf("older later component survived: %#v", got)
	}
}

func TestRepostRetentionDoesNotDisplaceAuthoredMoments(t *testing.T) {
	database := newTestWorkerDB(t)
	const sourceID = "tiktok_sample_source"
	if err := database.ExecRaw(`INSERT INTO channels (channel_id, source_id, name, platform, created_at)
		VALUES ($1, 'sample_source', 'Sample Source', 'tiktok', 1)`, sourceID); err != nil {
		t.Fatal(err)
	}
	if err := database.ExecRaw(`INSERT INTO channel_follows (channel_id, followed_at) VALUES ($1, 1)`, sourceID); err != nil {
		t.Fatal(err)
	}
	if err := database.SetSetting("shorts_max_videos", "3"); err != nil {
		t.Fatal(err)
	}
	if err := database.SetSetting("tiktok_repost_max_videos", "2"); err != nil {
		t.Fatal(err)
	}

	manager := &Manager{db: database, cfg: testCfg(t.TempDir()), profileKick: make(chan struct{}, 1)}
	channel := model.Channel{ChannelID: sourceID, Name: "Sample Source", Platform: "tiktok"}
	if _, err := manager.reconcileSourceSnapshot(channel, download.SourceSnapshot{Windows: []download.SourceWindow{
		{Component: download.SourceComponentDirect, Complete: true, Refs: []download.VideoRef{
			{VideoID: "sample_authored_new", PublishedAtMs: 300},
			{VideoID: "sample_authored_kept", PublishedAtMs: 200},
			{VideoID: "sample_authored_old", PublishedAtMs: 100},
		}},
		{Component: sourceComponentReposts, Complete: true, Refs: []download.VideoRef{
			{VideoID: "sample_repost_new", ChannelID: "tiktok_sample_author_new", AuthorHandle: "sample_author_new", RepostedAtMs: 500},
			{VideoID: "sample_repost_old", ChannelID: "tiktok_sample_author_old", AuthorHandle: "sample_author_old", RepostedAtMs: 400},
		}},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetSetting("shorts_max_videos", "2"); err != nil {
		t.Fatal(err)
	}
	if err := database.SetSetting("tiktok_repost_max_videos", "1"); err != nil {
		t.Fatal(err)
	}
	if err := manager.enforceVideoRetentionForChannel(t.Context(), sourceID); err != nil {
		t.Fatal(err)
	}

	if got := desireIDs(desireWindow(t, database, sourceID, download.SourceComponentDirect)); fmt.Sprint(got) != "[sample_authored_new sample_authored_kept]" {
		t.Fatalf("authored retention = %v", got)
	}
	if got := desireIDs(desireWindow(t, database, sourceID, sourceComponentReposts)); fmt.Sprint(got) != "[sample_repost_new]" {
		t.Fatalf("repost retention = %v", got)
	}
}

func TestFetchedRepostCannotEnterAnotherSourceWindow(t *testing.T) {
	database := newTestWorkerDB(t)
	const (
		firstSource  = "tiktok_sample_first"
		secondSource = "tiktok_sample_second"
		videoID      = "sample_video"
	)
	if err := database.ExecRaw(`INSERT INTO channels (channel_id, source_id, name, platform, created_at) VALUES
			($1, 'sample_first', 'Sample First', 'tiktok', 1),
			($2, 'sample_second', 'Sample Second', 'tiktok', 1)`, firstSource, secondSource); err != nil {
		t.Fatal(err)
	}
	if err := database.ExecRaw(`INSERT INTO channel_follows (channel_id, followed_at) VALUES ($1, 1), ($2, 1)`, firstSource, secondSource); err != nil {
		t.Fatal(err)
	}
	if err := database.SetSetting("tiktok_repost_max_videos", "15"); err != nil {
		t.Fatal(err)
	}
	manager := &Manager{db: database, cfg: testCfg(t.TempDir()), profileKick: make(chan struct{}, 1)}
	ref := download.VideoRef{
		VideoID: videoID, ChannelID: "tiktok_sample_author", AuthorHandle: "sample_author",
		IsRepost: true, RepostedAtMs: 100,
	}
	reconcile := func(sourceID string, refs []download.VideoRef) {
		t.Helper()
		channel := model.Channel{ChannelID: sourceID, Name: sourceID, Platform: "tiktok"}
		if _, err := manager.reconcileSourceSnapshot(channel, download.SourceSnapshot{Windows: []download.SourceWindow{{
			Component: sourceComponentReposts,
			Complete:  true,
			Refs:      refs,
		}}}); err != nil {
			t.Fatalf("reconcile %s: %v", sourceID, err)
		}
	}

	reconcile(firstSource, []download.VideoRef{ref})
	if err := database.ExecRaw(`
		INSERT INTO video_fetch_history (video_id, fetched_at_ms) VALUES ($1, 200)
	`, videoID); err != nil {
		t.Fatal(err)
	}
	reconcile(firstSource, []download.VideoRef{ref})
	if got := desireIDs(desireWindow(t, database, firstSource, sourceComponentReposts)); fmt.Sprint(got) != "[sample_video]" {
		t.Fatalf("active source lost fetched item: %v", got)
	}

	reconcile(secondSource, []download.VideoRef{ref})
	if got := desireWindow(t, database, secondSource, sourceComponentReposts); len(got) != 0 {
		t.Fatalf("second source reintroduced fetched item: %#v", got)
	}
	rows, err := database.GetVideoRepostSources(videoID)
	if err != nil || len(rows) != 1 || rows[0].ReposterChannelID != firstSource {
		t.Fatalf("repost provenance = %#v, err=%v", rows, err)
	}

	reconcile(firstSource, nil)
	reconcile(firstSource, []download.VideoRef{ref})
	if got := desireWindow(t, database, firstSource, sourceComponentReposts); len(got) != 0 {
		t.Fatalf("expired source reintroduced fetched item: %#v", got)
	}
}

func TestStoryDesiresStayCurrentOutsideVideoLimit(t *testing.T) {
	database := newTestWorkerDB(t)
	const sourceID = "tiktok_sample_source"
	if err := database.ExecRaw(`INSERT INTO channels (channel_id, source_id, name, url, platform, created_at)
		VALUES ($1, 'sample_source', 'Sample Source', 'https://www.tiktok.com/@sample_source', 'tiktok', 1)`, sourceID); err != nil {
		t.Fatal(err)
	}
	if err := database.ExecRaw(`INSERT INTO channel_follows (channel_id, followed_at) VALUES ($1, 1)`, sourceID); err != nil {
		t.Fatal(err)
	}
	if err := database.SetSetting("shorts_max_videos", "1"); err != nil {
		t.Fatal(err)
	}
	stories := make([]download.VideoRef, nativeStoryFetchLimit+5)
	for index := range stories {
		stories[index] = download.VideoRef{
			VideoID:       fmt.Sprintf("tiktok_story_%d", 1000+index),
			PublishedAtMs: int64(10_000 - index),
		}
	}
	manager := &Manager{db: database, cfg: testCfg(t.TempDir())}
	channel := model.Channel{ChannelID: sourceID, Name: "Sample Source", Platform: "tiktok"}
	if _, err := manager.reconcileSourceSnapshot(channel, download.SourceSnapshot{Windows: []download.SourceWindow{
		{Component: download.SourceComponentDirect, Complete: true, Refs: []download.VideoRef{
			{VideoID: "sample_new", PublishedAtMs: 200},
			{VideoID: "sample_old", PublishedAtMs: 100},
		}},
		{Component: sourceComponentStories, Complete: true, Refs: stories},
	}}); err != nil {
		t.Fatal(err)
	}

	if got := desireIDs(desireWindow(t, database, sourceID, download.SourceComponentDirect)); fmt.Sprint(got) != "[sample_new]" {
		t.Fatalf("bounded regular window = %v", got)
	}
	storyItems := desireWindow(t, database, sourceID, sourceComponentStories)
	if len(storyItems) != nativeStoryFetchLimit {
		t.Fatalf("story window size = %d, want %d", len(storyItems), nativeStoryFetchLimit)
	}
	for _, item := range storyItems {
		if item.Lane != db.DownloadLaneCurrent {
			t.Fatalf("story %s lane = %q, want current", item.VideoID, item.Lane)
		}
	}
	if err := database.EnforceVideoDesireLimits(sourceID, 1, 15); err != nil {
		t.Fatal(err)
	}
	if got := len(desireWindow(t, database, sourceID, sourceComponentStories)); got != nativeStoryFetchLimit {
		t.Fatalf("normal retention reduced story window to %d", got)
	}
}

func TestIdenticalTimestampFreeComponentsDoNotOscillateAtLimit(t *testing.T) {
	database := newTestWorkerDB(t)
	const sourceID = "instagram_sample_source"
	if err := database.ExecRaw(`INSERT INTO channels (channel_id, source_id, name, platform, created_at)
		VALUES ($1, 'sample_source', 'Sample Source', 'instagram', 1)`, sourceID); err != nil {
		t.Fatal(err)
	}
	if err := database.ExecRaw(`INSERT INTO channel_follows (channel_id, followed_at) VALUES ($1, 1)`, sourceID); err != nil {
		t.Fatal(err)
	}
	if err := database.SetSetting("instagram_max_videos", "1"); err != nil {
		t.Fatal(err)
	}
	manager := &Manager{db: database, cfg: testCfg(t.TempDir())}
	channel := model.Channel{ChannelID: sourceID, Name: "Sample Source", Platform: "instagram"}
	snapshot := download.SourceSnapshot{Windows: []download.SourceWindow{
		{Component: download.SourceComponentReels, Complete: true, Refs: []download.VideoRef{{VideoID: "instagram_reel_sample"}}},
		{Component: download.SourceComponentPosts, Complete: true, Refs: []download.VideoRef{{VideoID: "instagram_post_sample"}}},
	}}
	for pass := 1; pass <= 3; pass++ {
		if _, err := manager.reconcileSourceSnapshot(channel, snapshot); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
		if got := desireIDs(desireWindow(t, database, sourceID, download.SourceComponentReels)); fmt.Sprint(got) != "[instagram_post_sample]" {
			t.Fatalf("pass %d reels = %v", pass, got)
		}
		if got := desireIDs(desireWindow(t, database, sourceID, download.SourceComponentPosts)); fmt.Sprint(got) != "[instagram_post_sample]" {
			t.Fatalf("pass %d posts = %v", pass, got)
		}
	}
}

func TestCompleteRecheckPreservesCurrentLane(t *testing.T) {
	database := newTestWorkerDB(t)
	const sourceID = "youtube_sample_source"
	if err := database.ExecRaw(`INSERT INTO channels (channel_id, source_id, name, platform, created_at)
		VALUES ($1, 'sample_source', 'Sample Source', 'youtube', 1)`, sourceID); err != nil {
		t.Fatal(err)
	}
	if err := database.ExecRaw(`INSERT INTO channel_follows (channel_id, followed_at) VALUES ($1, 1)`, sourceID); err != nil {
		t.Fatal(err)
	}
	manager := &Manager{db: database, cfg: testCfg(t.TempDir())}
	channel := model.Channel{ChannelID: sourceID, Name: "Sample Source", Platform: "youtube"}
	window := download.SourceWindow{
		Component: download.SourceComponentDirect,
		Complete:  true,
		Refs: []download.VideoRef{
			{VideoID: "sample_head", PublishedAtMs: 200},
			{VideoID: "sample_tail", PublishedAtMs: 100},
		},
	}
	if _, err := manager.reconcileSourceWindow(channel, window); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.reconcileSourceWindow(channel, window); err != nil {
		t.Fatal(err)
	}
	items := desireWindow(t, database, sourceID, download.SourceComponentDirect)
	if head := desireByID(items, "sample_head"); head == nil || head.Lane != db.DownloadLaneCurrent {
		t.Fatalf("rechecked head = %#v", head)
	}
	if tail := desireByID(items, "sample_tail"); tail == nil || tail.Lane != db.DownloadLaneBackfill {
		t.Fatalf("rechecked tail = %#v", tail)
	}
}

func TestPartialExpandedTailKeepsExactSourceOrder(t *testing.T) {
	database := newTestWorkerDB(t)
	const sourceID = "youtube_sample_source"
	if err := database.ExecRaw(`INSERT INTO channels (channel_id, source_id, name, platform, created_at)
		VALUES ($1, 'sample_source', 'Sample Source', 'youtube', 1)`, sourceID); err != nil {
		t.Fatal(err)
	}
	if err := database.ExecRaw(`INSERT INTO channel_follows (channel_id, followed_at) VALUES ($1, 1)`, sourceID); err != nil {
		t.Fatal(err)
	}
	manager := &Manager{db: database, cfg: testCfg(t.TempDir())}
	channel := model.Channel{ChannelID: sourceID, Name: "Sample Source", Platform: "youtube"}
	if _, err := manager.reconcileSourceWindow(channel, download.SourceWindow{
		Component: download.SourceComponentDirect,
		Complete:  true,
		Refs: []download.VideoRef{
			{VideoID: "sample_a"},
			{VideoID: "sample_b"},
			{VideoID: "sample_c"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.reconcileSourceWindow(channel, download.SourceWindow{
		Component: download.SourceComponentDirect,
		Complete:  false,
		Refs: []download.VideoRef{
			{VideoID: "sample_c"},
			{VideoID: "sample_new_tail"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	items := desireWindow(t, database, sourceID, download.SourceComponentDirect)
	if got := fmt.Sprint(desireIDs(items)); got != "[sample_a sample_b sample_c sample_new_tail]" {
		t.Fatalf("partial tail order = %s", got)
	}
	for position, item := range items {
		if item.SourcePosition != position {
			t.Fatalf("%s position = %d, want %d", item.VideoID, item.SourcePosition, position)
		}
	}
	if tail := desireByID(items, "sample_new_tail"); tail == nil || tail.Lane != db.DownloadLaneBackfill {
		t.Fatalf("partial tail lane = %#v", tail)
	}
}

func TestSharedInstagramItemUsesOneOwnerAcrossComponents(t *testing.T) {
	database := newTestWorkerDB(t)
	const sourceID = "instagram_sample_source"
	if err := database.ExecRaw(`INSERT INTO channels (channel_id, source_id, name, url, platform, created_at)
		VALUES ($1, 'sample_source', 'Sample Source', 'https://www.instagram.com/sample_source/', 'instagram', 1)`, sourceID); err != nil {
		t.Fatal(err)
	}
	if err := database.ExecRaw(`INSERT INTO channel_follows (channel_id, followed_at) VALUES ($1, 1)`, sourceID); err != nil {
		t.Fatal(err)
	}
	manager := &Manager{
		db:          database,
		cfg:         testCfg(t.TempDir()),
		profileKick: make(chan struct{}, 1),
	}
	channel := model.Channel{ChannelID: sourceID, Name: "Sample Source", Platform: "instagram"}
	snapshot := download.SourceSnapshot{Windows: []download.SourceWindow{
		{
			Component: download.SourceComponentPosts,
			Complete:  true,
			Refs:      []download.VideoRef{{VideoID: "instagram_sample_post"}},
		},
		{
			Component: sourceComponentTagged,
			Complete:  true,
			Refs: []download.VideoRef{{
				VideoID: "instagram_sample_post", ChannelID: "instagram_sample_author",
				AuthorHandle: "sample_author", IsRepost: true,
				ReposterChannelID: sourceID, ReposterHandle: "sample_source",
			}},
		},
	}}
	if _, err := manager.reconcileSourceSnapshot(channel, snapshot); err != nil {
		t.Fatal(err)
	}
	if got := len(desireWindow(t, database, sourceID, download.SourceComponentPosts)); got != 1 {
		t.Fatalf("posts desires = %d", got)
	}
	if got := len(desireWindow(t, database, sourceID, sourceComponentTagged)); got != 1 {
		t.Fatalf("tagged desires = %d", got)
	}
	var owner string
	if err := database.QueryRow(`
		SELECT owner_channel_id FROM download_queue WHERE video_id = 'instagram_sample_post'
	`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner != "instagram_sample_author" {
		t.Fatalf("canonical owner = %q", owner)
	}
}

func TestClassifySourceWindowLanesSeparatesHeadFromExpandedTail(t *testing.T) {
	refs := []download.VideoRef{
		{VideoID: "new_head"},
		{VideoID: "old_head"},
		{VideoID: "old_tail"},
		{VideoID: "newly_exposed_tail"},
	}
	lanes := classifySourceWindowLanes([]string{"old_head", "old_tail"}, refs)
	if got := lanes["new_head"]; got != db.DownloadLaneCurrent {
		t.Fatalf("new head lane = %q, want current", got)
	}
	if got := lanes["newly_exposed_tail"]; got != db.DownloadLaneBackfill {
		t.Fatalf("expanded tail lane = %q, want backfill", got)
	}
}

func TestClassifySourceWindowLanesStartsNewFollowWithOneCurrentItem(t *testing.T) {
	lanes := classifySourceWindowLanes(nil, []download.VideoRef{
		{VideoID: "newest"},
		{VideoID: "older"},
		{VideoID: "oldest"},
	})
	if lanes["newest"] != db.DownloadLaneCurrent ||
		lanes["older"] != db.DownloadLaneBackfill ||
		lanes["oldest"] != db.DownloadLaneBackfill {
		t.Fatalf("new follow lanes = %#v", lanes)
	}
}

func TestClassifySourceWindowLanesBoundsCurrentWorkWithoutOverlap(t *testing.T) {
	refs := make([]download.VideoRef, discoveryCurrentHeadLimit+3)
	for index := range refs {
		refs[index].VideoID = fmt.Sprintf("replacement_%02d", index)
	}

	lanes := classifySourceWindowLanes([]string{"previous_head", "previous_tail"}, refs)
	for index, ref := range refs {
		want := db.DownloadLaneBackfill
		if index < discoveryCurrentHeadLimit {
			want = db.DownloadLaneCurrent
		}
		if got := lanes[ref.VideoID]; got != want {
			t.Fatalf("replacement %d lane = %q, want %q", index, got, want)
		}
	}
}

func TestPartialSourceSnapshotsCannotGrowPastRetentionLimit(t *testing.T) {
	database := newTestWorkerDB(t)
	const sourceID = "youtube_sample_source"
	if err := database.ExecRaw(`
		INSERT INTO channels (channel_id, source_id, name, url, platform, created_at)
		VALUES ($1, 'sample_source', 'Sample Source', 'https://www.youtube.com/@sample_source', 'youtube', 1)
	`, sourceID); err != nil {
		t.Fatalf("insert source channel: %v", err)
	}
	if err := database.ExecRaw(`INSERT INTO channel_follows (channel_id, followed_at) VALUES ($1, 1)`, sourceID); err != nil {
		t.Fatalf("follow source channel: %v", err)
	}
	if err := database.SetSetting("youtube_max_videos", "2"); err != nil {
		t.Fatalf("set retention limit: %v", err)
	}

	manager := &Manager{db: database, cfg: testCfg(t.TempDir())}
	channel := model.Channel{ChannelID: sourceID, Name: "Sample Source", Platform: "youtube"}
	apply := func(complete bool, refs ...download.VideoRef) {
		t.Helper()
		if _, err := manager.reconcileSourceSnapshot(channel, download.SourceSnapshot{Windows: []download.SourceWindow{{
			Component: download.SourceComponentDirect,
			Complete:  complete,
			Refs:      refs,
		}}}); err != nil {
			t.Fatalf("reconcile source snapshot: %v", err)
		}
	}

	apply(true,
		download.VideoRef{VideoID: "sample_old_newer", PublishedAtMs: 200},
		download.VideoRef{VideoID: "sample_old_older", PublishedAtMs: 100},
	)
	apply(false, download.VideoRef{VideoID: "sample_new_first", PublishedAtMs: 300})
	apply(false, download.VideoRef{VideoID: "sample_new_second", PublishedAtMs: 400})

	items := desireWindow(t, database, sourceID, download.SourceComponentDirect)
	if len(items) != 2 || desireByID(items, "sample_new_first") == nil || desireByID(items, "sample_new_second") == nil {
		t.Fatalf("desired window after repeated partial snapshots = %#v", items)
	}

	if err := database.SetSetting("youtube_max_videos", "1"); err != nil {
		t.Fatalf("tighten retention limit: %v", err)
	}
	apply(false, download.VideoRef{VideoID: "sample_new_without_timestamp"})
	items = desireWindow(t, database, sourceID, download.SourceComponentDirect)
	if len(items) != 1 || items[0].VideoID != "sample_new_without_timestamp" {
		t.Fatalf("desired window after timestamp-free head = %#v", items)
	}
}

func TestPartialIntroducedSnapshotsPruneProvenanceWithDesire(t *testing.T) {
	database := newTestWorkerDB(t)
	const sourceID = "tiktok_sample_source"
	if err := database.ExecRaw(`
		INSERT INTO channels (channel_id, source_id, name, url, platform, created_at)
		VALUES ($1, 'sample_source', 'Sample Source', 'https://www.tiktok.com/@sample_source', 'tiktok', 1)
	`, sourceID); err != nil {
		t.Fatalf("insert source channel: %v", err)
	}
	if err := database.ExecRaw(`INSERT INTO channel_follows (channel_id, followed_at) VALUES ($1, 1)`, sourceID); err != nil {
		t.Fatalf("follow source channel: %v", err)
	}
	if err := database.SetSetting("shorts_max_videos", "1"); err != nil {
		t.Fatalf("set retention limit: %v", err)
	}
	if err := database.SetSetting("tiktok_repost_max_videos", "1"); err != nil {
		t.Fatalf("set repost retention limit: %v", err)
	}

	manager := &Manager{
		db:          database,
		cfg:         testCfg(t.TempDir()),
		profileKick: make(chan struct{}, 1),
	}
	channel := model.Channel{ChannelID: sourceID, Name: "Sample Source", Platform: "tiktok"}
	apply := func(videoID, ownerID, handle string, observedAt int64) {
		t.Helper()
		if _, err := manager.reconcileSourceSnapshot(channel, download.SourceSnapshot{Windows: []download.SourceWindow{{
			Component: sourceComponentReposts,
			Complete:  false,
			Refs: []download.VideoRef{{
				VideoID: videoID, ChannelID: ownerID, AuthorHandle: handle,
				IsRepost: true, RepostedAtMs: observedAt,
				ReposterChannelID: sourceID, ReposterHandle: "sample_source",
			}},
		}}}); err != nil {
			t.Fatalf("reconcile introduced snapshot: %v", err)
		}
	}

	apply("tiktok_sample_old", "tiktok_sample_old_owner", "sample_old_owner", 100)
	apply("tiktok_sample_new", "tiktok_sample_new_owner", "sample_new_owner", 200)

	items := desireWindow(t, database, sourceID, sourceComponentReposts)
	if len(items) != 1 || items[0].VideoID != "tiktok_sample_new" {
		t.Fatalf("bounded introduced desires = %#v", items)
	}
	oldRows, err := database.GetVideoRepostSources("tiktok_sample_old")
	if err != nil || len(oldRows) != 0 {
		t.Fatalf("trimmed provenance = %#v, err=%v", oldRows, err)
	}
	newRows, err := database.GetVideoRepostSources("tiktok_sample_new")
	if err != nil || len(newRows) != 1 {
		t.Fatalf("retained provenance = %#v, err=%v", newRows, err)
	}
}

func TestComponentWindowsConvergeIndependently(t *testing.T) {
	database := newTestWorkerDB(t)
	const sourceID = "instagram_sample_source"
	if err := database.ExecRaw(`
		INSERT INTO channels (channel_id, source_id, name, url, platform, created_at)
		VALUES ($1, 'sample_source', 'Sample Source', 'https://www.instagram.com/sample_source/', 'instagram', 1)
	`, sourceID); err != nil {
		t.Fatalf("insert source channel: %v", err)
	}
	if err := database.ExecRaw(`INSERT INTO channel_follows (channel_id, followed_at) VALUES ($1, 1)`, sourceID); err != nil {
		t.Fatalf("follow source channel: %v", err)
	}
	manager := &Manager{
		db:          database,
		cfg:         testCfg(t.TempDir()),
		profileKick: make(chan struct{}, 1),
	}
	channel := model.Channel{ChannelID: sourceID, SourceID: "sample_source", Name: "Sample Source", Platform: "instagram"}

	if _, err := manager.reconcileSourceWindow(channel, download.SourceWindow{
		Component: download.SourceComponentPosts,
		Complete:  true,
		Refs: []download.VideoRef{
			{VideoID: "instagram_sample_post_new", PublishedAtMs: 200},
			{VideoID: "instagram_sample_post_old", PublishedAtMs: 100},
		},
	}); err != nil {
		t.Fatalf("seed posts: %v", err)
	}
	if _, err := manager.reconcileSourceWindow(channel, download.SourceWindow{
		Component: sourceComponentTagged,
		Complete:  true,
		Refs: []download.VideoRef{{
			VideoID:             "instagram_sample_post_tagged",
			ChannelID:           "instagram_sample_author",
			AuthorHandle:        "sample_author",
			AuthorDisplayName:   "Sample Author",
			IsRepost:            true,
			ReposterChannelID:   sourceID,
			ReposterHandle:      "sample_source",
			ReposterDisplayName: "Sample Source",
		}},
	}); err != nil {
		t.Fatalf("seed tagged: %v", err)
	}

	if _, err := manager.reconcileSourceWindow(channel, download.SourceWindow{
		Component: download.SourceComponentPosts,
		Complete:  false,
		Refs:      []download.VideoRef{{VideoID: "instagram_sample_post_old"}},
	}); err != nil {
		t.Fatalf("observe partial posts: %v", err)
	}
	posts := desireWindow(t, database, sourceID, download.SourceComponentPosts)
	if got := desireIDs(posts); fmt.Sprint(got) != "[instagram_sample_post_new instagram_sample_post_old]" {
		t.Fatalf("posts after partial observation = %v", got)
	}
	old := desireByID(posts, "instagram_sample_post_old")
	if old == nil || old.SourcePosition != 1 || old.Lane != db.DownloadLaneBackfill {
		t.Fatalf("partial observation changed old placement: %#v", old)
	}
	if got := desireIDs(desireWindow(t, database, sourceID, sourceComponentTagged)); fmt.Sprint(got) != "[instagram_sample_post_tagged]" {
		t.Fatalf("posts observation changed tagged window: %v", got)
	}

	if _, err := manager.reconcileSourceWindow(channel, download.SourceWindow{
		Component: download.SourceComponentPosts,
		Complete:  true,
	}); err != nil {
		t.Fatalf("clear posts: %v", err)
	}
	if got := desireWindow(t, database, sourceID, download.SourceComponentPosts); len(got) != 0 {
		t.Fatalf("complete empty posts retained desires: %#v", got)
	}
	if got := desireIDs(desireWindow(t, database, sourceID, sourceComponentTagged)); fmt.Sprint(got) != "[instagram_sample_post_tagged]" {
		t.Fatalf("clearing posts changed tagged window: %v", got)
	}
	provenance, err := database.GetVideoRepostSources("instagram_sample_post_tagged")
	if err != nil || len(provenance) != 1 {
		t.Fatalf("tagged provenance before clear = %#v, err=%v", provenance, err)
	}

	if _, err := manager.reconcileSourceWindow(channel, download.SourceWindow{
		Component: sourceComponentTagged,
		Complete:  true,
	}); err != nil {
		t.Fatalf("clear tagged: %v", err)
	}
	provenance, err = database.GetVideoRepostSources("instagram_sample_post_tagged")
	if err != nil || len(provenance) != 0 {
		t.Fatalf("complete empty tagged retained provenance: %#v, err=%v", provenance, err)
	}
}

func TestIntroducedOwnerFailureDoesNotReplacePriorWindow(t *testing.T) {
	database := newTestWorkerDB(t)
	const sourceID = "instagram_sample_source"
	if err := database.ExecRaw(`
		INSERT INTO channels (channel_id, source_id, name, url, platform, created_at)
		VALUES ($1, 'sample_source', 'Sample Source', 'https://www.instagram.com/sample_source/', 'instagram', 1)
	`, sourceID); err != nil {
		t.Fatalf("insert source channel: %v", err)
	}
	if err := database.ExecRaw(`INSERT INTO channel_follows (channel_id, followed_at) VALUES ($1, 1)`, sourceID); err != nil {
		t.Fatalf("follow source channel: %v", err)
	}
	manager := &Manager{db: database, cfg: testCfg(t.TempDir()), profileKick: make(chan struct{}, 1)}
	channel := model.Channel{ChannelID: sourceID, Name: "Sample Source", Platform: "instagram"}
	seed := download.SourceWindow{Component: sourceComponentTagged, Complete: true, Refs: []download.VideoRef{{
		VideoID: "instagram_sample_post_existing", ChannelID: "instagram_sample_existing", AuthorHandle: "sample_existing", IsRepost: true,
	}}}
	if _, err := manager.reconcileSourceWindow(channel, seed); err != nil {
		t.Fatalf("seed tagged window: %v", err)
	}
	if err := database.ExecRaw(`
		CREATE FUNCTION reject_introduced_owner_fn() RETURNS trigger LANGUAGE plpgsql AS $fixture$
		BEGIN
			RAISE EXCEPTION 'owner rejected';
			RETURN NEW;
		END;
		$fixture$;
		CREATE TRIGGER reject_introduced_owner BEFORE INSERT ON channels
		FOR EACH ROW WHEN (NEW.channel_id = 'instagram_sample_deleted')
		EXECUTE FUNCTION reject_introduced_owner_fn();
	`); err != nil {
		t.Fatalf("create rejection trigger: %v", err)
	}
	failed := download.SourceWindow{Component: sourceComponentTagged, Complete: true, Refs: []download.VideoRef{{
		VideoID: "instagram_sample_post_deleted", ChannelID: "instagram_sample_deleted", AuthorHandle: "sample_deleted", IsRepost: true,
	}}}
	if _, err := manager.reconcileSourceWindow(channel, failed); err == nil {
		t.Fatal("unpersistable owner unexpectedly replaced tagged window")
	}
	if got := desireIDs(desireWindow(t, database, sourceID, sourceComponentTagged)); fmt.Sprint(got) != "[instagram_sample_post_existing]" {
		t.Fatalf("failed owner replaced prior tagged window: %v", got)
	}
}

func TestEnsureIntroducedInstagramOwnerQueuesProfileRefresh(t *testing.T) {
	database := newTestWorkerDB(t)
	manager := &Manager{db: database, cfg: testCfg(t.TempDir()), profileKick: make(chan struct{}, 1)}

	if err := manager.ensureIntroducedOwner(download.VideoRef{
		ChannelID:         "instagram_sample_author",
		AuthorHandle:      "sample_author",
		AuthorDisplayName: "Sample Owner",
		AuthorAvatarURL:   "https://cdn.example/media-avatar.jpg",
	}); err != nil {
		t.Fatalf("ensure introduced owner: %v", err)
	}

	profile, err := database.GetChannelProfile("instagram_sample_author")
	if err != nil || profile == nil {
		t.Fatalf("GetChannelProfile: %v / %+v", err, profile)
	}
	if profile.AvatarURL != "" || profile.FetchedAt != nil {
		t.Fatalf("media-derived avatar stored before profile refresh: %+v", profile)
	}
	job, err := database.GetProfileJob("instagram_sample_author")
	if err != nil || job == nil || job.RequestedRevision <= job.CompletedRevision {
		t.Fatalf("durable introduced-owner job = %+v, err=%v", job, err)
	}
}

func TestInstagramChannelCheckRequestsOnlyOneMissingAvatarRepair(t *testing.T) {
	database := newTestWorkerDB(t)
	const channelID = "instagram_sample_creator"
	if err := database.AddChannel(model.Channel{
		ChannelID: channelID, SourceID: "sample_creator", Name: "Sample Creator",
		DisplayName: "Sample Creator", URL: "https://www.instagram.com/sample_creator/", Platform: "instagram",
		IsSubscribed: true,
	}); err != nil {
		t.Fatalf("AddChannel: %v", err)
	}
	if err := database.ExecRaw(`UPDATE profile_jobs SET completed_revision = requested_revision WHERE channel_id = $1`, channelID); err != nil {
		t.Fatalf("complete initial profile job: %v", err)
	}
	manager := &Manager{db: database, profileKick: make(chan struct{}, 1)}

	requested, err := manager.requestMissingInstagramAvatar(channelID)
	if err != nil || !requested {
		t.Fatalf("first missing-avatar request = %v, %v", requested, err)
	}
	job, err := database.GetProfileJob(channelID)
	if err != nil || job == nil || job.RequestedRevision != 2 || job.CompletedRevision != 1 {
		t.Fatalf("requested repair job = %+v, err=%v", job, err)
	}
	requested, err = manager.requestMissingInstagramAvatar(channelID)
	if err != nil || requested {
		t.Fatalf("pending repair requested again = %v, %v", requested, err)
	}
	job, err = database.GetProfileJob(channelID)
	if err != nil || job == nil || job.RequestedRevision != 2 {
		t.Fatalf("duplicate repair changed job = %+v, err=%v", job, err)
	}
}

func TestInstagramChannelCheckObservesNativeAvatarAndRefreshesWhenStale(t *testing.T) {
	stateRoot := t.TempDir()
	database := newTestWorkerDBAt(t, stateRoot)
	const channelID = "instagram_sample_creator"
	const sourceURL = "https://cdn.example/sample-avatar.jpg"
	if err := database.AddChannel(model.Channel{
		ChannelID: channelID, SourceID: "sample_creator", Name: "Sample Creator",
		DisplayName: "Sample Creator", URL: "https://www.instagram.com/sample_creator/", Platform: "instagram",
		IsSubscribed: true,
	}); err != nil {
		t.Fatalf("AddChannel: %v", err)
	}
	if err := database.ExecRaw(`UPDATE profile_jobs SET completed_revision = requested_revision WHERE channel_id = $1`, channelID); err != nil {
		t.Fatalf("complete fresh profile: %v", err)
	}
	storeReadyProfileAsset(t, database, stateRoot, channelID, "avatar", sourceURL, "ready")
	if err := database.ExecRaw(`UPDATE channel_profiles SET fetched_at = $1 WHERE channel_id = $2`, time.Now().UnixMilli(), channelID); err != nil {
		t.Fatalf("mark profile fresh: %v", err)
	}
	manager := &Manager{db: database, profileKick: make(chan struct{}, 1)}
	snapshot := download.SourceSnapshot{Windows: []download.SourceWindow{{
		Component: download.SourceComponentPosts, Complete: true,
		Profile: &model.ChannelProfile{
			ChannelID: channelID, Platform: "instagram", Handle: "sample_creator",
			DisplayName: "Sample Creator", Bio: "Observed biography", Website: "https://example.com",
			Followers: 42, Following: 7, Verified: true, AvatarURL: sourceURL,
		},
		Refs: []download.VideoRef{{
			VideoID: "instagram_post_sample", ChannelID: channelID,
			AuthorHandle: "sample_creator", AuthorDisplayName: "Sample Creator", AuthorAvatarURL: sourceURL,
		}},
	}}}
	asset, err := database.GetAssetByOwnerIdentity("avatar", "channel", channelID, 0)
	if err != nil || asset == nil || asset.State != db.AssetStateReady || asset.SourceURL != sourceURL {
		t.Fatalf("fresh avatar precondition = %+v, err=%v", asset, err)
	}
	profile, err := database.GetChannelProfile(channelID)
	if err != nil || profile == nil || profile.FetchedAt == nil || time.Since(*profile.FetchedAt) > time.Minute {
		t.Fatalf("fresh profile precondition = %+v, err=%v", profile, err)
	}

	if _, err := manager.applyDiscoverySnapshot(model.Channel{ChannelID: channelID, Platform: "instagram"}, snapshot); err != nil {
		t.Fatalf("fresh channel check: %v", err)
	}
	profile, err = database.GetChannelProfile(channelID)
	if err != nil || profile == nil || profile.DisplayName != "Sample Creator" ||
		profile.Bio != "Observed biography" || profile.Website != "https://example.com" ||
		profile.Followers != 42 || profile.Following != 7 || !profile.Verified {
		t.Fatalf("observed metadata = %+v, err=%v", profile, err)
	}
	job, err := database.GetProfileJob(channelID)
	if err != nil || job == nil || job.RequestedRevision != 1 {
		t.Fatalf("unchanged fresh avatar requested work = %+v, err=%v", job, err)
	}
	if err := database.ExecRaw(`UPDATE channel_profiles SET fetched_at = $1 WHERE channel_id = $2`, time.Now().Add(-25*time.Hour).UnixMilli(), channelID); err != nil {
		t.Fatalf("age profile: %v", err)
	}
	if _, err := manager.applyDiscoverySnapshot(model.Channel{ChannelID: channelID, Platform: "instagram"}, snapshot); err != nil {
		t.Fatalf("stale channel check: %v", err)
	}
	job, err = database.GetProfileJob(channelID)
	if err != nil || job == nil || job.RequestedRevision != 2 || job.CompletedRevision != 1 {
		t.Fatalf("stale avatar did not request refresh = %+v, err=%v", job, err)
	}
}

func TestInstagramChannelCheckDeclaresChangedNativeAvatar(t *testing.T) {
	stateRoot := t.TempDir()
	database := newTestWorkerDBAt(t, stateRoot)
	const channelID = "instagram_sample_creator"
	const oldSource = "https://cdn.example/old-avatar.jpg"
	const newSource = "https://cdn.example/new-avatar.jpg"
	if err := database.AddChannel(model.Channel{
		ChannelID: channelID, SourceID: "sample_creator", Name: "Sample Creator",
		DisplayName: "Sample Creator", URL: "https://www.instagram.com/sample_creator/", Platform: "instagram",
		IsSubscribed: true,
	}); err != nil {
		t.Fatalf("AddChannel: %v", err)
	}
	if err := database.ExecRaw(`UPDATE profile_jobs SET completed_revision = requested_revision WHERE channel_id = $1`, channelID); err != nil {
		t.Fatalf("complete profile job: %v", err)
	}
	storeReadyProfileAsset(t, database, stateRoot, channelID, "avatar", oldSource, "old")
	if err := database.ExecRaw(`UPDATE channel_profiles SET fetched_at = $1 WHERE channel_id = $2`, time.Now().UnixMilli(), channelID); err != nil {
		t.Fatalf("mark profile fresh: %v", err)
	}
	manager := &Manager{db: database, profileKick: make(chan struct{}, 1)}
	snapshot := download.SourceSnapshot{Windows: []download.SourceWindow{{
		Component: download.SourceComponentPosts, Complete: true,
		Refs: []download.VideoRef{{
			VideoID: "instagram_post_sample", ChannelID: channelID,
			AuthorHandle: "sample_creator", AuthorDisplayName: "Sample Creator", AuthorAvatarURL: newSource,
		}},
	}}}

	if _, err := manager.applyDiscoverySnapshot(model.Channel{ChannelID: channelID, Platform: "instagram"}, snapshot); err != nil {
		t.Fatalf("channel check: %v", err)
	}
	asset, err := database.GetAssetByOwnerIdentity("avatar", "channel", channelID, 0)
	if err != nil || asset == nil || asset.SourceURL != newSource || asset.PublishedSourceURL != oldSource {
		t.Fatalf("declared avatar replacement = %+v, err=%v", asset, err)
	}
	job, err := database.GetProfileJob(channelID)
	if err != nil || job == nil || job.RequestedRevision != 2 || job.CompletedRevision != 1 {
		t.Fatalf("changed avatar job = %+v, err=%v", job, err)
	}
}

func TestInstagramUsesOwnGlobalSchedulerSettings(t *testing.T) {
	database := newTestWorkerDB(t)
	if err := database.SetSetting("tiktok_fetch_delay", "3"); err != nil {
		t.Fatalf("SetSetting tiktok_fetch_delay: %v", err)
	}
	if err := database.SetSetting("instagram_fetch_delay", "7"); err != nil {
		t.Fatalf("SetSetting instagram_fetch_delay: %v", err)
	}
	if err := database.SetSetting("shorts_max_videos", "20"); err != nil {
		t.Fatalf("SetSetting shorts_max_videos: %v", err)
	}
	if err := database.SetSetting("instagram_max_videos", "45"); err != nil {
		t.Fatalf("SetSetting instagram_max_videos: %v", err)
	}
	if err := database.SetSetting("instagram_repost_max_videos", "13"); err != nil {
		t.Fatalf("SetSetting instagram_repost_max_videos: %v", err)
	}

	manager := &Manager{db: database, cfg: testCfg(t.TempDir())}
	channel := model.Channel{ChannelID: "instagram_sample", Platform: "instagram"}
	if got := manager.platformFetchDelay(channel.Platform); got != 7*time.Second {
		t.Fatalf("instagram fetch delay = %s, want 7s", got)
	}
	if got, err := manager.getChannelMaxVideos(channel); err != nil || got != 45 {
		t.Fatalf("instagram max videos = %d, want 45", got)
	}
	if got, err := manager.getChannelRepostMaxVideos(channel); err != nil || got != 13 {
		t.Fatalf("instagram repost max videos = %d, want 13", got)
	}
}

func desireWindow(t *testing.T, database *db.DB, sourceID, component string) []db.VideoDesireWindowItem {
	t.Helper()
	items, err := database.GetVideoDesireWindow(sourceID, component)
	if err != nil {
		t.Fatalf("GetVideoDesireWindow(%s): %v", component, err)
	}
	return items
}

func desireIDs(items []db.VideoDesireWindowItem) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.VideoID)
	}
	return ids
}

func desireByID(items []db.VideoDesireWindowItem, videoID string) *db.VideoDesireWindowItem {
	for i := range items {
		if items[i].VideoID == videoID {
			return &items[i]
		}
	}
	return nil
}
