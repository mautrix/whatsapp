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

package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-whatsapp/pkg/connector/wadb"
)

const (
	scheduledMessageRetention   = 30 * 24 * time.Hour
	scheduledMessagePostSuccess = "SUCCESS"
)

type scheduledMessageInfo struct {
	IsGroup                bool                  `json:"is_group,omitempty"`
	AddressingMode         types.AddressingMode  `json:"addressing_mode,omitempty"`
	SenderAlt              types.JID             `json:"sender_alt,omitempty"`
	RecipientAlt           types.JID             `json:"recipient_alt,omitempty"`
	PushName               string                `json:"push_name,omitempty"`
	Category               string                `json:"category,omitempty"`
	Type                   string                `json:"type,omitempty"`
	MediaType              string                `json:"media_type,omitempty"`
	DeviceSentMeta         *types.DeviceSentMeta `json:"device_sent_meta,omitempty"`
	ThreadMessageID        types.MessageID       `json:"thread_msg_id,omitempty"`
	ThreadMessageSenderJID types.JID             `json:"thread_msg_sender_jid,omitempty"`
	IsEphemeral            bool                  `json:"is_ephemeral,omitempty"`
	IsViewOnce             bool                  `json:"is_view_once,omitempty"`
	IsViewOnceV2           bool                  `json:"is_view_once_v2,omitempty"`
	IsViewOnceV2Extension  bool                  `json:"is_view_once_v2_extension,omitempty"`
}

type consumedScheduledOrphan struct {
	revealKeyID string
	kind        wadb.OrphanScheduledKeyKind
}

func marshalScheduledMessageInfo(evt *events.Message) ([]byte, error) {
	info := &evt.Info
	return json.Marshal(&scheduledMessageInfo{
		IsGroup:                info.IsGroup,
		AddressingMode:         info.AddressingMode,
		SenderAlt:              info.SenderAlt,
		RecipientAlt:           info.RecipientAlt,
		PushName:               info.PushName,
		Category:               info.Category,
		Type:                   info.Type,
		MediaType:              info.MediaType,
		DeviceSentMeta:         info.DeviceSentMeta,
		ThreadMessageID:        info.MsgMetaInfo.ThreadMessageID,
		ThreadMessageSenderJID: info.MsgMetaInfo.ThreadMessageSenderJID,
		IsEphemeral:            evt.IsEphemeral,
		IsViewOnce:             evt.IsViewOnce,
		IsViewOnceV2:           evt.IsViewOnceV2,
		IsViewOnceV2Extension:  evt.IsViewOnceV2Extension,
	})
}

func unmarshalScheduledMessageEvent(pending *wadb.PendingScheduledMessage, fallbackSender types.JID) *events.Message {
	var extra scheduledMessageInfo
	_ = json.Unmarshal(pending.InfoJSON, &extra)
	sender := pending.SenderJID
	if sender.IsEmpty() {
		sender = fallbackSender
	}
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:           pending.ChatJID,
				Sender:         sender,
				IsFromMe:       pending.IsFromMe,
				IsGroup:        extra.IsGroup || pending.ChatJID.Server == types.GroupServer,
				AddressingMode: extra.AddressingMode,
				SenderAlt:      extra.SenderAlt,
				RecipientAlt:   extra.RecipientAlt,
			},
			ID:        pending.MessageID,
			PushName:  extra.PushName,
			Category:  extra.Category,
			Type:      extra.Type,
			MediaType: extra.MediaType,
			MsgMetaInfo: types.MsgMetaInfo{
				ThreadMessageID:        extra.ThreadMessageID,
				ThreadMessageSenderJID: extra.ThreadMessageSenderJID,
			},
			DeviceSentMeta: extra.DeviceSentMeta,
		},
		IsEphemeral:           extra.IsEphemeral,
		IsViewOnce:            extra.IsViewOnce,
		IsViewOnceV2:          extra.IsViewOnceV2,
		IsViewOnceV2Extension: extra.IsViewOnceV2Extension,
	}
}

func marshalOuterContextInfo(evt *events.Message) []byte {
	ctxInfo := evt.Message.GetMessageContextInfo()
	if ctxInfo == nil {
		ctxInfo = evt.RawMessage.GetMessageContextInfo()
	}
	if ctxInfo == nil {
		return nil
	}
	data, err := proto.Marshal(ctxInfo)
	if err != nil {
		return nil
	}
	return data
}

func unixOrZero(ts time.Time) int64 {
	if ts.IsZero() {
		return 0
	}
	return ts.Unix()
}

func (wa *WhatsAppClient) scheduledJIDMatches(ctx context.Context, a, b types.JID) bool {
	a = a.ToNonAD()
	b = b.ToNonAD()
	if a.IsEmpty() || b.IsEmpty() {
		return false
	}
	if a == b {
		return true
	}
	if a.Server == types.GroupServer || b.Server == types.GroupServer {
		return false
	}
	devStore := wa.GetStore()
	if devStore == nil {
		return false
	}
	if altA, err := devStore.GetAltJID(ctx, a); err == nil && !altA.IsEmpty() && altA.ToNonAD() == b {
		return true
	}
	if altB, err := devStore.GetAltJID(ctx, b); err == nil && !altB.IsEmpty() && altB.ToNonAD() == a {
		return true
	}
	return false
}

func (wa *WhatsAppClient) scheduledSenderMatches(ctx context.Context, aFromMe bool, aSender types.JID, bFromMe bool, bSender types.JID) bool {
	if aFromMe || bFromMe {
		return aFromMe && bFromMe
	}
	return wa.scheduledJIDMatches(ctx, aSender, bSender)
}

func (wa *WhatsAppClient) candidateJIDs(ctx context.Context, primary types.JID, extras ...types.JID) []types.JID {
	out := make([]types.JID, 0, 2+len(extras))
	add := func(j types.JID) {
		j = j.ToNonAD()
		if j.IsEmpty() {
			return
		}
		for _, existing := range out {
			if existing == j {
				return
			}
		}
		out = append(out, j)
	}
	add(primary)
	for _, extra := range extras {
		add(extra)
	}
	if devStore := wa.GetStore(); devStore != nil {
		baseLen := len(out)
		for i := 0; i < baseLen; i++ {
			if out[i].Server == types.GroupServer {
				continue
			}
			if alt, err := devStore.GetAltJID(ctx, out[i]); err == nil {
				add(alt)
			}
		}
	}
	return out
}

func (wa *WhatsAppClient) unscheduleSenderKeys(ctx context.Context, isFromMe bool, sender types.JID) []string {
	if isFromMe {
		return []string{"me"}
	}
	jids := wa.candidateJIDs(ctx, sender)
	keys := make([]string, 0, len(jids))
	for _, j := range jids {
		keys = append(keys, j.String())
	}
	return keys
}

func unscheduleRKIDKey(rkid, senderKey string) string {
	return rkid + "/" + senderKey
}

func unscheduleMsgKey(chatJID types.JID, msgID types.MessageID, senderKey string) string {
	return chatJID.ToNonAD().String() + "/" + string(msgID) + "/" + senderKey
}

func (wa *WhatsAppClient) isScheduledMessageUnscheduledLocked(ctx context.Context, chatJID types.JID, msgID types.MessageID, rkid string, isFromMe bool, sender types.JID) (bool, error) {
	senderKeys := wa.unscheduleSenderKeys(ctx, isFromMe, sender)
	if rkid != "" {
		for _, senderKey := range senderKeys {
			tombstone, err := wa.Main.DB.Scheduled.GetOrphanKey(ctx, wa.UserLogin.ID, unscheduleRKIDKey(rkid, senderKey), wadb.OrphanScheduledKeyUnschedule)
			if err != nil {
				return false, err
			}
			if tombstone != nil && (tombstone.ChatJID.IsEmpty() || wa.scheduledJIDMatches(ctx, tombstone.ChatJID, chatJID)) {
				return true, nil
			}
		}
	}
	if msgID != "" {
		chats := wa.candidateJIDs(ctx, chatJID)
		for _, chat := range chats {
			for _, senderKey := range senderKeys {
				tombstone, err := wa.Main.DB.Scheduled.GetOrphanKey(ctx, wa.UserLogin.ID, unscheduleMsgKey(chat, msgID, senderKey), wadb.OrphanScheduledKeyUnscheduleMsg)
				if err != nil {
					return false, err
				}
				if tombstone != nil {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

func (wa *WhatsAppClient) putPendingScheduledCheckedLocked(ctx context.Context, msg *wadb.PendingScheduledMessage) error {
	existing, err := wa.Main.DB.Scheduled.GetPendingByMessageID(ctx, wa.UserLogin.ID, msg.ChatJID, msg.MessageID)
	if err != nil {
		return err
	}
	if existing != nil {
		if !wa.scheduledSenderMatches(ctx, existing.IsFromMe, existing.SenderJID, msg.IsFromMe, msg.SenderJID) {
			wa.UserLogin.Log.Warn().
				Str("message_id", msg.MessageID).
				Stringer("chat_jid", msg.ChatJID).
				Str("rkid", msg.RevealKeyID).
				Msg("Ignoring conflicting scheduled message from different sender")
			return nil
		}
		if len(existing.EncIV) == 0 && len(msg.EncIV) > 0 && len(msg.RevealKey) == 0 {
			msg.Payload = existing.Payload
			msg.EncIV = nil
		}
	}
	return wa.Main.DB.Scheduled.PutPending(ctx, msg)
}

func (wa *WhatsAppClient) applyOuterContextInfo(ctx context.Context, info *types.MessageInfo, inner *waE2E.Message, outerCtxBytes []byte) {
	if len(outerCtxBytes) > 0 {
		var outerCtx waE2E.MessageContextInfo
		if err := proto.Unmarshal(outerCtxBytes, &outerCtx); err == nil {
			if inner.MessageContextInfo == nil {
				inner.MessageContextInfo = &outerCtx
			} else {
				if len(inner.MessageContextInfo.MessageSecret) == 0 && len(outerCtx.MessageSecret) > 0 {
					inner.MessageContextInfo.MessageSecret = outerCtx.MessageSecret
				}
				if inner.MessageContextInfo.MessageAssociation == nil && outerCtx.MessageAssociation != nil {
					inner.MessageContextInfo.MessageAssociation = outerCtx.MessageAssociation
				}
			}
		}
	}
	if secret := inner.GetMessageContextInfo().GetMessageSecret(); len(secret) > 0 {
		if devStore := wa.GetStore(); devStore != nil && devStore.MsgSecrets != nil {
			if err := devStore.MsgSecrets.PutMessageSecret(ctx, info.Chat, info.Sender, info.ID, secret); err != nil {
				wa.UserLogin.Log.Warn().Err(err).
					Str("message_id", info.ID).
					Msg("Failed to store message secret key for revealed scheduled message")
			}
		}
	}
}

func (wa *WhatsAppClient) prepareRevealedMessage(ctx context.Context, evt *events.Message, inner *waE2E.Message, outerCtxBytes []byte, ts time.Time) bool {
	wasEphemeral := evt.IsEphemeral
	wasViewOnce := evt.IsViewOnce
	wasViewOnceV2 := evt.IsViewOnceV2
	wasViewOnceV2Ext := evt.IsViewOnceV2Extension

	evt.RawMessage = inner
	evt.UnwrapRaw()
	evt.IsEphemeral = evt.IsEphemeral || wasEphemeral
	evt.IsViewOnce = evt.IsViewOnce || wasViewOnce
	evt.IsViewOnceV2 = evt.IsViewOnceV2 || wasViewOnceV2
	evt.IsViewOnceV2Extension = evt.IsViewOnceV2Extension || wasViewOnceV2Ext

	if evt.Message.GetConditionalRevealMessage() != nil {
		wa.UserLogin.Log.Warn().
			Str("message_id", evt.Info.ID).
			Stringer("chat_jid", evt.Info.Chat).
			Msg("Ignoring nested conditional reveal message")
		return false
	}
	wa.applyOuterContextInfo(ctx, &evt.Info, evt.Message, outerCtxBytes)
	if !ts.IsZero() {
		evt.Info.Timestamp = ts
	}
	evt.Info.MsgMetaInfo.ScheduledMessage = nil
	return true
}

func (wa *WhatsAppClient) dispatchRevealedMessage(ctx context.Context, evt *events.Message, inner *waE2E.Message, outerCtxBytes []byte, ts time.Time) bool {
	if !wa.prepareRevealedMessage(ctx, evt, inner, outerCtxBytes, ts) {
		return true
	}
	return wa.handleWAMessageInner(ctx, evt, false)
}

func (wa *WhatsAppClient) handleConditionalRevealMessage(ctx context.Context, evt *events.Message) (handled bool, success bool) {
	cr := evt.Message.GetConditionalRevealMessage()
	if cr == nil || cr.GetConditionalRevealMessageType() != waE2E.ConditionalRevealMessage_SCHEDULED_MESSAGE {
		return false, true
	}
	rkid := cr.GetRevealKeyID()
	if rkid == "" || len(cr.GetEncPayload()) == 0 || len(cr.GetEncIV()) != 12 {
		wa.UserLogin.Log.Warn().
			Str("message_id", evt.Info.ID).
			Str("rkid", rkid).
			Int("iv_len", len(cr.GetEncIV())).
			Int("payload_len", len(cr.GetEncPayload())).
			Msg("ConditionalRevealMessage missing required fields")
		return false, true
	}
	log := wa.UserLogin.Log.With().
		Str("message_id", evt.Info.ID).
		Stringer("chat_jid", evt.Info.Chat).
		Str("rkid", rkid).
		Logger()

	outerCtxBytes := marshalOuterContextInfo(evt)
	meta := evt.Info.MsgMetaInfo.ScheduledMessage
	var scheduledTS time.Time
	if meta != nil {
		scheduledTS = meta.ScheduledTimestamp
	}
	hasInlineKey := meta != nil && meta.RevealKeyID == rkid && len(meta.RevealKey) == 32

	wa.scheduledMsgLock.Lock()
	unscheduled, err := wa.isScheduledMessageUnscheduledLocked(ctx, evt.Info.Chat, evt.Info.ID, rkid, evt.Info.IsFromMe, evt.Info.Sender)
	if err != nil {
		wa.scheduledMsgLock.Unlock()
		log.Err(err).Msg("Failed to check unschedule state for scheduled message")
		return true, false
	}
	if unscheduled {
		wa.scheduledMsgLock.Unlock()
		log.Debug().Msg("Dropping scheduled message already marked unscheduled")
		return true, true
	}

	if hasInlineKey {
		orphanPost, err := wa.Main.DB.Scheduled.GetOrphanKey(ctx, wa.UserLogin.ID, rkid, wadb.OrphanScheduledKeyPost)
		if err != nil {
			wa.scheduledMsgLock.Unlock()
			log.Err(err).Msg("Failed to check orphan post status for scheduled message")
			return true, false
		}
		if orphanPost != nil {
			if orphanPost.Status != scheduledMessagePostSuccess {
				if delErr := wa.Main.DB.Scheduled.DeleteOrphanKey(ctx, wa.UserLogin.ID, rkid, wadb.OrphanScheduledKeyPost); delErr != nil {
					log.Warn().Err(delErr).Msg("Failed to delete failed orphan post marker")
				}
				wa.scheduledMsgLock.Unlock()
				log.Debug().Str("status", orphanPost.Status).Msg("Dropping scheduled message with failed orphan post")
				return true, true
			}
			if orphanPost.ChatJID.IsEmpty() || wa.scheduledJIDMatches(ctx, orphanPost.ChatJID, evt.Info.Chat) {
				wa.scheduledMsgLock.Unlock()
				inner, decErr := whatsmeow.DecryptConditionalRevealMessage(cr, meta.RevealKey)
				if decErr != nil {
					log.Err(decErr).Msg("Failed to decrypt scheduled message using inline key after orphan post")
					return true, true
				}
				ts := scheduledTS
				if ts.IsZero() && orphanPost.ScheduledTimestamp > 0 {
					ts = time.Unix(orphanPost.ScheduledTimestamp, 0)
				}
				ok := wa.dispatchRevealedMessage(ctx, evt, inner, outerCtxBytes, ts)
				if ok {
					wa.deleteOrphanScheduledKey(ctx, rkid, wadb.OrphanScheduledKeyPost)
				}
				return true, ok
			}
		}
		infoJSON, err := marshalScheduledMessageInfo(evt)
		if err != nil {
			wa.scheduledMsgLock.Unlock()
			log.Err(err).Msg("Failed to marshal scheduled message metadata")
			return true, false
		}
		err = wa.putPendingScheduledCheckedLocked(ctx, &wadb.PendingScheduledMessage{
			UserLoginID:        wa.UserLogin.ID,
			RevealKeyID:        rkid,
			ChatJID:            evt.Info.Chat,
			SenderJID:          evt.Info.Sender,
			MessageID:          evt.Info.ID,
			IsFromMe:           true,
			ScheduledTimestamp: unixOrZero(scheduledTS),
			RevealKey:          meta.RevealKey,
			Payload:            cr.GetEncPayload(),
			EncIV:              cr.GetEncIV(),
			OuterContextInfo:   outerCtxBytes,
			InfoJSON:           infoJSON,
			CreatedAt:          time.Now().Unix(),
		})
		wa.scheduledMsgLock.Unlock()
		if err != nil {
			log.Err(err).Msg("Failed to store pending outgoing scheduled message")
			return true, false
		}
		log.Debug().Time("scheduled_ts", scheduledTS).Msg("Parked pending outgoing scheduled message")
		return true, true
	}

	orphanReveal, err := wa.Main.DB.Scheduled.GetOrphanKey(ctx, wa.UserLogin.ID, rkid, wadb.OrphanScheduledKeyReveal)
	if err != nil {
		wa.scheduledMsgLock.Unlock()
		log.Err(err).Msg("Failed to check orphan reveal key for scheduled message")
		return true, false
	}
	if orphanReveal != nil && (orphanReveal.ChatJID.IsEmpty() || wa.scheduledJIDMatches(ctx, orphanReveal.ChatJID, evt.Info.Chat)) &&
		(evt.Info.IsFromMe || orphanReveal.SenderJID.IsEmpty() || wa.scheduledJIDMatches(ctx, orphanReveal.SenderJID, evt.Info.Sender)) {
		inner, decErr := whatsmeow.DecryptConditionalRevealMessage(cr, orphanReveal.RevealKey)
		if decErr == nil {
			wa.scheduledMsgLock.Unlock()
			ts := scheduledTS
			if orphanReveal.ScheduledTimestamp > 0 {
				ts = time.Unix(orphanReveal.ScheduledTimestamp, 0)
			}
			ok := wa.dispatchRevealedMessage(ctx, evt, inner, outerCtxBytes, ts)
			if ok {
				wa.deleteOrphanScheduledKey(ctx, rkid, wadb.OrphanScheduledKeyReveal)
			}
			return true, ok
		}
		log.Warn().Err(decErr).Msg("Failed to decrypt scheduled message with orphan reveal key, storing as pending")
	}

	infoJSON, err := marshalScheduledMessageInfo(evt)
	if err != nil {
		wa.scheduledMsgLock.Unlock()
		log.Err(err).Msg("Failed to marshal incoming scheduled message metadata")
		return true, false
	}
	err = wa.putPendingScheduledCheckedLocked(ctx, &wadb.PendingScheduledMessage{
		UserLoginID:        wa.UserLogin.ID,
		RevealKeyID:        rkid,
		ChatJID:            evt.Info.Chat,
		SenderJID:          evt.Info.Sender,
		MessageID:          evt.Info.ID,
		IsFromMe:           evt.Info.IsFromMe,
		ScheduledTimestamp: unixOrZero(scheduledTS),
		Payload:            cr.GetEncPayload(),
		EncIV:              cr.GetEncIV(),
		OuterContextInfo:   outerCtxBytes,
		InfoJSON:           infoJSON,
		CreatedAt:          time.Now().Unix(),
	})
	wa.scheduledMsgLock.Unlock()
	if err != nil {
		log.Err(err).Msg("Failed to store pending incoming scheduled message")
		return true, false
	}
	log.Debug().Msg("Parked pending incoming scheduled message")
	return true, true
}

func (wa *WhatsAppClient) handleWAScheduledMessagePost(ctx context.Context, evt *events.ScheduledMessagePost) bool {
	if wa.Client == nil {
		return false
	}
	log := wa.UserLogin.Log.With().
		Str("rkid", evt.RevealKeyID).
		Stringer("chat_jid", evt.ChatJID).
		Str("status", evt.Status).
		Logger()

	wa.scheduledMsgLock.Lock()
	pendings, err := wa.Main.DB.Scheduled.GetPendingByRevealKeyID(ctx, wa.UserLogin.ID, evt.RevealKeyID)
	if err != nil {
		wa.scheduledMsgLock.Unlock()
		log.Err(err).Msg("Failed to load pending scheduled message for post notification")
		return false
	}
	var matching []*wadb.PendingScheduledMessage
	for _, pending := range pendings {
		if !pending.IsFromMe {
			continue
		}
		if !evt.ChatJID.IsEmpty() && !wa.scheduledJIDMatches(ctx, evt.ChatJID, pending.ChatJID) {
			continue
		}
		matching = append(matching, pending)
	}
	if len(matching) == 0 {
		err = wa.Main.DB.Scheduled.PutOrphanKey(ctx, &wadb.OrphanScheduledKey{
			UserLoginID:        wa.UserLogin.ID,
			RevealKeyID:        evt.RevealKeyID,
			Kind:               wadb.OrphanScheduledKeyPost,
			ChatJID:            evt.ChatJID,
			IsFromMe:           true,
			Status:             evt.Status,
			ScheduledTimestamp: unixOrZero(evt.Mex.Timestamp),
			CreatedAt:          time.Now().Unix(),
		})
		wa.scheduledMsgLock.Unlock()
		if err != nil {
			log.Err(err).Msg("Failed to store orphan scheduled message post notification")
			return false
		}
		log.Debug().Msg("Stored orphan scheduled message post notification")
		return true
	}
	if evt.Status != scheduledMessagePostSuccess {
		for _, pending := range matching {
			if err = wa.Main.DB.Scheduled.DeletePending(ctx, wa.UserLogin.ID, pending.ChatJID, pending.MessageID); err != nil {
				wa.scheduledMsgLock.Unlock()
				log.Err(err).Str("message_id", pending.MessageID).Msg("Failed to delete failed scheduled message")
				return false
			}
			log.Warn().
				Str("message_id", pending.MessageID).
				Str("error_code", evt.ErrorCode).
				Msg("Dropping failed scheduled message")
		}
		wa.scheduledMsgLock.Unlock()
		return true
	}
	orphanReveal, err := wa.Main.DB.Scheduled.GetOrphanKey(ctx, wa.UserLogin.ID, evt.RevealKeyID, wadb.OrphanScheduledKeyReveal)
	if err != nil {
		wa.scheduledMsgLock.Unlock()
		log.Err(err).Msg("Failed to check orphan reveal key for post notification")
		return false
	}
	wa.scheduledMsgLock.Unlock()

	usedOrphanReveal := false
	for _, pending := range matching {
		revealKey := pending.RevealKey
		if len(pending.EncIV) > 0 && len(revealKey) == 0 && orphanReveal != nil && len(orphanReveal.RevealKey) == 32 {
			revealKey = orphanReveal.RevealKey
			usedOrphanReveal = true
		}
		if len(pending.EncIV) > 0 && len(revealKey) == 0 {
			log.Warn().Str("message_id", pending.MessageID).Msg("Pending outgoing scheduled message has no reveal key yet, keeping until reveal arrives")
			continue
		}
		inner, decErr := decodePendingScheduledPayload(pending, revealKey)
		if decErr != nil {
			log.Err(decErr).Str("message_id", pending.MessageID).Msg("Failed to decode scheduled message on post")
			continue
		}
		msgEvt := unmarshalScheduledMessageEvent(pending, types.EmptyJID)
		var ts time.Time
		switch {
		case pending.ScheduledTimestamp > 0:
			ts = time.Unix(pending.ScheduledTimestamp, 0)
		case !evt.Mex.Timestamp.IsZero():
			ts = evt.Mex.Timestamp
		default:
			ts = time.Now()
		}
		ok := wa.dispatchRevealedMessage(ctx, msgEvt, inner, pending.OuterContextInfo, ts)
		if !ok {
			return false
		}
		wa.deletePendingScheduledMessage(ctx, pending.ChatJID, pending.MessageID)
	}
	if usedOrphanReveal {
		wa.deleteOrphanScheduledKey(ctx, evt.RevealKeyID, wadb.OrphanScheduledKeyReveal)
	}
	return true
}

func (wa *WhatsAppClient) handleWAScheduledMessageReveal(ctx context.Context, evt *events.ScheduledMessageReveal) bool {
	if wa.Client == nil {
		return false
	}
	log := wa.UserLogin.Log.With().
		Str("rkid", evt.RevealKeyID).
		Stringer("chat_jid", evt.ChatJID).
		Logger()

	wa.scheduledMsgLock.Lock()
	pendings, err := wa.Main.DB.Scheduled.GetPendingByRevealKeyID(ctx, wa.UserLogin.ID, evt.RevealKeyID)
	if err != nil {
		wa.scheduledMsgLock.Unlock()
		log.Err(err).Msg("Failed to load pending scheduled message for reveal notification")
		return false
	}
	var matching []*wadb.PendingScheduledMessage
	ownedByPost := false
	for _, pending := range pendings {
		if !evt.ChatJID.IsEmpty() && !wa.scheduledJIDMatches(ctx, evt.ChatJID, pending.ChatJID) {
			continue
		}
		if pending.IsFromMe {
			if len(pending.EncIV) == 0 || len(pending.RevealKey) == 32 {
				ownedByPost = true
				continue
			}
		} else if !evt.SenderJID.IsEmpty() && !pending.SenderJID.IsEmpty() && !wa.scheduledJIDMatches(ctx, evt.SenderJID, pending.SenderJID) {
			continue
		}
		matching = append(matching, pending)
	}
	if len(matching) == 0 {
		if ownedByPost {
			wa.scheduledMsgLock.Unlock()
			log.Debug().Msg("Skipping reveal notification for sender-originated scheduled message with inline key")
			return true
		}
		err = wa.Main.DB.Scheduled.PutOrphanKey(ctx, &wadb.OrphanScheduledKey{
			UserLoginID:        wa.UserLogin.ID,
			RevealKeyID:        evt.RevealKeyID,
			Kind:               wadb.OrphanScheduledKeyReveal,
			ChatJID:            evt.ChatJID,
			SenderJID:          evt.SenderJID,
			RevealKey:          evt.RevealKey,
			ScheduledTimestamp: unixOrZero(evt.ScheduledTimestamp),
			CreatedAt:          time.Now().Unix(),
		})
		wa.scheduledMsgLock.Unlock()
		if err != nil {
			log.Err(err).Msg("Failed to store orphan scheduled message reveal key")
			return false
		}
		log.Debug().Msg("Stored orphan scheduled message reveal key")
		return true
	}
	wa.scheduledMsgLock.Unlock()

	decryptedAny := false
	for _, pending := range matching {
		inner, decErr := decodePendingScheduledPayload(pending, evt.RevealKey)
		if decErr != nil {
			log.Warn().Err(decErr).Str("message_id", pending.MessageID).Msg("Failed to decrypt pending scheduled message on reveal, keeping pending row")
			continue
		}
		decryptedAny = true
		msgEvt := unmarshalScheduledMessageEvent(pending, evt.SenderJID)
		var ts time.Time
		switch {
		case !evt.ScheduledTimestamp.IsZero():
			ts = evt.ScheduledTimestamp
		case pending.ScheduledTimestamp > 0:
			ts = time.Unix(pending.ScheduledTimestamp, 0)
		case !evt.Mex.Timestamp.IsZero():
			ts = evt.Mex.Timestamp
		default:
			ts = time.Now()
		}
		ok := wa.dispatchRevealedMessage(ctx, msgEvt, inner, pending.OuterContextInfo, ts)
		if !ok {
			return false
		}
		wa.deletePendingScheduledMessage(ctx, pending.ChatJID, pending.MessageID)
	}
	if !decryptedAny && !ownedByPost {
		wa.scheduledMsgLock.Lock()
		err = wa.Main.DB.Scheduled.PutOrphanKey(ctx, &wadb.OrphanScheduledKey{
			UserLoginID:        wa.UserLogin.ID,
			RevealKeyID:        evt.RevealKeyID,
			Kind:               wadb.OrphanScheduledKeyReveal,
			ChatJID:            evt.ChatJID,
			SenderJID:          evt.SenderJID,
			RevealKey:          evt.RevealKey,
			ScheduledTimestamp: unixOrZero(evt.ScheduledTimestamp),
			CreatedAt:          time.Now().Unix(),
		})
		wa.scheduledMsgLock.Unlock()
		if err != nil {
			log.Err(err).Msg("Failed to store orphan scheduled message reveal key after mismatch")
			return false
		}
	}
	return true
}

func (wa *WhatsAppClient) handleWAScheduledMessageUnschedule(ctx context.Context, evt *events.Message) bool {
	targetKey := evt.Message.GetProtocolMessage().GetKey()
	targetMsgID := types.MessageID(targetKey.GetID())
	var rkid string
	if evt.Info.MsgMetaInfo.ScheduledMessage != nil {
		rkid = evt.Info.MsgMetaInfo.ScheduledMessage.RevealKeyID
	}
	var extraChats []types.JID
	if remote := targetKey.GetRemoteJID(); remote != "" {
		if parsed, err := types.ParseJID(remote); err == nil {
			extraChats = append(extraChats, parsed)
		}
	}
	candidateChats := wa.candidateJIDs(ctx, evt.Info.Chat, extraChats...)
	senderKeys := wa.unscheduleSenderKeys(ctx, evt.Info.IsFromMe, evt.Info.Sender)

	wa.scheduledMsgLock.Lock()
	defer wa.scheduledMsgLock.Unlock()

	deletedAny := false
	matchedRKIDs := make(map[string]struct{})
	if rkid != "" {
		pendings, err := wa.Main.DB.Scheduled.GetPendingByRevealKeyID(ctx, wa.UserLogin.ID, rkid)
		if err != nil {
			wa.UserLogin.Log.Err(err).Str("rkid", rkid).Msg("Failed to check pending scheduled message on unschedule")
			return false
		}
		for _, pending := range pendings {
			if !wa.scheduledJIDMatches(ctx, pending.ChatJID, evt.Info.Chat) ||
				!wa.scheduledSenderMatches(ctx, pending.IsFromMe, pending.SenderJID, evt.Info.IsFromMe, evt.Info.Sender) {
				continue
			}
			if err = wa.Main.DB.Scheduled.DeletePending(ctx, wa.UserLogin.ID, pending.ChatJID, pending.MessageID); err != nil {
				wa.UserLogin.Log.Err(err).Str("rkid", rkid).Msg("Failed to delete pending scheduled message on unschedule")
				return false
			}
			deletedAny = true
			matchedRKIDs[pending.RevealKeyID] = struct{}{}
		}
	}
	if targetMsgID != "" {
		for _, chatJID := range candidateChats {
			pending, err := wa.Main.DB.Scheduled.GetPendingByMessageID(ctx, wa.UserLogin.ID, chatJID, targetMsgID)
			if err != nil {
				wa.UserLogin.Log.Err(err).
					Stringer("chat_jid", chatJID).
					Str("target_message_id", targetMsgID).
					Msg("Failed to look up pending scheduled message by message ID")
				return false
			}
			if pending == nil || !wa.scheduledSenderMatches(ctx, pending.IsFromMe, pending.SenderJID, evt.Info.IsFromMe, evt.Info.Sender) {
				continue
			}
			if err = wa.Main.DB.Scheduled.DeletePending(ctx, wa.UserLogin.ID, pending.ChatJID, pending.MessageID); err != nil {
				wa.UserLogin.Log.Err(err).
					Stringer("chat_jid", chatJID).
					Str("target_message_id", targetMsgID).
					Msg("Failed to delete pending scheduled message by message ID")
				return false
			}
			deletedAny = true
			matchedRKIDs[pending.RevealKeyID] = struct{}{}
		}
	}

	now := time.Now().Unix()
	if rkid != "" {
		matchedRKIDs[rkid] = struct{}{}
	}
	for matchedRKID := range matchedRKIDs {
		for _, kind := range []wadb.OrphanScheduledKeyKind{wadb.OrphanScheduledKeyReveal, wadb.OrphanScheduledKeyPost} {
			orphan, err := wa.Main.DB.Scheduled.GetOrphanKey(ctx, wa.UserLogin.ID, matchedRKID, kind)
			if err != nil {
				wa.UserLogin.Log.Err(err).Str("rkid", matchedRKID).Msg("Failed to check orphan scheduled key on unschedule")
				return false
			}
			if orphan == nil {
				continue
			}
			chatOK := orphan.ChatJID.IsEmpty() || wa.scheduledJIDMatches(ctx, orphan.ChatJID, evt.Info.Chat)
			senderOK := kind == wadb.OrphanScheduledKeyPost && evt.Info.IsFromMe ||
				kind == wadb.OrphanScheduledKeyReveal && (orphan.SenderJID.IsEmpty() || wa.scheduledSenderMatches(ctx, orphan.IsFromMe, orphan.SenderJID, evt.Info.IsFromMe, evt.Info.Sender))
			if chatOK && senderOK {
				if err = wa.Main.DB.Scheduled.DeleteOrphanKey(ctx, wa.UserLogin.ID, matchedRKID, kind); err != nil {
					wa.UserLogin.Log.Err(err).Str("rkid", matchedRKID).Msg("Failed to delete orphan scheduled key on unschedule")
					return false
				}
			}
		}
		for _, senderKey := range senderKeys {
			if err := wa.Main.DB.Scheduled.PutOrphanKey(ctx, &wadb.OrphanScheduledKey{
				UserLoginID: wa.UserLogin.ID,
				RevealKeyID: unscheduleRKIDKey(matchedRKID, senderKey),
				Kind:        wadb.OrphanScheduledKeyUnschedule,
				ChatJID:     evt.Info.Chat,
				SenderJID:   evt.Info.Sender,
				IsFromMe:    evt.Info.IsFromMe,
				Status:      "UNSCHEDULED",
				CreatedAt:   now,
			}); err != nil {
				wa.UserLogin.Log.Err(err).Str("rkid", matchedRKID).Msg("Failed to store unschedule tombstone")
				return false
			}
		}
	}
	if targetMsgID != "" && len(candidateChats) > 0 {
		for _, senderKey := range senderKeys {
			if err := wa.Main.DB.Scheduled.PutOrphanKey(ctx, &wadb.OrphanScheduledKey{
				UserLoginID: wa.UserLogin.ID,
				RevealKeyID: unscheduleMsgKey(candidateChats[0], targetMsgID, senderKey),
				Kind:        wadb.OrphanScheduledKeyUnscheduleMsg,
				ChatJID:     candidateChats[0],
				SenderJID:   evt.Info.Sender,
				IsFromMe:    evt.Info.IsFromMe,
				Status:      "UNSCHEDULED",
				CreatedAt:   now,
			}); err != nil {
				wa.UserLogin.Log.Err(err).Str("target_message_id", targetMsgID).Msg("Failed to store message-ID unschedule tombstone")
				return false
			}
		}
	}
	wa.UserLogin.Log.Debug().
		Str("target_message_id", targetMsgID).
		Str("rkid", rkid).
		Bool("deleted_pending", deletedAny).
		Msg("Processed scheduled message unschedule")
	return true
}

func isHistorySyncScheduledMessage(evt *events.Message) bool {
	if cr := evt.Message.GetConditionalRevealMessage(); cr != nil {
		return cr.GetConditionalRevealMessageType() == waE2E.ConditionalRevealMessage_SCHEDULED_MESSAGE
	}
	meta := evt.Info.MsgMetaInfo.ScheduledMessage
	return meta != nil && evt.Info.IsFromMe && meta.RevealKeyID != ""
}

func (wa *WhatsAppClient) resolveOrParkHistorySyncScheduledMessage(ctx context.Context, evt *events.Message) (revealed *events.Message, consumed *consumedScheduledOrphan, err error) {
	if !isHistorySyncScheduledMessage(evt) {
		return evt, nil, nil
	}
	if !wa.ensureAltJIDs(ctx, &evt.Info.MessageSource, false) {
		return nil, nil, fmt.Errorf("failed to ensure alt JIDs for scheduled history message %s", evt.Info.ID)
	}
	if cr := evt.Message.GetConditionalRevealMessage(); cr != nil {
		rkid := cr.GetRevealKeyID()
		if rkid == "" || len(cr.GetEncPayload()) == 0 || len(cr.GetEncIV()) != 12 {
			return nil, nil, nil
		}
		outerCtxBytes := marshalOuterContextInfo(evt)
		meta := evt.Info.MsgMetaInfo.ScheduledMessage
		var scheduledTS time.Time
		if meta != nil {
			scheduledTS = meta.ScheduledTimestamp
		}
		hasInlineKey := meta != nil && meta.RevealKeyID == rkid && len(meta.RevealKey) == 32

		wa.scheduledMsgLock.Lock()
		unscheduled, checkErr := wa.isScheduledMessageUnscheduledLocked(ctx, evt.Info.Chat, evt.Info.ID, rkid, evt.Info.IsFromMe, evt.Info.Sender)
		if checkErr != nil {
			wa.scheduledMsgLock.Unlock()
			return nil, nil, checkErr
		}
		if unscheduled {
			wa.scheduledMsgLock.Unlock()
			return nil, nil, nil
		}
		if hasInlineKey {
			orphanPost, postErr := wa.Main.DB.Scheduled.GetOrphanKey(ctx, wa.UserLogin.ID, rkid, wadb.OrphanScheduledKeyPost)
			if postErr != nil {
				wa.scheduledMsgLock.Unlock()
				return nil, nil, postErr
			}
			if orphanPost != nil {
				if orphanPost.Status != scheduledMessagePostSuccess {
					_ = wa.Main.DB.Scheduled.DeleteOrphanKey(ctx, wa.UserLogin.ID, rkid, wadb.OrphanScheduledKeyPost)
					wa.scheduledMsgLock.Unlock()
					return nil, nil, nil
				}
				if orphanPost.ChatJID.IsEmpty() || wa.scheduledJIDMatches(ctx, orphanPost.ChatJID, evt.Info.Chat) {
					wa.scheduledMsgLock.Unlock()
					inner, decErr := whatsmeow.DecryptConditionalRevealMessage(cr, meta.RevealKey)
					if decErr != nil {
						return nil, nil, nil
					}
					ts := scheduledTS
					if ts.IsZero() && orphanPost.ScheduledTimestamp > 0 {
						ts = time.Unix(orphanPost.ScheduledTimestamp, 0)
					}
					if !wa.prepareRevealedMessage(ctx, evt, inner, outerCtxBytes, ts) {
						return nil, nil, nil
					}
					return evt, &consumedScheduledOrphan{revealKeyID: rkid, kind: wadb.OrphanScheduledKeyPost}, nil
				}
			}
		} else {
			orphanReveal, revErr := wa.Main.DB.Scheduled.GetOrphanKey(ctx, wa.UserLogin.ID, rkid, wadb.OrphanScheduledKeyReveal)
			if revErr != nil {
				wa.scheduledMsgLock.Unlock()
				return nil, nil, revErr
			}
			if orphanReveal != nil && (orphanReveal.ChatJID.IsEmpty() || wa.scheduledJIDMatches(ctx, orphanReveal.ChatJID, evt.Info.Chat)) &&
				(evt.Info.IsFromMe || orphanReveal.SenderJID.IsEmpty() || wa.scheduledJIDMatches(ctx, orphanReveal.SenderJID, evt.Info.Sender)) {
				if inner, decErr := whatsmeow.DecryptConditionalRevealMessage(cr, orphanReveal.RevealKey); decErr == nil {
					wa.scheduledMsgLock.Unlock()
					ts := scheduledTS
					if orphanReveal.ScheduledTimestamp > 0 {
						ts = time.Unix(orphanReveal.ScheduledTimestamp, 0)
					}
					if !wa.prepareRevealedMessage(ctx, evt, inner, outerCtxBytes, ts) {
						return nil, nil, nil
					}
					return evt, &consumedScheduledOrphan{revealKeyID: rkid, kind: wadb.OrphanScheduledKeyReveal}, nil
				}
			}
		}
		infoJSON, marshalErr := marshalScheduledMessageInfo(evt)
		if marshalErr != nil {
			wa.scheduledMsgLock.Unlock()
			return nil, nil, marshalErr
		}
		var revealKey []byte
		isFromMe := evt.Info.IsFromMe
		if hasInlineKey {
			revealKey = meta.RevealKey
			isFromMe = true
		}
		putErr := wa.putPendingScheduledCheckedLocked(ctx, &wadb.PendingScheduledMessage{
			UserLoginID:        wa.UserLogin.ID,
			RevealKeyID:        rkid,
			ChatJID:            evt.Info.Chat,
			SenderJID:          evt.Info.Sender,
			MessageID:          evt.Info.ID,
			IsFromMe:           isFromMe,
			ScheduledTimestamp: unixOrZero(scheduledTS),
			RevealKey:          revealKey,
			Payload:            cr.GetEncPayload(),
			EncIV:              cr.GetEncIV(),
			OuterContextInfo:   outerCtxBytes,
			InfoJSON:           infoJSON,
			CreatedAt:          time.Now().Unix(),
		})
		wa.scheduledMsgLock.Unlock()
		return nil, nil, putErr
	}

	meta := evt.Info.MsgMetaInfo.ScheduledMessage
	rkid := meta.RevealKeyID
	outerCtxBytes := marshalOuterContextInfo(evt)

	wa.scheduledMsgLock.Lock()
	unscheduled, checkErr := wa.isScheduledMessageUnscheduledLocked(ctx, evt.Info.Chat, evt.Info.ID, rkid, true, evt.Info.Sender)
	if checkErr != nil {
		wa.scheduledMsgLock.Unlock()
		return nil, nil, checkErr
	}
	if unscheduled {
		wa.scheduledMsgLock.Unlock()
		return nil, nil, nil
	}
	orphan, err := wa.Main.DB.Scheduled.GetOrphanKey(ctx, wa.UserLogin.ID, rkid, wadb.OrphanScheduledKeyPost)
	if err != nil {
		wa.scheduledMsgLock.Unlock()
		return nil, nil, err
	}
	if orphan != nil {
		if orphan.Status != scheduledMessagePostSuccess {
			_ = wa.Main.DB.Scheduled.DeleteOrphanKey(ctx, wa.UserLogin.ID, rkid, wadb.OrphanScheduledKeyPost)
			wa.scheduledMsgLock.Unlock()
			return nil, nil, nil
		}
		if orphan.ChatJID.IsEmpty() || wa.scheduledJIDMatches(ctx, orphan.ChatJID, evt.Info.Chat) {
			wa.scheduledMsgLock.Unlock()
			ts := meta.ScheduledTimestamp
			if ts.IsZero() && orphan.ScheduledTimestamp > 0 {
				ts = time.Unix(orphan.ScheduledTimestamp, 0)
			}
			if !wa.prepareRevealedMessage(ctx, evt, evt.RawMessage, outerCtxBytes, ts) {
				return nil, nil, nil
			}
			return evt, &consumedScheduledOrphan{revealKeyID: rkid, kind: wadb.OrphanScheduledKeyPost}, nil
		}
	}
	payload, err := proto.Marshal(evt.RawMessage)
	if err != nil {
		wa.scheduledMsgLock.Unlock()
		return nil, nil, err
	}
	infoJSON, err := marshalScheduledMessageInfo(evt)
	if err != nil {
		wa.scheduledMsgLock.Unlock()
		return nil, nil, err
	}
	err = wa.putPendingScheduledCheckedLocked(ctx, &wadb.PendingScheduledMessage{
		UserLoginID:        wa.UserLogin.ID,
		RevealKeyID:        rkid,
		ChatJID:            evt.Info.Chat,
		SenderJID:          evt.Info.Sender,
		MessageID:          evt.Info.ID,
		IsFromMe:           true,
		ScheduledTimestamp: unixOrZero(meta.ScheduledTimestamp),
		RevealKey:          meta.RevealKey,
		Payload:            payload,
		OuterContextInfo:   outerCtxBytes,
		InfoJSON:           infoJSON,
		CreatedAt:          time.Now().Unix(),
	})
	wa.scheduledMsgLock.Unlock()
	if err != nil {
		return nil, nil, err
	}
	zerolog.Ctx(ctx).Debug().
		Str("message_id", evt.Info.ID).
		Stringer("chat_jid", evt.Info.Chat).
		Str("rkid", rkid).
		Time("scheduled_ts", meta.ScheduledTimestamp).
		Msg("Parked pending history sync scheduled message")
	return nil, nil, nil
}

func (wa *WhatsAppClient) processStoredHistorySyncScheduledMessages(ctx context.Context, msgs []*events.Message) error {
	for _, msgEvt := range msgs {
		revealed, consumed, err := wa.resolveOrParkHistorySyncScheduledMessage(ctx, msgEvt)
		if err != nil {
			return err
		}
		if revealed != nil {
			if ok := wa.handleWAMessageInner(ctx, revealed, false); !ok {
				return fmt.Errorf("failed to dispatch revealed history sync scheduled message %s", revealed.Info.ID)
			}
			if consumed != nil {
				wa.deleteOrphanScheduledKey(ctx, consumed.revealKeyID, consumed.kind)
			}
		}
	}
	return nil
}

func decodePendingScheduledPayload(pending *wadb.PendingScheduledMessage, revealKey []byte) (*waE2E.Message, error) {
	if len(pending.EncIV) > 0 {
		return whatsmeow.DecryptConditionalRevealMessage(&waE2E.ConditionalRevealMessage{
			EncPayload:  pending.Payload,
			EncIV:       pending.EncIV,
			RevealKeyID: &pending.RevealKeyID,
		}, revealKey)
	}
	var inner waE2E.Message
	if err := proto.Unmarshal(pending.Payload, &inner); err != nil {
		return nil, err
	}
	return &inner, nil
}

func (wa *WhatsAppClient) deletePendingScheduledMessage(ctx context.Context, chatJID types.JID, msgID types.MessageID) {
	wa.scheduledMsgLock.Lock()
	defer wa.scheduledMsgLock.Unlock()
	if err := wa.Main.DB.Scheduled.DeletePending(ctx, wa.UserLogin.ID, chatJID, msgID); err != nil {
		wa.UserLogin.Log.Warn().Err(err).Stringer("chat_jid", chatJID).Str("message_id", msgID).Msg("Failed to delete pending scheduled message")
	}
}

func (wa *WhatsAppClient) deleteOrphanScheduledKey(ctx context.Context, rkid string, kind wadb.OrphanScheduledKeyKind) {
	wa.scheduledMsgLock.Lock()
	defer wa.scheduledMsgLock.Unlock()
	if err := wa.Main.DB.Scheduled.DeleteOrphanKey(ctx, wa.UserLogin.ID, rkid, kind); err != nil {
		wa.UserLogin.Log.Warn().Err(err).Str("rkid", rkid).Str("kind", string(kind)).Msg("Failed to delete orphan scheduled key")
	}
}

func (wa *WhatsAppClient) pruneExpiredScheduledMessages(ctx context.Context) {
	cutoff := time.Now().Add(-scheduledMessageRetention).Unix()
	wa.scheduledMsgLock.Lock()
	err := wa.Main.DB.Scheduled.PruneExpired(ctx, wa.UserLogin.ID, cutoff)
	wa.scheduledMsgLock.Unlock()
	if err != nil {
		wa.UserLogin.Log.Warn().Err(err).Msg("Failed to prune expired scheduled messages")
	}
}
