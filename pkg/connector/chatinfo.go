package connector

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/jsontime"
	"go.mau.fi/util/ptr"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-whatsapp/pkg/connector/wadb"
	"go.mau.fi/mautrix-whatsapp/pkg/waid"
)

func (wa *WhatsAppClient) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	portalJID, err := waid.ParsePortalID(portal.ID)
	if err != nil {
		return nil, err
	}
	return wa.getChatInfo(ctx, portalJID, nil, portal.MXID == "")
}

var ErrBroadcastList = errors.New("broadcast list bridging is currently not supported")
var ErrNewsletterNotFound = errors.New("newsletter doesn't exist")

func isInaccessibleChatError(err error) bool {
	return errors.Is(err, whatsmeow.ErrNotInGroup) ||
		errors.Is(err, whatsmeow.ErrGroupNotFound) ||
		errors.Is(err, ErrNewsletterNotFound)
}

func (wa *WhatsAppClient) isChatInaccessible(jid types.JID) bool {
	ts, ok := wa.inaccessibleChats.Get(jid.ToNonAD())
	return ok && time.Since(ts) < time.Hour
}

func (wa *WhatsAppClient) getChatInfo(ctx context.Context, portalJID types.JID, conv *wadb.Conversation, isNew bool) (wrapped *bridgev2.ChatInfo, err error) {
	switch portalJID.Server {
	case types.DefaultUserServer, types.HiddenUserServer, types.BotServer:
		wrapped = wa.wrapDMInfo(ctx, portalJID)
		if portalJID == types.MuseJID {
			go wa.requestMuseProfile(context.WithoutCancel(ctx))
		}
	case types.BroadcastServer:
		if portalJID == types.StatusBroadcastJID {
			wrapped = wa.wrapStatusBroadcastInfo(ctx)
		} else {
			return nil, ErrBroadcastList
		}
	case types.GroupServer:
		if isNew && wa.isChatInaccessible(portalJID) {
			return nil, whatsmeow.ErrNotInGroup
		}
		info, err := wa.Client.GetGroupInfo(ctx, portalJID)
		if err != nil {
			if isInaccessibleChatError(err) {
				wa.inaccessibleChats.Set(portalJID.ToNonAD(), time.Now())
			}
			return nil, err
		}
		wa.inaccessibleChats.Delete(portalJID.ToNonAD())
		wrapped = wa.wrapGroupInfo(ctx, info)
		wrapped.ExtraUpdates = bridgev2.MergeExtraUpdaters(wrapped.ExtraUpdates, updatePortalLastSyncAt)
	case types.NewsletterServer:
		if isNew && wa.isChatInaccessible(portalJID) {
			return nil, ErrNewsletterNotFound
		}
		info, err := wa.Client.GetNewsletterInfo(ctx, portalJID)
		if err != nil {
			return nil, err
		} else if info == nil || info.ID.IsEmpty() {
			wa.inaccessibleChats.Set(portalJID.ToNonAD(), time.Now())
			return nil, ErrNewsletterNotFound
		}
		wa.inaccessibleChats.Delete(portalJID.ToNonAD())
		wrapped = wa.wrapNewsletterInfo(ctx, info)
	default:
		return nil, fmt.Errorf("unsupported server %s", portalJID.Server)
	}
	wa.addExtrasToWrapped(ctx, portalJID, wrapped, conv, isNew)
	return wrapped, nil
}

func (wa *WhatsAppClient) addExtrasToWrapped(ctx context.Context, portalJID types.JID, wrapped *bridgev2.ChatInfo, conv *wadb.Conversation, isNew bool) {
	if isNew {
		if conv == nil {
			var err error
			conv, err = wa.Main.DB.Conversation.Get(ctx, wa.UserLogin.ID, portalJID)
			if err != nil {
				zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to get history sync conversation info")
			}
		}
		if conv != nil {
			wa.applyHistoryInfo(wrapped, conv)
		}
	}
	wa.applyChatSettings(ctx, portalJID, wrapped)
}

func updatePortalLastSyncAt(_ context.Context, portal *bridgev2.Portal) bool {
	meta := portal.Metadata.(*waid.PortalMetadata)
	forceSave := ResyncMinInterval < 24*time.Hour || time.Since(meta.LastSync.Time) > 24*time.Hour
	meta.LastSync = jsontime.UnixNow()
	return forceSave
}

func updateDisappearingTimerSetAt(ts int64) bridgev2.ExtraUpdater[*bridgev2.Portal] {
	return func(_ context.Context, portal *bridgev2.Portal) bool {
		meta := portal.Metadata.(*waid.PortalMetadata)
		if meta.DisappearingTimerSetAt != ts {
			meta.DisappearingTimerSetAt = ts
			return true
		}
		return false
	}
}

func (wa *WhatsAppClient) applyChatSettings(ctx context.Context, chatID types.JID, info *bridgev2.ChatInfo) {
	chat, err := wa.GetStore().ChatSettings.GetChatSettings(ctx, chatID)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to get chat settings")
		return
	}
	if !chat.Found {
		chatID, err = wa.GetStore().GetAltJID(ctx, chatID)
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to get alternate JID to get chat settings")
			return
		}
		chat, err = wa.GetStore().ChatSettings.GetChatSettings(ctx, chatID)
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to get chat settings with alternate JID")
			return
		}
	}
	wa.appStateRecoveryLock.Lock()
	_, muteStateBroken := wa.UserLogin.Metadata.(*waid.UserLoginMetadata).AppStateRecoveryAttempted[appstate.WAPatchRegularHigh]
	wa.appStateRecoveryLock.Unlock()
	userLocal := &bridgev2.UserLocalPortalInfo{}
	if !muteStateBroken {
		userLocal.MutedUntil = ptr.Ptr(chat.MutedUntil)
	} else if info.UserLocal != nil {
		userLocal.MutedUntil = info.UserLocal.MutedUntil
	}
	info.UserLocal = userLocal
	if chat.Pinned {
		info.UserLocal.Tag = ptr.Ptr(wa.Main.Config.PinnedTag)
	} else if chat.Archived {
		info.UserLocal.Tag = ptr.Ptr(wa.Main.Config.ArchiveTag)
		info.UserLocal.DoneOnCreate = true
	}
}

func (wa *WhatsAppClient) applyHistoryInfo(info *bridgev2.ChatInfo, conv *wadb.Conversation) {
	if conv == nil {
		return
	}
	info.CanBackfill = true
	info.UserLocal = &bridgev2.UserLocalPortalInfo{
		MutedUntil: ptr.Ptr(conv.MuteEndTime),
	}
	if ptr.Val(conv.Pinned) {
		info.UserLocal.Tag = ptr.Ptr(wa.Main.Config.PinnedTag)
	} else if ptr.Val(conv.Archived) {
		info.UserLocal.Tag = ptr.Ptr(wa.Main.Config.ArchiveTag)
		info.UserLocal.DoneOnCreate = true
	}
	if info.Disappear == nil && ptr.Val(conv.EphemeralExpiration) > 0 {
		info.Disappear = &database.DisappearingSetting{
			Type:  event.DisappearingTypeAfterSend,
			Timer: time.Duration(*conv.EphemeralExpiration) * time.Second,
		}
		if conv.EphemeralSettingTimestamp != nil {
			info.ExtraUpdates = bridgev2.MergeExtraUpdaters(info.ExtraUpdates, updateDisappearingTimerSetAt(*conv.EphemeralSettingTimestamp))
		}
	}
}

const StatusBroadcastTopic = "WhatsApp status updates from your contacts"
const StatusBroadcastName = "WhatsApp Status Broadcast"
const BroadcastTopic = "WhatsApp broadcast list"
const UnnamedBroadcastName = "Unnamed broadcast list"
const PrivateChatTopic = "WhatsApp private chat"
const BotChatTopic = "WhatsApp chat with a bot"

func (wa *WhatsAppClient) wrapDMInfo(ctx context.Context, jid types.JID) *bridgev2.ChatInfo {
	ownID := wa.JID
	if jid.Server == types.HiddenUserServer {
		ownID = wa.GetLID()
	}
	info := &bridgev2.ChatInfo{
		Type:  ptr.Ptr(database.RoomTypeDM),
		Topic: ptr.Ptr(PrivateChatTopic),
		Members: &bridgev2.ChatMemberList{
			IsFull:           true,
			TotalMemberCount: 2,
			OtherUserID:      waid.MakeUserID(jid),
			MemberMap: map[networkid.UserID]bridgev2.ChatMember{
				waid.MakeUserID(jid):   {EventSender: wa.makeEventSender(ctx, jid)},
				waid.MakeUserID(ownID): {EventSender: wa.makeEventSender(ctx, ownID)},
			},
			PowerLevels: &bridgev2.PowerLevelOverrides{
				Events: map[event.Type]int{
					event.StateRoomName:                0,
					event.StateRoomAvatar:              0,
					event.StateTopic:                   0,
					event.StateBeeperDisappearingTimer: 0,
				},
			},
			ExcludeChangesFromTimeline: true,
		},
		ExcludeChangesFromTimeline: true,
	}
	var err error
	info.UserBlocked, err = wa.isUserBlocked(ctx, jid)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to get blocked state")
	}
	if jid.Server == types.BotServer {
		info.Topic = ptr.Ptr(BotChatTopic)
	}
	if wa.IsOwnJID(jid) {
		// For chats with self, force-split the members so the user's own ghost is always in the room.
		info.Members.MemberMap = map[networkid.UserID]bridgev2.ChatMember{
			waid.MakeUserID(jid): {EventSender: bridgev2.EventSender{Sender: waid.MakeUserID(jid)}},
			"":                   {EventSender: bridgev2.EventSender{IsFromMe: true}},
		}
	}
	return info
}

func (wa *WhatsAppClient) wrapStatusBroadcastInfo(ctx context.Context) *bridgev2.ChatInfo {
	userLocal := &bridgev2.UserLocalPortalInfo{}
	if wa.Main.Config.MuteStatusBroadcast {
		userLocal.MutedUntil = ptr.Ptr(event.MutedForever)
	}
	if wa.Main.Config.StatusBroadcastTag != "" {
		userLocal.Tag = ptr.Ptr(wa.Main.Config.StatusBroadcastTag)
	}
	return &bridgev2.ChatInfo{
		Name:  ptr.Ptr(StatusBroadcastName),
		Topic: ptr.Ptr(StatusBroadcastTopic),
		Members: &bridgev2.ChatMemberList{
			IsFull: false,
			MemberMap: map[networkid.UserID]bridgev2.ChatMember{
				waid.MakeUserID(wa.GetLID()): {EventSender: wa.makeEventSender(ctx, wa.GetLID())},
			},
		},
		Type:        ptr.Ptr(database.RoomTypeDefault),
		UserLocal:   userLocal,
		CanBackfill: false,
	}
}

const (
	nobodyPL     = 99
	superAdminPL = 75
	adminPL      = 50
	defaultPL    = 0
)

const maxAllMentionMembers = 32

func setDefaultSubGroupFlag(isCommunityAnnouncementGroup bool) bridgev2.ExtraUpdater[*bridgev2.Portal] {
	return func(_ context.Context, portal *bridgev2.Portal) bool {
		meta := portal.Metadata.(*waid.PortalMetadata)
		if meta.CommunityAnnouncementGroup != isCommunityAnnouncementGroup {
			meta.CommunityAnnouncementGroup = isCommunityAnnouncementGroup
			return true
		}
		return false
	}
}

func setAddressingMode(mode types.AddressingMode) bridgev2.ExtraUpdater[*bridgev2.Portal] {
	return func(_ context.Context, portal *bridgev2.Portal) bool {
		meta := portal.Metadata.(*waid.PortalMetadata)
		if meta.AddressingMode != mode {
			meta.AddressingMode = mode
			return true
		}
		return false
	}
}

func setTopicID(id, topic string) bridgev2.ExtraUpdater[*bridgev2.Portal] {
	return func(_ context.Context, portal *bridgev2.Portal) bool {
		meta := portal.Metadata.(*waid.PortalMetadata)
		if meta.TopicID != id && portal.Topic == topic {
			meta.TopicID = id
			return true
		}
		return false
	}
}

func (wa *WhatsAppClient) wrapGroupInfo(ctx context.Context, info *types.GroupInfo) *bridgev2.ChatInfo {
	sendEventPL := defaultPL
	// Community announcement groups allow non-admins to send threaded replies.
	// Power levels can't represent that, but the power level is checked separately when handling messages.
	if info.IsAnnounce && !info.IsDefaultSubGroup {
		sendEventPL = adminPL
	}
	metaChangePL := defaultPL
	if info.IsLocked {
		metaChangePL = adminPL
	}
	roomMentionPL := defaultPL
	if max(len(info.Participants), info.ParticipantCount) > maxAllMentionMembers {
		roomMentionPL = adminPL
	}
	extraUpdater := bridgev2.MergeExtraUpdaters(
		wa.makePortalAvatarFetcher("", types.EmptyJID, time.Time{}),
		setDefaultSubGroupFlag(info.IsDefaultSubGroup && info.IsAnnounce),
		setAddressingMode(info.AddressingMode),
		setTopicID(info.TopicID, info.Topic),
	)
	syncAllMembers := wa.Main.Config.MaxMemberSync < 0 || len(info.Participants) < wa.Main.Config.MaxMemberSync
	wrapped := &bridgev2.ChatInfo{
		Name:  ptr.Ptr(info.Name),
		Topic: ptr.Ptr(info.Topic),
		Members: &bridgev2.ChatMemberList{
			IsFull:           !info.IsIncognito && !info.IsParent && syncAllMembers,
			TotalMemberCount: len(info.Participants),
			MemberMap:        make(map[networkid.UserID]bridgev2.ChatMember, len(info.Participants)),
			PowerLevels: &bridgev2.PowerLevelOverrides{
				EventsDefault: &sendEventPL,
				StateDefault:  ptr.Ptr(nobodyPL),
				Ban:           ptr.Ptr(nobodyPL),
				RoomMention:   &roomMentionPL,
				// TODO allow invites if bridge config says to allow them, or maybe if relay mode is enabled?
				Events: map[event.Type]int{
					event.StateRoomName:                metaChangePL,
					event.StateRoomAvatar:              metaChangePL,
					event.StateTopic:                   metaChangePL,
					event.EventEncrypted:               defaultPL, // Need to always allow encrypted events for poll responses
					event.EventReaction:                defaultPL,
					event.EventRedaction:               defaultPL,
					event.EventUnstablePollResponse:    defaultPL,
					event.StateBeeperDisappearingTimer: metaChangePL,
				},
			},
		},
		ExcludeChangesFromTimeline: true,
		Disappear: &database.DisappearingSetting{
			Type:  event.DisappearingTypeAfterSend,
			Timer: time.Duration(info.DisappearingTimer) * time.Second,
		},
		ExtraUpdates: extraUpdater,
	}
	var hasSelf bool
	for _, pcp := range info.Participants {
		member := bridgev2.ChatMember{
			EventSender: wa.makeEventSender(ctx, pcp.JID),
			Membership:  event.MembershipJoin,
		}
		if member.EventSender.IsFromMe {
			hasSelf = true
		}
		if pcp.IsSuperAdmin {
			member.PowerLevel = ptr.Ptr(superAdminPL)
		} else if pcp.IsAdmin {
			member.PowerLevel = ptr.Ptr(adminPL)
		} else {
			if !syncAllMembers && !member.EventSender.IsFromMe {
				continue
			}
			member.PowerLevel = ptr.Ptr(defaultPL)
		}
		member.MemberEventExtra = map[string]any{
			"com.beeper.exclude_from_timeline": true,
		}
		wrapped.Members.MemberMap.Set(member)
		if pcp.JID.Server == types.HiddenUserServer && !pcp.PhoneNumber.IsEmpty() {
			wrapped.Members.MemberMap.Add(bridgev2.ChatMember{
				EventSender:    bridgev2.EventSender{Sender: waid.MakeUserID(pcp.PhoneNumber)},
				Membership:     event.MembershipLeave,
				PrevMembership: event.MembershipJoin,
				MemberEventExtra: map[string]any{
					"com.beeper.exclude_from_timeline": true,
				},
			})
		}
	}
	if info.IsParent && !hasSelf && info.AddressingMode == types.AddressingModeLID {
		wrapped.Members.MemberMap.Add(bridgev2.ChatMember{EventSender: wa.makeEventSender(ctx, wa.GetLID())})
	}

	if !info.LinkedParentJID.IsEmpty() {
		wrapped.ParentID = ptr.Ptr(waid.MakePortalID(info.LinkedParentJID))
	}
	if info.IsParent {
		wrapped.Type = ptr.Ptr(database.RoomTypeSpace)
	} else {
		wrapped.Type = ptr.Ptr(database.RoomTypeDefault)
	}
	return wrapped
}

func (wa *WhatsAppClient) wrapGroupInfoChange(ctx context.Context, evt *events.GroupInfo) *bridgev2.ChatInfoChange {
	var changes *bridgev2.ChatInfo
	if evt.Name != nil || evt.Topic != nil || evt.Ephemeral != nil || evt.Unlink != nil || evt.Link != nil {
		changes = &bridgev2.ChatInfo{}
		if evt.Name != nil {
			changes.Name = &evt.Name.Name
		}
		if evt.Topic != nil {
			changes.Topic = &evt.Topic.Topic
			changes.ExtraUpdates = bridgev2.MergeExtraUpdaters(changes.ExtraUpdates, setTopicID(evt.Topic.TopicID, evt.Topic.Topic))
		}
		if evt.Ephemeral != nil {
			changes.Disappear = &database.DisappearingSetting{
				Type:  event.DisappearingTypeAfterSend,
				Timer: time.Duration(evt.Ephemeral.DisappearingTimer) * time.Second,
			}
			if !evt.Ephemeral.IsEphemeral {
				changes.Disappear = &database.DisappearingSetting{}
			}
		}
		if evt.Unlink != nil {
			// TODO ensure this doesn't race with link to a new group?
			changes.ParentID = ptr.Ptr(networkid.PortalID(""))
		}
		if evt.Link != nil && evt.Link.Type == types.GroupLinkChangeTypeParent {
			changes.ParentID = ptr.Ptr(waid.MakePortalID(evt.Link.Group.JID))
		}
	}
	var memberChanges *bridgev2.ChatMemberList
	if evt.Join != nil || evt.Leave != nil || evt.Promote != nil || evt.Demote != nil {
		memberChanges = &bridgev2.ChatMemberList{
			MemberMap: make(map[networkid.UserID]bridgev2.ChatMember),
		}
		for _, userID := range evt.Join {
			memberChanges.MemberMap[waid.MakeUserID(userID)] = bridgev2.ChatMember{
				EventSender: wa.makeEventSender(ctx, userID),
			}
		}
		for _, userID := range evt.Promote {
			memberChanges.MemberMap[waid.MakeUserID(userID)] = bridgev2.ChatMember{
				EventSender: wa.makeEventSender(ctx, userID),
				PowerLevel:  ptr.Ptr(adminPL),
			}
		}
		for _, userID := range evt.Demote {
			memberChanges.MemberMap[waid.MakeUserID(userID)] = bridgev2.ChatMember{
				EventSender: wa.makeEventSender(ctx, userID),
				PowerLevel:  ptr.Ptr(defaultPL),
			}
		}
		for _, userID := range evt.Leave {
			memberChanges.MemberMap[waid.MakeUserID(userID)] = bridgev2.ChatMember{
				EventSender: wa.makeEventSender(ctx, userID),
				Membership:  event.MembershipLeave,
			}
		}
	}
	if evt.Announce != nil || evt.Locked != nil {
		if memberChanges == nil {
			memberChanges = &bridgev2.ChatMemberList{}
		}
		memberChanges.PowerLevels = &bridgev2.PowerLevelOverrides{
			Events: make(map[event.Type]int),
		}
		if evt.Announce != nil {
			if evt.Announce.IsAnnounce {
				memberChanges.PowerLevels.EventsDefault = ptr.Ptr(adminPL)
			} else {
				memberChanges.PowerLevels.EventsDefault = ptr.Ptr(defaultPL)
			}
			memberChanges.PowerLevels.Events[event.EventEncrypted] = defaultPL
			memberChanges.PowerLevels.Events[event.EventReaction] = defaultPL
			memberChanges.PowerLevels.Events[event.EventRedaction] = defaultPL
			memberChanges.PowerLevels.Events[event.EventUnstablePollResponse] = defaultPL
		}
		if evt.Locked != nil {
			metaChangePL := defaultPL
			if evt.Locked.IsLocked {
				metaChangePL = adminPL
			}
			memberChanges.PowerLevels.Events[event.StateRoomName] = metaChangePL
			memberChanges.PowerLevels.Events[event.StateRoomAvatar] = metaChangePL
			memberChanges.PowerLevels.Events[event.StateTopic] = metaChangePL
		}
	}
	return &bridgev2.ChatInfoChange{
		ChatInfo:      changes,
		MemberChanges: memberChanges,
	}
}

func (wa *WhatsAppClient) makePortalAvatarFetcher(avatarID string, sender types.JID, ts time.Time) func(context.Context, *bridgev2.Portal) bool {
	return func(ctx context.Context, portal *bridgev2.Portal) bool {
		jid, _ := waid.ParsePortalID(portal.ID)
		existingID := string(portal.AvatarID)
		if avatarID != "" && avatarID == existingID {
			return false
		}
		if existingID == "remove" || existingID == "unauthorized" {
			existingID = ""
		}
		var wrappedAvatar *bridgev2.Avatar
		avatar, err := wa.Client.GetProfilePictureInfo(ctx, jid, &whatsmeow.GetProfilePictureParams{
			ExistingID:  existingID,
			IsCommunity: portal.RoomType == database.RoomTypeSpace,
		})
		if errors.Is(err, whatsmeow.ErrProfilePictureNotSet) {
			wrappedAvatar = &bridgev2.Avatar{
				ID:     "remove",
				Remove: true,
			}
		} else if errors.Is(err, whatsmeow.ErrProfilePictureUnauthorized) {
			wrappedAvatar = &bridgev2.Avatar{
				ID:     "unauthorized",
				Remove: true,
			}
		} else if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to get avatar info")
			return false
		} else if avatar == nil {
			return false
		} else if wa.Main.MsgConv.DirectMedia {
			wrappedAvatar, err = wa.makeDirectMediaAvatar(ctx, jid, avatar, portal.RoomType == database.RoomTypeSpace)
			if err != nil {
				zerolog.Ctx(ctx).Err(err).Msg("Failed to prepare direct media avatar")
				return false
			}
		} else {
			wrappedAvatar = &bridgev2.Avatar{
				ID: networkid.AvatarID(avatar.ID),
				Get: func(ctx context.Context) ([]byte, error) {
					return wa.Client.DownloadMediaWithOnlyPath(ctx, avatar.DirectPath)
				},
			}
		}
		var evtSender bridgev2.EventSender
		if !sender.IsEmpty() {
			evtSender = wa.makeEventSender(ctx, sender)
		}
		senderIntent, ok := portal.GetIntentFor(ctx, evtSender, wa.UserLogin, bridgev2.RemoteEventChatInfoChange)
		if !ok {
			return false
		}
		//lint:ignore SA1019 TODO invent a cleaner way to fetch avatar metadata before updating?
		return portal.Internal().UpdateAvatar(ctx, wrappedAvatar, senderIntent, ts, false)
	}
}

func (wa *WhatsAppClient) wrapNewsletterInfo(ctx context.Context, info *types.NewsletterMetadata) *bridgev2.ChatInfo {
	ownPowerLevel := defaultPL
	var mutedUntil *time.Time
	if info.ViewerMeta != nil {
		switch info.ViewerMeta.Role {
		case types.NewsletterRoleAdmin:
			ownPowerLevel = adminPL
		case types.NewsletterRoleOwner:
			ownPowerLevel = superAdminPL
		}
		switch info.ViewerMeta.Mute {
		case types.NewsletterMuteOn:
			mutedUntil = &event.MutedForever
		case types.NewsletterMuteOff:
			mutedUntil = &bridgev2.Unmuted
		}
	}
	avatar := &bridgev2.Avatar{}
	// TODO direct media for newsletter avatars
	if info.ThreadMeta.Picture != nil {
		avatar.ID = networkid.AvatarID(info.ThreadMeta.Picture.ID)
		avatar.Get = func(ctx context.Context) ([]byte, error) {
			return wa.Client.DownloadMediaWithOnlyPath(ctx, info.ThreadMeta.Picture.DirectPath)
		}
	} else if info.ThreadMeta.Preview.ID != "" {
		avatar.ID = networkid.AvatarID(info.ThreadMeta.Preview.ID)
		avatar.Get = func(ctx context.Context) ([]byte, error) {
			meta, err := wa.Client.GetNewsletterInfo(ctx, info.ID)
			if err != nil {
				return nil, fmt.Errorf("failed to fetch full res avatar info: %w", err)
			} else if meta.ThreadMeta.Picture == nil {
				return nil, fmt.Errorf("full res avatar info is missing")
			}
			return wa.Client.DownloadMediaWithOnlyPath(ctx, meta.ThreadMeta.Picture.DirectPath)
		}
	} else {
		avatar.ID = "remove"
		avatar.Remove = true
	}
	return &bridgev2.ChatInfo{
		Name:   ptr.Ptr(info.ThreadMeta.Name.Text),
		Topic:  ptr.Ptr(info.ThreadMeta.Description.Text),
		Avatar: avatar,
		UserLocal: &bridgev2.UserLocalPortalInfo{
			MutedUntil: mutedUntil,
		},
		Members: &bridgev2.ChatMemberList{
			TotalMemberCount: info.ThreadMeta.SubscriberCount,
			MemberMap: map[networkid.UserID]bridgev2.ChatMember{
				waid.MakeUserID(wa.GetLID()): {
					EventSender: wa.makeEventSender(ctx, wa.GetLID()),
					PowerLevel:  &ownPowerLevel,
				},
			},
			PowerLevels: &bridgev2.PowerLevelOverrides{
				EventsDefault: ptr.Ptr(adminPL),
				StateDefault:  ptr.Ptr(nobodyPL),
				Ban:           ptr.Ptr(nobodyPL),
				Events: map[event.Type]int{
					event.StateRoomName:   adminPL,
					event.StateRoomAvatar: adminPL,
					event.StateTopic:      adminPL,
					event.EventReaction:   defaultPL,
					event.EventRedaction:  defaultPL,
					// TODO support poll votes in channels
					//event.EventUnstablePollResponse: defaultPL,
				},
			},
		},
		Type: ptr.Ptr(database.RoomTypeDefault),
	}
}

func (wa *WhatsAppClient) isUserBlocked(ctx context.Context, jid types.JID) (*bool, error) {
	wa.blocklistLock.Lock()
	defer wa.blocklistLock.Unlock()
	meta := wa.UserLogin.Metadata.(*waid.UserLoginMetadata)
	blocklist := meta.Blocklist
	if blocklist == nil {
		runHandlers := wa.resyncBlocklistUnlocked(ctx)
		go runHandlers()
		blocklist = meta.Blocklist
	}
	if blocklist == nil {
		return nil, nil
	}
	return new(blocklist.IsBlocked(jid)), nil
}

var _ bridgev2.MatrixSendErrorHandlingNetworkAPI = (*WhatsAppClient)(nil)

func (wa *WhatsAppClient) HandleMatrixSendError(ctx context.Context, sendErr *bridgev2.MatrixSendError) bool {
	if !errors.Is(sendErr.Err, mautrix.MForbidden) || sendErr.Portal.MXID == "" {
		return false
	}
	portalJID, err := waid.ParsePortalID(sendErr.Portal.ID)
	if err != nil || portalJID.Server != types.GroupServer {
		return false
	}
	if wa.Client == nil || !wa.Client.IsConnected() {
		return false
	}
	log := zerolog.Ctx(ctx)
	pl, err := wa.Main.Bridge.Matrix.GetPowerLevels(ctx, sendErr.Portal.MXID)
	if err != nil {
		log.Err(err).Msg("Failed to get power levels to check forbidden send")
		return false
	}
	requiredLevel := max(pl.GetEventLevel(sendErr.EventType), pl.GetEventLevel(event.EventEncrypted))
	if pl.GetUserLevel(sendErr.Intent.GetMXID()) >= requiredLevel {
		return false
	}
	if prev, ok := wa.forbiddenResyncChecks.Get(portalJID); ok && time.Since(prev) < time.Hour {
		return false
	}
	wa.forbiddenResyncChecks.Set(portalJID, time.Now())
	info, err := wa.Client.GetGroupInfo(ctx, portalJID)
	if err != nil {
		log.Err(err).Msg("Failed to get group info after forbidden send")
		return false
	}
	wrapped := wa.wrapGroupInfo(ctx, info)
	log.Debug().Int("required_level", requiredLevel).Msg("Updating group power levels after homeserver rejected event")
	sendErr.Portal.UpdateInfo(ctx, &bridgev2.ChatInfo{
		Members: wrapped.Members,
	}, wa.UserLogin, nil, time.Time{})
	pl, err = wa.Main.Bridge.Matrix.GetPowerLevels(ctx, sendErr.Portal.MXID)
	if err != nil || pl.GetUserLevel(sendErr.Intent.GetMXID()) < max(pl.GetEventLevel(sendErr.EventType), pl.GetEventLevel(event.EventEncrypted)) {
		return false
	}
	wa.forbiddenResyncChecks.Delete(portalJID)
	return true
}
