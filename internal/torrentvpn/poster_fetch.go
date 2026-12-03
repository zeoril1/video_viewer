package torrentvpn

import (
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/zeoril1/video_viewer/internal/httpx"
)

// This internal handler makes the complete HTTPS request through the router.
// A CONNECT proxy would finish route selection before observing TLS failures.
func newPosterFetchHandler(router http.RoundTripper) http.Handler {
	client := &http.Client{Transport: router, Timeout: 15 * time.Second, CheckRedirect: httpx.CheckPosterRedirect}
	slots := make(chan struct{}, 8)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		u, err := httpx.ParsePosterURL(r.URL.Query().Get("url"))
		if err != nil {
			http.Error(w, "unsupported poster URL", http.StatusBadRequest)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			http.Error(w, "image fetch busy", http.StatusServiceUnavailable)
			return
		}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, u.String(), nil)
		if err != nil {
			http.Error(w, "invalid image request", http.StatusBadRequest)
			return
		}
		req.Header.Set("User-Agent", "video_viewer/1.0")
		req.Header.Set("Accept", "image/jpeg,image/png,image/webp,image/gif")
		resp, err := client.Do(req)
		if err != nil {
			http.Error(w, "image upstream unavailable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			http.Error(w, "image not found", http.StatusNotFound)
			return
		}
		if resp.StatusCode != http.StatusOK || resp.ContentLength > httpx.PosterMaxBytes {
			http.Error(w, "invalid upstream image", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if resp.ContentLength >= 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
		}
		if _, err := io.Copy(w, io.LimitReader(resp.Body, httpx.PosterMaxBytes+1)); err != nil {
			// The catalog must see a broken transfer rather than cache a partial image.
			panic(http.ErrAbortHandler)
		}
	})
}
