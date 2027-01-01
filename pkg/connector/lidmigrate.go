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
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"go.mau.fi/whatsmeow/types"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-whatsapp/pkg/waid"
)

func (wa *WhatsAppClient) FindAltTargetMessage(ctx context.Context, targetMsg networkid.MessageID, evt bridgev2.RemoteEventWithTargetMessage) (alts []networkid.MessageID, err error) {
	if targetMsg == "" {
		return nil, nil
	}
	parsed, err := waid.ParseMessageID(targetMsg)
	if err != nil {
		return nil, fmt.Errorf("failed to parse target message ID: %w", err)
	}
	altSender, err := wa.GetStore().GetAltJID(ctx, parsed.Sender)
	if err != nil {
		return nil, err
	}
	var altChat types.JID
	if parsed.Chat.Server == types.HiddenUserServer {
		altChat, err = wa.GetStore().LIDs.GetPNForLID(ctx, parsed.Chat)
		if err != nil {
			return nil, err
		}
	} else if parsed.Chat == types.NewMetaAIJID {
		altChat = types.MetaAIJID
	}
	if !altSender.IsEmpty() {
		altSenderID := *parsed
		altSenderID.Sender = altSender
		alts = append(alts, altSenderID.String())
	}
	if !altChat.IsEmpty() {
		altChatID := *parsed
		altChatID.Chat = altChat
		if altSender.Server == types.DefaultUserServer {
			altChatID.Sender = altSender
		} else if parsed.Sender == types.NewMetaAIJID {
			altChatID.Sender = types.MetaAIJID
		}
		alts = append(alts, altChatID.String())
	}
	return
}

func (wa *WhatsAppClient) FindAltPortalKeys(ctx context.Context, portalKey networkid.PortalKey) ([]networkid.PortalKey, error) {
	parsed, err := waid.ParsePortalID(portalKey.ID)
	if err != nil {
		return nil, err
	}
	var altChat types.JID
	if parsed.Server == types.HiddenUserServer {
		altChat, err = wa.GetStore().LIDs.GetPNForLID(ctx, parsed)
		if err != nil {
			return nil, err
		}
	} else if parsed == types.NewMetaAIJID {
		altChat = types.MetaAIJID
	}
	if altChat.IsEmpty() {
		return nil, nil
	}
	return []networkid.PortalKey{{ID: waid.MakePortalID(altChat), Receiver: portalKey.Receiver}}, nil
}

func (wa *WhatsAppClient) checkAllPhonesInMessage(ctx context.Context, info *types.MessageSource) (ok bool) {
	for _, jid := range []types.JID{info.Sender, info.SenderAlt, info.Chat, info.RecipientAlt, info.BroadcastListOwner} {
		if !wa.reIDPhoneDMToLIDIfNeeded(ctx, jid) {
			return false
		}
	}
	return true
}

func (wa *WhatsAppClient) reIDPhoneDMToLIDIfNeeded(ctx context.Context, pn types.JID) (ok bool) {
	if pn.Server != types.DefaultUserServer {
		return true
	}
	portalKey := wa.makeWAPortalKey(pn)
	if wa.Main.unmigratedDMs.Has(portalKey) {
		lid, err := wa.GetStore().LIDs.GetLIDForPN(ctx, pn)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Stringer("pn", pn).Msg("Failed to get LID for PN")
			return false
		} else if lid.IsEmpty() {
			zerolog.Ctx(ctx).Warn().Stringer("pn", pn).Msg("No found LID for phone number")
			return true
		}
		zerolog.Ctx(ctx).Info().
			Object("portal_key", portalKey).
			Stringer("pn", pn).
			Stringer("lid", lid).
			Msg("Received event for portal in unmigrated DMs list, trying migration")
		_, err = wa.Main.reIDPhoneDMToLID(ctx, pn, lid, wa.UserLogin.ID)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to re-ID phone DM to LID")
			return false
		}
		wa.Main.unmigratedDMs.Remove(portalKey)
	}
	return true
}

func (wa *WhatsAppConnector) reIDPhoneDMToLID(ctx context.Context, pn, lid types.JID, receiver networkid.UserLoginID) (bridgev2.ReIDResult, error) {
	pnKey := networkid.PortalKey{
		ID:       waid.MakePortalID(pn),
		Receiver: receiver,
	}
	lidKey := networkid.PortalKey{
		ID:       waid.MakePortalID(lid),
		Receiver: receiver,
	}
	result, portal, err := wa.Bridge.ReIDPortal(ctx, pnKey, lidKey)
	if err != nil {
		return result, err
	}
	if result == bridgev2.ReIDResultSourceReIDd || result == bridgev2.ReIDResultTargetDeletedAndSourceReIDd {
		var pnGhost, lidGhost *bridgev2.Ghost
		pnGhost, err = wa.Bridge.GetGhostByID(ctx, waid.MakeUserID(pn))
		if err != nil {
			return result, fmt.Errorf("failed to get PN ghost: %w", err)
		}
		lidGhost, err = wa.Bridge.GetGhostByID(ctx, waid.MakeUserID(lid))
		if err != nil {
			return result, fmt.Errorf("failed to get LID ghost: %w", err)
		}
		_, err = pnGhost.Intent.SendState(ctx, portal.MXID, event.StateMember, pnGhost.Intent.GetMXID().String(), &event.Content{
			Parsed: &event.MemberEventContent{Membership: event.MembershipLeave, Reason: "Migrating to LIDs"},
			Raw:    map[string]any{"com.beeper.exclude_from_timeline": true},
		}, time.Time{})
		if err != nil {
			return result, fmt.Errorf("failed to send leave event for PN ghost: %w", err)
		}
		_, err = wa.Bridge.Bot.SendState(ctx, portal.MXID, event.StateMember, lidGhost.Intent.GetMXID().String(), &event.Content{
			Parsed: &event.MemberEventContent{Membership: event.MembershipInvite, Reason: "Migrating to LIDs"},
			Raw:    map[string]any{"com.beeper.exclude_from_timeline": true},
		}, time.Time{})
		if err != nil {
			return result, fmt.Errorf("failed to send invite event for LID ghost: %w", err)
		}
		_, err = lidGhost.Intent.SendState(ctx, portal.MXID, event.StateMember, lidGhost.Intent.GetMXID().String(), &event.Content{
			Parsed: &event.MemberEventContent{Membership: event.MembershipJoin, Reason: "Migrating to LIDs"},
			Raw:    map[string]any{"com.beeper.exclude_from_timeline": true},
		}, time.Time{})
		if err != nil {
			return result, fmt.Errorf("failed to send join event for LID ghost: %w", err)
		}
		portal.OtherUserID = lidGhost.ID
		err = portal.Save(ctx)
		if err != nil {
			return result, fmt.Errorf("failed to save portal after re-ID: %w", err)
		}
		portal.UpdateBridgeInfo(ctx)
	}
	return result, nil
}

var scanPortalKey = dbutil.ConvertRowFn[networkid.PortalKey](func(row dbutil.Scannable) (key networkid.PortalKey, err error) {
	err = row.Scan(&key.ID, &key.Receiver)
	return
})

func (wa *WhatsAppConnector) migrateToLIDDMs(ctx context.Context) error {
	if wa.Bridge.Background {
		if wa.Bridge.DB.KV.Get(ctx, "whatsapp_lid_dms_migrated") == "true" {
			return nil
		}
		return fmt.Errorf("can't migrate to LID DMs in background mode")
	}
	log := zerolog.Ctx(ctx).With().Str("action", "migrate to lid dms").Logger()
	const findPNPortals = "SELECT id, receiver FROM portal WHERE bridge_id=$1 AND room_type='dm' AND id LIKE '%@s.whatsapp.net'"
	pnPortalKeys, err := scanPortalKey.NewRowIter(wa.Bridge.DB.Query(ctx, findPNPortals, wa.Bridge.ID)).AsList()
	if err != nil {
		return fmt.Errorf("failed to get phone number portals: %w", err)
	}
	var updatedPortals, missingLID int
	for _, key := range pnPortalKeys {
		pnJID, err := waid.ParsePortalID(key.ID)
		if err != nil {
			log.Warn().Err(err).Str("portal_id", string(key.ID)).Msg("Failed to parse portal ID")
			continue
		} else if pnJID.Server != types.DefaultUserServer || pnJID == types.PSAJID || pnJID == types.MetaAIJID {
			continue
		}
		lid, err := wa.DeviceStore.LIDMap.GetLIDForPN(ctx, pnJID)
		if err != nil {
			return fmt.Errorf("failed to get LID for PN portal %s: %w", key.ID, err)
		} else if lid.IsEmpty() {
			log.Debug().Stringer("pn", pnJID).Msg("No LID for PN portal")
			wa.unmigratedDMs.Add(key)
			missingLID++
			continue
		}
		res, err := wa.reIDPhoneDMToLID(ctx, pnJID, lid, key.Receiver)
		if err != nil {
			return fmt.Errorf("failed to re-ID %s to %s: %w", pnJID, lid, err)
		}
		updatedPortals++
		log.Info().
			Stringer("pn", pnJID).
			Stringer("lid", lid).
			Stringer("result", res).
			Msg("Re-ID'd phone number DM portal")
	}
	log.Info().
		Int("updated_portals", updatedPortals).
		Int("total_pn_portals", len(pnPortalKeys)).
		Int("missing_lid", missingLID).
		Msg("Finished re-IDing phone number DM portals")
	wa.Bridge.DB.KV.Set(ctx, "whatsapp_lid_dms_migrated", "true")
	return nil
}

func (wa *WhatsAppConnector) migrateMetaAIPortals(ctx context.Context) error {
	if wa.Bridge.Background || wa.Bridge.DB.KV.Get(ctx, "whatsapp_meta_ai_portals_migrated") == "true" {
		return nil
	}
	log := zerolog.Ctx(ctx).With().Str("action", "migrate meta ai portals").Logger()
	const findMetaAIPortals = "SELECT id, receiver FROM portal WHERE bridge_id=$1 AND id=$2"
	portalKeys, err := scanPortalKey.NewRowIter(wa.Bridge.DB.Query(ctx, findMetaAIPortals, wa.Bridge.ID, waid.MakePortalID(types.MetaAIJID))).AsList()
	if err != nil {
		return fmt.Errorf("failed to get Meta AI portals: %w", err)
	}
	for _, key := range portalKeys {
		res, err := wa.reIDPhoneDMToLID(ctx, types.MetaAIJID, types.NewMetaAIJID, key.Receiver)
		if err != nil {
			return fmt.Errorf("failed to re-ID Meta AI portal for %s: %w", key.Receiver, err)
		}
		log.Info().
			Str("receiver", string(key.Receiver)).
			Stringer("result", res).
			Msg("Re-ID'd Meta AI phone number portal")
	}
	wa.Bridge.DB.KV.Set(ctx, "whatsapp_meta_ai_portals_migrated", "true")
	return nil
}

func (wa *WhatsAppConnector) syncMismatchingGhosts(ctx context.Context) error {
	if wa.Bridge.Background || wa.Bridge.DB.KV.Get(ctx, "whatsapp_lid_avatars_resynced") == "true" {
		return nil
	}
	const findMismatchingGhosts = `
		SELECT id
		FROM ghost
		WHERE bridge_id=$1
		  AND id LIKE 'lid-%'
		  AND avatar_mxc=''
		  AND EXISTS (
		  	SELECT pnghost.avatar_mxc
		  	FROM ghost pnghost
		  	WHERE pnghost.bridge_id=$1
		  	  AND pnghost.id=(SELECT pn FROM whatsmeow_lid_map WHERE lid=replace(ghost.id, 'lid-', ''))
		  	  AND pnghost.avatar_mxc<>''
		  )
	`
	var scanGhostID = dbutil.ConvertRowFn[networkid.UserID](dbutil.ScanSingleColumn[networkid.UserID])
	ghostIDs, err := scanGhostID.NewRowIter(wa.Bridge.DB.Query(ctx, findMismatchingGhosts, wa.Bridge.ID)).AsList()
	if err != nil {
		return fmt.Errorf("failed to get mismatching ghosts: %w", err)
	}
	for _, ghostID := range ghostIDs {
		lid := waid.ParseUserID(ghostID)
		pn, err := wa.DeviceStore.LIDMap.GetPNForLID(ctx, lid)
		if err != nil {
			return fmt.Errorf("failed to get PN for LID %s: %w", lid, err)
		} else if pn.IsEmpty() {
			zerolog.Ctx(ctx).Warn().Stringer("lid", lid).Msg("No PN for LID")
			continue
		}
		pnGhost, err := wa.Bridge.GetGhostByID(ctx, waid.MakeUserID(pn))
		if err != nil {
			return fmt.Errorf("failed to get PN ghost for %s: %w", pn, err)
		}
		lidGhost, err := wa.Bridge.GetGhostByID(ctx, ghostID)
		if err != nil {
			return fmt.Errorf("failed to get LID ghost for %s: %w", ghostID, err)
		}
		if lidGhost.AvatarMXC != "" || pnGhost.AvatarMXC == "" {
			continue
		}
		zerolog.Ctx(ctx).Debug().
			Stringer("pn", pn).
			Stringer("lid", lid).
			Str("pn_ghost_avatar", string(pnGhost.AvatarMXC)).
			Str("lid_ghost_avatar", string(lidGhost.AvatarMXC)).
			Str("pn_ghost_name", pnGhost.Name).
			Str("lid_ghost_name", lidGhost.Name).
			Msg("Updating LID ghost avatar")
		lidGhost.UpdateInfo(ctx, makeInfoFromGhost(pnGhost))
	}
	wa.Bridge.DB.KV.Set(ctx, "whatsapp_lid_avatars_resynced", "true")
	return nil
}

func (wa *WhatsAppConnector) removeRejoinedPNGhosts(ctx context.Context) error {
	if wa.Bridge.Background || wa.Bridge.DB.KV.Get(ctx, "whatsapp_lid_dm_pn_ghosts_removed_v2") == "true" {
		return nil
	}
	stateGetter, ok := wa.Bridge.Matrix.(bridgev2.MatrixConnectorWithArbitraryRoomState)
	if !ok {
		return nil
	}
	log := zerolog.Ctx(ctx).With().Str("action", "remove rejoined pn ghosts").Logger()
	const findLIDPortals = "SELECT id, mxid FROM portal WHERE bridge_id=$1 AND room_type='dm' AND id LIKE '%@lid' AND mxid IS NOT NULL"
	lidPortals, err := scanLIDPortal.NewRowIter(wa.Bridge.DB.Query(ctx, findLIDPortals, wa.Bridge.ID)).AsList()
	if err != nil {
		return fmt.Errorf("failed to get LID portals: %w", err)
	}
	var removed, failed int
	for _, portal := range lidPortals {
		lid, err := waid.ParsePortalID(portal.ID)
		if err != nil || lid.Server != types.HiddenUserServer {
			continue
		}
		pn, err := wa.DeviceStore.LIDMap.GetPNForLID(ctx, lid)
		if err != nil {
			return fmt.Errorf("failed to get PN for LID portal %s: %w", portal.ID, err)
		} else if pn.IsEmpty() {
			continue
		}
		pnUserID := waid.MakeUserID(pn)
		memberEvt, err := stateGetter.GetStateEvent(ctx, portal.MXID, event.StateMember, wa.Bridge.Matrix.FormatGhostMXID(pnUserID).String())
		if errors.Is(err, mautrix.MNotFound) || errors.Is(err, mautrix.MForbidden) {
			continue
		} else if err != nil {
			log.Warn().Err(err).Stringer("room_id", portal.MXID).Msg("Failed to get PN ghost membership")
			failed++
			continue
		} else if memberEvt == nil || memberEvt.Content.AsMember().Membership != event.MembershipJoin {
			continue
		}
		pnGhost, err := wa.Bridge.GetGhostByID(ctx, pnUserID)
		if err != nil {
			return fmt.Errorf("failed to get PN ghost for %s: %w", pn, err)
		}
		_, err = pnGhost.Intent.SendState(ctx, portal.MXID, event.StateMember, pnGhost.Intent.GetMXID().String(), &event.Content{
			Parsed: &event.MemberEventContent{Membership: event.MembershipLeave, Reason: "Migrating to LIDs"},
			Raw:    map[string]any{"com.beeper.exclude_from_timeline": true},
		}, time.Time{})
		if err != nil {
			log.Err(err).Stringer("room_id", portal.MXID).Stringer("pn", pn).Msg("Failed to remove PN ghost from LID DM")
			if !errors.Is(err, mautrix.MForbidden) && !errors.Is(err, mautrix.MNotFound) {
				failed++
			}
			continue
		}
		log.Debug().
			Stringer("room_id", portal.MXID).
			Stringer("pn", pn).
			Stringer("join_sender", memberEvt.Sender).
			Time("join_ts", time.UnixMilli(memberEvt.Timestamp)).
			Msg("Removed PN ghost from LID DM")
		removed++
	}
	log.Info().
		Int("removed_ghosts", removed).
		Int("failed", failed).
		Int("total_lid_portals", len(lidPortals)).
		Msg("Finished removing rejoined PN ghosts from LID DMs")
	if failed == 0 && ctx.Err() == nil {
		wa.Bridge.DB.KV.Set(ctx, "whatsapp_lid_dm_pn_ghosts_removed_v2", "true")
	}
	return nil
}

type lidPortal struct {
	ID   networkid.PortalID
	MXID id.RoomID
}

var scanLIDPortal = dbutil.ConvertRowFn[lidPortal](func(row dbutil.Scannable) (portal lidPortal, err error) {
	err = row.Scan(&portal.ID, &portal.MXID)
	return
})
