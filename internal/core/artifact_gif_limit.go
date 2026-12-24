package core

import (
	"encoding/binary"
	"io"
)

// preflightGIF adds up the frames of a GIF without decoding one. It walks the
// blocks as image/gif does. Where that decoder would stop, the walk stops too
// and leaves the verdict on the file to the decoder, which cannot reach a
// frame that the walk has not counted.
func preflightGIF(content []byte) error {
	const fixedHeader = 13
	if len(content) < fixedHeader {
		return io.ErrUnexpectedEOF
	}
	width, height := littleEndianPair(content[6:])
	if err := checkArtifactPixels(ArtifactImagePixels, width, height, maxArtifactImagePixels); err != nil {
		return err
	}
	blocks := gifBlocks(content[fixedHeader:])
	if !blocks.skipColorTable(content[10]) {
		return nil
	}
	frames, total := uint64(0), uint64(0)
	for {
		tag, ok := blocks.take(1)
		if !ok {
			return nil
		}
		switch tag[0] {
		case 0x21:
			if !blocks.skipExtension() {
				return nil
			}
		case 0x2c:
			descriptor, ok := blocks.take(9)
			if !ok {
				return nil
			}
			frameWidth, frameHeight := littleEndianPair(descriptor[4:])
			area := uint64(frameWidth) * uint64(frameHeight)
			frames++
			if frames > maxArtifactGIFFrames {
				return &ArtifactImageLimitError{Measure: ArtifactGIFFrames, Width: width, Height: height, Count: frames, Limit: maxArtifactGIFFrames}
			}
			if area > maxArtifactGIFFramePixels-total {
				return &ArtifactImageLimitError{Measure: ArtifactGIFFramePixels, Width: width, Height: height, Count: total + area, Limit: maxArtifactGIFFramePixels}
			}
			total += area
			if !blocks.skipColorTable(descriptor[8]) {
				return nil
			}
			// One byte of code size comes before the compressed pixels.
			if _, ok := blocks.take(1); !ok || !blocks.skipData() {
				return nil
			}
		default:
			// The end of the file, or a tag that the decoder refuses.
			return nil
		}
	}
}

func littleEndianPair(b []byte) (int, int) {
	return int(binary.LittleEndian.Uint16(b)), int(binary.LittleEndian.Uint16(b[2:]))
}

// gifBlocks is the part of a GIF that is still unread. Each method reports
// false when the file ends too early or breaks a rule of the decoder.
type gifBlocks []byte

func (b *gifBlocks) take(n int) ([]byte, bool) {
	if len(*b) < n {
		return nil, false
	}
	taken := (*b)[:n]
	*b = (*b)[n:]
	return taken, true
}

func (b *gifBlocks) skipColorTable(fields byte) bool {
	if fields&0x80 == 0 {
		return true
	}
	_, ok := b.take(3 << (1 + fields&7))
	return ok
}

// skipData skips blocks that each start with their length, up to and including
// the empty block that ends them.
func (b *gifBlocks) skipData() bool {
	for {
		size, ok := b.take(1)
		if !ok {
			return false
		}
		if size[0] == 0 {
			return true
		}
		if _, ok = b.take(int(size[0])); !ok {
			return false
		}
	}
}

func (b *gifBlocks) skipExtension() bool {
	label, ok := b.take(1)
	if !ok {
		return false
	}
	switch label[0] {
	case 0xf9: // Graphic control has a fixed size and no data blocks.
		control, ok := b.take(6)
		return ok && control[0] == 4 && control[5] == 0
	case 0x01: // Plain text
		if _, ok = b.take(13); !ok {
			return false
		}
	case 0xff: // Application: some writers use another size than 11.
		size, ok := b.take(1)
		if !ok {
			return false
		}
		if _, ok = b.take(int(size[0])); !ok {
			return false
		}
	case 0xfe: // Comment
	default:
		return false
	}
	return b.skipData()
}
