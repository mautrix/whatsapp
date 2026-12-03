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
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"os"
	"path/filepath"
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
	if evt.Type == event.EventSticker {
		content.MsgType = event.MessageType(event.EventSticker.Type)
	}

	message := &waE2E.Message{}
	contextInfo := mc.generateContextInfo(ctx, replyTo, content.RelatesTo, portal, content.BeeperDisappearingTimer, mc.allowRoomMention(ctx, portal, origSender, content.Mentions))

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
		contextInfo := mc.generateContextInfo(ctx, nil, content.RelatesTo, portal, content.BeeperDisappearingTimer, mc.allowRoomMention(ctx, portal, origSender, content.Mentions))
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

func (mc *MessageConverter) convertToJPEG(webpImage []byte) ([]byte, error) {
	decoded, _, err := image.Decode(bytes.NewReader(webpImage))
	if err != nil {
		return nil, fmt.Errorf("failed to decode webp image: %w", err)
	}

	var jpgBuffer bytes.Buffer
	if err = jpeg.Encode(&jpgBuffer, decoded, &jpeg.Options{Quality: 80}); err != nil {
		return nil, fmt.Errorf("failed to encode png image: %w", err)
	}

	return jpgBuffer.Bytes(), nil
}

func (mc *MessageConverter) convertToWebP(img []byte) ([]byte, int, error) {
	decodedImg, _, err := image.Decode(bytes.NewReader(img))
	if err != nil {
		return img, 0, fmt.Errorf("failed to decode image: %w", err)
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

	var webpBuffer bytes.Buffer
	if err = cwebp.Encode(&webpBuffer, decodedImg, nil); err != nil {
		return img, 0, fmt.Errorf("failed to encode webp image: %w", err)
	}

	return webpBuffer.Bytes(), size, nil
}

func convertUnsupportedVideoCodec(ctx context.Context, data []byte, mime string) ([]byte, string, error) {
	if !ffmpeg.Supported() || !ffmpeg.ProbeSupported() {
		return data, mime, nil
	}
	log := zerolog.Ctx(ctx)
	tempdir, err := os.MkdirTemp("", "mautrix_whatsapp_video_*")
	if err != nil {
		log.Warn().Err(err).Msg("Failed to create temp dir for video, sending it as-is")
		return data, mime, nil
	}
	defer os.RemoveAll(tempdir)
	inputPath := filepath.Join(tempdir, "input"+exmime.ExtensionFromMimetype(mime))
	err = os.WriteFile(inputPath, data, 0600)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to write video to temp file, sending it as-is")
		return data, mime, nil
	}
	probe, err := ffmpeg.Probe(ctx, inputPath)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to probe video, sending it as-is")
		return data, mime, nil
	}
	videoSupported := !slices.ContainsFunc(probe.Streams, func(stream *ffmpeg.Stream) bool {
		return stream.CodecType == "video" && stream.Disposition.AttachedPic == 0 && stream.CodecName != "h264"
	})
	audioSupported := !slices.ContainsFunc(probe.Streams, func(stream *ffmpeg.Stream) bool {
		return stream.CodecType == "audio" && stream.CodecName != "aac"
	})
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
	outputPath := filepath.Join(tempdir, "output.mp4")
	err = ffmpeg.ConvertPathWithDestination(ctx, inputPath, outputPath, nil, append(videoArgs, "-c:a", audioCodec, "-movflags", "+faststart"), false)
	if err != nil {
		if videoSupported && audioSupported {
			log.Warn().Err(err).Msg("Failed to remux video, sending it as-is")
			return data, mime, nil
		}
		return nil, mime, err
	}
	converted, err := os.ReadFile(outputPath)
	if err != nil {
		return nil, mime, err
	}
	return converted, "video/mp4", nil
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
) (*whatsmeow.UploadResponse, []byte, string, error) {
	mime := content.GetInfo().MimeType
	fileName := content.Body
	if content.FileName != "" {
		fileName = content.FileName
	}
	var data []byte
	var err error
	var sticker *types.StickerPackItem
	if sticker, err = mc.getOriginalBridgedSticker(ctx, content.Info.BridgedSticker); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).
			Msg("Failed to get original bridged sticker, falling back to downloading from URL")
		data, err = mc.Bridge.Bot.DownloadMedia(ctx, content.URL, content.File)
	} else if sticker != nil {
		if sticker.MimeType == "application/was" {
			data, err = getClient(ctx).Download(ctx, sticker)
			mime = sticker.MimeType
		} else {
			data, err = mc.Bridge.Bot.DownloadMedia(ctx, content.URL, content.File)
		}
		content.Info.Width = sticker.Width
		content.Info.Height = sticker.Height
	} else {
		data, err = mc.Bridge.Bot.DownloadMedia(ctx, content.URL, content.File)
	}
	if err != nil {
		return nil, nil, "", fmt.Errorf("%w: %w", bridgev2.ErrMediaDownloadFailed, err)
	}

	if mime == "" {
		mime = http.DetectContentType(data)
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
			data, err = PackAnimatedSticker(data)
			if err != nil {
				return nil, nil, mime, fmt.Errorf("%w (packing animated sticker): %w", bridgev2.ErrMediaConvertFailed, err)
			}
			mime = "application/was"
		} else if (mime != "image/webp" || content.Info.Width != content.Info.Height) && mime != "application/was" {
			var size int
			data, size, err = mc.convertToWebP(data)
			if err != nil {
				if mime != "image/webp" {
					return nil, nil, "image/webp", fmt.Errorf("%w (to webp): %w", bridgev2.ErrMediaConvertFailed, err)
				} else {
					zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to add padding to webp, continuing with original file")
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
			data, err = mc.convertToJPEG(data)
			if err != nil {
				return nil, nil, "image/webp", fmt.Errorf("%w (webp to png): %s", bridgev2.ErrMediaConvertFailed, err)
			}
			mime = "image/jpeg"
		default:
			return nil, nil, mime, fmt.Errorf("%w %s in image message", bridgev2.ErrUnsupportedMediaType, mime)
		}
	case event.MsgVideo:
		switch mime {
		case "video/mp4", "video/3gpp":
			data, mime, err = convertUnsupportedVideoCodec(ctx, data, mime)
			if err != nil {
				return nil, nil, mime, fmt.Errorf("%w (%s to h264): %w", bridgev2.ErrMediaConvertFailed, mime, err)
			}
		case "video/webm", "video/quicktime":
			sourceFormat := "webm"
			if mime == "video/quicktime" {
				sourceFormat = "mov"
			}
			data, err = ffmpeg.ConvertBytes(ctx, data, ".mp4", []string{"-f", sourceFormat}, []string{
				"-pix_fmt", "yuv420p", "-c:v", "h264", "-b:v", "2M",
				"-filter:v", "crop='floor(in_w/2)*2:floor(in_h/2)*2'",
			}, mime)
			if err != nil {
				return nil, nil, mime, fmt.Errorf("%w (%s to mp4): %w", bridgev2.ErrMediaConvertFailed, sourceFormat, err)
			}
			mime = "video/mp4"
		case "image/gif":
			data, err = ffmpeg.ConvertBytes(ctx, data, ".mp4", []string{"-f", "gif"}, []string{
				"-pix_fmt", "yuv420p", "-c:v", "h264", "-b:v", "2M", "-movflags", "+faststart",
				"-filter:v", "crop='floor(in_w/2)*2:floor(in_h/2)*2'",
			}, mime)
			if err != nil {
				return nil, nil, "image/gif", fmt.Errorf("%w (gif to mp4): %w", bridgev2.ErrMediaConvertFailed, err)
			}
			mime = "video/mp4"
		default:
			return nil, nil, mime, fmt.Errorf("%w %s in video message", bridgev2.ErrUnsupportedMediaType, mime)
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
			return nil, nil, mime, fmt.Errorf("%w %s in audio message", bridgev2.ErrUnsupportedMediaType, mime)
		}
		mediaType = whatsmeow.MediaAudio
	case event.MsgFile:
		fallthrough
	default:
		mediaType = whatsmeow.MediaDocument
	}

	uploaded, err := getClient(ctx).Upload(ctx, data, mediaType)
	if err != nil {
		zerolog.Ctx(ctx).Debug().
			Str("file_name", fileName).
			Str("mime_type", mime).
			Bool("is_voice_clip", content.MSC3245Voice != nil).
			Msg("Failed upload media")
		return nil, nil, "", fmt.Errorf("%w: %w", bridgev2.ErrMediaReuploadFailed, err)
	}
	var thumbnail []byte
	// Audio doesn't have thumbnails
	if mediaType != whatsmeow.MediaAudio {
		thumbnail, err = mc.downloadThumbnail(ctx, data, content.GetInfo().ThumbnailURL, content.GetInfo().ThumbnailFile, isSticker)
		if thumbnail == nil && mediaType == whatsmeow.MediaVideo && ffmpeg.Supported() {
			thumbnail, err = createVideoThumbnail(ctx, data, mime)
		}
		// Ignore format errors for non-image files, we don't care about those thumbnails
		if err != nil && (!errors.Is(err, image.ErrFormat) || mediaType == whatsmeow.MediaImage) {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to generate thumbnail for image message")
		}
	}
	return &uploaded, thumbnail, mime, nil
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
