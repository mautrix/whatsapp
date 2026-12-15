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

package wadb

import (
	"context"
	"database/sql"
	"errors"

	"go.mau.fi/util/dbutil"
	"go.mau.fi/whatsmeow/types"
	"maunium.net/go/mautrix/bridgev2/networkid"
)

type OrphanScheduledKeyKind string

const (
	OrphanScheduledKeyReveal        OrphanScheduledKeyKind = "reveal"
	OrphanScheduledKeyPost          OrphanScheduledKeyKind = "post"
	OrphanScheduledKeyUnschedule    OrphanScheduledKeyKind = "unschedule"
	OrphanScheduledKeyUnscheduleMsg OrphanScheduledKeyKind = "unschedule_msg"
)

type PendingScheduledMessage struct {
	BridgeID           networkid.BridgeID
	UserLoginID        networkid.UserLoginID
	RevealKeyID        string
	ChatJID            types.JID
	SenderJID          types.JID
	MessageID          types.MessageID
	IsFromMe           bool
	ScheduledTimestamp int64
	RevealKey          []byte
	Payload            []byte
	EncIV              []byte
	OuterContextInfo   []byte
	InfoJSON           []byte
	CreatedAt          int64
}

type OrphanScheduledKey struct {
	BridgeID           networkid.BridgeID
	UserLoginID        networkid.UserLoginID
	RevealKeyID        string
	Kind               OrphanScheduledKeyKind
	ChatJID            types.JID
	SenderJID          types.JID
	IsFromMe           bool
	RevealKey          []byte
	Status             string
	ScheduledTimestamp int64
	CreatedAt          int64
}

type ScheduledMessageQuery struct {
	BridgeID networkid.BridgeID
	*dbutil.Database
}

const (
	upsertPendingScheduledMessageQuery = `
		INSERT INTO whatsapp_pending_scheduled_message (
			bridge_id, user_login_id, reveal_key_id, chat_jid, sender_jid, message_id,
			is_from_me, scheduled_ts, reveal_key, payload, enc_iv, outer_context_info, info_json, created_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		ON CONFLICT (bridge_id, user_login_id, chat_jid, message_id) DO UPDATE SET
			reveal_key_id=excluded.reveal_key_id,
			sender_jid=excluded.sender_jid,
			is_from_me=excluded.is_from_me,
			scheduled_ts=CASE
				WHEN excluded.scheduled_ts > 0 THEN excluded.scheduled_ts
				ELSE whatsapp_pending_scheduled_message.scheduled_ts
			END,
			reveal_key=COALESCE(excluded.reveal_key, whatsapp_pending_scheduled_message.reveal_key),
			payload=excluded.payload,
			enc_iv=excluded.enc_iv,
			outer_context_info=COALESCE(excluded.outer_context_info, whatsapp_pending_scheduled_message.outer_context_info),
			info_json=excluded.info_json,
			created_at=excluded.created_at
	`
	getPendingScheduledMessagesByRKIDQuery = `
		SELECT
			bridge_id, user_login_id, reveal_key_id, chat_jid, sender_jid, message_id,
			is_from_me, scheduled_ts, reveal_key, payload, enc_iv, outer_context_info, info_json, created_at
		FROM whatsapp_pending_scheduled_message
		WHERE bridge_id=$1 AND user_login_id=$2 AND reveal_key_id=$3
	`
	getPendingScheduledMessageByMsgIDQuery = `
		SELECT
			bridge_id, user_login_id, reveal_key_id, chat_jid, sender_jid, message_id,
			is_from_me, scheduled_ts, reveal_key, payload, enc_iv, outer_context_info, info_json, created_at
		FROM whatsapp_pending_scheduled_message
		WHERE bridge_id=$1 AND user_login_id=$2 AND chat_jid=$3 AND message_id=$4
	`
	deletePendingScheduledMessageQuery = `
		DELETE FROM whatsapp_pending_scheduled_message
		WHERE bridge_id=$1 AND user_login_id=$2 AND chat_jid=$3 AND message_id=$4
	`
	prunePendingScheduledMessagesQuery = `
		DELETE FROM whatsapp_pending_scheduled_message
		WHERE bridge_id=$1 AND user_login_id=$2
			AND ((scheduled_ts > 0 AND scheduled_ts < $3) OR (scheduled_ts <= 0 AND created_at < $3))
	`
	upsertOrphanScheduledKeyQuery = `
		INSERT INTO whatsapp_scheduled_reveal_key (
			bridge_id, user_login_id, reveal_key_id, kind, chat_jid, sender_jid, is_from_me, reveal_key, status, scheduled_ts, created_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (bridge_id, user_login_id, reveal_key_id, kind) DO UPDATE SET
			chat_jid=excluded.chat_jid,
			sender_jid=excluded.sender_jid,
			is_from_me=excluded.is_from_me,
			reveal_key=COALESCE(excluded.reveal_key, whatsapp_scheduled_reveal_key.reveal_key),
			status=excluded.status,
			scheduled_ts=CASE
				WHEN excluded.scheduled_ts > 0 THEN excluded.scheduled_ts
				ELSE whatsapp_scheduled_reveal_key.scheduled_ts
			END,
			created_at=excluded.created_at
	`
	getOrphanScheduledKeyQuery = `
		SELECT bridge_id, user_login_id, reveal_key_id, kind, chat_jid, sender_jid, is_from_me, reveal_key, status, scheduled_ts, created_at
		FROM whatsapp_scheduled_reveal_key
		WHERE bridge_id=$1 AND user_login_id=$2 AND reveal_key_id=$3 AND kind=$4
	`
	deleteOrphanScheduledKeyQuery = `
		DELETE FROM whatsapp_scheduled_reveal_key
		WHERE bridge_id=$1 AND user_login_id=$2 AND reveal_key_id=$3 AND kind=$4
	`
	pruneOrphanScheduledKeysQuery = `
		DELETE FROM whatsapp_scheduled_reveal_key
		WHERE bridge_id=$1 AND user_login_id=$2
			AND ((scheduled_ts > 0 AND scheduled_ts < $3) OR (scheduled_ts <= 0 AND created_at < $3))
	`
)

func nonEmptyBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return b
}

func scanPendingScheduledMessage(row dbutil.Scannable) (*PendingScheduledMessage, error) {
	var msg PendingScheduledMessage
	var chatStr, senderStr string
	err := row.Scan(
		&msg.BridgeID, &msg.UserLoginID, &msg.RevealKeyID, &chatStr, &senderStr, &msg.MessageID,
		&msg.IsFromMe, &msg.ScheduledTimestamp, &msg.RevealKey, &msg.Payload, &msg.EncIV, &msg.OuterContextInfo, &msg.InfoJSON, &msg.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	if chatStr != "" {
		msg.ChatJID, err = types.ParseJID(chatStr)
		if err != nil {
			return nil, err
		}
	}
	if senderStr != "" {
		msg.SenderJID, err = types.ParseJID(senderStr)
		if err != nil {
			return nil, err
		}
	}
	return &msg, nil
}

func (sq *ScheduledMessageQuery) PutPending(ctx context.Context, msg *PendingScheduledMessage) error {
	msg.BridgeID = sq.BridgeID
	msg.ChatJID = msg.ChatJID.ToNonAD()
	_, err := sq.Exec(
		ctx, upsertPendingScheduledMessageQuery,
		msg.BridgeID, msg.UserLoginID, msg.RevealKeyID, msg.ChatJID.String(), msg.SenderJID.String(), msg.MessageID,
		msg.IsFromMe, msg.ScheduledTimestamp, nonEmptyBytes(msg.RevealKey), msg.Payload, nonEmptyBytes(msg.EncIV), nonEmptyBytes(msg.OuterContextInfo), msg.InfoJSON, msg.CreatedAt,
	)
	return err
}

func (sq *ScheduledMessageQuery) GetPendingByRevealKeyID(ctx context.Context, loginID networkid.UserLoginID, revealKeyID string) ([]*PendingScheduledMessage, error) {
	rows, err := sq.Query(ctx, getPendingScheduledMessagesByRKIDQuery, sq.BridgeID, loginID, revealKeyID)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = rows.Close()
	}()
	var result []*PendingScheduledMessage
	for rows.Next() {
		msg, scanErr := scanPendingScheduledMessage(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		result = append(result, msg)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func (sq *ScheduledMessageQuery) GetPendingByMessageID(ctx context.Context, loginID networkid.UserLoginID, chatJID types.JID, messageID types.MessageID) (*PendingScheduledMessage, error) {
	msg, err := scanPendingScheduledMessage(sq.QueryRow(ctx, getPendingScheduledMessageByMsgIDQuery, sq.BridgeID, loginID, chatJID.ToNonAD().String(), messageID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return msg, err
}

func (sq *ScheduledMessageQuery) DeletePending(ctx context.Context, loginID networkid.UserLoginID, chatJID types.JID, messageID types.MessageID) error {
	_, err := sq.Exec(ctx, deletePendingScheduledMessageQuery, sq.BridgeID, loginID, chatJID.ToNonAD().String(), messageID)
	return err
}

func (sq *ScheduledMessageQuery) PutOrphanKey(ctx context.Context, key *OrphanScheduledKey) error {
	key.BridgeID = sq.BridgeID
	key.ChatJID = key.ChatJID.ToNonAD()
	_, err := sq.Exec(
		ctx, upsertOrphanScheduledKeyQuery,
		key.BridgeID, key.UserLoginID, key.RevealKeyID, string(key.Kind), key.ChatJID.String(), key.SenderJID.String(),
		key.IsFromMe, nonEmptyBytes(key.RevealKey), key.Status, key.ScheduledTimestamp, key.CreatedAt,
	)
	return err
}

func (sq *ScheduledMessageQuery) GetOrphanKey(ctx context.Context, loginID networkid.UserLoginID, revealKeyID string, kind OrphanScheduledKeyKind) (*OrphanScheduledKey, error) {
	var key OrphanScheduledKey
	var kindStr, chatStr, senderStr string
	err := sq.QueryRow(ctx, getOrphanScheduledKeyQuery, sq.BridgeID, loginID, revealKeyID, string(kind)).Scan(
		&key.BridgeID, &key.UserLoginID, &key.RevealKeyID, &kindStr, &chatStr, &senderStr, &key.IsFromMe,
		&key.RevealKey, &key.Status, &key.ScheduledTimestamp, &key.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	key.Kind = OrphanScheduledKeyKind(kindStr)
	if chatStr != "" {
		key.ChatJID, err = types.ParseJID(chatStr)
		if err != nil {
			return nil, err
		}
	}
	if senderStr != "" {
		key.SenderJID, err = types.ParseJID(senderStr)
		if err != nil {
			return nil, err
		}
	}
	return &key, nil
}

func (sq *ScheduledMessageQuery) DeleteOrphanKey(ctx context.Context, loginID networkid.UserLoginID, revealKeyID string, kind OrphanScheduledKeyKind) error {
	_, err := sq.Exec(ctx, deleteOrphanScheduledKeyQuery, sq.BridgeID, loginID, revealKeyID, string(kind))
	return err
}

func (sq *ScheduledMessageQuery) PruneExpired(ctx context.Context, loginID networkid.UserLoginID, cutoffUnix int64) error {
	if _, err := sq.Exec(ctx, prunePendingScheduledMessagesQuery, sq.BridgeID, loginID, cutoffUnix); err != nil {
		return err
	}
	_, err := sq.Exec(ctx, pruneOrphanScheduledKeysQuery, sq.BridgeID, loginID, cutoffUnix)
	return err
}
