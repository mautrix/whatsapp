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

package waid

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/util/exerrors"
	"go.mau.fi/util/jsontime"
	"go.mau.fi/util/random"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
)

type UserLoginMetadata struct {
	WADeviceID      uint16        `json:"wa_device_id"`
	PhoneLastSeen   jsontime.Unix `json:"phone_last_seen"`
	PhoneLastPinged jsontime.Unix `json:"phone_last_pinged"`
	Timezone        string        `json:"timezone"`
	PushKeys        *PushKeys     `json:"push_keys,omitempty"`
	APNSEncPubKey   []byte        `json:"apns_enc_pubkey,omitempty"`
	APNSEncPrivKey  []byte        `json:"apns_enc_privkey,omitempty"`
	LoggedInAt      jsontime.Unix `json:"logged_in_at,omitzero"`

	AppStateRecoveryAttempted map[appstate.WAPatchName]time.Time `json:"app_state_recovery_attempted,omitempty"`
	WASAResynced              bool                               `json:"wasa_resynced,omitzero"`

	HistorySyncPortalsNeedCreating bool      `json:"history_sync_portals_need_creating,omitzero"`
	ReachoutTimelockUntil          time.Time `json:"reachout_timelock_until,omitzero"`

	PreviousOwnLIDs []types.JID `json:"previous_own_lids,omitempty"`

	Blocklist *types.Blocklist `json:"blocklist,omitempty"`

	MData json.RawMessage `json:"mdata,omitempty"`
}

type PushKeys struct {
	P256DH  []byte `json:"p256dh"`
	Auth    []byte `json:"auth"`
	Private []byte `json:"private"`
}

func (m *UserLoginMetadata) GeneratePushKeys() {
	privateKey := exerrors.Must(ecdh.P256().GenerateKey(rand.Reader))
	m.PushKeys = &PushKeys{
		P256DH:  privateKey.Public().(*ecdh.PublicKey).Bytes(),
		Auth:    random.Bytes(16),
		Private: privateKey.Bytes(),
	}
}

func parseFixedOffsetTimezone(tz string) *time.Location {
	rest, ok := strings.CutPrefix(tz, "GMT")
	if !ok {
		return nil
	}
	for _, layout := range []string{"-07:00", "-0700", "-07"} {
		t, err := time.Parse(layout, rest)
		if err != nil {
			continue
		}
		_, offset := t.Zone()
		if offset <= -24*3600 || offset >= 24*3600 {
			return nil
		}
		if layout != "-07" && rest[len(rest)-2] > '5' {
			return nil
		}
		return time.FixedZone(tz, offset)
	}
	return nil
}

func IsValidTimezoneSyntax(tz string) bool {
	if len(tz) == 0 || len(tz) > 64 || tz == "Local" || strings.HasPrefix(tz, "/") || strings.HasSuffix(tz, "/") || strings.Contains(tz, "//") || strings.Contains(tz, "..") {
		return false
	}
	if parseFixedOffsetTimezone(tz) != nil {
		return true
	}
	for i := 0; i < len(tz); i++ {
		c := tz[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '/' || c == '_' || c == '-' || c == '+') {
			return false
		}
	}
	return true
}

func parseTimezone(tz string) (*time.Location, error) {
	if tz == "" {
		return nil, nil
	}
	if !IsValidTimezoneSyntax(tz) {
		return nil, fmt.Errorf("invalid timezone %q", tz)
	}
	loc, err := time.LoadLocation(tz)
	if err == nil {
		return loc, nil
	}
	if fixed := parseFixedOffsetTimezone(tz); fixed != nil {
		return fixed, nil
	}
	return nil, err
}

func (m *UserLoginMetadata) LoadTimezone() (*time.Location, error) {
	if m == nil || m.Timezone == "" {
		return nil, nil
	}
	return parseTimezone(m.Timezone)
}

type MessageErrorType string

const (
	MsgNoError             MessageErrorType = ""
	MsgErrDecryptionFailed MessageErrorType = "decryption_failed"
	MsgErrMediaNotFound    MessageErrorType = "media_not_found"
)

type GroupInviteMeta struct {
	JID        types.JID `json:"jid"`
	Code       string    `json:"code"`
	Expiration int64     `json:"expiration,string"`
	Inviter    types.JID `json:"inviter"`

	GroupName     string `json:"group_name,omitempty"`
	IsParentGroup bool   `json:"is_parent_group,omitempty"`
}

type MessageMetadata struct {
	SenderDeviceID    uint16            `json:"sender_device_id,omitzero"`
	Error             MessageErrorType  `json:"error,omitempty"`
	BroadcastListJID  *types.JID        `json:"broadcast_list_jid,omitempty"`
	GroupInvite       *GroupInviteMeta  `json:"group_invite,omitempty"`
	FailedMediaMeta   json.RawMessage   `json:"media_meta,omitempty"`
	DirectMediaMeta   json.RawMessage   `json:"direct_media_meta,omitempty"`
	IsMatrixPoll      bool              `json:"is_matrix_poll,omitzero"`
	Edits             []types.MessageID `json:"edits,omitempty"`
	FromHistoryBundle bool              `json:"from_history_bundle,omitzero"`
}

func (mm *MessageMetadata) CopyFrom(other any) {
	otherMM := other.(*MessageMetadata)
	mm.SenderDeviceID = otherMM.SenderDeviceID
	mm.Error = otherMM.Error
	if otherMM.BroadcastListJID != nil {
		mm.BroadcastListJID = otherMM.BroadcastListJID
	}
	if otherMM.FailedMediaMeta != nil {
		mm.FailedMediaMeta = otherMM.FailedMediaMeta
	}
	if otherMM.DirectMediaMeta != nil {
		mm.DirectMediaMeta = otherMM.DirectMediaMeta
	}
	if otherMM.GroupInvite != nil {
		mm.GroupInvite = otherMM.GroupInvite
	}
	mm.IsMatrixPoll = mm.IsMatrixPoll || otherMM.IsMatrixPoll
}

type ReactionMetadata struct {
	SenderDeviceID uint16 `json:"sender_device_id,omitempty"`
}

type PortalMetadata struct {
	DisappearingTimerSetAt     int64                `json:"disappearing_timer_set_at,omitzero"`
	TopicID                    string               `json:"topic_id,omitempty"`
	LastSync                   jsontime.Unix        `json:"last_sync,omitzero"`
	CommunityAnnouncementGroup bool                 `json:"is_cag,omitzero"`
	AddressingMode             types.AddressingMode `json:"addressing_mode,omitempty"`
	LIDMigrationAttempted      bool                 `json:"lid_migration_attempted,omitzero"`
}

type GhostMetadata struct {
	LastSync jsontime.Unix `json:"last_sync,omitzero"`

	DirectAvatarURL string `json:"direct_avatar_url,omitempty"`
}
