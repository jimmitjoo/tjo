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

func makeJPEGWithEXIFOrientation(t *testing.T, img image.Image, orientation uint16) []byte {
	t.Helper()
	var raw bytes.Buffer
	if err := jpeg.Encode(&raw, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	b := raw.Bytes()
	// Build a minimal valid APP1 EXIF segment (little-endian TIFF with IFD0 tag 0x0112).
	var tiff bytes.Buffer
	tiff.WriteString("Exif\x00\x00")
	tiff.WriteString("II")                                   // little-endian
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(42)) // TIFF magic
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(8))  // IFD0 offset
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(1))  // 1 IFD entry
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0x0112))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(3)) // SHORT
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(1)) // count 1
	_ = binary.Write(&tiff, binary.LittleEndian, orientation)
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0)) // padding
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(0)) // next IFD = 0

	var out bytes.Buffer
	out.Write(b[:2]) // SOI (FF D8)
	out.Write([]byte{0xFF, 0xE1})
	_ = binary.Write(&out, binary.BigEndian, uint16(tiff.Len()+2))
	out.Write(tiff.Bytes())
	out.Write(b[2:])
	return out.Bytes()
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
		images.WithWebPEncoder(images.EncodeWebPLossless),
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
	thumbBytes := fs.File("_v/products/42/shoe.png/thumb.jpg")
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
	cardBytes := fs.File("_v/products/42/shoe.png/card.webp")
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
	heroBytes := fs.File("_v/products/42/shoe.png/hero.png")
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

// Verify pure-Go VP8L WebP actually compresses (not 3-4 bytes/pixel raw) and
// decodes pixel-for-pixel via ffmpeg across edge dimensions and alpha images.
func TestPureGoWebPEncoderCompressesAndDecodesPixelForPixel(t *testing.T) {
	// 1. A blank 1200x1200 image must compress to a few KB, not 4.3 MB!
	blank := image.NewNRGBA(image.Rect(0, 0, 1200, 1200))
	for i := 0; i < len(blank.Pix); i += 4 {
		blank.Pix[i], blank.Pix[i+1], blank.Pix[i+2], blank.Pix[i+3] = 240, 245, 250, 255
	}
	var blankBuf bytes.Buffer
	if err := images.EncodeWebPLossless(context.Background(), &blankBuf, blank, 100); err != nil {
		t.Fatalf("EncodeWebPLossless(blank 1200x1200) error = %v", err)
	}
	if blankBuf.Len() > 10*1024 {
		t.Fatalf("blank 1200x1200 WebP = %d bytes, want < 10 KiB (LZ77 compression failed)", blankBuf.Len())
	}

	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed; skipping external WebP decoder check")
	}

	cases := []struct {
		name      string
		img       image.Image
		withAlpha bool
	}{
		{"1x1_opaque", mustDecodePNG(t, makeTestPNG(t, 1, 1, false)), false},
		{"3x7_alpha", mustDecodePNG(t, makeTestPNG(t, 3, 7, true)), true},
		{"37x29_opaque", mustDecodePNG(t, makeTestPNG(t, 37, 29, false)), false},
		{"37x29_alpha", mustDecodePNG(t, makeTestPNG(t, 37, 29, true)), true},
		{"1200x1200_blank", blank, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var webpBuf bytes.Buffer
			if err := images.EncodeWebPLossless(context.Background(), &webpBuf, tc.img, 100); err != nil {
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
			wantB := tc.img.Bounds()
			if decImg.Bounds().Dx() != wantB.Dx() || decImg.Bounds().Dy() != wantB.Dy() {
				t.Fatalf("decoded dims = %dx%d, want %dx%d", decImg.Bounds().Dx(), decImg.Bounds().Dy(), wantB.Dx(), wantB.Dy())
			}

			// Verify pixel-exact match (spot-check corners/stride on 1200x1200, full on smaller).
			step := 1
			if wantB.Dx() > 200 {
				step = 19
			}
			for y := 0; y < wantB.Dy(); y += step {
				for x := 0; x < wantB.Dx(); x += step {
					sr, sg, sb, sa := tc.img.At(x, y).RGBA()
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

func mustDecodePNG(t *testing.T, b []byte) image.Image {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// Portrait phone photos with EXIF Orientation=6 (90 deg CW) are rotated upright
// in both Upload dimensions and generated variants.
func TestEXIFOrientationPortraitIsRotatedUpright(t *testing.T) {
	ctx := context.Background()
	fs := memfs.New()
	pipe, err := images.New(fs, nil, images.WithVariants(
		images.Variant{Name: "card", Width: 100, Format: images.FormatPNG},
	))
	if err != nil {
		t.Fatal(err)
	}

	// Raw sensor data is landscape 80x40: left half pure red, right half pure blue.
	// With EXIF Orientation=6 (rotate 90 deg CW), upright output is 40x80 with
	// red on the TOP half and blue on the BOTTOM half.
	raw := image.NewNRGBA(image.Rect(0, 0, 80, 40))
	for y := 0; y < 40; y++ {
		for x := 0; x < 80; x++ {
			if x < 40 {
				raw.SetNRGBA(x, y, color.NRGBA{R: 255, G: 0, B: 0, A: 255})
			} else {
				raw.SetNRGBA(x, y, color.NRGBA{R: 0, G: 0, B: 255, A: 255})
			}
		}
	}
	jpgBytes := makeJPEGWithEXIFOrientation(t, raw, 6)

	up, err := pipe.Upload(ctx, "photos", "portrait.jpg", bytes.NewReader(jpgBytes))
	if err != nil {
		t.Fatal(err)
	}
	if up.Width != 40 || up.Height != 80 {
		t.Fatalf("UploadResult dims = %dx%d, want upright 40x80", up.Width, up.Height)
	}

	res, err := pipe.Process(ctx, up.OriginalKey)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Variants) != 1 || res.Variants[0].Width != 40 || res.Variants[0].Height != 80 {
		t.Fatalf("processed variant = %+v, want upright 40x80", res.Variants)
	}

	outImg, err := png.Decode(bytes.NewReader(fs.File(res.Variants[0].Key)))
	if err != nil {
		t.Fatal(err)
	}
	tr, _, tb, _ := outImg.At(20, 10).RGBA()
	br, _, bb, _ := outImg.At(20, 70).RGBA()
	if tr <= tb || bb <= br {
		t.Fatalf("image was not rotated 90 CW: top=(R=%d,B=%d) bottom=(R=%d,B=%d)", tr>>8, tb>>8, br>>8, bb>>8)
	}
}

// Variant keys never collide across shoe.jpg/shoe.png in the same folder,
// FormatOriginal always agrees between VariantKey and Process, and Result.Srcset
// reports actual generated widths.
func TestVariantKeysNoCollisionAndActualSrcsetWidths(t *testing.T) {
	ctx := context.Background()
	fs := memfs.New()
	variants := []images.Variant{
		{Name: "orig", Width: 200, Height: 100, Fit: images.FitContain, Format: images.FormatOriginal},
		{Name: "thumb", Width: 40, Format: images.FormatWebP},
	}
	pipe, err := images.New(fs, nil,
		images.WithVariants(variants...),
		images.WithWebPEncoder(images.EncodeWebPLossless),
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. shoe.jpg, shoe.png, and shoe-jpg in the same folder produce distinct
	// variant keys under "_v/", and uploading into "_v" is rejected.
	pngBytes := makeTestPNG(t, 100, 200, false) // 1:2 portrait
	upJPG, err := pipe.Upload(ctx, "products", "shoe.jpg", bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatal(err)
	}
	upPNG, err := pipe.Upload(ctx, "products", "shoe.png", bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatal(err)
	}
	upDash, err := pipe.Upload(ctx, "products", "shoe-jpg", bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatal(err)
	}
	if upJPG.VariantKeys["thumb"] == upPNG.VariantKeys["thumb"] ||
		upJPG.VariantKeys["thumb"] == upDash.VariantKeys["thumb"] {
		t.Fatalf("variant keys collided: jpg=%q png=%q dash=%q",
			upJPG.VariantKeys["thumb"], upPNG.VariantKeys["thumb"], upDash.VariantKeys["thumb"])
	}
	if _, err := pipe.Upload(ctx, "_v/products", "shoe.jpg", bytes.NewReader(pngBytes)); !errors.Is(err, images.ErrInvalidKey) {
		t.Fatalf("upload to reserved _v prefix = %v, want ErrInvalidKey", err)
	}
	for _, tc := range []struct {
		folder   string
		filename string
	}{
		{"", "_v"},
		{"", "_V"},
		{"/", "_v"},
		{"_V", "shoe.jpg"},
		{"_V/products", "shoe.jpg"},
	} {
		if _, err := pipe.Upload(ctx, tc.folder, tc.filename, bytes.NewReader(pngBytes)); !errors.Is(err, images.ErrInvalidKey) {
			t.Fatalf("Upload(%q, %q) = %v, want ErrInvalidKey", tc.folder, tc.filename, err)
		}
	}
	for _, key := range []string{"_v", "_V", "_v/products/shoe.jpg", "_V/products/shoe.jpg"} {
		if _, err := pipe.Process(ctx, key); !errors.Is(err, images.ErrInvalidKey) {
			t.Fatalf("Process(%q) = %v, want ErrInvalidKey", key, err)
		}
	}
	jm := newTestJobManager(t)
	pipeWithJobs, err := images.New(fs, jm, images.WithVariants(variants...))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"_v", "_V", "_v/products/shoe.jpg", "_V/products/shoe.jpg"} {
		if err := pipeWithJobs.Enqueue(ctx, key); !errors.Is(err, images.ErrInvalidKey) {
			t.Fatalf("Enqueue(%q) = %v, want ErrInvalidKey", key, err)
		}
	}

	resJPG, err := pipe.Process(ctx, upJPG.OriginalKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pipe.Process(ctx, upPNG.OriginalKey); err != nil {
		t.Fatal(err)
	}

	// FormatOriginal stored at exact predicted key!
	wantOrigKey := images.VariantKey("products/shoe.jpg", variants[0])
	if fs.File(wantOrigKey) == nil {
		t.Fatalf("Process did not store FormatOriginal at VariantKey %q (keys=%v)", wantOrigKey, fs.Keys())
	}

	// Result.Srcset emits the actual generated width (50w for 100x200 contained
	// in 200x100, not the configured max 200w!).
	gotSrcset := resJPG.Srcset("https://cdn.example", images.FormatJPEG)
	wantSrcset := "https://cdn.example/_v/products/shoe.jpg/orig.jpg 50w"
	if gotSrcset != wantSrcset {
		t.Fatalf("Result.Srcset = %q, want %q", gotSrcset, wantSrcset)
	}
}

// A corrupt file stored in fs fails permanently in the job worker and reports
// the error through OnProcessed instead of silently completing or retrying 3 times.
func TestCorruptStoredFileNotifiesOnProcessedWithError(t *testing.T) {
	ctx := context.Background()
	fs := memfs.New()
	jm := newTestJobManager(t)

	tmp := filepath.Join(t.TempDir(), "corrupt.png")
	// Valid PNG header bytes followed by garbage so DecodeConfig/Decode fails.
	if err := os.WriteFile(tmp, []byte("\x89PNG\r\n\x1a\nnot-really-a-png"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fs.Put(ctx, tmp, "broken"); err != nil {
		t.Fatal(err)
	}

	gotCh := make(chan images.Result, 4)
	pipe, err := images.New(fs, jm,
		images.WithVariants(images.Variant{Name: "sm", Width: 50, Format: images.FormatPNG}),
		images.WithOnProcessed(func(_ context.Context, res images.Result) {
			gotCh <- res
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := pipe.Enqueue(ctx, "broken/corrupt.png"); err != nil {
		t.Fatal(err)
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
	case res := <-gotCh:
		if res.SourceKey != "broken/corrupt.png" || !errors.Is(res.Err, images.ErrInvalidSource) {
			t.Fatalf("OnProcessed result = %+v, want ErrInvalidSource", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for OnProcessed failure notification")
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
	want := "https://cdn.example/media/_v/products/42/my%20shoe.jpg/sm.webp 400w, https://cdn.example/media/_v/products/42/my%20shoe.jpg/lg.webp 1200w"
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
		`srcset="https://cdn.example/media/_v/products/42/shoe.jpg/sm.webp 400w, https://cdn.example/media/_v/products/42/shoe.jpg/lg.webp 1200w"`,
		`src="https://cdn.example/media/_v/products/42/shoe.jpg/thumb.jpg"`,
		`srcset="https://cdn.example/media/_v/products/42/shoe.jpg/thumb.jpg 160w, https://cdn.example/media/_v/products/42/shoe.jpg/fallback_md.jpg 800w"`,
	} {
		if !strings.Contains(html, sub) {
			t.Errorf("rendered HTML missing %s:\n%s", sub, html)
		}
	}
}
