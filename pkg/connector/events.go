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
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"

	"go.mau.fi/mautrix-whatsapp/pkg/msgconv"
	"go.mau.fi/mautrix-whatsapp/pkg/waid"
)

type MessageInfoWrapper struct {
	Info types.MessageInfo
	wa   *WhatsAppClient
}

func (evt *MessageInfoWrapper) ShouldCreatePortal() bool {
	return true
}

func (evt *MessageInfoWrapper) GetPortalKey() networkid.PortalKey {
	ms := evt.Info.MessageSource
	jid := ms.Chat
	if ms.IsIncomingBroadcast() {
		if ms.IsFromMe {
			// TODO can this still be a phone number?
			jid = ms.BroadcastListOwner.ToNonAD()
		} else {
			jid = ms.Sender.ToNonAD()
			if jid.Server == types.DefaultUserServer && !ms.SenderAlt.IsEmpty() {
				jid = ms.SenderAlt.ToNonAD()
			}
		}
	} else if jid.Server == types.DefaultUserServer {
		if !ms.IsFromMe && ms.Chat.ToNonAD() == ms.Sender.ToNonAD() && !ms.SenderAlt.IsEmpty() {
			jid = ms.SenderAlt.ToNonAD()
		} else if !ms.RecipientAlt.IsEmpty() {
			jid = ms.RecipientAlt.ToNonAD()
		}
	}
	return evt.wa.makeWAPortalKey(jid)
}

func (evt *MessageInfoWrapper) AddLogContext(c zerolog.Context) zerolog.Context {
	return c.Str("message_id", evt.Info.ID).Stringer("sender_id", evt.Info.Sender)
}

func (evt *MessageInfoWrapper) GetTimestamp() time.Time {
	return evt.Info.Timestamp
}

func pickLID(main, alt types.JID) types.JID {
	if main.Server == types.DefaultUserServer && alt.Server == types.HiddenUserServer {
		return alt
	}
	return main
}

func (evt *MessageInfoWrapper) GetSender() bridgev2.EventSender {
	return evt.wa.makeEventSender(evt.wa.Main.Bridge.BackgroundCtx, pickLID(evt.Info.Sender, evt.Info.SenderAlt))
}

func (evt *MessageInfoWrapper) GetID() networkid.MessageID {
	return waid.MakeMessageIDWithAltSender(evt.Info.Chat, evt.Info.Sender, evt.Info.SenderAlt, evt.Info.ID)
}

func (evt *MessageInfoWrapper) GetTransactionID() networkid.TransactionID {
	return networkid.TransactionID(evt.GetID())
}

type WAMessageEvent struct {
	*MessageInfoWrapper
	Message  *waE2E.Message
	MsgEvent *events.Message

	parsedMessageType             string
	isUndecryptableUpsertSubEvent bool
	dontRenderEdited              bool
	postHandle                    func(bridgev2.EventHandlingResult)
}

var (
	_ bridgev2.RemoteMessage                  = (*WAMessageEvent)(nil)
	_ bridgev2.RemoteMessageUpsert            = (*WAMessageEvent)(nil)
	_ bridgev2.RemoteMessageWithTransactionID = (*WAMessageEvent)(nil)
	_ bridgev2.RemoteEventWithTimestamp       = (*WAMessageEvent)(nil)
	_ bridgev2.RemoteEventThatMayCreatePortal = (*WAMessageEvent)(nil)
	_ bridgev2.RemoteEventWithStreamOrder     = (*WAMessageEvent)(nil)
	_ bridgev2.RemoteReaction                 = (*WAMessageEvent)(nil)
	_ bridgev2.RemoteReactionRemove           = (*WAMessageEvent)(nil)
	_ bridgev2.RemoteReactionWithMeta         = (*WAMessageEvent)(nil)
	_ bridgev2.RemoteEdit                     = (*WAMessageEvent)(nil)
	_ bridgev2.RemoteMessageRemove            = (*WAMessageEvent)(nil)
	_ bridgev2.RemotePostHandlerWithResult    = (*WAMessageEvent)(nil)
)

func (evt *WAMessageEvent) GetStreamOrder() int64 {
	return evt.Info.Timestamp.Unix()
}

func (evt *WAMessageEvent) isViewOnce() bool {
	return evt.MsgEvent.IsViewOnce || evt.MsgEvent.IsViewOnceV2 || evt.MsgEvent.IsViewOnceV2Extension
}

func (evt *WAMessageEvent) AddLogContext(c zerolog.Context) zerolog.Context {
	if targetMsg := evt.GetTargetMessage(); targetMsg != "" {
		c = c.Str("target_message_id", string(targetMsg))
	}
	if evt.parsedMessageType == "edit" {
		c = c.Str("edit_inner_message_type", getMessageType(evt.Message.GetProtocolMessage().GetEditedMessage()))
	}
	return evt.MessageInfoWrapper.AddLogContext(c).Str("parsed_message_type", evt.parsedMessageType)
}

func (evt *WAMessageEvent) PreHandle(ctx context.Context, portal *bridgev2.Portal) {
	if evt.Info.AddressingMode != types.AddressingModeLID || evt.Info.Chat.Server != types.GroupServer {
		return
	}
	portalJID, err := waid.ParsePortalID(portal.ID)
	if err != nil {
		return
	}
	meta := portal.Metadata.(*waid.PortalMetadata)
	if meta.AddressingMode == types.AddressingModeLID || meta.LIDMigrationAttempted {
		return
	}
	log := zerolog.Ctx(ctx).With().Str("action", "group lid migration").Logger()
	ctx = log.WithContext(ctx)
	meta.LIDMigrationAttempted = true
	info, err := evt.wa.Client.GetGroupInfo(ctx, portalJID)
	if err != nil {
		log.Err(err).Msg("Failed to get group info for lid migration")
		return
	}
	if info.AddressingMode != types.AddressingModeLID {
		log.Warn().Msg("Received LID message, but group addressing mode isn't set to LID? Not migrating")
		return
	}
	log.Info().Msg("Resyncing group members as it appears to have switched to LID addressing mode")
	portal.UpdateInfo(ctx, evt.wa.wrapGroupInfo(ctx, info), evt.wa.UserLogin, nil, time.Time{})
	log.Debug().Msg("Finished resyncing after LID change")
}

func (evt *WAMessageEvent) addPostHandle(fn func(bridgev2.EventHandlingResult)) {
	if prev := evt.postHandle; prev != nil {
		evt.postHandle = func(res bridgev2.EventHandlingResult) {
			prev(res)
			fn(res)
		}
	} else {
		evt.postHandle = fn
	}
}

func (evt *WAMessageEvent) PostHandleWithResult(ctx context.Context, portal *bridgev2.Portal, res bridgev2.EventHandlingResult) bridgev2.EventHandlingResult {
	if ph := evt.postHandle; ph != nil {
		evt.postHandle = nil
		ph(res)
	}
	return res
}

func (evt *WAMessageEvent) ConvertEdit(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message) (*bridgev2.ConvertedEdit, error) {
	var editedMsg *waE2E.Message
	var previouslyConvertedPart *bridgev2.ConvertedMessagePart
	targetMessage := existing[0].ID
	if evt.isUndecryptableUpsertSubEvent {
		if existing[0].Metadata.(*waid.MessageMetadata).Error != waid.MsgErrDecryptionFailed {
			return nil, fmt.Errorf("%w: target message is not undecryptable", bridgev2.ErrIgnoringRemoteEvent)
		}
		// TODO db metadata needs to be updated in this case to remove the error
		editedMsg = evt.Message
	} else {
		editedMsg = events.UnwrapMessage(evt.Message.GetProtocolMessage().GetEditedMessage())
		meta := existing[0].Metadata.(*waid.MessageMetadata)
		if slices.Contains(meta.Edits, evt.Info.ID) {
			return nil, fmt.Errorf("%w: edit already handled", bridgev2.ErrIgnoringRemoteEvent)
		}
		meta.Edits = append(meta.Edits, evt.Info.ID)
		previouslyConvertedPart = evt.wa.Main.GetMediaEditCache(portal, targetMessage)
		if previouslyConvertedPart == nil && needsPreviousEditPart(editedMsg) {
			editedEvent, err := evt.wa.Main.Bridge.Bot.GetEvent(ctx, portal.MXID, existing[0].MXID)
			if err != nil {
				zerolog.Ctx(ctx).Err(err).Msg("Failed to fetch existing event for edit")
			} else if editedEvent != nil && editedEvent.Content.AsMessage().MsgType != "" {
				zerolog.Ctx(ctx).Debug().Msg("Fetched existing edit from server for caption edit")
				copiedExtra := make(map[string]any)
				for _, key := range []string{
					msgconv.FailedMediaField,
					"page.codeberg.everypizza.msc4193.spoiler",
					"town.robin.msc3725.content_warning",
				} {
					val, ok := editedEvent.Content.Raw[key]
					if ok {
						copiedExtra[key] = val
					}
				}
				previouslyConvertedPart = &bridgev2.ConvertedMessagePart{
					ID:         existing[0].PartID,
					Type:       editedEvent.Type,
					Content:    editedEvent.Content.AsMessage(),
					Extra:      copiedExtra,
					DBMetadata: meta,
				}
			} else {
				zerolog.Ctx(ctx).Debug().Msg("Didn't find existing edit on server for caption edit")
			}
		}
	}

	info := evt.Info
	editTargetID := evt.Message.GetProtocolMessage().GetKey().GetID()
	if parsedTarget, err := waid.ParseMessageID(existing[0].ID); err == nil && evt.isUndecryptableUpsertSubEvent {
		info.Chat = parsedTarget.Chat
		info.Sender = parsedTarget.Sender
		info.Sender.Device = evt.Info.Sender.Device
		info.SenderAlt = types.EmptyJID
		editTargetID = parsedTarget.ID
	}
	ctx = context.WithValue(ctx, msgconv.ContextKeyEditTargetID, editTargetID)
	isMuseRichResponse := info.Chat == types.MuseJID && !info.IsFromMe && editedMsg.GetRichResponseMessage() != nil
	var jarvisCache *jarvisMediaCacheAdapter
	if isMuseRichResponse && targetMessage != "" {
		jarvisCache = &jarvisMediaCacheAdapter{
			wa:        evt.wa.Main,
			portal:    portal,
			messageID: targetMessage,
		}
		ctx = context.WithValue(ctx, msgconv.ContextKeyJarvisMediaCache, jarvisCache)
	}
	cm := evt.wa.Main.MsgConv.ToMatrix(
		ctx, portal, evt.wa.Client, intent, editedMsg, evt.MsgEvent.RawMessage, &info, evt.isViewOnce(), false, previouslyConvertedPart,
	)
	evt.addMuseProfile(portal, cm)
	if !evt.isUndecryptableUpsertSubEvent && existing[0].Metadata.(*waid.MessageMetadata).FromHistoryBundle {
		err := evt.wa.addHistoryBundleProfile(ctx, evt.MessageInfoWrapper.GetSender().Sender, cm)
		if err != nil {
			return nil, err
		}
	}
	if evt.isUndecryptableUpsertSubEvent && len(cm.Parts) > 0 && cm.Parts[0].Type == event.EventSticker {
		cm.Parts[0].Type = event.EventMessage
		cm.Parts[0].Content.MsgType = event.MsgImage
	}
	if evt.isUndecryptableUpsertSubEvent && isFailedMedia(cm) {
		evt.addPostHandle(func(bridgev2.EventHandlingResult) {
			evt.wa.processFailedMedia(ctx, portal.PortalKey, targetMessage, cm, false)
		})
	} else if len(cm.Parts) > 0 && targetMessage != "" && editedMsg.GetRichResponseMessage() == nil {
		evt.wa.Main.AddMediaEditCache(portal, targetMessage, cm.Parts[0])
	}
	existingByID := make(map[networkid.PartID]*database.Message, len(existing))
	for _, part := range existing {
		existingByID[part.PartID] = part
	}
	edit := &bridgev2.ConvertedEdit{
		ModifiedParts: make([]*bridgev2.ConvertedEditPart, 0, min(len(cm.Parts), len(existing))),
	}
	var pendingAdds []pendingMediaCacheWrite
	var pendingDeletes []networkid.PartID
	var dirtyOnFail []networkid.PartID
	var addedParts []*bridgev2.ConvertedMessagePart
	for _, part := range cm.Parts {
		if existingPart, ok := existingByID[part.ID]; ok {
			delete(existingByID, part.ID)
			if isMuseRichResponse && (part.Content == nil || !part.Content.MsgType.IsMedia()) {
				if existingMM, ok := existingPart.Metadata.(*waid.MessageMetadata); ok && existingMM != nil {
					existingMM.DirectMediaMeta = nil
				}
			}
			var prevCached *bridgev2.ConvertedMessagePart
			if jarvisCache != nil {
				prevCached = evt.wa.Main.GetPartMediaEditCache(portal, targetMessage, part.ID, nil)
			}
			editPart := part.ToEditPart(existingPart)
			if jarvisCache != nil && isUnchangedJarvisMatrixMedia(prevCached, part) {
				editPart.DontBridge = true
			} else if evt.isUndecryptableUpsertSubEvent || evt.dontRenderEdited {
				if editPart.TopLevelExtra == nil {
					editPart.TopLevelExtra = make(map[string]any)
				}
				editPart.TopLevelExtra["com.beeper.dont_render_edited"] = true
			}
			edit.ModifiedParts = append(edit.ModifiedParts, editPart)
			if targetMessage != "" {
				if jarvisCache != nil {
					if !editPart.DontBridge {
						dirtyOnFail = append(dirtyOnFail, part.ID)
					}
					if hash, ok := jarvisCache.hashes[part.ID]; ok && part.Content != nil && part.Content.MsgType.IsMedia() {
						pendingAdds = append(pendingAdds, pendingMediaCacheWrite{
							partID: part.ID,
							hash:   hash,
							part:   msgconv.CloneConvertedPart(part),
						})
					} else {
						pendingDeletes = append(pendingDeletes, part.ID)
					}
				} else if part.ID != "" && (part.Content == nil || !part.Content.MsgType.IsMedia()) {
					pendingDeletes = append(pendingDeletes, part.ID)
				}
			}
		} else {
			addedParts = append(addedParts, part)
			if jarvisCache != nil {
				if hash, ok := jarvisCache.hashes[part.ID]; ok && part.Content != nil && part.Content.MsgType.IsMedia() {
					pendingAdds = append(pendingAdds, pendingMediaCacheWrite{
						partID: part.ID,
						hash:   hash,
						part:   msgconv.CloneConvertedPart(part),
					})
				}
			}
		}
	}
	if len(addedParts) > 0 {
		edit.AddedParts = &bridgev2.ConvertedMessage{
			Parts:      addedParts,
			Disappear:  cm.Disappear,
			ThreadRoot: cm.ThreadRoot,
		}
	}
	if len(existingByID) > 0 {
		for _, part := range existing {
			if _, ok := existingByID[part.PartID]; ok {
				edit.DeletedParts = append(edit.DeletedParts, part)
				if targetMessage != "" {
					pendingDeletes = append(pendingDeletes, part.PartID)
					if jarvisCache != nil {
						dirtyOnFail = append(dirtyOnFail, part.PartID)
					}
				}
			}
		}
	}
	if targetMessage != "" && (len(pendingAdds) > 0 || len(pendingDeletes) > 0 || len(dirtyOnFail) > 0) {
		evt.addPostHandle(func(res bridgev2.EventHandlingResult) {
			if !res.Success {
				for _, partID := range dirtyOnFail {
					evt.wa.Main.DeletePartMediaEditCache(portal, targetMessage, partID)
				}
				return
			}
			for _, add := range pendingAdds {
				evt.wa.Main.AddPartMediaEditCache(portal, targetMessage, add.partID, add.hash, add.part)
			}
			for _, partID := range pendingDeletes {
				evt.wa.Main.DeletePartMediaEditCache(portal, targetMessage, partID)
			}
		})
	}
	return edit, nil
}

type pendingMediaCacheWrite struct {
	partID networkid.PartID
	hash   []byte
	part   *bridgev2.ConvertedMessagePart
}

func isUnchangedJarvisMatrixMedia(prev, curr *bridgev2.ConvertedMessagePart) bool {
	if prev == nil || curr == nil || prev.Content == nil || curr.Content == nil {
		return false
	}
	if prev.Type != curr.Type || prev.Content.MsgType != curr.Content.MsgType || !curr.Content.MsgType.IsMedia() {
		return false
	}
	if prev.Content.Body != curr.Content.Body ||
		prev.Content.FileName != curr.Content.FileName ||
		prev.Content.URL != curr.Content.URL ||
		prev.Content.Format != curr.Content.Format ||
		prev.Content.FormattedBody != curr.Content.FormattedBody {
		return false
	}
	if (prev.Content.File == nil) != (curr.Content.File == nil) {
		return false
	}
	if prev.Content.File != nil && prev.Content.File.URL != curr.Content.File.URL {
		return false
	}
	if (prev.Content.Info == nil) != (curr.Content.Info == nil) {
		return false
	}
	if prev.Content.Info != nil {
		pi, ci := prev.Content.Info, curr.Content.Info
		if pi.MimeType != ci.MimeType || pi.Size != ci.Size || pi.Width != ci.Width || pi.Height != ci.Height || pi.Duration != ci.Duration {
			return false
		}
		if (len(pi.Extra) != 0 || len(ci.Extra) != 0) && !reflect.DeepEqual(pi.Extra, ci.Extra) {
			return false
		}
	}
	if (prev.Content.MSC1767Audio == nil) != (curr.Content.MSC1767Audio == nil) {
		return false
	}
	if prev.Content.MSC1767Audio != nil {
		pa, ca := prev.Content.MSC1767Audio, curr.Content.MSC1767Audio
		if pa.Duration != ca.Duration || !slices.Equal(pa.Waveform, ca.Waveform) {
			return false
		}
	}
	return isJarvisExtraEqual(prev.Extra, curr.Extra)
}

func isJarvisExtraEqual(a, b map[string]any) bool {
	isIgnored := func(k string) bool {
		return k == "fi.mau.whatsapp.rich_message" ||
			k == "fi.mau.whatsapp.non_json_rich_message" ||
			k == "fi.mau.whatsapp.rich_response_id"
	}
	for k, va := range a {
		if isIgnored(k) {
			continue
		}
		if vb, ok := b[k]; !ok || !reflect.DeepEqual(va, vb) {
			return false
		}
	}
	for k := range b {
		if isIgnored(k) {
			continue
		}
		if _, ok := a[k]; !ok {
			return false
		}
	}
	return true
}

func (evt *WAMessageEvent) GetSender() bridgev2.EventSender {
	sender := evt.MessageInfoWrapper.GetSender()
	if (evt.parsedMessageType == "edit" || evt.parsedMessageType == "revoke") && evt.isOwnHistoryBundleMessage() {
		if evt.parsedMessageType == "edit" {
			sender.ForceEditOrigSender = true
		} else {
			sender = bridgev2.EventSender{}
		}
	}
	return sender
}

func (evt *WAMessageEvent) isOwnHistoryBundleMessage() bool {
	target := evt.GetTargetMessage()
	parsed, err := waid.ParseMessageID(target)
	if err != nil || (parsed.Sender.ToNonAD() != evt.Info.Sender.ToNonAD() && parsed.Sender.ToNonAD() != evt.Info.SenderAlt.ToNonAD()) {
		return false
	}
	ctx := evt.wa.Main.Bridge.BackgroundCtx
	msg, err := evt.wa.Main.Bridge.DB.Message.GetFirstPartByID(ctx, evt.wa.makeWAPortalKey(evt.Info.Chat).Receiver, target)
	if err != nil || msg == nil {
		return false
	}
	meta, ok := msg.Metadata.(*waid.MessageMetadata)
	return ok && meta.FromHistoryBundle
}

func (evt *WAMessageEvent) GetTargetMessage() networkid.MessageID {
	if reactionMsg := evt.Message.GetReactionMessage(); reactionMsg != nil {
		ctx := evt.wa.UserLogin.Log.
			With().Str("action", "get reaction target message").Str("message_id", evt.Info.ID).Logger().
			WithContext(evt.wa.Main.Bridge.BackgroundCtx)
		return msgconv.KeyToMessageID(ctx, evt.wa.Client, evt.Info.Chat, evt.Info.Sender, reactionMsg.GetKey())
	} else if protocolMsg := evt.Message.GetProtocolMessage(); protocolMsg != nil {
		ctx := evt.wa.UserLogin.Log.
			With().Str("action", "get edit target message").Str("message_id", evt.Info.ID).Logger().
			WithContext(evt.wa.Main.Bridge.BackgroundCtx)
		return msgconv.KeyToMessageID(ctx, evt.wa.Client, evt.Info.Chat, evt.Info.Sender, protocolMsg.GetKey())
	}
	return ""
}

func (evt *WAMessageEvent) GetReactionEmoji() (string, networkid.EmojiID) {
	return evt.Message.GetReactionMessage().GetText(), ""
}

func (evt *WAMessageEvent) GetReactionDBMetadata() any {
	return &waid.ReactionMetadata{
		SenderDeviceID: evt.Info.Sender.Device,
	}
}

func (evt *WAMessageEvent) GetRemovedEmojiID() networkid.EmojiID {
	return ""
}

func (evt *WAMessageEvent) GetType() bridgev2.RemoteEventType {
	switch evt.parsedMessageType {
	case "reaction", "encrypted reaction":
		return bridgev2.RemoteEventReaction
	case "reaction remove":
		return bridgev2.RemoteEventReactionRemove
	case "edit":
		return bridgev2.RemoteEventEdit
	case "revoke":
		return bridgev2.RemoteEventMessageRemove
	case "ignore":
		return bridgev2.RemoteEventUnknown
	default:
		return bridgev2.RemoteEventMessageUpsert
	}
}

func (evt *WAMessageEvent) HandleExisting(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message) (bridgev2.UpsertResult, error) {
	if existing[0].Metadata.(*waid.MessageMetadata).Error == waid.MsgErrDecryptionFailed {
		evt.wa.trackUndecryptableResolved(evt.MsgEvent)
		zerolog.Ctx(ctx).Debug().
			Stringer("existing_mxid", existing[0].MXID).
			Msg("Received decryptable version of previously undecryptable message")
		evt.isUndecryptableUpsertSubEvent = true
		return bridgev2.UpsertResult{SubEvents: []bridgev2.RemoteEvent{
			&WANowDecryptableMessage{WAMessageEvent: evt, editParts: existing}},
		}, nil
	}
	zerolog.Ctx(ctx).Debug().Stringer("existing_mxid", existing[0].MXID).Msg("Ignoring duplicate message")
	return bridgev2.UpsertResult{}, nil
}

func (evt *WAMessageEvent) addMuseProfile(portal *bridgev2.Portal, converted *bridgev2.ConvertedMessage) {
	if evt.Info.Chat != types.MuseJID || evt.Info.IsFromMe || !portal.NameIsCustom {
		return
	}
	profile := &event.BeeperPerMessageProfile{
		ID:          string(portal.MXID),
		Displayname: portal.Name,
	}
	if portal.AvatarMXC != "" {
		avatarURL := portal.AvatarMXC
		profile.AvatarURL = &avatarURL
	}
	for _, part := range converted.Parts {
		if part.Content != nil {
			part.Content.BeeperPerMessageProfile = ptr.Clone(profile)
		}
	}
}

func (evt *WAMessageEvent) ConvertMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI) (*bridgev2.ConvertedMessage, error) {
	evt.wa.EnqueuePortalResync(portal, false)
	isMuseRichResponse := evt.Info.Chat == types.MuseJID && !evt.Info.IsFromMe && evt.Message.GetRichResponseMessage() != nil
	var jarvisCache *jarvisMediaCacheAdapter
	if isMuseRichResponse {
		jarvisCache = &jarvisMediaCacheAdapter{
			wa:        evt.wa.Main,
			portal:    portal,
			messageID: evt.GetID(),
		}
		ctx = context.WithValue(ctx, msgconv.ContextKeyJarvisMediaCache, jarvisCache)
	}
	converted := evt.wa.Main.MsgConv.ToMatrix(
		ctx, portal, evt.wa.Client, intent, evt.Message, evt.MsgEvent.RawMessage, &evt.Info, evt.isViewOnce(), false, nil,
	)
	evt.addMuseProfile(portal, converted)
	if isFailedMedia(converted) {
		evt.addPostHandle(func(bridgev2.EventHandlingResult) {
			evt.wa.processFailedMedia(ctx, portal.PortalKey, evt.GetID(), converted, false)
		})
	} else if jarvisCache != nil {
		msgID := evt.GetID()
		var pendingAdds []pendingMediaCacheWrite
		for _, part := range converted.Parts {
			if hash, ok := jarvisCache.hashes[part.ID]; ok && part.Content != nil && part.Content.MsgType.IsMedia() {
				pendingAdds = append(pendingAdds, pendingMediaCacheWrite{
					partID: part.ID,
					hash:   hash,
					part:   msgconv.CloneConvertedPart(part),
				})
			}
		}
		if len(pendingAdds) > 0 {
			evt.addPostHandle(func(res bridgev2.EventHandlingResult) {
				if !res.Success {
					return
				}
				for _, add := range pendingAdds {
					evt.wa.Main.AddPartMediaEditCache(portal, msgID, add.partID, add.hash, add.part)
				}
			})
		}
	} else if len(converted.Parts) > 0 && evt.Message.GetRichResponseMessage() == nil {
		evt.wa.Main.AddMediaEditCache(portal, evt.GetID(), converted.Parts[0])
	}
	return converted, nil
}

type WANowDecryptableMessage struct {
	*WAMessageEvent
	editParts []*database.Message
}

var (
	_ bridgev2.RemoteEdit                  = (*WANowDecryptableMessage)(nil)
	_ bridgev2.RemoteEventWithBundledParts = (*WANowDecryptableMessage)(nil)
)

func (evt *WANowDecryptableMessage) GetTargetDBMessage() []*database.Message {
	return evt.editParts
}

func (evt *WANowDecryptableMessage) GetTargetMessage() networkid.MessageID {
	return evt.GetID()
}

func (evt *WANowDecryptableMessage) AddLogContext(c zerolog.Context) zerolog.Context {
	if evt.editParts != nil {
		return c.Bool("from_upsert", true)
	}
	return evt.WAMessageEvent.AddLogContext(c.Bool("from_upsert", false))
}

func (evt *WANowDecryptableMessage) GetType() bridgev2.RemoteEventType {
	return bridgev2.RemoteEventEdit
}

type WAUndecryptableMessage struct {
	*MessageInfoWrapper
	Type events.UnavailableType
}

var (
	_ bridgev2.RemoteMessage                  = (*WAUndecryptableMessage)(nil)
	_ bridgev2.RemoteMessageWithTransactionID = (*WAUndecryptableMessage)(nil)
	_ bridgev2.RemoteEventWithTimestamp       = (*WAUndecryptableMessage)(nil)
	_ bridgev2.RemoteEventThatMayCreatePortal = (*WAUndecryptableMessage)(nil)
)

func (evt *WAUndecryptableMessage) GetType() bridgev2.RemoteEventType {
	return bridgev2.RemoteEventMessage
}

const UndecryptableMessageNotice = "Decrypting message from WhatsApp failed, waiting for sender to re-send... " +
	"([learn more](https://faq.whatsapp.com/general/security-and-privacy/seeing-waiting-for-this-message-this-may-take-a-while))"

const RestrictedChatMessageNotice = "This message is in a restricted chat, which WhatsApp only shows on your phone. " +
	"([learn more](https://faq.whatsapp.com/715385484388016))"

const MuseUndecryptableMessageNotice = "This Meta AI message can only be viewed in WhatsApp on your phone."

var undecryptableMessageContent event.MessageEventContent
var restrictedChatMessageContent event.MessageEventContent
var museUndecryptableMessageContent event.MessageEventContent

func init() {
	undecryptableMessageContent = format.RenderMarkdown(UndecryptableMessageNotice, true, false)
	undecryptableMessageContent.MsgType = event.MsgNotice
	restrictedChatMessageContent = format.RenderMarkdown(RestrictedChatMessageNotice, true, false)
	restrictedChatMessageContent.MsgType = event.MsgNotice
	museUndecryptableMessageContent = format.RenderMarkdown(MuseUndecryptableMessageNotice, true, false)
	museUndecryptableMessageContent.MsgType = event.MsgNotice
}

func (evt *WAUndecryptableMessage) ConvertMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI) (*bridgev2.ConvertedMessage, error) {
	extra := map[string]any{
		"fi.mau.whatsapp.undecryptable": true,
	}
	var broadcastListJID *types.JID
	if evt.Info.IsIncomingBroadcast() {
		broadcastListJID = &evt.Info.Chat
		extra["fi.mau.whatsapp.source_broadcast_list"] = evt.Info.Chat.String()
	}
	content := &undecryptableMessageContent
	switch evt.Type {
	case events.UnavailableTypeViewOnce:
		body := "You received a view once message. For added privacy, you can only open it on the WhatsApp app."
		if evt.Info.IsFromMe {
			body = "You sent a view once message from another device."
		}
		content = &event.MessageEventContent{
			MsgType: event.MsgNotice,
			Body:    body,
		}
	case events.UnavailableTypeSenderDrop:
		content = &restrictedChatMessageContent
	case "":
		if isUnreadableMuseMessage(&evt.Info) {
			content = &museUndecryptableMessageContent
		}
	}
	content = ptr.Clone(content)
	content.Mentions = &event.Mentions{}
	// TODO thread root for comments
	return &bridgev2.ConvertedMessage{
		Parts: []*bridgev2.ConvertedMessagePart{{
			Type:    event.EventMessage,
			Content: content,
			Extra:   extra,
			DBMetadata: &waid.MessageMetadata{
				SenderDeviceID:   evt.Info.Sender.Device,
				Error:            waid.MsgErrDecryptionFailed,
				BroadcastListJID: broadcastListJID,
			},
		}},
		Disappear: portal.Disappear,
	}, nil
}

func (evt *WAUndecryptableMessage) GetStreamOrder() int64 {
	return evt.Info.Timestamp.Unix()
}

type WAMediaRetry struct {
	*events.MediaRetry
	wa        *WhatsAppClient
	senderLID types.JID
	chatLID   types.JID
}

func (evt *WAMediaRetry) GetType() bridgev2.RemoteEventType {
	return bridgev2.RemoteEventEdit
}

func (evt *WAMediaRetry) GetPortalKey() networkid.PortalKey {
	return evt.wa.makeWAPortalKey(pickLID(evt.ChatID, evt.chatLID))
}

func (evt *WAMediaRetry) AddLogContext(c zerolog.Context) zerolog.Context {
	return c.
		Str("message_id", evt.MessageID).
		Stringer("sender_id", evt.SenderID).
		Stringer("chat_id", evt.ChatID).
		Bool("from_me", evt.FromMe).
		Str("wa_event_type", "media retry")
}

func (evt *WAMediaRetry) getRealSender() types.JID {
	return evt.wa.getRealSender(evt.ChatID, evt.SenderID, evt.FromMe)
}

func (evt *WAMediaRetry) GetSender() bridgev2.EventSender {
	realSender := pickLID(evt.getRealSender(), evt.senderLID)
	sender := evt.wa.makeEventSender(evt.wa.Main.Bridge.BackgroundCtx, realSender)
	sender.ForceEditOrigSender = true
	return sender
}

func (evt *WAMediaRetry) GetTargetMessage() networkid.MessageID {
	return waid.MakeMessageID(evt.ChatID, evt.getRealSender(), evt.MessageID)
}

func (evt *WAMediaRetry) GetTimestamp() time.Time {
	return evt.Timestamp
}

func (evt *WAMediaRetry) makeErrorEdit(part *database.Message, meta *msgconv.PreparedMedia, err error) *bridgev2.ConvertedEdit {
	content := &event.MessageEventContent{
		MsgType: event.MsgNotice,
		Body:    fmt.Sprintf("Failed to bridge media after re-requesting it from your phone: %v", err),
	}
	if meta.FormattedBody != "" {
		content.EnsureHasHTML()
		content.Body += "\n\n" + meta.Body
		content.FormattedBody += "<br><br>" + meta.FormattedBody
	} else if meta.Body != meta.FileName && meta.FileName != "" {
		content.Body += "\n\n" + meta.Body
	}
	return &bridgev2.ConvertedEdit{
		ModifiedParts: []*bridgev2.ConvertedEditPart{{
			Part:    part,
			Type:    event.EventMessage,
			Content: content,
		}},
	}
}

func (evt *WAMediaRetry) ConvertEdit(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message) (*bridgev2.ConvertedEdit, error) {
	meta := existing[0].Metadata.(*waid.MessageMetadata)
	if meta.DirectMediaMeta != nil {
		evt.wa.receiveDirectMediaRetry(ctx, existing[0], evt.MediaRetry)
		return nil, fmt.Errorf("%w: direct media retry", bridgev2.ErrIgnoringRemoteEvent)
	} else if meta.Error != waid.MsgErrMediaNotFound {
		return nil, fmt.Errorf("%w: message doesn't have media error", bridgev2.ErrIgnoringRemoteEvent)
	} else if meta.FailedMediaMeta == nil {
		return nil, fmt.Errorf("%w: message doesn't have media metadata", bridgev2.ErrIgnoringRemoteEvent)
	}
	var mediaMeta msgconv.PreparedMedia
	err := json.Unmarshal(meta.FailedMediaMeta, &mediaMeta)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal media metadata: %w", err)
	}
	log := zerolog.Ctx(ctx)
	retryData, err := whatsmeow.DecryptMediaRetryNotification(evt.MediaRetry, mediaMeta.FailedKeys.Key)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to decrypt media retry notification")
		return evt.makeErrorEdit(existing[0], &mediaMeta, err), nil
	} else if retryData.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS {
		errorName := waMmsRetry.MediaRetryNotification_ResultType_name[int32(retryData.GetResult())]
		if retryData.GetDirectPath() == "" {
			log.Warn().Str("error_name", errorName).Msg("Got error response in media retry notification")
			log.Debug().Any("error_content", retryData).Msg("Full error response content")
			if retryData.GetResult() == waMmsRetry.MediaRetryNotification_NOT_FOUND {
				return evt.makeErrorEdit(existing[0], &mediaMeta, whatsmeow.ErrMediaNotAvailableOnPhone), nil
			}
			return evt.makeErrorEdit(existing[0], &mediaMeta, fmt.Errorf("phone sent error response: %s", errorName)), nil
		} else {
			log.Debug().Msg("Got error response in media retry notification, but response also contains a new download URL - trying to download")
		}
	}
	log.Trace().Any("retry_content", retryData).Msg("Decrypted successful media retry response")
	err = evt.wa.mediaRetryLock.Acquire(ctx, 1)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire media retry lock: %w", err)
	}
	defer evt.wa.mediaRetryLock.Release(1)

	mediaMeta.FailedKeys.DirectPath = retryData.GetDirectPath()
	return evt.wa.Main.MsgConv.MediaRetryToMatrix(ctx, &mediaMeta, evt.wa.Client, intent, portal, existing[0]), nil
}

var (
	_ bridgev2.RemoteEdit               = (*WAMediaRetry)(nil)
	_ bridgev2.RemoteEventWithTimestamp = (*WAMediaRetry)(nil)
)
