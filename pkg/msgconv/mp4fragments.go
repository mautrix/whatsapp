package msgconv

import (
	"encoding/binary"
	"fmt"
	"io"
)

func mp4NeedsRemux(r io.ReaderAt, size int64) (bool, error) {
	if size < 8 {
		return false, fmt.Errorf("invalid file size: %d", size)
	}

	return scanMP4Boxes(r, 0, size, false)
}

func scanMP4Boxes(
	r io.ReaderAt,
	start, end int64,
	inMoov bool,
) (bool, error) {
	var header [16]byte
	var moovSeen bool

	for offset := start; offset < end; {
		remaining := end - offset
		if remaining < 8 {
			return false, io.ErrUnexpectedEOF
		}

		if _, err := r.ReadAt(header[:8], offset); err != nil {
			return false, err
		}

		boxSize := uint64(binary.BigEndian.Uint32(header[:4]))
		boxType := string(header[4:8])
		headerSize := uint64(8)

		switch boxSize {
		case 0:
			// Box extends to the end of the file.
			if inMoov {
				return false, fmt.Errorf(
					"unexpected zero-sized child box %q", boxType,
				)
			}
			boxSize = uint64(remaining)

		case 1:
			// Extended 64-bit box size.
			if remaining < 16 {
				return false, io.ErrUnexpectedEOF
			}
			if _, err := r.ReadAt(header[8:16], offset+8); err != nil {
				return false, err
			}
			boxSize = binary.BigEndian.Uint64(header[8:16])
			headerSize = 16
		}

		// UUID boxes have an additional 16-byte user type.
		if boxType == "uuid" {
			headerSize += 16
		}

		if boxSize < headerSize || boxSize > uint64(remaining) {
			return false, fmt.Errorf(
				"invalid MP4 box %q at offset %d: size %d",
				boxType, offset, boxSize,
			)
		}

		if inMoov {
			if boxType == "mvex" {
				return true, nil
			}
		} else {
			switch boxType {
			case "moof":
				return true, nil

			case "mdat":
				if !moovSeen {
					return true, nil
				}

			case "moov":
				moovSeen = true
				fragmented, err := scanMP4Boxes(
					r,
					offset+int64(headerSize),
					offset+int64(boxSize),
					true,
				)
				if fragmented || err != nil {
					return fragmented, err
				}
			}
		}

		offset += int64(boxSize)
	}

	return false, nil
}
