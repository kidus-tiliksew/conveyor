package testimage

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
)

// The fixtures in this file state a size that the test chooses. A claim holds
// headers only, so it stays a few bytes long whatever size it states. A solid
// image is complete, and its encoder reads one shared row, so building it
// takes the memory of that row and not of the picture.

// PNGClaim is a PNG that ends after its header. colorType is 0 for gray, 2 for
// color, 3 for a palette and 6 for color with alpha.
func PNGClaim(width, height uint32, depth, colorType, interlace byte) []byte {
	data := binary.BigEndian.AppendUint32(nil, width)
	data = binary.BigEndian.AppendUint32(data, height)
	return append([]byte("\x89PNG\r\n\x1a\n"), PNGChunk("IHDR", append(data, depth, colorType, 0, 0, interlace))...)
}

// PNGChunk is one chunk with its length and checksum.
func PNGChunk(kind string, data []byte) []byte {
	chunk := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
	chunk = append(append(chunk, kind...), data...)
	return binary.BigEndian.AppendUint32(chunk, crc32.ChecksumIEEE(chunk[4:]))
}

// JPEGClaim is a JPEG that ends after its frame header. progressive selects
// the frame type whose decode costs the most memory.
func JPEGClaim(width, height uint16, components int, progressive bool) []byte {
	out := append([]byte{0xff, 0xd8, 0xff, 0xe0, 0, 16}, "JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00"...)
	marker := byte(0xc0)
	if progressive {
		marker = 0xc2
	}
	out = append(out, 0xff, marker, 0, byte(8+3*components), 8)
	out = binary.BigEndian.AppendUint16(out, height)
	out = binary.BigEndian.AppendUint16(out, width)
	out = append(out, byte(components))
	for i := range components {
		out = append(out, byte(i+1), 0x11, 0)
	}
	return out
}

// GIFClaim is a GIF whose screen states width and height, with a palette of
// two colors and no frame.
func GIFClaim(width, height uint16) []byte {
	out := binary.LittleEndian.AppendUint16([]byte("GIF89a"), width)
	out = binary.LittleEndian.AppendUint16(out, height)
	return append(out, 0x80, 0, 0, 0, 0, 0, 255, 255, 255)
}

// GIFFrame is one frame that states a size and holds no pixels.
func GIFFrame(width, height uint16) []byte {
	out := binary.LittleEndian.AppendUint16([]byte{0x2c, 0, 0, 0, 0}, width)
	out = binary.LittleEndian.AppendUint16(out, height)
	return append(out, 0, 2, 0)
}

// WebPFile wraps chunks in the container and states its length.
func WebPFile(chunks ...[]byte) []byte {
	body := append([]byte("WEBP"), bytes.Join(chunks, nil)...)
	return append(binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(len(body))), body...)
}

// WebPChunk is one chunk, with the padding byte that an odd length needs.
func WebPChunk(kind string, data []byte) []byte {
	out := append(binary.LittleEndian.AppendUint32([]byte(kind), uint32(len(data))), data...)
	if len(data)%2 == 1 {
		out = append(out, 0)
	}
	return out
}

// WebPCanvas is the VP8X chunk of an extended file.
func WebPCanvas(width, height int, alpha bool) []byte {
	data := make([]byte, 10)
	if alpha {
		data[0] = 1 << 4
	}
	for i := range 3 {
		data[4+i], data[7+i] = byte((width-1)>>(8*i)), byte((height-1)>>(8*i))
	}
	return WebPChunk("VP8X", data)
}

// webPLossyPixel is the data of a complete lossy frame of one pixel.
const webPLossyPixel = "\x30\x01\x00\x9d\x01\x2a\x01\x00\x01\x00\x0e\xc0\xfe\x25\xa4\x00\x03\x70\x00\x00\x00\x00"

// WebPLossy is a VP8 chunk that states width and height. It is complete only
// at 1 x 1.
func WebPLossy(width, height int) []byte {
	data := []byte(webPLossyPixel)
	binary.LittleEndian.PutUint16(data[6:], uint16(width))
	binary.LittleEndian.PutUint16(data[8:], uint16(height))
	return WebPChunk("VP8 ", data)
}

// WebPBits writes the bit stream of a lossless WebP, lowest bit first.
type WebPBits struct {
	Data []byte
	n    int
}

// Put appends the low count bits of value.
func (b *WebPBits) Put(value uint32, count int) *WebPBits {
	for i := range count {
		if b.n%8 == 0 {
			b.Data = append(b.Data, 0)
		}
		b.Data[b.n/8] |= byte(value>>i&1) << (b.n % 8)
		b.n++
	}
	return b
}

// Len is the number of bits written so far.
func (b *WebPBits) Len() int { return b.n }

// Symbol writes a prefix code with one symbol, which costs no bits per use.
func (b *WebPBits) Symbol(symbol uint32) *WebPBits { return b.Put(0b101, 3).Put(symbol, 8) }

// Pair writes a prefix code with two symbols, which costs one bit per use.
func (b *WebPBits) Pair(first, second uint32) *WebPBits {
	return b.Put(0b111, 3).Put(first, 8).Put(second, 8)
}

// Solid writes the five codes of an image whose pixels all have one color.
func (b *WebPBits) Solid(red, green, blue, alpha uint32) *WebPBits {
	return b.Symbol(green).Symbol(red).Symbol(blue).Symbol(alpha).Symbol(0)
}

// WebPLosslessHeader starts a lossless stream that states width and height.
func WebPLosslessHeader(width, height int) *WebPBits {
	return new(WebPBits).Put(0x2f, 8).Put(uint32(width-1), 14).Put(uint32(height-1), 14).Put(0, 4)
}

// WebPSolidStream writes the part of a lossless stream after its header: no
// transform, no color cache, no group map, and one color.
func WebPSolidStream(bits *WebPBits) *WebPBits { return bits.Put(0, 3).Solid(10, 200, 30, 255) }

// WebPLossless is a file of one VP8L chunk.
func WebPLossless(bits *WebPBits) []byte { return WebPFile(WebPChunk("VP8L", bits.Data)) }

// solidRow is an image that uses one row for every line.
func solidRow(width, height int) *image.Gray {
	row := make([]uint8, width)
	for i := range row {
		row[i] = 0x80
	}
	return &image.Gray{Pix: row, Stride: 0, Rect: image.Rect(0, 0, width, height)}
}

func SolidPNG(width, height int) []byte {
	var b bytes.Buffer
	if err := png.Encode(&b, solidRow(width, height)); err != nil {
		panic(err)
	}
	return b.Bytes()
}

func SolidJPEG(width, height int) []byte {
	var b bytes.Buffer
	if err := jpeg.Encode(&b, solidRow(width, height), nil); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// SolidGIF has the given number of equal frames.
func SolidGIF(width, height, frames int) []byte {
	frame := &image.Paletted{Pix: make([]uint8, width), Stride: 0, Rect: image.Rect(0, 0, width, height), Palette: color.Palette{color.Black, color.White}}
	all := &gif.GIF{Delay: make([]int, frames)}
	for range frames {
		all.Image = append(all.Image, frame)
	}
	var b bytes.Buffer
	if err := gif.EncodeAll(&b, all); err != nil {
		panic(err)
	}
	return b.Bytes()
}

func SolidWebP(width, height int) []byte {
	return WebPLossless(WebPSolidStream(WebPLosslessHeader(width, height)))
}
