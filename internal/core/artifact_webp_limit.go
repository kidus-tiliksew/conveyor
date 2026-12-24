package core

import (
	"bytes"
	"errors"
	"io"

	"golang.org/x/image/riff"
	"golang.org/x/image/vp8"
	"golang.org/x/image/vp8l"

	"github.com/kidus-tiliksew/conveyor/internal/core/internal/webpbudget"
)

var errWebPFormat = errors.New("webp: invalid format")

// webPClaimedSize returns the size of the frame that a full decode returns,
// after it has checked every size that the decode would reserve memory for.
// webp.DecodeConfig is not enough: it stops at the canvas of an extended file,
// and the frame inside can claim another size. The chunk order and the flags
// follow webp/decode.go of golang.org/x/image v0.35.0.
func webPClaimedSize(content []byte) (width, height int, err error) {
	source := bytes.NewReader(content)
	form, chunks, err := riff.NewReader(source)
	if err != nil {
		return 0, 0, err
	}
	if form != (riff.FourCC{'W', 'E', 'B', 'P'}) {
		return 0, 0, errWebPFormat
	}
	var canvasWidth, canvasHeight int
	var seenCanvas, wantAlpha, seenAlpha bool
	for {
		id, size, data, err := chunks.Next()
		if err == io.EOF {
			err = errWebPFormat
		}
		if err != nil {
			return 0, 0, err
		}
		// payload is what the file really holds of the chunk. The size field
		// can claim more.
		payload := content[len(content)-source.Len():]
		complete := uint64(size) <= uint64(len(payload))
		if complete {
			payload = payload[:size]
		}
		switch string(id[:]) {
		case "VP8X":
			if seenCanvas || size != 10 || !complete {
				return 0, 0, errWebPFormat
			}
			seenCanvas = true
			wantAlpha = payload[0]&(1<<4) != 0
			canvasWidth = 1 + int(uint32(payload[4])|uint32(payload[5])<<8|uint32(payload[6])<<16)
			canvasHeight = 1 + int(uint32(payload[7])|uint32(payload[8])<<8|uint32(payload[9])<<16)
			if err := checkArtifactPixels(ArtifactImagePixels, canvasWidth, canvasHeight, maxArtifactImagePixels); err != nil {
				return 0, 0, err
			}
		case "ALPH":
			if !wantAlpha || len(payload) == 0 {
				return 0, 0, errWebPFormat
			}
			wantAlpha, seenAlpha = false, true
			switch payload[0] & 3 {
			case 0: // The canvas check already covers one byte for each pixel.
			case 1:
				// Compressed alpha is a lossless stream without a header. The
				// decoder writes one from the canvas, with 14 bits for a side.
				if canvasWidth > 1<<14 || canvasHeight > 1<<14 {
					return 0, 0, errWebPFormat
				}
				if err := checkWebPGroups(payload[1:], canvasWidth, canvasHeight); err != nil {
					return 0, 0, err
				}
			default:
				return 0, 0, errWebPFormat
			}
		case "VP8 ":
			// The decoder refuses a chunk of 2 GiB or more before it reads the
			// frame, so such a chunk states no size.
			if wantAlpha || int32(size) < 0 {
				return 0, 0, errWebPFormat
			}
			frame := vp8.NewDecoder()
			frame.Init(data, int(size))
			header, err := frame.DecodeFrameHeader()
			if err != nil {
				return 0, 0, err
			}
			if !header.KeyFrame {
				return 0, 0, errWebPFormat
			}
			if err := checkArtifactPixels(ArtifactImagePixels, header.Width, header.Height, maxArtifactImagePixels); err != nil {
				return 0, 0, err
			}
			// The decoder reserves memory for the claimed size of the chunk, so a
			// short file must not reach it. This comes after the size check, so
			// that a short file over the limit is refused with its numbers.
			if !complete {
				return 0, 0, errWebPFormat
			}
			return header.Width, header.Height, nil
		case "VP8L":
			if wantAlpha || seenAlpha {
				return 0, 0, errWebPFormat
			}
			config, err := vp8l.DecodeConfig(bytes.NewReader(payload))
			if err != nil {
				return 0, 0, err
			}
			if err := checkArtifactPixels(ArtifactImagePixels, config.Width, config.Height, maxArtifactImagePixels); err != nil {
				return 0, 0, err
			}
			const losslessHeader = 5
			return config.Width, config.Height, checkWebPGroups(payload[losslessHeader:], config.Width, config.Height)
		}
	}
}

// checkWebPGroups bounds the code tables of a lossless stream. Only a map that
// was read to its end proves an excess. A map that cannot be read is an error
// of its own, because its number of groups is unknown.
func checkWebPGroups(stream []byte, width, height int) error {
	groups, err := webpbudget.Groups(stream, width, height)
	if err != nil {
		return err
	}
	if groups > maxArtifactWebPGroups {
		return &ArtifactImageLimitError{Measure: ArtifactWebPGroups, Width: width, Height: height, Count: uint64(groups), Limit: maxArtifactWebPGroups}
	}
	return nil
}
