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
// res.VariantKeys["thumb"] == "products/42/shoe_thumb.webp"
```

## Resizing, cropping and formats

- **`FitContain`** (default): scales down proportionally to fit inside
  `Width x Height` (never upscales unless `AllowUpscale: true`). Passing only
  `Width` or only `Height` calculates the other dimension automatically.
- **`FitCover`**: scales and center-crops to exact `Width x Height` (ideal for
  square thumbnails and cards).
- Resampling uses a pure-Go 2-pass Catmull-Rom filter in premultiplied RGBA
  space so transparent edges stay clean.
- Re-encoding through Go's image decoders strips EXIF metadata (such as GPS
  coordinates) automatically.
- Standard library JPEG, PNG, and GIF uploads are decoded out of the box. To
  also accept WebP uploads as inputs, blank-import `golang.org/x/image/webp`
  in your application.
- `Upload` and `Process` enforce `MaxSourceBytes` (default 20 MiB) and
  `MaxSourcePixels` (default 50,000,000 px via `image.DecodeConfig` before full
  decode) to guard against decompression bombs.

## WebP encoding (pure Go vs `cwebp`)

- By default, `images.EncodeWebPLossless` writes standard RFC 9649 WebP
  lossless (VP8L) files in pure Go with zero cgo and zero external binary
  dependencies.
- For smaller lossy WebP files on servers that have `cwebp` (from `libwebp`)
  installed, opt into `images.WithWebPEncoder(images.CWebPEncoder(""))`:

```go
pipe, err := images.New(disk, app.Background.Jobs,
    images.WithVariants(variants...),
    images.WithWebPEncoder(images.CWebPEncoder("")), // invokes cwebp -q <quality>
)
```

## Responsive `srcset` template helpers

Merge `images.TemplateFuncs` into `app.HTTP.Render.Funcs`:

```go
if app.HTTP.Render.Funcs == nil {
    app.HTTP.Render.Funcs = template.FuncMap{}
}
maps.Copy(app.HTTP.Render.Funcs, images.TemplateFuncs(app.Server.URL+"/media", variants...))
```

Then render `<picture>` / `srcset` markup in templates:

```html
<picture>
    <source type="image/webp" srcset="{{imgSrcset .Product.ImageKey "webp"}}" sizes="(max-width: 768px) 100vw, 640px">
    <img src="{{imgURL .Product.ImageKey "card_jpg"}}"
         srcset="{{imgSrcset .Product.ImageKey "jpeg"}}"
         alt="{{.Product.Name}}"
         loading="lazy">
</picture>
```

## Testing

Combine `filesystems/memfs` with `jobs.JobManager` to test upload and variant
generation without touching disk or S3:

```go
fs := memfs.New()
pipe, err := images.New(fs, jm, images.WithVariants(...))
_, err = pipe.Upload(ctx, "products/42", "shoe.png", reader)
// Start jm, wait for processing, then inspect fs.File("products/42/shoe_thumb.webp").
```
