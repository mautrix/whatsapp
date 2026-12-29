// mautrix-whatsapp - A Matrix-WhatsApp puppeting bridge.
// Copyright (C) 2024 Tulir Asokan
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

package connector

import (
	"context"
	"maps"
	"slices"
	"time"

	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-whatsapp/pkg/waid"
)

type MediaEditCacheKey struct {
	MessageID  networkid.MessageID
	PortalMXID id.RoomID
}

type MediaEditCacheValue struct {
	Part   *bridgev2.ConvertedMessagePart
	Expiry time.Time
}

type MediaEditCache map[MediaEditCacheKey]MediaEditCacheValue

func (wa *WhatsAppConnector) mediaEditCacheExpireLoop(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Minute)
	ctxDone := ctx.Done()
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-ctxDone:
			return
		}
		wa.expireMediaEditCache()
	}
}

func cloneMessageContent(content *event.MessageEventContent) *event.MessageEventContent {
	if content == nil {
		return nil
	}
	cloned := ptr.Clone(content)
	cloned.NewContent = nil
	cloned.RelatesTo = nil
	if cloned.Mentions != nil {
		cloned.Mentions = &event.Mentions{
			UserIDs: slices.Clone(cloned.Mentions.UserIDs),
			Room:    cloned.Mentions.Room,
		}
	}
	if cloned.MSC4553Forwarded != nil {
		cloned.MSC4553Forwarded = ptr.Clone(cloned.MSC4553Forwarded)
		cloned.MSC4553Forwarded.Content = cloneMessageContent(cloned.MSC4553Forwarded.Content)
	}
	return cloned
}

func cloneConvertedMessagePart(part *bridgev2.ConvertedMessagePart) *bridgev2.ConvertedMessagePart {
	if part == nil {
		return nil
	}
	cloned := ptr.Clone(part)
	cloned.Content = cloneMessageContent(part.Content)
	cloned.Extra = maps.Clone(part.Extra)
	if meta, ok := part.DBMetadata.(*waid.MessageMetadata); ok && meta != nil {
		cloned.DBMetadata = ptr.Clone(meta)
	}
	return cloned
}

func (wa *WhatsAppConnector) AddMediaEditCache(portal *bridgev2.Portal, messageID networkid.MessageID, converted *bridgev2.ConvertedMessagePart) {
	if converted == nil || converted.Content == nil || (converted.Type != event.EventSticker && !converted.Content.MsgType.IsMedia()) {
		return
	}
	wa.mediaEditCacheLock.Lock()
	defer wa.mediaEditCacheLock.Unlock()
	wa.mediaEditCache[MediaEditCacheKey{
		MessageID:  messageID,
		PortalMXID: portal.MXID,
	}] = MediaEditCacheValue{
		Part:   cloneConvertedMessagePart(converted),
		Expiry: time.Now().Add(EditMaxAge + 5*time.Minute),
	}
}

func (wa *WhatsAppConnector) GetMediaEditCache(portal *bridgev2.Portal, messageID networkid.MessageID) *bridgev2.ConvertedMessagePart {
	wa.mediaEditCacheLock.RLock()
	defer wa.mediaEditCacheLock.RUnlock()
	value, ok := wa.mediaEditCache[MediaEditCacheKey{
		MessageID:  messageID,
		PortalMXID: portal.MXID,
	}]
	if !ok || time.Until(value.Expiry) < 0 {
		return nil
	}
	return cloneConvertedMessagePart(value.Part)
}

func (wa *WhatsAppConnector) expireMediaEditCache() {
	wa.mediaEditCacheLock.Lock()
	defer wa.mediaEditCacheLock.Unlock()
	for key, value := range wa.mediaEditCache {
		if time.Until(value.Expiry) < 0 {
			delete(wa.mediaEditCache, key)
		}
	}
}
