package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/gorilla/sessions"
	"github.com/screwys/igloo/internal/auth"
	"github.com/screwys/igloo/internal/components"
	"github.com/screwys/igloo/internal/config"
	"github.com/screwys/igloo/internal/db"
	"github.com/screwys/igloo/internal/download"
	"github.com/screwys/igloo/internal/feed"
	"github.com/screwys/igloo/internal/model"
	"github.com/screwys/igloo/internal/settings"
)

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	page, _ := s.db.GetSetting("starting_page", "videos")
	if !settings.WebStartingPages[page] {
		page = "videos"
	}
	http.Redirect(w, r, "/"+page, http.StatusSeeOther)
}

func (s *Server) handlePageChannels(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	channels := s.enrichedChannels()

	if q != "" {
		ql := strings.ToLower(q)
		var filtered []model.Channel
		for _, ch := range channels {
			if strings.Contains(strings.ToLower(ch.Name), ql) {
				filtered = append(filtered, ch)
			}
		}
		channels = filtered
	}

	// Pagination: show 20 sections per batch to avoid loading 1200+ at once
	const channelPageSize = 4
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if offset < 0 {
		offset = 0
	}

	// Determine which channels are in this batch
	end := offset + channelPageSize
	if end > len(channels) {
		end = len(channels)
	}
	isSearch := q != ""
	var batchChannels []model.Channel
	if isSearch {
		batchChannels = channels
	} else {
		batchChannels = channels[offset:end]
	}

	const previewLimit = 8
	videosPerChannel, feedPerAuthor := s.getChannelPreviews(previewLimit, batchChannels)

	sections := make([]components.ChannelWithVideos, 0, len(batchChannels))
	for _, ch := range batchChannels {
		sec := components.ChannelWithVideos{Channel: ch}
		if ch.Platform == "twitter" {
			handle := ch.ChannelID
			if idx := strings.Index(handle, "_"); idx >= 0 {
				handle = handle[idx+1:]
			}
			items := feedPerAuthor[strings.ToLower(handle)]
			for _, item := range items {
				sec.Videos = append(sec.Videos, feedItemToVideo(item, ch))
			}
		} else {
			sec.Videos = videosPerChannel[ch.ChannelID]
		}
		sections = append(sections, sec)
	}

	// First page: mark first batch of videos as eager-load (no loading="lazy")
	if offset == 0 {
		for i := range sections {
			for j := range sections[i].Videos {
				sections[i].Videos[j].EagerLoad = true
			}
		}
	}

	// Full page request
	hasMore := !isSearch && end < len(channels)

	p := s.pageProps(w, r)
	p.PageTitle = "Channels"
	p.ActiveNav = "channels"
	p.PageBadge = fmt.Sprintf("%d channels", len(channels))
	p.ESBundle = "js/dist/shorts.js"
	p.Sidebar = s.buildSidebarContext(r, channels)

	// HTMX request — return sections + load-more sentinel
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = components.ChannelSections(p, sections).Render(r.Context(), w)
		if !isSearch && end < len(channels) {
			_ = components.ChannelLoadMore(end).Render(r.Context(), w)
		}
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = components.ChannelsPage(p, sections, q, hasMore, end).Render(r.Context(), w)
}

// getChannelPreviews returns video/feed preview maps for the given batch.
func (s *Server) getChannelPreviews(limit int, batch []model.Channel) (map[string][]model.Video, map[string][]model.FeedItem) {
	var vids map[string][]model.Video
	var feed map[string][]model.FeedItem

	var videoIDs, feedHandles []string
	for _, ch := range batch {
		if ch.Platform == "twitter" {
			handle := ch.ChannelID
			if idx := strings.Index(handle, "_"); idx >= 0 {
				handle = handle[idx+1:]
			}
			feedHandles = append(feedHandles, handle)
		} else {
			videoIDs = append(videoIDs, ch.ChannelID)
		}
	}
	if len(videoIDs) > 0 {
		vids, _ = s.db.GetLatestVideosPerChannel(limit, videoIDs...)
	}
	if len(feedHandles) > 0 {
		feed, _ = s.db.GetLatestFeedMediaPerAuthor(limit, feedHandles...)
	}

	return vids, feed
}

// feedItemToVideo converts a FeedItem to a Video for unified card rendering.
func feedItemToVideo(item model.FeedItem, ch model.Channel) model.Video {
	mediaKind := "video"
	slideCount := 0
	if len(item.Media) > 1 {
		mediaKind = "slideshow"
		slideCount = len(item.Media)
	} else if len(item.Media) == 1 {
		switch item.Media[0].Type {
		case "video", "gif":
			mediaKind = "video"
		default:
			mediaKind = "image"
			slideCount = 1
		}
	}

	title := item.BodyText
	if len(title) > 80 {
		title = title[:80] + "..."
	}

	displayName := item.AuthorDisplayName
	if displayName == "" {
		displayName = "@" + item.AuthorHandle
	}

	return model.Video{
		VideoID:         item.TweetID,
		ChannelID:       ch.ChannelID,
		OwnerKind:       "tweet",
		Title:           title,
		PublishedAt:     item.PublishedAt,
		Platform:        "twitter",
		ChannelName:     displayName,
		AvatarURL:       "/api/media/avatar/" + ch.ChannelID,
		ThumbnailURL:    "/api/media/thumbnail/" + item.TweetID + "?owner_kind=tweet",
		MediaKind:       mediaKind,
		MediaSlideCount: slideCount,
		IsShortForm:     true,
		IsSubscribed:    ch.IsSubscribed,
		IsStarred:       ch.IsStarred,
	}
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	sess, _ := s.store.Get(r, "session")
	if s.browserSessionActive(sess) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if !s.usersConfigured() {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	csrfToken, err := s.ensureCSRF(sess, w, r)
	if err != nil {
		s.writeCSRFUnavailable(w, r, err)
		return
	}
	next := safeLoginNext(r.URL.Query().Get("next"))
	p := s.pageProps(w, r)
	p.PageTitle = p.T("login_title", "Igloo Login")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = components.LoginPage(p, csrfToken, "", next).Render(r.Context(), w)
}

var loginInvalidMessage = components.N("login_error_invalid_credentials", "Invalid username or password")

func (s *Server) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	// Use the same auth source as Android (auth_users.json).
	users := auth.GetCachedUsers()
	if len(users) == 0 {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}

	sess, _ := s.store.Get(r, "session")
	expected, _ := sess.Values["csrf_token"].(string)
	if expected == "" || r.FormValue("_csrf_token") != expected {
		http.Error(w, "CSRF token invalid", http.StatusForbidden)
		return
	}

	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	if rec, ok := users[username]; ok && auth.VerifyPassword(password, rec.Password) {
		s.loginSuccess(w, r, username, rec.Role, rec.Platforms)
		return
	}

	csrfToken, err := s.ensureCSRF(sess, w, r)
	if err != nil {
		s.writeCSRFUnavailable(w, r, err)
		return
	}
	p := s.pageProps(w, r)
	p.PageTitle = p.T("login_title", "Igloo Login")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = components.LoginPage(p, csrfToken, p.T(loginInvalidMessage, "Invalid username or password"), "").Render(r.Context(), w)
}

func (s *Server) handleSetupPage(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRequest(r) {
		http.Error(w, "Setup is only available from localhost.", http.StatusForbidden)
		return
	}
	sess, _ := s.store.Get(r, "session")
	if s.usersConfigured() {
		if s.browserSessionActive(sess) {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	csrfToken, err := s.ensureCSRF(sess, w, r)
	if err != nil {
		s.writeCSRFUnavailable(w, r, err)
		return
	}
	p := s.pageProps(w, r)
	p.PageTitle = p.T("setup_title", "Create First Admin")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = components.SetupPage(p, csrfToken, "", s.setupPlatformChoices(), nil).Render(r.Context(), w)
}

func (s *Server) handleSetupSubmit(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRequest(r) {
		http.Error(w, "Setup is only available from localhost.", http.StatusForbidden)
		return
	}
	sess, _ := s.store.Get(r, "session")
	if s.usersConfigured() {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.renderSetupError(w, r, sess, "setup_error_invalid_form", "Invalid setup form.")
		return
	}
	expected, _ := sess.Values["csrf_token"].(string)
	if expected == "" || r.FormValue("_csrf_token") != expected {
		http.Error(w, "CSRF token invalid", http.StatusForbidden)
		return
	}

	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	confirm := r.FormValue("password_confirm")
	switch {
	case username == "":
		s.renderSetupError(w, r, sess, "setup_error_username_required", "Username is required.")
		return
	case password == "":
		s.renderSetupError(w, r, sess, "setup_error_password_required", "Password is required.")
		return
	case password != confirm:
		s.renderSetupError(w, r, sess, "setup_error_passwords_mismatch", "Passwords do not match.")
		return
	}
	platforms, err := s.normalizeSetupPlatforms(r.Form["platforms"])
	if err != nil {
		s.renderSetupError(w, r, sess, "setup_error_platform_required", "Select at least one platform.")
		return
	}
	auth.LockUsers()
	defer auth.UnlockUsers()
	users, err := auth.LoadUsers(s.cfg.AuthUsersPath)
	if err != nil {
		slog.Error("setup LoadUsers", "err", err)
		s.renderSetupError(w, r, sess, "setup_error_save_failed", "Could not create the admin user.")
		return
	}
	if len(users) > 0 {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if err := s.cfg.SaveRuntimeConfig(platforms); err != nil {
		slog.Error("setup SaveRuntimeConfig", "err", err)
		s.renderSetupError(w, r, sess, "setup_error_save_failed", "Could not create the admin user.")
		return
	}
	users[username] = auth.UserRecord{
		Password:  auth.HashPassword(password),
		Role:      "admin",
		Platforms: platforms,
	}
	if err := auth.SaveUsers(s.cfg.AuthUsersPath, users); err != nil {
		slog.Error("setup SaveUsers", "err", err)
		s.renderSetupError(w, r, sess, "setup_error_save_failed", "Could not create the admin user.")
		return
	}
	auth.InvalidateCache()
	if s.workers != nil {
		s.workers.KickIngest()
	}
	s.loginSuccess(w, r, username, "admin", platforms)
}

func (s *Server) renderSetupError(w http.ResponseWriter, r *http.Request, sess *sessions.Session, key, fallback string) {
	csrfToken, err := s.ensureCSRF(sess, w, r)
	if err != nil {
		s.writeCSRFUnavailable(w, r, err)
		return
	}
	p := s.pageProps(w, r)
	p.PageTitle = p.T("setup_title", "Create First Admin")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusUnprocessableEntity)
	_ = components.SetupPage(p, csrfToken, p.T(key, fallback), s.setupPlatformChoices(), r.Form["platforms"]).Render(r.Context(), w)
}

func (s *Server) setupPlatformChoices() []components.PlatformChoice {
	platforms := s.enabledPlatforms()
	if len(platforms) == 0 {
		platforms = config.SupportedPlatforms
	}
	choices := make([]components.PlatformChoice, 0, len(platforms))
	for _, p := range platforms {
		choices = append(choices, components.PlatformChoice{
			Value: p,
			Label: platformChoiceLabel(p),
		})
	}
	return choices
}

func (s *Server) normalizeSetupPlatforms(raw []string) ([]string, error) {
	platforms, err := config.NormalizeEnabledPlatforms(raw)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool)
	for _, choice := range s.setupPlatformChoices() {
		allowed[choice.Value] = true
	}
	out := make([]string, 0, len(platforms))
	for _, p := range platforms {
		if !allowed[p] {
			return nil, errPlatformDisabled(p)
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no platforms selected")
	}
	return out, nil
}

func isLoopbackRequest(r *http.Request) bool {
	if hasForwardedClientHeaders(r) {
		if !isLoopbackAddr(r.RemoteAddr) {
			return false
		}
		ips, ok := forwardedClientIPs(r)
		if !ok || len(ips) == 0 {
			return false
		}
		for _, ip := range ips {
			if !ip.IsLoopback() {
				return false
			}
		}
		return true
	}
	return isLoopbackAddr(r.RemoteAddr) ||
		(isPrivateAddr(r.RemoteAddr) && isLoopbackHost(r.Host))
}

func hasForwardedClientHeaders(r *http.Request) bool {
	return headerHasValue(r.Header, "Forwarded") ||
		headerHasValue(r.Header, "X-Forwarded-For") ||
		headerHasValue(r.Header, "X-Real-IP")
}

func headerHasValue(header http.Header, key string) bool {
	for _, value := range header.Values(key) {
		if strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

func forwardedClientIPs(r *http.Request) ([]net.IP, bool) {
	var ips []net.IP
	if raw := r.Header.Values("Forwarded"); len(raw) > 0 {
		for _, header := range raw {
			for _, part := range strings.Split(header, ",") {
				ip, ok := parseForwardedFor(part)
				if !ok {
					return nil, false
				}
				ips = append(ips, ip)
			}
		}
	}
	if raw := r.Header.Values("X-Forwarded-For"); len(raw) > 0 {
		for _, header := range raw {
			for _, part := range strings.Split(header, ",") {
				ip, ok := parseClientIP(part)
				if !ok {
					return nil, false
				}
				ips = append(ips, ip)
			}
		}
	}
	if raw := r.Header.Values("X-Real-IP"); len(raw) > 0 {
		for _, header := range raw {
			ip, ok := parseClientIP(header)
			if !ok {
				return nil, false
			}
			ips = append(ips, ip)
		}
	}
	return ips, true
}

func parseForwardedFor(part string) (net.IP, bool) {
	for _, param := range strings.Split(part, ";") {
		key, value, ok := strings.Cut(strings.TrimSpace(param), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "for") {
			continue
		}
		return parseClientIP(value)
	}
	return nil, false
}

func isLoopbackAddr(addr string) bool {
	ip, ok := parseClientIP(addr)
	return ok && ip.IsLoopback()
}

func isPrivateAddr(addr string) bool {
	ip, ok := parseClientIP(addr)
	return ok && (ip.IsPrivate() || ip.IsLinkLocalUnicast())
}

func isLoopbackHost(host string) bool {
	host = strings.TrimSpace(host)
	if host == "" {
		return false
	}
	if strings.EqualFold(hostOnly(host), "localhost") {
		return true
	}
	ip, ok := parseClientIP(host)
	return ok && ip.IsLoopback()
}

func parseClientIP(raw string) (net.IP, bool) {
	host := strings.Trim(hostOnly(strings.Trim(strings.TrimSpace(raw), `"`)), "[]")
	ip := net.ParseIP(host)
	return ip, ip != nil
}

func hostOnly(raw string) string {
	host, _, err := net.SplitHostPort(raw)
	if err == nil {
		return strings.Trim(host, "[]")
	}
	return strings.Trim(raw, "[]")
}

func (s *Server) usersConfigured() bool {
	return len(auth.GetCachedUsers()) > 0
}

func (s *Server) loginSuccess(w http.ResponseWriter, r *http.Request, username, role string, platforms []string) {
	sessionID, err := s.db.CreateAuthSession(username)
	if err == nil {
		err = s.db.SetAuthSessionClient(sessionID, authClientName(r), time.Now().Add(time.Duration(sessionCookieMaxAge)*time.Second).UnixMilli())
	}
	if err != nil {
		http.Error(w, "could not create session", http.StatusInternalServerError)
		return
	}

	sess, _ := s.store.Get(r, "session")
	sess.Values["auth_user"] = username
	sess.Values["auth_session_id"] = sessionID
	sess.Values["user_role"] = role
	sess.Values["user_platforms"] = s.effectivePlatforms(platforms)
	sess.Options.MaxAge = 86400 * 30
	sess.Options.HttpOnly = true
	sess.Options.SameSite = http.SameSiteLaxMode
	_ = sess.Save(r, w)

	next := safeLoginNext(r.FormValue("next"))
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func safeLoginNext(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.Contains(raw, `\`) {
		return "/"
	}
	u, err := url.Parse(raw)
	if err != nil || u.IsAbs() || u.Host != "" || u.User != nil {
		return "/"
	}
	if u.Path == "" || !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") || strings.Contains(u.Path, `\`) {
		return "/"
	}
	if u.Path == "/login" {
		return "/"
	}
	return u.RequestURI()
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	sess, _ := s.store.Get(r, "session")
	if sessionID, ok := sess.Values["auth_session_id"].(string); ok {
		if err := s.db.RevokeAuthSession(sessionID, "user_logout"); err != nil {
			http.Error(w, "could not revoke session", http.StatusInternalServerError)
			return
		}
	}

	sess.Values["auth_user"] = ""
	sess.Options.MaxAge = -1
	_ = sess.Save(r, w)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) buildSidebarContext(r *http.Request, channels []model.Channel) model.SidebarContext {
	groups := sidebarGroupsFromChannels(channels)
	username := ""
	if user := userFromContext(r.Context()); user != nil {
		username = user.Username
	}

	currentlyWatching, _ := s.db.GetCurrentlyWatchingVideos(1)
	currentlyAvailable, _ := s.db.GetCurrentlyAvailableVideos()
	pinnedVideos, _ := s.db.GetPinnedVideos()

	return model.SidebarContext{
		Username:           username,
		Channels:           channels,
		Groups:             groups,
		CurrentlyWatching:  currentlyWatching,
		CurrentlyAvailable: currentlyAvailable,
		PinnedVideos:       pinnedVideos,
	}
}

func sidebarGroupsFromChannels(channels []model.Channel) []model.ChannelGroup {
	// Group channels by platform
	var favourites, youtube, tiktok, instagram, twitter, other []model.Channel
	for _, ch := range channels {
		if ch.IsStarred {
			favourites = append(favourites, ch)
			continue
		}
		switch ch.Platform {
		case "youtube":
			youtube = append(youtube, ch)
		case "tiktok":
			tiktok = append(tiktok, ch)
		case "instagram":
			instagram = append(instagram, ch)
		case "twitter":
			twitter = append(twitter, ch)
		default:
			other = append(other, ch)
		}
	}

	var groups []model.ChannelGroup
	if len(favourites) > 0 {
		groups = append(groups, model.ChannelGroup{Title: "Favourites", GroupID: "favourites", StarIcon: true, Count: len(favourites), Channels: favourites})
	}
	if len(youtube) > 0 {
		groups = append(groups, model.ChannelGroup{Title: "YouTube", GroupID: "youtube", PlatformKey: "youtube", Collapsed: true, Count: len(youtube), Channels: youtube})
	}
	if len(tiktok) > 0 {
		groups = append(groups, model.ChannelGroup{Title: "TikTok", GroupID: "tiktok", PlatformKey: "tiktok", Collapsed: true, Count: len(tiktok), Channels: tiktok})
	}
	if len(instagram) > 0 {
		groups = append(groups, model.ChannelGroup{Title: "Instagram", GroupID: "instagram", PlatformKey: "instagram", Collapsed: true, Count: len(instagram), Channels: instagram})
	}
	if len(twitter) > 0 {
		groups = append(groups, model.ChannelGroup{Title: "X (Twitter)", GroupID: "twitter", PlatformKey: "twitter", Collapsed: true, Count: len(twitter), Channels: twitter})
	}
	if len(other) > 0 {
		groups = append(groups, model.ChannelGroup{Title: "Other", GroupID: "other", Collapsed: true, Count: len(other), Channels: other})
	}

	return groups
}

func (s *Server) handlePageVideos(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	perPage := 10_000

	opts := db.GetVideosOpts{
		Platform:        "youtube",
		Search:          q,
		Limit:           perPage,
		ExcludeMetadata: true,
	}

	count, _ := s.db.GetVideoCount(opts)
	pager := model.Pager{Page: page, PerPage: perPage, Total: count}
	opts.Offset = pager.Offset()

	videos, err := s.db.GetVideos(opts)
	if err != nil {
		slog.Error("GetVideos", "err", err)
		http.Error(w, "Internal Server Error", 500)
		return
	}

	p := s.pageProps(w, r)
	p.PageTitle = "Videos"
	p.ActiveNav = "videos"
	p.PageBadge = fmt.Sprintf("%d videos", count)
	p.PageScripts = []string{"js/infinite_page.js"}
	p.Sidebar = s.mustBuildSidebar(r)
	var live []model.YouTubeBroadcast
	channels := map[string]model.Channel{}
	if p.BroadcastsEnabled && page == 1 {
		live, err = s.db.ListYouTubeBroadcasts(db.YouTubeBroadcastQuery{States: []string{"is_live"}, Limit: -1, Order: "live"})
		if err != nil {
			slog.Error("load broadcasts", "err", err)
			http.Error(w, "Could not load broadcasts", http.StatusInternalServerError)
			return
		}
		for _, channel := range s.enrichedChannels() {
			channels[channel.ChannelID] = channel
		}
		if q != "" {
			filtered := live[:0]
			for _, broadcast := range live {
				if strings.Contains(strings.ToLower(broadcast.Title+" "+components.ChannelDisplayName(channels[broadcast.ChannelID])), strings.ToLower(q)) {
					filtered = append(filtered, broadcast)
				}
			}
			live = filtered
		}
	}

	// HTMX request — return video cards for infinite scroll
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = components.VideosPartial(p, videos, pager, q).Render(r.Context(), w)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = components.VideosPage(p, videos, pager, q, live, channels).Render(r.Context(), w)
}

func (s *Server) handlePageChannel(w http.ResponseWriter, r *http.Request) {
	channelID := canonicalProfileChannelID(r.PathValue("channelID"))
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	section := normalizeChannelVideoSection(r.URL.Query().Get("section"))
	perPage := 40
	if channelIDRe.MatchString(channelID) {
		s.observeOpenedProfile(channelID)
	}

	channel, err := s.db.GetChannel(channelID)
	var profile *model.ChannelProfile
	if (err != nil || channel == nil) && !isTwitterChannelID(channelID) {
		if p, profileErr := s.db.GetChannelProfile(channelID); profileErr == nil && channelIDRe.MatchString(channelID) && (p == nil || !p.Tombstone) {
			profile = profileForChannelID(p, channelID)
			channel = channelFromProfileOnly(channelID, profile, s.db.ResolveSubscribeURL(channelID))
			err = nil
		}
	}

	// Twitter channel without a subscription — show feed items
	if (err != nil || channel == nil) && isTwitterChannelID(channelID) {
		s.renderTwitterChannelFeed(w, r, channelID, s.db.IsChannelFollowed(channelID), false)
		return
	}
	if err != nil || channel == nil {
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}

	// Twitter/X channel with subscription — show feed items
	if channel.Platform == "twitter" {
		s.renderTwitterChannelFeed(w, r, channelID, channel.IsSubscribed, channel.IsStarred)
		return
	}

	if s.resolveAvatarPath(channelID) != "" {
		channel.AvatarURL = "/api/media/avatar/" + channelID
	} else {
		channel.AvatarURL = ""
	}
	if channel.Platform == "tiktok" || channel.Platform == "instagram" || channel.Platform == "youtube" {
		if profile == nil {
			profile, _ = s.db.GetChannelProfile(channelID)
		}
		if profile != nil && profile.Tombstone {
			profile = nil
		} else {
			profile = profileForChannelID(profile, channelID)
		}
		profile = s.profileForPresentation(profile)
	}

	opts := db.GetVideosOpts{
		Search:          q,
		Limit:           perPage,
		ExcludeMetadata: true,
		IncludeTemp:     channel.Platform == "youtube",
	}
	usesShorts := channel.Platform == "tiktok" || channel.Platform == "instagram"
	if usesShorts && section == "reposts" {
		opts.RepostedByChannelID = channelID
		opts.Platform = "shorts"
	} else {
		opts.ChannelID = channelID
	}
	count, _ := s.db.GetVideoCount(opts)
	pager := model.Pager{Page: page, PerPage: perPage, Total: count}
	opts.Offset = pager.Offset()
	videos, _ := s.db.GetVideos(opts)

	if usesShorts {
		nowMs := time.Now().UnixMilli()
		if err := s.db.AttachStoryStatusToVideos(videos, nowMs); err != nil {
			slog.Error("AttachStoryStatusToVideos channel", "channel", channelID, "err", err)
		}
		if profile != nil {
			if statuses, err := s.db.GetStoryStatusForChannelIDs([]string{channelID}, nowMs); err == nil {
				if status, ok := statuses[channelID]; ok {
					profile.StoryState = status.State
					profile.StoryCount = status.Count
					profile.StoryUnseenCount = status.UnseenCount
					if status.FirstUnseenVideoID != "" {
						profile.StoryFirstVideoID = status.FirstUnseenVideoID
					} else {
						profile.StoryFirstVideoID = status.FirstVideoID
					}
				}
			}
		}
	}

	// Full page
	p := s.pageProps(w, r)
	p.PageTitle = channel.Name
	p.PageBadge = fmt.Sprintf("%d videos", count)
	p.PageScripts = []string{"js/infinite_page.js"}
	if usesShorts {
		p.ESBundle = "js/dist/shorts.js"
	}
	p.Sidebar = s.mustBuildSidebar(r)

	// HTMX request — return video cards + next trigger for infinite scroll
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if usesShorts && page == 1 {
			_ = components.ChannelVideoSectionSwap(p, videos, *channel, pager, q, section).Render(r.Context(), w)
		} else {
			_ = components.VideoGrid(p, videos, *channel, pager, q, usesShorts, section, true).Render(r.Context(), w)
		}
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = components.ChannelPage(p, *channel, profile, videos, pager, q, channel.AvatarURL, usesShorts, section).Render(r.Context(), w)
}

func normalizeChannelVideoSection(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "reposts") {
		return "reposts"
	}
	return "moments"
}

func channelFromProfileOnly(channelID string, profile *model.ChannelProfile, url string) *model.Channel {
	platform, handle := channelIDPlatformHandle(channelID)
	if profile.Platform != "" {
		platform = profile.Platform
	}
	if profile.Handle != "" {
		handle = strings.TrimPrefix(strings.TrimSpace(profile.Handle), "@")
	}
	name := strings.TrimSpace(profile.DisplayName)
	if name == "" {
		name = handle
	}
	if name == "" {
		name = channelID
	}
	return &model.Channel{
		ChannelID:    channelID,
		SourceID:     handle,
		Name:         name,
		URL:          url,
		Platform:     platform,
		Handle:       handle,
		DisplayName:  profile.DisplayName,
		IsSubscribed: false,
	}
}

func channelIDPlatformHandle(channelID string) (string, string) {
	idx := strings.IndexByte(channelID, '_')
	if idx < 0 || idx == len(channelID)-1 {
		return "", ""
	}
	return channelID[:idx], channelID[idx+1:]
}

func isTwitterChannelID(channelID string) bool {
	lower := strings.ToLower(channelID)
	return strings.HasPrefix(lower, "twitter_") || strings.HasPrefix(lower, "x_")
}

func (s *Server) renderTwitterChannelFeed(w http.ResponseWriter, r *http.Request, channelID string, isFollowing bool, isStarred bool) {
	handle := channelID
	if idx := strings.Index(channelID, "_"); idx >= 0 {
		handle = channelID[idx+1:]
	}
	offset := 0
	if v := r.URL.Query().Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			offset = n
		}
	}
	tab := normalizeXProfileTab(r.URL.Query().Get("tab"))

	var items []model.FeedItem
	hasMore := false
	nextPageURL := ""
	if tab == "media" {
		// Like Moments, a profile media grid has one bounded collection rather
		// than user-driven pagination. Grid images stay lazy, so this avoids a
		// second navigation model without eagerly loading their media files.
		items, _ = s.db.GetFeedMediaItemsByAuthorPage(handle, xProfileMediaItemLimit, 0)
	} else {
		const pageSize = 40
		items, _ = s.db.GetFeedThreadItemsByAuthorPage(handle, pageSize+1, offset)
		hasMore = len(items) > pageSize
		if hasMore {
			items = items[:pageSize]
		}
		nextOffset := offset + len(items)
		if hasMore {
			nextPageURL = fmt.Sprintf("/channels/%s?offset=%d", url.PathEscape(channelID), nextOffset)
		}
	}
	items = feed.EnrichFeedItems(s.db, items)

	p := s.pageProps(w, r)
	if r.Header.Get("HX-Request") != "" && tab != "media" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = components.FeedItemsPartial(p, items).Render(r.Context(), w)
		_ = components.FeedScrollSentinel(nextPageURL).Render(r.Context(), w)
		return
	}

	// Pick display name: prefer items where this handle is the author,
	// then quote author, then fall back to @handle.
	displayName := ""
	for _, item := range items {
		if strings.EqualFold(item.AuthorHandle, handle) && item.AuthorDisplayName != "" {
			displayName = item.AuthorDisplayName
			break
		}
	}
	if displayName == "" {
		for _, item := range items {
			if strings.EqualFold(item.QuoteAuthorHandle, handle) && item.QuoteAuthorDisplayName != "" {
				displayName = item.QuoteAuthorDisplayName
				break
			}
		}
	}
	if displayName == "" {
		displayName = "@" + handle
	}

	profile, _ := s.db.GetChannelProfile(channelID)
	if profile != nil && profile.Tombstone {
		profile = nil
	} else {
		profile = profileForChannelID(profile, channelID)
	}
	profile = s.profileForPresentation(profile)
	if profile != nil && profile.DisplayName != "" {
		displayName = profile.DisplayName
	}

	xCh := &components.XChannelInfo{
		Handle:      handle,
		DisplayName: displayName,
		ChannelID:   channelID,
		IsFollowing: isFollowing,
		IsStarred:   isStarred,
		Profile:     profile,
		ActiveTab:   tab,
	}

	p.PageTitle = displayName
	if tab != "media" {
		if count, err := s.db.CountFeedItemsByAuthor(handle); err == nil {
			p.PageBadge = fmt.Sprintf("%d posts", count)
		} else {
			p.PageBadge = fmt.Sprintf("%d posts", len(items))
		}
	}
	p.ESBundle = "js/dist/feed.js"
	p.Sidebar = s.mustBuildSidebar(r)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = components.FeedPage(p, items, hasMore, nextPageURL, false, false, xCh, "").Render(r.Context(), w)
}

func normalizeXProfileTab(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "media") {
		return "media"
	}
	return "posts"
}

func (s *Server) handlePagePlayer(w http.ResponseWriter, r *http.Request) {
	videoID := r.PathValue("videoID")
	if r.URL.Query().Get("stream") == "" {
		if pending, err := s.db.StreamVideoNeedsCapture(videoID); err == nil && pending {
			http.Redirect(w, r, "/temp/watch?v="+url.QueryEscape(videoID)+"&mode=stream", http.StatusSeeOther)
			return
		}
	}

	video, err := s.db.GetVideo(videoID)
	if err != nil || video == nil {
		http.Redirect(w, r, "/videos", http.StatusSeeOther)
		return
	}
	video.EnrichForCard()

	hasLocalAvatar := s.resolveAvatarPath(video.ChannelID) != ""
	if hasLocalAvatar {
		video.AvatarURL = "/api/media/avatar/" + video.ChannelID
	} else {
		video.AvatarURL = ""
	}

	bookmarked, catID, _ := s.db.IsBookmarked(videoID)
	if bookmarked {
		video.BookmarkCategoryID = &catID
	}

	video.PlaybackPosition, _ = s.db.GetPlaybackPosition(videoID)
	comments, _ := s.db.GetComments(videoID, 20)
	s.projectCommentAuthorAvatars(comments)

	moreFromChannel := s.playerMoreFromChannel(*video, 4)

	sbCategories, _ := s.db.GetSetting("sponsorblock_categories",
		settings.SponsorBlockCategoriesDefault)
	dearrowMode, _ := s.db.GetSetting("dearrow_mode", "off")
	dearrowMode = settings.NormalizeDearrowMode(dearrowMode)

	nextVideo, _ := s.db.GetNextVideo(videoID)
	if nextVideo != nil {
		nextVideo.EnrichForCard()
		if s.resolveAvatarPath(nextVideo.ChannelID) != "" {
			nextVideo.AvatarURL = "/api/media/avatar/" + nextVideo.ChannelID
		}
	}
	var recommendations []model.DiscoveryVideo
	recommendationsPending := false
	if video.OwnerKind == "youtube_video" {
		var freshRecommendations bool
		recommendations, freshRecommendations, err = s.db.GetYouTubeRecommendations(videoID, 32)
		if err != nil {
			slog.Warn("GetYouTubeRecommendations", "video_id", videoID, "err", err)
		}
		recommendations = playerRelatedRecommendations(recommendations, video.VideoID, video.Title, video.ChannelID, 16)
		recommendationsPending = len(recommendations) == 0 && !freshRecommendations
		if !freshRecommendations && s.workers != nil {
			if err := s.workers.QueueYouTubeRecommendations(videoID); err != nil {
				slog.Warn("QueueYouTubeRecommendations", "video_id", videoID, "err", err)
			}
		}
	}

	p := s.pageProps(w, r)
	p.PageTitle = ResolveDearrowTitle(dearrowMode, video.Title, video.DearrowTitle, video.DearrowTitleCasual)
	p.ActiveNav = "videos"
	p.PageScripts = []string{"js/videojs_compat.js"}
	p.PageStyles = []string{"css/chat.css"}
	if p.BroadcastsEnabled && video.Platform == "youtube" && (video.Metadata == nil || video.Metadata.LiveStatus == "") {
		if status, err := s.db.YouTubeBroadcastLiveStatus(videoID); err == nil && status != "" {
			if video.Metadata == nil {
				video.Metadata = &model.VideoMetadata{}
			}
			video.Metadata.LiveStatus = status
		}
	}
	if streamID := r.URL.Query().Get("stream"); streamID != "" {
		session := s.youtubeStream(streamID)
		if session == nil || session.videoID != videoID {
			http.Redirect(w, r, "/temp/watch?v="+url.QueryEscape(videoID)+"&mode=stream", http.StatusSeeOther)
			return
		}
		p.StreamManifestURL = "/api/youtube/streams/" + session.id + "/manifest"
		p.StreamManifestType = session.manifestType
		p.StreamSessionID = session.id
		p.StreamIndexed = session.indexed
		p.StreamAudioLanguage = session.audioLanguage()
		p.StreamTextTracks = session.textTracks
		if video.Metadata == nil {
			video.Metadata = &model.VideoMetadata{}
		}
		if status, ok := session.info.Metadata["live_status"].(string); ok {
			video.Metadata.LiveStatus = status
		}
	}
	p.ESBundle = "js/dist/player.js"
	p.Sidebar = s.mustBuildSidebar(r)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = components.PlayerPage(p, *video, comments, moreFromChannel, nextVideo, recommendations, recommendationsPending, sbCategories).Render(r.Context(), w)
}

func (s *Server) playerMoreFromChannel(video model.Video, limit int) []model.Video {
	if limit <= 0 || video.ChannelID == "" || s.db.IsChannelFollowed(video.ChannelID) {
		return nil
	}
	videos, err := s.db.GetVideos(db.GetVideosOpts{
		ChannelID: video.ChannelID, Limit: limit + 1, ExcludeMetadata: true, IncludeTemp: true,
	})
	if err != nil {
		return nil
	}
	out := make([]model.Video, 0, limit)
	for _, candidate := range videos {
		if candidate.VideoID == video.VideoID || sameVideoTitle(candidate.Title, video.Title) {
			continue
		}
		out = append(out, candidate)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func playerRelatedRecommendations(videos []model.DiscoveryVideo, currentVideoID, currentTitle, channelID string, limit int) []model.DiscoveryVideo {
	out := make([]model.DiscoveryVideo, 0, limit)
	for _, video := range videos {
		if video.Source != "related" || video.ChannelID == channelID || video.VideoID == currentVideoID || sameVideoTitle(video.Title, currentTitle) {
			continue
		}
		out = append(out, video)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func sameVideoTitle(first, second string) bool {
	first = strings.ToLower(strings.Join(strings.Fields(first), " "))
	second = strings.ToLower(strings.Join(strings.Fields(second), " "))
	return first != "" && first == second
}

func (s *Server) handlePageDiscover(w http.ResponseWriter, r *http.Request) {
	videos, err := s.db.ListPreparedDiscoverVideos(80)
	if err != nil {
		slog.Warn("ListPreparedDiscoverVideos", "err", err)
	}
	pending := len(videos) == 0
	p := s.pageProps(w, r)
	p.PageTitle = p.T("discover_title", "Discover creators")
	p.ActiveNav = "discover"
	p.Sidebar = s.mustBuildSidebar(r)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = components.DiscoverPage(p, videos, pending).Render(r.Context(), w)
}

func (s *Server) handlePageFeed(w http.ResponseWriter, r *http.Request) {
	isHTMX := r.Header.Get("HX-Request") != ""

	// `offset` is a rank_position cursor within the immutable snapshot_at
	// generation carried by the page.
	offset := 0
	if v := r.URL.Query().Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			offset = n
		}
	}
	pageSize := 40

	var items []model.FeedItem
	var nextPageURL string
	hasMore := false

	// Primary path: read from the pre-built rank snapshot (same data Android uses).
	snapAt, _ := s.db.SnapshotComputedAt()
	if snapAt > 0 {
		cursorSnapAt, _ := strconv.ParseInt(r.URL.Query().Get("snapshot_at"), 10, 64)
		pageSnapAt := snapAt
		if offset > 0 && cursorSnapAt > 0 {
			pageSnapAt = cursorSnapAt
		}
		page, snapErr := s.db.ListSnapshotPage(pageSnapAt, offset, pageSize+1)
		if errors.Is(snapErr, db.ErrFeedSnapshotExpired) && !isHTMX {
			offset = 0
			pageSnapAt = snapAt
			page, snapErr = s.db.ListSnapshotPage(pageSnapAt, 0, pageSize+1)
		}
		if errors.Is(snapErr, db.ErrFeedSnapshotExpired) && isHTMX {
			w.Header().Set("HX-Refresh", "true")
			http.Error(w, "feed snapshot expired", http.StatusConflict)
			return
		}
		if snapErr != nil {
			slog.Error("ListSnapshotPage", "err", snapErr)
		} else {
			hasMore = len(page) > pageSize
			if hasMore {
				page = page[:pageSize]
			}
			items = make([]model.FeedItem, len(page))
			for i, p := range page {
				items[i] = p.Item
			}
			items = feed.EnrichFeedItems(s.db, items)
			if hasMore && len(page) > 0 {
				nextPageURL = fmt.Sprintf("/feed?offset=%d&snapshot_at=%d", page[len(page)-1].RankPosition, pageSnapAt)
			}
		}
	}

	// Until the rank snapshot is ready, serve one bounded chronological page.
	if items == nil && offset == 0 {
		rawItems, err := s.db.ListFeedItemsPage(pageSize, nil, true)
		if err != nil {
			slog.Error("ListFeedItemsPage", "err", err)
			rawItems = nil
		}
		items = feed.EnrichFeedItems(s.db, rawItems)
	}

	p := s.pageProps(w, r)

	// HTMX infinite scroll — return just items + next sentinel
	if isHTMX {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = components.FeedItemsPartial(p, items).Render(r.Context(), w)
		_ = components.FeedScrollSentinel(nextPageURL).Render(r.Context(), w)
		return
	}

	p.PageTitle = "Feed"
	p.ActiveNav = "feed"
	p.ESBundle = "js/dist/feed.js"
	p.Sidebar = s.mustBuildSidebar(r)
	if s.platformEnabled("twitter") {
		p.PageScripts = append(p.PageScripts, "vendor/shaka-player/shaka-player.compiled.js")
		lives, liveErr := s.db.ListXBroadcasts()
		p.XLives = lives
		if liveErr != nil {
			slog.Error("ListXBroadcasts", "err", liveErr)
		}
	}

	feedHeadAnchor := ""
	if headID, err := s.db.GetLatestFetchedFeedItemID(); err == nil {
		feedHeadAnchor = headID
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = components.FeedPage(p, items, hasMore, nextPageURL, true, true, nil, feedHeadAnchor).Render(r.Context(), w)
}

func (s *Server) handlePageThread(w http.ResponseWriter, r *http.Request) {
	tweetID := r.PathValue("tweetID")
	if tweetID == "" {
		http.NotFound(w, r)
		return
	}
	items, err := s.db.GetThreadTree(tweetID)
	if err != nil {
		slog.Error("GetThreadTree", "tweet_id", tweetID, "err", err)
		http.Error(w, "thread query failed", http.StatusInternalServerError)
		return
	}
	if len(items) == 0 {
		http.NotFound(w, r)
		return
	}

	items = feed.EnrichFeedItemsPreserveRows(s.db, items)

	p := s.pageProps(w, r)
	p.PageTitle = "Thread"
	p.ThreadTweetID = tweetID
	p.ActiveNav = "feed"
	p.ESBundle = "js/dist/feed.js"
	p.Sidebar = s.mustBuildSidebar(r)
	quotes, err := s.db.ListThreadQuotes(tweetID, 20)
	if err != nil {
		slog.Error("ListThreadQuotes", "tweet_id", tweetID, "err", err)
		http.Error(w, "thread query failed", http.StatusInternalServerError)
		return
	}
	quotes = feed.EnrichFeedItemsPreserveRows(s.db, quotes)

	returnHref := r.URL.Query().Get("return")
	if returnHref == "" || !strings.HasPrefix(returnHref, "/") || strings.HasPrefix(returnHref, "//") {
		returnHref = "/feed"
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.URL.Query().Get("fmt") == "partial" {
		_ = components.ThreadRoutePartial(p, items, quotes, returnHref).Render(r.Context(), w)
		return
	}
	_ = components.ThreadPage(p, items, quotes, returnHref).Render(r.Context(), w)
}

func (s *Server) handlePageLiked(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r.Context())
	if user == nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}

	cursorToken := r.URL.Query().Get("cursor")
	limit := 40

	var cursor *model.FeedCursor
	if cursorToken != "" {
		c := model.ParseFeedCursor(cursorToken)
		cursor = &c
	}

	likes, err := s.db.GetFeedLikedPage(limit+1, cursor)
	if err != nil {
		slog.Error("GetFeedLikedPage", "err", err)
		likes = nil
	}

	hasMore := len(likes) > limit
	if hasMore {
		likes = likes[:limit]
	}

	var tweetIDs []string
	for _, l := range likes {
		tweetIDs = append(tweetIDs, l.TweetID)
	}
	feedItemMap, _ := s.db.GetFeedItemsForTweetIDs(tweetIDs)

	var items []model.FeedItem
	for _, l := range likes {
		if fi, ok := feedItemMap[l.TweetID]; ok {
			fi.IsLiked = true
			items = append(items, fi)
		} else {
			items = append(items, model.FeedItem{
				TweetID:           l.TweetID,
				AuthorHandle:      l.AuthorHandle,
				AuthorDisplayName: l.AuthorDisplayName,
				SourceHandle:      l.SourceHandle,
				BodyText:          l.BodyText,
				CanonicalURL:      l.Link,
				PublishedAt:       l.PublishedAt,
				MediaJSON:         l.MediaJSON,
				AuthorAvatarURL:   l.AvatarURL,
				IsLiked:           true,
			})
		}
	}

	items = feed.EnrichFeedItems(s.db, items)

	var nextCursor string
	nextPageURL := ""
	if hasMore && len(likes) > 0 {
		last := likes[len(likes)-1]
		nextCursor = fmt.Sprintf("%d|%s", last.LikedAt.UnixMilli(), last.TweetID)
		nextPageURL = "/liked?cursor=" + url.QueryEscape(nextCursor)
	}

	p := s.pageProps(w, r)

	// HTMX infinite scroll
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = components.FeedItemsPartial(p, items).Render(r.Context(), w)
		_ = components.FeedScrollSentinel(nextPageURL).Render(r.Context(), w)
		return
	}

	p.PageTitle = "Liked"
	p.ActiveNav = "liked"
	p.PageBadge = fmt.Sprintf("%d posts", len(items))
	p.ESBundle = "js/dist/feed.js"
	p.Sidebar = s.mustBuildSidebar(r)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = components.LikedPage(p, items, hasMore, nextPageURL).Render(r.Context(), w)
}

func (s *Server) handlePageShorts(w http.ResponseWriter, r *http.Request) {
	videoHint := strings.TrimSpace(r.URL.Query().Get("video"))
	tab := db.NormalizeMomentsTab(r.URL.Query().Get("tab"))
	if strings.TrimSpace(r.URL.Query().Get("tab")) == "" {
		tab = s.db.MomentsDefaultTab()
	}
	nowMs := time.Now().UnixMilli()
	storyChannels, hasUnseenStories, _ := s.db.ListStoryChannels(nowMs, 200)
	opts := db.GetVideosOpts{
		Platform: "shorts",
		// Moments scroll oldest -> newest so new items append at the end.
		// Keep this aligned with /api/shorts/cards, GetShortsOrdinal, and Android MomentReadDao.
		OrderAsc:        true,
		MomentsMode:     tab,
		ExcludeMetadata: true,
	}

	var shorts []model.Video
	count := 0
	if tab != "stories" {
		videoIDs, err := s.db.ListShortsVideoIDs(tab)
		if err != nil {
			slog.Error("ListShortsVideoIDs shorts page", "err", err, "tab", tab)
		}
		count = len(videoIDs)
		shorts = make([]model.Video, len(videoIDs))
		for i, videoID := range videoIDs {
			shorts[i].VideoID = videoID
		}

		var hydrated []model.Video
		if count > 0 {
			opts.Limit = min(shortsInitialCardLimit, count)
			hydrated, err = s.db.GetVideos(opts)
			if err != nil {
				slog.Error("GetVideos initial shorts cards", "err", err, "tab", tab)
			}
			if err := s.db.AttachStoryStatusToVideos(hydrated, nowMs); err != nil {
				slog.Error("AttachStoryStatusToVideos shorts page", "err", err, "tab", tab)
			}
		}
		hydratedByID := make(map[string]model.Video, len(hydrated))
		for _, video := range hydrated {
			hydratedByID[video.VideoID] = video
		}
		for i := range shorts {
			if video, ok := hydratedByID[shorts[i].VideoID]; ok {
				shorts[i] = video
			}
		}
	} else {
		count = len(storyChannels)
	}
	pager := model.Pager{Page: 1, PerPage: momentsCursorPageSize, Total: count}

	p := s.pageProps(w, r)
	p.PageTitle = p.T("nav_moments", "Moments")
	p.ActiveNav = "shorts"
	if tab == "stories" {
		p.PageBadge = fmt.Sprintf("%d stories", count)
	} else {
		p.PageBadge = fmt.Sprintf("%d videos", count)
	}
	p.ESBundle = "js/dist/shorts.js"
	p.Sidebar = s.mustBuildSidebar(r)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = components.ShortsPage(p, shorts, storyChannels, hasUnseenStories, pager, videoHint, tab, shortsHydrateBatchSize).Render(r.Context(), w)
}

func (s *Server) handlePageBookmarks(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	categoryID, _ := strconv.ParseInt(r.URL.Query().Get("category_id"), 10, 64)
	selectedFilter := components.BookmarkSelection{
		Query:        strings.TrimSpace(r.URL.Query().Get("q")),
		SavedFrom:    r.URL.Query().Get("saved_from"),
		SavedThrough: r.URL.Query().Get("saved_through"),
		TimeZone:     r.URL.Query().Get("tz"),
		OldestFirst:  r.URL.Query().Get("sort") == "oldest",
		CategoryID:   categoryID,
		PostedBy:     strings.TrimPrefix(strings.ToLower(strings.TrimSpace(r.URL.Query().Get("posted_by"))), "@"),
		Tagged:       strings.TrimPrefix(strings.ToLower(strings.TrimSpace(r.URL.Query().Get("tagged"))), "@"),
		Label:        strings.TrimSpace(r.URL.Query().Get("label")),
		IsNoLabel:    r.URL.Query().Get("label_empty") == "1",
	}
	perPage := bookmarksPageSize

	categories, _ := s.db.GetBookmarkCategories()
	labelCounts, err := s.db.GetBookmarkLabelCounts()
	if err != nil {
		slog.Error("GetBookmarkLabelCounts", "err", err)
	}

	opts := db.GetBookmarksOpts{
		CategoryID: categoryID,
		PostedBy:   selectedFilter.PostedBy,
		Tagged:     selectedFilter.Tagged,
		Limit:      perPage,
	}
	opts.Query = selectedFilter.Query
	opts.OldestFirst = selectedFilter.OldestFirst
	if selectedFilter.SavedFrom != "" || selectedFilter.SavedThrough != "" {
		location := time.Local
		if selectedFilter.TimeZone != "" {
			var err error
			location, err = time.LoadLocation(selectedFilter.TimeZone)
			if err != nil {
				http.Error(w, "Invalid time zone", http.StatusBadRequest)
				return
			}
		}
		selectedFilter.TimeZone = location.String()
		if selectedFilter.SavedFrom != "" {
			date, err := time.ParseInLocation(time.DateOnly, selectedFilter.SavedFrom, location)
			if err != nil {
				http.Error(w, "Invalid start date", http.StatusBadRequest)
				return
			}
			opts.SavedFromMs = date.UnixMilli()
		}
		if selectedFilter.SavedThrough != "" {
			date, err := time.ParseInLocation(time.DateOnly, selectedFilter.SavedThrough, location)
			if err != nil {
				http.Error(w, "Invalid end date", http.StatusBadRequest)
				return
			}
			opts.SavedBeforeMs = date.AddDate(0, 0, 1).UnixMilli()
		}
		if selectedFilter.SavedFrom != "" && selectedFilter.SavedThrough != "" && selectedFilter.SavedFrom > selectedFilter.SavedThrough {
			http.Error(w, "End date must not precede start date", http.StatusBadRequest)
			return
		}
	}
	if selectedFilter.IsNoLabel {
		opts.LabelFilterMode = db.BookmarkLabelFilterNoLabel
	} else if selectedFilter.Label != "" {
		opts.LabelFilterMode = db.BookmarkLabelFilterExact
		opts.Label = selectedFilter.Label
	}
	count, err := s.db.GetBookmarkCount(opts)
	if err != nil {
		slog.Error("GetBookmarkCount", "err", err)
		http.Error(w, "Could not load bookmarks", http.StatusInternalServerError)
		return
	}
	pager := model.Pager{Page: page, PerPage: perPage, Total: count}
	opts.Offset = pager.Offset()

	bookmarks, err := s.db.GetBookmarks(opts)
	if err != nil {
		slog.Error("GetBookmarks", "err", err)
		http.Error(w, "Could not load bookmarks", http.StatusInternalServerError)
		return
	}

	// First page: mark initial visible bookmarks as eager-load
	if page <= 1 {
		for i := range bookmarks {
			if i >= 24 {
				break
			}
			bookmarks[i].EagerLoad = true
		}
	}

	p := s.pageProps(w, r)
	p.PageTitle = "Bookmarks"
	p.ActiveNav = "bookmarks"
	p.PageBadge = fmt.Sprintf("%d bookmarks", count)
	p.PageScripts = []string{"js/infinite_page.js", "js/bookmark_filters.js"}
	p.ESBundle = "js/dist/shorts.js"
	p.Sidebar = s.mustBuildSidebar(r)

	// HTMX request — return bookmark cards for infinite scroll
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = components.BookmarksPartial(p, bookmarks, pager, selectedFilter).Render(r.Context(), w)
		return
	}

	postedBy, tagged, err := s.db.GetBookmarkAccountHandles()
	if err != nil {
		slog.Error("GetBookmarkAccountHandles", "err", err)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = components.BookmarksPage(p, bookmarks, categories, labelCounts, postedBy, tagged, selectedFilter, pager).Render(r.Context(), w)
}

func (s *Server) handlePageSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))

	var ytChannels, tiktokChannels, xChannels []model.Channel
	var ytVideos, tiktokVideos []model.Video
	var xPosts []model.FeedItem

	if q != "" {
		allChannels, _ := s.db.SearchChannels(q, 50)
		for _, ch := range allChannels {
			switch ch.Platform {
			case "tiktok":
				if s.platformEnabled("tiktok") {
					tiktokChannels = append(tiktokChannels, ch)
				}
			case "twitter":
				if s.platformEnabled("twitter") {
					xChannels = append(xChannels, ch)
				}
			default:
				if s.platformEnabled("youtube") {
					ytChannels = append(ytChannels, ch)
				}
			}
		}

		allVideos, _ := s.db.SearchVideosFast(q, 200)
		for _, v := range allVideos {
			switch v.Platform {
			case "tiktok", "instagram":
				if s.platformEnabled("tiktok") {
					tiktokVideos = append(tiktokVideos, v)
				}
			default:
				if s.platformEnabled("youtube") {
					ytVideos = append(ytVideos, v)
				}
			}
		}

		if s.platformEnabled("twitter") {
			xPosts, _ = s.db.SearchFeedItems(q, 50)
		}

		if len(xPosts) > 0 {
			xPosts = feed.EnrichFeedItems(s.db, xPosts)
		}
	}

	p := s.pageProps(w, r)
	p.PageTitle = "Search"
	p.ActiveNav = "videos"
	p.ESBundle = "js/dist/feed.js"
	p.Sidebar = s.mustBuildSidebar(r)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = components.SearchPage(p, q, ytChannels, ytVideos, tiktokChannels, tiktokVideos, xChannels, xPosts).Render(r.Context(), w)
}

func (s *Server) handlePageYouTubeSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))

	var results []map[string]any
	var searchErr string

	if q != "" {
		var err error
		results, err = youtubeSearch(q, 20)
		if err != nil {
			searchErr = err.Error()
			slog.Warn("YouTube search failed", "q", q, "err", err)
		} else if err := s.db.ObserveChannels(youtubeSearchChannels(results)); err != nil {
			slog.Warn("Observe YouTube search channels", "q", q, "err", err)
		}
		for _, result := range results {
			channelID, _ := result["ChannelID"].(string)
			if s.resolveAvatarPath(channelID) != "" {
				result["AvatarURL"] = "/api/media/avatar/" + channelID
			}
		}
	}

	p := s.pageProps(w, r)
	p.PageTitle = fmt.Sprintf("YouTube: %s", q)
	p.ActiveNav = "videos"
	p.Sidebar = s.mustBuildSidebar(r)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = components.YouTubeSearchPage(p, q, results, searchErr).Render(r.Context(), w)
}

// youtubeSearch runs yt-dlp ytsearch to find YouTube videos.
func youtubeSearch(q string, limit int) ([]map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result := download.CommandRunner{}.Run(ctx, "yt-dlp", []string{
		"--dump-json", "--flat-playlist", "--no-warnings", "--quiet",
		fmt.Sprintf("ytsearch%d:%s", limit, q),
	}, download.CommandOptions{})
	if result.Err != nil {
		return nil, fmt.Errorf("yt-dlp search: %w", result.Err)
	}
	return parseYouTubeSearchOutput(result.Stdout), nil
}

func parseYouTubeSearchOutput(out []byte) []map[string]any {
	var results []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		var item map[string]any
		if err := json.Unmarshal([]byte(line), &item); err != nil {
			continue
		}
		videoID, _ := item["id"].(string)
		title, _ := item["title"].(string)
		channel, _ := item["channel"].(string)
		channelID, _ := item["channel_id"].(string)
		channelURL, _ := item["channel_url"].(string)
		uploaderID, _ := item["uploader_id"].(string)
		duration, _ := item["duration"].(float64)
		viewCount, _ := item["view_count"].(float64)
		channelID = download.CanonicalizeYouTubeChannelID(channelID, channelURL)
		if channelURL == "" && strings.HasPrefix(channelID, "youtube_UC") {
			channelURL = "https://www.youtube.com/channel/" + strings.TrimPrefix(channelID, "youtube_")
		}
		avatarURL := ""
		if handle := strings.TrimLeft(strings.TrimSpace(uploaderID), "@"); handle != "" {
			avatarURL = "https://unavatar.io/youtube/" + url.PathEscape(handle)
		}

		results = append(results, map[string]any{
			"VideoID":       videoID,
			"Title":         title,
			"ThumbnailURL":  fmt.Sprintf("https://i.ytimg.com/vi/%s/mqdefault.jpg", videoID),
			"ChannelName":   channel,
			"ChannelID":     channelID,
			"ChannelURL":    channelURL,
			"ChannelHandle": uploaderID,
			"Duration":      int(duration),
			"ViewCount":     int(viewCount),
			"Platform":      "youtube",
			"AvatarURL":     avatarURL,
		})
	}
	return results
}

func youtubeSearchChannels(results []map[string]any) []model.Channel {
	channels := make([]model.Channel, 0, len(results))
	for _, result := range results {
		channelID, _ := result["ChannelID"].(string)
		if channelID == "" {
			continue
		}
		name, _ := result["ChannelName"].(string)
		channelURL, _ := result["ChannelURL"].(string)
		handle, _ := result["ChannelHandle"].(string)
		channels = append(channels, model.Channel{
			ChannelID:   channelID,
			SourceID:    strings.TrimPrefix(channelID, "youtube_"),
			Name:        name,
			URL:         channelURL,
			Platform:    "youtube",
			Handle:      handle,
			DisplayName: name,
		})
	}
	return channels
}

// enrichedChannels fetches subscribed channels with video counts and avatars, sorted.
func (s *Server) enrichedChannels() []model.Channel {
	channels, err := s.db.GetSubscribedChannels()
	if err != nil {
		slog.Error("GetSubscribedChannels", "err", err)
		return nil
	}

	videoCounts, _ := s.db.GetAllVideoCountsByChannel()

	for i := range channels {
		ch := &channels[i]
		ch.VideoCount = videoCounts[ch.ChannelID]
		ch.AvatarURL = "/api/media/avatar/" + ch.ChannelID
	}

	sort.Slice(channels, func(i, j int) bool {
		si, sj := boolToInt(!channels[i].IsStarred), boolToInt(!channels[j].IsStarred)
		if si != sj {
			return si < sj
		}
		return strings.ToLower(channels[i].Name) < strings.ToLower(channels[j].Name)
	})

	return channels
}

// mustBuildSidebar fetches channels and delegates to buildSidebarContext.
func (s *Server) mustBuildSidebar(r *http.Request) model.SidebarContext {
	channels := s.enrichedChannels()
	return s.buildSidebarContext(r, channels)
}

func (s *Server) handlePageTempWatch(w http.ResponseWriter, r *http.Request) {
	videoID := r.URL.Query().Get("v")
	if videoID == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	youtubeURL := "https://www.youtube.com/watch?v=" + videoID
	downloadState, _, err := s.db.TempDownloadState(youtubeURL)
	if err != nil {
		slog.Error("TempDownloadState", "video_id", videoID, "err", err)
	}
	// A queued job owns readiness until its synchronous comment and metadata
	// work is complete. Its media asset can exist before then, but the temporary
	// watch redirect must not expose a partial result.
	if downloadState.Status == "" {
		owner, ok := s.videoAssetOwner(videoID)
		if ok && s.canonicalStreamAsset(owner) != nil {
			http.Redirect(w, r, "/player/"+videoID, http.StatusSeeOther)
			return
		}
	}

	// Video is not ready yet — render the queue-aware downloading page.
	p := s.pageProps(w, r)
	p.PageTitle = "Downloading..."
	p.ActiveNav = "videos"
	p.Sidebar = s.mustBuildSidebar(r)
	videoTitle := r.URL.Query().Get("title")
	thumbnailURL := r.URL.Query().Get("thumbnail")
	if video, err := s.db.GetVideo(videoID); err == nil && video != nil {
		videoTitle = p.Prefs.VideoTitle(*video)
	}
	if thumbnailURL == "" {
		thumbnailURL = "https://i.ytimg.com/vi/" + url.PathEscape(videoID) + "/mqdefault.jpg"
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = components.TempDownloadPage(p, videoID, youtubeURL, videoTitle, thumbnailURL).Render(r.Context(), w)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
