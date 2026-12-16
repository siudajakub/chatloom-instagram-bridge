package mediadl

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

func encryptedPart(url string) *bridgev2.ConvertedMessagePart {
	file := &event.EncryptedFileInfo{EncryptedFile: *attachment.NewEncryptedFile()}
	file.URL = id.ContentURIString("mxc://example.invalid/" + url)
	return &bridgev2.ConvertedMessagePart{
		Type: event.EventMessage,
		Content: &event.MessageEventContent{
			MsgType: event.MsgVideo,
			Body:    "story.mp4",
			File:    file,
			Info:    &event.FileInfo{MimeType: "video/mp4", Size: 1234, Width: 720, Height: 1280},
		},
		Extra: map[string]any{"info": map[string]any{"fi.mau.loop": true}},
	}
}

func TestSourceKey(t *testing.T) {
	cases := map[string]*MediaRefreshMeta{
		"":                    nil,
		"story:31":            {StoryMediaID: "31", StoryReelID: "7"},
		"media:42:":           {XMATargetID: 42, XMAShortcode: "AbC"},
		"media:42:42_9":       {XMATargetID: 42, CarouselMediaID: "42_9"},
		"(attachment has no)": {AttachmentFBID: "5"},
	}
	for want, meta := range cases {
		if want == "(attachment has no)" {
			want = ""
		}
		if got := meta.SourceKey(); got != want {
			t.Errorf("SourceKey(%+v) = %q, want %q", meta, got, want)
		}
	}
}

func TestReuseCacheSharesOneUpload(t *testing.T) {
	cache := newReuseCache(8, time.Hour, time.Now)
	ctx := context.Background()
	hit, release := cache.acquire(ctx, "k")
	if hit != nil || release == nil {
		t.Fatal("first message must upload")
	}
	first := encryptedPart("first")
	cache.put("k", first)
	release()

	hit, release = cache.acquire(ctx, "k")
	if hit == nil || release != nil {
		t.Fatal("second message must reuse the upload")
	}
	second := hit.part()
	if second.Content.File.URL != first.Content.File.URL ||
		second.Content.File.Key.Key != first.Content.File.Key.Key ||
		second.Content.File.Hashes != first.Content.File.Hashes {
		t.Fatal("reused part must carry the same mxc and key")
	}
	// Callers edit parts (caption, thumbnail, external_url): copies only.
	second.Content.Info.ThumbnailURL = "mxc://example.invalid/thumb"
	second.Content.Body = "caption"
	second.Extra["external_url"] = "https://www.instagram.com/stories/x/31/"
	second.Extra["info"].(map[string]any)["fi.mau.loop"] = false
	first.Content.Info.Width = 1
	again := cache.entries["k"].part()
	if again.Content.Info.ThumbnailURL != "" || again.Content.Body != "story.mp4" ||
		again.Content.Info.Width != 720 || again.Extra["external_url"] != nil ||
		again.Extra["info"].(map[string]any)["fi.mau.loop"] != true {
		t.Fatalf("cache entry was mutated: %+v %+v", again.Content, again.Extra)
	}
}

func TestReuseCacheCopiesThumbnails(t *testing.T) {
	cache := newReuseCache(8, time.Hour, time.Now)
	first := encryptedPart("first")
	thumbFile := &event.EncryptedFileInfo{EncryptedFile: *attachment.NewEncryptedFile(), URL: "mxc://example.invalid/t"}
	first.Content.Info.ThumbnailInfo = &event.FileInfo{MimeType: "image/jpeg", Width: 9}
	first.Content.Info.ThumbnailFile = thumbFile
	cache.put("k", first)
	a, b := cache.entries["k"].part(), cache.entries["k"].part()
	if a.Content.Info.ThumbnailInfo == first.Content.Info.ThumbnailInfo ||
		a.Content.Info.ThumbnailInfo == b.Content.Info.ThumbnailInfo ||
		a.Content.Info.ThumbnailFile == b.Content.Info.ThumbnailFile ||
		a.Content.Info.ThumbnailFile == thumbFile {
		t.Fatal("thumbnail pointers are shared between messages")
	}
	a.Content.Info.ThumbnailInfo.Width = 1
	a.Content.Info.ThumbnailFile.URL = "mxc://example.invalid/other"
	first.Content.Info.ThumbnailInfo.Width = 2
	if c := cache.entries["k"].part(); c.Content.Info.ThumbnailInfo.Width != 9 ||
		c.Content.Info.ThumbnailFile.URL != "mxc://example.invalid/t" {
		t.Fatal("cache entry was mutated through a thumbnail pointer")
	}
}

func TestReuseCacheExpiresAndStaysBounded(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cache := newReuseCache(2, time.Hour, func() time.Time { return now })
	cache.put("a", encryptedPart("a"))
	now = now.Add(time.Minute)
	cache.put("b", encryptedPart("b"))
	now = now.Add(time.Minute)
	if hit, _ := cache.acquire(context.Background(), "a"); hit == nil {
		t.Fatal("a should be cached")
	}
	now = now.Add(time.Minute)
	cache.put("c", encryptedPart("c"))
	if len(cache.entries) != 2 || cache.entries["b"] != nil {
		t.Fatalf("least recently used entry must go, have %d", len(cache.entries))
	}
	now = now.Add(2 * time.Hour)
	if hit, release := cache.acquire(context.Background(), "a"); hit != nil {
		t.Fatal("expired entry reused")
	} else {
		release()
	}
}

func TestReuseCacheIgnoresPartsWithoutMedia(t *testing.T) {
	cache := newReuseCache(2, time.Hour, time.Now)
	cache.put("k", &bridgev2.ConvertedMessagePart{Content: &event.MessageEventContent{MsgType: event.MsgNotice, Body: "x"}})
	if len(cache.entries) != 0 {
		t.Fatal("a notice must not be cached")
	}
}

func TestReuseCacheConcurrentMessagesUploadOnce(t *testing.T) {
	cache := newReuseCache(8, time.Hour, time.Now)
	var uploads atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			hit, release := cache.acquire(context.Background(), "k")
			if hit != nil {
				return
			}
			uploads.Add(1)
			time.Sleep(10 * time.Millisecond)
			cache.put("k", encryptedPart("k"))
			release()
		}()
	}
	close(start)
	wg.Wait()
	if uploads.Load() != 1 {
		t.Fatalf("%d uploads, want 1", uploads.Load())
	}
}

func TestReuseCacheFailedUploadLetsTheNextTry(t *testing.T) {
	cache := newReuseCache(8, time.Hour, time.Now)
	_, release := cache.acquire(context.Background(), "k")
	waiter := make(chan bool)
	go func() {
		hit, next := cache.acquire(context.Background(), "k")
		if next != nil {
			next()
		}
		waiter <- hit == nil && next != nil
	}()
	time.Sleep(10 * time.Millisecond)
	release() // failed: nothing stored
	if !<-waiter {
		t.Fatal("after a failed upload the waiting message must upload itself")
	}
}

func TestReuseCacheWaitEndsWithContext(t *testing.T) {
	cache := newReuseCache(8, time.Hour, time.Now)
	_, release := cache.acquire(context.Background(), "k")
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if hit, next := cache.acquire(ctx, "k"); hit != nil || next != nil {
		t.Fatal("a cancelled wait uploads without the cache")
	}
}

func TestReuseCacheKeyFailsClosed(t *testing.T) {
	portal := &bridgev2.Portal{Portal: &database.Portal{MXID: "!room:example.invalid"}, Bridge: &bridgev2.Bridge{}}
	params := &ReuploadParams{ReuseKey: "story:31:full", AttachmentType: table.AttachmentTypeVideo}
	// No login (shared portal without a receiver): never share.
	if key := reuseCacheKey(context.Background(), portal, params); key != "" {
		t.Fatalf("got %q without a login", key)
	}
	portal.Receiver = "login"
	// Encryption state unknown (no Matrix connector): never share.
	if key := reuseCacheKey(context.Background(), portal, params); key != "" {
		t.Fatalf("got %q", key)
	}
	for _, p := range []*ReuploadParams{
		{AttachmentType: table.AttachmentTypeVideo},
		{ReuseKey: "story:31:full", DirectMedia: true},
		{ReuseKey: "story:31:full", AttachmentType: table.AttachmentTypeEphemeralVideo},
	} {
		if key := reuseCacheKey(context.Background(), portal, p); key != "" {
			t.Fatalf("got %q for %+v", key, p)
		}
	}
	t.Setenv("CHATLOOM_MEDIA_REUSE", "0")
	if reuseEnabled() {
		t.Fatal("kill switch ignored")
	}
}
