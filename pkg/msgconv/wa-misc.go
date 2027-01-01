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
	"context"
	"encoding/base64"
	"fmt"
	"html"
	"html/template"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exerrors"
	"go.mau.fi/util/exfmt"
	"go.mau.fi/util/ptr"
	"go.mau.fi/whatsmeow/proto/waAICommonDeprecated"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"

	"go.mau.fi/mautrix-whatsapp/pkg/waid"
)

func (mc *MessageConverter) convertUnknownMessage(ctx context.Context, msg *waE2E.Message) (*bridgev2.ConvertedMessagePart, *waE2E.ContextInfo) {
	data, _ := proto.Marshal(msg)
	encodedMsg := base64.StdEncoding.EncodeToString(data)
	extra := make(map[string]any)
	if len(encodedMsg) < 16*1024 {
		extra["fi.mau.whatsapp.unsupported_message_data"] = encodedMsg
	}
	return &bridgev2.ConvertedMessagePart{
		Type: event.EventMessage,
		Content: &event.MessageEventContent{
			MsgType: event.MsgNotice,
			Body:    "Unknown message type, please view it on the WhatsApp app",
		},
		Extra: extra,
	}, nil
}

var otpContent = format.RenderMarkdown("You received a one-time passcode. For added security, you can only see it on your primary device for WhatsApp. [Learn more](https://faq.whatsapp.com/372839278914311)", true, false)

func init() {
	otpContent.MsgType = event.MsgNotice
}

func (mc *MessageConverter) convertPlaceholderMessage(ctx context.Context, rawMsg *waE2E.Message) (*bridgev2.ConvertedMessagePart, *waE2E.ContextInfo) {
	if rawMsg.GetPlaceholderMessage().GetType() == waE2E.PlaceholderMessage_MASK_LINKED_DEVICES {
		return &bridgev2.ConvertedMessagePart{
			Type:    event.EventMessage,
			Content: ptr.Clone(&otpContent),
		}, nil
	} else {
		return mc.convertUnknownMessage(ctx, rawMsg)
	}
}

const inviteMsg = `%s<hr/>This invitation to join "%s" expires at %s. Reply to this message with <code>%s accept</code> to accept the invite.`
const inviteMsgBroken = `%s<hr/>This invitation to join "%s" expires at %s. However, the invite message is broken or unsupported and cannot be accepted.`
const GroupInviteMetaField = "fi.mau.whatsapp.invite"

func (mc *MessageConverter) convertGroupInviteMessage(ctx context.Context, info *types.MessageInfo, msg *waE2E.GroupInviteMessage) (*bridgev2.ConvertedMessagePart, *waE2E.ContextInfo) {
	expiry := time.Unix(msg.GetInviteExpiration(), 0)
	template := inviteMsg
	var extraAttrs map[string]any
	var inviteMeta *waid.GroupInviteMeta
	groupJID, err := types.ParseJID(msg.GetGroupJID())
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Str("invite_group_jid", msg.GetGroupJID()).Msg("Failed to parse invite group JID")
		template = inviteMsgBroken
	} else {
		inviteMeta = &waid.GroupInviteMeta{
			JID:           groupJID,
			Code:          msg.GetInviteCode(),
			Expiration:    msg.GetInviteExpiration(),
			Inviter:       info.Sender.ToNonAD(),
			GroupName:     msg.GetGroupName(),
			IsParentGroup: msg.GetGroupType() == waE2E.GroupInviteMessage_PARENT,
		}
		extraAttrs = map[string]any{
			GroupInviteMetaField: inviteMeta,
		}
	}

	htmlMessage := fmt.Sprintf(template, event.TextToHTML(msg.GetCaption()), html.EscapeString(msg.GetGroupName()), expiry, mc.Bridge.Config.CommandPrefix)
	content := &event.MessageEventContent{
		MsgType:       event.MsgText,
		Body:          format.HTMLToText(htmlMessage),
		Format:        event.FormatHTML,
		FormattedBody: htmlMessage,
	}
	return &bridgev2.ConvertedMessagePart{
		Type:    event.EventMessage,
		Content: content,
		Extra:   extraAttrs,
		DBMetadata: &waid.MessageMetadata{
			GroupInvite: inviteMeta,
		},
	}, msg.GetContextInfo()
}

func (mc *MessageConverter) formatMessageHistoryNoticeJID(ctx context.Context, jid types.JID) string {
	_, displayName, err := mc.getBasicUserInfo(ctx, jid)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Stringer("jid", jid).Msg("Failed to get user info for message history notice")
	} else if displayName != "" {
		return displayName
	}
	switch jid.Server {
	case types.DefaultUserServer:
		return "+" + jid.User
	default:
		return "Unknown user " + jid.String()
	}
}

const maxMessageHistoryNoticeReceivers = 5

var others = exfmt.Pluralizable("other")

func (mc *MessageConverter) formatMessageHistoryNoticeReceivers(ctx context.Context, receivers []string) string {
	receiverLimit := min(len(receivers), maxMessageHistoryNoticeReceivers)
	receiverNames := make([]string, 0, receiverLimit)
	for _, receiver := range receivers[:receiverLimit] {
		jid, err := types.ParseJID(receiver)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Str("receiver", receiver).Msg("Failed to parse message history receiver JID")
			receiverNames = append(receiverNames, receiver)
		} else {
			receiverNames = append(receiverNames, mc.formatMessageHistoryNoticeJID(ctx, jid))
		}
	}
	receiverText := strings.Join(receiverNames, ", ")
	if len(receivers) > receiverLimit {
		receiverText = fmt.Sprintf("%s + %s", receiverText, others(len(receivers)-receiverLimit))
	}
	return receiverText
}

func (mc *MessageConverter) messageHistoryNoticeLocation(ctx context.Context) *time.Location {
	portal := getPortal(ctx)
	loginID := portal.Receiver
	if loginID == "" {
		loginID = waid.MakeUserLoginID(getClient(ctx).Store.GetJID().ToNonAD())
	}
	if login := mc.Bridge.GetCachedUserLoginByID(loginID); login != nil {
		meta, _ := login.Metadata.(*waid.UserLoginMetadata)
		loc, err := meta.LoadTimezone()
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Str("timezone", meta.Timezone).Msg("Failed to load user timezone for message history notice")
		} else if loc != nil {
			return loc
		}
	}
	return time.Local
}

func (mc *MessageConverter) convertMessageHistoryNotice(ctx context.Context, info *types.MessageInfo, msg *waE2E.MessageHistoryNotice) (*bridgev2.ConvertedMessagePart, *waE2E.ContextInfo) {
	metadata := msg.GetMessageHistoryMetadata()

	sender := mc.formatMessageHistoryNoticeJID(ctx, info.Sender)
	body := fmt.Sprintf("%s sent message history", sender)
	if receiverText := mc.formatMessageHistoryNoticeReceivers(ctx, metadata.GetHistoryReceivers()); receiverText != "" {
		body = fmt.Sprintf("%s to %s", body, receiverText)
	}
	if count := metadata.GetMessageCount(); count > 0 {
		messageWord := "messages"
		if count == 1 {
			messageWord = "message"
		}
		body = fmt.Sprintf("%s (%d %s)", body, count, messageWord)
	}
	if metadata != nil && metadata.OldestMessageTimestampInWindow != nil {
		oldestTS := time.Unix(metadata.GetOldestMessageTimestampInWindow(), 0).In(mc.messageHistoryNoticeLocation(ctx))
		body = fmt.Sprintf("%s, starting %s", body, oldestTS.Format("Jan 2, 2006 at 3:04 PM"))
	}
	body += "."

	return &bridgev2.ConvertedMessagePart{
		Type: event.EventMessage,
		Content: &event.MessageEventContent{
			MsgType:             event.MsgNotice,
			Body:                body,
			BeeperActionMessage: &event.BeeperActionMessage{Type: "message_history_notice"},
		},
	}, msg.GetContextInfo()
}

func (mc *MessageConverter) convertEphemeralSettingMessage(ctx context.Context, msg *waE2E.ProtocolMessage, ts time.Time, isBackfill bool) (*bridgev2.ConvertedMessagePart, *waE2E.ContextInfo) {
	portal := getPortal(ctx)
	portalMeta := portal.Metadata.(*waid.PortalMetadata)
	disappear := database.DisappearingSetting{
		Type:  event.DisappearingTypeAfterSend,
		Timer: time.Duration(msg.GetEphemeralExpiration()) * time.Second,
	}
	if disappear.Timer == 0 {
		disappear.Type = ""
	}
	dontBridge := portal.Disappear == disappear
	content := bridgev2.DisappearingMessageNotice(disappear.Timer, false)
	if !isBackfill {
		if msg.EphemeralSettingTimestamp == nil || portalMeta.DisappearingTimerSetAt < msg.GetEphemeralSettingTimestamp() {
			portalMeta.DisappearingTimerSetAt = msg.GetEphemeralSettingTimestamp()
			portal.UpdateDisappearingSetting(ctx, disappear, bridgev2.UpdateDisappearingSettingOpts{
				Sender:     getIntent(ctx),
				Timestamp:  ts,
				Implicit:   false,
				Save:       true,
				SendNotice: false,
			})
		} else {
			content.Body += ", but the change was ignored."
		}
	}
	return &bridgev2.ConvertedMessagePart{
		Type:    event.EventMessage,
		Content: content,
		Extra: map[string]any{
			"com.beeper.action_message": map[string]any{
				"type":       "disappearing_timer",
				"timer":      disappear.Timer.Milliseconds(),
				"timer_type": disappear.Type,
				"implicit":   false,
				"backfill":   isBackfill,
			},
		},
		DontBridge: dontBridge,
	}, nil
}

const eventMessageTemplate = `
{{- if .Name -}}
	<h4>{{ .Name }} {{- if .IsCanceled -}}<span> (Canceled)</span>{{- end -}}</h4>
{{- end -}}
{{- if .StartTime -}}
	<p>
		Start time: <time datetime="{{ .StartTimeISO }}">{{ .StartTime }}</time>
		{{- if .EndTime -}}
			<br>
			End time: <time datetime="{{ .EndTimeISO }}">{{ .EndTime }}</time>
		{{- end -}}
	</p>
{{- end -}}
{{- if .Location -}}
	<p>Location: {{ .Location }}</p>
{{- end -}}
{{- if .DescriptionHTML -}}
	<p>{{ .DescriptionHTML }}</p>
{{- end -}}
{{- if .JoinLink -}}
	<p>Join link: <a href="{{ .JoinLink }}">{{ .JoinLink }}</a></p>
{{- end -}}
`

var eventMessageTplParsed = exerrors.Must(template.New("eventmessage").Parse(strings.TrimSpace(eventMessageTemplate)))

type eventMessageParams struct {
	Name            string
	IsCanceled      bool
	JoinLink        string
	StartTimeISO    string
	StartTime       string
	EndTimeISO      string
	EndTime         string
	Location        string
	DescriptionHTML template.HTML
}

func (mc *MessageConverter) convertEventMessage(ctx context.Context, msg *waE2E.EventMessage) (*bridgev2.ConvertedMessagePart, *waE2E.ContextInfo) {
	params := &eventMessageParams{
		Name:            msg.GetName(),
		IsCanceled:      msg.GetIsCanceled(),
		JoinLink:        msg.GetJoinLink(),
		Location:        msg.GetLocation().GetName(),
		DescriptionHTML: template.HTML(parseWAFormattingToHTML(msg.GetDescription(), false)),
	}
	if msg.StartTime != nil {
		startTS := time.Unix(msg.GetStartTime(), 0)
		params.StartTime = startTS.Format(time.RFC1123)
		params.StartTimeISO = startTS.Format(time.RFC3339)
	}
	if msg.EndTime != nil {
		endTS := time.Unix(msg.GetEndTime(), 0)
		params.EndTime = endTS.Format(time.RFC1123)
		params.EndTimeISO = endTS.Format(time.RFC3339)
	}
	var buf strings.Builder
	err := eventMessageTplParsed.Execute(&buf, params)
	var content event.MessageEventContent
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to execute event message template")
		content = event.MessageEventContent{
			MsgType: event.MsgNotice,
			Body:    "Failed to parse event message",
		}
	} else {
		content = format.HTMLToContent(buf.String())
	}
	return &bridgev2.ConvertedMessagePart{
		Type:    event.EventMessage,
		Content: &content,
	}, msg.GetContextInfo()
}

func (mc *MessageConverter) convertEventInviteMessage(ctx context.Context, msg *waE2E.EventInviteMessage) (*bridgev2.ConvertedMessagePart, *waE2E.ContextInfo) {
	return mc.convertEventMessage(ctx, &waE2E.EventMessage{
		ContextInfo: msg.GetContextInfo(),
		IsCanceled:  proto.Bool(msg.GetIsCanceled() || msg.GetStatus() == waE2E.EventInviteMessage_CANCELED),
		Name:        msg.EventTitle,
		Description: msg.Caption,
		Location:    &waE2E.LocationMessage{Name: msg.LocationName},
		JoinLink:    msg.CallLink,
		StartTime:   msg.StartTime,
		EndTime:     msg.EndTime,
	})
}

func (mc *MessageConverter) convertPinInChatMessage(ctx context.Context, info *types.MessageInfo, msg *waE2E.PinInChatMessage) (*bridgev2.ConvertedMessagePart, *waE2E.ContextInfo) {
	body := "Pinned a message"
	if msg.GetType() == waE2E.PinInChatMessage_UNPIN_FOR_ALL {
		body = "Unpinned a message"
	}
	var contextInfo *waE2E.ContextInfo
	if target, err := waid.ParseMessageID(KeyToMessageID(ctx, getClient(ctx), info.Chat, info.Sender, msg.GetKey())); err == nil {
		contextInfo = &waE2E.ContextInfo{
			StanzaID:    proto.String(target.ID),
			Participant: proto.String(target.Sender.String()),
			RemoteJID:   proto.String(target.Chat.String()),
		}
	}

	return &bridgev2.ConvertedMessagePart{
		Type: event.EventMessage,
		Content: &event.MessageEventContent{
			MsgType: event.MsgNotice,
			Body:    body,
		},
	}, contextInfo
}

func (mc *MessageConverter) convertStatusMentionMessage(ctx context.Context, info *types.MessageInfo, msg *waE2E.FutureProofMessage) (*bridgev2.ConvertedMessagePart, *waE2E.ContextInfo) {
	var contextInfo *waE2E.ContextInfo
	if statusID := msg.GetMessage().GetProtocolMessage().GetKey().GetID(); statusID != "" {
		contextInfo = &waE2E.ContextInfo{
			StanzaID:    proto.String(statusID),
			Participant: proto.String(info.Sender.ToNonAD().String()),
			RemoteJID:   proto.String(types.StatusBroadcastJID.String()),
		}
	}

	return &bridgev2.ConvertedMessagePart{
		Type: event.EventMessage,
		Content: &event.MessageEventContent{
			MsgType: event.MsgNotice,
			Body:    "Mentioned this chat in a status",
		},
	}, contextInfo
}

func (mc *MessageConverter) convertKeepInChatMessage(ctx context.Context, msg *waE2E.KeepInChatMessage) (*bridgev2.ConvertedMessagePart, *waE2E.ContextInfo) {
	body := "Kept a message"
	if msg.GetKeepType() == waE2E.KeepType_UNDO_KEEP_FOR_ALL {
		body = "Unkept a message"
	}

	return &bridgev2.ConvertedMessagePart{
		Type: event.EventMessage,
		Content: &event.MessageEventContent{
			MsgType: event.MsgNotice,
			Body:    body,
		},
	}, nil
}

func (mc *MessageConverter) convertRichResponseMessage(ctx context.Context, msg *waE2E.AIRichResponseMessage, fullMsg *waE2E.Message) (*bridgev2.ConvertedMessagePart, *waE2E.ContextInfo) {
	var unifiedFallback *bridgev2.ConvertedMessagePart
	data := msg.GetUnifiedResponse().GetData()
	if len(data) > 0 {
		part, ok := mc.convertUnifiedRichResponseMessage(ctx, data)
		if ok {
			return part, msg.GetContextInfo()
		}
		unifiedFallback = part
	}
	var body strings.Builder
	for i, submsg := range msg.GetSubmessages() {
		if submsg.GetMessageType() == waAICommonDeprecated.AIRichResponseSubMessageType_AI_RICH_RESPONSE_TEXT {
			if i > 0 {
				body.WriteString("\n")
			}
			body.WriteString(submsg.GetMessageText())
		}
	}
	if body.Len() == 0 {
		if unifiedFallback != nil {
			return unifiedFallback, msg.GetContextInfo()
		}
		unknownPart, _ := mc.convertUnknownMessage(ctx, fullMsg)
		return unknownPart, msg.GetContextInfo()
	}
	content := format.RenderMarkdown(body.String(), true, false)
	var extra map[string]any
	if unifiedFallback != nil {
		extra = unifiedFallback.Extra
		if len(data)+len(content.Body)+len(content.FormattedBody) > 40000 {
			delete(extra, "fi.mau.whatsapp.rich_message")
			delete(extra, "fi.mau.whatsapp.non_json_rich_message")
		}
	} else {
		unknownPart, _ := mc.convertUnknownMessage(ctx, fullMsg)
		extra = unknownPart.Extra
	}
	return &bridgev2.ConvertedMessagePart{
		Type:    event.EventMessage,
		Content: &content,
		Extra:   extra,
	}, msg.GetContextInfo()
}

func formatMoney(value float64, decimals int, currency string) string {
	formatted := strconv.FormatFloat(value, 'f', decimals, 64)
	if whole, frac, ok := strings.Cut(formatted, "."); ok {
		frac = strings.TrimRight(frac, "0")
		if frac == "" {
			formatted = whole
		} else {
			if len(frac) == 1 {
				frac += "0"
			}
			formatted = whole + "." + frac
		}
	}
	return fmt.Sprintf("%s %s", formatted, currency)
}

func formatPaymentAmount(money *waE2E.Money, amount1000 uint64, currency string) string {
	if money.GetCurrencyCode() != "" {
		offset := money.GetOffset()
		decimals := int(offset)
		divisor := math.Pow10(decimals)
		if offset > 4 {
			divisor = float64(offset)
			decimals = int(math.Ceil(math.Log10(divisor)))
		}
		return formatMoney(float64(money.GetValue())/divisor, decimals, money.GetCurrencyCode())
	} else if currency != "" {
		return formatMoney(float64(amount1000)/1000, 3, currency)
	}
	return ""
}

func (mc *MessageConverter) convertPaymentMessage(ctx context.Context, msg *waE2E.Message) (*bridgev2.ConvertedMessagePart, *waE2E.ContextInfo) {
	var body string
	var note *waE2E.Message
	switch {
	case msg.SendPaymentMessage != nil:
		body = "Sent a payment"
		note = msg.SendPaymentMessage.GetNoteMessage()
	case msg.RequestPaymentMessage != nil:
		req := msg.RequestPaymentMessage
		body = "Requested a payment"
		if amount := formatPaymentAmount(req.GetAmount(), req.GetAmount1000(), req.GetCurrencyCodeIso4217()); amount != "" {
			body = fmt.Sprintf("Requested a payment of %s", amount)
		}
		note = req.GetNoteMessage()
	case msg.DeclinePaymentRequestMessage != nil:
		body = "Declined a payment request"
	case msg.CancelPaymentRequestMessage != nil:
		body = "Cancelled a payment request"
	case msg.PaymentInviteMessage != nil:
		body = "Invited you to set up WhatsApp payments"
	}
	body += ". Open WhatsApp to see the details."
	noteText := note.GetConversation()
	if noteText == "" {
		noteText = note.GetExtendedTextMessage().GetText()
	}
	if noteText != "" {
		body = fmt.Sprintf("%s\n\n%s", body, noteText)
	}
	part, _ := mc.convertUnknownMessage(ctx, msg)
	part.Content.MsgType = event.MsgText
	part.Content.Body = body
	return part, nil
}
