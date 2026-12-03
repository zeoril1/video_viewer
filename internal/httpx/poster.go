package httpx

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

const PosterFetchPath = "/internal/poster"
const PosterMaxBytes = 4 << 20

var tmdbPosterPath = regexp.MustCompile(`^/t/p/(w92|w154|w185|w342|w500|w780|original)/[a-zA-Z0-9_-]+\.(jpg|jpeg|png|webp)$`)
var imdbPosterPath = regexp.MustCompile(`^/images/[a-zA-Z0-9_@.,!()/+-]+\.(jpg|jpeg|png|webp)$`)

// ParsePosterURL allows only poster paths on known image CDNs. Apply the same
// policy at the public catalog, internal fetch service and every redirect.
func ParsePosterURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.Scheme != "https" || u.User != nil || u.Port() != "" ||
		u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
		return nil, errors.New("invalid poster URL")
	}
	u.Host = strings.ToLower(u.Host)
	switch u.Host {
	case "image.tmdb.org":
		if tmdbPosterPath.MatchString(u.Path) {
			return u, nil
		}
	case "m.media-amazon.com", "images-na.ssl-images-amazon.com", "ia.media-imdb.com":
		if imdbPosterPath.MatchString(u.Path) && !strings.Contains(u.Path, "..") {
			return u, nil
		}
	}
	return nil, errors.New("unsupported poster URL")
}

func CheckPosterRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 3 {
		return errors.New("too many image redirects")
	}
	_, err := ParsePosterURL(req.URL.String())
	return err
}
