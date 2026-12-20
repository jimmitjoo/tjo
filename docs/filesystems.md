# Filesystems

Files go through `filesystems.FS`, whichever backend holds them:

| Backend | Package | For |
|---|---|---|
| Local disk | `filesystems/localfs` | development, one-server deployments |
| S3 | `filesystems/s3filesystem` | AWS and S3-compatible storage |
| MinIO | `filesystems/miniofilesystem` | self-hosted object storage |
| Memory | `filesystems/memfs` | tests |

```go
err := disk.Put(ctx, "/tmp/upload-123/receipt.pdf", "invoices/2026")   // key: invoices/2026/receipt.pdf
err = disk.Get(ctx, "/tmp/out", "invoices/2026/receipt.pdf")             // writes /tmp/out/receipt.pdf
files, err := disk.List(ctx, "invoices/")
err = disk.Delete(ctx, []string{"invoices/2026/receipt.pdf"})
```

Every backend stores `Put(fileName, folder)` under `folder/<base name of
fileName>`, and `List` reports `Listing.Size` in exact bytes (`int64`). (Before
v0.21.0 the S3 backend used the local path of the upload as the key and ignored
the folder; before v0.24.0 `Listing.Size` was a `float64` in bytes for `localfs`
and `memfs` and megabytes for S3 and MinIO.)

## Local disk

```go
disk, err := localfs.New("storage/app",
	localfs.WithURLs(app.Server.URL+"/files", []byte(app.EncryptionKey)))
app.HTTP.Router.Mount("/files", disk.Handler())
```

Keys are paths inside the directory, and every access goes through `os.Root`,
so `../.env`, an absolute path or a symlink out of the directory is refused.

## Temporary links to private files

Invoices, receipts and digital goods should not have a permanent public URL.
`TemporaryURL` hands out one that works for a while:

```go
link, err := disk.TemporaryURL(ctx, "invoices/2026/receipt.pdf", time.Hour)
```

S3 and MinIO presign a GET. The local disk signs the link with the secret
given to `WithURLs` and serves it from `Handler`: a changed path or expiry,
or an expired link, answers 403. Expiry is judged by the application's clock
(`clock.Now`), so tests can move past it with tjotest's `Travel`. `localfs`,
`s3filesystem` and `miniofilesystem` implement `filesystems.TemporaryURLs`;
`memfs` (in-memory for tests) does not.

## In tests

```go
files := memfs.New()
// ... give files to the code under test ...
receipt := files.File("invoices/2026/receipt.pdf")
keys := files.Keys()
```
