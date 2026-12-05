package connector

import (
	"context"
	"maps"
	"strconv"
	"time"

	"go.mau.fi/util/ffmpeg"
	"go.mau.fi/util/jsontime"
	"go.mau.fi/util/ptr"
	"go.mau.fi/whatsmeow/types"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-whatsapp/pkg/waid"
)

var WhatsAppGeneralCaps = &bridgev2.NetworkGeneralCapabilities{
	DisappearingMessages: true,
	AggressiveUpdateInfo: true,
	ImplicitReadReceipts: true,
	Provisioning: bridgev2.ProvisioningCapabilities{
		ImagePackImport: true,
		ResolveIdentifier: bridgev2.ResolveIdentifierCapabilities{
			CreateDM:    true,
			LookupPhone: true,
			ContactList: true,
		},
		GroupCreation: map[string]bridgev2.GroupTypeCapabilities{
			"group": {
				TypeDescription: "a group chat",

				Name:         bridgev2.GroupFieldCapability{Allowed: true, MaxLength: 100},
				Disappear:    bridgev2.GroupFieldCapability{Allowed: true, DisappearSettings: waDisappearingCap},
				Participants: bridgev2.GroupFieldCapability{Allowed: true, Required: true, MinLength: 1},
				Parent:       bridgev2.GroupFieldCapability{Allowed: true},
			},
		},
	},
}

var waDisappearingCap = &event.DisappearingTimerCapability{
	Types: []event.DisappearingType{event.DisappearingTypeAfterSend},
	Timers: []jsontime.Milliseconds{
		jsontime.MS(24 * time.Hour),      // 24 hours
		jsontime.MS(7 * 24 * time.Hour),  // 7 days
		jsontime.MS(90 * 24 * time.Hour), // 90 days
	},
}

func (wa *WhatsAppConnector) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	return WhatsAppGeneralCaps
}

func (wa *WhatsAppConnector) GetBridgeInfoVersion() (info, caps int) {
	return 1, 12
}

const WAMaxFileSize = 2000 * 1024 * 1024
const EditMaxAge = 15 * time.Minute
const MaxTextLength = 65536

func supportedIfFFmpeg() event.CapabilitySupportLevel {
	if ffmpeg.Supported() {
		return event.CapLevelPartialSupport
	}
	return event.CapLevelRejected
}

func capID() string {
	base := "fi.mau.whatsapp.capabilities.2026_11_17"
	if ffmpeg.Supported() {
		return base + "+ffmpeg"
	}
	return base
}

var whatsappCaps = &event.RoomFeatures{
	ID: capID(),

	Formatting: map[event.FormattingFeature]event.CapabilitySupportLevel{
		event.FmtBold:          event.CapLevelFullySupported,
		event.FmtItalic:        event.CapLevelFullySupported,
		event.FmtStrikethrough: event.CapLevelFullySupported,
		event.FmtInlineCode:    event.CapLevelFullySupported,
		event.FmtCodeBlock:     event.CapLevelFullySupported,
		event.FmtUserLink:      event.CapLevelFullySupported,
		event.FmtUnorderedList: event.CapLevelFullySupported,
		event.FmtOrderedList:   event.CapLevelFullySupported,
		event.FmtListStart:     event.CapLevelFullySupported,
		event.FmtBlockquote:    event.CapLevelFullySupported,

		event.FmtInlineLink: event.CapLevelPartialSupport,
		event.FmtHeaders:    event.CapLevelPartialSupport,
	},
	File: map[event.CapabilityMsgType]*event.FileFeatures{
		event.MsgImage: {
			MimeTypes: map[string]event.CapabilitySupportLevel{
				"image/jpeg": event.CapLevelFullySupported,
				"image/png":  event.CapLevelPartialSupport,
				"image/webp": event.CapLevelPartialSupport,
				"image/gif":  supportedIfFFmpeg(),
			},
			Caption:          event.CapLevelFullySupported,
			MaxCaptionLength: MaxTextLength,
			MaxSize:          WAMaxFileSize,
		},
		event.MsgAudio: {
			MimeTypes: map[string]event.CapabilitySupportLevel{
				"audio/mpeg": event.CapLevelFullySupported,
				"audio/mp4":  event.CapLevelFullySupported,
				"audio/ogg":  event.CapLevelFullySupported,
				"audio/aac":  event.CapLevelFullySupported,
				"audio/amr":  event.CapLevelFullySupported,
			},
			Caption: event.CapLevelDropped,
			MaxSize: WAMaxFileSize,
		},
		event.CapMsgVoice: {
			MimeTypes: map[string]event.CapabilitySupportLevel{
				"audio/ogg; codecs=opus": event.CapLevelFullySupported,
				"audio/ogg":              event.CapLevelUnsupported,
			},
			Caption: event.CapLevelDropped,
			MaxSize: WAMaxFileSize,
		},
		event.CapMsgSticker: {
			MimeTypes: map[string]event.CapabilitySupportLevel{
				"image/webp": event.CapLevelFullySupported,
				"image/png":  event.CapLevelPartialSupport,
				"image/jpeg": event.CapLevelPartialSupport,
				// This will only be accepted if it was imported from WhatsApp
				"video/lottie+json": event.CapLevelPartialSupport,
			},
			Caption: event.CapLevelDropped,
			MaxSize: WAMaxFileSize,
		},
		event.CapMsgGIF: {
			MimeTypes: map[string]event.CapabilitySupportLevel{
				"video/mp4": event.CapLevelFullySupported,
				"image/gif": supportedIfFFmpeg(),
			},
			Caption:          event.CapLevelFullySupported,
			MaxCaptionLength: MaxTextLength,
			MaxSize:          WAMaxFileSize,
		},
		event.MsgVideo: {
			MimeTypes: map[string]event.CapabilitySupportLevel{
				"video/mp4":       event.CapLevelFullySupported,
				"video/3gpp":      event.CapLevelFullySupported,
				"video/webm":      supportedIfFFmpeg(),
				"video/quicktime": supportedIfFFmpeg(),
			},
			Caption:          event.CapLevelFullySupported,
			MaxCaptionLength: MaxTextLength,
			MaxSize:          WAMaxFileSize,
		},
		event.MsgFile: {
			MimeTypes: map[string]event.CapabilitySupportLevel{
				"*/*": event.CapLevelFullySupported,
			},
			Caption:          event.CapLevelFullySupported,
			MaxCaptionLength: MaxTextLength,
			MaxSize:          WAMaxFileSize,
		},
	},
	State: event.StateFeatureMap{
		event.StateRoomName.Type:                {Level: event.CapLevelFullySupported},
		event.StateRoomAvatar.Type:              {Level: event.CapLevelFullySupported},
		event.StateTopic.Type:                   {Level: event.CapLevelFullySupported},
		event.StateBeeperDisappearingTimer.Type: {Level: event.CapLevelFullySupported},
	},
	MemberActions: event.MemberFeatureMap{
		event.MemberActionInvite: event.CapLevelFullySupported,
		event.MemberActionKick:   event.CapLevelFullySupported,
		event.MemberActionLeave:  event.CapLevelFullySupported,
	},
	MaxTextLength:        MaxTextLength,
	LocationMessage:      event.CapLevelFullySupported,
	Poll:                 event.CapLevelFullySupported,
	PollEnd:              event.CapLevelUnsupported,
	PollHiddenVotes:      event.CapLevelUnsupported,
	PollDuplicateOptions: event.CapLevelUnsupported,
	PollMaxOptions:       12,
	PollOptionMaxLength:  100,
	Reply:                event.CapLevelFullySupported,
	Edit:                 event.CapLevelFullySupported,
	EditMaxAge:           ptr.Ptr(jsontime.S(EditMaxAge)),
	Delete:               event.CapLevelFullySupported,
	DeleteForMe:          false,
	DeleteMaxAge:         ptr.Ptr(jsontime.S(2 * 24 * time.Hour)),
	Reaction:             event.CapLevelFullySupported,
	ReactionCount:        1,
	ReadReceipts:         true,
	TypingNotifications:  true,
	DisappearingTimer:    waDisappearingCap,
	DeleteChat:           true,
}

type whatsappRoomCaps struct {
	Default    *event.RoomFeatures
	DM         *event.RoomFeatures
	NoteToSelf *event.RoomFeatures
	Group      *event.RoomFeatures
	CAG        *event.RoomFeatures
}

func makeRoomCaps(maxFileSize int64) *whatsappRoomCaps {
	defaultCaps := ptr.Clone(whatsappCaps)
	if maxFileSize < WAMaxFileSize {
		defaultCaps.ID += "+maxsize" + strconv.FormatInt(maxFileSize, 10)
		defaultCaps.File = make(event.FileFeatureMap, len(whatsappCaps.File))
		for msgType, feat := range whatsappCaps.File {
			clamped := *feat
			clamped.MaxSize = min(clamped.MaxSize, maxFileSize)
			defaultCaps.File[msgType] = &clamped
		}
	}

	dmCaps := ptr.Clone(defaultCaps)
	dmCaps.ID = defaultCaps.ID + "+dm"
	dmCaps.State = event.StateFeatureMap{
		event.StateBeeperDisappearingTimer.Type: {Level: event.CapLevelFullySupported},
	}
	dmCaps.BlockUser = true
	dmCaps.MemberActions = nil

	noteToSelfCaps := ptr.Clone(dmCaps)
	noteToSelfCaps.ID = defaultCaps.ID + "+self"
	noteToSelfCaps.BlockUser = false

	groupCaps := ptr.Clone(defaultCaps)
	groupCaps.ID = defaultCaps.ID + "+group"
	groupCaps.Formatting = maps.Clone(defaultCaps.Formatting)
	groupCaps.Formatting[event.FmtAtRoomMention] = event.CapLevelFullySupported

	cagCaps := ptr.Clone(groupCaps)
	cagCaps.ID = defaultCaps.ID + "+cag"
	cagCaps.Reply = event.CapLevelUnsupported
	cagCaps.Thread = event.CapLevelFullySupported

	return &whatsappRoomCaps{
		Default:    defaultCaps,
		DM:         dmCaps,
		NoteToSelf: noteToSelfCaps,
		Group:      groupCaps,
		CAG:        cagCaps,
	}
}

func (wa *WhatsAppClient) GetCapabilities(ctx context.Context, portal *bridgev2.Portal) *event.RoomFeatures {
	caps := wa.Main.roomCaps
	if portal.Metadata.(*waid.PortalMetadata).CommunityAnnouncementGroup {
		return caps.CAG
	}
	jid, err := waid.ParsePortalID(portal.ID)
	if portal.RoomType == database.RoomTypeDM {
		if err == nil && wa.IsOwnJID(jid) {
			return caps.NoteToSelf
		}
		return caps.DM
	} else if portal.RoomType == database.RoomTypeDefault && err == nil && jid.Server == types.GroupServer {
		return caps.Group
	}
	return caps.Default
}
