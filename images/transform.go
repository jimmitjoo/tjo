package images

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math"
)

const defaultQuality = 82

// Format is the output encoding format of a generated image variant.
type Format string

const (
	FormatOriginal Format = ""
	FormatJPEG     Format = "jpeg"
	FormatPNG      Format = "png"
	FormatWebP     Format = "webp"
)

// Fit controls how an image is sized to a variant's Width and Height.
type Fit string

const (
	// FitContain preserves aspect ratio so the result fits inside Width x Height.
	FitContain Fit = "contain"
	// FitCover scales to cover Width x Height and center-crops to exact dimensions.
	FitCover Fit = "cover"
)

// Transform resizes and/or center-crops src according to v in pure Go.
func Transform(src image.Image, v Variant) (*image.NRGBA, error) {
	if src == nil {
		return nil, errors.New("images: nil source image")
	}
	nrgba := toNRGBA(src)
	sb := nrgba.Bounds()
	srcW, srcH := sb.Dx(), sb.Dy()
	if srcW <= 0 || srcH <= 0 {
		return nil, errors.New("images: empty source image")
	}

	fit := v.Fit
	if fit == "" {
		fit = FitContain
	}

	targetW, targetH := v.Width, v.Height
	if targetW <= 0 && targetH <= 0 {
		return nrgba, nil
	}

	switch fit {
	case FitCover:
		if targetW <= 0 {
			targetW = targetH
		}
		if targetH <= 0 {
			targetH = targetW
		}
		if !v.AllowUpscale {
			if targetW > srcW && targetH > srcH {
				// Scale down the box proportionally to fit inside source without upscaling.
				scale := math.Min(float64(srcW)/float64(targetW), float64(srcH)/float64(targetH))
				targetW = max(1, int(math.Round(float64(targetW)*scale)))
				targetH = max(1, int(math.Round(float64(targetH)*scale)))
			} else if targetW > srcW {
				targetW = srcW
			} else if targetH > srcH {
				targetH = srcH
			}
		}
		// Compute the largest source crop rectangle matching targetW:targetH aspect ratio.
		srcAspect := float64(srcW) / float64(srcH)
		dstAspect := float64(targetW) / float64(targetH)
		var cropRect image.Rectangle
		if srcAspect > dstAspect {
			cropW := max(1, int(math.Round(float64(srcH)*dstAspect)))
			x0 := (srcW - cropW) / 2
			cropRect = image.Rect(x0, 0, x0+cropW, srcH)
		} else {
			cropH := max(1, int(math.Round(float64(srcW)/dstAspect)))
			y0 := (srcH - cropH) / 2
			cropRect = image.Rect(0, y0, srcW, y0+cropH)
		}
		cropped := subNRGBA(nrgba, cropRect)
		return resizeNRGBA(cropped, targetW, targetH), nil

	case FitContain:
		dstW, dstH := containDimensions(srcW, srcH, targetW, targetH, v.AllowUpscale)
		if dstW == srcW && dstH == srcH {
			return nrgba, nil
		}
		return resizeNRGBA(nrgba, dstW, dstH), nil

	default:
		return nil, fmt.Errorf("images: unknown fit mode %q", fit)
	}
}

func containDimensions(srcW, srcH, maxW, maxH int, allowUpscale bool) (int, int) {
	scaleW := math.Inf(1)
	scaleH := math.Inf(1)
	if maxW > 0 {
		scaleW = float64(maxW) / float64(srcW)
	}
	if maxH > 0 {
		scaleH = float64(maxH) / float64(srcH)
	}
	scale := math.Min(scaleW, scaleH)
	if math.IsInf(scale, 1) {
		return srcW, srcH
	}
	if !allowUpscale && scale >= 1.0 {
		return srcW, srcH
	}
	return max(1, int(math.Round(float64(srcW)*scale))), max(1, int(math.Round(float64(srcH)*scale)))
}

func toNRGBA(src image.Image) *image.NRGBA {
	b := src.Bounds()
	if n, ok := src.(*image.NRGBA); ok && b.Min.X == 0 && b.Min.Y == 0 {
		return n
	}
	dst := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
	return dst
}

func subNRGBA(src *image.NRGBA, r image.Rectangle) *image.NRGBA {
	r = r.Intersect(src.Bounds())
	dst := image.NewNRGBA(image.Rect(0, 0, r.Dx(), r.Dy()))
	draw.Draw(dst, dst.Bounds(), src, r.Min, draw.Src)
	return dst
}

// resizeNRGBA performs high-quality separable 2-pass Catmull-Rom resampling
// in premultiplied RGBA space using float32 intermediates to keep per-job
// memory low while preventing dark fringes on transparent edges.
func resizeNRGBA(src *image.NRGBA, dstW, dstH int) *image.NRGBA {
	srcW, srcH := src.Bounds().Dx(), src.Bounds().Dy()
	if srcW == dstW && srcH == dstH {
		return src
	}

	// Pass 1: horizontal (srcW x srcH -> dstW x srcH).
	tmp := make([]float32, dstW*srcH*4)
	xRatio := float64(srcW) / float64(dstW)
	xScale := math.Max(1.0, xRatio)
	xSupport := 2.0 * xScale
	weights := make([]float32, 0, int(math.Ceil(2*xSupport))+2)

	for x := 0; x < dstW; x++ {
		center := (float64(x)+0.5)*xRatio - 0.5
		left := max(0, int(math.Floor(center-xSupport)))
		right := min(srcW-1, int(math.Ceil(center+xSupport)))

		weights = weights[:0]
		var sumW float64
		for i := left; i <= right; i++ {
			w := catmullRom((float64(i) - center) / xScale)
			weights = append(weights, float32(w))
			sumW += w
		}
		invSum := float32(1.0)
		if sumW != 0 {
			invSum = float32(1.0 / sumW)
		}

		for y := 0; y < srcH; y++ {
			var r, g, b, a float32
			rowOff := y * src.Stride
			for i := left; i <= right; i++ {
				w := weights[i-left]
				off := rowOff + i*4
				pa := float32(src.Pix[off+3]) * (1.0 / 255.0)
				r += float32(src.Pix[off]) * pa * w
				g += float32(src.Pix[off+1]) * pa * w
				b += float32(src.Pix[off+2]) * pa * w
				a += float32(src.Pix[off+3]) * w
			}
			dOff := (y*dstW + x) * 4
			tmp[dOff] = r * invSum
			tmp[dOff+1] = g * invSum
			tmp[dOff+2] = b * invSum
			tmp[dOff+3] = a * invSum
		}
	}

	// Pass 2: vertical (dstW x srcH -> dstW x dstH).
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	yRatio := float64(srcH) / float64(dstH)
	yScale := math.Max(1.0, yRatio)
	ySupport := 2.0 * yScale

	for y := 0; y < dstH; y++ {
		center := (float64(y)+0.5)*yRatio - 0.5
		top := max(0, int(math.Floor(center-ySupport)))
		bottom := min(srcH-1, int(math.Ceil(center+ySupport)))

		weights = weights[:0]
		var sumW float64
		for j := top; j <= bottom; j++ {
			w := catmullRom((float64(j) - center) / yScale)
			weights = append(weights, float32(w))
			sumW += w
		}
		invSum := float32(1.0)
		if sumW != 0 {
			invSum = float32(1.0 / sumW)
		}

		for x := 0; x < dstW; x++ {
			var r, g, b, a float32
			for j := top; j <= bottom; j++ {
				w := weights[j-top]
				off := (j*dstW + x) * 4
				r += tmp[off] * w
				g += tmp[off+1] * w
				b += tmp[off+2] * w
				a += tmp[off+3] * w
			}
			a *= invSum
			dOff := y*dst.Stride + x*4
			if a <= 0.5 {
				dst.Pix[dOff] = 0
				dst.Pix[dOff+1] = 0
				dst.Pix[dOff+2] = 0
				dst.Pix[dOff+3] = 0
				continue
			}
			invPA := 255.0 / a
			dst.Pix[dOff] = clampByte(float64(r * invSum * invPA))
			dst.Pix[dOff+1] = clampByte(float64(g * invSum * invPA))
			dst.Pix[dOff+2] = clampByte(float64(b * invSum * invPA))
			dst.Pix[dOff+3] = clampByte(float64(a))
		}
	}

	return dst
}

func catmullRom(x float64) float64 {
	x = math.Abs(x)
	if x < 1 {
		return (1.5*x-2.5)*x*x + 1.0
	}
	if x < 2 {
		return ((-0.5*x+2.5)*x-4.0)*x + 2.0
	}
	return 0
}

func clampByte(v float64) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(math.Round(v))
}

func encodeImage(ctx context.Context, w io.Writer, img image.Image, format Format, quality int, webpEnc WebPEncoderFunc) error {
	if quality <= 0 || quality > 100 {
		quality = defaultQuality
	}
	switch format {
	case FormatJPEG:
		return jpeg.Encode(w, img, &jpeg.Options{Quality: quality})
	case FormatPNG:
		return png.Encode(w, img)
	case FormatWebP:
		if webpEnc == nil {
			webpEnc = EncodeWebPLossless
		}
		return webpEnc(ctx, w, img, quality)
	default:
		return fmt.Errorf("images: unsupported output format %q", format)
	}
}
