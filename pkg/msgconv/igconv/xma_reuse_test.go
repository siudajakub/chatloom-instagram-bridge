package igconv

import (
	"testing"

	"go.mau.fi/mautrix-meta/pkg/instameow/slidetypes"
	"go.mau.fi/mautrix-meta/pkg/msgconv/mediadl"
)

func TestXMASourceKeyMatchesFetchedMedia(t *testing.T) {
	cases := []struct {
		xma  slidetypes.XMAContent
		want string
	}{
		// Every reply to one story names the same story, whoever replies.
		{slidetypes.XMAContent{TargetURL: "https://www.instagram.com/stories/a.user/3100000000000000001/?reel_id=7"}, "story:3100000000000000001"},
		{slidetypes.XMAContent{TargetURL: "https://www.instagram.com/stories/a.user/3100000000000000001", TargetID: "99"}, "story:3100000000000000001"},
		{slidetypes.XMAContent{TargetURL: "https://www.instagram.com/reel/AbC/", TargetID: "42"}, "media:42:"},
		{slidetypes.XMAContent{TargetURL: "https://www.instagram.com/p/AbC/?carousel_share_child_media_id=42_9", TargetID: "42"}, "media:42:42_9"},
		{slidetypes.XMAContent{TargetURL: "https://www.instagram.com/a.user/"}, ""},
		{slidetypes.XMAContent{TargetURL: "https://www.instagram.com/stories/a.user/x/"}, ""},
		{slidetypes.XMAContent{TargetURL: "://bad", TargetID: "42"}, ""},
	}
	for _, c := range cases {
		if got := xmaSourceKey(&c.xma); got != c.want {
			t.Errorf("xmaSourceKey(%q, %q) = %q, want %q", c.xma.TargetURL, c.xma.TargetID, got, c.want)
		}
	}
	// The preview key and the fetched item's key name the same source.
	story := &mediadl.MediaRefreshMeta{StoryMediaID: "3100000000000000001", StoryReelID: "7"}
	if story.SourceKey() != xmaSourceKey(&cases[0].xma) {
		t.Fatal("preview and fetched story keys differ")
	}
	post := &mediadl.MediaRefreshMeta{XMATargetID: 42, XMAShortcode: "AbC", CarouselMediaID: "42_9"}
	if post.SourceKey() != xmaSourceKey(&cases[3].xma) {
		t.Fatal("preview and fetched post keys differ")
	}
}
