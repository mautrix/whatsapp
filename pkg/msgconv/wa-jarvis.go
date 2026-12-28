// mautrix-whatsapp - A Matrix-WhatsApp puppeting bridge.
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

package msgconv

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"fmt"
	"html"
	"math"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/rs/zerolog"
	"github.com/tidwall/gjson"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"go.mau.fi/util/exmime"
	"go.mau.fi/util/ptr"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/format/mdext"

	"go.mau.fi/mautrix-whatsapp/pkg/waid"
)

const (
	jarvisPayloadTypeName      = "XMSGGenAIJarvisPayload"
	jarvisPayloadSchemaVersion = "1"
	jarvisSandboxPrefix        = "sandbox://"
	jarvisMediaURLPrefix       = "jarvis-media://"
	maxJarvisMediaParts        = 20
	maxJarvisTotalParts        = 50
	maxJarvisMediaSize         = 2097152000
	maxJarvisWidgetOptions     = 20
	maxJarvisCitations         = 20
)

var (
	jarvisMDRender     = goldmark.New(format.HTMLOptions, goldmark.WithExtensions(extension.Strikethrough, extension.Table, mdext.EscapeHTML, mdext.Math))
	jarvisEmbedRegex   = regexp.MustCompile(`!\[((?:[^\[\]]|\[[^\[\]]*\])*)\]\(((?:[^\s()]|\([^\s()]*\))+)\)`)
	jarvisCodeFenceReg = regexp.MustCompile("^\\s*(`{3,}|~{3,})")
)

type jarvisMediaMessage struct {
	DirectPath    string
	MediaKey      []byte
	FileSHA256    []byte
	FileEncSHA256 []byte
	FileLength    uint64
	MediaType     whatsmeow.MediaType
	MimeType      string
	MsgType       event.MessageType
	FileName      string
	Caption       string
	Width         uint32
	Height        uint32
	Seconds       uint32
}

func (m *jarvisMediaMessage) GetDirectPath() string             { return m.DirectPath }
func (m *jarvisMediaMessage) GetMediaKey() []byte               { return m.MediaKey }
func (m *jarvisMediaMessage) GetFileSHA256() []byte             { return m.FileSHA256 }
func (m *jarvisMediaMessage) GetFileEncSHA256() []byte          { return m.FileEncSHA256 }
func (m *jarvisMediaMessage) GetMediaType() whatsmeow.MediaType { return m.MediaType }
func (m *jarvisMediaMessage) GetFileLength() uint64             { return m.FileLength }
func (m *jarvisMediaMessage) GetMimetype() string               { return m.MimeType }
func (m *jarvisMediaMessage) GetContextInfo() *waE2E.ContextInfo {
	return nil
}
func (m *jarvisMediaMessage) GetWidth() uint32   { return m.Width }
func (m *jarvisMediaMessage) GetHeight() uint32  { return m.Height }
func (m *jarvisMediaMessage) GetCaption() string { return m.Caption }

var (
	_ MediaMessage               = (*jarvisMediaMessage)(nil)
	_ MediaMessageWithDimensions = (*jarvisMediaMessage)(nil)
	_ MediaMessageWithCaption    = (*jarvisMediaMessage)(nil)
	_ whatsmeow.MediaTypeable    = (*jarvisMediaMessage)(nil)
)

type jarvisEmbed struct {
	Label string
	URL   string
}

type jarvisBlock struct {
	Text     string
	Embed    *jarvisEmbed
	Media    *jarvisMediaMessage
	TypeName string
}

func jarvisPartID(index int) networkid.PartID {
	if index == 0 {
		return ""
	}
	return networkid.PartID(fmt.Sprintf("%02d", index))
}

func gjsonInt(r gjson.Result) (int64, bool) {
	if r.Type != gjson.Number || math.IsNaN(r.Num) || math.IsInf(r.Num, 0) || math.Trunc(r.Num) != r.Num {
		return 0, false
	}
	if r.Num < math.MinInt64 || r.Num >= float64(math.MaxInt64) {
		return 0, false
	}
	return int64(r.Num), true
}

func gjsonPositiveUint32(r gjson.Result) uint32 {
	val, ok := gjsonInt(r)
	if !ok || val <= 0 {
		return 0
	}
	if val > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(val)
}

func gjsonString(r gjson.Result) string {
	if r.Type != gjson.String {
		return ""
	}
	return r.Str
}

func normalizeJarvisMimeType(mimeType string) string {
	mimeType = strings.TrimSpace(mimeType)
	if idx := strings.IndexByte(mimeType, ';'); idx >= 0 {
		base := strings.ToLower(strings.TrimSpace(mimeType[:idx]))
		if base == "" {
			return ""
		}
		return base + mimeType[idx:]
	}
	return strings.ToLower(mimeType)
}

func jarvisWhatsAppMediaType(mediaType, encMimeType string) whatsmeow.MediaType {
	switch mediaType {
	case "image", "sticker", "xma-image":
		return whatsmeow.MediaImage
	case "video", "gif", "ptv":
		return whatsmeow.MediaVideo
	case "audio", "ptt":
		return whatsmeow.MediaAudio
	case "document":
		return whatsmeow.MediaDocument
	}
	switch {
	case strings.HasPrefix(encMimeType, "image/"):
		return whatsmeow.MediaImage
	case strings.HasPrefix(encMimeType, "video/"):
		return whatsmeow.MediaVideo
	case strings.HasPrefix(encMimeType, "audio/"):
		return whatsmeow.MediaAudio
	default:
		return whatsmeow.MediaDocument
	}
}

func jarvisMatrixMediaType(filename, mimeType string) (event.MessageType, string) {
	baseMime, _, _ := strings.Cut(mimeType, ";")
	baseMime = strings.TrimSpace(baseMime)
	if baseMime != "" && baseMime != "application/octet-stream" {
		switch {
		case baseMime == "image/svg+xml":
			return event.MsgFile, "file attachment"
		case strings.HasPrefix(baseMime, "image/"):
			return event.MsgImage, "photo"
		case strings.HasPrefix(baseMime, "video/"):
			return event.MsgVideo, "video attachment"
		case strings.HasPrefix(baseMime, "audio/"):
			return event.MsgAudio, "audio attachment"
		default:
			return event.MsgFile, "file attachment"
		}
	}
	ext := strings.TrimPrefix(strings.ToLower(path.Ext(filename)), ".")
	switch ext {
	case "bmp", "gif", "heic", "heif", "jpeg", "jpg", "png", "tiff", "webp":
		return event.MsgImage, "photo"
	case "avi", "m4v", "mov", "mp4", "webm":
		return event.MsgVideo, "video attachment"
	case "aac", "flac", "m4a", "mp3", "oga", "ogg", "opus", "wav":
		return event.MsgAudio, "audio attachment"
	default:
		return event.MsgFile, "file attachment"
	}
}

func jarvisFileName(filename, embedURL, mimeType string) string {
	candidate := strings.TrimSpace(filename)
	if candidate == "" {
		candidate = strings.TrimPrefix(embedURL, jarvisSandboxPrefix)
	}
	candidate = path.Base(candidate)
	if candidate == "" || candidate == "." || candidate == ".." || candidate == "/" {
		return "file" + exmime.ExtensionFromMimetype(mimeType)
	}
	return candidate
}

func decodeJarvisKey32(r gjson.Result) ([]byte, bool) {
	if r.Type != gjson.String || r.Str == "" {
		return nil, false
	}
	decoded, err := base64.StdEncoding.DecodeString(r.Str)
	if err != nil || len(decoded) != 32 {
		return nil, false
	}
	return decoded, true
}

func parseJarvisFileMedia(ctx context.Context, meta gjson.Result, embedURL, caption string) (*jarvisMediaMessage, string) {
	if !meta.IsObject() {
		return nil, ""
	}
	logReject := func(reason string) (*jarvisMediaMessage, string) {
		zerolog.Ctx(ctx).Debug().Str("reason", reason).Msg("Skipping Jarvis rich response media entry")
		return nil, ""
	}
	if !strings.HasPrefix(gjsonString(meta.Get("url")), jarvisMediaURLPrefix) {
		return logReject("non_jarvis_media_url")
	}
	em := meta.Get("encrypted_media")
	if !em.IsObject() || gjsonString(em.Get("media_transport")) != "mmg" {
		return logReject("missing_mmg_encrypted_media")
	}
	directPath := gjsonString(em.Get("direct_path"))
	if !strings.HasPrefix(directPath, "/") || strings.ContainsAny(directPath, " \t\r\n") {
		return logReject("invalid_direct_path")
	}
	mediaKey, okKey := decodeJarvisKey32(em.Get("media_key_b64"))
	fileSHA256, okSHA := decodeJarvisKey32(em.Get("file_sha256_b64"))
	fileEncSHA256, okEncSHA := decodeJarvisKey32(em.Get("file_enc_sha256_b64"))
	if !okKey || !okSHA || !okEncSHA {
		return logReject("invalid_media_keys")
	}
	fileLength, okLen := gjsonInt(em.Get("file_length"))
	if !okLen || fileLength <= 0 {
		fileLength, okLen = gjsonInt(meta.Get("size_bytes"))
	}
	if !okLen || fileLength <= 0 || fileLength > maxJarvisMediaSize {
		return logReject("invalid_file_length")
	}
	emMediaType := gjsonString(em.Get("media_type"))
	encMimeType := normalizeJarvisMimeType(gjsonString(em.Get("mime_type")))
	if emMediaType == "" || encMimeType == "" {
		return logReject("missing_media_or_mime_type")
	}
	displayMime := cmp.Or(normalizeJarvisMimeType(gjsonString(meta.Get("mime_type"))), encMimeType)
	filename := jarvisFileName(gjsonString(meta.Get("filename")), embedURL, displayMime)
	msgType, typeName := jarvisMatrixMediaType(filename, displayMime)
	caption = strings.TrimSpace(caption)
	if caption == filename {
		caption = ""
	}
	return &jarvisMediaMessage{
		DirectPath:    directPath,
		MediaKey:      mediaKey,
		FileSHA256:    fileSHA256,
		FileEncSHA256: fileEncSHA256,
		FileLength:    uint64(fileLength),
		MediaType:     jarvisWhatsAppMediaType(emMediaType, encMimeType),
		MimeType:      displayMime,
		MsgType:       msgType,
		FileName:      filename,
		Caption:       caption,
		Width:         gjsonPositiveUint32(em.Get("width")),
		Height:        gjsonPositiveUint32(em.Get("height")),
		Seconds:       gjsonPositiveUint32(em.Get("seconds")),
	}, typeName
}

func parseJarvisEmbedLine(line string) []jarvisEmbed {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.TrimSpace(jarvisEmbedRegex.ReplaceAllString(trimmed, "")) != "" {
		return nil
	}
	matches := jarvisEmbedRegex.FindAllStringSubmatch(trimmed, -1)
	if len(matches) == 0 {
		return nil
	}
	embeds := make([]jarvisEmbed, 0, len(matches))
	for _, match := range matches {
		embedURL := match[2]
		if !strings.HasPrefix(embedURL, jarvisSandboxPrefix) || len(embedURL) == len(jarvisSandboxPrefix) {
			return nil
		}
		embeds = append(embeds, jarvisEmbed{
			Label: match[1],
			URL:   embedURL,
		})
	}
	return embeds
}

func openingJarvisCodeFence(line string) string {
	match := jarvisCodeFenceReg.FindStringSubmatch(line)
	if match == nil {
		return ""
	}
	fence := match[1]
	rest := line[strings.Index(line, fence)+len(fence):]
	if fence[0] == '`' && strings.ContainsRune(rest, '`') {
		return ""
	}
	return fence
}

func isClosingJarvisCodeFence(line, opener string) bool {
	trimmed := strings.TrimSpace(line)
	return len(trimmed) >= len(opener) && strings.Count(trimmed, opener[:1]) == len(trimmed)
}

func parseJarvisDisplayText(displayText string) []jarvisBlock {
	normalized := strings.ReplaceAll(displayText, "\r\n", "\n")
	lines := strings.Split(strings.TrimSpace(normalized), "\n")
	var blocks []jarvisBlock
	var textLines []string
	var openFence string
	flushText := func() {
		if text := strings.TrimSpace(strings.Join(textLines, "\n")); text != "" {
			blocks = append(blocks, jarvisBlock{Text: text})
		}
		textLines = nil
	}
	for _, line := range lines {
		if openFence != "" {
			textLines = append(textLines, line)
			if isClosingJarvisCodeFence(line, openFence) {
				openFence = ""
			}
			continue
		}
		if fence := openingJarvisCodeFence(line); fence != "" {
			openFence = fence
			textLines = append(textLines, line)
			continue
		}
		if embeds := parseJarvisEmbedLine(line); len(embeds) > 0 {
			flushText()
			for i := range embeds {
				blocks = append(blocks, jarvisBlock{Embed: &embeds[i]})
			}
			continue
		}
		if len(textLines) == 0 && strings.TrimSpace(line) == "" {
			continue
		}
		textLines = append(textLines, line)
	}
	flushText()
	return blocks
}

func appendJarvisOptionWidgets(buf *strings.Builder, widgets gjson.Result) {
	if !widgets.IsArray() {
		return
	}
	for _, widget := range widgets.Array() {
		if !widget.IsObject() || gjsonString(widget.Get("kind")) != "option" {
			continue
		}
		rawOptions := widget.Get("data.options")
		if !rawOptions.IsArray() {
			continue
		}
		var options []string
		for _, opt := range rawOptions.Array() {
			if trimmed := strings.TrimSpace(gjsonString(opt)); trimmed != "" {
				options = append(options, trimmed)
				if len(options) >= maxJarvisWidgetOptions {
					break
				}
			}
		}
		if len(options) == 0 {
			continue
		}
		buf.WriteString("<ol>")
		for _, opt := range options {
			_, _ = fmt.Fprintf(buf, "<li>%s</li>", html.EscapeString(opt))
		}
		buf.WriteString("</ol>")
	}
}

func appendJarvisCitations(buf *strings.Builder, resources gjson.Result) {
	if !resources.IsArray() {
		return
	}
	var links [][2]string
	for _, res := range resources.Array() {
		if !res.IsObject() || gjsonString(res.Get("kind")) != "citation" {
			continue
		}
		label := strings.TrimSpace(gjsonString(res.Get("label")))
		rawURI := strings.TrimSpace(gjsonString(res.Get("uri")))
		if label == "" || rawURI == "" || strings.ContainsAny(rawURI, " \t\r\n\\") {
			continue
		}
		parsed, err := url.Parse(rawURI)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil || parsed.Hostname() == "" {
			continue
		}
		links = append(links, [2]string{parsed.String(), label})
		if len(links) >= maxJarvisCitations {
			break
		}
	}
	if len(links) == 0 {
		return
	}
	buf.WriteString("<ul>")
	for _, link := range links {
		_, _ = fmt.Fprintf(buf, `<li><a href="%s">%s</a></li>`, html.EscapeString(link[0]), html.EscapeString(link[1]))
	}
	buf.WriteString("</ul>")
}

func makeJarvisMarkdownPart(partID networkid.PartID, md string) (*bridgev2.ConvertedMessagePart, string) {
	var htmlBuf strings.Builder
	if err := jarvisMDRender.Convert([]byte(md), &htmlBuf); err != nil || htmlBuf.Len() == 0 {
		return nil, ""
	}
	content := format.HTMLToContent(htmlBuf.String())
	return &bridgev2.ConvertedMessagePart{
		ID:      partID,
		Type:    event.EventMessage,
		Content: &content,
	}, htmlBuf.String()
}

func makeJarvisFailurePart(partID networkid.PartID, typeName, label string) *bridgev2.ConvertedMessagePart {
	body := fmt.Sprintf("Failed to bridge %s, please view it on the WhatsApp app", typeName)
	if label = strings.TrimSpace(label); label != "" {
		body += "\n\n" + label
	}
	return &bridgev2.ConvertedMessagePart{
		ID:   partID,
		Type: event.EventMessage,
		Content: &event.MessageEventContent{
			MsgType: event.MsgNotice,
			Body:    body,
		},
	}
}

func cloneEncryptedFileInfo(file *event.EncryptedFileInfo) *event.EncryptedFileInfo {
	if file == nil {
		return nil
	}
	cloned := ptr.Clone(file)
	cloned.Key.KeyOps = slices.Clone(file.Key.KeyOps)
	return cloned
}

func cloneExtraMap(extra map[string]any) map[string]any {
	if extra == nil {
		return nil
	}
	cloned := make(map[string]any, len(extra))
	for k, v := range extra {
		if m, ok := v.(map[string]any); ok {
			cloned[k] = cloneExtraMap(m)
		} else {
			cloned[k] = v
		}
	}
	return cloned
}

func CloneConvertedPart(part *bridgev2.ConvertedMessagePart) *bridgev2.ConvertedMessagePart {
	if part == nil {
		return nil
	}
	cloned := ptr.Clone(part)
	if part.Content != nil {
		cloned.Content = ptr.Clone(part.Content)
		if part.Content.Info != nil {
			cloned.Content.Info = ptr.Clone(part.Content.Info)
			cloned.Content.Info.Extra = cloneExtraMap(part.Content.Info.Extra)
			cloned.Content.Info.ThumbnailFile = cloneEncryptedFileInfo(part.Content.Info.ThumbnailFile)
			if part.Content.Info.ThumbnailInfo != nil {
				cloned.Content.Info.ThumbnailInfo = ptr.Clone(part.Content.Info.ThumbnailInfo)
			}
		}
		cloned.Content.File = cloneEncryptedFileInfo(part.Content.File)
		if part.Content.Mentions != nil {
			cloned.Content.Mentions = ptr.Clone(part.Content.Mentions)
			cloned.Content.Mentions.UserIDs = slices.Clone(part.Content.Mentions.UserIDs)
		}
		if part.Content.BeeperPerMessageProfile != nil {
			p := ptr.Clone(part.Content.BeeperPerMessageProfile)
			p.AvatarURL = ptr.Clone(p.AvatarURL)
			p.AvatarFile = cloneEncryptedFileInfo(p.AvatarFile)
			p.Unknown = bytes.Clone(p.Unknown)
			cloned.Content.BeeperPerMessageProfile = p
		}
		if part.Content.MSC1767Audio != nil {
			cloned.Content.MSC1767Audio = ptr.Clone(part.Content.MSC1767Audio)
			cloned.Content.MSC1767Audio.Waveform = slices.Clone(part.Content.MSC1767Audio.Waveform)
		}
		if part.Content.MSC3245Voice != nil {
			cloned.Content.MSC3245Voice = ptr.Clone(part.Content.MSC3245Voice)
		}
	}
	cloned.Extra = cloneExtraMap(part.Extra)
	if mm, ok := part.DBMetadata.(*waid.MessageMetadata); ok && mm != nil {
		clonedMM := ptr.Clone(mm)
		clonedMM.DirectMediaMeta = bytes.Clone(mm.DirectMediaMeta)
		clonedMM.FailedMediaMeta = bytes.Clone(mm.FailedMediaMeta)
		clonedMM.Edits = slices.Clone(mm.Edits)
		cloned.DBMetadata = clonedMM
	}
	return cloned
}

func (mc *MessageConverter) convertJarvisMediaPart(ctx context.Context, info *types.MessageInfo, media *jarvisMediaMessage, typeName string, partID networkid.PartID) *bridgev2.ConvertedMessagePart {
	cache := getJarvisMediaCache(ctx)
	var cached *bridgev2.ConvertedMessagePart
	if cache != nil {
		cached = cache.Get(partID, media.FileEncSHA256)
	}
	part, _ := mc.convertMediaMessage(context.WithValue(ctx, contextKeyPartID, partID), media, typeName, info, false, cached)
	part.ID = partID
	if cache != nil && part.Content != nil && part.Content.MsgType.IsMedia() {
		cache.Track(partID, media.FileEncSHA256)
	}
	return part
}

func (mc *MessageConverter) convertJarvisImageOptions(ctx context.Context, info *types.MessageInfo, data gjson.Result, fileMetaMap map[string]gjson.Result) ([]*bridgev2.ConvertedMessagePart, string) {
	rawImages := data.Get("images")
	if !rawImages.IsArray() {
		return nil, ""
	}
	type imageOptionEntry struct {
		label    string
		media    *jarvisMediaMessage
		typeName string
	}
	var entries []imageOptionEntry
	var labels []string
	hasValidImage := false
	truncatedMedia := false
	for _, img := range rawImages.Array() {
		if !img.IsObject() {
			continue
		}
		imgPath := strings.TrimSpace(gjsonString(img.Get("path")))
		label := strings.TrimSpace(gjsonString(img.Get("label")))
		if imgPath == "" && label == "" {
			continue
		}
		if len(labels) < maxJarvisWidgetOptions {
			if label != "" {
				labels = append(labels, label)
			} else {
				labels = append(labels, jarvisFileName("", imgPath, ""))
			}
		}
		if imgPath == "" {
			continue
		}
		if len(entries) >= maxJarvisMediaParts {
			truncatedMedia = true
			continue
		}
		media, typeName := parseJarvisFileMedia(ctx, fileMetaMap[imgPath], imgPath, label)
		if media != nil && media.MsgType == event.MsgImage {
			hasValidImage = true
		} else {
			media = nil
		}
		entries = append(entries, imageOptionEntry{
			label:    label,
			media:    media,
			typeName: typeName,
		})
	}
	if !hasValidImage {
		return nil, ""
	}
	parts := make([]*bridgev2.ConvertedMessagePart, 0, len(entries)+1)
	for _, entry := range entries {
		partID := jarvisPartID(len(parts))
		if entry.media != nil {
			parts = append(parts, mc.convertJarvisMediaPart(ctx, info, entry.media, entry.typeName, partID))
		} else {
			parts = append(parts, makeJarvisFailurePart(partID, "photo", entry.label))
		}
	}
	var htmlBuf strings.Builder
	if len(labels) > 0 {
		htmlBuf.WriteString("<ol>")
		for _, label := range labels {
			_, _ = fmt.Fprintf(&htmlBuf, "<li>%s</li>", html.EscapeString(label))
		}
		htmlBuf.WriteString("</ol>")
	}
	if truncatedMedia {
		zerolog.Ctx(ctx).Debug().Msg("Truncated Jarvis image_options media past limit")
		htmlBuf.WriteString("<p>Some attachments could not be bridged, please view them on the WhatsApp app</p>")
	}
	if htmlBuf.Len() == 0 {
		return parts, ""
	}
	content := format.HTMLToContent(htmlBuf.String())
	parts = append(parts, &bridgev2.ConvertedMessagePart{
		ID:      jarvisPartID(len(parts)),
		Type:    event.EventMessage,
		Content: &content,
	})
	return parts, htmlBuf.String()
}

func (mc *MessageConverter) convertJarvisPodcast(ctx context.Context, info *types.MessageInfo, data gjson.Result, fileMetaMap map[string]gjson.Result) []*bridgev2.ConvertedMessagePart {
	audioPath := strings.TrimSpace(gjsonString(data.Get("audio_file")))
	title := strings.TrimSpace(gjsonString(data.Get("title")))
	if audioPath == "" || title == "" {
		return nil
	}
	audioMedia, audioTypeName := parseJarvisFileMedia(ctx, fileMetaMap[audioPath], audioPath, title)
	if audioMedia == nil || audioMedia.MsgType != event.MsgAudio {
		return nil
	}
	var parts []*bridgev2.ConvertedMessagePart
	if imagePath := strings.TrimSpace(gjsonString(data.Get("image_url"))); imagePath != "" {
		if artMedia, artTypeName := parseJarvisFileMedia(ctx, fileMetaMap[imagePath], imagePath, ""); artMedia != nil && artMedia.MsgType == event.MsgImage {
			parts = append(parts, mc.convertJarvisMediaPart(ctx, info, artMedia, artTypeName, jarvisPartID(len(parts))))
		}
	}
	parts = append(parts, mc.convertJarvisMediaPart(ctx, info, audioMedia, audioTypeName, jarvisPartID(len(parts))))
	return parts
}

func (mc *MessageConverter) convertJarvisHTMLFile(ctx context.Context, info *types.MessageInfo, data gjson.Result, fileMetaMap map[string]gjson.Result) []*bridgev2.ConvertedMessagePart {
	htmlPath := strings.TrimSpace(gjsonString(data.Get("html_file")))
	if !strings.HasPrefix(htmlPath, jarvisSandboxPrefix) {
		return nil
	}
	fileMedia, fileTypeName := parseJarvisFileMedia(ctx, fileMetaMap[htmlPath], htmlPath, "")
	if fileMedia == nil || fileMedia.MsgType != event.MsgFile {
		return nil
	}
	var parts []*bridgev2.ConvertedMessagePart
	if fallback := strings.TrimSpace(gjsonString(data.Get("fallback_text"))); fallback != "" {
		if textPart, _ := makeJarvisMarkdownPart(jarvisPartID(len(parts)), fallback); textPart != nil {
			parts = append(parts, textPart)
		}
	}
	parts = append(parts, mc.convertJarvisMediaPart(ctx, info, fileMedia, fileTypeName, jarvisPartID(len(parts))))
	return parts
}

func (mc *MessageConverter) appendJarvisTrailingHTML(parts []*bridgev2.ConvertedMessagePart, lastTextHTML string, lastPartIsText bool, trailingHTML string) []*bridgev2.ConvertedMessagePart {
	if trailingHTML == "" {
		return parts
	}
	if lastPartIsText && len(parts) > 0 {
		content := format.HTMLToContent(lastTextHTML + trailingHTML)
		parts[len(parts)-1].Content = &content
		return parts
	}
	content := format.HTMLToContent(trailingHTML)
	return append(parts, &bridgev2.ConvertedMessagePart{
		ID:      jarvisPartID(len(parts)),
		Type:    event.EventMessage,
		Content: &content,
	})
}

func (mc *MessageConverter) convertJarvisRichResponse(ctx context.Context, info *types.MessageInfo, data []byte) []*bridgev2.ConvertedMessagePart {
	passthrough := gjson.GetBytes(data, "passthrough_payload")
	if !passthrough.IsObject() ||
		gjsonString(passthrough.Get("__typename")) != jarvisPayloadTypeName ||
		gjsonString(passthrough.Get("envelope_schema_version")) != jarvisPayloadSchemaVersion {
		return nil
	}
	envStr := gjsonString(passthrough.Get("jarvis_envelope"))
	if envStr == "" || !gjson.Valid(envStr) {
		return nil
	}
	env := gjson.Parse(envStr)
	row := env.Get("stream_event_row")
	fileMeta := env.Get("file_metadata")
	if !row.IsObject() || !fileMeta.IsObject() {
		return nil
	}
	fileMetaMap := fileMeta.Map()
	if len(fileMetaMap) == 0 {
		return nil
	}
	isPresentation := gjsonString(row.Get("event_name")) == "delta.presentation"
	var payload gjson.Result
	var presKind string
	if isPresentation {
		if p := row.Get("payload"); p.IsObject() {
			payload = p
			presKind = gjsonString(p.Get("kind"))
		}
	}
	hasPresentation := presKind != ""
	displayTextReady := row.Get("display_text_ready").Type != gjson.False

	var parts []*bridgev2.ConvertedMessagePart
	var lastTextHTML string
	lastPartIsText := false

	if hasPresentation {
		presData := payload.Get("data")
		if presData.IsObject() {
			switch presKind {
			case "image_options":
				parts, lastTextHTML = mc.convertJarvisImageOptions(ctx, info, presData, fileMetaMap)
				lastPartIsText = lastTextHTML != ""
			case "podcast":
				parts = mc.convertJarvisPodcast(ctx, info, presData, fileMetaMap)
			case "html":
				parts = mc.convertJarvisHTMLFile(ctx, info, presData, fileMetaMap)
			}
		}
	}

	if len(parts) == 0 {
		displayText := cmp.Or(
			gjsonString(payload.Get("fallback_text")),
			gjsonString(row.Get("display_text")),
			gjsonString(payload.Get("display_text")),
		)
		blocks := parseJarvisDisplayText(displayText)
		if len(blocks) == 0 {
			return nil
		}
		hasValidMedia := false
		seenEmbeds := 0
		for i := range blocks {
			if blocks[i].Embed == nil {
				continue
			}
			if seenEmbeds >= maxJarvisMediaParts {
				break
			}
			seenEmbeds++
			media, typeName := parseJarvisFileMedia(ctx, fileMetaMap[blocks[i].Embed.URL], blocks[i].Embed.URL, blocks[i].Embed.Label)
			if media != nil {
				blocks[i].Media = media
				blocks[i].TypeName = typeName
				hasValidMedia = true
			}
		}
		if !hasValidMedia {
			return nil
		}
		mediaCount := 0
		truncatedMedia := false
		var overflowText []string
		for _, block := range blocks {
			if block.Embed == nil {
				if truncatedMedia || len(parts) >= maxJarvisTotalParts-1 {
					overflowText = append(overflowText, block.Text)
					continue
				}
				if textPart, rendered := makeJarvisMarkdownPart(jarvisPartID(len(parts)), block.Text); textPart != nil {
					parts = append(parts, textPart)
					lastTextHTML = rendered
					lastPartIsText = true
				}
				continue
			}
			if mediaCount >= maxJarvisMediaParts || len(parts) >= maxJarvisTotalParts-1 {
				truncatedMedia = true
				continue
			}
			mediaCount++
			partID := jarvisPartID(len(parts))
			if block.Media != nil {
				parts = append(parts, mc.convertJarvisMediaPart(ctx, info, block.Media, block.TypeName, partID))
			} else {
				filename := jarvisFileName("", block.Embed.URL, "")
				_, typeName := jarvisMatrixMediaType(filename, "")
				parts = append(parts, makeJarvisFailurePart(partID, typeName, block.Embed.Label))
			}
			lastPartIsText = false
		}
		var extraHTML strings.Builder
		if len(overflowText) > 0 {
			_ = jarvisMDRender.Convert([]byte(strings.Join(overflowText, "\n\n")), &extraHTML)
		}
		if truncatedMedia {
			zerolog.Ctx(ctx).Debug().Msg("Truncated Jarvis rich response attachments past limit")
			extraHTML.WriteString("<p>Some attachments could not be bridged, please view them on the WhatsApp app</p>")
		}
		if extraHTML.Len() > 0 {
			parts = mc.appendJarvisTrailingHTML(parts, lastTextHTML, lastPartIsText, extraHTML.String())
			if lastPartIsText {
				lastTextHTML += extraHTML.String()
			} else {
				lastTextHTML = extraHTML.String()
				lastPartIsText = true
			}
		}
	}

	var trailingHTML strings.Builder
	if !hasPresentation && displayTextReady {
		appendJarvisOptionWidgets(&trailingHTML, env.Get("inline_widgets"))
	}
	appendJarvisCitations(&trailingHTML, row.Get("resources"))
	if trailingHTML.Len() > 0 {
		parts = mc.appendJarvisTrailingHTML(parts, lastTextHTML, lastPartIsText, trailingHTML.String())
	}
	return parts
}
