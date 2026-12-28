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

package msgconv

import (
	"cmp"
	"context"
	"fmt"
	"html"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exslices"
	"go.mau.fi/util/ptr"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	_ "golang.org/x/image/webp"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-whatsapp/pkg/waid"
)

type contextKey int

const (
	contextKeyClient contextKey = iota
	contextKeyIntent
	contextKeyPortal
	contextKeyPartID
	ContextKeyEditTargetID
	ContextKeyJarvisMediaCache
)

type JarvisMediaCache interface {
	Get(partID networkid.PartID, encSHA256 []byte) *bridgev2.ConvertedMessagePart
	Track(partID networkid.PartID, encSHA256 []byte)
}

func getClient(ctx context.Context) *whatsmeow.Client {
	return ctx.Value(contextKeyClient).(*whatsmeow.Client)
}

func getIntent(ctx context.Context) bridgev2.MatrixAPI {
	return ctx.Value(contextKeyIntent).(bridgev2.MatrixAPI)
}

func getPortal(ctx context.Context) *bridgev2.Portal {
	return ctx.Value(contextKeyPortal).(*bridgev2.Portal)
}

func getEditTargetID(ctx context.Context) types.MessageID {
	editID, _ := ctx.Value(ContextKeyEditTargetID).(types.MessageID)
	return editID
}

func getPartID(ctx context.Context) networkid.PartID {
	partID, _ := ctx.Value(contextKeyPartID).(networkid.PartID)
	return partID
}

func getJarvisMediaCache(ctx context.Context) JarvisMediaCache {
	cache, _ := ctx.Value(ContextKeyJarvisMediaCache).(JarvisMediaCache)
	return cache
}

func (mc *MessageConverter) getBasicUserInfo(ctx context.Context, user types.JID) (id.UserID, string, error) {
	ghost, err := mc.Bridge.GetGhostByID(ctx, waid.MakeUserID(user))
	if err != nil {
		return "", "", fmt.Errorf("failed to get ghost by ID: %w", err)
	}
	var pnJID types.JID
	if user.Server == types.DefaultUserServer {
		pnJID = user
	} else if cli := getClient(ctx); user.Server == types.HiddenUserServer && cli != nil {
		if user.User == cli.Store.GetLID().User {
			pnJID = cli.Store.GetJID()
		} else {
			pnJID, err = cli.Store.LIDs.GetPNForLID(ctx, user)
			if err != nil {
				zerolog.Ctx(ctx).Err(err).
					Stringer("lid", user).
					Msg("Failed to get PN for LID in mention bridging")
			}
		}
	}
	if !pnJID.IsEmpty() {
		portal := getPortal(ctx)
		login := mc.Bridge.GetCachedUserLoginByID(waid.MakeUserLoginID(pnJID))
		if login != nil && (portal.Receiver == "" || portal.Receiver == login.ID) {
			return login.UserMXID, cmp.Or(login.RemoteProfile.Name, ghost.Name), nil
		}
	}
	return ghost.Intent.GetMXID(), ghost.Name, nil
}

func (mc *MessageConverter) addMentions(ctx context.Context, mentionedJID []string, into *event.MessageEventContent) {
	if len(mentionedJID) == 0 {
		return
	}
	into.EnsureHasHTML()
	bodyReplacements := make([]string, 0, len(mentionedJID)*2)
	htmlReplacements := make([]string, 0, len(mentionedJID)*2)
	for _, jid := range exslices.DeduplicateUnsorted(mentionedJID) {
		parsed, err := types.ParseJID(jid)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Str("jid", jid).Msg("Failed to parse mentioned JID")
			continue
		}
		mxid, displayname, err := mc.getBasicUserInfo(ctx, parsed)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Str("jid", jid).Msg("Failed to get user info")
			continue
		}
		into.Mentions.UserIDs = append(into.Mentions.UserIDs, mxid)
		mentionText := "@" + parsed.User
		bodyReplacements = append(bodyReplacements, mentionText, displayname)
		htmlReplacements = append(htmlReplacements, mentionText, fmt.Sprintf(`<a href="%s">%s</a>`, mxid.URI().MatrixToURL(), html.EscapeString(displayname)))
	}
	replaceMentions(into, bodyReplacements, htmlReplacements)
}

const maxMentionGrowth = 64 * 1024

func mentionGrowth(text string, replacements []string) (growth int) {
	for i := 0; i < len(replacements); i += 2 {
		growth += strings.Count(text, replacements[i]) * len(replacements[i+1])
	}
	return
}

func replaceMentions(into *event.MessageEventContent, bodyReplacements, htmlReplacements []string) {
	if len(bodyReplacements) == 0 ||
		mentionGrowth(into.Body, bodyReplacements) > maxMentionGrowth ||
		mentionGrowth(into.FormattedBody, htmlReplacements) > maxMentionGrowth {
		return
	}
	into.Body = strings.NewReplacer(bodyReplacements...).Replace(into.Body)
	into.FormattedBody = strings.NewReplacer(htmlReplacements...).Replace(into.FormattedBody)
}

func (mc *MessageConverter) addGroupMentions(groupMentions []*waE2E.GroupMention, into *event.MessageEventContent) {
	if len(groupMentions) == 0 {
		return
	}
	into.EnsureHasHTML()
	bodyReplacements := make([]string, 0, len(groupMentions)*2)
	htmlReplacements := make([]string, 0, len(groupMentions)*2)
	for _, mention := range groupMentions {
		if mention.GetGroupJID() == "" || mention.GetGroupSubject() == "" {
			continue
		}
		mentionText := "@" + mention.GetGroupJID()
		replacement := "@" + mention.GetGroupSubject()
		bodyReplacements = append(bodyReplacements, mentionText, replacement)
		htmlReplacements = append(htmlReplacements, mentionText, html.EscapeString(replacement))
	}
	replaceMentions(into, bodyReplacements, htmlReplacements)
}

func (mc *MessageConverter) ToMatrix(
	ctx context.Context,
	portal *bridgev2.Portal,
	client *whatsmeow.Client,
	intent bridgev2.MatrixAPI,
	waMsg *waE2E.Message,
	rawWaMsg *waE2E.Message,
	info *types.MessageInfo,
	isViewOnce bool,
	isBackfill bool,
	previouslyConvertedPart *bridgev2.ConvertedMessagePart,
) *bridgev2.ConvertedMessage {
	if waMsg == nil {
		waMsg = &waE2E.Message{}
	}
	ctx = context.WithValue(ctx, contextKeyClient, client)
	ctx = context.WithValue(ctx, contextKeyIntent, intent)
	ctx = context.WithValue(ctx, contextKeyPortal, portal)
	var part *bridgev2.ConvertedMessagePart
	var extraParts []*bridgev2.ConvertedMessagePart
	var contextInfo *waE2E.ContextInfo
	switch {
	case waMsg.Conversation != nil, waMsg.ExtendedTextMessage != nil:
		part, contextInfo = mc.convertTextMessage(ctx, waMsg)
	case waMsg.TemplateMessage != nil:
		part, contextInfo = mc.convertTemplateMessage(ctx, info, waMsg.TemplateMessage)
	case waMsg.ButtonsMessage != nil:
		part, contextInfo = mc.convertButtonsMessage(ctx, info, waMsg.ButtonsMessage)
	case waMsg.ButtonsResponseMessage != nil:
		part, contextInfo = mc.convertButtonsResponseMessage(ctx, waMsg.ButtonsResponseMessage)
	case waMsg.InteractiveMessage != nil:
		part, contextInfo = mc.convertInteractiveMessage(ctx, info, waMsg.InteractiveMessage)
	case waMsg.InteractiveResponseMessage != nil:
		part, contextInfo = mc.convertInteractiveResponseMessage(ctx, waMsg.InteractiveResponseMessage)
	case waMsg.HighlyStructuredMessage != nil:
		part, contextInfo = mc.convertTemplateMessage(ctx, info, waMsg.HighlyStructuredMessage.GetHydratedHsm())
	case waMsg.TemplateButtonReplyMessage != nil:
		part, contextInfo = mc.convertTemplateButtonReplyMessage(ctx, waMsg.TemplateButtonReplyMessage)
	case waMsg.ListMessage != nil:
		part, contextInfo = mc.convertListMessage(ctx, waMsg.ListMessage)
	case waMsg.ListResponseMessage != nil:
		part, contextInfo = mc.convertListResponseMessage(ctx, waMsg.ListResponseMessage)
	case waMsg.PollCreationMessage != nil:
		part, contextInfo = mc.convertPollCreationMessage(ctx, waMsg.PollCreationMessage)
	case waMsg.PollCreationMessageV2 != nil:
		part, contextInfo = mc.convertPollCreationMessage(ctx, waMsg.PollCreationMessageV2)
	case waMsg.PollCreationMessageV3 != nil:
		part, contextInfo = mc.convertPollCreationMessage(ctx, waMsg.PollCreationMessageV3)
	//case waMsg.PollCreationMessageV4 != nil:
	//	part, contextInfo = mc.convertPollCreationMessage(ctx, waMsg.PollCreationMessageV4)
	case waMsg.PollCreationMessageV5 != nil:
		part, contextInfo = mc.convertPollCreationMessage(ctx, waMsg.PollCreationMessageV5)
	case waMsg.PollCreationMessageV6 != nil:
		part, contextInfo = mc.convertPollCreationMessage(ctx, waMsg.PollCreationMessageV6)
	case waMsg.PollUpdateMessage != nil:
		part, contextInfo = mc.convertPollUpdateMessage(ctx, info, waMsg.PollUpdateMessage)
	case waMsg.EventMessage != nil:
		part, contextInfo = mc.convertEventMessage(ctx, waMsg.EventMessage)
	case waMsg.EventInviteMessage != nil:
		part, contextInfo = mc.convertEventInviteMessage(ctx, waMsg.EventInviteMessage)
	case waMsg.PinInChatMessage != nil:
		part, contextInfo = mc.convertPinInChatMessage(ctx, info, waMsg.PinInChatMessage)
	case waMsg.StatusMentionMessage != nil:
		part, contextInfo = mc.convertStatusMentionMessage(ctx, info, waMsg.StatusMentionMessage)
	case waMsg.GroupStatusMentionMessage != nil:
		part, contextInfo = mc.convertStatusMentionMessage(ctx, info, waMsg.GroupStatusMentionMessage)
	case waMsg.KeepInChatMessage != nil:
		part, contextInfo = mc.convertKeepInChatMessage(ctx, waMsg.KeepInChatMessage)
	case waMsg.RichResponseMessage != nil:
		var rrParts []*bridgev2.ConvertedMessagePart
		rrParts, contextInfo = mc.convertRichResponseMessage(ctx, info, waMsg.RichResponseMessage, waMsg)
		part = rrParts[0]
		extraParts = rrParts[1:]
	case waMsg.ImageMessage != nil:
		part, contextInfo = mc.convertMediaMessage(ctx, waMsg.ImageMessage, "photo", info, isViewOnce, previouslyConvertedPart)
	case waMsg.StickerMessage != nil:
		part, contextInfo = mc.convertMediaMessage(ctx, waMsg.StickerMessage, "sticker", info, isViewOnce, previouslyConvertedPart)
		if audioMsg := waMsg.StickerMessage.GetAudioMessage(); audioMsg != nil {
			audioPartID := networkid.PartID("audio")
			audioPart, _ := mc.convertMediaMessage(context.WithValue(ctx, contextKeyPartID, audioPartID), audioMsg, "sticker sound", info, isViewOnce, nil)
			if audioPart.Content.MsgType == event.MsgAudio {
				audioPart.ID = audioPartID
				extraParts = append(extraParts, audioPart)
			}
		}
	case waMsg.VideoMessage != nil:
		part, contextInfo = mc.convertMediaMessage(ctx, waMsg.VideoMessage, "video attachment", info, isViewOnce, previouslyConvertedPart)
	case waMsg.PtvMessage != nil:
		part, contextInfo = mc.convertMediaMessage(ctx, waMsg.PtvMessage, "video message", info, isViewOnce, previouslyConvertedPart)
	case waMsg.AudioMessage != nil:
		typeName := "audio attachment"
		if waMsg.AudioMessage.GetPTT() {
			typeName = "voice message"
		}
		part, contextInfo = mc.convertMediaMessage(ctx, waMsg.AudioMessage, typeName, info, isViewOnce, previouslyConvertedPart)
	case waMsg.DocumentMessage != nil:
		part, contextInfo = mc.convertMediaMessage(ctx, waMsg.DocumentMessage, "file attachment", info, isViewOnce, previouslyConvertedPart)
	case waMsg.AlbumMessage != nil:
		part, contextInfo = mc.convertAlbumMessage(ctx, waMsg.AlbumMessage)
	case waMsg.LocationMessage != nil:
		part, contextInfo = mc.convertLocationMessage(ctx, waMsg.LocationMessage)
	case waMsg.LiveLocationMessage != nil:
		part, contextInfo = mc.convertLiveLocationMessage(ctx, waMsg.LiveLocationMessage)
	case waMsg.ContactMessage != nil:
		part, contextInfo = mc.convertContactMessage(ctx, waMsg.ContactMessage)
	case waMsg.ContactsArrayMessage != nil:
		part, contextInfo = mc.convertContactsArrayMessage(ctx, waMsg.ContactsArrayMessage)
	case waMsg.SendPaymentMessage != nil, waMsg.RequestPaymentMessage != nil,
		waMsg.DeclinePaymentRequestMessage != nil, waMsg.CancelPaymentRequestMessage != nil,
		waMsg.PaymentInviteMessage != nil:
		part, contextInfo = mc.convertPaymentMessage(ctx, waMsg)
	case waMsg.PlaceholderMessage != nil:
		part, contextInfo = mc.convertPlaceholderMessage(ctx, waMsg)
	case waMsg.GroupInviteMessage != nil:
		part, contextInfo = mc.convertGroupInviteMessage(ctx, info, waMsg.GroupInviteMessage)
	case waMsg.MessageHistoryNotice != nil:
		part, contextInfo = mc.convertMessageHistoryNotice(ctx, info, waMsg.MessageHistoryNotice)
	case waMsg.ProtocolMessage != nil && waMsg.ProtocolMessage.GetType() == waE2E.ProtocolMessage_EPHEMERAL_SETTING:
		part, contextInfo = mc.convertEphemeralSettingMessage(ctx, waMsg.ProtocolMessage, info.Timestamp, isBackfill)
	case waMsg.EncCommentMessage != nil:
		part = &bridgev2.ConvertedMessagePart{
			Type: event.EventMessage,
			Content: &event.MessageEventContent{
				Body:    "Failed to decrypt comment",
				MsgType: event.MsgNotice,
			},
		}
	default:
		part, contextInfo = mc.convertUnknownMessage(ctx, rawWaMsg)
	}

	cm := &bridgev2.ConvertedMessage{
		Parts: append([]*bridgev2.ConvertedMessagePart{part}, extraParts...),
	}
	for _, cmPart := range cm.Parts {
		cmPart.Content.Mentions = &event.Mentions{}
		if cmPart.DBMetadata == nil {
			cmPart.DBMetadata = &waid.MessageMetadata{}
		}
		dbMeta := cmPart.DBMetadata.(*waid.MessageMetadata)
		dbMeta.SenderDeviceID = info.Sender.Device
		if info.IsIncomingBroadcast() {
			dbMeta.BroadcastListJID = &info.Chat
			if cmPart.Extra == nil {
				cmPart.Extra = map[string]any{}
			}
			cmPart.Extra["fi.mau.whatsapp.source_broadcast_list"] = info.Chat.String()
		}
	}
	mc.addMentions(ctx, contextInfo.GetMentionedJID(), part.Content)
	mc.addGroupMentions(contextInfo.GetGroupMentions(), part.Content)
	if contextInfo.GetIsSpoiler() {
		for _, cmPart := range cm.Parts {
			if cmPart.Extra == nil {
				cmPart.Extra = map[string]any{}
			}
			cmPart.Extra["page.codeberg.everypizza.msc4193.spoiler"] = true
			cmPart.Extra["town.robin.msc3725.content_warning"] = map[string]any{"type": "town.robin.msc3725.spoiler"}
		}
	}
	if contextInfo.GetNonJIDMentions() == 1 {
		part.Content.Mentions.Room = true
	}

	if contextInfo.GetExpiration() > 0 {
		cm.Disappear.Timer = time.Duration(contextInfo.GetExpiration()) * time.Second
		cm.Disappear.Type = event.DisappearingTypeAfterSend
	}
	if portal.Disappear.Timer != cm.Disappear.Timer && portal.Metadata.(*waid.PortalMetadata).DisappearingTimerSetAt < contextInfo.GetEphemeralSettingTimestamp() {
		portal.UpdateDisappearingSetting(ctx, cm.Disappear, bridgev2.UpdateDisappearingSettingOpts{
			Sender:     intent,
			Timestamp:  info.Timestamp,
			Implicit:   true,
			Save:       true,
			SendNotice: true,
		})
	}
	if contextInfo.GetStanzaID() != "" {
		pcp, _ := types.ParseJID(contextInfo.GetParticipant())
		chat, _ := types.ParseJID(contextInfo.GetRemoteJID())
		if chat.IsEmpty() {
			chat, _ = waid.ParsePortalID(portal.ID)
		}
		cm.ReplyTo = &networkid.MessageOptionalPartID{
			MessageID: waid.MakeMessageID(chat, pcp, contextInfo.GetStanzaID()),
		}
		var pn, lid types.JID
		if pcp.Server == types.DefaultUserServer {
			pn = pcp
			lid, _ = getStore(client).LIDs.GetLIDForPN(ctx, pcp)
		} else if pcp.Server == types.HiddenUserServer {
			lid = pcp
			pn, _ = getStore(client).LIDs.GetPNForLID(ctx, pcp)
		} else if pcp.Server == types.BotServer {
			lid = pcp
		}
		if !pn.IsEmpty() {
			cm.ReplyToLogin = waid.MakeUserLoginID(pn)
		}
		if !lid.IsEmpty() {
			cm.ReplyToUser = waid.MakeUserID(lid)
		}
		// TODO set reply to room
	}
	if contextInfo.GetIsForwarded() {
		for _, cmPart := range cm.Parts {
			if cmPart.Content.MSC4553Forwarded == nil {
				cmPart.Content = cmPart.ToForward().WrapInContent()
			}
		}
	}
	commentTarget := waMsg.GetEncCommentMessage().GetTargetMessageKey()
	if commentTarget == nil {
		commentTarget = waMsg.GetCommentMessage().GetTargetMessageKey()
	}
	if commentTarget != nil {
		pcp, _ := types.ParseJID(commentTarget.GetParticipant())
		chat, _ := types.ParseJID(commentTarget.GetRemoteJID())
		if chat.IsEmpty() {
			chat, _ = waid.ParsePortalID(portal.ID)
		}
		cm.ThreadRoot = ptr.Ptr(waid.MakeMessageID(chat, pcp, commentTarget.GetID()))
	}
	return cm
}

func getStore(cli *whatsmeow.Client) *store.Device {
	if cli != nil {
		if currentStore := cli.Store; currentStore != nil {
			return currentStore
		}
	}
	return store.NoopDevice
}
