package client

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newBody(size int) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte('a' + i%26)
	}
	return b
}

func serveThrough(t *testing.T, handler http.Handler, req *http.Request) *http.Response {
	t.Helper()
	rec := httptest.NewRecorder()
	AssetCompression(handler).ServeHTTP(rec, req)
	return rec.Result()
}

func TestAssetCompressionGzipsTextAssets(t *testing.T) {
	body := newBody(4096)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(body)
	})

	req := httptest.NewRequest(http.MethodGet, "/static/app.js?h=abc", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	resp := serveThrough(t, handler, req)

	if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if resp.Header.Get("Content-Length") != "" {
		t.Fatalf("Content-Length must be dropped when the body is re-encoded")
	}
	if vary := resp.Header.Get("Vary"); !strings.Contains(strings.ToLower(vary), "accept-encoding") {
		t.Fatalf("Vary = %q, want it to include Accept-Encoding", vary)
	}

	gzr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	got, err := io.ReadAll(gzr)
	if err != nil {
		t.Fatalf("read gzip body: %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("decompressed body does not match original")
	}
}

func TestAssetCompressionNeverTouchesProtectedMedia(t *testing.T) {
	// A hostile handler that mislabels an upload as text must still not be
	// compressed: the /uploads/ and /thumbnails/ trees bypass the compressor
	// wholesale so private media can never be buffered or re-encoded here.
	for _, path := range []string{"/uploads/secret.png", "/thumbnails/secret.jpg"} {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write(newBody(8192))
		})
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		resp := serveThrough(t, handler, req)
		if resp.Header.Get("Content-Encoding") != "" {
			t.Fatalf("%s: response was compressed; protected media must bypass the compressor", path)
		}
	}
}

func TestAssetCompressionSkipsNonCompressibleAndOptOut(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		accept      string
		method      string
		rangeHeader string
		status      int
	}{
		{name: "json off the API allow-list", contentType: "application/json", accept: "gzip", method: http.MethodGet, status: 200},
		{name: "png", contentType: "image/png", accept: "gzip", method: http.MethodGet, status: 200},
		{name: "no gzip offered", contentType: "text/css", accept: "identity", method: http.MethodGet, status: 200},
		{name: "gzip disabled by q=0", contentType: "text/css", accept: "gzip;q=0", method: http.MethodGet, status: 200},
		{name: "range request", contentType: "text/css", accept: "gzip", method: http.MethodGet, rangeHeader: "bytes=0-10", status: 200},
		{name: "not modified", contentType: "text/css", accept: "gzip", method: http.MethodGet, status: 304},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				if tc.status == http.StatusOK {
					_, _ = w.Write(newBody(4096))
				}
			})
			req := httptest.NewRequest(tc.method, "/static/thing?h=1", nil)
			req.Header.Set("Accept-Encoding", tc.accept)
			if tc.rangeHeader != "" {
				req.Header.Set("Range", tc.rangeHeader)
			}
			resp := serveThrough(t, handler, req)
			if resp.Header.Get("Content-Encoding") == "gzip" {
				t.Fatalf("%s: response was gzipped but should not have been", tc.name)
			}
		})
	}
}

func TestStaticAssetHandlerMarksFingerprintedURLsImmutable(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.js"), []byte("console.log(1)"), 0o644); err != nil {
		t.Fatal(err)
	}
	handler := staticAssetHandler(dir)

	hash := assetContentHash(filepath.Join(dir, "app.js"))
	withHash := httptest.NewRecorder()
	handler.ServeHTTP(withHash, httptest.NewRequest(http.MethodGet, "/static/app.js?v=1&h="+hash, nil))
	if withHash.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", withHash.Code)
	}
	if cc := withHash.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") || !strings.Contains(cc, "private") {
		t.Fatalf("fingerprinted asset Cache-Control = %q, want private + immutable", cc)
	}

	// A fingerprint this file does not have (an old instance answering a new
	// shell's URL mid-deploy) must not pin the wrong file for a year.
	stale := httptest.NewRecorder()
	handler.ServeHTTP(stale, httptest.NewRequest(http.MethodGet, "/static/app.js?v=1&h=deadbeefdeadbeef", nil))
	if cc := stale.Header().Get("Cache-Control"); cc != "private, no-cache" {
		t.Fatalf("mismatched fingerprint Cache-Control = %q, want revalidation", cc)
	}
	versionOnly := httptest.NewRecorder()
	handler.ServeHTTP(versionOnly, httptest.NewRequest(http.MethodGet, "/static/app.js?v=1", nil))
	if cc := versionOnly.Header().Get("Cache-Control"); cc != "private, no-cache" {
		t.Fatalf("version-only URL Cache-Control = %q, want revalidation", cc)
	}

	plain := httptest.NewRecorder()
	handler.ServeHTTP(plain, httptest.NewRequest(http.MethodGet, "/static/app.js", nil))
	if cc := plain.Header().Get("Cache-Control"); cc != "private, no-cache" {
		t.Fatalf("unfingerprinted asset Cache-Control = %q, want revalidation", cc)
	}
}

// jsonOfSize answers through writeJSON, as the API handlers do, with a body
// of about size bytes.
func jsonOfSize(size int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"pad": strings.Repeat("a", max(size-12, 0))})
	})
}

// textOfSize answers with a compressible non-JSON type, to show that an API
// path off the allow-list is never compressed whatever it answers with.
func textOfSize(size int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write(newBody(size))
	})
}

func gzipGet(t *testing.T, handler http.Handler, method, target string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	return serveThrough(t, handler, req)
}

func TestAssetCompressionGzipsAllowListedJSON(t *testing.T) {
	for _, target := range []string{
		"/api/memes?limit=100&sort=newest",
		"/api/dashboard",
		"/api/tags?q=cat",
		"/api/tags/popular",
		"/api/audiobooks?limit=48",
		"/api/audiobooks/0192f1c2-0000-7000-8000-000000000001",
		"/api/audiobooks/stats/overview",
		"/api/audiobook-series",
		"/api/audiobook-series/suggestions",
		"/api/admin/dashboard",
		"/api/admin/audit-logs",
		"/api/admin/tag-hygiene?view=pairs",
		"/api/admin/storage",
		"/api/admin/user-activity",
		"/api/admin/audiobooks?page=1",
	} {
		t.Run(target, func(t *testing.T) {
			raw := httptest.NewRecorder()
			jsonOfSize(8192).ServeHTTP(raw, httptest.NewRequest(http.MethodGet, target, nil))

			resp := gzipGet(t, jsonOfSize(8192), http.MethodGet, target)
			if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
				t.Fatalf("Content-Encoding = %q, want gzip", got)
			}
			if resp.Header.Get("Content-Length") != "" {
				t.Fatal("Content-Length must be dropped when the body is re-encoded")
			}
			if vary := resp.Header.Get("Vary"); !strings.Contains(strings.ToLower(vary), "accept-encoding") {
				t.Fatalf("Vary = %q, want it to include Accept-Encoding", vary)
			}
			gzr, err := gzip.NewReader(resp.Body)
			if err != nil {
				t.Fatalf("gzip.NewReader: %v", err)
			}
			got, err := io.ReadAll(gzr)
			if err != nil {
				t.Fatalf("read gzip body: %v", err)
			}
			if !bytes.Equal(got, raw.Body.Bytes()) {
				t.Fatal("decompressed body does not match the handler's JSON")
			}
		})
	}
}

// Under about a kilobyte gzip saves next to nothing, so small JSON (the home
// tab's new-meme probe, say) goes out as it is, Content-Length intact.
func TestAssetCompressionLeavesSmallJSONAlone(t *testing.T) {
	resp := gzipGet(t, jsonOfSize(200), http.MethodGet, "/api/dashboard?probe=newest")
	if got := resp.Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, want none for a small body", got)
	}
	if resp.Header.Get("Content-Length") == "" {
		t.Fatal("an uncompressed JSON body keeps its Content-Length")
	}
}

// Everything under /api/ that is not on the allow-list bypasses the
// compressor whatever its type, the secret-bearing endpoints above all.
func TestAssetCompressionNeverCompressesAPIPathsOffTheAllowList(t *testing.T) {
	for _, target := range []string{
		"/api/admin/shares",
		"/api/admin/shares/meme-1",
		"/api/admin/migration",
		"/api/admin/migration/token",
		"/api/migration/export",
		"/api/migration/info",
		"/api/admin/backup/status",
		"/api/admin/backup/download",
		"/api/memes/random?session_id=abc",
		"/api/memes/meme-1",
		"/api/memes/meme-1/share",
		"/api/auth/session",
		"/api/users",
		"/api/audiobooks/book-1/bookmarks",
		"/api/audiobooks/book-1/progress",
		"/api/audiobooks/uploads",
		"/api/audiobooks/uploads/upload-1",
		"/api/audiobooks/stats",
	} {
		for name, handler := range map[string]http.Handler{"json": jsonOfSize(8192), "text": textOfSize(8192)} {
			t.Run(target+" "+name, func(t *testing.T) {
				resp := gzipGet(t, handler, http.MethodGet, target)
				if got := resp.Header.Get("Content-Encoding"); got != "" {
					t.Fatalf("Content-Encoding = %q, want none off the allow-list", got)
				}
			})
		}
	}
}

func TestAssetCompressionOnlyCompressesGETJSON(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			resp := gzipGet(t, jsonOfSize(8192), method, "/api/memes")
			if got := resp.Header.Get("Content-Encoding"); got != "" {
				t.Fatalf("Content-Encoding = %q, want none for %s", got, method)
			}
		})
	}
}

// A response that asks not to be transformed keeps its bytes even on an
// allow-listed path, so marking a body secret-bearing is enough on its own.
func TestAssetCompressionHonoursNoTransform(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		markSecretBearingResponse(w)
		jsonOfSize(8192).ServeHTTP(w, r)
	})
	resp := gzipGet(t, handler, http.MethodGet, "/api/memes")
	if got := resp.Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, want none for a no-transform response", got)
	}
}

// The responses that carry a live share URL, the migration token or a reel
// token tell every proxy and CDN not to re-encode them, so Cloudflare does
// not compress them on the visitor's leg either. They keep the private,
// no-store policy of every /api/ response and the CDN headers stay no-store.
func TestSecretBearingResponsesForbidTransforms(t *testing.T) {
	server, _, meme := newShareTestServer(t)
	server.backup = &portableBackup{}
	server.config.MigrationSourceEnabled = true
	routes := AssetCompression(server.Routes())

	for _, tc := range []struct {
		method, target string
		status         int
	}{
		{http.MethodPost, "/api/memes/" + meme.ID + "/share", http.StatusCreated},
		{http.MethodGet, "/api/admin/shares", http.StatusOK},
		{http.MethodGet, "/api/memes/random", http.StatusOK},
		{http.MethodPost, "/api/admin/migration/token", http.StatusOK},
	} {
		t.Run(tc.method+" "+tc.target, func(t *testing.T) {
			resp := gzipGet(t, routes, tc.method, tc.target)
			if resp.StatusCode != tc.status {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("status = %d, want %d: %s", resp.StatusCode, tc.status, body)
			}
			if got := resp.Header.Get("Cache-Control"); got != "private, no-store, max-age=0, no-transform" {
				t.Fatalf("Cache-Control = %q, want private, no-store and no-transform", got)
			}
			for _, name := range []string{"CDN-Cache-Control", "Cloudflare-CDN-Cache-Control"} {
				if got := resp.Header.Get(name); !strings.Contains(got, "no-store") {
					t.Fatalf("%s = %q, want no-store", name, got)
				}
			}
			if got := resp.Header.Get("Content-Encoding"); got != "" {
				t.Fatalf("Content-Encoding = %q, want none", got)
			}
		})
	}

	// An ordinary read keeps the plain /api/ policy and is compressed.
	resp := gzipGet(t, routes, http.MethodGet, "/api/memes")
	if got := resp.Header.Get("Cache-Control"); got != "private, no-store, max-age=0" {
		t.Fatalf("list Cache-Control = %q, want the /api/ default", got)
	}
}
