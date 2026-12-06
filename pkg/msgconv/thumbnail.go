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

package msgconv

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"os"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ffmpeg"
	"golang.org/x/image/draw"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

const thumbnailMaxSize = 72
const thumbnailMinSize = 24

func createThumbnailAndGetSize(source io.Reader, pngThumbnail bool) ([]byte, int, int, error) {
	src, err := decodeImage(source)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("failed to decode thumbnail: %w", err)
	}
	imageBounds := src.Bounds()
	width, height := imageBounds.Max.X, imageBounds.Max.Y
	var img image.Image
	if width <= thumbnailMaxSize && height <= thumbnailMaxSize {
		// No need to resize
		img = src
	} else {
		if width == height {
			width = thumbnailMaxSize
			height = thumbnailMaxSize
		} else if width < height {
			width /= height / thumbnailMaxSize
			height = thumbnailMaxSize
		} else {
			height /= width / thumbnailMaxSize
			width = thumbnailMaxSize
		}
		if width < thumbnailMinSize {
			width = thumbnailMinSize
		}
		if height < thumbnailMinSize {
			height = thumbnailMinSize
		}
		dst := image.NewRGBA(image.Rect(0, 0, width, height))
		draw.NearestNeighbor.Scale(dst, dst.Rect, src, src.Bounds(), draw.Over, nil)
		img = dst
	}

	var buf bytes.Buffer
	if pngThumbnail {
		err = png.Encode(&buf, img)
	} else {
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: jpeg.DefaultQuality})
	}
	if err != nil {
		return nil, width, height, fmt.Errorf("failed to re-encode thumbnail: %w", err)
	}
	return buf.Bytes(), width, height, nil
}

func createThumbnail(source io.Reader, png bool) ([]byte, error) {
	data, _, _, err := createThumbnailAndGetSize(source, png)
	return data, err
}

func createVideoThumbnail(ctx context.Context, source *os.File, mime string) ([]byte, error) {
	demuxer := ffmpeg.DemuxerFromMime(mime)
	if demuxer == "" {
		return nil, fmt.Errorf("%w %s for thumbnail", bridgev2.ErrUnsupportedMediaType, mime)
	}
	framePath, err := ffmpeg.ConvertPath(ctx, source.Name(), ".jpg", []string{"-f", demuxer}, []string{"-frames:v", "1", "-vf", "scale='if(gt(iw,ih),min(960,iw),-2)':'if(gt(iw,ih),-2,min(960,ih))'", "-update", "1", "-f", "image2"}, false)
	if err != nil {
		return nil, fmt.Errorf("failed to extract first frame: %w", err)
	}
	var frameFile *os.File
	defer func() {
		if frameFile != nil {
			_ = frameFile.Close()
		}
		_ = os.Remove(framePath)
	}()
	frameFile, err = os.Open(framePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open first frame: %w", err)
	}
	return createThumbnail(frameFile, false)
}

func (mc *MessageConverter) downloadThumbnail(ctx context.Context, original *os.File, thumbnailURL id.ContentURIString, thumbnailFile *event.EncryptedFileInfo, png bool) (thumbnail []byte, err error) {
	if len(thumbnailURL) > 0 || thumbnailFile != nil {
		downloadErr := mc.Bridge.Bot.DownloadMediaToFile(ctx, thumbnailURL, thumbnailFile, false, func(file *os.File) error {
			thumbnail, err = createThumbnail(file, png)
			return nil
		})
		if downloadErr == nil {
			return
		}
		zerolog.Ctx(ctx).Warn().Err(downloadErr).Msg("Failed to download thumbnail in event, falling back to generating thumbnail from source")
	}
	return createThumbnail(original, png)
}
