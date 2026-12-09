package attachment

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"testing"
)

func makePNG(t *testing.T, width, height int, withAlpha bool) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			a := uint8(255)
			if withAlpha && (x+y)%3 == 0 {
				a = 128
			}
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x*7 + y*3) & 0xff),
				G: uint8((x*5 + y*11) & 0xff),
				B: uint8((x*13 + y*2) & 0xff),
				A: a,
			})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeJPEGWithOrientation(t *testing.T, width, height, orientation int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x & 0xff), G: uint8(y & 0xff), B: 64, A: 255})
		}
	}
	var raw bytes.Buffer
	if err := jpeg.Encode(&raw, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	b := raw.Bytes()
	if orientation <= 1 {
		return b
	}
	tiff := make([]byte, 26)
	copy(tiff[0:2], "MM")
	binary.BigEndian.PutUint16(tiff[2:4], 42)
	binary.BigEndian.PutUint32(tiff[4:8], 8)
	binary.BigEndian.PutUint16(tiff[8:10], 1)
	binary.BigEndian.PutUint16(tiff[10:12], 0x0112)
	binary.BigEndian.PutUint16(tiff[12:14], 3)
	binary.BigEndian.PutUint32(tiff[14:18], 1)
	binary.BigEndian.PutUint16(tiff[18:20], uint16(orientation))
	exifPayload := append([]byte("Exif\x00\x00"), tiff...)
	segLen := uint16(len(exifPayload) + 2)
	var out bytes.Buffer
	out.Write(b[:2])
	out.Write([]byte{0xff, 0xe1, byte(segLen >> 8), byte(segLen)})
	out.Write(exifPayload)
	out.Write(b[2:])
	return out.Bytes()
}

func makeGIF(t *testing.T, width, height int) []byte {
	t.Helper()
	palette := color.Palette{color.Black, color.White}
	frame := image.NewPaletted(image.Rect(0, 0, width, height), palette)
	frame.SetColorIndex(0, 0, 1)
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &gif.GIF{Image: []*image.Paletted{frame}, Delay: []int{0}}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeWebPVP8X(width, height int, animated bool) []byte {
	buf := make([]byte, 30)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], 22)
	copy(buf[8:12], "WEBP")
	copy(buf[12:16], "VP8X")
	binary.LittleEndian.PutUint32(buf[16:20], 10)
	if animated {
		buf[20] = 0x02
	}
	w := uint32(width - 1)
	h := uint32(height - 1)
	buf[24] = byte(w)
	buf[25] = byte(w >> 8)
	buf[26] = byte(w >> 16)
	buf[27] = byte(h)
	buf[28] = byte(h >> 8)
	buf[29] = byte(h >> 16)
	return buf
}

func TestNormalizeImagePassThroughAndDownscaleAndAlphaAndEXIF(t *testing.T) {
	smallPNG := makePNG(t, 120, 80, false)
	passed, err := NormalizeImage(smallPNG, "image/png", Limits{}, NormalizationPolicy{})
	if err != nil {
		t.Fatalf("small PNG pass-through err = %v", err)
	}
	if !bytes.Equal(passed.Data, smallPNG) || passed.Ref.MediaType != "image/png" || passed.Ref.OriginalDimensions != nil {
		t.Fatalf("expected byte-identical pass-through: %+v", passed.Ref)
	}

	largeOpaque := makePNG(t, 2400, 1800, false)
	scaled, err := NormalizeImage(largeOpaque, "image/png", Limits{}, NormalizationPolicy{
		MaxPixels:    512 * 512,
		MaxDimension: 1024,
		MaxBytes:     256 << 10,
	})
	if err != nil {
		t.Fatalf("large opaque downscale err = %v", err)
	}
	if scaled.Ref.MediaType != "image/jpeg" {
		t.Fatalf("large opaque media type = %q, want image/jpeg", scaled.Ref.MediaType)
	}
	if int64(scaled.Ref.Width)*int64(scaled.Ref.Height) > 512*512 || scaled.Ref.Bytes > 256<<10 {
		t.Fatalf("scaled exceeds policy: %+v", scaled.Ref)
	}
	if scaled.Ref.OriginalDimensions == nil || scaled.Ref.OriginalDimensions.Width != 2400 || scaled.Ref.OriginalDimensions.Height != 1800 {
		t.Fatalf("unexpected OriginalDimensions: %+v", scaled.Ref.OriginalDimensions)
	}

	largeAlpha := makePNG(t, 600, 400, true)
	alphaOut, err := NormalizeImage(largeAlpha, "image/png", Limits{}, NormalizationPolicy{
		MaxPixels:    200 * 200,
		MaxDimension: 512,
		MaxBytes:     1 << 20,
	})
	if err != nil {
		t.Fatalf("alpha downscale err = %v", err)
	}
	if alphaOut.Ref.MediaType != "image/png" || int64(alphaOut.Ref.Width)*int64(alphaOut.Ref.Height) > 200*200 {
		t.Fatalf("alpha normalization unexpected: %+v", alphaOut.Ref)
	}

	rotatedJPEG := makeJPEGWithOrientation(t, 120, 60, 6)
	rotOut, err := NormalizeImage(rotatedJPEG, "image/jpeg", Limits{}, NormalizationPolicy{})
	if err != nil {
		t.Fatalf("EXIF orientation normalize err = %v", err)
	}
	if rotOut.Ref.Width != 60 || rotOut.Ref.Height != 120 {
		t.Fatalf("EXIF orientation 6 dimensions = %dx%d, want 60x120", rotOut.Ref.Width, rotOut.Ref.Height)
	}
	if parseJPEGEXIFOrientation(rotOut.Data) != 1 {
		t.Fatal("expected normalized JPEG to strip EXIF orientation")
	}

	gifBytes := makeGIF(t, 64, 48)
	gifOut, err := NormalizeImage(gifBytes, "image/gif", Limits{}, NormalizationPolicy{})
	if err != nil {
		t.Fatalf("GIF normalize err = %v", err)
	}
	if gifOut.Ref.MediaType == "image/gif" || gifOut.Ref.Width != 64 || gifOut.Ref.Height != 48 {
		t.Fatalf("unexpected GIF normalized output: %+v", gifOut.Ref)
	}

	tightBytes := makePNG(t, 800, 600, false)
	tightOut, err := NormalizeImage(tightBytes, "image/png", Limits{}, NormalizationPolicy{
		MaxPixels:    800 * 600,
		MaxDimension: 800,
		MaxBytes:     6000,
	})
	if err != nil {
		t.Fatalf("tight byte cap normalize err = %v", err)
	}
	if tightOut.Ref.Bytes > 6000 {
		t.Fatalf("tight byte cap exceeded: %d > 6000", tightOut.Ref.Bytes)
	}
}

func TestTargetDimensionsAndAdmissionRejections(t *testing.T) {
	w, h := TargetDimensions(100, 10000, NormalizationPolicy{MaxPixels: 2048 * 2048, MaxDimension: 8192})
	if h > 8192 || w < 1 {
		t.Fatalf("TargetDimensions long-edge cap failed: %dx%d", w, h)
	}

	webpSmall := makeWebPVP8X(1920, 1080, false)
	out, err := NormalizeImage(webpSmall, "image/webp", Limits{}, NormalizationPolicy{})
	if err != nil || out.Ref.Width != 1920 || out.Ref.Height != 1080 {
		t.Fatalf("WebP pass-through = (%+v, %v)", out.Ref, err)
	}

	webpHuge := makeWebPVP8X(4000, 4000, false)
	if _, err := NormalizeImage(webpHuge, "image/webp", Limits{}, NormalizationPolicy{MaxPixels: 2048 * 2048}); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("oversized WebP err = %v, want ErrImageTooLarge", err)
	}

	if _, err := NormalizeImage([]byte("plain text"), "", Limits{}, NormalizationPolicy{}); !errors.Is(err, ErrUnsupportedMediaType) {
		t.Fatalf("unsupported media err = %v, want ErrUnsupportedMediaType", err)
	}
	if _, err := NormalizeImage(makePNG(t, 16, 16, false), "image/jpeg", Limits{}, NormalizationPolicy{}); !errors.Is(err, ErrInvalidImage) {
		t.Fatalf("mismatched media type err = %v, want ErrInvalidImage", err)
	}
	if _, err := NormalizeImage(makePNG(t, 64, 64, false), "image/png", Limits{MaxImageBytes: 10}, NormalizationPolicy{}); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("oversized bytes err = %v, want ErrImageTooLarge", err)
	}
	if _, err := NormalizeImage(makePNG(t, 64, 64, false), "image/png", Limits{MaxImagePixels: 100}, NormalizationPolicy{}); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("oversized pixels err = %v, want ErrImageTooLarge", err)
	}
}
