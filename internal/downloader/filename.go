package downloader

import (
	"mime"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

const maxNameBytes = 200

// SanitizeName turns arbitrary text into a single safe path component. It
// returns "" when nothing usable is left.
func SanitizeName(s string) string {
	s = strings.ToValidUTF8(s, "_")
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < 0x20 || r == 0x7f:
		case strings.ContainsRune(`/\:*?"<>|`, r):
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	s = strings.TrimSpace(b.String())
	s = strings.TrimLeft(s, ". ") // no "..", no hidden files
	s = strings.TrimRight(s, ". ")
	if len(s) > maxNameBytes {
		base, ext := splitExt(s)
		if len(ext) > 20 {
			base, ext = s, ""
		}
		base = base[:maxNameBytes-len(ext)]
		for !utf8.ValidString(base) {
			base = base[:len(base)-1]
		}
		s = strings.TrimRight(base, ". ") + ext
	}
	return s
}

// splitExt splits a name into base and extension, keeping ".tar.gz" style
// double extensions together.
func splitExt(name string) (base, ext string) {
	ext = filepath.Ext(name)
	base = strings.TrimSuffix(name, ext)
	if strings.HasSuffix(strings.ToLower(base), ".tar") && len(base) > 4 {
		ext = base[len(base)-4:] + ext
		base = base[:len(base)-4]
	}
	if base == "" { // ".bashrc" style: all of it is the base
		return name, ""
	}
	return base, ext
}

// urlName extracts a file name from the path of a URL.
func urlName(u *url.URL) string {
	if u == nil {
		return ""
	}
	name := path.Base(u.Path)
	if name == "/" || name == "." {
		return ""
	}
	return SanitizeName(name)
}

// provisionalName is shown until the server has told us the real name.
func provisionalName(requested, rawURL string) string {
	if n := SanitizeName(requested); n != "" {
		return n
	}
	if u, err := url.Parse(rawURL); err == nil {
		if n := urlName(u); n != "" {
			return n
		}
	}
	return "download"
}

// pickName decides the file name for a download: an explicit request wins,
// then Content-Disposition, then the (post-redirect) URL.
func pickName(requested string, resp *http.Response) string {
	name := SanitizeName(requested)
	if name == "" {
		name = dispositionName(resp.Header.Get("Content-Disposition"))
	}
	if name == "" && resp.Request != nil {
		name = urlName(resp.Request.URL)
	}
	if name == "" {
		name = "download"
	}
	if filepath.Ext(name) == "" {
		name += extensionFor(resp.Header.Get("Content-Type"))
	}
	return name
}

var dispositionFallback = regexp.MustCompile(`(?i)filename\s*=\s*"?([^";]+)"?`)

func dispositionName(header string) string {
	if header == "" {
		return ""
	}
	var name string
	if _, params, err := mime.ParseMediaType(header); err == nil {
		name = params["filename"]
	}
	if name == "" {
		// Plenty of servers send headers ParseMediaType rejects.
		if m := dispositionFallback.FindStringSubmatch(header); m != nil {
			name = m[1]
		}
	}
	if !utf8.ValidString(name) {
		// Raw non-UTF-8 bytes in a header are Latin-1 by convention.
		r := make([]rune, len(name))
		for i := 0; i < len(name); i++ {
			r[i] = rune(name[i])
		}
		name = string(r)
	}
	if strings.Contains(name, "%") {
		if dec, err := url.PathUnescape(name); err == nil && utf8.ValidString(dec) {
			name = dec
		}
	}
	return SanitizeName(name)
}

var mimeExtensions = map[string]string{
	"video/mp4":                   ".mp4",
	"video/webm":                  ".webm",
	"video/x-matroska":            ".mkv",
	"video/quicktime":             ".mov",
	"video/x-msvideo":             ".avi",
	"video/x-flv":                 ".flv",
	"video/mpeg":                  ".mpg",
	"video/ogg":                   ".ogv",
	"audio/mpeg":                  ".mp3",
	"audio/mp4":                   ".m4a",
	"audio/aac":                   ".aac",
	"audio/ogg":                   ".ogg",
	"audio/opus":                  ".opus",
	"audio/flac":                  ".flac",
	"audio/wav":                   ".wav",
	"audio/x-wav":                 ".wav",
	"audio/webm":                  ".weba",
	"image/jpeg":                  ".jpg",
	"image/png":                   ".png",
	"image/gif":                   ".gif",
	"image/webp":                  ".webp",
	"image/svg+xml":               ".svg",
	"application/pdf":             ".pdf",
	"application/zip":             ".zip",
	"application/x-7z-compressed": ".7z",
	"application/gzip":            ".gz",
	"application/x-tar":           ".tar",
	"application/json":            ".json",
	"text/plain":                  ".txt",
	"text/html":                   ".html",
}

func extensionFor(contentType string) string {
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return ""
	}
	return mimeExtensions[mt]
}
