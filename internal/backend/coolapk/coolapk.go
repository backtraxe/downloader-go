// Package coolapk handles coolapk.com pages, including the Live Photo video
// stream that the public HTML page does not expose directly.
package coolapk

import (
	"context"

	"github.com/backtraxe/downloader-go/internal/backend/generic"
	"github.com/backtraxe/downloader-go/internal/httpclient"
	"github.com/backtraxe/downloader-go/internal/result"
)

const apiBase = "https://api.coolapk.com"

// Downloader is the coolapk.com backend.
type Downloader struct {
	client  *httpclient.Client
	generic *generic.Downloader

	apiBase string
}

// New returns a Downloader for coolapk.com pages.
func New(dataDir string, client *httpclient.Client) *Downloader {
	return newDownloader(dataDir, client, apiBase)
}

func newDownloader(dataDir string, client *httpclient.Client, apiBase string) *Downloader {
	d := &Downloader{
		client:  client,
		apiBase: apiBase,
	}
	d.generic = &generic.Downloader{
		HTTP:    client,
		DataDir: dataDir,
		Resolve: d.resolveLivePhoto,
	}
	return d
}

// Download resolves one coolapk page and returns the download result.
func (d *Downloader) Download(ctx context.Context, rawURL string, force bool) result.Result {
	return d.generic.Download(ctx, rawURL, force)
}
