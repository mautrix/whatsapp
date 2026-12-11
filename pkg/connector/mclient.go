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
	"time"

	"go.mau.fi/util/ptr"
	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"

	"go.mau.fi/mautrix-whatsapp/pkg/waid"
)

type NewMCFunc = func(json.RawMessage, mWAClient) mClient

var NewMC NewMCFunc

type mCloser interface {
	Close()
}

func closeMCClient(mc mClient) {
	if closer, ok := mc.(mCloser); ok {
		closer.Close()
	}
}

func (wa *WhatsAppClient) getMC() mClient {
	if mc := wa.mc.Load(); mc != nil && *mc != nil {
		return *mc
	}
	return noopMCInstance
}

func (wa *WhatsAppClient) initMC() {
	if NewMC == nil {
		return
	}
	wa.mcLock.Lock()
	if wa.Main.Bridge.IsStopping() {
		wa.mcLock.Unlock()
		return
	}
	next := NewMC(wa.UserLogin.Metadata.(*waid.UserLoginMetadata).MData, wa)
	if next == nil {
		next = noopMCInstance
	}
	prev := wa.mc.Swap(&next)
	wa.mcLock.Unlock()
	if prev != nil {
		closeMCClient(*prev)
	}
}

func (wa *WhatsAppClient) closeMC() {
	wa.mcLock.Lock()
	prev := wa.mc.Swap(&noopMCInstance)
	wa.mcLock.Unlock()
	if prev != nil {
		closeMCClient(*prev)
	}
}

type mClient = interface {
	OnMatrixEvent(any, time.Duration, error)
	OnWhatsAppEvent(any)
}

type noopMC struct{}

var noopMCInstance mClient = &noopMC{}

func (n *noopMC) OnMatrixEvent(any, time.Duration, error) {}
func (n *noopMC) OnWhatsAppEvent(any)                     {}

type mWAClient = interface {
	MSend(data []byte)
	MSave(data json.RawMessage)
}

var _ mWAClient = (*WhatsAppClient)(nil)

// Deprecated: ignore DangerousInternal error
func (wa *WhatsAppClient) MSend(bytes []byte) {
	cli := wa.Client
	if cli == nil || !cli.IsConnected() {
		return
	}
	_, err := cli.DangerousInternals().SendIQAsync(wa.Main.Bridge.BackgroundCtx, whatsmeow.DangerousInfoQuery{
		Namespace: "w:stats",
		Type:      "set",
		To:        types.ServerJID,
		Content: []waBinary.Node{{
			Tag:     "add",
			Attrs:   waBinary.Attrs{"t": time.Now().Unix()},
			Content: bytes,
		}},
	})
	if err != nil {
		wa.UserLogin.Log.Err(err).Msg("Failed to send stats")
	}
}

func (wa *WhatsAppClient) MSave(s json.RawMessage) {
	wa.UserLogin.Metadata.(*waid.UserLoginMetadata).MData = s
	err := wa.UserLogin.Save(context.Background())
	if err != nil {
		wa.UserLogin.Log.Err(err).Msg("Failed to save MC data")
	}
}

func (wa *WhatsAppClient) mcTrack(evt any, start time.Time, err *error) {
	wa.getMC().OnMatrixEvent(evt, time.Since(start), ptr.Val(err))
}
