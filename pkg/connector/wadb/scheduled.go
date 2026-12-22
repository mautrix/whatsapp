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

	"go.mau.fi/util/dbutil"
	"go.mau.fi/whatsmeow/types"
	"maunium.net/go/mautrix/bridgev2/networkid"
)

type OrphanScheduledKeyKind string

const (
	OrphanScheduledKeyReveal        OrphanScheduledKeyKind = "reveal"
	OrphanScheduledKeyPost          OrphanScheduledKeyKind = "post"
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

func (m *PendingScheduledMessage) Scan(row dbutil.Scannable) (*PendingScheduledMessage, error) {
	return dbutil.ValueOrErr(m, row.Scan(
		&m.BridgeID, &m.UserLoginID, &m.RevealKeyID, &m.ChatJID, &m.SenderJID, &m.MessageID,
		&m.IsFromMe, &m.ScheduledTimestamp, &m.RevealKey, &m.Payload, &m.EncIV, &m.OuterContextInfo, &m.InfoJSON, &m.CreatedAt,
	))
}

func (m *PendingScheduledMessage) sqlVariables() []any {
	return []any{
		m.BridgeID, m.UserLoginID, m.RevealKeyID, m.ChatJID.ToNonAD(), m.SenderJID, m.MessageID,
		m.IsFromMe, m.ScheduledTimestamp, nonEmptyBytes(m.RevealKey), m.Payload, nonEmptyBytes(m.EncIV), nonEmptyBytes(m.OuterContextInfo), m.InfoJSON, m.CreatedAt,
	}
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

func (k *OrphanScheduledKey) Scan(row dbutil.Scannable) (*OrphanScheduledKey, error) {
	return dbutil.ValueOrErr(k, row.Scan(
		&k.BridgeID, &k.UserLoginID, &k.RevealKeyID, &k.Kind, &k.ChatJID, &k.SenderJID, &k.IsFromMe,
		&k.RevealKey, &k.Status, &k.ScheduledTimestamp, &k.CreatedAt,
	))
}

func (k *OrphanScheduledKey) sqlVariables() []any {
	return []any{
		k.BridgeID, k.UserLoginID, k.RevealKeyID, k.Kind, k.ChatJID.ToNonAD(), k.SenderJID,
		k.IsFromMe, nonEmptyBytes(k.RevealKey), k.Status, k.ScheduledTimestamp, k.CreatedAt,
	}
}

type ScheduledMessageQuery struct {
	BridgeID networkid.BridgeID
	pending  *dbutil.QueryHelper[*PendingScheduledMessage]
	orphan   *dbutil.QueryHelper[*OrphanScheduledKey]
}

func newScheduledMessageQuery(bridgeID networkid.BridgeID, db *dbutil.Database) *ScheduledMessageQuery {
	return &ScheduledMessageQuery{
		BridgeID: bridgeID,
		pending: dbutil.MakeQueryHelper(db, func(_ *dbutil.QueryHelper[*PendingScheduledMessage]) *PendingScheduledMessage {
			return &PendingScheduledMessage{}
		}),
		orphan: dbutil.MakeQueryHelper(db, func(_ *dbutil.QueryHelper[*OrphanScheduledKey]) *OrphanScheduledKey {
			return &OrphanScheduledKey{}
		}),
	}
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
		ORDER BY created_at ASC, message_id ASC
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

func (sq *ScheduledMessageQuery) PutPending(ctx context.Context, msg *PendingScheduledMessage) error {
	msg.BridgeID = sq.BridgeID
	msg.ChatJID = msg.ChatJID.ToNonAD()
	return sq.pending.Exec(ctx, upsertPendingScheduledMessageQuery, msg.sqlVariables()...)
}

func (sq *ScheduledMessageQuery) GetPendingByRevealKeyID(ctx context.Context, loginID networkid.UserLoginID, revealKeyID string) ([]*PendingScheduledMessage, error) {
	return sq.pending.QueryMany(ctx, getPendingScheduledMessagesByRKIDQuery, sq.BridgeID, loginID, revealKeyID)
}

func (sq *ScheduledMessageQuery) GetPendingByMessageID(ctx context.Context, loginID networkid.UserLoginID, chatJID types.JID, messageID types.MessageID) (*PendingScheduledMessage, error) {
	return sq.pending.QueryOne(ctx, getPendingScheduledMessageByMsgIDQuery, sq.BridgeID, loginID, chatJID.ToNonAD(), messageID)
}

func (sq *ScheduledMessageQuery) DeletePending(ctx context.Context, loginID networkid.UserLoginID, chatJID types.JID, messageID types.MessageID) error {
	return sq.pending.Exec(ctx, deletePendingScheduledMessageQuery, sq.BridgeID, loginID, chatJID.ToNonAD(), messageID)
}

func (sq *ScheduledMessageQuery) PutOrphanKey(ctx context.Context, key *OrphanScheduledKey) error {
	key.BridgeID = sq.BridgeID
	key.ChatJID = key.ChatJID.ToNonAD()
	return sq.orphan.Exec(ctx, upsertOrphanScheduledKeyQuery, key.sqlVariables()...)
}

func (sq *ScheduledMessageQuery) GetOrphanKey(ctx context.Context, loginID networkid.UserLoginID, revealKeyID string, kind OrphanScheduledKeyKind) (*OrphanScheduledKey, error) {
	return sq.orphan.QueryOne(ctx, getOrphanScheduledKeyQuery, sq.BridgeID, loginID, revealKeyID, kind)
}

func (sq *ScheduledMessageQuery) DeleteOrphanKey(ctx context.Context, loginID networkid.UserLoginID, revealKeyID string, kind OrphanScheduledKeyKind) error {
	return sq.orphan.Exec(ctx, deleteOrphanScheduledKeyQuery, sq.BridgeID, loginID, revealKeyID, kind)
}

func (sq *ScheduledMessageQuery) PruneExpired(ctx context.Context, loginID networkid.UserLoginID, cutoffUnix int64) error {
	if err := sq.pending.Exec(ctx, prunePendingScheduledMessagesQuery, sq.BridgeID, loginID, cutoffUnix); err != nil {
		return err
	}
	return sq.orphan.Exec(ctx, pruneOrphanScheduledKeysQuery, sq.BridgeID, loginID, cutoffUnix)
}
