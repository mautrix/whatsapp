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
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"maps"
	"strings"

	"github.com/rs/zerolog"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/richresponse"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/crypto/canonicaljson"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/format/mdext"
)

func (mc *MessageConverter) convertUnifiedRichResponseMessage(ctx context.Context, info *types.MessageInfo, data []byte, isForwarded bool) []*bridgev2.ConvertedMessagePart {
	extra := map[string]any{}
	_, canonicalErr := canonicaljson.Marshal(json.RawMessage(data))
	if canonicalErr == nil && len(data) < 24*1024 {
		extra["fi.mau.whatsapp.rich_message"] = json.RawMessage(data)
	} else if len(data) < 16*1024 {
		extra["fi.mau.whatsapp.non_json_rich_message"] = base64.StdEncoding.EncodeToString(data)
	}
	var rrMsg richresponse.RichResponse
	err := json.Unmarshal(data, &rrMsg)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to unmarshal unified rich response message")
		rrMsg.Sections = nil
	}
	if info.Chat == types.MuseJID && !info.IsFromMe && !isForwarded {
		if parts := mc.convertJarvisRichResponse(ctx, info, data); len(parts) > 0 {
			if len(data)+len(parts[0].Content.Body)+len(parts[0].Content.FormattedBody) > 40000 {
				delete(extra, "fi.mau.whatsapp.rich_message")
				delete(extra, "fi.mau.whatsapp.non_json_rich_message")
			}
			extra["fi.mau.whatsapp.rich_response_id"] = rrMsg.ResponseID
			if parts[0].Extra == nil {
				parts[0].Extra = extra
			} else {
				maps.Copy(parts[0].Extra, extra)
			}
			return parts
		}
	}
	var htmlBuf strings.Builder
	for _, mv := range rrMsg.Sections {
		if mv.Model == nil {
			continue
		}
		for _, p := range mv.Model.GetPrimitives() {
			mc.convertRichResponsePrimitive(ctx, p, &htmlBuf)
		}
	}
	if htmlBuf.Len() == 0 {
		return []*bridgev2.ConvertedMessagePart{{
			Type: event.EventMessage,
			Content: &event.MessageEventContent{
				MsgType: event.MsgNotice,
				Body:    "Unknown message type, please view it on the WhatsApp app",
			},
			Extra: extra,
		}}
	}
	content := format.HTMLToContent(htmlBuf.String())
	if len(data)+len(content.Body)+len(content.FormattedBody) > 40000 {
		delete(extra, "fi.mau.whatsapp.rich_message")
		delete(extra, "fi.mau.whatsapp.non_json_rich_message")
	}
	extra["fi.mau.whatsapp.rich_response_id"] = rrMsg.ResponseID
	return []*bridgev2.ConvertedMessagePart{{
		Type:    event.EventMessage,
		Content: &content,
		Extra:   extra,
	}}
}

const maxRichResponseSpacing = 4
const maxRichMarkdownGrowth = 64 * 1024

var mdRender = goldmark.New(format.HTMLOptions, goldmark.WithExtensions(extension.Strikethrough, extension.Table, mdext.EscapeHTML, mdext.ShortEmphasis, mdext.Math))

func (mc *MessageConverter) convertRichMarkdownText(ctx context.Context, text *richresponse.GenAIMarkdownTextUXPrimitive, buf *strings.Builder) error {
	replacements := make([]string, 0, len(text.InlineEntities)*2)
	growth := 0
	for _, ent := range text.InlineEntities {
		placeholder := fmt.Sprintf("{{%s}}", ent.Key)
		var value string
		switch meta := ent.Metadata.(type) {
		//case *richresponse.GenAISearchCitationItem:
		case *richresponse.GenAIInlineLinkItem:
			value = fmt.Sprintf("[%s](%s)", meta.DisplayName, meta.URL)
		case *richresponse.GenAIDeepLinkItem:
			value = meta.Text
		case *richresponse.GenAILatexItem:
			value = fmt.Sprintf(`<span data-mx-maths="%[1]s"><code>%[1]s</code></span>`, html.EscapeString(meta.LatexExpression))
		default:
			value = ent.Key
		}
		growth += strings.Count(text.Text, placeholder) * len(value)
		replacements = append(replacements, placeholder, value)
	}
	if growth > maxRichMarkdownGrowth {
		return fmt.Errorf("rich response inline entities expand the text too much (%d bytes)", growth)
	}
	text.Text = strings.NewReplacer(replacements...).Replace(text.Text)
	return mdRender.Convert([]byte(text.Text), buf)
}

func (mc *MessageConverter) convertRichResponsePrimitive(ctx context.Context, primitive richresponse.Primitive, buf *strings.Builder) error {
	switch p := primitive.(type) {
	case *richresponse.GenAICodeUXPrimitive:
		if p.Language != "" {
			_, _ = fmt.Fprintf(buf, `<pre><code class="language-%s">`, html.EscapeString(p.Language))
		} else {
			buf.WriteString("<pre><code>")
		}
		for _, part := range p.CodeBlocks {
			buf.WriteString(html.EscapeString(part.Content))
		}
		buf.WriteString("</code></pre>")
	case *richresponse.GenAIMarkdownTextUXPrimitive:
		return mc.convertRichMarkdownText(ctx, p, buf)
	case *richresponse.GenATableUXPrimitive:
		buf.WriteString("<table>")
		for _, row := range p.Rows {
			if row == nil {
				continue
			}
			buf.WriteString("<tr>")
			cellType := "td"
			if row.IsHeader {
				cellType = "th"
			}
			if len(row.MarkdownCells) > 0 {
				for _, cell := range row.MarkdownCells {
					_, _ = fmt.Fprintf(buf, "<%s>", cellType)
					err := mc.convertRichMarkdownText(ctx, &cell, buf)
					if err != nil {
						return err
					}
					_, _ = fmt.Fprintf(buf, "</%s>", cellType)
				}
			} else {
				for _, cell := range row.Cells {
					_, _ = fmt.Fprintf(buf, "<%s>%s</%s>", cellType, html.EscapeString(cell), cellType)
				}
			}
			buf.WriteString("</tr>")
		}
		buf.WriteString("</table>")
	case *richresponse.GenAILatexUXPrimitive:
		_, _ = fmt.Fprintf(buf, `<span data-mx-maths="%[1]s"><code>%[1]s</code></span>`, html.EscapeString(p.GetLatexExpression()))
	case *richresponse.FOATextPrimitive:
		// TODO remove placeholders?
		return mdRender.Convert([]byte(p.Text), buf)
	case *richresponse.GenAIMetadataTextPrimitive:
		return mdRender.Convert([]byte(p.Text), buf)
	//case *richresponse.GenAIBotThinkingStatusPrimitive:
	//case *richresponse.GenAIProductItemCardPrimitive:
	//case *richresponse.GenAIImagePrimitive:
	//case *richresponse.GenAITaskPrimitive:
	//case *richresponse.GenAIReelPrimitive:
	//case *richresponse.GenAIPostPrimitive:
	//case *richresponse.GenAIImaginePrimitive:
	//case *richresponse.GenAISearchResultPrimitive:
	//case *richresponse.FOABloksPrimitive:
	case *richresponse.GenAIDividerPrimitive:
		// TODO dots?
		buf.WriteString("<hr>")
	case *richresponse.GenAISpacerPrimitive:
		if p.Spacing <= 1 {
			buf.WriteString("<hr>")
		} else {
			for range min(p.Spacing, maxRichResponseSpacing) {
				buf.WriteString("<br>")
			}
		}
	default:
		buf.WriteString("<p>Unknown primitive type</p>")
	}
	return nil
}
