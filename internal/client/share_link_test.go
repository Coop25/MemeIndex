package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"memeindex/internal/accessor"
)

var shareFileLinkPath = regexp.MustCompile(`^/s/[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[0-9a-f]{4}-[0-9a-f]{12}\.png$`)

func getShareLink(server *Server, target string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	server.handleShareLink(recorder, httptest.NewRequest(http.MethodGet, target, nil))
	return recorder
}

func TestCreateMemeShareReturnsStableFileLink(t *testing.T) {
	server, _, meme := newShareTestServer(t)
	create := func() map[string]any {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "https://memes.example.com/api/memes/"+meme.ID+"/share", nil)
		// An untrusted forwarded host must not end up in the link.
		request.Header.Set("X-Forwarded-Host", "evil.example.com")
		server.createMemeShare(recorder, request, meme.ID)
		if recorder.Code != http.StatusCreated {
			t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		return payload
	}
	first := create()
	second := create()
	link, _ := first["url"].(string)
	if link != second["url"] {
		t.Fatalf("active share link changed: %q != %q", link, second["url"])
	}
	parsed, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Host != "memes.example.com" || !shareFileLinkPath.MatchString(parsed.Path) || parsed.RawQuery != "" {
		t.Fatalf("share link = %q, want a bare /s/<uuid>.png link", link)
	}
	if first["page_url"] != link || first["media_url"] != link {
		t.Fatalf("page_url and media_url must match url: %v", first)
	}
	expires, err := time.Parse(time.RFC3339Nano, first["expires_at"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if left := time.Until(expires); left < 364*24*time.Hour || left > 366*24*time.Hour {
		t.Fatalf("share lasts %v, want about a year", left)
	}
}

// Discord unfurls a link with Discordbot but its media proxy re-fetches it
// later under a different User-Agent. Every client must get the same file.
func TestShareLinkServesFileToEveryUserAgent(t *testing.T) {
	server, store, meme := newShareTestServer(t)
	now := time.Now().UTC()
	share, err := store.GetOrCreateMemeShare(context.Background(), meme.ID, "admin-1", now, now.Add(memeShareLifetime))
	if err != nil {
		t.Fatal(err)
	}
	if share.Slug == "" {
		t.Fatal("new share has no link code")
	}
	for _, userAgent := range []string{
		"Mozilla/5.0 (compatible; Discordbot/2.0; +https://discordapp.com)",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10.11; rv:92.0) Gecko/20100101 Firefox/92.0",
		"Mozilla/5.0 Chrome/140.0.0.0 Safari/537.36",
	} {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "https://memes.example.com/s/"+share.Slug+".png", nil)
		request.Header.Set("User-Agent", userAgent)
		server.handleShareLink(recorder, request)
		if recorder.Code != http.StatusOK || recorder.Header().Get("Content-Type") != "image/png" || recorder.Body.String() != "test image bytes" {
			t.Fatalf("%s: status = %d, content-type = %q, body = %q", userAgent, recorder.Code, recorder.Header().Get("Content-Type"), recorder.Body.String())
		}
		if recorder.Header().Get("Accept-Ranges") != "bytes" {
			t.Fatalf("%s: shared file does not advertise range support", userAgent)
		}
		if got := recorder.Header().Get("Cache-Control"); got != "no-store, max-age=0" {
			t.Fatalf("%s: Cache-Control = %q", userAgent, got)
		}
	}

	// The extension is cosmetic: the code alone identifies the share.
	if recorder := getShareLink(server, "https://memes.example.com/s/"+share.Slug); recorder.Code != http.StatusOK {
		t.Fatalf("link without extension status = %d", recorder.Code)
	}
	for _, target := range []string{
		"https://memes.example.com/s/00000000-0000-4000-8000-000000000000.png",
		"https://memes.example.com/s/" + meme.ID + ".png",
		"https://memes.example.com/s/" + share.Slug + "/extra.png",
		"https://memes.example.com/s/",
	} {
		if recorder := getShareLink(server, target); recorder.Code != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404", target, recorder.Code)
		}
	}
	recorder := httptest.NewRecorder()
	server.handleShareLink(recorder, httptest.NewRequest(http.MethodPost, "https://memes.example.com/s/"+share.Slug+".png", nil))
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d", recorder.Code)
	}
}

// A browser shows a shared video, audio file or picture in a player page of
// its own that loads the file again, which fails inside a sandboxed page, so
// those types drop the sandbox but still allow no script. Anything a browser
// could render as a document keeps the sandbox.
func TestShareLinkLetsBrowsersPlaySharedMedia(t *testing.T) {
	server, store, png := newShareTestServer(t)
	create := func(name, contentType, body string) accessor.Meme {
		t.Helper()
		meme, err := store.Create(context.Background(), accessor.CreateInput{File: strings.NewReader(body), Filename: name, ContentType: contentType})
		if err != nil {
			t.Fatal(err)
		}
		return meme
	}
	for _, tc := range []struct {
		meme     accessor.Meme
		playable bool
	}{
		{png, true},
		{create("clip.mp4", "video/mp4", "video bytes"), true},
		{create("clip.mov", "video/quicktime", "quicktime bytes"), true},
		{create("song.mp3", "audio/mpeg", "audio bytes"), true},
		{create("pic.webp", "image/webp", "webp bytes"), true},
		{create("drawing.svg", "image/svg+xml", "<svg xmlns='http://www.w3.org/2000/svg'/>"), false},
		{create("page.mp4", "text/html", "<script>alert(1)</script>"), false},
		{create("blob.bin", "application/octet-stream", "opaque bytes"), false},
		// The stored type comes from the uploader. Browsers read the last
		// type in a list, so one that starts with video/ but ends with
		// something else must not lose the sandbox.
		{create("listed.mp4", "video/mp4, application/pdf", "pdf bytes"), false},
		{create("bad-param.mp4", "video/mp4; codecs", "bad-param video bytes"), false},
		{create("codecs.mp4", `video/mp4; codecs="avc1.42E01E"`, "codecs video bytes"), true},
	} {
		now := time.Now().UTC()
		share, err := store.GetOrCreateMemeShare(context.Background(), tc.meme.ID, "admin-1", now, now.Add(memeShareLifetime))
		if err != nil {
			t.Fatal(err)
		}
		recorder := getShareLink(server, "https://memes.example.com/s/"+share.Slug+filepath.Ext(tc.meme.OriginalName))
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s: status = %d", tc.meme.OriginalName, recorder.Code)
		}
		csp := recorder.Header().Get("Content-Security-Policy")
		if tc.playable {
			if csp != sharedMediaContentSecurityPolicy {
				t.Fatalf("%s: Content-Security-Policy = %q, want %q", tc.meme.OriginalName, csp, sharedMediaContentSecurityPolicy)
			}
			if got := recorder.Header().Get("Content-Disposition"); !strings.HasPrefix(got, "inline") {
				t.Fatalf("%s: Content-Disposition = %q, want inline", tc.meme.OriginalName, got)
			}
			// The browser gets exactly the one type that was checked.
			if got := recorder.Header().Get("Content-Type"); strings.ContainsAny(got, ",;") || got == "" {
				t.Fatalf("%s: Content-Type = %q, want a single bare media type", tc.meme.OriginalName, got)
			}
		} else if !strings.HasPrefix(csp, "sandbox") {
			t.Fatalf("%s: Content-Security-Policy = %q, want the upload sandbox", tc.meme.OriginalName, csp)
		}
		if got := recorder.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("%s: X-Content-Type-Options = %q", tc.meme.OriginalName, got)
		}
	}
	for _, directive := range []string{"default-src 'none'", "media-src 'self'", "img-src 'self'", "form-action 'none'", "frame-ancestors 'none'", "base-uri 'none'"} {
		if !strings.Contains(sharedMediaContentSecurityPolicy, directive) {
			t.Fatalf("shared media policy %q is missing %q", sharedMediaContentSecurityPolicy, directive)
		}
	}
	if strings.Contains(sharedMediaContentSecurityPolicy, "script-src") {
		t.Fatalf("shared media policy %q must not allow any script", sharedMediaContentSecurityPolicy)
	}
}

// Cloudflare may keep the file at its edge for a day, so a revoked or deleted
// meme can go on loading from Cloudflare for up to that long. Only the exact
// link the app hands out is cacheable; browsers and every other cache are
// still told not to store it.
func TestShareLinkLetsCloudflareCacheTheOfficialLinkForADay(t *testing.T) {
	server, store, meme := newShareTestServer(t)
	now := time.Now().UTC()
	share, err := store.GetOrCreateMemeShare(context.Background(), meme.ID, "admin-1", now, now.Add(memeShareLifetime))
	if err != nil {
		t.Fatal(err)
	}
	official := "https://memes.example.com/s/" + share.Slug + ".png"

	recorder := getShareLink(server, official)
	if recorder.Code != http.StatusOK {
		t.Fatalf("official link status = %d", recorder.Code)
	}
	if got := recorder.Header().Get("Cloudflare-CDN-Cache-Control"); got != "public, max-age=86400" {
		t.Fatalf("Cloudflare-CDN-Cache-Control = %q, want a day at the edge", got)
	}
	if got := recorder.Header().Get("Cache-Control"); got != "no-store, max-age=0" {
		t.Fatalf("Cache-Control = %q, browsers must not keep the file", got)
	}
	// Cloudflare ignores the other cache headers when Surrogate-Control is
	// present, and the generic CDN header is passed on to other caches.
	for _, name := range []string{"Surrogate-Control", "CDN-Cache-Control"} {
		if got := recorder.Header().Get(name); got != "" {
			t.Fatalf("%s = %q on a cacheable response", name, got)
		}
	}

	assertNotEdgeCached := func(label string, recorder *httptest.ResponseRecorder) {
		t.Helper()
		if got := recorder.Header().Get("Cloudflare-CDN-Cache-Control"); got != "no-store" {
			t.Fatalf("%s: Cloudflare-CDN-Cache-Control = %q, want no-store", label, got)
		}
	}
	// Other spellings of the same link would each be a separate cache entry.
	for _, target := range []string{
		"https://memes.example.com/s/" + share.Slug,
		"https://memes.example.com/s/" + share.Slug + ".gif",
		"https://memes.example.com/s/" + share.Slug + ".PNG",
		official + "?v=2",
	} {
		recorder := getShareLink(server, target)
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s: status = %d", target, recorder.Code)
		}
		assertNotEdgeCached(target, recorder)
	}
	assertNotEdgeCached("unknown code", getShareLink(server, "https://memes.example.com/s/00000000-0000-4000-8000-000000000000.png"))

	legacy := httptest.NewRecorder()
	server.handleMemeLink(legacy, httptest.NewRequest(http.MethodGet, "https://memes.example.com/m/"+meme.ID+"?share="+url.QueryEscape(server.signMemeShare(share)), nil))
	if legacy.Code != http.StatusOK {
		t.Fatalf("legacy link status = %d", legacy.Code)
	}
	assertNotEdgeCached("legacy signed link", legacy)

	if err := store.RevokeMemeShare(context.Background(), meme.ID); err != nil {
		t.Fatal(err)
	}
	revoked := getShareLink(server, official)
	if revoked.Code != http.StatusFound {
		t.Fatalf("revoked link status = %d", revoked.Code)
	}
	assertNotEdgeCached("revoked link redirect", revoked)
}

// A share link's extension comes from the original filename, which can hold
// anything. The link must still be clean, so chat apps do not cut it at a
// space, and the edge cache must accept exactly that link. A link handed out
// before this, with the odd spelling, must still serve, and legacy /m/ media
// links keep validating against the name they were issued with.
func TestShareLinkExtensionIsCleanForHostileOriginalNames(t *testing.T) {
	server, store, _ := newShareTestServer(t)
	cleanShareLink := regexp.MustCompile(`^https://memes\.example\.com/s/[0-9a-f-]{36}(\.[a-z0-9]{1,10})?$`)
	for _, tc := range []struct {
		name, contentType, wantExt, oldSpelling string
	}{
		{"clip.mp4 (1)", "video/mp4", ".mp4", ".mp4 (1)"},
		{"pic.png?x=1", "image/png", ".png", ".png?x=1"},
		{"photo.JPG#frag", "image/jpeg", ".jpg", ".jpg#frag"},
		{"song.mp3%20", "audio/mpeg", ".mp3", ".mp3%20"},
		{"notes.weird ext", "application/octet-stream", "", ".weird ext"},
	} {
		meme, err := store.Create(context.Background(), accessor.CreateInput{File: strings.NewReader("bytes of " + tc.name), Filename: tc.name, ContentType: tc.contentType})
		if err != nil {
			t.Fatal(err)
		}
		link := createShareLink(t, server, meme)
		parsed, err := url.Parse(link)
		if err != nil {
			t.Fatalf("%q: link %q does not parse: %v", tc.name, link, err)
		}
		slug := strings.TrimSuffix(strings.TrimPrefix(parsed.Path, "/s/"), tc.wantExt)
		if parsed.RawQuery != "" || parsed.Fragment != "" || parsed.EscapedPath() != "/s/"+slug+tc.wantExt || len(slug) != shareSlugLength {
			t.Fatalf("%q: share link = %q, want /s/<code>%s", tc.name, link, tc.wantExt)
		}
		if !cleanShareLink.MatchString(link) {
			t.Fatalf("%q: share link %q carries characters a chat app may cut it at", tc.name, link)
		}

		recorder := getShareLink(server, link)
		if recorder.Code != http.StatusOK || recorder.Body.String() != "bytes of "+tc.name {
			t.Fatalf("%q: link status = %d, body = %q", tc.name, recorder.Code, recorder.Body.String())
		}
		if got := recorder.Header().Get("Cloudflare-CDN-Cache-Control"); got != "public, max-age=86400" {
			t.Fatalf("%q: Cloudflare-CDN-Cache-Control = %q, the link handed out must be edge-cacheable", tc.name, got)
		}

		// The spelling a link carried before still finds the share, but is
		// not the link handed out now, so it is not cached at the edge.
		old := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "https://memes.example.com/s/"+slug, nil)
		request.URL.Path += tc.oldSpelling
		request.URL.RawPath = ""
		request.URL.RawQuery = ""
		server.handleShareLink(old, request)
		if old.Code != http.StatusOK || old.Body.String() != "bytes of "+tc.name {
			t.Fatalf("%q: old link status = %d", tc.name, old.Code)
		}
		if got := old.Header().Get("Cloudflare-CDN-Cache-Control"); got != "no-store" {
			t.Fatalf("%q: old link Cloudflare-CDN-Cache-Control = %q, want no-store", tc.name, got)
		}
	}
}

// The legacy /m/<id>/media/<name> links were issued with the original name's
// extension as-is, odd characters included, and must keep validating.
func TestLegacyMediaLinkKeepsTheOriginalExtension(t *testing.T) {
	server, store, _ := newShareTestServer(t)
	meme, err := store.Create(context.Background(), accessor.CreateInput{File: strings.NewReader("clip bytes"), Filename: "clip.MP4 (1)", ContentType: "video/mp4"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	share, err := store.GetOrCreateMemeShare(context.Background(), meme.ID, "admin-1", now, now.Add(30*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	token := url.QueryEscape(server.signMemeShare(share))
	get := func(name string) int {
		recorder := httptest.NewRecorder()
		server.handleMemeLink(recorder, httptest.NewRequest(http.MethodGet, "https://memes.example.com/m/"+meme.ID+"/media/"+url.PathEscape(name)+"?share="+token, nil))
		return recorder.Code
	}
	if code := get("shared.mp4 (1)"); code != http.StatusOK {
		t.Fatalf("legacy media link status = %d, want 200", code)
	}
	if code := get("shared.mp4"); code != http.StatusNotFound {
		t.Fatalf("legacy media link with another name status = %d, want 404", code)
	}
}

// A legacy preview link for a GIF (or WebP, or sideways photo) was issued as
// preview.<original extension> while the original was its own preview. Now
// that such memes get a JPEG thumbnail, that link must keep validating next
// to the preview.jpg spelling, and nothing else may.
func TestLegacyPreviewLinkSurvivesANewThumbnail(t *testing.T) {
	meme := accessor.Meme{
		OriginalName: "dance.GIF",
		ContentType:  "image/gif",
		FilePath:     "/uploads/0190a5b0-0000-7000-8000-000000000001.gif",
		PreviewPath:  "/thumbnails/0190a5b0-0000-7000-8000-000000000001.jpg",
	}
	for _, tc := range []struct {
		preview bool
		name    string
		want    bool
	}{
		{true, "preview.jpg", true},
		{true, "preview.gif", true},
		{true, "preview.png", false},
		{true, "shared.gif", false},
		{false, "shared.gif", true},
		{false, "shared.jpg", false},
		{false, "preview.gif", false},
	} {
		if got := sharedAssetFileNameMatches(meme, tc.preview, tc.name); got != tc.want {
			t.Errorf("sharedAssetFileNameMatches(preview=%v, %q) = %v, want %v", tc.preview, tc.name, got, tc.want)
		}
	}
}

// A share close to its expiry must not outlive it at the edge.
func TestShareLinkEdgeCacheNeverOutlivesTheShare(t *testing.T) {
	server, store, meme := newShareTestServer(t)
	now := time.Now().UTC()
	share, err := store.GetOrCreateMemeShare(context.Background(), meme.ID, "admin-1", now, now.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	recorder := getShareLink(server, "https://memes.example.com/s/"+share.Slug+".png")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	header := recorder.Header().Get("Cloudflare-CDN-Cache-Control")
	maxAge, found := strings.CutPrefix(header, "public, max-age=")
	if !found {
		t.Fatalf("Cloudflare-CDN-Cache-Control = %q", header)
	}
	seconds, err := strconv.Atoi(maxAge)
	if err != nil || seconds <= 0 || seconds > 2*60*60 || seconds < 2*60*60-60 {
		t.Fatalf("max-age = %q, want about two hours and never past the share's expiry", maxAge)
	}
}

// An error from the file server, such as the file being gone from disk, must
// not be cached at the edge for a day.
func TestShareLinkErrorIsNotEdgeCached(t *testing.T) {
	server, store, meme := newShareTestServer(t)
	now := time.Now().UTC()
	share, err := store.GetOrCreateMemeShare(context.Background(), meme.ID, "admin-1", now, now.Add(memeShareLifetime))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(server.managers.UploadDir(), meme.StoredName)); err != nil {
		t.Fatal(err)
	}
	recorder := getShareLink(server, "https://memes.example.com/s/"+share.Slug+".png")
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 for a missing file", recorder.Code)
	}
	if got := recorder.Header().Get("Cloudflare-CDN-Cache-Control"); got != "no-store" {
		t.Fatalf("Cloudflare-CDN-Cache-Control = %q on an error", got)
	}
}

func TestDeadShareLinkRedirectsToMemeAndNeverRevives(t *testing.T) {
	server, store, meme := newShareTestServer(t)
	now := time.Now().UTC()
	assertRedirectsToMeme := func(label, slug string) {
		t.Helper()
		recorder := getShareLink(server, "https://memes.example.com/s/"+slug+".png")
		if recorder.Code != http.StatusFound || recorder.Header().Get("Location") != "/m/"+meme.ID {
			t.Fatalf("%s: status = %d, location = %q", label, recorder.Code, recorder.Header().Get("Location"))
		}
		if recorder.Body.String() == "test image bytes" {
			t.Fatalf("%s: dead link served the file", label)
		}
	}

	// A share that has run past its expiry.
	expired, err := store.GetOrCreateMemeShare(context.Background(), meme.ID, "admin-1", now.Add(-2*time.Hour), now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	assertRedirectsToMeme("expired", expired.Slug)

	// Sharing again issues a new link; the old one stays dead.
	second, err := store.GetOrCreateMemeShare(context.Background(), meme.ID, "admin-1", now, now.Add(memeShareLifetime))
	if err != nil {
		t.Fatal(err)
	}
	if second.Slug == "" || second.Slug == expired.Slug {
		t.Fatalf("re-share reused the dead link code %q", second.Slug)
	}
	if recorder := getShareLink(server, "https://memes.example.com/s/"+second.Slug+".png"); recorder.Code != http.StatusOK {
		t.Fatalf("new link status = %d", recorder.Code)
	}
	assertRedirectsToMeme("expired after re-share", expired.Slug)

	// Renewing an active share keeps its link and moves the expiry.
	renewed, err := store.GetOrCreateMemeShare(context.Background(), meme.ID, "someone-else", now.Add(time.Minute), now.Add(2*memeShareLifetime))
	if err != nil {
		t.Fatal(err)
	}
	if renewed.Slug != second.Slug || renewed.Generation != second.Generation || !renewed.ExpiresAt.After(second.ExpiresAt) {
		t.Fatalf("renewal changed the link or did not extend it: %+v -> %+v", second, renewed)
	}
	if renewed.SharedByUserID != "admin-1" {
		t.Fatalf("renewal reassigned the share to %q", renewed.SharedByUserID)
	}

	if err := store.RevokeMemeShare(context.Background(), meme.ID); err != nil {
		t.Fatal(err)
	}
	assertRedirectsToMeme("revoked", second.Slug)

	third, err := store.GetOrCreateMemeShare(context.Background(), meme.ID, "admin-1", now, now.Add(memeShareLifetime))
	if err != nil {
		t.Fatal(err)
	}
	if third.Slug == second.Slug || third.Slug == expired.Slug {
		t.Fatal("share after revoke reused an old link code")
	}
	assertRedirectsToMeme("revoked after re-share", second.Slug)
}

// Links issued before share links had codes carry a signed token. While valid
// they now serve the file directly, like the newer links.
func TestLegacySignedLinkServesFileUntilRevoked(t *testing.T) {
	server, store, meme := newShareTestServer(t)
	now := time.Now().UTC()
	share, err := store.GetOrCreateMemeShare(context.Background(), meme.ID, "admin-1", now, now.Add(30*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	token := url.QueryEscape(server.signMemeShare(share))
	get := func(suffix string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		server.handleMemeLink(recorder, httptest.NewRequest(http.MethodGet, "https://memes.example.com/m/"+meme.ID+suffix+"?share="+token, nil))
		return recorder
	}
	assertServesFile := func(label string) {
		t.Helper()
		for _, suffix := range []string{"", "/media/shared.png"} {
			recorder := get(suffix)
			if recorder.Code != http.StatusOK || recorder.Header().Get("Content-Type") != "image/png" || recorder.Body.String() != "test image bytes" {
				t.Fatalf("%s %q: status = %d, content-type = %q", label, suffix, recorder.Code, recorder.Header().Get("Content-Type"))
			}
			if recorder.Header().Get("Accept-Ranges") != "bytes" {
				t.Fatalf("%s %q: no range support", label, suffix)
			}
		}
	}
	assertServesFile("active")

	// Renewing the share moves its expiry; the old token must survive that.
	if _, err := store.GetOrCreateMemeShare(context.Background(), meme.ID, "admin-1", now.Add(time.Minute), now.Add(memeShareLifetime)); err != nil {
		t.Fatal(err)
	}
	assertServesFile("renewed")

	if err := store.RevokeMemeShare(context.Background(), meme.ID); err != nil {
		t.Fatal(err)
	}
	if recorder := get(""); recorder.Code != http.StatusFound || recorder.Header().Get("Location") != "/m/"+meme.ID {
		t.Fatalf("revoked link status = %d, location = %q", recorder.Code, recorder.Header().Get("Location"))
	}
	if recorder := get("/media"); recorder.Code != http.StatusNotFound {
		t.Fatalf("revoked media status = %d", recorder.Code)
	}
}

func TestLegacyTokenIsNotHonouredPastItsOwnExpiry(t *testing.T) {
	server, store, meme := newShareTestServer(t)
	now := time.Now().UTC()
	share, err := store.GetOrCreateMemeShare(context.Background(), meme.ID, "admin-1", now.Add(-time.Hour), now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	token := server.signMemeShare(share)
	renewed, err := store.GetOrCreateMemeShare(context.Background(), meme.ID, "admin-1", now, now.Add(memeShareLifetime))
	if err != nil {
		t.Fatal(err)
	}
	if !server.validMemeShareToken(token, renewed, now) {
		t.Fatal("token rejected before its own expiry")
	}
	if server.validMemeShareToken(token, renewed, now.Add(2*time.Minute)) {
		t.Fatal("token outlived the expiry it was signed with")
	}
}

func TestRequestLogOmitsShareLinkCodes(t *testing.T) {
	if got := loggedRequestPath("/s/7c9e6679-7425-40de-944b-e07fc1f90ae7.png"); got != "/s/[share link]" {
		t.Fatalf("share link code reached the log: %q", got)
	}
	for _, path := range []string{"/", "/m/abc", "/static/app.js", "/share-target"} {
		if got := loggedRequestPath(path); got != path {
			t.Fatalf("loggedRequestPath(%q) = %q", path, got)
		}
	}
}
