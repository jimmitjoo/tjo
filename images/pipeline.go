// Package images is an opt-in image processing pipeline that generates resized,
// cropped, and WebP/JPEG/PNG variants asynchronously via jobs.JobManager and
// stores them through filesystems.FS, with template helpers for responsive
// srcset markup.
package images

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jimmitjoo/tjo/filesystems"
	"github.com/jimmitjoo/tjo/jobs"
)

const (
	defaultQueueName       = "default"
	defaultMaxSourceBytes  = 20 << 20   // 20 MiB
	defaultMaxSourcePixels = 25_000_000 // 25 MP decompression bomb and memory guard
	processJobType         = "images.process"
	variantKeyPrefix       = "_v"
)

var (
	// ErrInvalidVariant is returned when a variant name or configuration is invalid.
	ErrInvalidVariant = errors.New("images: invalid variant configuration")

	// ErrInvalidSource is returned when an upload is empty, too large, exceeds
	// pixel limits, or cannot be decoded as a supported image format.
	ErrInvalidSource = errors.New("images: invalid source image")

	// ErrInvalidKey is returned when a storage key or folder contains path traversal.
	ErrInvalidKey = errors.New("images: invalid storage key")
)

// Variant defines one derived image to produce for every uploaded image.
type Variant struct {
	Name         string // e.g. "thumb", "card", "hero" (must match [a-zA-Z0-9_-]+)
	Width        int    // target width in pixels (0 = proportional to Height)
	Height       int    // target height in pixels (0 = proportional to Width)
	Fit          Fit    // FitContain (default) or FitCover (center crop)
	Format       Format // FormatWebP, FormatJPEG, FormatPNG, or FormatOriginal
	Quality      int    // 1-100 (default 82 for JPEG and lossy WebP)
	AllowUpscale bool   // false by default
}

// UploadResult is returned synchronously by Upload before the background job runs.
type UploadResult struct {
	OriginalKey string
	Width       int
	Height      int
	Format      Format
	VariantKeys map[string]string // variant name -> deterministic storage key
}

// StoredVariant describes one generated variant stored in filesystems.FS.
type StoredVariant struct {
	Name   string
	Key    string
	Width  int
	Height int
	Format Format
	Bytes  int64
}

// Result is produced when Process finishes generating variants for a source key
// (or when a queued job fails permanently on a corrupt upload, with Err set).
type Result struct {
	SourceKey string
	Variants  []StoredVariant
	Err       error
}

// Pipeline coordinates image uploads, queued variant generation, and storage.
type Pipeline struct {
	fs              filesystems.FS
	jobs            *jobs.JobManager
	queueName       string
	variants        []Variant
	maxSourceBytes  int64
	maxSourcePixels int
	webpEncoder     WebPEncoderFunc
	onProcessed     func(ctx context.Context, res Result)
}

// Option configures New.
type Option func(*Pipeline) error

// WithVariants sets the variants produced for each processed image.
func WithVariants(variants ...Variant) Option {
	return func(p *Pipeline) error {
		seen := make(map[string]bool, len(variants))
		out := make([]Variant, 0, len(variants))
		for _, v := range variants {
			if err := validateVariant(v); err != nil {
				return err
			}
			if seen[v.Name] {
				return fmt.Errorf("%w: duplicate variant name %q", ErrInvalidVariant, v.Name)
			}
			seen[v.Name] = true
			out = append(out, v)
		}
		p.variants = out
		return nil
	}
}

// WithQueue sets the job queue name used for image processing jobs (default "default").
func WithQueue(name string) Option {
	return func(p *Pipeline) error {
		if name != "" {
			p.queueName = name
		}
		return nil
	}
}

// WithMaxSourceBytes overrides the maximum upload size in bytes (default 20 MiB).
func WithMaxSourceBytes(n int64) Option {
	return func(p *Pipeline) error {
		if n <= 0 {
			return errors.New("images: MaxSourceBytes must be positive")
		}
		p.maxSourceBytes = n
		return nil
	}
}

// WithMaxSourcePixels overrides the maximum decoded pixel count (width*height)
// allowed before full decoding (default 50,000,000) to guard against image bombs.
func WithMaxSourcePixels(n int) Option {
	return func(p *Pipeline) error {
		if n <= 0 {
			return errors.New("images: MaxSourcePixels must be positive")
		}
		p.maxSourcePixels = n
		return nil
	}
}

// WithWebPEncoder overrides the WebP encoder (default EncodeWebPLossless).
// Pass CWebPEncoder("") to use an installed cwebp binary for lossy WebP.
func WithWebPEncoder(fn WebPEncoderFunc) Option {
	return func(p *Pipeline) error {
		if fn != nil {
			p.webpEncoder = fn
		}
		return nil
	}
}

// WithOnProcessed registers an optional callback invoked after a job finishes
// storing all variants for a source image.
func WithOnProcessed(fn func(ctx context.Context, res Result)) Option {
	return func(p *Pipeline) error {
		p.onProcessed = fn
		return nil
	}
}

// New creates an image Pipeline backed by fs and jm, and registers the
// background processing job handler on jm. jm may be nil if only synchronous
// Process calls are needed.
func New(fs filesystems.FS, jm *jobs.JobManager, opts ...Option) (*Pipeline, error) {
	if fs == nil {
		return nil, errors.New("images: Pipeline requires a non-nil filesystems.FS")
	}
	defaultWebP, webpName := defaultWebPEncoderNamed()
	p := &Pipeline{
		fs:              fs,
		jobs:            jm,
		queueName:       defaultQueueName,
		maxSourceBytes:  defaultMaxSourceBytes,
		maxSourcePixels: defaultMaxSourcePixels,
		webpEncoder:     defaultWebP,
	}
	customWebP := false
	for _, opt := range opts {
		if opt != nil {
			before := p.webpEncoder
			if err := opt(p); err != nil {
				return nil, err
			}
			if fmt.Sprintf("%p", p.webpEncoder) != fmt.Sprintf("%p", before) {
				customWebP = true
			}
		}
	}
	if !customWebP && jm != nil {
		slog.Info("images: webp encoder selected", "encoder", webpName)
	}
	if jm != nil {
		jm.RegisterHandlerFunc(processJobType, p.handleProcessJob)
	}
	return p, nil
}

// Variants returns a copy of the pipeline's configured variants.
func (p *Pipeline) Variants() []Variant {
	return slices.Clone(p.variants)
}

// Upload validates an uploaded image stream (byte limit, image header, pixel
// limit), stores the original through fs under folder/<base filename>, and
// enqueues a background job to generate all configured variants.
func (p *Pipeline) Upload(ctx context.Context, folder, filename string, r io.Reader) (UploadResult, error) {
	if r == nil {
		return UploadResult{}, fmt.Errorf("%w: nil reader", ErrInvalidSource)
	}
	cleanFolder, err := cleanStorageFolder(folder)
	if err != nil {
		return UploadResult{}, err
	}
	baseName, err := cleanFilename(filename)
	if err != nil {
		return UploadResult{}, err
	}
	originalKey, err := cleanStorageKey(path.Join(cleanFolder, baseName))
	if err != nil {
		return UploadResult{}, err
	}

	raw, err := io.ReadAll(io.LimitReader(r, p.maxSourceBytes+1))
	if err != nil {
		return UploadResult{}, err
	}
	if len(raw) == 0 {
		return UploadResult{}, fmt.Errorf("%w: empty upload", ErrInvalidSource)
	}
	if int64(len(raw)) > p.maxSourceBytes {
		return UploadResult{}, fmt.Errorf("%w: size exceeds %d bytes", ErrInvalidSource, p.maxSourceBytes)
	}

	cfg, formatName, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return UploadResult{}, fmt.Errorf("%w: %v", ErrInvalidSource, err)
	}
	if err := p.checkDimensions(cfg.Width, cfg.Height); err != nil {
		return UploadResult{}, err
	}
	srcFormat := normalizeDecodedFormat(formatName)
	width, height := cfg.Width, cfg.Height
	if orient := readEXIFOrientation(raw); orient >= 5 {
		width, height = height, width
	}

	tmpDir, err := os.MkdirTemp("", "tjo-img-up-*")
	if err != nil {
		return UploadResult{}, err
	}
	defer os.RemoveAll(tmpDir)

	localPath := filepath.Join(tmpDir, baseName)
	if err := os.WriteFile(localPath, raw, 0o600); err != nil {
		return UploadResult{}, err
	}
	if err := p.fs.Put(ctx, localPath, cleanFolder); err != nil {
		return UploadResult{}, err
	}

	if p.jobs != nil && len(p.variants) > 0 {
		if err := p.Enqueue(ctx, originalKey); err != nil {
			_ = p.fs.Delete(ctx, []string{originalKey})
			return UploadResult{}, err
		}
	}

	variantKeys := make(map[string]string, len(p.variants))
	for _, v := range p.variants {
		variantKeys[v.Name] = VariantKey(originalKey, v)
	}

	return UploadResult{
		OriginalKey: originalKey,
		Width:       width,
		Height:      height,
		Format:      srcFormat,
		VariantKeys: variantKeys,
	}, nil
}

// Enqueue schedules background variant generation for an image already stored
// at sourceKey in fs.
func (p *Pipeline) Enqueue(ctx context.Context, sourceKey string) error {
	if p.jobs == nil {
		return errors.New("images: Enqueue requires a Pipeline created with a *jobs.JobManager")
	}
	cleanKey, err := cleanStorageKey(sourceKey)
	if err != nil {
		return err
	}
	job := jobs.NewJob(processJobType, p.queueName, map[string]interface{}{
		"source_key": cleanKey,
	})
	return p.jobs.Enqueue(job)
}

func (p *Pipeline) handleProcessJob(ctx context.Context, job *jobs.Job) error {
	sourceKey, _ := job.Payload["source_key"].(string)
	if sourceKey == "" {
		slog.Warn("images: process job missing source_key; dropping permanently", "job", job.ID)
		return nil
	}
	_, err := p.Process(ctx, sourceKey)
	if errors.Is(err, ErrInvalidSource) || errors.Is(err, ErrInvalidKey) {
		// Corrupt uploads or invalid keys will never succeed on retry; report
		// the permanent failure through onProcessed instead of wasting retries.
		slog.Warn("images: permanently skipping invalid source", "source_key", sourceKey, "error", err)
		if p.onProcessed != nil {
			p.onProcessed(ctx, Result{SourceKey: sourceKey, Err: err})
		}
		return nil
	}
	return err
}

// Process fetches sourceKey from fs, validates and decodes it once, generates
// every configured variant, and stores each variant back through fs.
func (p *Pipeline) Process(ctx context.Context, sourceKey string) (Result, error) {
	cleanKey, err := cleanStorageKey(sourceKey)
	if err != nil {
		return Result{}, err
	}

	tmpDir, err := os.MkdirTemp("", "tjo-img-proc-*")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(tmpDir)

	if err := p.fs.Get(ctx, tmpDir, cleanKey); err != nil {
		return Result{}, fmt.Errorf("images: fetch %q: %w", cleanKey, err)
	}

	srcPath := filepath.Join(tmpDir, path.Base(cleanKey))
	info, err := os.Stat(srcPath)
	if err != nil {
		return Result{}, err
	}
	if info.Size() == 0 || info.Size() > p.maxSourceBytes {
		return Result{}, fmt.Errorf("%w: source size %d bytes out of range", ErrInvalidSource, info.Size())
	}

	rawBytes, err := os.ReadFile(srcPath)
	if err != nil {
		return Result{}, err
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(rawBytes))
	if err != nil {
		return Result{}, fmt.Errorf("%w: %v", ErrInvalidSource, err)
	}
	if err := p.checkDimensions(cfg.Width, cfg.Height); err != nil {
		return Result{}, err
	}
	orientation := readEXIFOrientation(rawBytes)

	srcImg, _, err := image.Decode(bytes.NewReader(rawBytes))
	rawBytes = nil // release compressed upload bytes before allocating variants
	if err != nil {
		return Result{}, fmt.Errorf("%w: %v", ErrInvalidSource, err)
	}
	// Convert to NRGBA and apply EXIF orientation ONCE per job so each variant
	// reads from the same normalized buffer instead of re-allocating it.
	srcNRGBA := applyOrientation(toNRGBA(srcImg), orientation)
	srcImg = nil

	outDir := filepath.Join(tmpDir, "variants")
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return Result{}, err
	}

	res := Result{
		SourceKey: cleanKey,
		Variants:  make([]StoredVariant, 0, len(p.variants)),
	}
	for _, v := range p.variants {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		derived, err := Transform(srcNRGBA, v)
		if err != nil {
			return Result{}, fmt.Errorf("images: variant %q: %w", v.Name, err)
		}
		outFmt := resolvedFormat(cleanKey, v.Format)
		varKey := VariantKeyForFormat(cleanKey, v.Name, outFmt)
		varFolder := path.Dir(varKey)
		if varFolder == "." {
			varFolder = ""
		}
		varFile := filepath.Join(outDir, path.Base(varKey))

		var buf bytes.Buffer
		if err := encodeImage(ctx, &buf, derived, outFmt, v.Quality, p.webpEncoder); err != nil {
			return Result{}, fmt.Errorf("images: encode variant %q (%s): %w", v.Name, outFmt, err)
		}
		if err := os.WriteFile(varFile, buf.Bytes(), 0o600); err != nil {
			return Result{}, err
		}
		if err := p.fs.Put(ctx, varFile, varFolder); err != nil {
			return Result{}, fmt.Errorf("images: store variant %q at %q: %w", v.Name, varKey, err)
		}
		res.Variants = append(res.Variants, StoredVariant{
			Name:   v.Name,
			Key:    varKey,
			Width:  derived.Bounds().Dx(),
			Height: derived.Bounds().Dy(),
			Format: outFmt,
			Bytes:  int64(buf.Len()),
		})
	}

	if p.onProcessed != nil {
		p.onProcessed(ctx, res)
	}
	return res, nil
}

// VariantKey returns the deterministic storage key for variant v derived from
// sourceKey. Variants live under the reserved "_v/" prefix (rejected for
// uploads) using the full source key as a directory, so neither distinct
// originals (shoe.jpg, shoe.png, shoe-jpg) nor uploads and variants can ever
// collide (for example, "products/42/shoe.jpg" + thumb WebP ->
// "_v/products/42/shoe.jpg/thumb.webp").
func VariantKey(sourceKey string, v Variant) string {
	return VariantKeyForFormat(sourceKey, v.Name, resolvedFormat(sourceKey, v.Format))
}

func resolvedFormat(sourceKey string, requested Format) Format {
	if requested != FormatOriginal {
		return requested
	}
	return formatFromExt(path.Ext(sourceKey))
}

// VariantKeyForFormat builds the storage key for a named variant and output format.
func VariantKeyForFormat(sourceKey, variantName string, format Format) string {
	clean := strings.TrimPrefix(path.Clean(sourceKey), "/")
	return path.Join(variantKeyPrefix, clean, variantName+formatExtension(format))
}

func (p *Pipeline) checkDimensions(w, h int) error {
	if w <= 0 || h <= 0 {
		return fmt.Errorf("%w: non-positive dimensions %dx%d", ErrInvalidSource, w, h)
	}
	if int64(w)*int64(h) > int64(p.maxSourcePixels) {
		return fmt.Errorf("%w: %dx%d exceeds pixel limit %d", ErrInvalidSource, w, h, p.maxSourcePixels)
	}
	return nil
}

func validateVariant(v Variant) error {
	if !isSafeVariantName(v.Name) {
		return fmt.Errorf("%w: name %q must match [a-zA-Z0-9_-]{1,64}", ErrInvalidVariant, v.Name)
	}
	if v.Width < 0 || v.Height < 0 {
		return fmt.Errorf("%w: %q dimensions cannot be negative", ErrInvalidVariant, v.Name)
	}
	if v.Fit != "" && v.Fit != FitContain && v.Fit != FitCover {
		return fmt.Errorf("%w: %q unsupported fit %q", ErrInvalidVariant, v.Name, v.Fit)
	}
	switch v.Format {
	case FormatOriginal, FormatJPEG, FormatPNG, FormatWebP:
	default:
		return fmt.Errorf("%w: %q unsupported format %q", ErrInvalidVariant, v.Name, v.Format)
	}
	return nil
}

func isSafeVariantName(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func cleanStorageFolder(folder string) (string, error) {
	trimmed := strings.TrimSpace(folder)
	if trimmed == "" || trimmed == "/" || trimmed == "." {
		return "", nil
	}
	if strings.Contains(trimmed, "\\") {
		return "", fmt.Errorf("%w: backslash in folder %q", ErrInvalidKey, folder)
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: path traversal in folder %q", ErrInvalidKey, folder)
		}
	}
	clean := strings.TrimPrefix(path.Clean(trimmed), "/")
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%w: invalid folder %q", ErrInvalidKey, folder)
	}
	if isReservedVariantPath(clean) {
		return "", fmt.Errorf("%w: folder %q uses reserved variant prefix %q", ErrInvalidKey, folder, variantKeyPrefix)
	}
	return clean, nil
}

func cleanFilename(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || strings.ContainsAny(trimmed, "/\\") || trimmed == "." || trimmed == ".." {
		return "", fmt.Errorf("%w: invalid filename %q", ErrInvalidKey, name)
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%w: control character in filename %q", ErrInvalidKey, name)
		}
	}
	if strings.TrimSuffix(trimmed, path.Ext(trimmed)) == "" {
		return "", fmt.Errorf("%w: filename %q has empty stem", ErrInvalidKey, name)
	}
	return trimmed, nil
}

func cleanStorageKey(key string) (string, error) {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" || strings.Contains(trimmed, "\\") {
		return "", fmt.Errorf("%w: invalid key %q", ErrInvalidKey, key)
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: path traversal in key %q", ErrInvalidKey, key)
		}
	}
	clean := strings.TrimPrefix(path.Clean(trimmed), "/")
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%w: invalid key %q", ErrInvalidKey, key)
	}
	if isReservedVariantPath(clean) {
		return "", fmt.Errorf("%w: key %q uses reserved variant prefix %q", ErrInvalidKey, key, variantKeyPrefix)
	}
	return clean, nil
}

// isReservedVariantPath reports whether a cleaned relative path sits at or
// under the reserved "_v" variant directory (compared case-insensitively so
// case-insensitive filesystems such as macOS APFS and Windows NTFS cannot
// collide a root file named "_V" with the "_v/" variant tree).
func isReservedVariantPath(clean string) bool {
	if clean == "" {
		return false
	}
	first, _, _ := strings.Cut(clean, "/")
	return strings.EqualFold(first, variantKeyPrefix)
}

func normalizeDecodedFormat(name string) Format {
	switch strings.ToLower(name) {
	case "jpeg", "jpg":
		return FormatJPEG
	default:
		// PNG and GIF (first frame) normalize to PNG.
		return FormatPNG
	}
}

func formatFromExt(ext string) Format {
	switch strings.ToLower(ext) {
	case ".jpg", ".jpeg":
		return FormatJPEG
	case ".webp":
		return FormatWebP
	default:
		return FormatPNG
	}
}

func formatExtension(f Format) string {
	switch f {
	case FormatJPEG:
		return ".jpg"
	case FormatWebP:
		return ".webp"
	default:
		return ".png"
	}
}
