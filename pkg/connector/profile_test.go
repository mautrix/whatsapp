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
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/id"
)

type fakeProfileSetter struct {
	photoCalls   int
	photoJID     types.JID
	photoData    []byte
	photoErr     error
	appStateCall *appstate.PatchInfo
	appStateErr  error
}

func (f *fakeProfileSetter) SetGroupPhoto(_ context.Context, jid types.JID, avatar []byte) (string, error) {
	f.photoCalls++
	f.photoJID = jid
	f.photoData = avatar
	if f.photoErr != nil {
		return "", f.photoErr
	} else if avatar == nil {
		return "remove", nil
	}
	return "1234567890", nil
}

func (f *fakeProfileSetter) SendAppState(_ context.Context, patch appstate.PatchInfo) error {
	f.appStateCall = &patch
	return f.appStateErr
}

func makeTestPNG(t *testing.T, width, height int, fill color.Color) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.Set(x, y, fill)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func fakeDownloader(data []byte, err error, calls *int) mediaDownloader {
	return func(_ context.Context, _ id.ContentURIString) ([]byte, error) {
		*calls++
		return data, err
	}
}

func ptrTo[T any](v T) *T {
	return &v
}

func TestUpdateOwnProfile_NilParams(t *testing.T) {
	var cli fakeProfileSetter
	var downloads int
	res, err := updateOwnProfile(context.Background(), &cli, fakeDownloader(nil, nil, &downloads), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res != (ownProfileResult{}) || cli.photoCalls != 0 || cli.appStateCall != nil || downloads != 0 {
		t.Fatalf("expected no calls, got result %+v, %d photo calls, app state %v, %d downloads", res, cli.photoCalls, cli.appStateCall, downloads)
	}
}

func TestUpdateOwnProfile_SetAvatar(t *testing.T) {
	var cli fakeProfileSetter
	var downloads int
	params := &bridgev2.ProfileUpdateParams{Avatar: ptrTo(id.ContentURIString("mxc://example.com/avatar"))}
	res, err := updateOwnProfile(context.Background(), &cli, fakeDownloader(makeTestPNG(t, 400, 300, color.NRGBA{R: 255, A: 255}), nil, &downloads), params)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if downloads != 1 || cli.photoCalls != 1 {
		t.Fatalf("expected one download and one photo call, got %d and %d", downloads, cli.photoCalls)
	}
	if !cli.photoJID.IsEmpty() {
		t.Errorf("own avatar must be set with an empty target JID, got %s", cli.photoJID)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(cli.photoData))
	if err != nil {
		t.Fatalf("uploaded avatar isn't an image: %v", err)
	}
	if format != "jpeg" || cfg.Width != cfg.Height {
		t.Errorf("expected a square JPEG, got %s %dx%d", format, cfg.Width, cfg.Height)
	}
	if res.AvatarID != "1234567890" || res.NameChanged {
		t.Errorf("unexpected result %+v", res)
	}
	if cli.appStateCall != nil {
		t.Error("push name must not be touched when only the avatar is set")
	}
}

func TestUpdateOwnProfile_RemoveAvatar(t *testing.T) {
	var cli fakeProfileSetter
	var downloads int
	params := &bridgev2.ProfileUpdateParams{Avatar: ptrTo(id.ContentURIString(""))}
	res, err := updateOwnProfile(context.Background(), &cli, fakeDownloader(nil, nil, &downloads), params)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if downloads != 0 {
		t.Error("nothing should be downloaded when removing the avatar")
	}
	if cli.photoCalls != 1 || cli.photoData != nil || !cli.photoJID.IsEmpty() {
		t.Fatalf("expected one removal call with nil data, got %d calls, %d bytes, target %s", cli.photoCalls, len(cli.photoData), cli.photoJID)
	}
	if res.AvatarID != "remove" {
		t.Errorf("expected avatar ID \"remove\", got %q", res.AvatarID)
	}
}

func TestUpdateOwnProfile_DownloadError(t *testing.T) {
	var cli fakeProfileSetter
	var downloads int
	downloadErr := errors.New("media not found")
	params := &bridgev2.ProfileUpdateParams{Avatar: ptrTo(id.ContentURIString("mxc://example.com/missing"))}
	res, err := updateOwnProfile(context.Background(), &cli, fakeDownloader(nil, downloadErr, &downloads), params)
	if !errors.Is(err, downloadErr) {
		t.Fatalf("expected download error, got %v", err)
	}
	if cli.photoCalls != 0 || res.AvatarID != "" {
		t.Error("avatar must not be set when the download fails")
	}
}

func TestUpdateOwnProfile_InvalidImage(t *testing.T) {
	var cli fakeProfileSetter
	var downloads int
	params := &bridgev2.ProfileUpdateParams{Avatar: ptrTo(id.ContentURIString("mxc://example.com/text"))}
	_, err := updateOwnProfile(context.Background(), &cli, fakeDownloader([]byte("not an image"), nil, &downloads), params)
	if err == nil {
		t.Fatal("expected an error for data that isn't an image")
	}
	if cli.photoCalls != 0 {
		t.Error("avatar must not be set when the image can't be decoded")
	}
}

func TestUpdateOwnProfile_SetName(t *testing.T) {
	var cli fakeProfileSetter
	var downloads int
	params := &bridgev2.ProfileUpdateParams{Name: ptrTo("  Alice  ")}
	res, err := updateOwnProfile(context.Background(), &cli, fakeDownloader(nil, nil, &downloads), params)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cli.photoCalls != 0 {
		t.Error("avatar must not be touched when only the name is set")
	}
	if cli.appStateCall == nil {
		t.Fatal("expected an app state patch")
	}
	if cli.appStateCall.Type != appstate.WAPatchCriticalBlock || len(cli.appStateCall.Mutations) != 1 {
		t.Fatalf("unexpected patch %+v", cli.appStateCall)
	}
	if name := cli.appStateCall.Mutations[0].Value.GetPushNameSetting().GetName(); name != "Alice" {
		t.Errorf("expected trimmed name \"Alice\", got %q", name)
	}
	if !res.NameChanged || res.AvatarID != "" {
		t.Errorf("unexpected result %+v", res)
	}
}

func TestUpdateOwnProfile_InvalidNameSkipsAvatar(t *testing.T) {
	for _, name := range []string{"", "   ", strings.Repeat("a", maxPushNameLength+1)} {
		var cli fakeProfileSetter
		var downloads int
		params := &bridgev2.ProfileUpdateParams{
			Name:   ptrTo(name),
			Avatar: ptrTo(id.ContentURIString("mxc://example.com/avatar")),
		}
		_, err := updateOwnProfile(context.Background(), &cli, fakeDownloader(makeTestPNG(t, 300, 300, color.White), nil, &downloads), params)
		if !errors.Is(err, mautrix.MInvalidParam) {
			t.Errorf("name %q: expected M_INVALID_PARAM, got %v", name, err)
		}
		if downloads != 0 || cli.photoCalls != 0 || cli.appStateCall != nil {
			t.Errorf("name %q: nothing must change when the name is invalid", name)
		}
	}
}

func TestUpdateOwnProfile_AvatarErrorSkipsName(t *testing.T) {
	cli := fakeProfileSetter{photoErr: errors.New("rate-overlimit")}
	var downloads int
	params := &bridgev2.ProfileUpdateParams{
		Name:   ptrTo("Alice"),
		Avatar: ptrTo(id.ContentURIString("")),
	}
	_, err := updateOwnProfile(context.Background(), &cli, fakeDownloader(nil, nil, &downloads), params)
	if !errors.Is(err, cli.photoErr) {
		t.Fatalf("expected the photo error, got %v", err)
	}
	if cli.appStateCall != nil {
		t.Error("name must not be sent after the avatar failed")
	}
}

func TestUpdateOwnProfile_NameError(t *testing.T) {
	cli := fakeProfileSetter{appStateErr: errors.New("app state failed")}
	var downloads int
	res, err := updateOwnProfile(context.Background(), &cli, fakeDownloader(nil, nil, &downloads), &bridgev2.ProfileUpdateParams{Name: ptrTo("Alice")})
	if !errors.Is(err, cli.appStateErr) {
		t.Fatalf("expected the app state error, got %v", err)
	}
	if res.NameChanged {
		t.Error("name must not be reported as changed after an error")
	}
}

func TestValidatePushName(t *testing.T) {
	// 25 emoji are 25 characters even though they are 100 bytes.
	maxEmoji := strings.Repeat("😀", maxPushNameLength)
	if got, err := validatePushName(maxEmoji); err != nil || got != maxEmoji {
		t.Errorf("expected %d emoji to be accepted, got %q, %v", maxPushNameLength, got, err)
	}
	if _, err := validatePushName(maxEmoji + "😀"); !errors.Is(err, mautrix.MInvalidParam) {
		t.Errorf("expected %d emoji to be rejected, got %v", maxPushNameLength+1, err)
	}
}

func decodeJPEG(t *testing.T, data []byte) image.Image {
	t.Helper()
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("result isn't a JPEG: %v", err)
	}
	return img
}

func assertNearlyWhite(t *testing.T, img image.Image, x, y int) {
	t.Helper()
	r, g, b, _ := img.At(x, y).RGBA()
	if r < 0xf000 || g < 0xf000 || b < 0xf000 {
		t.Errorf("expected pixel (%d,%d) to be white, got %04x %04x %04x", x, y, r, g, b)
	}
}

func TestConvertRoomAvatar_TransparentBecomesWhite(t *testing.T) {
	transparent := color.NRGBA{}
	for _, size := range [][2]int{{300, 300}, {800, 500}} {
		out, err := convertRoomAvatar(makeTestPNG(t, size[0], size[1], transparent))
		if err != nil {
			t.Fatalf("%v: unexpected error: %v", size, err)
		}
		img := decodeJPEG(t, out)
		bounds := img.Bounds()
		if bounds.Dx() != bounds.Dy() {
			t.Errorf("%v: expected a square result, got %v", size, bounds)
		}
		assertNearlyWhite(t, img, bounds.Min.X, bounds.Min.Y)
		assertNearlyWhite(t, img, bounds.Max.X/2, bounds.Max.Y/2)
	}
}

func TestConvertRoomAvatar_CorrectJPEGUnchanged(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 300, 300))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	out, err := convertRoomAvatar(buf.Bytes())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !bytes.Equal(out, buf.Bytes()) {
		t.Error("a correctly sized JPEG should be passed through as is")
	}
}
