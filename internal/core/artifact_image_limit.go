package core

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image/jpeg"
	"image/png"
	"io"
)

// A decoder reserves memory for the size that an image claims, before it finds
// out whether the file holds those pixels. The limits below keep the memory of
// one check under 873,758,720 bytes. A GIF at its frame limits sets that
// ceiling. A PNG stays under 502,923,278 bytes, a JPEG under 780,085,064 and a
// WebP under 833,590,848. Every total includes the 25 MiB of input.
const (
	maxArtifactImagePixels = 25_600_000
	// A 16-bit PNG needs twice the memory of an 8-bit PNG of the same size.
	maxArtifactDeepPNGPixels = maxArtifactImagePixels / 2
	// A decoded GIF frame needs one byte for each pixel, so all frames
	// together can hold more pixels than one still image.
	maxArtifactGIFFramePixels = 256_000_000
	// A frame costs memory for its tables even when it has no pixels.
	maxArtifactGIFFrames = 4096
	// Each group of a lossless WebP costs up to 96 KiB of tables. The common
	// encoder aims at 2,600 groups or fewer.
	maxArtifactWebPGroups = 4096
)

// ArtifactImageMeasure names what an image has too much of.
type ArtifactImageMeasure int

const (
	ArtifactImagePixels ArtifactImageMeasure = iota
	ArtifactDeepPNGPixels
	ArtifactGIFFramePixels
	ArtifactGIFFrames
	ArtifactWebPGroups
)

// ArtifactImageLimitError refuses an image that would need too much memory to
// open. It holds numbers only, so every caller can show it without showing
// text from the file.
type ArtifactImageLimitError struct {
	Measure       ArtifactImageMeasure
	Width, Height int
	// Count is the frame pixels, frames or groups that the check had counted
	// when it stopped. It is zero for a refusal of the claimed size, because
	// the product of the sides may not fit.
	Count uint64
	Limit uint64
}

func (e *ArtifactImageLimitError) Error() string {
	limit := groupedDigits(e.Limit)
	switch e.Measure {
	case ArtifactDeepPNGPixels:
		return fmt.Sprintf("the image claims %d x %d pixels, and the limit for a 16-bit PNG is %s pixels", e.Width, e.Height, limit)
	case ArtifactGIFFramePixels:
		return fmt.Sprintf("the image claims %d x %d pixels and its frames add up to at least %s pixels, and the limit for all frames is %s pixels", e.Width, e.Height, groupedDigits(e.Count), limit)
	case ArtifactGIFFrames:
		return fmt.Sprintf("the image claims %d x %d pixels and has at least %s frames, and the limit is %s frames", e.Width, e.Height, groupedDigits(e.Count), limit)
	case ArtifactWebPGroups:
		return fmt.Sprintf("the image claims %d x %d pixels and needs %s groups of WebP code tables, and the limit is %s groups", e.Width, e.Height, groupedDigits(e.Count), limit)
	}
	return fmt.Sprintf("the image claims %d x %d pixels, and the limit is %s pixels", e.Width, e.Height, limit)
}

// Brief is the refusal in as few bytes as possible, for a note that must fit
// in the space of the text it replaces.
func (e *ArtifactImageLimitError) Brief() string {
	switch e.Measure {
	case ArtifactGIFFramePixels:
		return fmt.Sprintf("%d frame pixels; limit %d", e.Count, e.Limit)
	case ArtifactGIFFrames:
		return fmt.Sprintf("%d frames; limit %d", e.Count, e.Limit)
	case ArtifactWebPGroups:
		return fmt.Sprintf("%d code groups; limit %d", e.Count, e.Limit)
	}
	return fmt.Sprintf("%d x %d pixels; limit %d", e.Width, e.Height, e.Limit)
}

func groupedDigits(n uint64) string {
	digits := fmt.Sprint(n)
	for i := len(digits) - 3; i > 0; i -= 3 {
		digits = digits[:i] + "," + digits[i:]
	}
	return digits
}

// checkArtifactPixels compares by division, because the product of two claimed
// sides can be too large for any integer type.
func checkArtifactPixels(measure ArtifactImageMeasure, width, height int, limit uint64) error {
	if width < 0 || height < 0 {
		return errors.New("negative image size")
	}
	w, h := uint64(width), uint64(height)
	if h != 0 && w > limit/h {
		return &ArtifactImageLimitError{Measure: measure, Width: width, Height: height, Limit: limit}
	}
	return nil
}

// preflightArtifactImage reads what the headers of an image claim and refuses
// an image that the full decode could not hold in memory. A limit refusal is
// an *ArtifactImageLimitError. Any other error means that the headers cannot
// be read, so the size is unknown and the image is corrupt.
func preflightArtifactImage(mediaType string, content []byte) error {
	switch mediaType {
	case "image/png":
		return preflightPNG(content)
	case "image/jpeg":
		return preflightJPEG(content)
	case "image/gif":
		return preflightGIF(content)
	case "image/webp":
		_, _, err := webPClaimedSize(content)
		return err
	}
	return fmt.Errorf("no size check for %s", mediaType)
}

func preflightJPEG(content []byte) error {
	config, err := jpeg.DecodeConfig(bytes.NewReader(content))
	if err != nil {
		return err
	}
	return checkArtifactPixels(ArtifactImagePixels, config.Width, config.Height, maxArtifactImagePixels)
}

func preflightPNG(content []byte) error {
	header, err := pngImageHeader(content)
	if err != nil {
		return err
	}
	measure, limit := ArtifactImagePixels, uint64(maxArtifactImagePixels)
	// The color model of a decoded header does not tell every bit depth
	// apart, so the depth comes from the header itself.
	if header[8] == 16 {
		measure, limit = ArtifactDeepPNGPixels, maxArtifactDeepPNGPixels
	}
	if err := checkArtifactPixels(measure, int(binary.BigEndian.Uint32(header)), int(binary.BigEndian.Uint32(header[4:])), limit); err != nil {
		return err
	}
	_, err = png.DecodeConfig(bytes.NewReader(content))
	return err
}

// pngImageHeader returns the data of the IHDR chunk after the PNG decoder has
// accepted it. Reading the header of a palette image with the decoder alone
// would fail when the palette is missing, and that would hide the claimed size.
func pngImageHeader(content []byte) ([]byte, error) {
	const signature, chunkHeader, headerData, checksum = 8, 8, 13, 4
	for offset := uint64(signature); offset+chunkHeader <= uint64(len(content)); {
		data := offset + chunkHeader
		size := uint64(binary.BigEndian.Uint32(content[offset:]))
		if string(content[offset+4:data]) != "IHDR" {
			offset = data + size + checksum
			continue
		}
		end := data + headerData + checksum
		if size != headerData || end > uint64(len(content)) {
			break
		}
		// The input ends with a complete header here. The decoder asks for more
		// input only when it has accepted that header and wants a palette.
		if _, err := png.DecodeConfig(bytes.NewReader(content[:end])); err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, err
		}
		return content[data:end], nil
	}
	return nil, errors.New("png: no complete image header")
}
