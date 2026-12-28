package connector

import (
	"bytes"
	"cmp"
	"compress/flate"
	"compress/zlib"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exerrors"
	"go.mau.fi/util/exmaps"
	"go.mau.fi/util/exslices"
	"go.mau.fi/util/ptr"
	"go.mau.fi/util/shape"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waGroupHistory"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-whatsapp/pkg/connector/wadb"
	"go.mau.fi/mautrix-whatsapp/pkg/waid"
)

var _ bridgev2.BackfillingNetworkAPI = (*WhatsAppClient)(nil)

func (wa *WhatsAppClient) historySyncLoop(ctx context.Context) {
	dispatchTimer := time.NewTimer(wa.Main.Config.HistorySync.DispatchWait)

	var timerPending atomic.Bool
	if !wa.isNewLogin && wa.UserLogin.Metadata.(*waid.UserLoginMetadata).HistorySyncPortalsNeedCreating {
		dispatchTimer.Reset(5 * time.Second)
		timerPending.Store(true)
	} else {
		dispatchTimer.Stop()
	}
	if wa.Client.ManualHistorySyncDownload {
		// Wake up the queue once to check if there are pending notifications
		select {
		case wa.historySyncWakeup <- struct{}{}:
		default:
		}
	}
	wa.UserLogin.Log.Debug().Msg("Starting history sync loops")
	// Separate loop for creating portals to ensure it doesn't block processing new history sync payloads.
	go func() {
		for {
			select {
			case <-dispatchTimer.C:
				timerPending.Store(false)
				wa.createPortalsFromHistorySync(ctx)
			case <-ctx.Done():
				wa.UserLogin.Log.Debug().Msg("Stopping portal creation history sync loop")
				return
			}
		}
	}()
	var lastFailedRowID, failedAttempts int
	for {
		var resetTimer, errored bool
		select {
		case <-wa.historySyncWakeup:
			dispatchTimer.Stop()
			notif, rowid, err := wa.Main.DB.HSNotif.GetNext(ctx, wa.UserLogin.ID)
			if err != nil {
				wa.UserLogin.Log.Err(err).Msg("Failed to get next history sync notification")
			} else if notif == nil {
				wa.UserLogin.Log.Debug().Msg("No more queued history sync notifications")
			} else {
				if rowid != lastFailedRowID {
					failedAttempts = 0
				}
				var badBlob bool
				resetTimer, errored, badBlob = wa.downloadAndSaveWAHistorySyncData(ctx, notif, rowid, failedAttempts)
				// Continue waking up the loop until all queued notifications are processed
				select {
				case wa.historySyncWakeup <- struct{}{}:
				default:
				}
				if badBlob {
					lastFailedRowID = rowid
					failedAttempts++
				} else {
					lastFailedRowID = 0
				}
				if errored {
					wa.UserLogin.Log.Debug().Msg("Temporarily stopping history sync loop after error")
					select {
					case <-time.After(1 * time.Minute):
					case <-ctx.Done():
						wa.UserLogin.Log.Debug().Msg("Stopping main history sync loop")
						return
					}
				}
			}
		case <-ctx.Done():
			wa.UserLogin.Log.Debug().Msg("Stopping main history sync loop")
			return
		}
		if resetTimer {
			timerPending.Store(true)
			wa.historySyncPortalLock.Lock()
			wa.historySyncPortalGen++
			if meta := wa.UserLogin.Metadata.(*waid.UserLoginMetadata); !meta.HistorySyncPortalsNeedCreating {
				meta.HistorySyncPortalsNeedCreating = true
				err := wa.UserLogin.Save(ctx)
				if err != nil {
					wa.UserLogin.Log.Err(err).Msg("Failed to save user login history sync portals need creating flag")
				}
			}
			wa.historySyncPortalLock.Unlock()
		}
		if timerPending.Load() {
			dispatchTimer.Reset(wa.Main.Config.HistorySync.DispatchWait)
		}
	}
}

func (wa *WhatsAppClient) saveWAHistorySyncNotification(ctx context.Context, evt *waE2E.HistorySyncNotification) {
	err := wa.Main.DB.HSNotif.Put(ctx, wa.UserLogin.ID, evt)
	if err != nil {
		wa.UserLogin.Log.Err(err).Msg("Failed to store history sync notification in queue")
		return
	}
	if evt.GetSyncType() == waE2E.HistorySyncType_ON_DEMAND {
		wa.markOnDemandHistorySyncRequestAnswered(evt.GetPeerDataRequestSessionID())
	}
	wa.UserLogin.Log.Debug().
		Stringer("sync_type", evt.GetSyncType()).
		Uint32("chunk_order", evt.GetChunkOrder()).
		Uint32("progress", evt.GetProgress()).
		Msg("Stored history sync notification in queue")
	select {
	case wa.historySyncWakeup <- struct{}{}:
	default:
	}
}

const maxHistorySyncDownloadAttempts = 10

func isCorruptHistorySyncBlob(err error) bool {
	if errors.Is(err, whatsmeow.ErrInvalidMediaHMAC) ||
		errors.Is(err, whatsmeow.ErrInvalidMediaEncSHA256) ||
		errors.Is(err, whatsmeow.ErrInvalidMediaSHA256) {
		return true
	}
	errStr := err.Error()
	if !strings.HasPrefix(errStr, "failed to decompress: ") && !strings.HasPrefix(errStr, "failed to prepare to decompress: ") {
		return false
	}
	var corruptErr flate.CorruptInputError
	return errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, zlib.ErrChecksum) ||
		errors.Is(err, zlib.ErrHeader) ||
		errors.Is(err, zlib.ErrDictionary) ||
		errors.As(err, &corruptErr)
}

func (wa *WhatsAppClient) downloadAndSaveWAHistorySyncData(ctx context.Context, evt *waE2E.HistorySyncNotification, rowid, failedAttempts int) (resetTimer, errored, badBlob bool) {
	log := wa.UserLogin.Log.With().
		Str("action", "download history sync").
		Stringer("sync_type", evt.GetSyncType()).
		Uint32("chunk_order", evt.GetChunkOrder()).
		Uint32("progress", evt.GetProgress()).
		Logger()
	defer func() {
		if v := recover(); v != nil {
			log.Err(exerrors.RecoverToError(v)).
				Bytes(zerolog.ErrorStackFieldName, debug.Stack()).
				Msg("History sync saving panicked")
			errored = true
		}
	}()
	log.Debug().
		Int64("oldest_msg_in_chunk_ts", evt.GetOldestMsgInChunkTimestampSec()).
		Any("full_request_meta", evt.GetFullHistorySyncOnDemandRequestMetadata()).
		Any("access_status", evt.GetMessageAccessStatus()).
		Str("peer_data_request_session_id", evt.GetPeerDataRequestSessionID()).
		Msg("Downloading history sync")
	blob, err := wa.Client.DownloadHistorySync(log.WithContext(ctx), evt, true)
	if errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410) {
		log.Err(err).Msg("History sync blob is no longer available, dropping notification")
		if err = wa.Main.DB.HSNotif.Delete(ctx, rowid); err != nil {
			log.Err(err).Msg("Failed to delete queued history sync notification")
			errored = true
		}
		return
	} else if err != nil && isCorruptHistorySyncBlob(err) && failedAttempts+1 >= maxHistorySyncDownloadAttempts {
		log.Err(err).Int("attempts", failedAttempts+1).Msg("Failed to download history sync too many times, dropping notification")
		if err = wa.Main.DB.HSNotif.Delete(ctx, rowid); err != nil {
			log.Err(err).Msg("Failed to delete queued history sync notification")
			errored = true
		}
		return
	} else if err != nil {
		log.Err(err).Msg("Failed to download history sync")
		errored = true
		badBlob = isCorruptHistorySyncBlob(err)
		return
	}
	if blob.GetSyncType() == waHistorySync.HistorySync_ON_DEMAND {
		wa.finishOnDemandHistorySyncRequest(evt.GetPeerDataRequestSessionID())
		wa.handleOnDemandHistorySync(ctx, blob)
		if err = wa.Main.DB.HSNotif.Delete(ctx, rowid); err != nil {
			log.Err(err).Msg("Failed to delete queued on-demand history sync notification")
		} else if err = wa.Client.DeleteMedia(ctx, whatsmeow.MediaHistory, evt.GetDirectPath(), evt.GetFileEncSHA256(), evt.GetEncHandle()); err != nil {
			log.Err(err).Msg("Failed to delete history sync blob from server")
		} else {
			log.Debug().Msg("Finished handling on-demand history sync and deleted history sync blob from server")
		}
		return
	}
	pnToLID := wa.getHistorySyncChatLIDs(log.WithContext(ctx), blob)
	err = wa.Main.DB.DoTxn(ctx, nil, func(ctx context.Context) (innerErr error) {
		innerErr = wa.handleWAHistorySync(ctx, evt, blob, pnToLID, true)
		if innerErr != nil {
			return
		}
		innerErr = wa.Main.DB.HSNotif.Delete(ctx, rowid)
		if innerErr != nil {
			innerErr = fmt.Errorf("failed to delete queued history sync notification: %w", innerErr)
		}
		return
	})
	if err != nil {
		log.Err(err).Msg("Failed to store history sync notification data")
		errored = true
	} else {
		resetTimer = blob.GetSyncType() == waHistorySync.HistorySync_INITIAL_BOOTSTRAP ||
			blob.GetSyncType() == waHistorySync.HistorySync_RECENT ||
			blob.GetSyncType() == waHistorySync.HistorySync_FULL
		err = wa.Client.DeleteMedia(ctx, whatsmeow.MediaHistory, evt.GetDirectPath(), evt.GetFileEncSHA256(), evt.GetEncHandle())
		if err != nil {
			log.Err(err).Msg("Failed to delete history sync blob from server")
		} else {
			log.Debug().Msg("Deleted history sync blob from server")
		}
	}
	return
}

func (wa *WhatsAppClient) getHistorySyncChatLIDs(ctx context.Context, evt *waHistorySync.HistorySync) map[types.JID]types.JID {
	var pns []types.JID
	for _, conv := range evt.GetConversations() {
		jid, err := types.ParseJID(conv.GetID())
		if err == nil && jid.Server == types.DefaultUserServer && jid != types.PSAJID && jid != types.MetaAIJID {
			pns = append(pns, jid)
		}
	}
	if len(pns) == 0 {
		return nil
	}
	pnToLID, err := wa.GetStore().LIDs.GetManyLIDsForPNs(ctx, pns)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Int("pn_count", len(pns)).Msg("Failed to get LIDs for phone numbers in history sync")
		return nil
	}
	return pnToLID
}

func (wa *WhatsAppClient) handleWAHistorySync(
	ctx context.Context,
	notif *waE2E.HistorySyncNotification,
	evt *waHistorySync.HistorySync,
	pnToLID map[types.JID]types.JID,
	stopOnError bool,
) error {
	if evt == nil || evt.SyncType == nil {
		return nil
	}
	log := wa.UserLogin.Log.With().
		Str("action", "store history sync").
		Stringer("sync_type", evt.GetSyncType()).
		Uint32("chunk_order", evt.GetChunkOrder()).
		Uint32("progress", evt.GetProgress()).
		Logger()
	ctx = log.WithContext(ctx)
	if evt.GetGlobalSettings() != nil {
		log.Debug().Interface("global_settings", evt.GetGlobalSettings()).Msg("Got global settings in history sync")
	}
	if evt.GetSyncType() == waHistorySync.HistorySync_INITIAL_STATUS_V3 ||
		evt.GetSyncType() == waHistorySync.HistorySync_PUSH_NAME ||
		evt.GetSyncType() == waHistorySync.HistorySync_NON_BLOCKING_DATA {
		if evt.GetSyncType() == waHistorySync.HistorySync_PUSH_NAME {
			wa.pushNamesSynced.Set()
		}
		log.Debug().
			Int("conversation_count", len(evt.GetConversations())).
			Int("pushname_count", len(evt.GetPushnames())).
			Int("status_count", len(evt.GetStatusV3Messages())).
			Int("recent_sticker_count", len(evt.GetRecentStickers())).
			Int("past_participant_count", len(evt.GetPastParticipants())).
			Msg("Ignoring history sync")
		return nil
	}
	log.Info().
		Int("conversation_count", len(evt.GetConversations())).
		Int("past_participant_count", len(evt.GetPastParticipants())).
		Dict("notification_metadata", zerolog.Dict().
			Int64("oldest_msg_in_chunk_ts", notif.GetOldestMsgInChunkTimestampSec()).
			Any("full_request_meta", notif.GetFullHistorySyncOnDemandRequestMetadata()).
			Any("access_status", notif.GetMessageAccessStatus()).
			Str("peer_data_request_session_id", notif.GetPeerDataRequestSessionID())).
		Msg("Storing history sync")
	start := time.Now()
	successfullySavedTotal := 0
	failedToSaveTotal := 0
	totalMessageCount := 0
	for _, conv := range evt.GetConversations() {
		log := log.With().
			Int("msg_count", len(conv.GetMessages())).
			Logger()
		jid, err := types.ParseJID(conv.GetID())
		if err != nil {
			totalMessageCount += len(conv.GetMessages())
			log.Warn().Err(err).
				Str("chat_jid", conv.GetID()).
				Msg("Failed to parse chat JID in history sync")
			continue
		} else if jid.Server == types.BroadcastServer {
			log.Debug().Stringer("chat_jid", jid).Msg("Skipping broadcast list in history sync")
			continue
		} else if jid == types.PSAJID {
			// New messages in the official updates chat aren't bridged because they use a different path,
			// so drop history as well. This should be removed if the PSA chat gets properly bridged in the future.
			log.Debug().Stringer("chat_jid", jid).Msg("Skipping PSA in history sync")
			continue
		} else if jid == types.MetaAISideChatJID {
			log.Debug().Stringer("chat_jid", jid).Msg("Skipping Meta AI side chat in history sync")
			continue
		} else {
			totalMessageCount += len(conv.GetMessages())
		}
		var historyJID types.JID
		if jid == types.MetaAIJID {
			jid = types.NewMetaAIJID
		} else if jid.Server == types.DefaultUserServer && pnToLID != nil {
			if lid, ok := pnToLID[jid]; !ok {
				log.Warn().Stringer("pn", jid).Msg("No LID found for phone number in history sync")
			} else {
				log.Debug().
					Stringer("lid", lid).
					Stringer("pn", jid).
					Msg("Rerouting phone number DM to LID in history sync")
				historyJID = jid
				jid = lid
			}
		} else if jid.Server == types.HiddenUserServer {
			historyJID = jid
		}
		log.UpdateContext(func(c zerolog.Context) zerolog.Context {
			return c.Stringer("chat_jid", jid)
		})

		var firstItemTime, lastItemTime time.Time

		ignoredTypes := 0
		rawMessages := conv.GetMessages()
		messages := make([]*wadb.HistorySyncMessageTuple, 0, len(rawMessages))
		allowClamp := conv.GetCommentsCount() == 0
		var newerTS uint64
		for i, rawMsg := range rawMessages {
			// Don't store messages that will just be skipped.
			msgEvt, err := wa.Client.ParseWebMessage(jid, rawMsg.GetMessage())
			if err != nil && getMessageType(rawMsg.GetMessage().GetMessage()) == "ignore" {
				ignoredTypes++
				continue
			} else if err != nil {
				log.Warn().Err(err).
					Int("msg_index", i).
					Str("msg_id", rawMsg.GetMessage().GetKey().GetID()).
					Uint64("msg_time_seconds", rawMsg.GetMessage().GetMessageTimestamp()).
					Stringer("stub_type", rawMsg.GetMessage().GetMessageStubType()).
					Str("message_type", getMessageType(rawMsg.GetMessage().GetMessage())).
					Bool("from_me", rawMsg.GetMessage().GetKey().GetFromMe()).
					Ints32("unknown_fields", shape.ProtoUnknownFields(rawMsg.GetMessage())).
					Ints32("unknown_key_fields", shape.ProtoUnknownFields(rawMsg.GetMessage().GetKey())).
					Ints32("unknown_message_fields", shape.ProtoUnknownFields(rawMsg.GetMessage().GetMessage())).
					Ints32("unknown_wrapper_fields", shape.ProtoUnknownFields(rawMsg)).
					Ints32("set_fields", shape.ProtoFields(rawMsg.GetMessage())).
					Ints32("set_key_fields", shape.ProtoFields(rawMsg.GetMessage().GetKey())).
					Msg("Dropping historical message due to parse error")
				log.Trace().
					Any("web_message_info", rawMsg.GetMessage()).
					Msg("Content of event that failed to parse")
				continue
			}
			msgType := getMessageType(msgEvt.Message)
			if msgType == "ignore" || strings.HasPrefix(msgType, "unknown_protocol_") || isHistoryHDChild(msgEvt) {
				ignoredTypes++
				continue
			}
			// Comments (replies) in announcement groups are not ordered by timestamp, so don't clamp them.
			if rawMsg.GetMessage().GetCommentMetadata().GetCommentParentKey() != nil {
				allowClamp = false
			}
			// WhatsApp has bugs where some random messages will have timestamps decades in the future.
			// To ensure they don't mess up our ordering, require timestamps of older messages to be
			// before the previous (newer) message.
			if currentTS := rawMsg.GetMessage().GetMessageTimestamp(); currentTS > wadb.MaxHistoryTimestamp {
				clampedTS := newerTS
				if clampedTS == 0 {
					if convTS := conv.GetConversationTimestamp(); convTS > 0 && convTS <= wadb.MaxHistoryTimestamp {
						clampedTS = convTS
					} else if lastTS := conv.GetLastMsgTimestamp(); lastTS > 0 && lastTS <= wadb.MaxHistoryTimestamp {
						clampedTS = lastTS
					}
				}
				log.Warn().
					Uint64("current_ts", currentTS).
					Time("prev_ts", time.Unix(int64(clampedTS), 0)).
					Int("msg_index", i).
					Str("msg_id", rawMsg.GetMessage().GetKey().GetID()).
					Msg("Clamping overflowing message timestamp")
				rawMsg.Message.MessageTimestamp = ptr.Ptr(clampedTS)
				msgEvt.Info.Timestamp = time.Unix(int64(clampedTS), 0)
			} else if newerTS > 0 && allowClamp && currentTS > newerTS {
				log.Warn().
					Time("current_ts", time.Unix(int64(currentTS), 0)).
					Time("prev_ts", time.Unix(int64(newerTS), 0)).
					Int("msg_index", i).
					Str("msg_id", rawMsg.GetMessage().GetKey().GetID()).
					Msg("Clamping message timestamp")
				rawMsg.Message.MessageTimestamp = ptr.Ptr(newerTS)
				msgEvt.Info.Timestamp = time.Unix(int64(newerTS), 0)
			}
			newerTS = rawMsg.GetMessage().GetMessageTimestamp()
			marshaled, err := proto.Marshal(rawMsg)
			if err != nil {
				log.Warn().Err(err).
					Int("msg_index", i).
					Str("msg_id", msgEvt.Info.ID).
					Msg("Failed to marshal message")
				continue
			}
			if msgEvt.Info.Timestamp.Unix() > 0 {
				if firstItemTime.IsZero() && msgEvt.Message.GetMessageHistoryNotice() == nil {
					firstItemTime = msgEvt.Info.Timestamp
				}
				lastItemTime = msgEvt.Info.Timestamp
			}

			messages = append(messages, &wadb.HistorySyncMessageTuple{Info: &msgEvt.Info, Message: marshaled})
		}
		log.Debug().
			Int("wrapped_count", len(messages)).
			Int("ignored_msg_type_count", ignoredTypes).
			Time("first_item_time", firstItemTime).
			Time("last_item_time", lastItemTime).
			Dict("metadata", zerolog.Dict().
				Uint32("ephemeral_expiration", conv.GetEphemeralExpiration()).
				Int64("ephemeral_setting_timestamp", conv.GetEphemeralSettingTimestamp()).
				Uint64("conversation_ts", conv.GetConversationTimestamp()).
				Uint64("last_message_ts", conv.GetLastMsgTimestamp()).
				Bool("marked_unread", conv.GetMarkedAsUnread()).
				Bool("archived", conv.GetArchived()).
				Uint32("pinned", conv.GetPinned()).
				Uint64("mute_end", conv.GetMuteEndTime()).
				Uint32("unread_count", conv.GetUnreadCount()).
				Bool("end_of_history", conv.GetEndOfHistoryTransfer()).
				Stringer("end_of_history_type", conv.GetEndOfHistoryTransferType()),
			).
			Msg("Collected messages to save from history sync conversation")

		if len(messages) > 0 {
			err = wa.Main.DB.Conversation.Put(ctx, wadb.NewConversation(wa.UserLogin.ID, jid, historyJID, conv, firstItemTime))
			if err != nil {
				if stopOnError {
					return fmt.Errorf("failed to save conversation metadata for %s: %w", jid, err)
				}
				log.Err(err).Msg("Failed to save conversation metadata")
				continue
			}
			err = wa.Main.DB.Message.Put(ctx, wa.UserLogin.ID, jid, messages)
			if err != nil {
				if stopOnError {
					return fmt.Errorf("failed to save messages in %s: %w", jid, err)
				}
				log.Err(err).Msg("Failed to save messages")
				failedToSaveTotal += len(messages)
			} else {
				successfullySavedTotal += len(messages)
			}
			err = wa.Main.Bridge.DB.BackfillTask.MarkNotDone(ctx, wa.makeWAPortalKey(jid), wa.UserLogin.ID)
			if err != nil {
				if stopOnError {
					return fmt.Errorf("failed to mark backfill task as not done for %s: %w", jid, err)
				}
				log.Err(err).Msg("Failed to mark backfill task as not done")
			}
		}
	}
	log.Info().
		Int("total_saved_count", successfullySavedTotal).
		Int("total_failed_count", failedToSaveTotal).
		Int("total_message_count", totalMessageCount).
		Dur("duration", time.Since(start)).
		Msg("Finished storing history sync")
	return nil
}

const historySyncQueuedTimeout = 10 * time.Minute

func (wa *WhatsAppClient) createPortalsFromHistorySync(ctx context.Context) {
	log := wa.UserLogin.Log.With().
		Str("action", "create portals from history sync").
		Logger()
	defer func() {
		if v := recover(); v != nil {
			log.Err(exerrors.RecoverToError(v)).
				Bytes(zerolog.ErrorStackFieldName, debug.Stack()).
				Msg("History sync portal creation panicked")
		}
	}()
	ctx = log.WithContext(ctx)
	wa.historySyncPortalLock.Lock()
	gen := wa.historySyncPortalGen
	wa.historySyncPortalLock.Unlock()
	limit := wa.Main.Config.HistorySync.MaxInitialConversations
	loginTS := wa.UserLogin.Metadata.(*waid.UserLoginMetadata).LoggedInAt
	conversations, err := wa.Main.DB.Conversation.GetRecent(ctx, wa.UserLogin.ID, limit, loginTS)
	if err != nil {
		log.Err(err).Msg("Failed to get recent conversations from database")
		return
	}
	log.Info().
		Int("limit", limit).
		Int("conversation_count", len(conversations)).
		Int64("login_timestamp", loginTS.Unix()).
		Msg("Creating portals from history sync")
	rateLimitErrors := 0
	var wg sync.WaitGroup
	wg.Add(len(conversations))
	for i := 0; i < len(conversations); i++ {
		if ctx.Err() != nil {
			log.Warn().Err(ctx.Err()).Msg("Context cancelled, stopping history sync portal creation")
			return
		} else if wa.Client == nil {
			log.Warn().Msg("Client is nil, stopping history sync portal creation")
			return
		}
		conv := conversations[i]
		if conv.ChatJID == types.StatusBroadcastJID && !wa.Main.Config.EnableStatusBroadcast {
			wg.Done()
			continue
		} else if conv.ChatJID == types.PSAJID || conv.ChatJID == types.LegacyPSAJID {
			// We don't currently support new PSAs, so don't bother backfilling them either
			wg.Done()
			continue
		} else if queuedAt, ok := wa.historySyncQueued.Get(conv.ChatJID); ok && time.Since(queuedAt) < historySyncQueuedTimeout {
			wg.Done()
			continue
		}
		// TODO can the chat info fetch be avoided entirely?
		select {
		case <-time.After(time.Duration(rateLimitErrors) * time.Second):
		case <-ctx.Done():
			log.Warn().Err(ctx.Err()).Msg("Context cancelled, stopping history sync portal creation")
			return
		}
		wrappedInfo, err := wa.getChatInfo(ctx, conv.ChatJID, conv, true)
		if errors.Is(err, whatsmeow.ErrNotInGroup) || errors.Is(err, whatsmeow.ErrGroupNotFound) || errors.Is(err, ErrNewsletterNotFound) {
			log.Debug().Err(err).Stringer("chat_jid", conv.ChatJID).
				Msg("Skipping creating room because the user is not a participant")
			//err = wa.Main.DB.Message.DeleteAllInChat(ctx, wa.UserLogin.ID, conv.ChatJID)
			//if err != nil {
			//	log.Err(err).Msg("Failed to delete historical messages for portal")
			//}
			err = wa.Main.DB.Conversation.Delete(ctx, wa.UserLogin.ID, conv.ChatJID)
			if err != nil {
				log.Err(err).Msg("Failed to delete conversation user is not in")
			}
			wg.Done()
			continue
		} else if errors.Is(err, whatsmeow.ErrIQRateOverLimit) {
			rateLimitErrors++
			i--
			log.Err(err).Stringer("chat_jid", conv.ChatJID).
				Int("error_count", rateLimitErrors).
				Msg("Ratelimit error getting chat info, retrying after sleep")
			select {
			case <-time.After(time.Duration(rateLimitErrors) * time.Second):
			case <-ctx.Done():
				log.Warn().Err(ctx.Err()).Msg("Context cancelled, stopping history sync portal creation")
				return
			}
			continue
		} else if err != nil {
			log.Err(err).Stringer("chat_jid", conv.ChatJID).Msg("Failed to get chat info")
			wg.Done()
			continue
		}
		wa.historySyncQueued.Set(conv.ChatJID, time.Now())
		res := wa.UserLogin.QueueRemoteEvent(&simplevent.ChatResync{
			EventMeta: simplevent.EventMeta{
				Type: bridgev2.RemoteEventChatResync,
				LogContext: func(c zerolog.Context) zerolog.Context {
					return c.
						Stringer("chat_jid", conv.ChatJID).
						Time("latest_message_ts", conv.LastMessageTimestamp)
				},
				PortalKey:    wa.makeWAPortalKey(conv.ChatJID),
				CreatePortal: true,
				PostHandleFunc: func(ctx context.Context, portal *bridgev2.Portal) {
					err := wa.Main.DB.Conversation.MarkSynced(ctx, wa.UserLogin.ID, conv.ChatJID, loginTS)
					if err != nil {
						zerolog.Ctx(ctx).Err(err).Msg("Failed to mark conversation as bridged")
					}
					wa.historySyncQueued.Delete(conv.ChatJID)
					wg.Done()
				},
			},
			ChatInfo:        wrappedInfo,
			LatestMessageTS: conv.LastMessageTimestamp,
		})
		if !res.Success {
			wa.historySyncQueued.Delete(conv.ChatJID)
			log.Debug().Msg("Cancelling history sync portal creation loop")
			return
		}
	}
	log.Info().Int("conversation_count", len(conversations)).Msg("Finished creating portals from history sync")
	wa.historySyncPortalLock.Lock()
	wa.historySyncPassGen = gen
	wa.historySyncPortalLock.Unlock()
	go func() {
		wg.Wait()
		if wa.historySyncQueued.Len() > 0 {
			return
		}
		wa.historySyncPortalLock.Lock()
		defer wa.historySyncPortalLock.Unlock()
		if wa.historySyncPortalGen != wa.historySyncPassGen {
			return
		}
		wa.UserLogin.Metadata.(*waid.UserLoginMetadata).HistorySyncPortalsNeedCreating = false
		err = wa.UserLogin.Save(ctx)
		if err != nil {
			log.Err(err).Msg("Failed to save user login history sync portals created flag")
		}
		log.Info().Msg("Finished processing all history sync chat resync events")
	}()
}

func (wa *WhatsAppClient) FetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	portalJID, err := waid.ParsePortalID(params.Portal.ID)
	if err != nil {
		return nil, err
	}
	if portalJID.Server == types.DefaultUserServer {
		zerolog.Ctx(ctx).Warn().Stringer("portal_jid", portalJID).Msg("FetchMessages called for phone number portal")
	}
	if bundle, ok := params.BundledData.(*historyBundle); ok && params.Forward {
		return wa.convertHistoryBundle(ctx, params.Portal, portalJID, bundle, params.AnchorMessage)
	}
	var markRead bool
	var unreadCount int
	var endTime *time.Time
	var conv *wadb.Conversation
	if params.Forward || wa.Main.Config.HistorySync.BackwardsOnDemand {
		conv, err = wa.Main.DB.Conversation.Get(ctx, wa.UserLogin.ID, portalJID)
		if err != nil {
			return nil, fmt.Errorf("failed to get conversation from database: %w", err)
		}
	}
	if params.Forward {
		if conv != nil && !ptr.Val(conv.MarkedAsUnread) {
			unreadCount = int(ptr.Val(conv.UnreadCount))
			markRead = unreadCount == 0
		}
		if params.AnchorMessage != nil {
			return wa.fetchForwardCatchupMessages(ctx, params.Portal, portalJID, params.AnchorMessage.Timestamp, params.Count, markRead, unreadCount)
		}
	} else {
		if params.AnchorMessage != nil {
			endTime = ptr.Ptr(params.AnchorMessage.Timestamp)
		}
		if params.Cursor != "" {
			cursorTS, _, _ := strings.Cut(string(params.Cursor), ":")
			endTimeUnix, err := strconv.ParseInt(cursorTS, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("failed to parse cursor: %w", err)
			}
			cursorTime := time.Unix(endTimeUnix, 0)
			if endTime == nil || cursorTime.Before(*endTime) {
				endTime = &cursorTime
			}
		}
	}
	var anchorID types.MessageID
	if params.AnchorMessage != nil {
		parsedID, _ := waid.ParseMessageID(params.AnchorMessage.ID)
		if parsedID != nil {
			anchorID = parsedID.ID
		}
	}
	var lastMessageTS int64
	var hasLastMessage bool
	if !params.Forward {
		lastMessage, err := wa.Main.Bridge.DB.Message.GetLastPartAtOrBeforeTime(ctx, params.Portal.PortalKey, time.Now())
		if err != nil {
			return nil, fmt.Errorf("failed to get last message in portal: %w", err)
		} else if lastMessage != nil {
			hasLastMessage = true
			lastMessageTS = lastMessage.Timestamp.Unix()
		}
	}
	var hasMore bool
	if !params.Forward && wa.Main.Config.HistorySync.BackwardsOnDemand {
		hasMore = conv != nil && ptr.Val(conv.EndOfHistoryTransferType) == waHistorySync.Conversation_COMPLETE_BUT_MORE_MESSAGES_REMAIN_ON_PRIMARY
	}
	messages, err := wa.Main.DB.Message.GetBetween(ctx, wa.UserLogin.ID, portalJID, nil, endTime, params.Count+1)
	if err != nil {
		return nil, fmt.Errorf("failed to load messages from database: %w", err)
	} else if len(messages) == 0 || (len(messages) == 1 && anchorID != "" && messages[0].GetKey().GetID() == anchorID) {
		wa.deleteHistorySyncMessages(ctx, portalJID, lastMessageTS, 0, !hasLastMessage)
		hasMore = hasMore && params.AnchorMessage != nil
		if hasMore && !params.AllowSlowFetch {
			return &bridgev2.FetchMessagesResponse{
				MoreRequiresSlowFetch: true,
				HasMore:               true,
				Forward:               params.Forward,
			}, nil
		} else if hasMore {
			return wa.fetchMessagesFromPhone(ctx, portalJID, conv, params)
		}
		return &bridgev2.FetchMessagesResponse{
			HasMore: false,
			Forward: params.Forward,
		}, nil
	}
	if len(messages) > params.Count {
		oldestTS := int64(messages[len(messages)-1].GetMessageTimestamp())
		hasMore = true
		// For safety, cut off messages with the oldest timestamp in the response.
		// Otherwise, if there are multiple messages with the same timestamp, the next fetch may miss some.
		for i := len(messages) - 2; i >= 0; i-- {
			if int64(messages[i].GetMessageTimestamp()) > oldestTS {
				messages = messages[:i+1]
				break
			}
		}
	}
	var deleteUpTo *int64
	if !params.Forward && !hasMore {
		upTo := int64(1 << 62)
		if hasLastMessage {
			upTo = lastMessageTS
		}
		deleteUpTo = &upTo
	}
	resp, err := wa.convertHistorySyncMessages(ctx, params.Portal, portalJID, messages, historySyncConvertOpts{
		explodeOnError: true,
		deleteStored:   true,
		deleteUpTo:     deleteUpTo,
		unreadCount:    unreadCount,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to convert messages: %w", err)
	}
	// TODO might be better to always set true here and let GetBetween return an empty result to mark as false?
	resp.HasMore = hasMore
	resp.Forward = params.Forward
	resp.AggressiveDeduplication = !params.Forward
	resp.MarkRead = markRead
	return resp, nil
}

func isUnreadWAMessageProto(waMsg *waE2E.Message) bool {
	waMsg = unwrapHistoryMessage(waMsg, false)
	if waMsg == nil {
		return false
	}
	switch {
	case waMsg.Conversation != nil,
		waMsg.ExtendedTextMessage != nil,
		waMsg.ImageMessage != nil,
		waMsg.InstantImageMessage != nil,
		waMsg.VideoMessage != nil,
		waMsg.InstantVideoMessage != nil,
		waMsg.PtvMessage != nil,
		waMsg.AudioMessage != nil,
		waMsg.DocumentMessage != nil,
		waMsg.StickerMessage != nil,
		waMsg.ContactMessage != nil,
		waMsg.ContactsArrayMessage != nil,
		waMsg.LocationMessage != nil,
		waMsg.LiveLocationMessage != nil,
		waMsg.GroupInviteMessage != nil,
		waMsg.PollCreationMessage != nil,
		waMsg.PollCreationMessageV2 != nil,
		waMsg.PollCreationMessageV3 != nil,
		waMsg.PollCreationMessageV4 != nil,
		waMsg.PollCreationMessageV5 != nil,
		waMsg.PollCreationMessageV6 != nil,
		waMsg.PollResultSnapshotMessage != nil,
		waMsg.PollResultSnapshotMessageV3 != nil,
		waMsg.EventMessage != nil,
		waMsg.EventInviteMessage != nil,
		waMsg.InteractiveMessage != nil,
		waMsg.ListMessage != nil,
		waMsg.ButtonsMessage != nil,
		waMsg.TemplateMessage != nil,
		waMsg.ProductMessage != nil,
		waMsg.NewsletterAdminInviteMessage != nil,
		waMsg.NewsletterFollowerInviteMessageV2 != nil,
		waMsg.StickerPackMessage != nil,
		waMsg.AudioStickerPackMessage != nil,
		waMsg.AlbumMessage != nil,
		waMsg.MusicMessage != nil,
		waMsg.RichResponseMessage != nil,
		waMsg.StatusMentionMessage != nil,
		waMsg.GroupStatusMentionMessage != nil,
		waMsg.QuestionMessage != nil,
		waMsg.QuestionReplyMessage != nil:
		return true
	default:
		return false
	}
}

func hasBridgedPart(msg *bridgev2.BackfillMessage) bool {
	if msg.ConvertedMessage == nil {
		return false
	}
	for _, part := range msg.Parts {
		if !part.DontBridge {
			return true
		}
	}
	return false
}

func (wa *WhatsAppClient) deleteHistorySyncMessages(ctx context.Context, portalJID types.JID, newestTS, oldestTS int64, deleteAll bool) {
	var err error
	var rows int64
	if deleteAll || !wa.Main.Bridge.Config.Backfill.Queue.AnyEnabled() {
		// If the backfill queue isn't enabled, delete all messages after backfilling a batch.
		rows, err = wa.Main.DB.Message.DeleteAllInChat(ctx, wa.UserLogin.ID, portalJID)
	} else {
		// Otherwise just delete the messages that got backfilled
		rows, err = wa.Main.DB.Message.DeleteBetween(ctx, wa.UserLogin.ID, portalJID, newestTS, oldestTS)
	}
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).
			Stringer("portal_jid", portalJID).
			Int64("newest_ts", newestTS).
			Int64("oldest_ts", oldestTS).
			Msg("Failed to delete messages from database after backfill")
	} else {
		zerolog.Ctx(ctx).Debug().
			Stringer("portal_jid", portalJID).
			Int64("newest_ts", newestTS).
			Int64("oldest_ts", oldestTS).
			Int64("rows_affected", rows).
			Msg("Deleted history sync messages from database")
	}
}

type historySyncConvertOpts struct {
	explodeOnError bool
	deleteStored   bool
	deleteUpTo     *int64
	dedupExisting  bool
	unreadCount    int
}

type historySyncBatch struct {
	wa               *WhatsAppClient
	cli              *whatsmeow.Client
	portal           *bridgev2.Portal
	portalJID        types.JID
	opts             historySyncConvertOpts
	dups             exmaps.Set[networkid.MessageID]
	messages         []*bridgev2.BackfillMessage
	unreadTimestamps []time.Time
	mediaRequests    []*wadb.MediaRequest
}

func (wa *WhatsAppClient) newHistorySyncBatch(
	portal *bridgev2.Portal,
	portalJID types.JID,
	opts historySyncConvertOpts,
	capHint int,
) (*historySyncBatch, error) {
	cli := wa.Client
	if cli == nil {
		return nil, bridgev2.ErrNotLoggedIn
	}
	return &historySyncBatch{
		wa:        wa,
		cli:       cli,
		portal:    portal,
		portalJID: portalJID,
		opts:      opts,
		dups:      make(exmaps.Set[networkid.MessageID]),
		messages:  make([]*bridgev2.BackfillMessage, 0, capHint),
	}, nil
}

func (b *historySyncBatch) addMessage(ctx context.Context, i int, msg *waWeb.WebMessageInfo) (bool, error) {
	evt, err := b.cli.ParseWebMessage(b.portalJID, msg)
	if err != nil {
		if b.opts.explodeOnError {
			return false, fmt.Errorf("failed to parse info of message %s: %w", msg.GetKey().GetID(), err)
		}
		zerolog.Ctx(ctx).Warn().Err(err).
			Int("msg_index", i).
			Str("msg_id", msg.GetKey().GetID()).
			Uint64("msg_time_seconds", msg.GetMessageTimestamp()).
			Stringer("stub_type", msg.GetMessageStubType()).
			Str("message_type", getMessageType(msg.GetMessage())).
			Bool("from_me", msg.GetKey().GetFromMe()).
			Ints32("unknown_fields", shape.ProtoUnknownFields(msg)).
			Ints32("unknown_key_fields", shape.ProtoUnknownFields(msg.GetKey())).
			Ints32("unknown_message_fields", shape.ProtoUnknownFields(msg.GetMessage())).
			Ints32("set_fields", shape.ProtoFields(msg)).
			Ints32("set_key_fields", shape.ProtoFields(msg.GetKey())).
			Msg("Dropping historical message due to parse error")
		zerolog.Ctx(ctx).Trace().
			Any("web_message_info", msg).
			Msg("Content of event that failed to parse")
		return false, nil
	}
	if isHistoryHDChild(evt) {
		return false, nil
	}
	if !b.opts.explodeOnError {
		msgType := getMessageType(evt.Message)
		if msgType == "ignore" || strings.HasPrefix(msgType, "unknown_protocol_") {
			return false, nil
		}
	}
	if !b.wa.ensureAltJIDs(ctx, &evt.Info.MessageSource, false) {
		return false, fmt.Errorf("failed to ensure alt JIDs for message %s", evt.Info.ID)
	}
	if evt.Info.IsFromMe {
		b.wa.addPreviousOwnLID(ctx, pickLID(evt.Info.Sender, evt.Info.SenderAlt))
	}
	msgID := waid.MakeMessageIDWithAltSender(evt.Info.Chat, evt.Info.Sender, evt.Info.SenderAlt, evt.Info.ID)
	if !b.dups.Add(msgID) {
		return false, nil
	}
	unreadEligible := !evt.Info.IsFromMe && isUnreadWAMessageProto(evt.Message)
	if b.opts.dedupExisting {
		existingMsg, err := b.wa.Main.Bridge.DB.Message.GetFirstPartByID(ctx, b.portal.Receiver, msgID)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Str("message_id", string(msgID)).Msg("Failed to check for existing message in history sync")
		} else if existingMsg != nil {
			if unreadEligible && !existingMsg.HasFakeMXID() {
				b.unreadTimestamps = append(b.unreadTimestamps, evt.Info.Timestamp)
			}
			logEvt := zerolog.Ctx(ctx).Debug().
				Str("message_id", string(msgID)).
				Time("message_ts", evt.Info.Timestamp)
			if existingMsg.Room != b.portal.PortalKey {
				logEvt = logEvt.Object("existing_portal_key", existingMsg.Room)
			}
			logEvt.Msg("Skipping already bridged message in history sync")
			return false, nil
		}
	}
	isViewOnce := evt.IsViewOnce || evt.IsViewOnceV2 || evt.IsViewOnceV2Extension
	converted, mediaReq := b.wa.convertHistorySyncMessage(
		ctx, b.cli, b.portal, &evt.Info, evt.Message, evt.RawMessage, isViewOnce, msg.Reactions, msg.PollUpdates,
	)
	b.messages = append(b.messages, converted)
	if unreadEligible && hasBridgedPart(converted) {
		b.unreadTimestamps = append(b.unreadTimestamps, converted.Timestamp)
	}
	if mediaReq != nil {
		b.mediaRequests = append(b.mediaRequests, mediaReq)
	}
	return true, nil
}

func (b *historySyncBatch) readUpTo(unreadCount int) time.Time {
	if unreadCount <= 0 || unreadCount > len(b.unreadTimestamps) {
		return time.Time{}
	}
	return b.unreadTimestamps[unreadCount-1].Add(-time.Nanosecond)
}

func (b *historySyncBatch) buildResponse(ctx context.Context, newestTS, oldestTS int64) *bridgev2.FetchMessagesResponse {
	slices.Reverse(b.messages)
	return &bridgev2.FetchMessagesResponse{
		Messages: b.messages,
		Cursor:   networkid.PaginationCursor(strconv.FormatInt(oldestTS, 10)),
		ReadUpTo: b.readUpTo(b.opts.unreadCount),
		CompleteCallback: func() {
			if b.opts.deleteStored {
				delNewest := newestTS
				if b.opts.deleteUpTo != nil {
					delNewest = max(delNewest, *b.opts.deleteUpTo)
				}
				b.wa.deleteHistorySyncMessages(ctx, b.portalJID, delNewest, oldestTS, false)
			}
			if len(b.mediaRequests) > 0 {
				go func(ctx context.Context) {
					for _, req := range b.mediaRequests {
						err := b.wa.Main.DB.MediaRequest.Put(ctx, req)
						if err != nil {
							zerolog.Ctx(ctx).Err(err).Msg("Failed to save media request to database")
						}
						if b.wa.Main.Config.HistorySync.MediaRequests.AutoRequestMedia && b.wa.Main.Config.HistorySync.MediaRequests.RequestMethod == MediaRequestMethodImmediate {
							b.wa.sendMediaRequest(ctx, req)
						}
					}
				}(context.WithoutCancel(ctx))
			}
		},
	}
}

func (wa *WhatsAppClient) fetchForwardCatchupMessages(
	ctx context.Context,
	portal *bridgev2.Portal,
	portalJID types.JID,
	startTime time.Time,
	count int,
	markRead bool,
	unreadCount int,
) (*bridgev2.FetchMessagesResponse, error) {
	if count <= 0 {
		return &bridgev2.FetchMessagesResponse{
			Forward:                 true,
			AggressiveDeduplication: true,
			MarkRead:                markRead,
		}, nil
	}
	batch, err := wa.newHistorySyncBatch(portal, portalJID, historySyncConvertOpts{
		explodeOnError: true,
		deleteStored:   true,
		dedupExisting:  true,
		unreadCount:    unreadCount,
	}, count)
	if err != nil {
		return nil, err
	}
	var pageEndTime *time.Time
	var newestTS, oldestTS, lastKeptTS int64
	var scannedAny bool
	for {
		page, err := wa.Main.DB.Message.GetBetween(ctx, wa.UserLogin.ID, portalJID, &startTime, pageEndTime, count+1)
		if err != nil {
			return nil, fmt.Errorf("failed to load messages from database: %w", err)
		}
		if len(page) == 0 {
			break
		}
		pageHasMore := len(page) > count
		if pageHasMore {
			pageOldestTS := int64(page[len(page)-1].GetMessageTimestamp())
			trimmed := false
			for i := len(page) - 2; i >= 0; i-- {
				if int64(page[i].GetMessageTimestamp()) > pageOldestTS {
					page = page[:i+1]
					trimmed = true
					break
				}
			}
			if !trimmed {
				var sameSecondStart, sameSecondEnd *time.Time
				if pageOldestTS > math.MinInt64 {
					sameSecondStart = ptr.Ptr(time.Unix(pageOldestTS-1, 0))
				}
				if pageOldestTS < math.MaxInt64 {
					sameSecondEnd = ptr.Ptr(time.Unix(pageOldestTS+1, 0))
				}
				page, err = wa.Main.DB.Message.GetBetween(ctx, wa.UserLogin.ID, portalJID, sameSecondStart, sameSecondEnd, 0)
				if err != nil {
					return nil, fmt.Errorf("failed to load same-timestamp messages from database: %w", err)
				}
				if len(page) == 0 {
					pageEndTime = ptr.Ptr(time.Unix(pageOldestTS, 0))
					continue
				}
			}
			pageEndTime = ptr.Ptr(time.Unix(int64(page[len(page)-1].GetMessageTimestamp()), 0))
		}
		if !scannedAny {
			newestTS = int64(page[0].GetMessageTimestamp())
			scannedAny = true
		}
		stoppedEarly := false
		for i, msg := range page {
			msgTS := int64(msg.GetMessageTimestamp())
			if len(batch.messages) >= count && msgTS < lastKeptTS {
				stoppedEarly = true
				break
			}
			added, err := batch.addMessage(ctx, i, msg)
			if err != nil {
				return nil, fmt.Errorf("failed to convert messages: %w", err)
			}
			if added {
				lastKeptTS = msgTS
			}
		}
		if stoppedEarly {
			oldestTS = lastKeptTS
			break
		}
		oldestTS = int64(page[len(page)-1].GetMessageTimestamp())
		if len(batch.messages) >= count || !pageHasMore {
			break
		}
	}
	if !scannedAny {
		if !wa.Main.Bridge.Config.Backfill.Queue.AnyEnabled() {
			wa.deleteHistorySyncMessages(ctx, portalJID, 0, 0, true)
		}
		return &bridgev2.FetchMessagesResponse{
			Forward:                 true,
			AggressiveDeduplication: true,
			MarkRead:                markRead,
		}, nil
	}
	resp := batch.buildResponse(ctx, newestTS, oldestTS)
	resp.Forward = true
	resp.AggressiveDeduplication = true
	resp.MarkRead = markRead
	return resp, nil
}

func (wa *WhatsAppClient) convertHistorySyncMessages(
	ctx context.Context,
	portal *bridgev2.Portal,
	portalJID types.JID,
	messages []*waWeb.WebMessageInfo,
	opts historySyncConvertOpts,
) (*bridgev2.FetchMessagesResponse, error) {
	if len(messages) == 0 {
		return &bridgev2.FetchMessagesResponse{}, nil
	}
	batch, err := wa.newHistorySyncBatch(portal, portalJID, opts, len(messages))
	if err != nil {
		return nil, err
	}
	oldestTS := int64(messages[len(messages)-1].GetMessageTimestamp())
	newestTS := int64(messages[0].GetMessageTimestamp())
	for i, msg := range messages {
		if _, err := batch.addMessage(ctx, i, msg); err != nil {
			return nil, err
		}
	}
	return batch.buildResponse(ctx, newestTS, oldestTS), nil
}

func (wa *WhatsAppClient) fetchMessagesFromPhone(ctx context.Context, portalJID types.JID, conv *wadb.Conversation, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	if params.AnchorMessage == nil {
		return nil, fmt.Errorf("anchor message is required to fetch messages from phone")
	}
	anchor := params.AnchorMessage
	parsed, err := waid.ParseMessageID(anchor.ID)
	if err != nil {
		anchor, err = wa.Main.Bridge.DB.Message.GetFirstPortalMessageExcludingIDPattern(ctx, params.Portal.PortalKey, "fake:%")
		if err != nil {
			return nil, fmt.Errorf("failed to get first non-fake portal message: %w", err)
		} else if anchor == nil {
			return &bridgev2.FetchMessagesResponse{}, nil
		}
		parsed, err = waid.ParseMessageID(anchor.ID)
		if err != nil {
			return nil, fmt.Errorf("failed to parse anchor message ID: %w", err)
		}
	}

	requestChat := portalJID
	if !conv.HistoryChatJID.IsEmpty() {
		requestChat = conv.HistoryChatJID
	} else if portalJID.Server == types.HiddenUserServer && parsed.Chat.Server == types.DefaultUserServer {
		requestChat = parsed.Chat
	} else if portalJID.Server == types.HiddenUserServer {
		pn, err := wa.GetStore().LIDs.GetPNForLID(ctx, portalJID)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Stringer("lid", portalJID).Msg("Failed to get phone number for on-demand history sync request")
		} else if !pn.IsEmpty() {
			requestChat = pn
		}
	}
	msgID := wa.Client.GenerateMessageID()
	started, err := wa.startOnDemandHistorySyncRequest(ctx, portalJID, msgID)
	if err != nil {
		return nil, err
	} else if !started {
		return &bridgev2.FetchMessagesResponse{
			HasMore: true,
			Pending: true,
		}, nil
	}
	anchorInfo := &types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat:     requestChat,
			Sender:   parsed.Sender,
			IsFromMe: wa.IsOwnJID(parsed.Sender),
			IsGroup:  parsed.Chat.Server == types.GroupServer,
		},
		ID:        parsed.ID,
		Timestamp: anchor.Timestamp,
	}
	if cursorAnchor := parseOnDemandAnchorCursor(params.Cursor, requestChat); cursorAnchor != nil && !cursorAnchor.Timestamp.After(anchorInfo.Timestamp) {
		anchorInfo = cursorAnchor
	}
	reqData := wa.Client.BuildHistorySyncRequest(anchorInfo, 50)
	zerolog.Ctx(ctx).Debug().
		Str("request_msg_id", msgID).
		Stringer("portal_jid", portalJID).
		Stringer("request_chat_jid", requestChat).
		Any("anchor_msg_parsed", parsed).
		Any("request_data", reqData).
		Msg("Sending history sync request")
	_, err = wa.Client.SendMessage(ctx, wa.JID.ToNonAD(), reqData, whatsmeow.SendRequestExtra{
		ID:   msgID,
		Peer: true,
	})
	if err != nil {
		wa.onDemandHistorySyncLock.Lock()
		delete(wa.onDemandHistorySyncRequests, portalJID)
		wa.onDemandHistorySyncLock.Unlock()
		return nil, fmt.Errorf("failed to send history sync request: %w", err)
	}
	time.AfterFunc(onDemandHistorySyncResponseTimeout, func() {
		wa.checkOnDemandHistorySyncResponse(portalJID, msgID)
	})
	return &bridgev2.FetchMessagesResponse{
		HasMore: true,
		Pending: true,
	}, nil
}

func makeOnDemandAnchorCursor(msg *waWeb.WebMessageInfo) networkid.PaginationCursor {
	return networkid.PaginationCursor(fmt.Sprintf("%d:%t:%s", int64(msg.GetMessageTimestamp()), msg.GetKey().GetFromMe(), msg.GetKey().GetID()))
}

func parseOnDemandAnchorCursor(cursor networkid.PaginationCursor, chatJID types.JID) *types.MessageInfo {
	tsStr, rest, ok := strings.Cut(string(cursor), ":")
	if !ok {
		return nil
	}
	fromMeStr, msgID, ok := strings.Cut(rest, ":")
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if !ok || err != nil || msgID == "" {
		return nil
	}
	return &types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat:     chatJID,
			IsFromMe: fromMeStr == "true",
			IsGroup:  chatJID.Server == types.GroupServer,
		},
		ID:        msgID,
		Timestamp: time.Unix(ts, 0),
	}
}

type onDemandHistorySyncRequest struct {
	ID       types.MessageID
	SentAt   time.Time
	Answered bool
}

const (
	onDemandHistorySyncRequestTimeout  = 1 * time.Hour
	onDemandHistorySyncResponseTimeout = 10 * time.Second
	onDemandHistorySyncFailureLimit    = 10
	onDemandHistorySyncCooldown        = 2 * time.Hour
)

func (wa *WhatsAppClient) startOnDemandHistorySyncRequest(ctx context.Context, portalJID types.JID, msgID types.MessageID) (bool, error) {
	wa.onDemandHistorySyncLock.Lock()
	defer wa.onDemandHistorySyncLock.Unlock()
	if time.Now().Before(wa.onDemandHistorySyncDisabledUntil) {
		zerolog.Ctx(ctx).Debug().
			Stringer("portal_jid", portalJID).
			Time("disabled_until", wa.onDemandHistorySyncDisabledUntil).
			Msg("Not sending history sync request, too many previous requests went unanswered")
		return false, bridgev2.RespError(mautrix.MNotFound.WithMessage("On-demand history syncs paused until %s", wa.onDemandHistorySyncDisabledUntil.UTC().Format(time.RFC3339)))
	} else if req, inFlight := wa.onDemandHistorySyncRequests[portalJID]; inFlight && time.Since(req.SentAt) < onDemandHistorySyncRequestTimeout {
		zerolog.Ctx(ctx).Debug().
			Str("in_flight_request_msg_id", req.ID).
			Stringer("portal_jid", portalJID).
			Time("sent_at", req.SentAt).
			Msg("Not sending history sync request, previous request is still in flight")
		return false, nil
	}
	wa.onDemandHistorySyncRequests[portalJID] = onDemandHistorySyncRequest{ID: msgID, SentAt: time.Now()}
	return true, nil
}

func (wa *WhatsAppClient) checkOnDemandHistorySyncResponse(portalJID types.JID, msgID types.MessageID) {
	wa.onDemandHistorySyncLock.Lock()
	defer wa.onDemandHistorySyncLock.Unlock()
	now := time.Now()
	if req, inFlight := wa.onDemandHistorySyncRequests[portalJID]; !inFlight || req.ID != msgID || req.Answered || now.Before(wa.onDemandHistorySyncDisabledUntil) {
		return
	} else if wa.onDemandHistorySyncFailures == 0 || now.Sub(wa.onDemandHistorySyncFirstFailure) >= onDemandHistorySyncCooldown {
		wa.onDemandHistorySyncFailures = 0
		wa.onDemandHistorySyncFirstFailure = now
	}
	wa.onDemandHistorySyncFailures++
	if wa.onDemandHistorySyncFailures >= onDemandHistorySyncFailureLimit {
		wa.onDemandHistorySyncDisabledUntil = now.Add(onDemandHistorySyncCooldown)
		wa.onDemandHistorySyncFailures = 0
		wa.UserLogin.Log.Warn().
			Time("disabled_until", wa.onDemandHistorySyncDisabledUntil).
			Msg("Too many history sync requests went unanswered, pausing on-demand history sync requests")
	}
}

func (wa *WhatsAppClient) markOnDemandHistorySyncRequestAnswered(sessionID string) {
	wa.onDemandHistorySyncLock.Lock()
	defer wa.onDemandHistorySyncLock.Unlock()
	for chatJID, req := range wa.onDemandHistorySyncRequests {
		if req.ID == sessionID {
			req.Answered = true
			wa.onDemandHistorySyncRequests[chatJID] = req
		}
	}
	wa.onDemandHistorySyncFailures = 0
	wa.onDemandHistorySyncDisabledUntil = time.Time{}
}

func (wa *WhatsAppClient) finishOnDemandHistorySyncRequest(sessionID string) {
	wa.onDemandHistorySyncLock.Lock()
	defer wa.onDemandHistorySyncLock.Unlock()
	for chatJID, req := range wa.onDemandHistorySyncRequests {
		if req.ID == sessionID {
			delete(wa.onDemandHistorySyncRequests, chatJID)
		}
	}
}

func (wa *WhatsAppClient) handleOnDemandHistorySync(ctx context.Context, blob *waHistorySync.HistorySync) {
	if len(blob.GetConversations()) > 1 {
		zerolog.Ctx(ctx).Warn().
			Int("conversation_count", len(blob.GetConversations())).
			Msg("Received on-demand history sync with multiple conversations")
	}
	for _, conv := range blob.GetConversations() {
		portalJID, err := types.ParseJID(conv.GetID())
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Str("jid", conv.GetID()).Msg("Failed to parse portal JID")
			continue
		}
		if portalJID == types.MetaAIJID {
			portalJID = types.NewMetaAIJID
		} else if portalJID.Server == types.DefaultUserServer {
			lid, err := wa.GetStore().LIDs.GetLIDForPN(ctx, portalJID)
			if err != nil {
				zerolog.Ctx(ctx).Err(err).Stringer("lid", portalJID).Msg("Failed to get LID for phone number in on-demand history sync")
			} else if lid.IsEmpty() {
				zerolog.Ctx(ctx).Warn().Stringer("lid", portalJID).Msg("No LID found for phone number in on-demand history sync")
			} else {
				zerolog.Ctx(ctx).Debug().
					Stringer("lid", lid).
					Stringer("pn", portalJID).
					Msg("Rerouting phone number DM to LID in on-demand history sync")
				err = wa.Main.DB.Conversation.SetHistoryChatJID(ctx, wa.UserLogin.ID, lid, portalJID)
				if err != nil {
					zerolog.Ctx(ctx).Err(err).Stringer("lid", lid).Msg("Failed to save history chat JID for on-demand history sync")
				}
				portalJID = lid
			}
		}
		portal, err := wa.Main.Bridge.GetPortalByKey(ctx, wa.makeWAPortalKey(portalJID))
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Stringer("portal_jid", portalJID).Msg("Failed to get portal for on-demand history sync")
			continue
		}
		ctx := zerolog.Ctx(ctx).With().
			Str("portal_id", string(portal.ID)).
			Str("portal_receiver", string(portal.Receiver)).
			Stringer("portal_mxid", portal.MXID).
			Logger().WithContext(ctx)
		portal.HandleRemoteBackfill(ctx, wa.UserLogin, &simplevent.Backfill{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventBackfill,
				PortalKey: portal.PortalKey,
			},
			GetDataFunc: func(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.FetchMessagesResponse, error) {
				if len(conv.GetMessages()) == 0 {
					return &bridgev2.FetchMessagesResponse{}, nil
				}
				messages := make([]*waWeb.WebMessageInfo, len(conv.GetMessages()))
				for i, rawMsg := range conv.GetMessages() {
					messages[i] = rawMsg.Message
				}
				zerolog.Ctx(ctx).Debug().
					Int("message_count", len(messages)).
					Stringer("end_of_history_type", conv.GetEndOfHistoryTransferType()).
					Msg("Converting messages to bridge from on-demand history sync")
				resp, err := wa.convertHistorySyncMessages(ctx, portal, portalJID, messages, historySyncConvertOpts{deleteStored: true})
				if err != nil {
					return nil, err
				}
				resp.HasMore = conv.GetEndOfHistoryTransferType() == waHistorySync.Conversation_COMPLETE_BUT_MORE_MESSAGES_REMAIN_ON_PRIMARY
				resp.AggressiveDeduplication = true
				if resp.HasMore {
					resp.Cursor = makeOnDemandAnchorCursor(messages[len(messages)-1])
				}
				return resp, nil
			},
		})
	}
}

func isHistoryHDChild(evt *events.Message) bool {
	if evt.Info.ID != evt.SourceWebMsg.GetKey().GetID() {
		return false
	}
	child := evt.Message.GetAssociatedChildMessage().GetMessage()
	pairedType := cmp.Or(
		child.GetImageMessage().GetContextInfo().GetPairedMediaType(),
		child.GetVideoMessage().GetContextInfo().GetPairedMediaType(),
	)
	return pairedType == waE2E.ContextInfo_HD_IMAGE_CHILD || pairedType == waE2E.ContextInfo_HD_VIDEO_CHILD
}

type historyBundle struct {
	History *waGroupHistory.GroupHistory
	Sharer  types.JID
}

func (wa *WhatsAppClient) addHistoryBundleProfile(ctx context.Context, author networkid.UserID, cm *bridgev2.ConvertedMessage) error {
	ghost, err := wa.Main.Bridge.GetGhostByID(ctx, author)
	if err != nil {
		return fmt.Errorf("failed to get ghost for per-message profile: %w", err)
	}
	ghost.UpdateInfoIfNecessary(ctx, wa.UserLogin, bridgev2.RemoteEventBackfill)
	for _, part := range cm.Parts {
		if part.Content == nil {
			continue
		}
		part.Content.BeeperPerMessageProfile = &event.BeeperPerMessageProfile{
			ID:          string(ghost.ID),
			Displayname: ghost.Name,
			AvatarURL:   &ghost.AvatarMXC,
		}
		part.Content.AddPerMessageProfileFallback()
	}
	return nil
}

func unwrapHistoryMessage(waMsg *waE2E.Message, includeNested bool) *waE2E.Message {
	for waMsg != nil {
		next := events.UnwrapMessage(waMsg)
		if protoMsg := next.GetProtocolMessage(); protoMsg != nil && protoMsg.GetType() == waE2E.ProtocolMessage_MESSAGE_EDIT {
			next = protoMsg.GetEditedMessage()
		} else if includeNested && next.GetAssociatedChildMessage().GetMessage() != nil {
			next = next.GetAssociatedChildMessage().GetMessage()
		} else if includeNested && next.GetCommentMessage().GetMessage() != nil {
			next = next.GetCommentMessage().GetMessage()
		}
		if next == waMsg {
			return next
		}
		waMsg = next
	}
	return nil
}

func extractMessageExpiration(waMsg *waE2E.Message, depth int) uint32 {
	if waMsg == nil || depth > 8 {
		return 0
	}
	unwrapped := unwrapHistoryMessage(waMsg, true)
	if unwrapped == nil {
		return 0
	}
	var dur uint32
	unwrapped.ProtoReflect().Range(func(_ protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		m, ok := v.Interface().(protoreflect.Message)
		if !ok {
			return true
		}
		if withCtx, ok := m.Interface().(interface{ GetContextInfo() *waE2E.ContextInfo }); ok {
			if exp := withCtx.GetContextInfo().GetExpiration(); exp > 0 {
				dur = exp
				return false
			}
		}
		if fp, ok := m.Interface().(*waE2E.FutureProofMessage); ok && fp.GetMessage() != nil {
			if exp := extractMessageExpiration(fp.GetMessage(), depth+1); exp > 0 {
				dur = exp
				return false
			}
		}
		return true
	})
	return dur
}

func getMessageEphemeralDuration(msg *waWeb.WebMessageInfo) uint32 {
	if dur := msg.GetEphemeralDuration(); dur > 0 {
		return dur
	}
	return extractMessageExpiration(msg.GetMessage(), 0)
}

func isExpiredHistoryBundleMessage(msg *waWeb.WebMessageInfo, now uint64) bool {
	if msg.GetKeepInChat().GetKeepType() == waE2E.KeepType_KEEP_FOR_ALL {
		return false
	}
	if expTS := msg.GetEphemeralExpirationTimestamp(); expTS > 0 {
		return expTS <= now
	}
	ts := msg.GetMessageTimestamp()
	if dur := getMessageEphemeralDuration(msg); ts > 0 && dur > 0 {
		return ts <= now && now-ts >= uint64(dur)
	}
	return false
}

func (wa *WhatsAppClient) convertHistoryBundle(ctx context.Context, portal *bridgev2.Portal, portalJID types.JID, bundle *historyBundle, anchor *database.Message) (*bridgev2.FetchMessagesResponse, error) {
	messages := bundle.History.GetMessages()
	if anchor != nil {
		filtered := make([]*waWeb.WebMessageInfo, 0, len(messages))
		for _, msg := range messages {
			if !time.Unix(int64(msg.GetMessageTimestamp()), 0).Before(anchor.Timestamp) {
				filtered = append(filtered, msg)
			}
		}
		messages = filtered
	}
	if len(messages) == 0 {
		return &bridgev2.FetchMessagesResponse{
			Forward:                 true,
			AggressiveDeduplication: true,
		}, nil
	}
	resp, err := wa.convertHistorySyncMessages(ctx, portal, portalJID, messages, historySyncConvertOpts{dedupExisting: true})
	if err != nil {
		return nil, err
	}
	sharer := wa.makeEventSender(ctx, bundle.Sharer)
	for _, msg := range resp.Messages {
		err = wa.addHistoryBundleProfile(ctx, msg.Sender.Sender, msg.ConvertedMessage)
		if err != nil {
			return nil, err
		}
		for _, part := range msg.Parts {
			if part.DBMetadata == nil {
				part.DBMetadata = &waid.MessageMetadata{}
			}
			part.DBMetadata.(*waid.MessageMetadata).FromHistoryBundle = true
		}
		msg.Sender = sharer
	}
	resp.Forward = true
	resp.AggressiveDeduplication = true
	return resp, nil
}

func (wa *WhatsAppClient) handleMessageHistoryBundle(ctx context.Context, info types.MessageInfo, bundle *waE2E.MessageHistoryBundle) {
	log := zerolog.Ctx(ctx).With().
		Str("action", "handle message history bundle").
		Str("message_id", info.ID).
		Stringer("chat_jid", info.Chat).
		Logger()
	ctx = log.WithContext(ctx)
	ownJID, ownLID := wa.JID.ToNonAD(), wa.GetLID().ToNonAD()
	isReceiver := slices.ContainsFunc(bundle.GetMessageHistoryMetadata().GetHistoryReceivers(), func(receiver string) bool {
		jid, err := types.ParseJID(receiver)
		return err == nil && (jid.ToNonAD() == ownJID || jid.ToNonAD() == ownLID)
	})
	if info.Chat.Server != types.GroupServer || !isReceiver {
		log.Debug().Msg("Ignoring message history bundle that isn't for us")
		return
	}
	data, err := wa.Client.Download(ctx, bundle)
	if err != nil {
		log.Err(err).Msg("Failed to download message history bundle")
		return
	}
	reader, err := zlib.NewReader(bytes.NewReader(data))
	if err == nil {
		data, err = io.ReadAll(io.LimitReader(reader, 64*1024*1024+1))
	}
	if err == nil && len(data) > 64*1024*1024 {
		err = fmt.Errorf("message history bundle is too large: %d bytes", len(data))
	}
	if err != nil {
		log.Err(err).Msg("Failed to decompress message history bundle")
		return
	}
	var history waGroupHistory.GroupHistory
	if err = proto.Unmarshal(data, &history); err != nil {
		log.Err(err).Msg("Failed to unmarshal message history bundle")
		return
	} else if len(history.GetMessages()) == 0 {
		log.Debug().Msg("Message history bundle is empty")
		return
	}
	now := uint64(time.Now().Unix())
	history.Messages = slices.DeleteFunc(history.Messages, func(msg *waWeb.WebMessageInfo) bool {
		return msg.GetKey().GetRemoteJID() != info.Chat.String() ||
			msg.GetMessageTimestamp() > wadb.MaxHistoryTimestamp ||
			unwrapHistoryMessage(msg.GetMessage(), true).GetConditionalRevealMessage() != nil ||
			isExpiredHistoryBundleMessage(msg, now)
	})
	if len(history.Messages) == 0 {
		log.Debug().Msg("Message history bundle has no valid messages for this chat")
		return
	}
	sender := info.Sender.String()
	for _, msg := range history.Messages {
		if msg.GetKey().GetFromMe() {
			msg.Key.FromMe = proto.Bool(false)
			msg.Participant = proto.String(sender)
		} else if msg.Key != nil && msg.GetParticipant() == "" && msg.Key.GetParticipant() == "" {
			msg.Key.FromMe = proto.Bool(true)
		}
		for _, reaction := range msg.GetReactions() {
			if reaction.GetKey().GetFromMe() {
				reaction.Key.FromMe = proto.Bool(false)
				reaction.Key.Participant = proto.String(sender)
			} else if reaction.Key != nil && reaction.Key.GetParticipant() == "" {
				reaction.Key.FromMe = proto.Bool(true)
			}
		}
	}
	log.Debug().Int("message_count", len(history.Messages)).Msg("Received message history bundle")
	wa.UserLogin.QueueRemoteEvent(&simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatResync,
			PortalKey:    wa.makeWAPortalKey(info.Chat),
			CreatePortal: true,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("history_bundle_id", info.ID)
			},
		},
		CheckNeedsBackfillFunc: func(ctx context.Context, latestMessage *database.Message) (bool, error) {
			return true, nil
		},
		BundledBackfillData: &historyBundle{History: &history, Sharer: info.Sender},
	})
}

func (wa *WhatsAppClient) convertHistorySyncMessage(
	ctx context.Context, cli *whatsmeow.Client, portal *bridgev2.Portal, info *types.MessageInfo, msg, rawMsg *waE2E.Message, isViewOnce bool, reactions []*waWeb.Reaction, pollUpdates []*waWeb.PollUpdate,
) (*bridgev2.BackfillMessage, *wadb.MediaRequest) {
	// New messages turn these into edits, but in backfill we only have the last version,
	// so no need to do the edit thing. Instead, just unwrap the message.
	if msg.GetAssociatedChildMessage().GetMessage() != nil {
		msg = msg.GetAssociatedChildMessage().GetMessage()
	}
	// TODO use proper intent
	intent := wa.Main.Bridge.Bot
	msgID := waid.MakeMessageIDWithAltSender(info.Chat, info.Sender, info.SenderAlt, info.ID)
	wrapped := &bridgev2.BackfillMessage{
		ConvertedMessage: wa.Main.MsgConv.ToMatrix(ctx, portal, cli, intent, msg, rawMsg, info, isViewOnce, true, nil),
		Sender:           wa.makeEventSender(ctx, pickLID(info.Sender, info.SenderAlt)),
		ID:               msgID,
		TxnID:            networkid.TransactionID(msgID),
		Timestamp:        info.Timestamp,
		StreamOrder:      info.Timestamp.Unix(),
		Reactions:        make([]*bridgev2.BackfillReaction, 0, len(reactions)),
	}
	mediaReq := wa.processFailedMedia(ctx, portal.PortalKey, wrapped.ID, wrapped.ConvertedMessage, true)
	for _, reaction := range reactions {
		var sender types.JID
		if reaction.GetKey().GetFromMe() {
			sender = wa.GetLID()
		} else if reaction.GetKey().GetParticipant() != "" {
			sender, _ = types.ParseJID(*reaction.Key.Participant)
		} else if info.Chat.Server == types.DefaultUserServer || info.Chat.Server == types.HiddenUserServer || info.Chat.Server == types.BotServer {
			sender = info.Chat
		}
		if sender.IsEmpty() {
			continue
		}
		wrapped.Reactions = append(wrapped.Reactions, &bridgev2.BackfillReaction{
			TargetPart: ptr.Ptr(networkid.PartID("")),
			Timestamp:  time.UnixMilli(reaction.GetSenderTimestampMS()),
			Sender:     wa.makeEventSender(ctx, sender),
			Emoji:      reaction.GetText(),
		})
	}
	if len(pollUpdates) > 0 && len(wrapped.Parts) > 0 && wrapped.Parts[0].Type == event.EventUnstablePollStart {
		wrapped.PollVotes = wa.convertHistorySyncPollVotes(ctx, info, pollUpdates)
	}
	return wrapped, mediaReq
}

func (wa *WhatsAppClient) convertHistorySyncPollVotes(ctx context.Context, info *types.MessageInfo, updates []*waWeb.PollUpdate) []*bridgev2.BackfillPollVote {
	votes := make([]*bridgev2.BackfillPollVote, 0, len(updates))
	for _, update := range updates {
		key := update.GetPollUpdateMessageKey()
		if update.GetVote() == nil || key.GetID() == "" {
			continue
		}
		var sender, senderAlt types.JID
		if key.GetFromMe() {
			// Same sender as whatsmeow's ParseWebMessage, so the ID matches the vote if it was bridged live.
			if info.Chat.Server == types.HiddenUserServer {
				sender = wa.GetLID()
			} else {
				sender = wa.JID.ToNonAD()
				senderAlt = wa.GetLID()
			}
		} else if key.GetParticipant() != "" {
			sender, _ = types.ParseJID(key.GetParticipant())
		} else if info.Chat.Server == types.DefaultUserServer || info.Chat.Server == types.HiddenUserServer || info.Chat.Server == types.BotServer {
			sender = info.Chat
		}
		if sender.IsEmpty() {
			continue
		}
		sender = sender.ToNonAD()
		if sender.Server == types.DefaultUserServer && senderAlt.IsEmpty() {
			lid, err := wa.GetStore().LIDs.GetLIDForPN(ctx, sender)
			if err != nil {
				zerolog.Ctx(ctx).Err(err).Stringer("pn", sender).Msg("Failed to get LID for poll voter in history sync")
			} else if !lid.IsEmpty() {
				senderAlt = lid
			}
		}
		answers := exslices.CastFunc(update.GetVote().GetSelectedOptions(), hex.EncodeToString)
		var ts time.Time
		if update.GetSenderTimestampMS() > 0 {
			ts = time.UnixMilli(update.GetSenderTimestampMS())
		}
		votes = append(votes, &bridgev2.BackfillPollVote{
			ID:        waid.MakeMessageIDWithAltSender(info.Chat, sender, senderAlt, key.GetID()),
			Timestamp: ts,
			Sender:    wa.makeEventSender(ctx, pickLID(sender, senderAlt)),
			Answers:   answers,
		})
	}
	return votes
}
