package core

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/image/riff"
	"golang.org/x/image/webp"

	"github.com/kidus-tiliksew/conveyor/internal/testimage"
)

var errPixelClaimDecode = errors.New("the test stopped the full decode")

// pixelClaimSpy runs the media check with a full decode that it counts. A test
// passes a decode that only fails for every image over or near a limit, so a
// broken check shows as a count and never reserves the memory.
func pixelClaimSpy(content []byte, decode func(string, []byte) error) (int, error) {
	calls := 0
	_, err := validateArtifactMedia("", content, func(mediaType string, content []byte) error {
		calls++
		return decode(mediaType, content)
	})
	return calls, err
}

func pixelClaimStop(string, []byte) error { return errPixelClaimDecode }

// requirePixelClaimAdmitted proves that the image reaches the full decode, and
// that the check hands on the error of that decode.
func requirePixelClaimAdmitted(t *testing.T, label string, content []byte) {
	t.Helper()
	if calls, err := pixelClaimSpy(content, pixelClaimStop); calls != 1 || !errors.Is(err, errPixelClaimDecode) {
		t.Fatalf("%s: full decodes=%d err=%v, want one decode and its error", label, calls, err)
	}
}

// requirePixelClaimRefused proves a limit refusal without a full decode, and
// that the refusal names each of words.
func requirePixelClaimRefused(t *testing.T, label string, content []byte, measure ArtifactImageMeasure, words ...string) {
	t.Helper()
	calls, err := pixelClaimSpy(content, pixelClaimStop)
	if calls != 0 {
		t.Fatalf("%s: full decodes=%d err=%v, want none", label, calls, err)
	}
	requirePixelClaimLimit(t, label, err, measure, words...)
}

func requirePixelClaimLimit(t *testing.T, label string, err error, measure ArtifactImageMeasure, words ...string) {
	t.Helper()
	var limit *ArtifactImageLimitError
	if !errors.As(err, &limit) || limit.Measure != measure {
		t.Fatalf("%s: err=%v, want a limit refusal of measure %d", label, err, measure)
	}
	for _, word := range words {
		if !strings.Contains(err.Error(), word) {
			t.Fatalf("%s: refusal %q does not name %q", label, err, word)
		}
	}
}

// requirePixelClaimCorrupt proves a refusal of a damaged file that names no
// limit. calls is the number of full decodes that the file reaches.
func requirePixelClaimCorrupt(t *testing.T, label string, content []byte, calls int) {
	t.Helper()
	got, err := pixelClaimSpy(content, decodeArtifactImage)
	var limit *ArtifactImageLimitError
	if got != calls || err == nil || errors.As(err, &limit) || !strings.Contains(err.Error(), "corrupt image: ") {
		t.Fatalf("%s: full decodes=%d err=%v, want %d and a corrupt image", label, got, err, calls)
	}
}

func requirePixelClaimDecoded(t *testing.T, label string, content []byte) {
	t.Helper()
	if calls, err := pixelClaimSpy(content, decodeArtifactImage); calls != 1 || err != nil {
		t.Fatalf("%s: full decodes=%d err=%v, want one complete decode", label, calls, err)
	}
}

// pixelClaimStream is a file of one lossless stream that ends before its main
// raster.
func pixelClaimStream(width, height int) []byte {
	return testimage.WebPLossless(testimage.WebPLosslessHeader(width, height).Put(0, 3))
}

func TestPixelClaimOrder(t *testing.T) {
	for _, tc := range []struct {
		name            string
		complete, claim []byte
	}{
		{"PNG", testimage.SolidPNG(6400, 4000), testimage.PNGClaim(6401, 4000, 8, 0, 0)},
		{"JPEG", testimage.SolidJPEG(6400, 4000), testimage.JPEGClaim(6401, 4000, 1, false)},
		{"GIF", testimage.SolidGIF(6400, 4000, 1), testimage.GIFClaim(6401, 4000)},
		{"WebP", testimage.SolidWebP(6400, 4000), pixelClaimStream(6401, 4000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirePixelClaimDecoded(t, "a complete image at the limit", tc.complete)
			requirePixelClaimRefused(t, "a header over the limit", tc.claim, ArtifactImagePixels, "6401 x 4000 pixels", "25,600,000 pixels")
		})
	}
}

func TestPixelClaimDecode(t *testing.T) {
	for _, tc := range []struct {
		name            string
		boundary, small []byte
	}{
		{"PNG", testimage.PNGClaim(6400, 4000, 8, 0, 0), testimage.SolidPNG(64, 64)},
		{"JPEG", testimage.JPEGClaim(6400, 4000, 1, false), testimage.SolidJPEG(64, 64)},
		{"GIF", testimage.GIFClaim(6400, 4000), testimage.SolidGIF(64, 64, 1)},
		{"WebP", pixelClaimStream(6400, 4000), testimage.SolidWebP(64, 64)},
	} {
		requirePixelClaimAdmitted(t, tc.name+" at the limit", tc.boundary)
		requirePixelClaimDecoded(t, tc.name, tc.small)
		requirePixelClaimCorrupt(t, "truncated "+tc.name, tc.small[:len(tc.small)-6], 1)
	}
	// The public function uses the real decode.
	animated := testimage.SolidGIF(8, 8, 3)
	if media, err := ValidateArtifactMedia("image/gif", animated); err != nil || media != "image/gif" {
		t.Fatalf("animated GIF: %q %v", media, err)
	}
	if _, err := ValidateArtifactMedia("image/gif", animated[:len(animated)-3]); err == nil || !strings.Contains(err.Error(), "corrupt image: ") {
		t.Fatalf("truncated animated GIF: %v", err)
	}
}

func TestPixelClaimProduct(t *testing.T) {
	const widest, tallest = 1<<31 - 1, 1<<29 - 1
	requirePixelClaimAdmitted(t, "one long row", testimage.PNGClaim(25_600_000, 1, 8, 0, 0))
	requirePixelClaimAdmitted(t, "one long column", testimage.PNGClaim(1, 25_600_000, 8, 0, 0))
	requirePixelClaimRefused(t, "one pixel too many", testimage.PNGClaim(1, 25_600_001, 8, 0, 0), ArtifactImagePixels, "1 x 25600001 pixels")
	requirePixelClaimRefused(t, "a product of 2^32", testimage.PNGClaim(65536, 65536, 8, 0, 0), ArtifactImagePixels, "65536 x 65536 pixels")
	requirePixelClaimRefused(t, "the largest product that the decoder takes", testimage.PNGClaim(widest, tallest, 8, 0, 0), ArtifactImagePixels, "2147483647 x 536870911 pixels")
	// The decoder calls a larger header invalid, so no such file is open to it.
	requirePixelClaimCorrupt(t, "a product over the decoder's own bound", testimage.PNGClaim(widest, widest, 8, 0, 0), 0)
}

func TestPixelClaimPNG(t *testing.T) {
	palette := testimage.PNGChunk("PLTE", []byte{0, 0, 0, 255, 255, 255})
	pixels := testimage.PNGChunk("IDAT", nil)
	// The interlaced form comes first: its passes cost as much again as the
	// picture.
	for _, interlace := range []byte{1, 0} {
		for _, colorType := range []byte{0, 2, 6} {
			kind := fmt.Sprintf("interlace %d, color type %d, ", interlace, colorType)
			requirePixelClaimAdmitted(t, kind+"16-bit at its limit", testimage.PNGClaim(3200, 4000, 16, colorType, interlace))
			requirePixelClaimRefused(t, kind+"16-bit over its limit", testimage.PNGClaim(3201, 4000, 16, colorType, interlace), ArtifactDeepPNGPixels, "3201 x 4000 pixels", "16-bit PNG", "12,800,000 pixels")
			requirePixelClaimAdmitted(t, kind+"8-bit at the 16-bit limit", testimage.PNGClaim(3200, 4000, 8, colorType, interlace))
			requirePixelClaimAdmitted(t, kind+"8-bit over the 16-bit limit", testimage.PNGClaim(3201, 4000, 8, colorType, interlace))
			requirePixelClaimRefused(t, kind+"8-bit over its limit", testimage.PNGClaim(6401, 4000, 8, colorType, interlace), ArtifactImagePixels, "25,600,000 pixels")
		}
		requirePixelClaimAdmitted(t, "palette at the limit", bytes.Join([][]byte{testimage.PNGClaim(6400, 4000, 8, 3, interlace), palette, pixels}, nil))
		requirePixelClaimRefused(t, "palette over the limit", bytes.Join([][]byte{testimage.PNGClaim(6401, 4000, 8, 3, interlace), palette, pixels}, nil), ArtifactImagePixels, "6401 x 4000 pixels")
		// The size counts even when the palette is missing.
		requirePixelClaimRefused(t, "no palette, over the limit", testimage.PNGClaim(6401, 4000, 8, 3, interlace), ArtifactImagePixels, "6401 x 4000 pixels")
		requirePixelClaimCorrupt(t, "no palette, at the limit", testimage.PNGClaim(6400, 4000, 8, 3, interlace), 0)
	}
	// The decoder skips a chunk it does not know, also before the header.
	early := func(width uint32) []byte {
		claim := testimage.PNGClaim(width, 4000, 16, 2, 0)
		return bytes.Join([][]byte{claim[:8], testimage.PNGChunk("teXt", []byte("early")), claim[8:]}, nil)
	}
	requirePixelClaimAdmitted(t, "a late header at the limit", early(3200))
	requirePixelClaimRefused(t, "a late header over the limit", early(3201), ArtifactDeepPNGPixels, "3201 x 4000 pixels")
	// A header with a wrong checksum claims nothing.
	damaged := testimage.PNGClaim(6401, 4000, 8, 0, 0)
	damaged[len(damaged)-1] ^= 1
	requirePixelClaimCorrupt(t, "a damaged header", damaged, 0)
	requirePixelClaimCorrupt(t, "half a header", testimage.PNGClaim(6401, 4000, 8, 0, 0)[:20], 0)
}

func TestPixelClaimJPEG(t *testing.T) {
	for _, components := range []int{1, 3, 4} {
		for _, progressive := range []bool{true, false} {
			kind := fmt.Sprintf("%d components, progressive %t, ", components, progressive)
			requirePixelClaimAdmitted(t, kind+"at the limit", testimage.JPEGClaim(6400, 4000, components, progressive))
			requirePixelClaimRefused(t, kind+"over the limit", testimage.JPEGClaim(6401, 4000, components, progressive), ArtifactImagePixels, "6401 x 4000 pixels", "25,600,000 pixels")
		}
	}
	requirePixelClaimCorrupt(t, "no frame header", testimage.JPEGClaim(6401, 4000, 1, false)[:20], 0)
}

func TestPixelClaimGIFSum(t *testing.T) {
	full := testimage.GIFFrame(4000, 4000)
	atLimit := append(testimage.GIFClaim(4000, 4000), bytes.Repeat(full, 16)...)
	requirePixelClaimAdmitted(t, "frames of 256,000,000 pixels", append(bytes.Clone(atLimit), ';'))
	over := append(bytes.Clone(atLimit), testimage.GIFFrame(1, 1)...)
	requirePixelClaimRefused(t, "one frame pixel too many", append(over, ';'), ArtifactGIFFramePixels, "4000 x 4000 pixels", "256,000,001 pixels", "256,000,000 pixels")
	requirePixelClaimRefused(t, "a screen over the limit", testimage.GIFClaim(6401, 4000), ArtifactImagePixels, "25,600,000 pixels")
	// A screen recording has more pixels in its frames than one still image
	// can have.
	if _, err := ValidateArtifactMedia("image/gif", testimage.SolidGIF(800, 600, 100)); err != nil {
		t.Fatalf("100 frames of 800 x 600: %v", err)
	}
}

func TestPixelClaimGIFCount(t *testing.T) {
	for _, tc := range []struct {
		name  string
		frame []byte
	}{{"empty", testimage.GIFFrame(0, 0)}, {"repeated", testimage.GIFFrame(1, 1)}} {
		atLimit := append(testimage.GIFClaim(1, 1), bytes.Repeat(tc.frame, 4096)...)
		requirePixelClaimAdmitted(t, "4,096 "+tc.name+" frames", append(bytes.Clone(atLimit), ';'))
		requirePixelClaimRefused(t, "4,097 "+tc.name+" frames", append(append(bytes.Clone(atLimit), tc.frame...), ';'), ArtifactGIFFrames, "4,097 frames", "4,096 frames")
	}
}

func TestPixelClaimGIFBlocks(t *testing.T) {
	palette := testimage.GIFFrame(4000, 4000)
	palette = append(append(palette[:9:9], 0x81), append(make([]byte, 12), palette[10:]...)...)
	// Every block kind comes before the frames, and the first one has an
	// application name of 10 bytes in place of 11.
	blocks := bytes.Join([][]byte{
		testimage.GIFClaim(4000, 4000),
		[]byte("\x21\xff\x0aADOBE:IR1.\x03abc\x00"),
		[]byte("\x21\xff\x0bNETSCAPE2.0\x03\x01\x00\x00\x00"),
		[]byte("\x21\xfe\x05notes\x00"),
		[]byte("\x21\xf9\x04\x00\x00\x00\x00\x00"),
		[]byte("\x21\x01\x0c\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02hi\x00"),
		palette,
		bytes.Repeat(testimage.GIFFrame(4000, 4000), 15),
	}, nil)
	requirePixelClaimAdmitted(t, "every block kind at the limit", append(bytes.Clone(blocks), ';'))
	requirePixelClaimRefused(t, "a late excess", append(append(bytes.Clone(blocks), testimage.GIFFrame(1, 1)...), ';'), ArtifactGIFFramePixels, "256,000,001 pixels")

	// The frames of this fixture bring their own color tables, so its blocks
	// start right after the screen.
	const screen = 13
	small := testimage.SolidGIF(8, 8, 2)
	requirePixelClaimDecoded(t, "a complete GIF", small)
	extended := func(blocks string) []byte {
		return bytes.Join([][]byte{small[:screen], []byte(blocks), small[screen:]}, nil)
	}
	requirePixelClaimDecoded(t, "a comment before the frames", extended("\x21\xfe\x05notes\x00"))
	for name, content := range map[string][]byte{
		"a short block":           small[:len(small)-4],
		"an unknown extension":    extended("\x21\x77\x00"),
		"an unknown tag":          extended("\x99"),
		"a wrong graphic control": extended("\x21\xf9\x05\x00\x00\x00\x00\x00"),
		"half a color table":      testimage.GIFClaim(8, 8)[:15],
	} {
		requirePixelClaimCorrupt(t, name, content, 1)
	}
	requirePixelClaimCorrupt(t, "half a header", small[:8], 0)
}

func TestPixelClaimWebPFrame(t *testing.T) {
	tiny := testimage.WebPCanvas(1, 1, false)
	lossless := func(width, height int) []byte {
		return testimage.WebPChunk("VP8L", testimage.WebPSolidStream(testimage.WebPLosslessHeader(width, height)).Data)
	}
	odd := testimage.WebPChunk("XMP ", []byte("odd"))
	for name, content := range map[string][]byte{
		"a lossy frame":               testimage.WebPFile(testimage.WebPLossy(1, 1)),
		"a canvas and lossy frame":    testimage.WebPFile(tiny, testimage.WebPLossy(1, 1)),
		"a canvas and lossless frame": testimage.WebPFile(tiny, lossless(1, 1)),
		"an odd chunk with padding":   testimage.WebPFile(tiny, odd, lossless(3, 2)),
	} {
		requirePixelClaimDecoded(t, name, content)
	}
	for name, content := range map[string][]byte{
		"a lossy frame":                      testimage.WebPFile(testimage.WebPLossy(6401, 4000)),
		"a lossy frame in a tiny canvas":     testimage.WebPFile(tiny, testimage.WebPLossy(6401, 4000)),
		"a lossless frame in a tiny canvas":  testimage.WebPFile(tiny, lossless(6401, 4000)),
		"a lossless frame after odd padding": testimage.WebPFile(tiny, odd, lossless(6401, 4000)),
		"a large canvas and a tiny frame":    testimage.WebPFile(testimage.WebPCanvas(6401, 4000, false), testimage.WebPLossy(1, 1)),
	} {
		t.Run(name, func(t *testing.T) {
			requirePixelClaimRefused(t, name, content, ArtifactImagePixels, "6401 x 4000 pixels", "25,600,000 pixels")
		})
	}
	lossy := testimage.WebPFile(testimage.WebPLossy(1, 1))
	delta := testimage.WebPLossy(1, 1)
	delta[8] |= 1
	unpadded := bytes.Join([][]byte{tiny, odd[:len(odd)-1], lossless(1, 1)}, nil)
	for name, content := range map[string][]byte{
		"a frame that the file cuts off": lossy[:len(lossy)-4],
		"two canvases":                   testimage.WebPFile(tiny, tiny, testimage.WebPLossy(1, 1)),
		"no frame":                       testimage.WebPFile(tiny),
		"a frame of a video":             testimage.WebPFile(delta),
		"an odd chunk without padding":   testimage.WebPFile(unpadded),
	} {
		requirePixelClaimCorrupt(t, name, content, 0)
	}
}

// A lossy file that ends right after its frame header still states its size,
// so the size decides between the two refusals. Neither reaches the decoder,
// which would reserve memory for the missing part.
func TestPixelClaimWebPShort(t *testing.T) {
	requirePixelClaimAdmitted(t, "a complete lossy file", testimage.WebPFile(testimage.WebPLossy(1, 1)))
	const container, chunkHeader, frameHeader = 12, 8, 10
	for _, tc := range []struct {
		name   string
		before []byte
	}{{"a plain file", nil}, {"a file with a canvas", testimage.WebPCanvas(1, 1, false)}} {
		t.Run(tc.name, func(t *testing.T) {
			short := func(width int) []byte {
				return testimage.WebPFile(tc.before, testimage.WebPLossy(width, 4000))[:container+len(tc.before)+chunkHeader+frameHeader]
			}
			requirePixelClaimRefused(t, "a short file over the limit", short(6401), ArtifactImagePixels, "6401 x 4000 pixels", "25,600,000 pixels")
			requirePixelClaimCorrupt(t, "a short file at the limit", short(6400), 0)
			// One byte less and the size is not known.
			unknown := short(6401)
			requirePixelClaimCorrupt(t, "a file without its last size byte", unknown[:len(unknown)-1], 0)
		})
	}
	// The decoder does not read a frame in a chunk of 2 GiB or more.
	huge := testimage.WebPFile(testimage.WebPLossy(6401, 4000))
	binary.LittleEndian.PutUint32(huge[4:], 1<<32-1)
	binary.LittleEndian.PutUint32(huge[container+4:], 1<<31)
	requirePixelClaimCorrupt(t, "a chunk of 2 GiB", huge, 0)
}

// Each file here ends right after the bytes from which its decoder can read
// the size. calls is how often the same file at the limit reaches the full
// decode, which then finds the missing pixels.
func TestPixelClaimCutAfterSize(t *testing.T) {
	claimed := func(t *testing.T, claim func(int) []byte, calls int) {
		t.Helper()
		requirePixelClaimRefused(t, "over the limit", claim(6401), ArtifactImagePixels, "6401 x 4000 pixels", "25,600,000 pixels")
		requirePixelClaimCorrupt(t, "at the limit", claim(6400), calls)
	}
	for _, tc := range []struct {
		name  string
		claim func(width int) []byte
		calls int
	}{
		{"PNG", func(width int) []byte { return testimage.PNGClaim(uint32(width), 4000, 8, 0, 0) }, 1},
		{"PNG with a palette", func(width int) []byte { return testimage.PNGClaim(uint32(width), 4000, 8, 3, 0) }, 0},
		{"JPEG", func(width int) []byte { return testimage.JPEGClaim(uint16(width), 4000, 3, false) }, 1},
		{"GIF", func(width int) []byte { return testimage.GIFClaim(uint16(width), 4000)[:13] }, 1},
		{"lossless WebP", func(width int) []byte {
			return testimage.WebPLossless(testimage.WebPLosslessHeader(width, 4000).Put(0, 3))[:12+8+5]
		}, 0},
		{"WebP canvas", func(width int) []byte { return testimage.WebPFile(testimage.WebPCanvas(width, 4000, false)) }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) { claimed(t, tc.claim, tc.calls) })
	}
	t.Run("GIF frames", func(t *testing.T) {
		cut := func(last []byte) []byte {
			return append(append(testimage.GIFClaim(4000, 4000), bytes.Repeat(testimage.GIFFrame(4000, 4000), 16)...), last[:10]...)
		}
		requirePixelClaimAdmitted(t, "at the limit", cut(testimage.GIFFrame(0, 0)))
		requirePixelClaimRefused(t, "over the limit", cut(testimage.GIFFrame(1, 1)), ArtifactGIFFramePixels, "256,000,001 pixels")
	})
	// Without a JFIF marker, the decoder states a size only when it reaches the
	// first scan. A file that ends before that proves no size.
	t.Run("JPEG without a JFIF marker", func(t *testing.T) {
		plain := func(width uint16) []byte {
			claim := testimage.JPEGClaim(width, 4000, 3, false)
			return append(claim[:2:2], claim[2+2+16:]...)
		}
		scan := []byte{0xff, 0xda, 0, 2}
		requirePixelClaimRefused(t, "over the limit with a scan", append(plain(6401), scan...), ArtifactImagePixels, "6401 x 4000 pixels")
		requirePixelClaimCorrupt(t, "over the limit without a scan", plain(6401), 0)
	})
}

func TestPixelClaimWebPAlpha(t *testing.T) {
	compressed := func(bits *testimage.WebPBits) []byte {
		return testimage.WebPChunk("ALPH", append([]byte{1}, bits.Data...))
	}
	raw := testimage.WebPChunk("ALPH", []byte{0, 0x7f})
	solid := compressed(testimage.WebPSolidStream(new(testimage.WebPBits)))
	small, frame := testimage.WebPCanvas(1, 1, true), testimage.WebPLossy(1, 1)
	requirePixelClaimDecoded(t, "raw alpha", testimage.WebPFile(small, raw, frame))
	requirePixelClaimDecoded(t, "compressed alpha", testimage.WebPFile(small, solid, frame))
	large := testimage.WebPCanvas(6401, 4000, true)
	requirePixelClaimRefused(t, "a large canvas with raw alpha", testimage.WebPFile(large, raw, frame), ArtifactImagePixels, "6401 x 4000 pixels")
	requirePixelClaimRefused(t, "a large canvas with compressed alpha", testimage.WebPFile(large, solid, frame), ArtifactImagePixels, "6401 x 4000 pixels")
	for name, content := range map[string][]byte{
		"no alpha after its flag":           testimage.WebPFile(small, frame),
		"alpha without its flag":            testimage.WebPFile(testimage.WebPCanvas(1, 1, false), raw, frame),
		"two alpha chunks":                  testimage.WebPFile(small, raw, raw, frame),
		"a lossless frame after alpha":      testimage.WebPFile(small, raw, testimage.WebPChunk("VP8L", testimage.WebPSolidStream(testimage.WebPLosslessHeader(1, 1)).Data)),
		"an unknown compression":            testimage.WebPFile(small, testimage.WebPChunk("ALPH", []byte{2, 0}), frame),
		"compressed alpha on a wide canvas": testimage.WebPFile(testimage.WebPCanvas(1<<14+1, 1, true), solid, frame),
	} {
		requirePixelClaimCorrupt(t, name, content, 0)
	}
}

// pixelClaimGroupMap writes the start of a lossless stream that has two tiles
// of 4 x 4 pixels: the first uses group 0 and the second uses group last.
func pixelClaimGroupMap(bits *testimage.WebPBits, last uint32) *testimage.WebPBits {
	// No more transforms, no color cache, a group map, tiles of 4 pixels, and
	// no color cache in the map.
	bits.Put(0, 1).Put(0, 1).Put(1, 1).Put(0, 3).Put(0, 1)
	bits.Pair(0, last&0xff).Pair(0, last>>8).Symbol(0).Symbol(0).Symbol(0)
	return bits.Put(0b00, 2).Put(0b11, 2)
}

func TestPixelClaimWebPGroups(t *testing.T) {
	predictor := func(bits *testimage.WebPBits) *testimage.WebPBits {
		return bits.Put(1, 1).Put(0, 2).Put(0, 3).Put(0, 1).Solid(0, 11, 0, 0)
	}
	// Two colors pack eight pixels into one, so the map has two tiles only when
	// the width shrinks with them.
	twoColors := func(bits *testimage.WebPBits) *testimage.WebPBits {
		return bits.Put(1, 1).Put(3, 2).Put(1, 8).Put(0, 1).Solid(1, 2, 3, 255)
	}
	green := func(bits *testimage.WebPBits) *testimage.WebPBits { return bits.Put(1, 1).Put(2, 2) }
	frame := testimage.WebPLossy(1, 1)
	for _, tc := range []struct {
		name  string
		build func(last uint32) []byte
	}{
		{"main", func(last uint32) []byte {
			return testimage.WebPLossless(pixelClaimGroupMap(testimage.WebPLosslessHeader(8, 4), last))
		}},
		{"alpha", func(last uint32) []byte {
			alpha := testimage.WebPChunk("ALPH", append([]byte{1}, pixelClaimGroupMap(new(testimage.WebPBits), last).Data...))
			return testimage.WebPFile(testimage.WebPCanvas(8, 4, true), alpha, frame)
		}},
		{"transforms", func(last uint32) []byte {
			return testimage.WebPLossless(pixelClaimGroupMap(twoColors(green(predictor(testimage.WebPLosslessHeader(64, 4)))), last))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirePixelClaimAdmitted(t, "group 4095", tc.build(4095))
			requirePixelClaimRefused(t, "group 4096", tc.build(4096), ArtifactWebPGroups, "4,097 groups", "4,096 groups")
			requirePixelClaimRefused(t, "group 65535", tc.build(65535), ArtifactWebPGroups, "65,536 groups")
		})
	}
	repeated := testimage.WebPLossless(testimage.WebPSolidStream(green(green(testimage.WebPLosslessHeader(8, 4)))))
	requirePixelClaimCorrupt(t, "a repeated transform", repeated, 0)
}

func TestPixelClaimWebPUnreadable(t *testing.T) {
	complete := pixelClaimGroupMap(testimage.WebPLosslessHeader(8, 4), 65535)
	requirePixelClaimRefused(t, "a complete map", testimage.WebPLossless(complete), ArtifactWebPGroups, "65,536 groups")
	// The same map ends inside its codes. Its groups are unknown, whatever the
	// bits before the end suggest.
	requirePixelClaimCorrupt(t, "a map that ends early", testimage.WebPLossless(&testimage.WebPBits{Data: complete.Data[:len(complete.Data)-2]}), 0)
	wide := pixelClaimGroupMap(testimage.WebPLosslessHeader(512, 512), 65535)
	requirePixelClaimCorrupt(t, "a map without most of its tiles", testimage.WebPLossless(wide), 0)
}

// requirePixelClaimParity compares the size check with the decoder. Where the
// decoder accepts a file, the check must accept it with the same size.
func requirePixelClaimParity(t *testing.T, label string, content []byte) (width int, accepted bool) {
	t.Helper()
	decoded, decodeErr := webp.Decode(bytes.NewReader(content))
	width, height, err := webPClaimedSize(content)
	if decodeErr != nil {
		return 0, false
	}
	if err != nil {
		t.Fatalf("%s: the decoder accepts the file and the check refuses it: %v", label, err)
	}
	if bounds := decoded.Bounds(); width != bounds.Dx() || height != bounds.Dy() {
		t.Fatalf("%s: the check reads %d x %d and the decoder returns %d x %d", label, width, height, bounds.Dx(), bounds.Dy())
	}
	return width, true
}

func TestPixelClaimWebPMutations(t *testing.T) {
	const side, headerBits = 48, 40
	// Every code before the main raster has one symbol and costs no bits per
	// pixel. So no change of a value moves the bit that turns on a group map,
	// and the reference decode always builds one group.
	raster := func(bits *testimage.WebPBits) *testimage.WebPBits {
		bits.Pair(0, 1).Pair(9, 200).Symbol(30).Symbol(255).Symbol(0)
		for i := range 2 * side * side {
			bits.Put(uint32(i*i/3)&1, 1)
		}
		return bits
	}
	type stream struct {
		name string
		bits *testimage.WebPBits
		// main is the first bit after the group map flag. metadata are bits of
		// the transform whose change keeps the layout.
		main     int
		metadata []int
	}
	var streams []stream
	constant := testimage.WebPLosslessHeader(side, side).Put(0, 3)
	streams = append(streams, stream{name: "constant", main: constant.Len(), bits: constant.Solid(10, 200, 30, 255)})
	palette := testimage.WebPLosslessHeader(side, side).Put(1, 1).Put(3, 2).Put(1, 8).Put(0, 1).Solid(4, 5, 6, 255).Put(0, 3)
	// The number of colors, and the green and red of the first color.
	streams = append(streams, stream{name: "palette", main: palette.Len(), bits: raster(palette), metadata: []int{headerBits + 3, headerBits + 5, headerBits + 8, headerBits + 15, headerBits + 26}})
	predictor := testimage.WebPLosslessHeader(side, side).Put(1, 1).Put(0, 2).Put(1, 3).Put(0, 1).Solid(0, 2, 0, 0).Put(0, 3)
	// The tile size and the mode.
	streams = append(streams, stream{name: "predictor", main: predictor.Len(), bits: raster(predictor), metadata: []int{headerBits + 3, headerBits + 4, headerBits + 10, headerBits + 12}})

	cases, accepted, widths, refused := 0, 0, 0, 0
	for _, s := range streams {
		if _, err := webp.Decode(bytes.NewReader(testimage.WebPLossless(s.bits))); err != nil {
			t.Fatalf("%s: the decoder refuses the unchanged stream: %v", s.name, err)
		}
		changes := append([]int{}, s.metadata...)
		for bit := 8; bit < 16; bit++ {
			changes = append(changes, bit)
		}
		first := (s.main + 7) / 8
		for bit := 8 * first; bit < 8*min(first+64, len(s.bits.Data)); bit++ {
			changes = append(changes, bit)
		}
		for _, bit := range changes {
			mutant := &testimage.WebPBits{Data: bytes.Clone(s.bits.Data)}
			mutant.Data[bit/8] ^= 1 << (bit % 8)
			cases++
			width, ok := requirePixelClaimParity(t, fmt.Sprintf("%s with bit %d changed", s.name, bit), testimage.WebPLossless(mutant))
			switch {
			case !ok:
				refused++
			case width != side:
				widths++
				accepted++
			default:
				accepted++
			}
		}
	}
	t.Logf("changed files: %d, the decoder accepts %d and refuses %d, accepted with another width: %d", cases, accepted, refused, widths)
	if cases > 2000 || accepted == 0 || widths == 0 {
		t.Fatalf("cases=%d accepted=%d other widths=%d, want at most 2,000 cases with some of each", cases, accepted, widths)
	}
}

// pixelClaimLossless reports whether a file has a VP8L chunk.
func pixelClaimLossless(t *testing.T, content []byte) bool {
	t.Helper()
	_, chunks, err := riff.NewReader(bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	for {
		id, _, _, err := chunks.Next()
		if err == io.EOF {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		if id == (riff.FourCC{'V', 'P', '8', 'L'}) {
			return true
		}
	}
}

func TestPixelClaimWebPCorpus(t *testing.T) {
	// The files come from the module version that go.mod names, so an upgrade
	// of the decoder is compared with its own test data.
	directory, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "golang.org/x/image").Output()
	if err != nil {
		t.Fatal(err)
	}
	files, lossless := 0, 0
	err = filepath.WalkDir(filepath.Join(strings.TrimSpace(string(directory)), "testdata"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || filepath.Ext(path) != ".webp" {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files++
		kind := "lossy"
		if pixelClaimLossless(t, content) {
			lossless++
			kind = "lossless"
		}
		if _, ok := requirePixelClaimParity(t, entry.Name(), content); !ok {
			t.Errorf("%s: the decoder refuses the file", entry.Name())
		}
		width, height, _ := webPClaimedSize(content)
		t.Logf("%s: %s, %d x %d, accepted by the decoder and by the check", entry.Name(), kind, width, height)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("files: %d, lossless: %d", files, lossless)
	if files < 15 || lossless < 8 {
		t.Fatalf("files=%d lossless=%d, want at least 15 and 8", files, lossless)
	}
}

func TestPixelClaimOrdinary(t *testing.T) {
	for _, tc := range []struct {
		name, media string
		content     []byte
	}{
		{"a full-page screenshot of 1280 x 20,000", "image/png", testimage.SolidPNG(1280, 20000)},
		{"a photo of 24 megapixels", "image/jpeg", testimage.SolidJPEG(6000, 4000)},
	} {
		before := bytes.Clone(tc.content)
		if media, err := ValidateArtifactMedia(tc.media, tc.content); err != nil || media != tc.media || !bytes.Equal(before, tc.content) {
			t.Fatalf("%s: media=%q err=%v, want the unchanged file accepted", tc.name, media, err)
		}
	}
}

func TestPixelClaimEvidence(t *testing.T) {
	valid, claim := testimage.PNG("pixel claim evidence"), testimage.PNGClaim(8000, 8000, 8, 0, 0)
	for name, validate := range map[string]func(string, []byte) (string, error){
		"task evidence":  ValidateVerificationEvidenceArtifact,
		"typed evidence": ValidateTypedVerificationArtifact,
	} {
		if media, err := validate("image/png", valid); err != nil || media != "image/png" {
			t.Fatalf("%s: %q %v", name, media, err)
		}
		media, err := validate("image/png", claim)
		if media != "" {
			t.Fatalf("%s: a refused image returned the type %q", name, media)
		}
		requirePixelClaimLimit(t, name, err, ArtifactImagePixels, "8000 x 8000 pixels", "25,600,000 pixels")
	}
}
