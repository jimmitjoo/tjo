# Image Pipeline

Package `images` is an opt-in image processing pipeline that validates uploaded
images, stores originals through `filesystems.FS`, generates configured
variants (resize, center-crop, JPEG, PNG, and WebP) asynchronously through
`jobs.JobManager`, and provides template helpers for responsive `srcset`
markup.

Applications that do not import `github.com/jimmitjoo/tjo/images` do not link
it, and core dependencies (`deps_test.go`) remain unchanged.

## Quick start

```go
variants := []images.Variant{
    {Name: "thumb", Width: 200, Height: 200, Fit: images.FitCover, Format: images.FormatWebP},
    {Name: "card", Width: 640, Fit: images.FitContain, Format: images.FormatWebP},
    {Name: "hero", Width: 1440, Fit: images.FitContain, Format: images.FormatWebP},
    {Name: "card_jpg", Width: 640, Fit: images.FitContain, Format: images.FormatJPEG, Quality: 82},
}

pipe, err := images.New(disk, app.Background.Jobs,
    images.WithVariants(variants...),
)
if err != nil {
    return err
}

// Store original and enqueue variant generation:
res, err := pipe.Upload(r.Context(), "products/"+productID, header.Filename, file)
// res.OriginalKey == "products/42/shoe.jpg"
// res.VariantKeys["thumb"] == "_v/products/42/shoe.jpg/thumb.webp"
```

## Resizing, cropping, orientation and formats

- **`FitContain`** (default): scales down proportionally to fit inside
  `Width x Height` (never upscales unless `AllowUpscale: true`). Passing only
  `Width` or only `Height` calculates the other dimension automatically.
- **`FitCover`**: scales and center-crops to exact `Width x Height` (ideal for
  square thumbnails and cards).
- Resampling uses a pure-Go 2-pass Catmull-Rom filter in premultiplied RGBA
  space with `float32` intermediates so transparent edges stay clean and
  per-job memory stays low.
- **EXIF orientation**: JPEG EXIF Orientation tags (`1..8`) are applied
  automatically before resizing so portrait phone photos come out upright.
  EXIF metadata (including GPS coordinates) is stripped on re-encode.
- **Color space and input formats**: JPEG, PNG, and GIF (first frame only) are
  decoded with Go's standard library. Output assumes sRGB (Display P3 ICC
  profiles are not converted). To accept WebP uploads as inputs, blank-import
  `golang.org/x/image/webp` in your application.
- **Safety limits**: `Upload` and `Process` enforce `MaxSourceBytes` (default
  20 MiB) and `MaxSourcePixels` (default 25,000,000 px via `image.DecodeConfig`
  before full decode) to guard against decompression bombs. Corrupt files fail
  permanently in the job worker without wasting retries.
- **Collision-free keys**: derived variants are stored under the reserved
  `_v/` prefix (`_v/products/42/shoe.jpg/thumb.webp`), which `Upload` rejects
  for originals, so distinct originals (`shoe.jpg`, `shoe.png`, `shoe-jpg`) and
  variants can never collide.

## WebP encoding (`cwebp` vs pure Go)

- By default (`images.DefaultWebPEncoder()`), `Pipeline` uses `cwebp` (from
  `libwebp`) when it is installed on `PATH` to produce compact lossy WebP
  files honoring `Variant.Quality`.
- When `cwebp` is not installed, `Pipeline` falls back automatically to
  `images.EncodeWebPLossless`, a pure-Go RFC 9649 VP8L lossless WebP encoder
  using SubtractGreen, LZ77 backward references, and canonical Huffman coding
  with zero cgo or external dependencies.
- Note: lossless VP8L compresses UI graphics, icons, and flat regions heavily,
  while photographic images are smaller as lossy WebP (with `cwebp` installed)
  or `FormatJPEG`. Pass `images.WithWebPEncoder(images.CWebPEncoder("/path/to/cwebp"))`
  or `images.WithWebPEncoder(images.EncodeWebPLossless)` to force a specific
  encoder.

## Responsive `srcset` template helpers

Merge `images.TemplateFuncs` into `app.HTTP.Render.Funcs`:

```go
if app.HTTP.Render.Funcs == nil {
    app.HTTP.Render.Funcs = template.FuncMap{}
}
maps.Copy(app.HTTP.Render.Funcs, images.TemplateFuncs(app.Server.URL+"/media", variants...))
```

Then render `<picture>` / `srcset` markup in templates (`Render.Page` wraps
your handler's value in `render.TemplateData`, reached as `.Data`):

```html
<picture>
    <source type="image/webp" srcset="{{imgSrcset .Data.Product.ImageKey "webp"}}" sizes="(max-width: 768px) 100vw, 640px">
    <img src="{{imgURL .Data.Product.ImageKey "card_jpg"}}"
         srcset="{{imgSrcset .Data.Product.ImageKey "jpeg"}}"
         alt="{{.Data.Product.Name}}"
         loading="lazy">
</picture>
```

Note that the stateless `imgSrcset` / `images.Srcset` helpers emit each
variant's configured `Width`. If you store `images.Result` from `OnProcessed`,
call `result.Srcset(baseURL, images.FormatWebP)` to emit the exact generated
widths (useful when a portrait `FitContain` variant is narrower than its
configured maximum width).

## Testing

Combine `filesystems/memfs` with `jobs.JobManager` to test upload and variant
generation without touching disk or S3:

```go
fs := memfs.New()
pipe, err := images.New(fs, jm, images.WithVariants(...))
_, err = pipe.Upload(ctx, "products/42", "shoe.png", reader)
// Start jm, wait for processing, then inspect fs.File("_v/products/42/shoe.png/thumb.webp").
```
