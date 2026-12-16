// mautrix-meta - A Matrix-Facebook Messenger and Instagram DM puppeting bridge.
// Copyright (C) 2026 Tulir Asokan
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package mediadl

import (
	"context"
	"fmt"
	"maps"
	"os"
	"sync"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/matrix"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/metaid"
)

// ChatLoom: one Matrix upload per Instagram media item.
//
// Every reply to a story carries the story, and every share of a reel or
// post carries the post. Without this, each such message downloads the
// media from Instagram again, converts it (shared videos, see
// sharedvideo.go) and uploads another copy, with its own encryption key,
// so the client cannot tell the copies apart and downloads each one.
//
// ReuploadParams.ReuseKey names the source (SourceKey: story media id, or
// post id and carousel item) and the variant (preview image or full media).
// The first upload's mxc and, in encrypted rooms, its EncryptedFileInfo
// (key, IV, hash) are kept in memory and put into later messages of the
// same login with the same source, variant and attachment type. A copy is
// only reused in a room with the same encryption state: an encrypted copy's
// key never appears in an unencrypted room, and a plaintext URL never
// replaces an encrypted upload. Every member of each room is sent the same
// content it would get anyway; the homeserver can see that the rooms share
// one media file.
//
// Bounded (reuseMaxEntries, reuseTTL), lost on restart (the next message
// uploads once more), and disabled with CHATLOOM_MEDIA_REUSE=0. Uploads with
// direct media, failed uploads and rooms not created yet are never cached.
const (
	reuseMaxEntries = 512
	// Stories expire after a day, so nearly all replies arrive within it. A
	// short lifetime also limits how many messages depend on one upload if
	// the homeserver ever purges or quarantines it.
	reuseTTL = 24 * time.Hour
)

var uploadReuse = newReuseCache(reuseMaxEntries, reuseTTL, time.Now)

func reuseEnabled() bool {
	return os.Getenv("CHATLOOM_MEDIA_REUSE") != "0"
}

// SourceKey identifies the Instagram media item behind refresh metadata:
// the story media id, or the post id and carousel item. Empty for media
// without a stable identifier (ordinary attachments).
func (mrm *MediaRefreshMeta) SourceKey() string {
	switch {
	case mrm == nil:
		return ""
	case mrm.StoryMediaID != "":
		return "story:" + mrm.StoryMediaID
	case mrm.XMATargetID != 0:
		return fmt.Sprintf("media:%d:%s", mrm.XMATargetID, mrm.CarouselMediaID)
	default:
		return ""
	}
}

type reusedUpload struct {
	url       id.ContentURIString
	file      *event.EncryptedFileInfo
	msgType   event.MessageType
	body      string
	info      event.FileInfo
	eventType event.Type
	extra     map[string]any
	expires   time.Time
	used      time.Time
}

// copyInfo copies info including what its pointers point to, so callers
// editing one message's thumbnail never touch another message.
func copyInfo(info *event.FileInfo) event.FileInfo {
	out := *info
	if info.ThumbnailInfo != nil {
		thumb := copyInfo(info.ThumbnailInfo)
		out.ThumbnailInfo = &thumb
	}
	if info.ThumbnailFile != nil {
		file := *info.ThumbnailFile
		out.ThumbnailFile = &file
	}
	return out
}

func (ru *reusedUpload) part() *bridgev2.ConvertedMessagePart {
	info := copyInfo(&ru.info)
	content := &event.MessageEventContent{
		MsgType: ru.msgType,
		Body:    ru.body,
		URL:     ru.url,
		Info:    &info,
	}
	if ru.file != nil {
		file := *ru.file
		content.File = &file
	}
	return &bridgev2.ConvertedMessagePart{
		Type:       ru.eventType,
		Content:    content,
		Extra:      copyExtra(ru.extra),
		DBMetadata: &metaid.MessageMetadata{},
	}
}

func copyExtra(extra map[string]any) map[string]any {
	out := make(map[string]any, len(extra))
	for key, value := range extra {
		if nested, ok := value.(map[string]any); ok {
			value = maps.Clone(nested)
		}
		out[key] = value
	}
	return out
}

type reuseCache struct {
	mu       sync.Mutex
	entries  map[string]*reusedUpload
	inflight map[string]chan struct{}
	max      int
	ttl      time.Duration
	now      func() time.Time
}

func newReuseCache(max int, ttl time.Duration, now func() time.Time) *reuseCache {
	return &reuseCache{
		entries:  make(map[string]*reusedUpload),
		inflight: make(map[string]chan struct{}),
		max:      max,
		ttl:      ttl,
		now:      now,
	}
}

// acquire returns the cached upload for key, or (nil, release) when the
// caller should upload and then call put and release. While another message
// uploads the same key it waits for that upload. (nil, nil): the context
// ended while waiting; upload without the cache.
func (rc *reuseCache) acquire(ctx context.Context, key string) (*reusedUpload, func()) {
	for {
		rc.mu.Lock()
		if entry := rc.getLocked(key); entry != nil {
			rc.mu.Unlock()
			return entry, nil
		}
		wait, busy := rc.inflight[key]
		if !busy {
			done := make(chan struct{})
			rc.inflight[key] = done
			rc.mu.Unlock()
			return nil, func() {
				rc.mu.Lock()
				delete(rc.inflight, key)
				rc.mu.Unlock()
				close(done)
			}
		}
		rc.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, nil
		}
	}
}

func (rc *reuseCache) getLocked(key string) *reusedUpload {
	entry, ok := rc.entries[key]
	if !ok {
		return nil
	}
	now := rc.now()
	if !now.Before(entry.expires) {
		delete(rc.entries, key)
		return nil
	}
	entry.used = now
	return entry
}

func (rc *reuseCache) put(key string, part *bridgev2.ConvertedMessagePart) {
	content := part.Content
	if content == nil || content.Info == nil || (content.URL == "" && content.File == nil) {
		return
	}
	entry := &reusedUpload{
		url:       content.URL,
		msgType:   content.MsgType,
		body:      content.Body,
		info:      copyInfo(content.Info),
		eventType: part.Type,
		extra:     copyExtra(part.Extra),
	}
	if content.File != nil {
		file := *content.File
		entry.file = &file
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	now := rc.now()
	entry.expires = now.Add(rc.ttl)
	entry.used = now
	rc.entries[key] = entry
	if len(rc.entries) <= rc.max {
		return
	}
	// Expired entries first, then the least recently used one.
	var oldestKey string
	var oldest time.Time
	for k, e := range rc.entries {
		if !now.Before(e.expires) {
			delete(rc.entries, k)
			continue
		}
		if k != key && (oldestKey == "" || e.used.Before(oldest)) {
			oldestKey, oldest = k, e.used
		}
	}
	if len(rc.entries) > rc.max && oldestKey != "" {
		delete(rc.entries, oldestKey)
	}
}

// roomEncrypted reports whether uploads for roomID are encrypted, the same
// way the Matrix connector decides in UploadMediaStream. ok is false when
// it cannot be told (unknown connector, state store error).
func roomEncrypted(ctx context.Context, br *bridgev2.Bridge, roomID id.RoomID) (encrypted, ok bool) {
	conn, isConn := br.Matrix.(*matrix.Connector)
	if !isConn || conn.StateStore == nil {
		return false, false
	}
	if conn.Config != nil && conn.Config.Encryption.Require {
		return true, true
	}
	encrypted, err := conn.StateStore.IsEncrypted(ctx, roomID)
	if err != nil {
		return false, false
	}
	return encrypted, true
}

// reuseCacheKey is the cache key of params in the current portal, or "" when
// the upload must not be shared.
func reuseCacheKey(ctx context.Context, portal *bridgev2.Portal, params *ReuploadParams) string {
	if params.ReuseKey == "" || params.DirectMedia || portal == nil || portal.MXID == "" || !reuseEnabled() {
		return ""
	}
	// View-once media is never shared with another message.
	if params.AttachmentType == table.AttachmentTypeEphemeralImage || params.AttachmentType == table.AttachmentTypeEphemeralVideo {
		return ""
	}
	encrypted, ok := roomEncrypted(ctx, portal.Bridge, portal.MXID)
	if !ok {
		return ""
	}
	var loginID networkid.UserLoginID = portal.Receiver
	if login, isLogin := ctx.Value(ContextKeyUserLogin).(*bridgev2.UserLogin); isLogin && login != nil {
		loginID = login.ID
	}
	// A shared portal has no receiver: without a login, never share.
	if loginID == "" {
		return ""
	}
	return fmt.Sprintf("%s\x00%s\x00%d\x00%t", loginID, params.ReuseKey, params.AttachmentType, encrypted)
}
