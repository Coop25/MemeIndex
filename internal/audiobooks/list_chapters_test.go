package audiobooks

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// TestListAudiobooksCountsChaptersWithoutLoadingThem covers that the list
// reports how many chapters each book has without decoding them (they were
// most of the list's bytes), that a stored value which is not an array counts
// as none, and that GetAudiobook still returns the chapters themselves.
func TestListAudiobooksCountsChaptersWithoutLoadingThem(t *testing.T) {
	store := newTestAudiobookStore(t)
	ctx := context.Background()
	tag := "chapters-" + uuid.NewString()

	want := map[string]int{}
	for _, tc := range []struct {
		chapters string
		count    int
	}{
		{`[{"title":"One","start_seconds":0,"end_seconds":10},{"title":"Two","start_seconds":10,"end_seconds":20},{"title":"Three","start_seconds":20,"end_seconds":30}]`, 3},
		{`[]`, 0},
		{`null`, 0},
	} {
		id, _ := insertTestAudiobook(t, store, 30)
		if _, err := store.pool.Exec(ctx, `UPDATE audiobooks SET chapters = $2::jsonb WHERE id = $1`, id, tc.chapters); err != nil {
			t.Fatalf("set chapters: %v", err)
		}
		if _, err := store.ReplaceAudiobookTags(ctx, id, []string{tag}); err != nil {
			t.Fatalf("tag book: %v", err)
		}
		want[id] = tc.count
	}

	items, err := store.ListAudiobooks(ctx, "", ListFilter{Tag: tag})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(items) != len(want) {
		t.Fatalf("listed %d books, want %d", len(items), len(want))
	}
	for _, item := range items {
		if item.ChapterCount != want[item.ID] {
			t.Errorf("%s: ChapterCount = %d, want %d", item.ID, item.ChapterCount, want[item.ID])
		}
		if item.Chapters != nil {
			t.Errorf("%s: the list loaded %d chapters, want none", item.ID, len(item.Chapters))
		}
		record, err := store.GetAudiobook(ctx, item.ID)
		if err != nil {
			t.Fatalf("get %s: %v", item.ID, err)
		}
		if len(record.Chapters) != want[item.ID] {
			t.Errorf("%s: GetAudiobook returned %d chapters, want %d", item.ID, len(record.Chapters), want[item.ID])
		}
	}
}
