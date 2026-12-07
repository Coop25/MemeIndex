package client

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// getAudiobookMedia requests target through the real routes, signed in as
// ts's session unless token is "-" (no session at all).
func getAudiobookMedia(t *testing.T, ts *storageTestServer, token, target string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "https://example.com"+target, nil)
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	if token != "-" {
		cookies := httptest.NewRecorder()
		ts.s.auth.setSessionCookie(cookies, r, token, time.Now().Add(time.Hour))
		r.AddCookie(cookies.Result().Cookies()[0])
	}
	w := httptest.NewRecorder()
	ts.s.Routes().ServeHTTP(w, r)
	return w
}

// Audiobook files may be kept by the listener's own browser, as meme files
// are, as long as it asks the server (and so re-runs the session and
// visibility checks) before every reuse. Shared caches and refusals stay
// no-store.
func TestAudiobookMediaRevalidatesInsteadOfRedownloading(t *testing.T) {
	ts, store := libraryTestServer(t)
	ctx := context.Background()
	id := insertActivityBook(t, store, "Cached", "", "[]", "")
	tagged := insertActivityBook(t, store, "Tagged", "", "[]", "")
	forKids := insertActivityBook(t, store, "For kids", "", "[]", "")

	content := bytes.Repeat([]byte("0123456789abcdef"), 256)
	path := filepath.Join(t.TempDir(), "book.m4b")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	modTime := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Pool().Exec(ctx, `UPDATE audiobooks SET storage_path = $2, mime_type = 'audio/mp4', size_bytes = $3 WHERE id = ANY($1)`,
		[]string{id, tagged, forKids}, path, len(content)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReplaceAudiobookTags(ctx, tagged, []string{"grown-ups"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReplaceAudiobookTags(ctx, forKids, []string{"kids"}); err != nil {
		t.Fatal(err)
	}
	target := "/audiobook-media/" + id

	first := getAudiobookMedia(t, ts, ts.token, target, nil)
	if first.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", first.Code, first.Body.String())
	}
	if !bytes.Equal(first.Body.Bytes(), content) {
		t.Fatal("first response is not the file")
	}
	if got := first.Header().Get("Cache-Control"); got != "private, no-cache" {
		t.Fatalf("Cache-Control = %q, want a revalidated private cache", got)
	}
	if got := first.Header().Get("Pragma"); got != "" {
		t.Fatalf("Pragma = %q, want it dropped with no-store", got)
	}
	for _, name := range []string{"CDN-Cache-Control", "Cloudflare-CDN-Cache-Control"} {
		if got := first.Header().Get(name); !strings.Contains(got, "no-store") {
			t.Fatalf("%s = %q, a shared cache must still never store the file", name, got)
		}
	}
	lastModified := first.Header().Get("Last-Modified")
	if lastModified != modTime.UTC().Format(http.TimeFormat) {
		t.Fatalf("Last-Modified = %q, want the file's mtime", lastModified)
	}

	again := getAudiobookMedia(t, ts, ts.token, target, map[string]string{"If-Modified-Since": lastModified})
	if again.Code != http.StatusNotModified {
		t.Fatalf("revalidation status = %d, want 304", again.Code)
	}
	if again.Body.Len() != 0 {
		t.Fatalf("revalidation re-sent %d bytes", again.Body.Len())
	}
	if got := again.Header().Get("Cache-Control"); got != "private, no-cache" {
		t.Fatalf("304 Cache-Control = %q", got)
	}

	// A cached range is resumed only while the file is unchanged; once its
	// Last-Modified moves on, If-Range gets the whole new file instead.
	resumed := getAudiobookMedia(t, ts, ts.token, target, map[string]string{"Range": "bytes=100-199", "If-Range": lastModified})
	if resumed.Code != http.StatusPartialContent || !bytes.Equal(resumed.Body.Bytes(), content[100:200]) {
		t.Fatalf("If-Range with the current date: status %d, %d bytes, want the 206 range", resumed.Code, resumed.Body.Len())
	}
	stale := modTime.Add(-time.Hour).UTC().Format(http.TimeFormat)
	replaced := getAudiobookMedia(t, ts, ts.token, target, map[string]string{"Range": "bytes=100-199", "If-Range": stale})
	if replaced.Code != http.StatusOK || !bytes.Equal(replaced.Body.Bytes(), content) {
		t.Fatalf("If-Range with an old date: status %d, %d bytes, want the whole file", replaced.Code, replaced.Body.Len())
	}

	// Refusals keep no-store: no session, an unknown book, and a book a
	// tag-restricted account may not see.
	restricted := newAuthService(DiscordAuthConfig{ClientID: "c", ClientSecret: "s", RedirectURL: "https://example.com/auth/callback", SessionSecret: "test"},
		&securityUsers{permissions: authPermissions{CanViewAudiobooks: true, AudiobookTagRestriction: []string{"kids"}}})
	restrictedToken, err := restricted.issueSessionToken(authSession{UserID: "child", SessionVersion: 1, ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	// The restricted session itself works: a book it may see is served.
	admin := ts.s.auth
	ts.s.auth = restricted
	if w := getAudiobookMedia(t, ts, restrictedToken, "/audiobook-media/"+forKids, nil); w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("visible book for the restricted account: status %d, Cache-Control %q", w.Code, w.Header().Get("Cache-Control"))
	}
	ts.s.auth = admin
	for _, refusal := range []struct {
		name, token, target string
		auth                *authService
	}{
		{"no session", "-", target, ts.s.auth},
		{"unknown book", ts.token, "/audiobook-media/no-such-book", ts.s.auth},
		{"hidden by tag restriction", restrictedToken, "/audiobook-media/" + tagged, restricted},
	} {
		t.Run(refusal.name, func(t *testing.T) {
			ts.s.auth = refusal.auth
			w := getAudiobookMedia(t, ts, refusal.token, refusal.target, nil)
			if w.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", w.Code)
			}
			if got := w.Header().Get("Cache-Control"); got != "private, no-store, max-age=0" {
				t.Fatalf("refusal Cache-Control = %q, want no-store", got)
			}
		})
	}
}
