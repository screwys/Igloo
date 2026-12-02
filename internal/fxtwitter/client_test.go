package fxtwitter

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFetchUserSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/2/profile/test_user" {
			t.Errorf("path: %s", r.URL.Path)
		}
		if r.URL.Query().Get("about_account") != "1" {
			t.Error("profile request must include account region metadata")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"user":{
			"screen_name":"test_user","id":"1001","name":"Test User",
			"description":"bio","followers":1,"following":2,"statuses":3,
			"media_count":4,"likes":5,
			"avatar_url":"https://pbs.twimg.com/profile_images/x_normal.jpg",
			"banner_url":"https://pbs.twimg.com/profile_banners/1001/1",
			"location":"Somewhere else","about_account":{"based_in":"Japan"},"website":{"url":"https://example.test","display_url":"example.test"},
			"joined":"Tue Jun 02 20:12:29 +0000 2009",
			"protected":false,
			"verification":{"verified":true,"type":"individual"}
		}}`))
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Timeout: 5 * time.Second}
	u, err := c.FetchUser(context.Background(), "test_user")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if u.ScreenName != "test_user" || u.Followers != 1 || u.Tweets != 3 || !u.Verified {
		t.Fatalf("bad decode: %+v", u)
	}
	if u.Joined.Year() != 2009 {
		t.Fatalf("joined parse failed: %v", u.Joined)
	}
	if u.AccountRegion != "Japan" {
		t.Fatalf("account region = %q, want reported country", u.AccountRegion)
	}
	if u.Website != "https://example.test" {
		t.Fatalf("website = %q, want object url", u.Website)
	}
}

func TestFetchUserAccountDetails(t *testing.T) {
	for _, tt := range []struct {
		name     string
		about    string
		accurate *bool
		count    *int
	}{
		{name: "unknown", about: `{}`},
		{name: "explicit false and zero", about: `{"source":"Japan App Store","location_accurate":false,"username_changes":{"count":0}}`, accurate: new(bool), count: new(int)},
		{name: "known", about: `{"source":"Japan App Store","location_accurate":true,"username_changes":{"count":7}}`, accurate: func() *bool { v := true; return &v }(), count: func() *int { v := 7; return &v }()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"code":200,"user":{"id":"1001","screen_name":"sample_user","joined":"2009-06-02T20:12:29Z","verification":{"verified":true,"type":"individual","verified_at":"2024-03-01T00:00:00Z"},"about_account":` + tt.about + `}}`))
			}))
			defer srv.Close()
			c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Timeout: time.Second}
			u, err := c.FetchUser(context.Background(), "sample_user")
			if err != nil {
				t.Fatal(err)
			}
			d := u.AccountDetails
			if d.UserID != "1001" || d.CreatedAt != "2009-06-02T20:12:29Z" || d.VerifiedAt != "2024-03-01T00:00:00Z" || d.Verification != "individual" {
				t.Fatalf("details = %+v", d)
			}
			if (d.LocationAccurate == nil) != (tt.accurate == nil) || (d.UsernameChanges == nil) != (tt.count == nil) {
				t.Fatalf("unknown values changed: %+v", d)
			}
			if tt.accurate != nil && (*d.LocationAccurate != *tt.accurate || *d.UsernameChanges != *tt.count || d.Source != "Japan App Store") {
				t.Fatalf("reported values changed: %+v", d)
			}
			encoded, err := json.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			if tt.accurate == nil && (strings.Contains(string(encoded), "location_accurate") || strings.Contains(string(encoded), "username_changes")) {
				t.Fatalf("unknown values were serialized: %s", encoded)
			}
		})
	}
}

func TestFetchUserStringWebsite(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"user":{
			"screen_name":"test_user","id":"1001","name":"Test User",
			"website":"https://example.test",
			"verification":{"verified":false}
		}}`))
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Timeout: 5 * time.Second}
	u, err := c.FetchUser(context.Background(), "test_user")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if u.Website != "https://example.test" {
		t.Fatalf("website = %q, want string website", u.Website)
	}
}

func TestFetchUserEmptyBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Timeout: 5 * time.Second}
	_, err := c.FetchUser(context.Background(), "nope")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestFetchUserNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Timeout: 5 * time.Second}
	_, err := c.FetchUser(context.Background(), "nope")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestFetchUserNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Timeout: 5 * time.Second}
	_, err := c.FetchUser(context.Background(), "x")
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("expected transient err, got %v", err)
	}
}

func TestFetchUserMalformed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{not json"))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Timeout: 5 * time.Second}
	_, err := c.FetchUser(context.Background(), "x")
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("expected decode err, got %v", err)
	}
}

func TestFetchTweetReply(t *testing.T) {
	const fixture = `{
		"code": 200, "message": "OK",
		"tweet": {
			"id": "1000000000000000001",
			"text": "@user_beta reply text here",
			"lang": "en",
			"author": {
				"screen_name": "user_alpha",
				"name": "User Alpha",
				"avatar_url": "https://pbs.twimg.com/profile_images/111/x.jpg"
			},
			"replying_to": "user_beta",
			"replying_to_status": "1000000000000000000",
			"created_at": "Mon Apr 21 10:00:00 +0000 2026"
		}
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user_alpha/status/1000000000000000001" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(fixture))
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Timeout: 2 * time.Second}
	tw, err := c.FetchTweet(context.Background(), "user_alpha", "1000000000000000001")
	if err != nil {
		t.Fatalf("FetchTweet: %v", err)
	}
	if tw.ID != "1000000000000000001" {
		t.Errorf("ID: got %q", tw.ID)
	}
	if tw.AuthorHandle != "user_alpha" {
		t.Errorf("AuthorHandle: got %q", tw.AuthorHandle)
	}
	if tw.AuthorDisplayName != "User Alpha" {
		t.Errorf("AuthorDisplayName: got %q", tw.AuthorDisplayName)
	}
	if tw.ReplyToHandle != "user_beta" {
		t.Errorf("ReplyToHandle: got %q", tw.ReplyToHandle)
	}
	if tw.ReplyToStatus != "1000000000000000000" {
		t.Errorf("ReplyToStatus: got %q", tw.ReplyToStatus)
	}
	if tw.Lang != "en" {
		t.Errorf("Lang: got %q", tw.Lang)
	}
	if tw.CreatedAt.IsZero() {
		t.Error("CreatedAt should be set")
	}
}

func TestFetchTweetUsesVisibleTextRange(t *testing.T) {
	const fixture = `{
		"code": 200, "message": "OK",
		"tweet": {
			"id": "1000000000000000011",
			"text": "@user_beta @tool_account visible reply",
			"raw_text": {
				"text": "@user_beta @tool_account visible reply",
				"display_text_range": [25, 38],
				"facets": [
					{"type": "mention", "original": "user_beta"},
					{"type": "mention", "original": "tool_account"}
				]
			},
			"author": {"screen_name": "user_alpha", "name": "User Alpha"},
			"replying_to": "user_beta",
			"replying_to_status": "1000000000000000010"
		}
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(fixture))
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Timeout: 2 * time.Second}
	tw, err := c.FetchTweet(context.Background(), "user_alpha", "1000000000000000011")
	if err != nil {
		t.Fatal(err)
	}
	if tw.Text != "visible reply" {
		t.Fatalf("Text = %q, want visible reply", tw.Text)
	}
	wantMentions := []string{"user_beta", "tool_account"}
	if len(tw.MentionHandles) != len(wantMentions) {
		t.Fatalf("MentionHandles = %v, want %v", tw.MentionHandles, wantMentions)
	}
	for i, want := range wantMentions {
		if tw.MentionHandles[i] != want {
			t.Fatalf("MentionHandles[%d] = %q, want %q", i, tw.MentionHandles[i], want)
		}
	}
}

func TestVisibleTweetTextPreservesProcessedURLs(t *testing.T) {
	got := visibleTweetText(
		"@user_beta see https://example.test/article",
		"@user_beta see https://t.co/sample",
		[]int{11, 34},
	)
	if got != "see https://example.test/article" {
		t.Fatalf("visible text = %q", got)
	}
	if got := visibleTweetText("@user_beta 😀 reply", "@user_beta 😀 reply", []int{11, 18}); got != "😀 reply" {
		t.Fatalf("code point visible text = %q", got)
	}
}

func TestFetchTweetNonReply(t *testing.T) {
	const fixture = `{"code": 200, "message": "OK", "tweet": {
		"id": "2000000000000000001",
		"text": "Standalone tweet",
		"author": {"screen_name": "user_x", "name": "User X", "avatar_url": "https://example/x.jpg"}
	}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(fixture))
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Timeout: 2 * time.Second}
	tw, err := c.FetchTweet(context.Background(), "user_x", "2000000000000000001")
	if err != nil {
		t.Fatalf("FetchTweet: %v", err)
	}
	if tw.ReplyToHandle != "" || tw.ReplyToStatus != "" {
		t.Errorf("non-reply should have empty reply fields, got %q/%q", tw.ReplyToHandle, tw.ReplyToStatus)
	}
}

func TestFetchTweetWithMedia(t *testing.T) {
	const fixture = `{
		"code": 200, "message": "OK",
		"tweet": {
			"id": "3000000000000000001",
			"text": "look at these photos",
			"author": {"screen_name": "user_alpha", "name": "User Alpha", "avatar_url": "https://example/a.jpg"},
			"media": {
				"all": [
					{"type": "photo", "url": "https://pbs.twimg.com/media/AAAA.jpg?name=orig"},
					{"type": "video", "url": "https://video.twimg.com/v/BBBB.mp4"}
				]
			}
		}
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(fixture))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Timeout: 2 * time.Second}
	tw, err := c.FetchTweet(context.Background(), "user_alpha", "3000000000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if tw.MediaJSON == "" {
		t.Fatal("MediaJSON should be populated")
	}
	if !strings.Contains(tw.MediaJSON, "AAAA.jpg") || !strings.Contains(tw.MediaJSON, "BBBB.mp4") {
		t.Errorf("MediaJSON missing entries: %q", tw.MediaJSON)
	}
	if !strings.Contains(tw.MediaJSON, `"type":"photo"`) || !strings.Contains(tw.MediaJSON, `"type":"video"`) {
		t.Errorf("MediaJSON types wrong: %q", tw.MediaJSON)
	}
}

func TestFetchTweetWithQuote(t *testing.T) {
	const fixture = `{
		"code": 200, "message": "OK",
		"tweet": {
			"id": "4000000000000000001",
			"text": "parent quote text",
			"author": {"screen_name": "parent_author", "name": "Parent Author", "avatar_url": "https://pbs.twimg.com/profile_images/p.jpg"},
			"quote": {
				"id": "4000000000000000000",
				"text": "quoted text",
				"lang": "en",
				"author": {"screen_name": "quote_author", "name": "Quote Author", "avatar_url": "https://pbs.twimg.com/profile_images/q.jpg"},
				"created_at": "Mon Apr 21 09:00:00 +0000 2026",
				"media": {
					"all": [
						{"type": "photo", "url": "https://pbs.twimg.com/media/QUOTE.jpg?name=orig", "width": 1200, "height": 800}
					]
				}
			}
		}
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(fixture))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Timeout: 2 * time.Second}
	tw, err := c.FetchTweet(context.Background(), "parent_author", "4000000000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if tw.Quote == nil {
		t.Fatal("Quote should be populated")
	}
	if tw.Quote.ID != "4000000000000000000" || tw.Quote.AuthorHandle != "quote_author" || tw.Quote.Text != "quoted text" {
		t.Fatalf("quote = %+v", tw.Quote)
	}
	if !strings.Contains(tw.Quote.MediaJSON, "QUOTE.jpg") || !strings.Contains(tw.Quote.MediaJSON, `"width":1200`) {
		t.Fatalf("quote media = %q", tw.Quote.MediaJSON)
	}
}

func TestFetchTweetNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Timeout: 2 * time.Second}
	_, err := c.FetchTweet(context.Background(), "user_x", "9999999999999999999")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestUpgradeBannerURL(t *testing.T) {
	in := "https://pbs.twimg.com/profile_banners/1001/1774145451"
	want := in + "/1500x500"
	if got := UpgradeBannerURL(in); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if got := UpgradeBannerURL(""); got != "" {
		t.Fatalf("empty in should yield empty out, got %q", got)
	}
}
