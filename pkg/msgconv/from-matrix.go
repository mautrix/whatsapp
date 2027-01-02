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
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exmime"
	"go.mau.fi/util/ffmpeg"
	"go.mau.fi/util/ptr"
	"go.mau.fi/util/random"
	cwebp "go.mau.fi/webp"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-whatsapp/pkg/waid"
)

func (mc *MessageConverter) generateContextInfo(
	ctx context.Context,
	replyTo *database.Message,
	relatesTo *event.RelatesTo,
	portal *bridgev2.Portal,
	perMessageTimer *event.BeeperDisappearingTimer,
	roomMention bool,
	forwarded bool,
) *waE2E.ContextInfo {
	contextInfo := &waE2E.ContextInfo{}
	if replyTo != nil {
		msgID, err := waid.ParseMessageID(replyTo.ID)
		if err == nil {
			contextInfo.StanzaID = proto.String(msgID.ID)
			contextInfo.Participant = proto.String(msgID.Sender.String())
			contextInfo.QuotedMessage = mc.getQuotedMessage(ctx, replyTo, relatesTo, portal)
			contextInfo.QuotedType = waE2E.ContextInfo_EXPLICIT.Enum()
		} else {
			zerolog.Ctx(ctx).Warn().Err(err).
				Stringer("reply_to_event_id", replyTo.MXID).
				Str("reply_to_message_id", string(replyTo.ID)).
				Msg("Failed to parse reply to message ID")
		}
	}
	var timer time.Duration
	if perMessageTimer != nil {
		timer = perMessageTimer.Timer.Duration
	} else {
		timer = portal.Disappear.Timer
	}
	if timer > 0 {
		contextInfo.Expiration = ptr.Ptr(uint32(timer.Seconds()))
	}
	setAt := portal.Metadata.(*waid.PortalMetadata).DisappearingTimerSetAt
	if setAt > 0 && contextInfo.Expiration != nil {
		contextInfo.EphemeralSettingTimestamp = ptr.Ptr(setAt)
	}
	if roomMention {
		contextInfo.NonJIDMentions = proto.Uint32(1)
	}
	if forwarded {
		contextInfo.IsForwarded = new(true)
	}
	return contextInfo
}

func (mc *MessageConverter) allowRoomMention(ctx context.Context, portal *bridgev2.Portal, origSender *bridgev2.OrigSender, mentions *event.Mentions) bool {
	if mentions == nil || !mentions.Room || portal.RoomType != database.RoomTypeDefault {
		return false
	} else if jid, err := waid.ParsePortalID(portal.ID); err != nil || jid.Server != types.GroupServer {
		return false
	} else if origSender == nil {
		return true
	}
	pls, err := portal.Bridge.Matrix.GetPowerLevels(ctx, portal.MXID)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to get power levels to check room mention permission")
		return false
	}
	return pls.GetUserLevel(origSender.UserID) >= pls.Notifications.Room()
}

var roomMentionRegex = regexp.MustCompile(`(^|\s)@room($|[\s,!?]|\.(?:\s|$))`)

func roomMentionToWhatsApp(text string, contextInfo *waE2E.ContextInfo) string {
	if contextInfo.GetNonJIDMentions() != 1 {
		return text
	}
	return roomMentionRegex.ReplaceAllString(text, "${1}@all${2}")
}

func (mc *MessageConverter) getQuotedMessage(ctx context.Context, replyTo *database.Message, relatesTo *event.RelatesTo, portal *bridgev2.Portal) *waE2E.Message {
	log := zerolog.Ctx(ctx).With().Stringer("reply_to_event_id", replyTo.MXID).Logger()
	if relatesTo.GetReplyTo() == replyTo.MXID && len(relatesTo.InReplyTo.BeeperQuote) > 0 {
		var content event.MessageEventContent
		if err := json.Unmarshal(relatesTo.InReplyTo.BeeperQuote, &content); err != nil {
			log.Warn().Err(err).Msg("Failed to parse quoted event content")
		} else {
			return mc.convertQuote(ctx, content)
		}
	}
	evt, err := mc.Bridge.Bot.GetEvent(ctx, portal.MXID, replyTo.MXID)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to fetch quoted event")
	} else if evt == nil {
		log.Debug().Msg("Quoted event not found")
	} else if evt.RoomID != "" && evt.RoomID != portal.MXID {
		log.Warn().Msg("Quoted event is in a different room")
	} else if evt.Unsigned.RedactedBecause == nil {
		return mc.convertQuote(ctx, *evt.Content.AsMessage())
	}
	return &waE2E.Message{Conversation: new("")}
}

func (mc *MessageConverter) convertQuote(ctx context.Context, content event.MessageEventContent) *waE2E.Message {
	content.Mentions = &event.Mentions{}
	content.RemoveReplyFallback()
	content.RemovePerMessageProfileFallback()
	text, _ := mc.parseText(ctx, &content)
	return &waE2E.Message{Conversation: &text}
}

func (mc *MessageConverter) ToWhatsApp(
	ctx context.Context,
	client *whatsmeow.Client,
	evt *event.Event,
	content *event.MessageEventContent,
	replyTo,
	threadRoot *database.Message,
	portal *bridgev2.Portal,
	origSender *bridgev2.OrigSender,
) (*waE2E.Message, *whatsmeow.SendRequestExtra, error) {
	ctx = context.WithValue(ctx, contextKeyClient, client)
	ctx = context.WithValue(ctx, contextKeyPortal, portal)
	topLevelContent := content
	if fwdContent := content.MSC4553Forwarded.GetContent(); fwdContent != nil {
		content = fwdContent
	}
	if evt.Type == event.EventSticker {
		content.MsgType = event.MessageType(event.EventSticker.Type)
	}

	message := &waE2E.Message{}
	contextInfo := mc.generateContextInfo(
		ctx,
		replyTo,
		topLevelContent.RelatesTo,
		portal,
		topLevelContent.BeeperDisappearingTimer,
		mc.allowRoomMention(ctx, portal, origSender, topLevelContent.Mentions),
		topLevelContent.MSC4553Forwarded != nil,
	)

	switch content.MsgType {
	case event.MsgText, event.MsgNotice, event.MsgEmote:
		var err error
		message, err = mc.constructTextMessage(ctx, content, evt.Content.Raw, contextInfo)
		if err != nil {
			return nil, nil, err
		}
	case event.MessageType(event.EventSticker.Type), event.MsgImage, event.MsgVideo, event.MsgAudio, event.MsgFile:
		uploaded, thumbnail, mime, err := mc.reuploadFileToWhatsApp(ctx, content)
		if err != nil {
			return nil, nil, err
		}
		message = mc.constructMediaMessage(ctx, content, evt, uploaded, thumbnail, contextInfo, mime)
	case event.MsgLocation:
		lat, long, err := parseGeoURI(content.GeoURI)
		if err != nil {
			return nil, nil, err
		}
		message.LocationMessage = &waE2E.LocationMessage{
			DegreesLatitude:  &lat,
			DegreesLongitude: &long,
			Comment:          &content.Body,
			ContextInfo:      contextInfo,
		}
		if msc3488, ok := evt.Content.Raw["org.matrix.msc3488.location"].(map[string]any); ok {
			if description, ok := msc3488["description"].(string); ok && description != "" {
				message.LocationMessage.Name = &description
			}
		}
	default:
		return nil, nil, fmt.Errorf("%w %s", bridgev2.ErrUnsupportedMessageType, content.MsgType)
	}
	extra := &whatsmeow.SendRequestExtra{}
	if portal.Metadata.(*waid.PortalMetadata).CommunityAnnouncementGroup {
		if threadRoot != nil {
			parsedID, err := waid.ParseMessageID(threadRoot.ID)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to parse message ID: %w", err)
			}
			rootMsgInfo := MessageIDToInfo(ctx, client, parsedID)
			message, err = client.EncryptComment(ctx, rootMsgInfo, message)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to encrypt comment: %w", err)
			}
			lid := parsedID.Sender
			if lid.Server == types.DefaultUserServer {
				lid, err = getStore(client).LIDs.GetLIDForPN(ctx, lid)
				if err != nil {
					return nil, nil, fmt.Errorf("failed to get LID for PN: %w", err)
				}
			}
			extra.Meta = &types.MsgMetaInfo{
				ThreadMessageID:        parsedID.ID,
				ThreadMessageSenderJID: lid,
				DeprecatedLIDSession:   ptr.Ptr(false),
			}
		} else {
			message.MessageContextInfo = &waE2E.MessageContextInfo{
				MessageSecret: random.Bytes(32),
			}
		}
	}
	return message, extra, nil
}

func (mc *MessageConverter) EditToWhatsApp(
	ctx context.Context,
	client *whatsmeow.Client,
	evt *event.Event,
	content *event.MessageEventContent,
	portal *bridgev2.Portal,
	origSender *bridgev2.OrigSender,
) (*waE2E.Message, error) {
	switch content.MsgType {
	case event.MsgText, event.MsgNotice, event.MsgEmote:
		message, _, err := mc.ToWhatsApp(ctx, client, evt, content, nil, nil, portal, origSender)
		return message, err
	case event.MsgImage, event.MsgVideo, event.MsgFile:
		if content.GetInfo().MimeType == "" {
			message, _, err := mc.ToWhatsApp(ctx, client, evt, content, nil, nil, portal, origSender)
			return message, err
		}
		ctx = context.WithValue(ctx, contextKeyClient, client)
		ctx = context.WithValue(ctx, contextKeyPortal, portal)
		contextInfo := mc.generateContextInfo(ctx, nil, content.RelatesTo, portal, content.BeeperDisappearingTimer, mc.allowRoomMention(ctx, portal, origSender, content.Mentions), false)
		caption := proto.String(mc.parseCaption(ctx, content, contextInfo))
		if content.MsgType == event.MsgVideo || content.GetInfo().MimeType == "image/gif" {
			return &waE2E.Message{VideoMessage: &waE2E.VideoMessage{Caption: caption, ContextInfo: contextInfo}}, nil
		} else if content.MsgType == event.MsgImage {
			return &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: caption, ContextInfo: contextInfo}}, nil
		}
		return &waE2E.Message{DocumentWithCaptionMessage: &waE2E.FutureProofMessage{
			Message: &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{Caption: caption, ContextInfo: contextInfo}},
		}}, nil
	default:
		return nil, fmt.Errorf("%w of %s messages", bridgev2.ErrEditsNotSupported, content.MsgType)
	}
}

func (mc *MessageConverter) parseCaption(ctx context.Context, content *event.MessageEventContent, contextInfo *waE2E.ContextInfo) (caption string) {
	if content.FileName != "" && content.Body != content.FileName {
		caption, contextInfo.MentionedJID = mc.parseText(ctx, content)
		caption = roomMentionToWhatsApp(caption, contextInfo)
	}
	return
}

func (mc *MessageConverter) constructMediaMessage(
	ctx context.Context,
	content *event.MessageEventContent,
	evt *event.Event,
	uploaded *whatsmeow.UploadResponse,
	thumbnail []byte,
	contextInfo *waE2E.ContextInfo,
	mime string,
) *waE2E.Message {
	caption := mc.parseCaption(ctx, content, contextInfo)
	switch content.MsgType {
	case event.MessageType(event.EventSticker.Type):
		width := uint32(content.Info.Width)
		height := uint32(content.Info.Height)

		return &waE2E.Message{
			StickerMessage: &waE2E.StickerMessage{
				Width:  &width,
				Height: &height,

				ContextInfo:   contextInfo,
				PngThumbnail:  thumbnail,
				DirectPath:    proto.String(uploaded.DirectPath),
				MediaKey:      uploaded.MediaKey,
				Mimetype:      proto.String(mime),
				FileEncSHA256: uploaded.FileEncSHA256,
				FileSHA256:    uploaded.FileSHA256,
				FileLength:    proto.Uint64(uploaded.FileLength),
				URL:           proto.String(uploaded.URL),
				IsLottie:      proto.Bool(mime == "application/was"),
			},
		}
	case event.MsgAudio:
		waveform, seconds := getAudioInfo(content)

		return &waE2E.Message{
			AudioMessage: &waE2E.AudioMessage{
				Seconds:  &seconds,
				Waveform: waveform,
				PTT:      proto.Bool(content.MSC3245Voice != nil),

				URL:           proto.String(uploaded.URL),
				DirectPath:    proto.String(uploaded.DirectPath),
				MediaKey:      uploaded.MediaKey,
				Mimetype:      proto.String(mime),
				FileEncSHA256: uploaded.FileEncSHA256,
				FileSHA256:    uploaded.FileSHA256,
				FileLength:    proto.Uint64(uploaded.FileLength),
				ContextInfo:   contextInfo,
			},
		}
	case event.MsgImage:
		width := uint32(content.Info.Width)
		height := uint32(content.Info.Height)

		return &waE2E.Message{
			ImageMessage: &waE2E.ImageMessage{
				Width:  &width,
				Height: &height,

				Caption:       proto.String(caption),
				JPEGThumbnail: thumbnail,
				URL:           proto.String(uploaded.URL),
				DirectPath:    proto.String(uploaded.DirectPath),
				MediaKey:      uploaded.MediaKey,
				Mimetype:      proto.String(mime),
				FileEncSHA256: uploaded.FileEncSHA256,
				FileSHA256:    uploaded.FileSHA256,
				FileLength:    proto.Uint64(uploaded.FileLength),
				ContextInfo:   contextInfo,
			},
		}
	case event.MsgVideo:
		isGIF := mime == "video/mp4" && (content.Info.MimeType == "image/gif" || content.Info.MauGIF)

		width := uint32(content.Info.Width)
		height := uint32(content.Info.Height)
		seconds := uint32(content.Info.Duration / 1000)

		return &waE2E.Message{
			VideoMessage: &waE2E.VideoMessage{
				GifPlayback: proto.Bool(isGIF),
				Width:       &width,
				Height:      &height,
				Seconds:     &seconds,

				Caption:          proto.String(caption),
				JPEGThumbnail:    thumbnail,
				URL:              proto.String(uploaded.URL),
				DirectPath:       proto.String(uploaded.DirectPath),
				MediaKey:         uploaded.MediaKey,
				Mimetype:         proto.String(mime),
				FileEncSHA256:    uploaded.FileEncSHA256,
				FileSHA256:       uploaded.FileSHA256,
				FileLength:       proto.Uint64(uploaded.FileLength),
				StreamingSidecar: uploaded.StreamingSidecar,
				ContextInfo:      contextInfo,
			},
		}
	case event.MsgFile:
		fileName := content.FileName
		if fileName == "" {
			fileName = content.Body
		}

		msg := &waE2E.Message{
			DocumentMessage: &waE2E.DocumentMessage{
				FileName: proto.String(fileName),

				Caption:       proto.String(caption),
				JPEGThumbnail: thumbnail,
				URL:           proto.String(uploaded.URL),
				DirectPath:    proto.String(uploaded.DirectPath),
				MediaKey:      uploaded.MediaKey,
				Mimetype:      proto.String(mime),
				FileEncSHA256: uploaded.FileEncSHA256,
				FileSHA256:    uploaded.FileSHA256,
				FileLength:    proto.Uint64(uploaded.FileLength),
				ContextInfo:   contextInfo,
			},
		}
		if msg.GetDocumentMessage().GetCaption() != "" {
			msg.DocumentWithCaptionMessage = &waE2E.FutureProofMessage{
				Message: &waE2E.Message{
					DocumentMessage: msg.DocumentMessage,
				},
			}
			msg.DocumentMessage = nil
		}
		return msg
	default:
		return nil
	}
}

func (mc *MessageConverter) parseText(ctx context.Context, content *event.MessageEventContent) (text string, mentions []string) {
	mentions = make([]string, 0)

	parseCtx := format.NewContext(ctx)
	parseCtx.ReturnData["allowed_mentions"] = content.Mentions
	parseCtx.ReturnData["output_mentions"] = &mentions
	if content.Format == event.FormatHTML {
		text = mc.HTMLParser.Parse(content.FormattedBody, parseCtx)
	} else {
		text = content.Body
	}
	return
}

func (mc *MessageConverter) constructTextMessage(
	ctx context.Context,
	content *event.MessageEventContent,
	raw map[string]any,
	contextInfo *waE2E.ContextInfo,
) (*waE2E.Message, error) {
	groupInvite, ok := raw[GroupInviteMetaField].(map[string]any)
	if ok {
		return mc.constructGroupInviteMessage(ctx, content, groupInvite, contextInfo)
	}
	text, mentions := mc.parseText(ctx, content)
	text = roomMentionToWhatsApp(text, contextInfo)
	if len(mentions) > 0 {
		contextInfo.MentionedJID = mentions
	}
	etm := &waE2E.ExtendedTextMessage{
		Text:        proto.String(text),
		ContextInfo: contextInfo,
	}
	mc.convertURLPreviewToWhatsApp(ctx, content, etm)

	return &waE2E.Message{ExtendedTextMessage: etm}, nil
}

func (mc *MessageConverter) constructGroupInviteMessage(
	ctx context.Context,
	content *event.MessageEventContent,
	inviteMeta map[string]any,
	contextInfo *waE2E.ContextInfo,
) (*waE2E.Message, error) {
	payload, err := json.Marshal(inviteMeta)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal invite meta: %w", err)
	}
	var parsedInviteMeta waid.GroupInviteMeta
	err = json.Unmarshal(payload, &parsedInviteMeta)
	if err != nil {
		return nil, fmt.Errorf("failed to parse invite meta: %w", err)
	}
	text, mentions := mc.parseText(ctx, content)
	text = roomMentionToWhatsApp(text, contextInfo)
	if len(mentions) > 0 {
		contextInfo.MentionedJID = mentions
	}
	groupType := waE2E.GroupInviteMessage_DEFAULT
	if parsedInviteMeta.IsParentGroup {
		groupType = waE2E.GroupInviteMessage_PARENT
	}
	return &waE2E.Message{
		GroupInviteMessage: &waE2E.GroupInviteMessage{
			GroupJID:         proto.String(parsedInviteMeta.JID.String()),
			InviteCode:       proto.String(parsedInviteMeta.Code),
			InviteExpiration: proto.Int64(parsedInviteMeta.Expiration),
			GroupName:        proto.String(parsedInviteMeta.GroupName),
			JPEGThumbnail:    nil,
			Caption:          proto.String(text),
			ContextInfo:      contextInfo,
			GroupType:        groupType.Enum(),
		},
	}, nil
}

func (mc *MessageConverter) convertPill(displayname, mxid, eventID string, ctx format.Context) string {
	if len(mxid) == 0 || mxid[0] != '@' {
		return format.DefaultPillConverter(displayname, mxid, eventID, ctx)
	}
	allowedMentions, _ := ctx.ReturnData["allowed_mentions"].(*event.Mentions)
	if allowedMentions != nil && !allowedMentions.Has(id.UserID(mxid)) {
		return displayname
	}
	var jid types.JID
	ghost, err := mc.Bridge.GetGhostByMXID(ctx.Ctx, id.UserID(mxid))
	if err != nil {
		zerolog.Ctx(ctx.Ctx).Err(err).Str("mxid", mxid).Msg("Failed to get ghost for mention")
		return displayname
	} else if ghost != nil {
		jid = waid.ParseUserID(ghost.ID)
	} else if user, err := mc.Bridge.GetExistingUserByMXID(ctx.Ctx, id.UserID(mxid)); err != nil {
		zerolog.Ctx(ctx.Ctx).Err(err).Str("mxid", mxid).Msg("Failed to get user for mention")
		return displayname
	} else if user != nil {
		portal := getPortal(ctx.Ctx)
		login, _, _ := portal.FindPreferredLogin(ctx.Ctx, user, false)
		if login == nil {
			return displayname
		}
		jid = waid.ParseUserLoginID(login.ID, 0)
	} else {
		return displayname
	}
	mentions := ctx.ReturnData["output_mentions"].(*[]string)
	*mentions = append(*mentions, jid.String())
	return fmt.Sprintf("@%s", jid.User)
}

type PaddedImage struct {
	image.Image
	Size       int
	OffsetX    int
	OffsetY    int
	RealWidth  int
	RealHeight int
}

func (img *PaddedImage) Bounds() image.Rectangle {
	return image.Rect(0, 0, img.Size, img.Size)
}

func (img *PaddedImage) At(x, y int) color.Color {
	if x < img.OffsetX || y < img.OffsetY || x >= img.OffsetX+img.RealWidth || y >= img.OffsetY+img.RealHeight {
		return color.Transparent
	}
	return img.Image.At(x-img.OffsetX, y-img.OffsetY)
}

func seekToStart(reader io.Reader) error {
	seeker, ok := reader.(io.Seeker)
	if ok {
		_, err := seeker.Seek(0, io.SeekStart)
		if err != nil {
			return err
		}
	}
	return nil
}

func decodeImage(file io.Reader) (image.Image, error) {
	cfg, _, err := image.DecodeConfig(file)
	seekErr := seekToStart(file)
	if err != nil {
		return nil, fmt.Errorf("failed to decode image config: %w", err)
	} else if cfg.Width > 12000 || cfg.Height > 12000 {
		return nil, fmt.Errorf("%w: image is too large for re-encoding", bridgev2.ErrMediaTooLarge)
	} else if seekErr != nil {
		return nil, fmt.Errorf("failed to seek file after reading image config: %w", seekErr)
	}
	decodedImg, _, err := image.Decode(file)
	if err != nil {
		return nil, fmt.Errorf("failed to decode image: %w", err)
	}
	seekErr = seekToStart(file)
	if seekErr != nil {
		return nil, fmt.Errorf("failed to seek file after decoding image: %w", seekErr)
	}
	return decodedImg, nil
}

func convertToJPEG(file *os.File) error {
	decoded, err := decodeImage(file)
	if err != nil {
		return err
	}
	err = file.Truncate(0)
	if err != nil {
		return fmt.Errorf("failed to truncate file: %w", err)
	}
	if err = jpeg.Encode(file, decoded, &jpeg.Options{Quality: 80}); err != nil {
		return fmt.Errorf("failed to encode jpeg image: %w", err)
	}
	_, err = file.Seek(0, io.SeekStart)
	if err != nil {
		return fmt.Errorf("failed to seek file after writing: %w", err)
	}

	return nil
}

func convertToWebP(file *os.File) (int, error) {
	decodedImg, err := decodeImage(file)
	if err != nil {
		return 0, err
	}
	bounds := decodedImg.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	var size int
	if width != height {
		paddedImg := &PaddedImage{
			Image:      decodedImg,
			OffsetX:    bounds.Min.Y,
			OffsetY:    bounds.Min.X,
			RealWidth:  width,
			RealHeight: height,
		}
		if width > height {
			size = width
			paddedImg.OffsetY += (size - height) / 2
		} else {
			size = height
			paddedImg.OffsetX += (size - width) / 2
		}
		paddedImg.Size = size
		decodedImg = paddedImg
	}
	err = file.Truncate(0)
	if err != nil {
		return -1, fmt.Errorf("failed to truncate file: %w", err)
	}
	if err = cwebp.Encode(file, decodedImg, nil); err != nil {
		return -1, fmt.Errorf("failed to encode webp image: %w", err)
	}
	_, err = file.Seek(0, io.SeekStart)
	if err != nil {
		return -1, fmt.Errorf("failed to seek file after writing: %w", err)
	}

	return size, nil
}

func isDecodableVideoStream(stream *ffmpeg.Stream) bool {
	return stream.CodecType == "video" &&
		stream.Disposition.AttachedPic == 0 &&
		stream.CodecName != "" &&
		stream.PixFmt != ""
}

func isDecodableAudioStream(stream *ffmpeg.Stream) bool {
	return stream.CodecType == "audio" &&
		stream.CodecName != "" &&
		stream.SampleFormat != ""
}

func selectDecodableStreams(streams []*ffmpeg.Stream) (videoStream, bestAudio *ffmpeg.Stream, hasUndecodableAudio bool) {
	for _, stream := range streams {
		switch stream.CodecType {
		case "video":
			if !isDecodableVideoStream(stream) {
				continue
			}
			if videoStream == nil ||
				(videoStream.Disposition.Default == 0 && stream.Disposition.Default != 0) ||
				(videoStream.Disposition.Default == stream.Disposition.Default && stream.Width*stream.Height > videoStream.Width*videoStream.Height) {
				videoStream = stream
			}
		case "audio":
			if !isDecodableAudioStream(stream) {
				hasUndecodableAudio = true
				continue
			}
			if bestAudio == nil ||
				(bestAudio.Disposition.Default == 0 && stream.Disposition.Default != 0) ||
				(bestAudio.Disposition.Default == stream.Disposition.Default && bestAudio.CodecName != "aac" && stream.CodecName == "aac") {
				bestAudio = stream
			}
		}
	}
	return
}

func convertVideoToMP4(ctx context.Context, file *os.File, mime string) (string, error) {
	trimmedMime := exmime.Trim(mime)
	isAllowedType := trimmedMime == "video/mp4" || trimmedMime == "video/3gpp"
	if !ffmpeg.Supported() {
		if !isAllowedType {
			return "", fmt.Errorf("%w %s in video message", bridgev2.ErrUnsupportedMediaType, mime)
		}
		return "", nil
	}
	demuxer := ffmpeg.DemuxerFromMime(mime)
	if demuxer == "" {
		return "", fmt.Errorf("%w %s in video message", bridgev2.ErrUnsupportedMediaType, mime)
	}
	if isAllowedType && !ffmpeg.ProbeSupported() {
		return "", nil
	}
	log := zerolog.Ctx(ctx)
	var videoSupported, videoNeedsRemux, audioSupported bool
	var mapArgs []string
	var probe *ffmpeg.ProbeResult
	if ffmpeg.ProbeSupported() && (isAllowedType || demuxer == "mp4" || demuxer == "mov" || demuxer == "3g2") {
		var err error
		probe, err = ffmpeg.Probe(ctx, file.Name())
		if err != nil {
			if isAllowedType {
				log.Warn().Err(err).Msg("Failed to probe video, sending it as-is")
				return "", nil
			}
			log.Warn().Err(err).Msg("Failed to probe video before converting")
		}
	}
	if probe != nil {
		videoStream, bestAudio, hasUndecodableAudio := selectDecodableStreams(probe.Streams)
		if hasUndecodableAudio && videoStream != nil && bestAudio != nil {
			mapArgs = []string{"-map", fmt.Sprintf("0:%d", videoStream.Index), "-map", fmt.Sprintf("0:%d", bestAudio.Index)}
		}
		if isAllowedType {
			if len(mapArgs) > 0 {
				videoSupported = videoStream.CodecName == "h264"
				audioSupported = bestAudio.CodecName == "aac"
				videoNeedsRemux = true
			} else {
				videoSupported = !slices.ContainsFunc(probe.Streams, func(stream *ffmpeg.Stream) bool {
					return stream.CodecType == "video" && stream.Disposition.AttachedPic == 0 && stream.CodecName != "h264"
				})
				audioSupported = !slices.ContainsFunc(probe.Streams, func(stream *ffmpeg.Stream) bool {
					return stream.CodecType == "audio" && stream.CodecName != "aac"
				})
				if videoSupported {
					stat, err := file.Stat()
					if err != nil {
						return "", nil
					}
					videoNeedsRemux, err = mp4NeedsRemux(file, stat.Size())
					if err != nil {
						log.Warn().Err(err).Msg("Failed to check if mp4 needs remuxing")
					}
				}
			}
		}
	}
	if videoSupported && !videoNeedsRemux && audioSupported {
		return "", nil
	}
	videoArgs := []string{"-c:v", "copy"}
	if !videoSupported {
		videoArgs = []string{
			"-pix_fmt", "yuv420p", "-c:v", "h264", "-b:v", "2M",
			"-filter:v", "crop='floor(in_w/2)*2:floor(in_h/2)*2'",
		}
	}
	audioCodec := "copy"
	if !audioSupported {
		audioCodec = "aac"
	}
	outputArgs := slices.Concat(mapArgs, videoArgs, []string{"-c:a", audioCodec, "-movflags", "+faststart"})
	outputPath, err := ffmpeg.ConvertPath(ctx, file.Name(), ".mp4", []string{"-f", demuxer}, outputArgs, false)
	if err != nil {
		return "", fmt.Errorf("%w (%s to mp4): %w", bridgev2.ErrMediaConvertFailed, demuxer, err)
	}
	return outputPath, nil
}

func (mc *MessageConverter) getOriginalBridgedSticker(ctx context.Context, info *event.BridgedSticker) (*types.StickerPackItem, error) {
	if info == nil || info.Network != StickerSourceID || !strings.HasPrefix(info.PackURL, StickerPackURLPrefix) || info.ID == "" {
		return nil, nil
	}
	fileHash, err := base64.StdEncoding.DecodeString(info.ID)
	if err != nil {
		return nil, nil
	}
	return mc.GetCachedSticker(ctx, getClient(ctx), strings.TrimPrefix(info.PackURL, StickerPackURLPrefix), fileHash)
}

func (mc *MessageConverter) reuploadFileToWhatsApp(
	ctx context.Context, content *event.MessageEventContent,
) (uploaded *whatsmeow.UploadResponse, thumbnail []byte, mime string, retErr error) {
	if sticker, err := mc.getOriginalBridgedSticker(ctx, content.Info.BridgedSticker); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).
			Msg("Failed to get original bridged sticker, falling back to downloading from URL")
	} else if sticker != nil {
		content.Info.Width = sticker.Width
		content.Info.Height = sticker.Height
		if sticker.MimeType == "application/was" {
			data, err := getClient(ctx).Download(ctx, sticker)
			if err != nil {
				return nil, nil, sticker.MimeType, fmt.Errorf("%w: %w", bridgev2.ErrMediaDownloadFailed, err)
			}
			resp, err := getClient(ctx).Upload(ctx, data, whatsmeow.MediaImage)
			if err != nil {
				zerolog.Ctx(ctx).Debug().Msg("Failed reupload WhatsApp sticker")
				return nil, nil, sticker.MimeType, fmt.Errorf("%w: %w", bridgev2.ErrMediaReuploadFailed, err)
			}
			return &resp, nil, sticker.MimeType, nil
		}
	}
	mime = content.GetInfo().MimeType
	err := mc.Bridge.Bot.DownloadMediaToFile(ctx, content.URL, content.File, true, func(file *os.File) error {
		if mime == "" {
			header, err := io.ReadAll(io.LimitReader(file, 512))
			if err != nil {
				return fmt.Errorf("failed to read file header for mime detection: %w", err)
			}
			_, err = file.Seek(0, io.SeekStart)
			if err != nil {
				return fmt.Errorf("failed to seek file after reading header: %w", err)
			}
			mime = http.DetectContentType(header)
		}
		if mime == "image/gif" {
			content.MsgType = event.MsgVideo
		}

		var mediaType whatsmeow.MediaType
		var isSticker bool
		switch content.MsgType {
		case event.MessageType(event.EventSticker.Type):
			isSticker = true
			mediaType = whatsmeow.MediaImage
			if mime == "video/lottie+json" {
				// This likely won't work
				err := PackAnimatedSticker(file)
				if err != nil {
					return fmt.Errorf("%w (packing animated sticker): %w", bridgev2.ErrMediaConvertFailed, err)
				}
				mime = "application/was"
			} else if (mime != "image/webp" || content.Info.Width != content.Info.Height) && mime != "application/was" {
				size, err := convertToWebP(file)
				if err != nil {
					if mime != "image/webp" || size == -1 {
						return fmt.Errorf("%w (to webp): %w", bridgev2.ErrMediaConvertFailed, err)
					} else {
						zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to decode webp to add padding, continuing with original file")
					}
				} else {
					content.Info.Width = size
					content.Info.Height = size
					mime = "image/webp"
				}
			}
		case event.MsgImage:
			mediaType = whatsmeow.MediaImage
			switch mime {
			case "image/jpeg":
				// allowed
			case "image/webp", "image/png":
				err := convertToJPEG(file)
				if err != nil {
					return fmt.Errorf("%w (webp to png): %s", bridgev2.ErrMediaConvertFailed, err)
				}
				mime = "image/jpeg"
			default:
				return fmt.Errorf("%w %s in image message", bridgev2.ErrUnsupportedMediaType, mime)
			}
		case event.MsgVideo:
			replFile, err := convertVideoToMP4(ctx, file, mime)
			if err != nil {
				return err
			} else if replFile != "" {
				mime = "video/mp4"
				file, err = os.OpenFile(replFile, os.O_RDWR, 0)
				defer func() {
					if file != nil {
						_ = file.Close()
					}
					_ = os.Remove(replFile)
				}()
				if err != nil {
					return fmt.Errorf("failed to open converted video file: %w", err)
				}
			}
			mediaType = whatsmeow.MediaVideo
		case event.MsgAudio:
			switch mime {
			case "audio/aac", "audio/mp4", "audio/amr", "audio/mpeg", "audio/ogg; codecs=opus":
				// Allowed
			case "audio/ogg":
				// Hopefully it's opus already
				mime = "audio/ogg; codecs=opus"
			default:
				return fmt.Errorf("%w %s in audio message", bridgev2.ErrUnsupportedMediaType, mime)
			}
			mediaType = whatsmeow.MediaAudio
		case event.MsgFile:
			fallthrough
		default:
			mediaType = whatsmeow.MediaDocument
		}
		// Audio doesn't have thumbnails
		if mediaType != whatsmeow.MediaAudio {
			var err error
			thumbnail, err = mc.downloadThumbnail(ctx, file, content.GetInfo().ThumbnailURL, content.GetInfo().ThumbnailFile, isSticker)
			if thumbnail == nil && mediaType == whatsmeow.MediaVideo && ffmpeg.Supported() {
				thumbnail, err = createVideoThumbnail(ctx, file, mime)
			}
			// Ignore format errors for non-image files, we don't care about those thumbnails
			if err != nil && (!errors.Is(err, image.ErrFormat) || mediaType == whatsmeow.MediaImage) {
				zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to generate thumbnail for image message")
			}
			_, err = file.Seek(0, io.SeekStart)
			if err != nil {
				return fmt.Errorf("failed to seek file after generating thumbnail: %w", err)
			}
		}
		resp, err := getClient(ctx).UploadReader(ctx, file, file, mediaType)
		if err != nil {
			zerolog.Ctx(ctx).Debug().
				Str("file_name", content.GetFileName()).
				Str("mime_type", mime).
				Bool("is_voice_clip", content.MSC3245Voice != nil).
				Msg("Failed upload media")
			return fmt.Errorf("%w: %w", bridgev2.ErrMediaReuploadFailed, err)
		}
		uploaded = &resp
		return nil
	})
	if ce, ok := errors.AsType[bridgev2.CallbackError](err); ok {
		retErr = ce.Wrapped
	} else if err != nil {
		retErr = fmt.Errorf("%w: %w", bridgev2.ErrMediaDownloadFailed, err)
	}
	return
}

func parseGeoURI(uri string) (lat, long float64, err error) {
	if !strings.HasPrefix(uri, "geo:") {
		err = fmt.Errorf("uri doesn't have geo: prefix")
		return
	}
	// Remove geo: prefix and anything after ;
	coordinates := strings.Split(strings.TrimPrefix(uri, "geo:"), ";")[0]

	if splitCoordinates := strings.Split(coordinates, ","); len(splitCoordinates) != 2 {
		err = fmt.Errorf("didn't find exactly two numbers separated by a comma")
	} else if lat, err = strconv.ParseFloat(splitCoordinates[0], 64); err != nil {
		err = fmt.Errorf("latitude is not a number: %w", err)
	} else if long, err = strconv.ParseFloat(splitCoordinates[1], 64); err != nil {
		err = fmt.Errorf("longitude is not a number: %w", err)
	}
	return
}

func getAudioInfo(content *event.MessageEventContent) (output []byte, duration uint32) {
	duration = uint32(content.Info.Duration / 1000)
	audioInfo := content.MSC1767Audio
	if audioInfo == nil {
		return
	}
	if duration == 0 && audioInfo.Duration != 0 {
		duration = uint32(audioInfo.Duration / 1000)
	}
	waveform := audioInfo.Waveform
	if len(waveform) == 0 {
		return
	}

	maxVal := slices.Max(waveform)
	output = make([]byte, len(waveform))
	if maxVal <= 256 {
		for i, part := range waveform {
			output[i] = byte(min(part, 255))
		}
	} else {
		for i, part := range waveform {
			output[i] = byte(min(part/4, 255))
		}
	}
	return
}
