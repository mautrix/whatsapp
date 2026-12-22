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
	"fmt"
	"strings"
	"unicode/utf8"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/id"
)

var _ bridgev2.ProfileUpdatingNetworkAPI = (*WhatsAppClient)(nil)

// maxPushNameLength is the longest name the WhatsApp apps accept for the own profile.
const maxPushNameLength = 25

// ownProfileSetter is the part of the whatsmeow client used to change the own profile.
type ownProfileSetter interface {
	SetGroupPhoto(ctx context.Context, jid types.JID, avatar []byte) (string, error)
	SendAppState(ctx context.Context, patch appstate.PatchInfo) error
}

type mediaDownloader func(ctx context.Context, uri id.ContentURIString) ([]byte, error)

type ownProfileResult struct {
	// AvatarID is the new picture ID, "remove" if the picture was removed, or empty if the avatar wasn't changed.
	AvatarID string
	// NameChanged is true if the push name was changed.
	NameChanged bool
}

func (wa *WhatsAppClient) UpdateProfile(ctx context.Context, params *bridgev2.ProfileUpdateParams) error {
	download := func(ctx context.Context, uri id.ContentURIString) ([]byte, error) {
		return wa.Main.Bridge.Bot.DownloadMedia(ctx, uri, nil)
	}
	res, err := updateOwnProfile(ctx, wa.Client, download, params)
	if res.AvatarID != "" {
		// WhatsApp doesn't always echo the change back to this device, so resync the own ghost
		// (and through it the remote profile in the bridge state) right away.
		go wa.syncGhost(wa.JID.ToNonAD(), "own profile update", &res.AvatarID)
	}
	return wrapWhatsAppError(err)
}

func updateOwnProfile(ctx context.Context, cli ownProfileSetter, download mediaDownloader, params *bridgev2.ProfileUpdateParams) (res ownProfileResult, err error) {
	if params == nil {
		return
	}
	var pushName string
	if params.Name != nil {
		pushName, err = validatePushName(*params.Name)
		if err != nil {
			return
		}
	}
	if params.Avatar != nil {
		var data []byte
		if *params.Avatar != "" {
			data, err = download(ctx, *params.Avatar)
			if err != nil {
				err = fmt.Errorf("failed to download avatar: %w", err)
				return
			}
			data, err = convertRoomAvatar(data)
			if err != nil {
				return
			}
		}
		// An empty JID targets the logged-in account instead of a group.
		res.AvatarID, err = cli.SetGroupPhoto(ctx, types.EmptyJID, data)
		if err != nil {
			return
		}
	}
	if params.Name != nil {
		// whatsmeow fetches the app state after sending, which dispatches events.PushNameSetting,
		// so the presence, contact store and own ghost are updated by the normal event handler.
		err = cli.SendAppState(ctx, appstate.BuildSettingPushName(pushName))
		if err != nil {
			err = fmt.Errorf("failed to set push name: %w", err)
			return
		}
		res.NameChanged = true
	}
	return
}

func validatePushName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", bridgev2.RespError(mautrix.MInvalidParam.WithMessage("WhatsApp requires a name"))
	} else if utf8.RuneCountInString(name) > maxPushNameLength {
		return "", bridgev2.RespError(mautrix.MInvalidParam.WithMessage(
			fmt.Sprintf("WhatsApp names can be at most %d characters", maxPushNameLength),
		))
	}
	return name, nil
}
