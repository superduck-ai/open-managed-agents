package attachment

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math"
	"net/http"
)

const (
	requestMinShrinkFactor = 1.1
	requestByteHeadroom    = 0.95
)

var jpegQualityLadder = []int{85, 75, 60}

type ImageMetadata struct {
	MediaType   string
	Width       int
	Height      int
	Orientation int
	Animated    bool
}

type NormalizedImage struct {
	Ref  ImageRef
	Data []byte
}

func SupportedMediaType(mediaType string) bool {
	return mediaType == "image/png" || mediaType == "image/jpeg" || mediaType == "image/gif" || mediaType == "image/webp"
}

func DetectMetadata(data []byte) (ImageMetadata, bool) {
	if len(data) == 0 {
		return ImageMetadata{}, false
	}
	mediaType := http.DetectContentType(data)
	if !SupportedMediaType(mediaType) {
		return ImageMetadata{}, false
	}
	meta := ImageMetadata{MediaType: mediaType, Orientation: 1}
	switch mediaType {
	case "image/webp":
		w, h, animated := decodeWebPHeader(data)
		meta.Width, meta.Height, meta.Animated = w, h, animated
		return meta, true
	case "image/jpeg":
		meta.Orientation = parseJPEGEXIFOrientation(data)
	case "image/gif":
		if decoded, err := gif.DecodeAll(bytes.NewReader(data)); err == nil {
			meta.Animated = len(decoded.Image) > 1
			meta.Width = decoded.Config.Width
			meta.Height = decoded.Config.Height
			if meta.Width > 0 && meta.Height > 0 {
				return meta, true
			}
		}
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return meta, true
	}
	meta.Width = cfg.Width
	meta.Height = cfg.Height
	return meta, true
}

func decodeWebPHeader(data []byte) (int, int, bool) {
	if len(data) < 30 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return 0, 0, false
	}
	switch string(data[12:16]) {
	case "VP8X":
		flags := data[20]
		animated := (flags & 0x02) != 0
		width := 1 + (int(data[24]) | (int(data[25]) << 8) | (int(data[26]) << 16))
		height := 1 + (int(data[27]) | (int(data[28]) << 8) | (int(data[29]) << 16))
		return width, height, animated
	case "VP8 ":
		if data[23] != 0x9d || data[24] != 0x01 || data[25] != 0x2a {
			return 0, 0, false
		}
		width := int(binary.LittleEndian.Uint16(data[26:28]) & 0x3fff)
		height := int(binary.LittleEndian.Uint16(data[28:30]) & 0x3fff)
		return width, height, false
	case "VP8L":
		if len(data) < 25 || data[20] != 0x2f {
			return 0, 0, false
		}
		bits := binary.LittleEndian.Uint32(data[21:25])
		width := int(bits&0x3fff) + 1
		height := int((bits>>14)&0x3fff) + 1
		return width, height, false
	default:
		return 0, 0, false
	}
}

func TargetDimensions(width, height int, policy NormalizationPolicy) (int, int) {
	policy = policy.WithDefaults()
	if width <= 0 || height <= 0 {
		return width, height
	}
	w, h := width, height
	pixels := int64(w) * int64(h)
	if pixels > policy.MaxPixels {
		scale := math.Sqrt(float64(policy.MaxPixels) / float64(pixels))
		w = max(1, int(math.Floor(float64(w)*scale)))
		h = max(1, int(math.Floor(float64(h)*scale)))
	}
	longEdge := max(w, h)
	if longEdge > policy.MaxDimension {
		scale := float64(policy.MaxDimension) / float64(longEdge)
		w = max(1, int(math.Floor(float64(w)*scale)))
		h = max(1, int(math.Floor(float64(h)*scale)))
	}
	return w, h
}

func CanPassThrough(meta ImageMetadata, sizeBytes int64, policy NormalizationPolicy) bool {
	policy = policy.WithDefaults()
	if meta.MediaType == "image/gif" || meta.Animated || meta.Orientation != 1 {
		return false
	}
	if meta.Width <= 0 || meta.Height <= 0 {
		return false
	}
	return sizeBytes <= policy.MaxBytes &&
		int64(meta.Width)*int64(meta.Height) <= policy.MaxPixels &&
		max(meta.Width, meta.Height) <= policy.MaxDimension
}

func NormalizeImage(data []byte, expectedMediaType string, limits Limits, policy NormalizationPolicy) (NormalizedImage, error) {
	limits = limits.WithDefaults()
	policy = policy.WithDefaults()
	meta, err := validateAdmission(data, expectedMediaType, limits)
	if err != nil {
		return NormalizedImage{}, err
	}
	if CanPassThrough(meta, int64(len(data)), policy) {
		return buildNormalizedImage(data, meta.MediaType, meta.Width, meta.Height, meta.Width, meta.Height), nil
	}
	if meta.MediaType == "image/webp" {
		if int64(len(data)) > policy.MaxBytes || int64(meta.Width)*int64(meta.Height) > policy.MaxPixels || max(meta.Width, meta.Height) > policy.MaxDimension {
			return NormalizedImage{}, tooLargeError("webp image exceeds normalized size or resolution limit")
		}
		return buildNormalizedImage(data, meta.MediaType, meta.Width, meta.Height, meta.Width, meta.Height), nil
	}
	decoded, err := decodeToNRGBA(data, meta)
	if err != nil {
		return NormalizedImage{}, invalidImageError("failed to decode image", err)
	}
	origW, origH := decoded.Bounds().Dx(), decoded.Bounds().Dy()
	targetW, targetH := TargetDimensions(origW, origH, policy)
	hasAlpha := hasMeaningfulAlpha(decoded)
	encoded, encodedType, outW, outH, err := encodeWithinPolicy(decoded, targetW, targetH, hasAlpha, policy.MaxBytes)
	if err != nil {
		return NormalizedImage{}, err
	}
	return buildNormalizedImage(encoded, encodedType, outW, outH, origW, origH), nil
}

func validateAdmission(data []byte, expectedMediaType string, limits Limits) (ImageMetadata, error) {
	if len(data) == 0 {
		return ImageMetadata{}, invalidImageError("image is empty", nil)
	}
	if int64(len(data)) > limits.MaxImageBytes {
		return ImageMetadata{}, tooLargeError(fmt.Sprintf("image exceeds %d-byte admission limit", limits.MaxImageBytes))
	}
	meta, ok := DetectMetadata(data)
	if !ok {
		return ImageMetadata{}, unsupportedMediaTypeError(http.DetectContentType(data))
	}
	if expectedMediaType != "" && expectedMediaType != meta.MediaType {
		return ImageMetadata{}, invalidImageError("image media type does not match content", nil)
	}
	if meta.Width <= 0 || meta.Height <= 0 {
		return ImageMetadata{}, invalidImageError("image dimensions could not be determined", nil)
	}
	if int64(meta.Width)*int64(meta.Height) > limits.MaxImagePixels {
		return ImageMetadata{}, tooLargeError("image pixel count exceeds admission limit")
	}
	if max(meta.Width, meta.Height) > limits.MaxImageDimension {
		return ImageMetadata{}, tooLargeError("image dimension exceeds admission limit")
	}
	return meta, nil
}

func buildNormalizedImage(data []byte, mediaType string, width, height, origW, origH int) NormalizedImage {
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	ref := ImageRef{
		AttachmentID: AttachmentIDForDigest(digest),
		SHA256:       digest,
		MediaType:    mediaType,
		Bytes:        int64(len(data)),
		Width:        width,
		Height:       height,
	}
	if origW > 0 && origH > 0 && (origW != width || origH != height) {
		ref.OriginalDimensions = &ImageDimensions{Width: origW, Height: origH}
	}
	return NormalizedImage{Ref: ref, Data: data}
}

func decodeToNRGBA(data []byte, meta ImageMetadata) (*image.NRGBA, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	b := img.Bounds()
	nrgba := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(nrgba, nrgba.Bounds(), img, b.Min, draw.Src)
	if meta.MediaType == "image/jpeg" && meta.Orientation > 1 {
		nrgba = applyOrientation(nrgba, meta.Orientation)
	}
	return nrgba, nil
}

func hasMeaningfulAlpha(img *image.NRGBA) bool {
	for i := 3; i < len(img.Pix); i += 4 {
		if img.Pix[i] < 0xff {
			return true
		}
	}
	return false
}

func encodeWithinPolicy(src *image.NRGBA, targetW, targetH int, hasAlpha bool, maxBytes int64) ([]byte, string, int, int, error) {
	curW, curH := targetW, targetH
	for {
		scaled := src
		if curW != src.Bounds().Dx() || curH != src.Bounds().Dy() {
			scaled = downscaleNRGBA(src, curW, curH)
		}
		data, mediaType, err := encodeCandidate(scaled, hasAlpha, maxBytes)
		if err != nil {
			return nil, "", 0, 0, err
		}
		if int64(len(data)) <= maxBytes {
			return data, mediaType, curW, curH, nil
		}
		longEdge := max(curW, curH)
		if longEdge <= 1 {
			if hasAlpha {
				flattened := flattenOnWhite(scaled)
				jpegData, err := encodeJPEGLadder(flattened, maxBytes)
				if err == nil && int64(len(jpegData)) <= maxBytes {
					return jpegData, "image/jpeg", curW, curH, nil
				}
			}
			return nil, "", 0, 0, tooLargeError("image still exceeds normalized byte limit after downscaling")
		}
		nextW, nextH := shrinkDimensions(src.Bounds().Dx(), src.Bounds().Dy(), longEdge, int64(len(data)), maxBytes)
		curW, curH = nextW, nextH
	}
}

func encodeCandidate(img *image.NRGBA, hasAlpha bool, maxBytes int64) ([]byte, string, error) {
	if !hasAlpha {
		data, err := encodeJPEGLadder(img, maxBytes)
		return data, "image/jpeg", err
	}
	var buf bytes.Buffer
	encoder := png.Encoder{CompressionLevel: png.BestCompression}
	if err := encoder.Encode(&buf, img); err != nil {
		return nil, "", invalidImageError("failed to encode png", err)
	}
	return buf.Bytes(), "image/png", nil
}

func encodeJPEGLadder(img image.Image, maxBytes int64) ([]byte, error) {
	var smallest []byte
	for _, quality := range jpegQualityLadder {
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
			return nil, invalidImageError("failed to encode jpeg", err)
		}
		out := buf.Bytes()
		if int64(len(out)) <= maxBytes {
			return out, nil
		}
		if smallest == nil || len(out) < len(smallest) {
			smallest = out
		}
	}
	return smallest, nil
}

func shrinkDimensions(origW, origH, curLongEdge int, actualBytes, maxBytes int64) (int, int) {
	ratio := float64(actualBytes) / (requestByteHeadroom * float64(maxBytes))
	divisor := max(requestMinShrinkFactor, math.Sqrt(ratio))
	nextLong := max(1, min(curLongEdge-1, int(math.Floor(float64(curLongEdge)/divisor))))
	if origW >= origH {
		nextH := max(1, int(math.Round(float64(origH)*float64(nextLong)/float64(origW))))
		return nextLong, nextH
	}
	nextW := max(1, int(math.Round(float64(origW)*float64(nextLong)/float64(origH))))
	return nextW, nextLong
}

func flattenOnWhite(src *image.NRGBA) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Over)
	return dst
}

func downscaleNRGBA(src *image.NRGBA, dstW, dstH int) *image.NRGBA {
	srcW := src.Bounds().Dx()
	srcH := src.Bounds().Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	scaleX := float64(srcW) / float64(dstW)
	scaleY := float64(srcH) / float64(dstH)
	for dy := range dstH {
		y0 := int(math.Floor(float64(dy) * scaleY))
		y1 := min(srcH, max(y0+1, int(math.Ceil(float64(dy+1)*scaleY))))
		for dx := range dstW {
			x0 := int(math.Floor(float64(dx) * scaleX))
			x1 := min(srcW, max(x0+1, int(math.Ceil(float64(dx+1)*scaleX))))
			var rSum, gSum, bSum, aSum uint64
			var count uint64
			for sy := y0; sy < y1; sy++ {
				rowOff := sy * src.Stride
				for sx := x0; sx < x1; sx++ {
					off := rowOff + sx*4
					rSum += uint64(src.Pix[off])
					gSum += uint64(src.Pix[off+1])
					bSum += uint64(src.Pix[off+2])
					aSum += uint64(src.Pix[off+3])
					count++
				}
			}
			dstOff := dy*dst.Stride + dx*4
			dst.Pix[dstOff] = uint8(rSum / count)
			dst.Pix[dstOff+1] = uint8(gSum / count)
			dst.Pix[dstOff+2] = uint8(bSum / count)
			dst.Pix[dstOff+3] = uint8(aSum / count)
		}
	}
	return dst
}
