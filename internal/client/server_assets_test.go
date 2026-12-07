package client

import (
	"html"
	"image/png"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestIndexServesFreshContentVersionedAssets(t *testing.T) {
	// Use the real template to catch conflicts between hardcoded and server versions.
	template, err := os.ReadFile(filepath.Join("..", "..", "static", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	if err := os.Mkdir("static", 0755); err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join("static", name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("index.html", string(template))
	write("app.js", "first script")
	write("styles.css", "first stylesheet")
	server := &Server{}
	assetPattern := regexp.MustCompile(`(?:src|href)="(/static/(?:app\.js|styles\.css)[^"]*)"`)
	render := func(target string) map[string]*url.URL {
		t.Helper()
		recorder := httptest.NewRecorder()
		server.handleIndex(recorder, httptest.NewRequest("GET", target, nil))
		if recorder.Code != 200 {
			t.Fatalf("status = %d", recorder.Code)
		}
		if got := recorder.Header().Get("Cache-Control"); got != "no-store, max-age=0" {
			t.Fatalf("index cache policy = %q", got)
		}
		assets := map[string]*url.URL{}
		for _, match := range assetPattern.FindAllStringSubmatch(recorder.Body.String(), -1) {
			raw := html.UnescapeString(match[1])
			if strings.Count(raw, "?") != 1 {
				t.Fatalf("malformed asset URL: %q", raw)
			}
			parsed, err := url.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			if parsed.Query().Get("v") != BuildVersion() || len(parsed.Query().Get("h")) != 16 {
				t.Fatalf("missing build version or content hash: %q", raw)
			}
			assets[parsed.Path] = parsed
		}
		if len(assets) != 2 {
			t.Fatalf("found %d JS/CSS references, want 2", len(assets))
		}
		return assets
	}
	first := render("/")
	unchanged := render("/")
	for path, asset := range first {
		if unchanged[path].String() != asset.String() {
			t.Fatalf("unchanged file %s received a different asset URL", path)
		}
	}
	write("app.js", "updated script")
	write("styles.css", "updated stylesheet")
	updated := render("/")
	for path, asset := range first {
		if updated[path].Query().Get("h") == asset.Query().Get("h") {
			t.Fatalf("changed file %s retained its old cache key", path)
		}
	}
	refreshed := render("/?refresh=" + url.QueryEscape("test & reload"))
	for path, asset := range refreshed {
		if asset.Query().Get("r") != "test & reload" || asset.Query().Get("h") != updated[path].Query().Get("h") {
			t.Fatalf("refresh token broke the asset URL: %s", asset)
		}
	}
}

func TestIndexLinkPreviewImageIsAbsoluteAndPublic(t *testing.T) {
	template, err := os.ReadFile(filepath.Join("..", "..", "static", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	if err := os.Mkdir("static", 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"index.html": string(template), "app.js": "s", "styles.css": "c"} {
		if err := os.WriteFile(filepath.Join("static", name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	recorder := httptest.NewRecorder()
	(&Server{}).handleIndex(recorder, httptest.NewRequest("GET", "https://memes.example.com/", nil))
	body := recorder.Body.String()
	// /static/ requires sign-in, so crawlers must be pointed at /pwa-icons/,
	// and OpenGraph ignores relative image URLs.
	if !strings.Contains(body, `property="og:image" content="https://memes.example.com/pwa-icons/og-image.png"`) {
		t.Fatalf("og:image is not an absolute public URL: %s", body)
	}
	if strings.Contains(body, `content="/static/favicon/`) {
		t.Fatal("a preview tag still points at the sign-in protected /static/ path")
	}
}

// The shell's icons are fetched on every cold visit, so they must come from
// /pwa-icons/ (public, so Cloudflare caches them) rather than /static/ (behind
// sign-in, so private and fetched from the origin every time), must exist,
// and must be small: the brand mark used to be the 1.75 MB master logo. The
// 192 and 512 px install icons belong in the manifest, not in <link rel=icon>,
// where browsers download them for the tab.
func TestShellIconsArePublicSmallAndDeclaredAtTheirRealSize(t *testing.T) {
	staticDir := filepath.Join("..", "..", "static")
	iconDir := filepath.Join(staticDir, "favicon")
	iconRef := regexp.MustCompile(`(?:src|href|content)="(/(?:pwa-icons|static/favicon)/[^"]+)"`)
	const maxShellIconBytes = 120 << 10

	for _, page := range []string{"index.html", "access-denied.html"} {
		content, err := os.ReadFile(filepath.Join(staticDir, page))
		if err != nil {
			t.Fatal(err)
		}
		refs := iconRef.FindAllStringSubmatch(string(content), -1)
		if len(refs) == 0 {
			t.Fatalf("%s references no icons", page)
		}
		for _, ref := range refs {
			name, ok := strings.CutPrefix(ref[1], "/pwa-icons/")
			if !ok {
				t.Errorf("%s loads %s from the sign-in protected /static/ path; use /pwa-icons/", page, ref[1])
				continue
			}
			info, err := os.Stat(filepath.Join(iconDir, name))
			if err != nil {
				t.Errorf("%s references %s: %v", page, ref[1], err)
				continue
			}
			if info.Size() > maxShellIconBytes {
				t.Errorf("%s loads %s, which is %d bytes; shell icons must stay under %d", page, ref[1], info.Size(), maxShellIconBytes)
			}
		}
		for _, big := range []string{`sizes="192x192"`, `sizes="512x512"`} {
			if strings.Contains(string(content), `rel="icon" type="image/png" `+big) {
				t.Errorf("%s links the %s install icon for the tab; leave it to the manifest", page, big)
			}
		}
	}

	index, err := os.ReadFile(filepath.Join(staticDir, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	meta := func(property string) string {
		t.Helper()
		match := regexp.MustCompile(`property="` + regexp.QuoteMeta(property) + `" content="([^"]+)"`).FindSubmatch(index)
		if match == nil {
			t.Fatalf("index.html has no %s", property)
		}
		return string(match[1])
	}
	name, ok := strings.CutPrefix(meta("og:image"), "/pwa-icons/")
	if !ok {
		t.Fatalf("og:image %q is not under /pwa-icons/, which handleIndex makes absolute", meta("og:image"))
	}
	file, err := os.Open(filepath.Join(iconDir, name))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	config, err := png.DecodeConfig(file)
	if err != nil {
		t.Fatalf("og:image %s: %v", name, err)
	}
	if got, want := meta("og:image:width"), strconv.Itoa(config.Width); got != want {
		t.Errorf("og:image:width is %s, but %s is %d px wide", got, name, config.Width)
	}
	if got, want := meta("og:image:height"), strconv.Itoa(config.Height); got != want {
		t.Errorf("og:image:height is %s, but %s is %d px high", got, name, config.Height)
	}
	if !strings.Contains(string(index), `name="twitter:image" content="/pwa-icons/`+name+`"`) {
		t.Errorf("twitter:image does not use the same image as og:image (%s)", name)
	}
}
