package client

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"memeindex/internal/accessor"
	"memeindex/internal/manager"
)

const memeShareLifetime = manager.MemeShareLifetime

func loadOrCreateShareSecret(dataDir, configured string) ([]byte, error) {
	if strings.TrimSpace(configured) != "" {
		digest := sha256.Sum256([]byte(strings.TrimSpace(configured)))
		return digest[:], nil
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	secretPath := filepath.Join(dataDir, "share_secret")
	if payload, err := os.ReadFile(secretPath); err == nil {
		secret, decodeErr := base64.RawURLEncoding.DecodeString(strings.TrimSpace(string(payload)))
		if decodeErr != nil || len(secret) < 32 {
			return nil, errors.New("stored share secret is invalid")
		}
		return secret, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	if err := os.WriteFile(secretPath, []byte(base64.RawURLEncoding.EncodeToString(secret)), 0o600); err != nil {
		return nil, err
	}
	return secret, nil
}

func (s *Server) createMemeShare(w http.ResponseWriter, r *http.Request, memeID string) {
	if s.enforceRateLimit(w, r, s.writeLimiter, "share") {
		return
	}
	now := time.Now().UTC()
	share, err := s.managers.GetOrCreateMemeShare(r.Context(), memeID, currentUserID(r), now)
	if err != nil {
		if requestAbandoned(r, err) {
			return
		}
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "failed to create share link", http.StatusInternalServerError)
		return
	}
	_, meme, err := s.managers.GetMemeShare(r.Context(), memeID)
	if err != nil {
		if requestAbandoned(r, err) {
			return
		}
		http.Error(w, "failed to load shared meme", http.StatusInternalServerError)
		return
	}
	// The link is the file itself, so one URL serves every purpose; the
	// separate keys remain for clients written against the older response.
	link := s.memeShareURL(r, share, meme)
	s.warmShareLink(link, meme)
	markSecretBearingResponse(w)
	writeJSON(w, http.StatusCreated, map[string]any{
		"url":        link,
		"page_url":   link,
		"media_url":  link,
		"expires_at": share.ExpiresAt,
	})
}

func (s *Server) handleMemeLink(w http.ResponseWriter, r *http.Request) {
	// Every response depends on current share validity, including redirects.
	w.Header().Set("Cache-Control", "no-store, max-age=0")
	w.Header().Set("CDN-Cache-Control", "no-store")
	w.Header().Set("Cloudflare-CDN-Cache-Control", "no-store")
	w.Header().Set("Surrogate-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	trimmed := strings.Trim(strings.TrimPrefix(r.URL.Path, "/m/"), "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) == 0 || parts[0] == "" || len(parts) > 3 {
		http.NotFound(w, r)
		return
	}
	memeID := parts[0]
	assetKind := ""
	if len(parts) >= 2 {
		assetKind = parts[1]
		if assetKind != "media" && assetKind != "preview" {
			http.NotFound(w, r)
			return
		}
	}

	token := strings.TrimSpace(r.URL.Query().Get("share"))
	if token != "" {
		share, meme, err := s.managers.GetMemeShare(r.Context(), memeID)
		if err == nil && s.validMemeShareToken(token, share, time.Now().UTC()) {
			if len(parts) == 3 && !sharedAssetFileNameMatches(meme, assetKind == "preview", parts[2]) {
				http.NotFound(w, r)
				return
			}
			if assetKind == "media" {
				s.serveSharedMemeAsset(w, r, meme, false, 0)
				return
			}
			if assetKind == "preview" {
				s.serveSharedMemeAsset(w, r, meme, true, 0)
				return
			}
			// A link from before share links pointed straight at the file.
			// It now behaves like the newer /s/ links: every client gets the
			// file itself, with no page or User-Agent sniffing in between.
			s.serveSharedMemeAsset(w, r, meme, false, 0)
			return
		}
		if assetKind == "" {
			http.Redirect(w, r, "/m/"+url.PathEscape(memeID), http.StatusFound)
			return
		}
	}

	if assetKind != "" {
		if len(parts) == 3 {
			http.Redirect(w, r, "/m/"+url.PathEscape(memeID), http.StatusFound)
			return
		}
		http.NotFound(w, r)
		return
	}
	s.withPageAuth(http.HandlerFunc(s.handleIndex)).ServeHTTP(w, r)
}

// handleShareLink serves /s/<code>.<ext>, the public link to a shared meme's
// file. The extension is only there so chat apps recognise the media type; the
// code alone identifies the share. A code whose share has expired, been
// revoked, or been replaced by a newer share redirects to the meme's
// sign-in-protected page instead of serving the file.
func (s *Server) handleShareLink(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store, max-age=0")
	w.Header().Set("CDN-Cache-Control", "no-store")
	w.Header().Set("Cloudflare-CDN-Cache-Control", "no-store")
	w.Header().Set("Surrogate-Control", "no-store")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow, noarchive")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/s/")
	if strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	slug, _, _ := strings.Cut(name, ".")
	if len(slug) != shareSlugLength {
		http.NotFound(w, r)
		return
	}
	share, meme, current, err := s.managers.ResolveMemeShareLink(r.Context(), slug)
	if err != nil {
		if requestAbandoned(r, err) {
			return
		}
		if !errors.Is(err, os.ErrNotExist) {
			http.Error(w, "failed to load shared meme", http.StatusInternalServerError)
			return
		}
		http.NotFound(w, r)
		return
	}
	now := time.Now().UTC()
	if current && share.ExpiresAt.After(now) {
		// Only the exact link memeShareURL hands out may be cached: any other
		// spelling of it (another extension, a query string) would be a
		// separate cache entry for the same file.
		edgeCacheFor := time.Duration(0)
		if name == slug+shareLinkExtension(meme) && r.URL.RawQuery == "" && !r.URL.ForceQuery {
			edgeCacheFor = min(shareLinkEdgeCacheTTL, share.ExpiresAt.Sub(now))
		}
		s.serveSharedMemeAsset(w, r, meme, false, edgeCacheFor)
		return
	}
	http.Redirect(w, r, "/m/"+url.PathEscape(meme.ID), http.StatusFound)
}

// shareSlugLength is the length of a share link code, a random UUID.
const shareSlugLength = 36

// shareLinkEdgeCacheTTL is how long Cloudflare may keep a shared file at its
// edge, so chat apps load it without a round trip to this server. Nothing
// purges that cache, so it is also how long a revoked share or a deleted meme
// can go on loading from Cloudflare.
const shareLinkEdgeCacheTTL = 24 * time.Hour

func (s *Server) handleAdminShares(w http.ResponseWriter, r *http.Request) {
	// The list carries every live share URL.
	markSecretBearingResponse(w)
	if r.URL.Path == "/api/admin/shares" {
		if r.Method == http.MethodDelete {
			revoked, err := s.managers.RevokeAllMemeShares(r.Context(), time.Now().UTC())
			if err != nil {
				if requestAbandoned(r, err) {
					return
				}
				http.Error(w, "failed to revoke shares", http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"revoked": revoked})
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		query := r.URL.Query()
		requestedOffset, _ := strconv.Atoi(query.Get("offset"))
		requestedLimit, _ := strconv.Atoi(query.Get("limit"))
		shares, total, offset, limit, err := s.managers.ListActiveMemeSharesPage(r.Context(), time.Now().UTC(), requestedOffset, requestedLimit)
		if err != nil {
			if requestAbandoned(r, err) {
				return
			}
			http.Error(w, "failed to list shared memes", http.StatusInternalServerError)
			return
		}
		displayNames := map[string]string{}
		if s.users != nil {
			if users, listErr := s.users.ListUsers(r.Context()); listErr == nil {
				for _, user := range users {
					if name := strings.TrimSpace(user.DisplayName); name != "" {
						displayNames[strings.TrimSpace(user.UserID)] = name
					}
				}
			}
		}
		items := make([]map[string]any, 0, len(shares))
		for _, entry := range shares {
			sharedByID := strings.TrimSpace(entry.Share.SharedByUserID)
			sharedByDisplayName := displayNames[sharedByID]
			if sharedByDisplayName == "" {
				sharedByDisplayName = sharedByID
			}
			if sharedByDisplayName == "" {
				sharedByDisplayName = "Local user"
			}
			items = append(items, map[string]any{
				"meme":                   s.protectMemeForResponse(r, entry.Meme),
				"share":                  entry.Share,
				"shared_by_display_name": sharedByDisplayName,
				"url":                    s.memeShareURL(r, entry.Share, entry.Meme),
				"page_url":               s.memeShareURL(r, entry.Share, entry.Meme),
				"media_url":              s.memeShareURL(r, entry.Share, entry.Meme),
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"shares":   items,
			"total":    total,
			"offset":   offset,
			"limit":    limit,
			"has_more": offset+limit < total,
		})
		return
	}

	memeID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/admin/shares/"), "/")
	if memeID == "" || strings.Contains(memeID, "/") {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := s.managers.RevokeMemeShare(r.Context(), memeID); err != nil {
		if requestAbandoned(r, err) {
			return
		}
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "failed to revoke share", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// memeShareURL returns the public link to a shared meme's file.
func (s *Server) memeShareURL(r *http.Request, share accessor.MemeShareState, meme accessor.Meme) string {
	if share.Slug == "" {
		// A share created before links had codes keeps its signed link until
		// it is next renewed, which issues it a code.
		return s.publicOrigin(r) + "/m/" + url.PathEscape(share.MemeID) + "?share=" + url.QueryEscape(s.signMemeShare(share))
	}
	return s.publicOrigin(r) + "/s/" + url.PathEscape(share.Slug) + shareLinkExtension(meme)
}

// shareLinkExtension is the extension a /s/ link carries, so chat apps can
// tell the media type from the URL. It is picked the way a stored upload's is,
// so it is always plain lower-case letters and digits, or nothing: an original
// name like "clip.mp4 (1)" would otherwise put a space in the link, where chat
// apps cut it short. Links already handed out with such an extension still
// serve, since only the code is looked up; they are just not edge-cached.
func shareLinkExtension(meme accessor.Meme) string {
	return accessor.StoredFileExtension(meme.OriginalName, meme.ContentType)
}

// publicOrigin returns the origin shared links should use. Memes can be
// reached from a public domain (reverse-proxied Addr listener) or from the
// direct-LAN LocalAddr listener, whose Host header carries a local IP that
// is meaningless to whoever the link is shared with. When a public base URL
// is configured, every shared link uses it regardless of which listener
// served the request that created the share.
func (s *Server) publicOrigin(r *http.Request) string {
	if s.config.PublicBaseURL != "" {
		return s.config.PublicBaseURL
	}
	return requestOrigin(r)
}

func (s *Server) signMemeShare(share accessor.MemeShareState) string {
	return s.signMemeShareValues(share.MemeID, share.ExpiresAt.UTC().Unix(), share.Generation)
}

func (s *Server) signMemeShareValues(memeID string, expiresUnix, generationValue int64) string {
	expires := strconv.FormatInt(expiresUnix, 10)
	generation := strconv.FormatInt(generationValue, 10)
	payload := memeID + "\n" + expires + "\n" + generation
	mac := hmac.New(sha256.New, s.shareSecret)
	_, _ = mac.Write([]byte(payload))
	signature := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return expires + "." + generation + "." + signature
}

// validMemeShareToken checks a signed link from before share links had codes.
// The token carries its own expiry, which the signature covers; it is honoured
// until then as long as the share it was issued for is still the meme's
// current, unexpired one. Renewing a share moves the share's expiry without
// changing its generation, so the token's expiry is deliberately not required
// to equal the share's.
func (s *Server) validMemeShareToken(token string, share accessor.MemeShareState, now time.Time) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(s.shareSecret) == 0 || !share.ExpiresAt.After(now) {
		return false
	}
	expires, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || now.Unix() >= expires {
		return false
	}
	generation, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || generation != share.Generation {
		return false
	}
	expected := s.signMemeShareValues(share.MemeID, expires, generation)
	return hmac.Equal([]byte(expected), []byte(token))
}

// serveSharedMemeAsset serves a shared meme's file. A positive edgeCacheFor
// lets Cloudflare, and only Cloudflare, cache a successful response for that
// long; browsers and any other cache are always told not to store it.
func (s *Server) serveSharedMemeAsset(w http.ResponseWriter, r *http.Request, meme accessor.Meme, preview bool, edgeCacheFor time.Duration) {
	fileName := meme.StoredName
	baseDir := s.managers.UploadDir()
	contentType := strings.TrimSpace(meme.ContentType)
	downloadName := strings.TrimSpace(meme.OriginalName)
	if preview && meme.PreviewPath != "" && strings.HasPrefix(meme.PreviewPath, "/thumbnails/") {
		fileName = filepath.Base(meme.PreviewPath)
		baseDir = s.managers.ThumbnailDir()
		contentType = mime.TypeByExtension(filepath.Ext(fileName))
		downloadName = "preview" + filepath.Ext(fileName)
	}
	if strings.TrimSpace(fileName) == "" || strings.TrimSpace(baseDir) == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("X-Robots-Tag", "noindex, nofollow, noarchive")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store, max-age=0")
	if seconds := int64(edgeCacheFor / time.Second); seconds > 0 {
		// Cloudflare reads its own header ahead of Cache-Control and never
		// passes it on. It ignores every cache header when Surrogate-Control
		// is present, and CDN-Cache-Control would reach other caches.
		w.Header().Set("Cloudflare-CDN-Cache-Control", "public, max-age="+strconv.FormatInt(seconds, 10))
		w.Header().Del("CDN-Cache-Control")
		w.Header().Del("Surrogate-Control")
		w = edgeCacheOnlySuccess{w}
	} else {
		w.Header().Set("CDN-Cache-Control", "no-store")
		w.Header().Set("Cloudflare-CDN-Cache-Control", "no-store")
		w.Header().Set("Surrogate-Control", "no-store")
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Accept-Ranges", "bytes")
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	if downloadName != "" {
		if disposition := mime.FormatMediaType("inline", map[string]string{"filename": downloadName}); disposition != "" {
			w.Header().Set("Content-Disposition", disposition)
		}
	}
	w = setUntrustedAssetHeaders(w, "/uploads/"+fileName)
	if mediaType, ok := browserViewableMediaType(w.Header().Get("Content-Type")); ok {
		// Send the one type that was checked, not the stored value: a browser
		// reads the last type in a list, so `video/mp4, application/pdf`
		// would otherwise reach it as a PDF without the sandbox.
		w.Header().Set("Content-Type", mediaType)
		w.Header().Set("Content-Security-Policy", sharedMediaContentSecurityPolicy)
	}
	http.ServeFile(w, r, filepath.Join(baseDir, fileName))
}

// sharedMediaContentSecurityPolicy replaces the upload sandbox on a shared
// video, audio file or picture, so a share link opened in a browser plays in
// the browser's own player. That player is a page the browser builds around
// the file, which loads the file a second time; inside a sandboxed page that
// load fails and Chromium shows a player stuck at 0:00. Nothing on the page
// can run: default-src 'none' blocks every script, and with nosniff a media
// type is never rendered as markup. Dropping the sandbox also drops its block
// on forms and framing, so form-action, frame-ancestors and base-uri put those
// back explicitly.
const sharedMediaContentSecurityPolicy = "default-src 'none'; media-src 'self'; img-src 'self'; style-src 'unsafe-inline'; form-action 'none'; frame-ancestors 'none'; base-uri 'none'"

// browserViewableMediaType reports whether a browser opening a file of this
// type shows it in its own player or image viewer rather than as a page that
// could run script, and returns the bare, lower-case media type to send. The
// value must parse as exactly one media type: the stored type comes from the
// uploader, and anything malformed or listing several types keeps the
// sandbox. SVG is left out: it is a document and can carry script.
func browserViewableMediaType(contentType string) (string, bool) {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return "", false
	}
	if strings.HasPrefix(mediaType, "video/") || strings.HasPrefix(mediaType, "audio/") {
		return mediaType, true
	}
	switch mediaType {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/avif", "image/apng", "image/bmp":
		return mediaType, true
	}
	return "", false
}

// edgeCacheOnlySuccess withdraws an edge-cacheable header when the file server
// answers with an error, such as a file missing from disk, so Cloudflare does
// not keep serving that error for the whole cache time.
type edgeCacheOnlySuccess struct{ http.ResponseWriter }

func (w edgeCacheOnlySuccess) WriteHeader(code int) {
	if code != http.StatusOK && code != http.StatusPartialContent && code != http.StatusNotModified {
		w.Header().Set("Cloudflare-CDN-Cache-Control", "no-store")
	}
	w.ResponseWriter.WriteHeader(code)
}

// ReadFrom keeps the file server's sendfile path for the underlying writer.
func (w edgeCacheOnlySuccess) ReadFrom(src io.Reader) (int64, error) {
	return io.Copy(w.ResponseWriter, src)
}

// sharedAssetFileName is the file name on a legacy /m/<id>/media/<name> or
// /m/<id>/preview/<name> link. It keeps the original name's extension the way
// those links were issued, so they still validate; /s/ links use
// shareLinkExtension instead.
func sharedAssetFileName(meme accessor.Meme, preview bool) string {
	extension := filepath.Ext(meme.OriginalName)
	if preview && strings.HasPrefix(meme.PreviewPath, "/thumbnails/") {
		extension = filepath.Ext(meme.PreviewPath)
	}
	if extension == "" && !preview {
		if extensions, err := mime.ExtensionsByType(meme.ContentType); err == nil && len(extensions) > 0 {
			extension = extensions[0]
		}
	}
	if preview {
		return "preview" + strings.ToLower(extension)
	}
	return "shared" + strings.ToLower(extension)
}

// sharedAssetFileNameMatches reports whether name is a file name a legacy
// /m/<id>/media/<name> or /m/<id>/preview/<name> link for meme can carry. A
// preview link also keeps working under the original's extension: it was
// issued that way while the meme had no thumbnail (an animated GIF, a WebP,
// a sideways photo), and the thumbnail made since then must not break it.
func sharedAssetFileNameMatches(meme accessor.Meme, preview bool, name string) bool {
	if name == sharedAssetFileName(meme, preview) {
		return true
	}
	return preview && name == "preview"+strings.ToLower(filepath.Ext(meme.OriginalName))
}

func requestOrigin(r *http.Request) string {
	scheme := forwardedHeaderFirstValue(r.Header.Get("X-Forwarded-Proto"))
	if scheme == "" {
		if r.TLS != nil {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	// The public proxy preserves Host; arbitrary forwarded hosts are untrusted.
	host := r.Host
	return scheme + "://" + host
}

func isMemeDeepLinkPath(path string) bool {
	trimmed := strings.TrimPrefix(path, "/m/")
	return trimmed != "" && !strings.Contains(trimmed, "/")
}

func safeLocalReturnPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "//") {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || strings.ContainsAny(parsed.Path, "\\\r\n") || strings.HasPrefix(parsed.Path, "//") {
		return ""
	}
	return parsed.RequestURI()
}
