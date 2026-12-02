package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
)

// Every form of the audiobook list leaves chapters out and says only how many
// there are; the single-book endpoint, which the player fetches when a book
// opens, still returns them in full.
func TestAudiobookListOmitsChaptersButDetailKeepsThem(t *testing.T) {
	ts, store := libraryTestServer(t)
	ctx := context.Background()
	series, err := store.CreateSeries(ctx, "Saga", "u-admin")
	if err != nil {
		t.Fatal(err)
	}
	chaptered := insertActivityBook(t, store, "Chaptered", "", `[{"title":"One","start_seconds":0,"end_seconds":30},{"title":"Two","start_seconds":30,"end_seconds":60}]`, series.ID)
	bare := insertActivityBook(t, store, "Bare", "", "[]", series.ID)
	wantCount := map[string]float64{chaptered: 2, bare: 0}
	if err := store.SaveProgress(ctx, chaptered, "admin", 10); err != nil {
		t.Fatal(err)
	}

	for _, query := range []string{"", "?limit=1", "?limit=1&offset=1", "?series_id=" + url.QueryEscape(series.ID), "?q=chaptered", "?filter=started"} {
		t.Run("list"+query, func(t *testing.T) {
			w := ts.do(t, http.MethodGet, "/api/audiobooks"+query, "")
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", w.Code, w.Body.String())
			}
			var body struct {
				Audiobooks []map[string]any `json:"audiobooks"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if len(body.Audiobooks) == 0 {
				t.Fatal("the list is empty, so its shape was not checked")
			}
			for _, item := range body.Audiobooks {
				id, _ := item["id"].(string)
				if _, ok := item["chapters"]; ok {
					t.Errorf("%s: list entry carries chapters", id)
				}
				if got, ok := item["chapter_count"].(float64); !ok || got != wantCount[id] {
					t.Errorf("%s: chapter_count = %v, want %v", id, item["chapter_count"], wantCount[id])
				}
			}
		})
	}

	w := ts.do(t, http.MethodGet, "/api/audiobooks/"+chaptered, "")
	if w.Code != http.StatusOK {
		t.Fatalf("detail status = %d: %s", w.Code, w.Body.String())
	}
	var detail struct {
		ChapterCount int `json:"chapter_count"`
		Chapters     []struct {
			Title        string  `json:"title"`
			StartSeconds float64 `json:"start_seconds"`
		} `json:"chapters"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.ChapterCount != 2 || len(detail.Chapters) != 2 || detail.Chapters[1].Title != "Two" || detail.Chapters[1].StartSeconds != 30 {
		t.Fatalf("detail = %+v, want both chapters", detail)
	}
}
