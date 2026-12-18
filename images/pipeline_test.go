package images_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"html/template"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/filesystems/memfs"
	"github.com/jimmitjoo/tjo/images"
	"github.com/jimmitjoo/tjo/jobs"
	_ "modernc.org/sqlite"
)

func makeTestPNG(t *testing.T, w, h int, withAlpha bool) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			a := uint8(255)
			if withAlpha && (x+y)%3 == 0 {
				a = 128
			}
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x * 255) / max(1, w-1)),
				G: uint8((y * 255) / max(1, h-1)),
				B: uint8(((x + y) * 127) / max(1, w+h-2)),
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

func newTestJobManager(t *testing.T) *jobs.JobManager {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	q := jobs.NewSQLQueue(db, "default", jobs.DialectSQLite)
	if err := q.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	cfg := jobs.DefaultManagerConfig()
	cfg.DefaultWorkers = 1
	cfg.MaxQueueSize = 0
	cfg.NewQueue = func(string) jobs.Queue { return q }
	return jobs.NewJobManager(cfg)
}

// Uploading an image stores the original in memfs, enqueues a background job,
// and generates every configured variant (resize, crop, JPEG, WebP) through
// the queue.
func TestUploadProducesVariantsViaQueueAndMemFS(t *testing.T) {
	ctx := context.Background()
	fs := memfs.New()
	jm := newTestJobManager(t)

	var (
		mu     sync.Mutex
		gotRes *images.Result
		doneCh = make(chan struct{}, 1)
	)

	variants := []images.Variant{
		{Name: "thumb", Width: 80, Height: 80, Fit: images.FitCover, Format: images.FormatJPEG, Quality: 80},
		{Name: "card", Width: 200, Fit: images.FitContain, Format: images.FormatWebP},
		{Name: "hero", Width: 300, Fit: images.FitContain, Format: images.FormatPNG},
	}

	pipe, err := images.New(fs, jm,
		images.WithVariants(variants...),
		images.WithOnProcessed(func(_ context.Context, res images.Result) {
			mu.Lock()
			cp := res
			gotRes = &cp
			mu.Unlock()
			select {
			case doneCh <- struct{}{}:
			default:
			}
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	// Source image is 400x200 (2:1 landscape) PNG.
	srcBytes := makeTestPNG(t, 400, 200, false)
	up, err := pipe.Upload(ctx, "products/42", "shoe.png", bytes.NewReader(srcBytes))
	if err != nil {
		t.Fatalf("Upload failed: %v", err)
	}
	if up.OriginalKey != "products/42/shoe.png" || up.Width != 400 || up.Height != 200 {
		t.Fatalf("unexpected UploadResult: %+v", up)
	}
	if fs.File("products/42/shoe.png") == nil {
		t.Fatal("original image was not stored in memfs")
	}

	if err := jm.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = jm.Shutdown(stopCtx)
	}()

	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for queued image variant job")
	}

	mu.Lock()
	res := gotRes
	mu.Unlock()
	if res == nil || len(res.Variants) != 3 {
		t.Fatalf("processed result = %+v, want 3 variants", res)
	}

	// 1. thumb: 80x80 center-cropped JPEG.
	thumbBytes := fs.File("products/42/shoe_thumb.jpg")
	if len(thumbBytes) == 0 {
		t.Fatalf("missing thumb variant in memfs (keys=%v)", fs.Keys())
	}
	thumbImg, err := jpeg.Decode(bytes.NewReader(thumbBytes))
	if err != nil {
		t.Fatalf("thumb is not valid JPEG: %v", err)
	}
	if thumbImg.Bounds().Dx() != 80 || thumbImg.Bounds().Dy() != 80 {
		t.Fatalf("thumb dims = %dx%d, want 80x80", thumbImg.Bounds().Dx(), thumbImg.Bounds().Dy())
	}

	// 2. card: 200x100 aspect-preserved WebP (valid RIFF/WEBP/VP8L container).
	cardBytes := fs.File("products/42/shoe_card.webp")
	if len(cardBytes) < 25 {
		t.Fatalf("missing or tiny WebP variant (%d bytes)", len(cardBytes))
	}
	if string(cardBytes[0:4]) != "RIFF" || string(cardBytes[8:12]) != "WEBP" || string(cardBytes[12:16]) != "VP8L" {
		t.Fatalf("card variant lacks RIFF/WEBP/VP8L header: %x", cardBytes[:16])
	}
	if cardBytes[20] != 0x2f {
		t.Fatalf("VP8L signature byte = 0x%x, want 0x2f", cardBytes[20])
	}
	packed := binary.LittleEndian.Uint32(cardBytes[21:25])
	webpW := int(packed&0x3fff) + 1
	webpH := int((packed>>14)&0x3fff) + 1
	if webpW != 200 || webpH != 100 {
		t.Fatalf("WebP dims = %dx%d, want 200x100", webpW, webpH)
	}

	// 3. hero: 300x150 aspect-preserved PNG.
	heroBytes := fs.File("products/42/shoe_hero.png")
	if len(heroBytes) == 0 {
		t.Fatal("missing hero PNG variant")
	}
	heroImg, err := png.Decode(bytes.NewReader(heroBytes))
	if err != nil {
		t.Fatalf("hero is not valid PNG: %v", err)
	}
	if heroImg.Bounds().Dx() != 300 || heroImg.Bounds().Dy() != 150 {
		t.Fatalf("hero dims = %dx%d, want 300x150", heroImg.Bounds().Dx(), heroImg.Bounds().Dy())
	}
}

// Verify pure-Go VP8L WebP output decodes cleanly pixel-for-pixel via ffmpeg
// when available (both opaque and alpha-channel images).
func TestPureGoWebPEncoderDecodesPixelForPixelWithFFmpeg(t *testing.T) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed; skipping external WebP decoder check")
	}

	for _, tc := range []struct {
		name      string
		withAlpha bool
	}{
		{"opaque", false},
		{"alpha", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srcPNG := makeTestPNG(t, 37, 29, tc.withAlpha)
			srcImg, err := png.Decode(bytes.NewReader(srcPNG))
			if err != nil {
				t.Fatal(err)
			}

			var webpBuf bytes.Buffer
			if err := images.EncodeWebPLossless(context.Background(), &webpBuf, srcImg, 100); err != nil {
				t.Fatalf("EncodeWebPLossless error = %v", err)
			}

			tmp := t.TempDir()
			webpPath := filepath.Join(tmp, "out.webp")
			pngPath := filepath.Join(tmp, "decoded.png")
			if err := os.WriteFile(webpPath, webpBuf.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}

			cmd := exec.Command(ffmpegPath, "-v", "error", "-y", "-i", webpPath, pngPath)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("ffmpeg rejected pure-Go WebP: %v\n%s", err, out)
			}

			decBytes, err := os.ReadFile(pngPath)
			if err != nil {
				t.Fatal(err)
			}
			decImg, err := png.Decode(bytes.NewReader(decBytes))
			if err != nil {
				t.Fatal(err)
			}
			if decImg.Bounds().Dx() != 37 || decImg.Bounds().Dy() != 29 {
				t.Fatalf("decoded dims = %dx%d, want 37x29", decImg.Bounds().Dx(), decImg.Bounds().Dy())
			}

			// Verify every pixel matches the original losslessly!
			for y := 0; y < 29; y++ {
				for x := 0; x < 37; x++ {
					sr, sg, sb, sa := srcImg.At(x, y).RGBA()
					dr, dg, db, da := decImg.At(x, y).RGBA()
					if sr != dr || sg != dg || sb != db || sa != da {
						t.Fatalf("pixel (%d,%d) mismatch: got (%d,%d,%d,%d), want (%d,%d,%d,%d)",
							x, y, dr>>8, dg>>8, db>>8, da>>8, sr>>8, sg>>8, sb>>8, sa>>8)
					}
				}
			}
		})
	}
}

// Validation guards against path traversal, non-images, oversized files, and
// decompression bombs (pixel limits).
func TestUploadValidationAndSecurityGuards(t *testing.T) {
	ctx := context.Background()
	fs := memfs.New()
	pipe, err := images.New(fs, nil,
		images.WithMaxSourceBytes(1024),
		images.WithMaxSourcePixels(100*100),
		images.WithVariants(images.Variant{Name: "sm", Width: 50, Format: images.FormatWebP}),
	)
	if err != nil {
		t.Fatal(err)
	}

	tiny := makeTestPNG(t, 10, 10, false)

	// Path traversal in folder or filename is refused.
	if _, err := pipe.Upload(ctx, "../escape", "a.png", bytes.NewReader(tiny)); !errors.Is(err, images.ErrInvalidKey) {
		t.Errorf("traversal folder = %v, want ErrInvalidKey", err)
	}
	if _, err := pipe.Upload(ctx, "ok", "../a.png", bytes.NewReader(tiny)); !errors.Is(err, images.ErrInvalidKey) {
		t.Errorf("traversal filename = %v, want ErrInvalidKey", err)
	}

	// Non-image payload is refused.
	if _, err := pipe.Upload(ctx, "ok", "evil.png", strings.NewReader("<script>alert(1)</script>")); !errors.Is(err, images.ErrInvalidSource) {
		t.Errorf("non-image upload = %v, want ErrInvalidSource", err)
	}

	// Oversized byte stream is refused.
	if _, err := pipe.Upload(ctx, "ok", "big.png", bytes.NewReader(make([]byte, 2048))); !errors.Is(err, images.ErrInvalidSource) {
		t.Errorf("oversized bytes = %v, want ErrInvalidSource", err)
	}

	// Image exceeding pixel limit (decompression bomb) is refused before decoding.
	bigPixels := makeTestPNG(t, 200, 200, false)
	pipeBigBytes, _ := images.New(fs, nil, images.WithMaxSourcePixels(100*100))
	if _, err := pipeBigBytes.Upload(ctx, "ok", "bomb.png", bytes.NewReader(bigPixels)); !errors.Is(err, images.ErrInvalidSource) {
		t.Errorf("pixel bomb = %v, want ErrInvalidSource", err)
	}

	// Duplicate or unsafe variant names are rejected by New.
	if _, err := images.New(fs, nil, images.WithVariants(
		images.Variant{Name: "bad/name", Width: 100},
	)); !errors.Is(err, images.ErrInvalidVariant) {
		t.Errorf("unsafe variant name = %v, want ErrInvalidVariant", err)
	}
}

// Template helpers produce sorted srcset strings and per-format <picture> markup.
func TestSrcsetAndTemplateFuncs(t *testing.T) {
	variants := []images.Variant{
		{Name: "lg", Width: 1200, Format: images.FormatWebP},
		{Name: "sm", Width: 400, Format: images.FormatWebP},
		{Name: "fallback_md", Width: 800, Format: images.FormatJPEG},
		{Name: "thumb", Width: 160, Height: 160, Fit: images.FitCover, Format: images.FormatJPEG},
	}

	got := images.Srcset("https://cdn.example/media", "products/42/my shoe.jpg", variants[:2]...)
	want := "https://cdn.example/media/products/42/my%20shoe_sm.webp 400w, https://cdn.example/media/products/42/my%20shoe_lg.webp 1200w"
	if got != want {
		t.Fatalf("Srcset = %q, want %q", got, want)
	}

	tmpl, err := template.New("card").Funcs(images.TemplateFuncs("https://cdn.example/media", variants...)).Parse(
		`<picture><source type="image/webp" srcset="{{imgSrcset .Key "webp"}}"><img src="{{imgURL .Key "thumb"}}" srcset="{{imgSrcset .Key "jpeg"}}"></picture>`)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := tmpl.Execute(&out, struct{ Key string }{Key: "products/42/shoe.jpg"}); err != nil {
		t.Fatal(err)
	}
	html := out.String()
	for _, sub := range []string{
		`srcset="https://cdn.example/media/products/42/shoe_sm.webp 400w, https://cdn.example/media/products/42/shoe_lg.webp 1200w"`,
		`src="https://cdn.example/media/products/42/shoe_thumb.jpg"`,
		`srcset="https://cdn.example/media/products/42/shoe_thumb.jpg 160w, https://cdn.example/media/products/42/shoe_fallback_md.jpg 800w"`,
	} {
		if !strings.Contains(html, sub) {
			t.Errorf("rendered HTML missing %s:\n%s", sub, html)
		}
	}
}
