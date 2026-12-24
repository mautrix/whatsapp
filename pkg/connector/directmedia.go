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

package connector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/jsontime"
	"go.mau.fi/util/ptr"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/mediaproxy"

	"go.mau.fi/mautrix-whatsapp/pkg/connector/wadb"
	"go.mau.fi/mautrix-whatsapp/pkg/msgconv"
	"go.mau.fi/mautrix-whatsapp/pkg/waid"
)

var _ bridgev2.DirectMediableNetwork = (*WhatsAppConnector)(nil)

func (wa *WhatsAppConnector) SetUseDirectMedia() {
	wa.MsgConv.DirectMedia = true
}

var ErrReloadNeeded = mautrix.RespError{
	ErrCode:    "COM.BEEPER.MEDIA_RELOAD_NEEDED",
	Err:        "Media is no longer available on WhatsApp servers and must be re-requested from your phone",
	StatusCode: http.StatusNotFound,
}

func (wa *WhatsAppConnector) Download(ctx context.Context, mediaID networkid.MediaID, params map[string]string) (mediaproxy.GetMediaResponse, error) {
	parsedID, err := waid.ParseMediaID(mediaID)
	if err != nil {
		return nil, err
	}
	log := zerolog.Ctx(ctx).With().Any("parsed_media_id", parsedID).Logger()
	ctx = log.WithContext(ctx)
	if parsedID.Message != nil {
		return wa.downloadMessageDirectMedia(ctx, parsedID, params)
	} else if parsedID.Avatar != nil {
		return wa.downloadAvatarDirectMedia(ctx, parsedID, params)
	} else if parsedID.Sticker != nil {
		return wa.downloadStickerDirectMedia(ctx, parsedID, params)
	} else {
		return nil, fmt.Errorf("unexpected media ID parsing result")
	}
}

func (wa *WhatsAppConnector) downloadAvatarDirectMedia(ctx context.Context, parsedID *waid.ParsedMediaID, params map[string]string) (mediaproxy.GetMediaResponse, error) {
	ul := wa.Bridge.GetCachedUserLoginByID(parsedID.UserLogin)
	if ul == nil {
		return nil, fmt.Errorf("%w: user login %s not found", bridgev2.ErrNotLoggedIn, parsedID.UserLogin)
	}
	waClient := ul.Client.(*WhatsAppClient)
	if waClient.Client == nil {
		return nil, fmt.Errorf("no WhatsApp client found on login %s", parsedID.UserLogin)
	}
	waClient.avatarLock.Lock(parsedID.Avatar.TargetJID)
	defer waClient.avatarLock.Unlock(parsedID.Avatar.TargetJID)
	cachedInfo, err := wa.DB.AvatarCache.Get(ctx, parsedID.Avatar.TargetJID, parsedID.Avatar.AvatarID)
	if err != nil {
		return nil, fmt.Errorf("failed to get avatar cache entry: %w", err)
	}
	if cachedInfo.IsGone() {
		return nil, mautrix.MNotFound.WithMessage("Avatar is no longer available (cached response)")
	} else if cachedInfo.Expired() {
		zerolog.Ctx(ctx).Debug().
			Str("avatar_id", parsedID.Avatar.AvatarID).
			Msg("Refreshing avatar URL from WhatsApp servers")
		avatar, err := waClient.Client.GetProfilePictureInfo(ctx, parsedID.Avatar.TargetJID, &whatsmeow.GetProfilePictureParams{
			IsCommunity: parsedID.Avatar.Community,
		})
		if errors.Is(err, whatsmeow.ErrProfilePictureNotSet) ||
			errors.Is(err, whatsmeow.ErrProfilePictureUnauthorized) ||
			(err == nil && (avatar == nil || (avatar.ID != parsedID.Avatar.AvatarID && !parsedID.Avatar.IsRandom()))) {
			zerolog.Ctx(ctx).Debug().
				Err(err).
				Stringer("target_jid", parsedID.Avatar.TargetJID).
				Bool("is_community", parsedID.Avatar.Community).
				Str("wanted_avatar_id", parsedID.Avatar.AvatarID).
				Str("got_avatar_id", ptr.Val(avatar).ID).
				Msg("Avatar is no longer available")
			var goneExpiry jsontime.Unix
			if parsedID.Avatar.IsRandom() {
				goneExpiry = jsontime.U(time.Now().Add(7 * 24 * time.Hour))
			}
			err = wa.DB.AvatarCache.Put(ctx, &wadb.AvatarCacheEntry{
				EntityJID: parsedID.Avatar.TargetJID,
				AvatarID:  parsedID.Avatar.AvatarID,
				Expiry:    goneExpiry,
				Gone:      true,
			})
			if err != nil {
				zerolog.Ctx(ctx).Warn().Err(err).
					Str("avatar_id", parsedID.Avatar.AvatarID).
					Msg("Failed to mark avatar as gone in cache")
			}
			return nil, mautrix.MNotFound.WithMessage("Avatar is no longer available")
		} else if err != nil {
			return nil, mautrix.MUnknown.WithMessage("failed to refresh avatar url: %w", err).WithCanRetry(true)
		}
		cachedInfo = avatarInfoToCacheEntry(ctx, parsedID.Avatar.TargetJID, avatar)
		err = wa.DB.AvatarCache.Put(ctx, cachedInfo)
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).
				Str("avatar_id", avatar.ID).
				Msg("Failed to update avatar cache entry")
		}
		if cachedInfo.AvatarID != parsedID.Avatar.AvatarID {
			cachedInfo.AvatarID = parsedID.Avatar.AvatarID
			err = wa.DB.AvatarCache.Put(ctx, cachedInfo)
			if err != nil {
				zerolog.Ctx(ctx).Warn().Err(err).
					Str("avatar_id", parsedID.Avatar.AvatarID).
					Msg("Failed to update avatar cache entry")
			}
		}
	}
	return &mediaproxy.GetMediaResponseFile{
		Callback: func(w *os.File) (*mediaproxy.FileMeta, error) {
			return &mediaproxy.FileMeta{}, waClient.Client.DownloadMediaWithOnlyPathToFile(ctx, cachedInfo.DirectPath, w)
		},
	}, nil
}

func (wa *WhatsAppConnector) downloadStickerDirectMedia(ctx context.Context, parsedID *waid.ParsedMediaID, params map[string]string) (mediaproxy.GetMediaResponse, error) {
	ul := wa.Bridge.GetCachedUserLoginByID(parsedID.UserLogin)
	if ul == nil {
		return nil, fmt.Errorf("%w: user login %s not found", bridgev2.ErrNotLoggedIn, parsedID.UserLogin)
	}
	waClient := ul.Client.(*WhatsAppClient)
	if waClient.Client == nil {
		return nil, fmt.Errorf("no WhatsApp client found on login %s", parsedID.UserLogin)
	}
	sticker, err := wa.MsgConv.GetCachedSticker(ctx, waClient.Client, parsedID.Sticker.PackID, parsedID.Sticker.FileHash)
	var httpErr whatsmeow.DownloadHTTPError
	if errors.As(err, &httpErr) {
		switch httpErr.StatusCode {
		case http.StatusNotFound, http.StatusGone:
			return nil, mautrix.MNotFound.WithMessage("Sticker pack not found")
		case http.StatusUnauthorized, http.StatusForbidden:
			return nil, mautrix.MForbidden.WithMessage("WhatsApp denied access to the sticker pack")
		case http.StatusTooManyRequests:
			return nil, mautrix.MLimitExceeded.WithMessage("Rate limited by WhatsApp while fetching the sticker pack").WithCanRetry(true)
		default:
			return nil, mautrix.MUnknown.WithMessage("WhatsApp returned HTTP %d while fetching the sticker pack", httpErr.StatusCode).WithStatus(http.StatusBadGateway).WithCanRetry(true)
		}
	} else if err != nil {
		return nil, err
	} else if sticker == nil {
		return nil, mautrix.MNotFound.WithMessage("Sticker not found in pack")
	}
	return wa.makeDirectMediaResponse(ctx, waClient, sticker, sticker.MimeType, "", nil, params)
}

func (wa *WhatsAppConnector) downloadMessageDirectMedia(ctx context.Context, parsedID *waid.ParsedMediaID, params map[string]string) (mediaproxy.GetMediaResponse, error) {
	msg, err := wa.Bridge.DB.Message.GetPartByID(ctx, parsedID.UserLogin, parsedID.Message.String(), parsedID.PartID)
	if err == nil && msg == nil && parsedID.Message.Chat.Server == types.HiddenUserServer && parsedID.Message.Sender.Server == types.DefaultUserServer {
		msg, err = wa.getDirectMediaMessageWithLIDSender(ctx, parsedID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get message: %w", err)
	} else if msg == nil {
		return nil, fmt.Errorf("message not found")
	}
	dmm := msg.Metadata.(*waid.MessageMetadata).DirectMediaMeta
	if dmm == nil {
		return nil, fmt.Errorf("message does not have direct media metadata")
	}
	var keys *msgconv.FailedMediaKeys
	err = json.Unmarshal(dmm, &keys)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal media keys: %w", err)
	}
	if version := parsedID.Message.Version; len(version) > 0 && !bytes.Equal(version, keys.EncSHA256) && !bytes.Equal(version, keys.SHA256) {
		return nil, mautrix.MNotFound.WithMessage("Version mismatch, media was likely replaced")
	}
	var ul *bridgev2.UserLogin
	if parsedID.UserLogin != "" {
		ul = wa.Bridge.GetCachedUserLoginByID(parsedID.UserLogin)
	} else {
		logins, err := wa.Bridge.GetUserLoginsInPortal(ctx, msg.Room)
		if err != nil {
			return nil, fmt.Errorf("failed to get user logins in portal: %w", err)
		}
		for _, login := range logins {
			if login.Client.IsLoggedIn() {
				ul = login
				break
			}
		}
	}
	if ul == nil || !ul.Client.IsLoggedIn() {
		return nil, bridgev2.ErrNotLoggedIn
	}
	waClient := ul.Client.(*WhatsAppClient)
	if waClient.Client == nil {
		return nil, fmt.Errorf("no WhatsApp client found on login")
	}
	retryKeys := keys
	if msg.PartID != "" {
		retryKeys = nil
	}
	return wa.makeDirectMediaResponse(ctx, waClient, keys, keys.MimeType, msg.ID, retryKeys, params)
}

func (wa *WhatsAppConnector) getDirectMediaMessageWithLIDSender(ctx context.Context, parsedID *waid.ParsedMediaID) (*database.Message, error) {
	lid, err := wa.DeviceStore.LIDMap.GetLIDForPN(ctx, parsedID.Message.Sender)
	if err != nil {
		return nil, fmt.Errorf("failed to get LID for sender: %w", err)
	} else if lid.IsEmpty() {
		return nil, nil
	}
	return wa.Bridge.DB.Message.GetPartByID(ctx, parsedID.UserLogin, waid.MakeMessageID(parsedID.Message.Chat, lid, parsedID.Message.ID), parsedID.PartID)
}

func (wa *WhatsAppConnector) makeDirectMediaResponse(
	ctx context.Context,
	waClient *WhatsAppClient,
	dm whatsmeow.DownloadableMessage,
	mimeType string,
	msgID networkid.MessageID,
	keys *msgconv.FailedMediaKeys,
	params map[string]string,
) (mediaproxy.GetMediaResponse, error) {
	if mediaType, mediaParams, err := mime.ParseMediaType(mimeType); err != nil {
		mimeType = ""
	} else {
		mimeType = mime.FormatMediaType(mediaType, mediaParams)
	}
	return &mediaproxy.GetMediaResponseFile{
		Callback: func(f *os.File) (*mediaproxy.FileMeta, error) {
			log := zerolog.Ctx(ctx)
			err := waClient.Client.DownloadToFile(ctx, dm, f)
			if keys != nil && (errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410) || errors.Is(err, whatsmeow.ErrNoURLPresent) || errors.Is(err, whatsmeow.ErrInvalidMediaEncSHA256)) {
				val := params["com.beeper.interactive_download_request"]
				if val == "false" || (!wa.Config.DirectMediaAutoRequest && val != "true") {
					return nil, ErrReloadNeeded
				}
				log.Trace().Msg("Media not found for direct download, requesting and waiting")
				err = waClient.requestAndWaitDirectMedia(ctx, msgID, keys)
				if err != nil {
					log.Trace().Err(err).Msg("Failed to wait for media for direct download")
					return nil, err
				}
				log.Trace().Msg("Retrying download after successful retry")
				if _, err = f.Seek(0, io.SeekStart); err != nil {
					return nil, fmt.Errorf("failed to seek to start of media file: %w", err)
				} else if err = f.Truncate(0); err != nil {
					return nil, fmt.Errorf("failed to truncate media file: %w", err)
				}
				err = waClient.Client.DownloadToFile(ctx, keys, f)
			}
			if errors.Is(err, whatsmeow.ErrInvalidMediaSHA256) {
				zerolog.Ctx(ctx).Warn().Err(err).Msg("Mismatching media checksums in message. Ignoring because WhatsApp seems to ignore them too")
			} else if errors.Is(err, whatsmeow.ErrInvalidMediaEncSHA256) {
				return nil, mautrix.MNotFound.WithMessage("Media on WhatsApp servers doesn't match the message")
			} else if errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410) {
				return nil, mautrix.MNotFound.WithMessage("Media is no longer available on WhatsApp servers")
			} else if err != nil {
				return nil, err
			}

			if mimeType == "application/was" {
				if stat, err := f.Stat(); err != nil {
					return nil, fmt.Errorf("failed to stat sticker zip: %w", err)
				} else if data, _, err := msgconv.ExtractAnimatedSticker(f, stat.Size()); err != nil {
					return nil, fmt.Errorf("failed to extract animated sticker: %w", err)
				} else if _, err := f.WriteAt(data, 0); err != nil {
					return nil, fmt.Errorf("failed to write animated sticker to file: %w", err)
				} else if err := f.Truncate(int64(len(data))); err != nil {
					return nil, fmt.Errorf("failed to truncate animated sticker file: %w", err)
				}
				mimeType = "video/lottie+json"
			}

			return &mediaproxy.FileMeta{
				ContentType: mimeType,
			}, nil
		},
	}, nil
}

const directMediaRetryTimeout = 30 * time.Second

type directMediaRetry struct {
	sync.Mutex
	resultURL   string
	done        chan struct{}
	completed   bool
	requested   bool
	requestedAt time.Time
	waiters     int
	resultType  waMmsRetry.MediaRetryNotification_ResultType
	decryptFail bool
}

func (wa *WhatsAppClient) acquireDirectMediaRetry(msgID networkid.MessageID) *directMediaRetry {
	wa.directMediaLock.Lock()
	defer wa.directMediaLock.Unlock()
	retry, ok := wa.directMediaRetries[msgID]
	if !ok {
		retry = &directMediaRetry{
			done: make(chan struct{}),
		}
		wa.directMediaRetries[msgID] = retry
	}
	retry.waiters++
	return retry
}

func (wa *WhatsAppClient) releaseDirectMediaRetry(msgID networkid.MessageID, state *directMediaRetry) {
	wa.directMediaLock.Lock()
	defer wa.directMediaLock.Unlock()
	state.waiters--
	if state.waiters == 0 && wa.directMediaRetries[msgID] == state {
		delete(wa.directMediaRetries, msgID)
	}
}

func (wa *WhatsAppClient) popDirectMediaRetry(msgID networkid.MessageID) *directMediaRetry {
	wa.directMediaLock.Lock()
	defer wa.directMediaLock.Unlock()
	retry, ok := wa.directMediaRetries[msgID]
	if ok {
		delete(wa.directMediaRetries, msgID)
	}
	return retry
}

func (wa *WhatsAppClient) requestAndWaitDirectMedia(ctx context.Context, rawMsgID networkid.MessageID, keys *msgconv.FailedMediaKeys) error {
	state := wa.acquireDirectMediaRetry(rawMsgID)
	defer wa.releaseDirectMediaRetry(rawMsgID, state)
	if err := wa.requestDirectMedia(ctx, state, rawMsgID, keys.Key); err != nil {
		return err
	}
	select {
	case <-state.done:
		if state.resultURL != "" {
			keys.DirectPath = state.resultURL
			return nil
		}
		if state.decryptFail {
			return mautrix.MNotFound.WithMessage("Unable to retrieve media: failed to decrypt the media retry notification from your phone.")
		}
		switch state.resultType {
		case waMmsRetry.MediaRetryNotification_NOT_FOUND:
			return mautrix.MNotFound.WithMessage("This media was not found on your phone.")
		case waMmsRetry.MediaRetryNotification_DECRYPTION_ERROR:
			return mautrix.MNotFound.WithMessage("Unable to retrieve media: phone reported a decryption error. The original message may have been deleted.")
		case waMmsRetry.MediaRetryNotification_GENERAL_ERROR:
			return mautrix.MNotFound.WithMessage("Unable to retrieve media: phone returned an error. Please ensure your phone is connected to the internet and WhatsApp is running.").WithCanRetry(true)
		default:
			return mautrix.MNotFound.WithMessage(fmt.Sprintf("Unable to retrieve media: phone returned error code %d", state.resultType)).WithCanRetry(true)
		}
	case <-time.After(directMediaRetryTimeout):
		return mautrix.MNotFound.WithMessage("Phone did not respond in time. Please ensure your phone is connected to the internet and WhatsApp is open.").WithStatus(http.StatusGatewayTimeout).WithCanRetry(true)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (wa *WhatsAppClient) requestDirectMedia(ctx context.Context, state *directMediaRetry, rawMsgID networkid.MessageID, key []byte) error {
	state.Lock()
	defer state.Unlock()
	if state.completed {
		return nil
	}
	if !state.requested || time.Since(state.requestedAt) >= directMediaRetryTimeout {
		zerolog.Ctx(ctx).Debug().Msg("Sending request for missing media in direct download")
		err := wa.sendMediaRequestDirect(ctx, rawMsgID, key)
		if err != nil {
			return fmt.Errorf("failed to send media retry request: %w", err)
		}
		state.requested = true
		state.requestedAt = time.Now()
	} else {
		zerolog.Ctx(ctx).Debug().Msg("Media retry request already sent previously, just waiting for response")
	}
	return nil
}

func (wa *WhatsAppClient) receiveDirectMediaRetry(ctx context.Context, msg *database.Message, retry *events.MediaRetry) {
	state := wa.popDirectMediaRetry(msg.ID)
	if state != nil {
		state.Lock()
		defer func() {
			state.completed = true
			close(state.done)
			state.Unlock()
		}()
	}
	log := zerolog.Ctx(ctx)
	var keys msgconv.FailedMediaKeys
	err := json.Unmarshal(msg.Metadata.(*waid.MessageMetadata).DirectMediaMeta, &keys)
	if err != nil {
		log.Err(err).Msg("Failed to parse direct media metadata for media retry")
		return
	}
	retryData, err := whatsmeow.DecryptMediaRetryNotification(retry, keys.Key)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to decrypt media retry notification")
		if state != nil {
			state.decryptFail = true
		}
		return
	}
	if state != nil {
		state.resultType = retryData.GetResult()
	}
	if retryData.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS {
		errorName := waMmsRetry.MediaRetryNotification_ResultType_name[int32(retryData.GetResult())]
		if retryData.GetDirectPath() == "" {
			log.Warn().Str("error_name", errorName).Msg("Got error response in media retry notification")
			log.Debug().Any("error_content", retryData).Msg("Full error response content")
			return
		}
		log.Debug().Msg("Got error response in media retry notification, but response also contains a new download URL")
	}
	keys.DirectPath = retryData.GetDirectPath()
	msg.Metadata.(*waid.MessageMetadata).DirectMediaMeta, err = json.Marshal(keys)
	if err != nil {
		log.Err(err).Msg("Failed to marshal updated direct media metadata")
	} else if err = wa.Main.Bridge.DB.Message.Update(ctx, msg); err != nil {
		log.Err(err).Msg("Failed to update message with new direct media metadata")
	}
	if state != nil {
		state.resultURL = retryData.GetDirectPath()
	}
}
