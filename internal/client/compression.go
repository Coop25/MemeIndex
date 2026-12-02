package client

import (
	"compress/gzip"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// gzipWriterPool recycles the (relatively expensive) gzip.Writer allocations
// across requests. BestSpeed keeps the CPU cost per response low; the static
// text assets still shrink 4-6x at that level, and API JSON about as much.
var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

// compressibleTypes is an allow-list of response content types worth gzipping
// on any path that reaches the compressor: the large, static, non-sensitive
// text assets (the JS bundle, the stylesheet, the app shell HTML, the
// manifest, SVG). application/json is not on it; API JSON is gzipped only on
// the paths in compressibleJSONPaths.
var compressibleTypes = map[string]struct{}{
	"text/html":                 {},
	"text/css":                  {},
	"text/plain":                {},
	"text/javascript":           {},
	"application/javascript":    {},
	"application/manifest+json": {},
	"image/svg+xml":             {},
	"application/xml":           {},
	"text/xml":                  {},
}

// compressibleJSONPaths lists the API endpoints whose GET JSON is gzipped.
//
// Why these are safe: BREACH recovers a secret from a compressed body by
// reflecting attacker-chosen text next to it and watching the encrypted size
// change over many requests, so it needs a secret in the same body. These
// bodies carry meme, tag and audiobook metadata and admin read models only.
// None holds a session token (that is an HttpOnly cookie), a CSRF token
// (there is none: cross-origin protection checks headers), a share URL, the
// migration token or a reel token, so a size oracle has nothing to recover.
// They are also the bodies worth compressing: a library page is ~57 KB and
// the audiobook list hundreds of KB, and without this every byte crosses the
// home uplink raw on the tunnel leg to Cloudflare. Cloudflare already
// compresses them on the leg to the visitor, the only leg a visitor-side
// attacker can watch, so gzipping them here shows nothing that leg did not.
//
// Why everything else is excluded: any other /api/ path bypasses the
// compressor whatever its content type (see AssetCompression). That covers
// the responses that do carry a secret:
//   - /api/admin/shares lists every live share URL;
//   - /api/admin/migration* hands out the migration token, and
//     /api/migration/* is authorized by it;
//   - /api/admin/backup* describes and serves the backup archives;
//   - /api/memes/random returns a reel token next to an echoed session id;
//   - /api/auth/* describes the signed-in session;
//   - POST /api/memes/{id}/share returns a new share URL (and only GETs are
//     ever compressed).
//
// The secret-bearing ones also send no-transform (markSecretBearingResponse),
// so Cloudflare leaves them uncompressed on the visitor leg too. Before adding
// a path here, read its handler and confirm its body can never hold a secret.
var compressibleJSONPaths = map[string]struct{}{
	"/api/memes":                        {}, // the list only, not /api/memes/random or /api/memes/{id}/...
	"/api/dashboard":                    {},
	"/api/tags":                         {},
	"/api/tags/popular":                 {},
	"/api/audiobooks":                   {}, // /api/audiobooks/{id} is matched in isCompressibleJSONPath
	"/api/audiobooks/stats/overview":    {},
	"/api/audiobook-series":             {},
	"/api/audiobook-series/suggestions": {},
	"/api/admin/dashboard":              {},
	"/api/admin/audit-logs":             {},
	"/api/admin/tag-hygiene":            {},
	"/api/admin/storage":                {},
	"/api/admin/user-activity":          {},
	"/api/admin/audiobooks":             {},
}

// minCompressedJSONBytes is the smallest JSON body worth gzipping. Below it
// gzip's fixed header and trailer and the per-response pool work buy next to
// nothing, so the home tab's new-meme probe, progress reads and the like go
// out as they are.
const minCompressedJSONBytes = 1024

// isCompressibleJSONPath reports whether a GET to path may have its JSON
// response gzipped (see compressibleJSONPaths).
func isCompressibleJSONPath(path string) bool {
	if _, ok := compressibleJSONPaths[path]; ok {
		return true
	}
	// GET /api/audiobooks/{id}: one book's record, chapters included. Not its
	// subpaths (bookmarks, progress, playback state), and not the uploads or
	// stats trees that share the prefix.
	id, ok := strings.CutPrefix(path, "/api/audiobooks/")
	return ok && id != "" && !strings.Contains(id, "/") && id != "uploads" && id != "stats"
}

// markSecretBearingResponse is for the few API responses whose body carries a
// live capability: a share URL, the migration token, a reel token. To the
// private, no-store headers securityHeaders gives every /api/ response it
// adds no-transform, so no proxy or CDN re-encodes the body. Cloudflare
// otherwise compresses JSON on its way to the visitor, which would put the
// secret in a compressed body (see compressibleJSONPaths). The origin never
// compresses these paths itself.
func markSecretBearingResponse(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "private, no-store, max-age=0, no-transform")
}

// AssetCompression gzips eligible text responses when the client asks for
// it: the static text assets, and the JSON of the read-only API endpoints in
// compressibleJSONPaths. It is a no-op for anything else.
//
// Protected user media (/uploads/, /thumbnails/) is never routed through the
// compressor: those bytes are already compressed formats, and keeping the
// wrapper away from them guarantees this layer can never buffer, sniff, or
// alter a private upload response. Uploads reach the network only as opaque
// pass-through bytes (or, for a deliberately shared item, via a share link).
// API paths off the JSON allow-list bypass it the same way, so an endpoint
// that carries a secret stays uncompressed whatever type it answers with.
func AssetCompression(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jsonAllowed := isCompressibleJSONPath(r.URL.Path)
		if r.Method != http.MethodGet ||
			r.Header.Get("Range") != "" ||
			!clientAcceptsGzip(r) ||
			isProtectedAssetPath(r.URL.Path) ||
			(strings.HasPrefix(r.URL.Path, "/api/") && !jsonAllowed) {
			next.ServeHTTP(w, r)
			return
		}

		gz := &gzipResponseWriter{ResponseWriter: w, allowJSON: jsonAllowed}
		defer gz.close()
		next.ServeHTTP(gz, r)
	})
}

// isProtectedAssetPath reports whether a request targets private user media that
// must bypass the compressor entirely.
func isProtectedAssetPath(path string) bool {
	return strings.HasPrefix(path, "/uploads/") || strings.HasPrefix(path, "/thumbnails/")
}

func clientAcceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		fields := strings.Split(strings.TrimSpace(part), ";")
		if strings.EqualFold(strings.TrimSpace(fields[0]), "gzip") {
			for _, param := range fields[1:] {
				if strings.EqualFold(strings.TrimSpace(param), "q=0") {
					return false
				}
			}
			return true
		}
	}
	return false
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	wroteHeader bool
	compress    bool
	// allowJSON is set when the request's path is on compressibleJSONPaths.
	allowJSON bool
}

// Unwrap lets http.ResponseController reach the underlying writer for deadlines
// and flush support.
func (w *gzipResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *gzipResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	w.wroteHeader = true

	header := w.ResponseWriter.Header()
	// Only compress a plain 200 with an eligible type that is not already
	// encoded. 304/redirects/partial responses are left untouched.
	if status == http.StatusOK && header.Get("Content-Encoding") == "" && w.eligible(header) {
		w.compress = true
		header.Del("Content-Length")
		header.Del("Accept-Ranges")
		header.Set("Content-Encoding", "gzip")
		addVary(header, "Accept-Encoding")

		gz := gzipWriterPool.Get().(*gzip.Writer)
		gz.Reset(w.ResponseWriter)
		w.gz = gz
	}

	w.ResponseWriter.WriteHeader(status)
}

// eligible decides from the response headers whether the body is gzipped: an
// allow-listed text type, or JSON of at least minCompressedJSONBytes on an
// allow-listed path. A response that asks not to be transformed is left as
// it is, whatever its path.
func (w *gzipResponseWriter) eligible(header http.Header) bool {
	if hasCacheDirective(header, "no-transform") {
		return false
	}
	mediaType := responseMediaType(header.Get("Content-Type"))
	if _, ok := compressibleTypes[mediaType]; ok {
		return true
	}
	if mediaType != "application/json" || !w.allowJSON {
		return false
	}
	// writeJSON always sets Content-Length, so the size is known before the
	// body is written. A JSON body without one is being streamed, which only
	// a large one would be.
	if length := header.Get("Content-Length"); length != "" {
		n, err := strconv.ParseInt(length, 10, 64)
		return err == nil && n >= minCompressedJSONBytes
	}
	return true
}

func (w *gzipResponseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.compress {
		return w.gz.Write(b)
	}
	return w.ResponseWriter.Write(b)
}

func (w *gzipResponseWriter) Flush() {
	if w.compress && w.gz != nil {
		_ = w.gz.Flush()
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *gzipResponseWriter) close() {
	if w.gz == nil {
		return
	}
	_ = w.gz.Close()
	w.gz.Reset(io.Discard)
	gzipWriterPool.Put(w.gz)
	w.gz = nil
}

// responseMediaType returns the lower-cased media type of a Content-Type
// value, or "" when it is missing or malformed.
func responseMediaType(contentType string) string {
	if contentType == "" {
		return ""
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return ""
	}
	return strings.ToLower(mediaType)
}

// hasCacheDirective reports whether the response's Cache-Control carries the
// named directive.
func hasCacheDirective(header http.Header, directive string) bool {
	for _, value := range header.Values("Cache-Control") {
		for _, token := range strings.Split(value, ",") {
			name, _, _ := strings.Cut(strings.TrimSpace(token), "=")
			if strings.EqualFold(name, directive) {
				return true
			}
		}
	}
	return false
}

func addVary(header http.Header, value string) {
	for _, existing := range header.Values("Vary") {
		for _, token := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(token), value) {
				return
			}
		}
	}
	header.Add("Vary", value)
}
