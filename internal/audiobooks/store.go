package audiobooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"memeindex/internal/accessor"
	"memeindex/internal/dbschema"
)

// ErrUploadNotFound is returned when an upload session id does not
// exist, has already been finalized/aborted, or belongs to a different user.
var ErrUploadNotFound = errors.New("audiobook upload not found")

// ErrNotFound is returned when a finished audiobook id does not exist.
var ErrNotFound = errors.New("audiobook not found")

// ErrBookmarkNotFound is returned when a bookmark id does not exist
// or belongs to a different user.
var ErrBookmarkNotFound = errors.New("audiobook bookmark not found")

// ErrSeriesNotFound is returned when a series id does not exist.
var ErrSeriesNotFound = errors.New("audiobook series not found")

// ErrSeriesNameTaken is returned when creating or renaming a series
// to a name (case-insensitive) that another series already has.
var ErrSeriesNameTaken = errors.New("audiobook series name already in use")

// ErrDuplicateTitle is returned by CompleteUpload when the library
// already has an audiobook with the same title (case-insensitive).
var ErrDuplicateTitle = errors.New("an audiobook with this title already exists")

// ErrNotAudio is returned by CompleteUpload when the uploaded bytes
// are recognisably not an audio file (markup, plain text, images, ...).
var ErrNotAudio = errors.New("that file is not an audio file")

// ErrUploadIncomplete is returned by CompleteUpload when not every byte of
// the file has arrived yet.
var ErrUploadIncomplete = errors.New("upload incomplete")

type Record struct {
	ID               string
	Title            string
	Author           string
	Narrator         string
	Filename         string
	MimeType         string
	SizeBytes        int64
	DurationSeconds  float64
	StoragePath      string
	CoverPath        string
	Chapters         []Chapter
	UploadedByUserID string
	CreatedAt        time.Time
	SeriesID         string
	SeriesName       string
	SeriesSequence   *float64
	Tags             []string
}

// Series is a named grouping of audiobooks (e.g. "Bobiverse"), with
// BookCount filled in by ListSeries for display purposes.
type Series struct {
	ID              string
	Name            string
	CreatedByUserID string
	CreatedAt       time.Time
	BookCount       int
	// TopBooks holds up to the first 4 books in the series, in series order,
	// for a card-style thumbnail preview - never the whole series.
	TopBooks []SeriesTopBook
}

// SeriesTopBook is one entry in Series.TopBooks: just
// enough to build a thumbnail (or an empty placeholder, when CoverPath is
// blank) without fetching the full audiobook record.
type SeriesTopBook struct {
	ID        string `json:"id"`
	CoverPath string `json:"cover_path"`
}

// ListFilter narrows ListAudiobooks to one of the library's
// subsections. At most one of Favorite/Started/Finished is expected to be
// set; SeriesID can be combined with any of them.
type ListFilter struct {
	Favorite bool
	Started  bool
	Finished bool
	SeriesID string
	// Author narrows the list to an exact (case-insensitive, trimmed) match on
	// the author field - how clicking an author's name in the UI turns into
	// "every book by this author", without author being a separate entity.
	Author string
	// Tag narrows the list to audiobooks carrying this tag name.
	Tag string
	// Search narrows the list to audiobooks whose title, author, narrator, or
	// any tag name contains this text (case-insensitive) - what the top
	// search bar uses while on the audiobooks view.
	Search string
	// RestrictToTags, when non-empty, narrows the list to audiobooks carrying
	// at least one of these tag names - the server-side enforcement of a
	// tag-restricted account (see authPermissions.AudiobookTagRestriction),
	// applied in addition to whatever the caller is browsing by.
	RestrictToTags []string
	// Limit and Offset page through the result in its usual order. Limit 0
	// means no limit - the whole matching list, which the series manager
	// still relies on to offer every book as a candidate.
	Limit  int
	Offset int
}

// Chapter is one chapter marker read from the file's own chapter
// atom (common in M4B audiobooks). JSON tags are snake_case since this struct
// is both the JSONB payload stored in Postgres and, via writeJSON, the shape
// sent straight to the frontend.
type Chapter struct {
	Title        string  `json:"title"`
	StartSeconds float64 `json:"start_seconds"`
	EndSeconds   float64 `json:"end_seconds"`
}

// StoredMP3 is one ListStoredMP3s row: just what remuxing it needs.
type StoredMP3 struct {
	ID          string
	Title       string
	Filename    string
	StoragePath string
	MimeType    string
	SizeBytes   int64
}

type WithProgress struct {
	Record
	PositionSeconds float64
	ProgressAt      time.Time
	IsFavorite      bool
	// ChapterCount is how many chapters the book has. ListAudiobooks fills
	// it in place of Record.Chapters, which it leaves empty: chapters were
	// most of every list response's bytes, and only the player needs them,
	// from GetAudiobook.
	ChapterCount int
}

// Bookmark is a user-created marker at a point in an audiobook -
// either made by hand ("+ Bookmark") or automatically when a sleep timer is
// started, so a listener who drifted off has a marker for roughly where that
// happened.
type Bookmark struct {
	ID              string
	AudiobookID     string
	UserID          string
	PositionSeconds float64
	Label           string
	CreatedAt       time.Time
	// LastUsedAt is when the bookmark was created or last jumped to - what
	// expiry counts from.
	LastUsedAt time.Time
}

// PlaybackSession is a snapshot of another device's most recent
// heartbeat for the same audiobook+user - enough to tell the listener "you're
// also playing this somewhere else right now, at 12:34".
type PlaybackSession struct {
	PositionSeconds float64
	UpdatedAt       time.Time
}

type Upload struct {
	ID             string
	UserID         string
	Title          string
	Author         string
	Filename       string
	MimeType       string
	TotalBytes     int64
	ReceivedBytes  int64
	ReceivedRanges []ByteRange
	TempPath       string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// ByteRange is a half-open [Start, End) span of an upload's temp file
// that has been fully written to disk. Chunked uploads record one of these
// per successful PATCH; several can land out of order when a client sends
// multiple chunks over concurrent connections, so progress is tracked as a
// merged set of ranges rather than a single running offset.
type ByteRange struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

// MergeUploadRanges inserts [start, end) into ranges and collapses any
// overlapping or touching spans, returning a sorted, disjoint result. It is
// idempotent: re-adding a range (a retried chunk, or two concurrent requests
// racing on the same bytes) never double-counts it.
func MergeUploadRanges(ranges []ByteRange, start, end int64) []ByteRange {
	combined := append(append([]ByteRange{}, ranges...), ByteRange{Start: start, End: end})
	sort.Slice(combined, func(i, j int) bool { return combined[i].Start < combined[j].Start })

	merged := make([]ByteRange, 0, len(combined))
	for _, r := range combined {
		if n := len(merged); n > 0 && r.Start <= merged[n-1].End {
			if r.End > merged[n-1].End {
				merged[n-1].End = r.End
			}
			continue
		}
		merged = append(merged, r)
	}
	return merged
}

func SumUploadRanges(ranges []ByteRange) int64 {
	var total int64
	for _, r := range ranges {
		total += r.End - r.Start
	}
	return total
}

// UploadSeed is the client-supplied metadata for a new upload
// session.
type UploadSeed struct {
	UserID     string
	Title      string
	Author     string
	Filename   string
	MimeType   string
	TotalBytes int64
}

type Store interface {
	CreateUpload(ctx context.Context, seed UploadSeed) (Upload, error)
	GetUpload(ctx context.Context, id, userID string) (Upload, error)
	RecordUploadRange(ctx context.Context, id, userID string, start, end int64) (Upload, error)
	CompleteUpload(ctx context.Context, id, userID string, durationSeconds float64) (Record, error)
	AbortUpload(ctx context.Context, id, userID string) (Upload, error)
	StaleUploads(ctx context.Context, olderThan time.Time) ([]Upload, error)
	// ListInProgressUploads returns every user's unfinished upload, most
	// recently updated first; GetUploadByID looks one up without the owner
	// check GetUpload applies (admin use only).
	ListInProgressUploads(ctx context.Context) ([]Upload, error)
	GetUploadByID(ctx context.Context, id string) (Upload, error)
	DiscardUpload(ctx context.Context, id string) error
	AdminStats(ctx context.Context, now time.Time) (AdminStatsReport, error)
	AdminListening(ctx context.Context, now time.Time) ([]AdminDaySeconds, []AdminTopBook, []AdminTopListener, error)
	AdminHealthCounts(ctx context.Context) (AdminHealth, error)
	AdminListAudiobooks(ctx context.Context, query AdminQuery) ([]AdminRow, int, error)
	AdminUserAudiobookTotals(ctx context.Context, since time.Time) (map[string]UserTotals, error)
	// ListStoragePaths and ListUploadTempPaths report every file location the
	// database references, for the admin storage orphan scan.
	ListStoragePaths(ctx context.Context) ([]StoragePath, error)
	ListUploadTempPaths(ctx context.Context) ([]string, error)

	// ListAudiobooks leaves Record.Chapters empty and fills ChapterCount;
	// GetAudiobook is the one that loads chapters.
	ListAudiobooks(ctx context.Context, userID string, filter ListFilter) ([]WithProgress, error)
	GetAudiobook(ctx context.Context, id string) (Record, error)
	DeleteAudiobook(ctx context.Context, id string) (Record, error)
	SaveProgress(ctx context.Context, audiobookID, userID string, positionSeconds float64) error
	// GetProgress returns this user's saved position for one audiobook, or
	// ok=false if they have never played it.
	GetProgress(ctx context.Context, audiobookID, userID string) (positionSeconds float64, ok bool, err error)

	// UpdateAudiobookMetadata overwrites title/author/narrator with whichever of
	// the three pointers are non-nil (a nil pointer leaves that column as is),
	// so this fixes metadata that a file's own tags got wrong or never had.
	UpdateAudiobookMetadata(ctx context.Context, id string, title, author, narrator *string) (Record, error)
	// SetAudiobookCover replaces the audiobook's cover image with imageBytes
	// (already validated as a real image by the caller), deleting whatever
	// cover file - embedded or previously user-supplied - it had before.
	SetAudiobookCover(ctx context.Context, id string, imageBytes []byte) (Record, error)
	RemoveAudiobookCover(ctx context.Context, id string) (Record, error)

	ListAudiobookTags(ctx context.Context, audiobookID string) ([]string, error)
	// ReplaceAudiobookTags overwrites an audiobook's whole tag set and returns
	// the normalized result.
	ReplaceAudiobookTags(ctx context.Context, audiobookID string, tags []string) ([]string, error)

	AddFavorite(ctx context.Context, audiobookID, userID string) error
	RemoveFavorite(ctx context.Context, audiobookID, userID string) error

	CreateSeries(ctx context.Context, name, createdByUserID string) (Series, error)
	ListSeries(ctx context.Context, restrictToTags []string) ([]Series, error)
	RenameSeries(ctx context.Context, id, name string) (Series, error)
	DeleteSeries(ctx context.Context, id string) error
	// MergeSeries moves every book of fromID into intoID (keeping sequence
	// numbers) and deletes fromID, in one transaction. It returns the number
	// of books moved, or ErrSeriesNotFound if either series is missing.
	MergeSeries(ctx context.Context, fromID, intoID string) (int, error)
	// AdminAudiobookTagUsage lists tags used by at least one audiobook, with
	// audiobook and meme counts, most-used first (admin use only).
	AdminAudiobookTagUsage(ctx context.Context) ([]AdminTagUsage, error)
	SetAudiobookSeries(ctx context.Context, audiobookID string, seriesID *string, sequence *float64) (Record, error)

	// BackfillMetadata re-probes already-stored audiobooks that are still
	// missing cover art, chapters, or a real duration - typically ones
	// uploaded before this extraction existed - using the file already on
	// disk, so nothing needs to be re-uploaded. It returns how many rows
	// picked up something new.
	BackfillMetadata(ctx context.Context) (int, error)
	// ListStoredMP3s returns every audiobook still stored as an MP3 - ones
	// uploaded before CompleteUpload started remuxing to .m4b, or whose remux
	// failed - oldest first.
	ListStoredMP3s(ctx context.Context) ([]StoredMP3, error)
	// RecordRemuxedM4B points an audiobook at its remuxed .m4b in place of the
	// MP3 it was listed with. ErrNotFound means the row was deleted
	// or its file changed meanwhile, and the caller should discard the .m4b.
	RecordRemuxedM4B(ctx context.Context, book StoredMP3, m4bPath string, sizeBytes int64) error
	// RecordRewrittenFile updates the size of an audiobook whose file was
	// rewritten in place (its index moved to the front). ErrNotFound means the
	// row was deleted or now points at another file.
	RecordRewrittenFile(ctx context.Context, id, storagePath string, sizeBytes int64) error

	CreateBookmark(ctx context.Context, audiobookID, userID string, positionSeconds float64, label string) (Bookmark, error)
	// CreateBookmarkReplacingNearby creates a bookmark and, in the same
	// transaction, deletes the user's other bookmarks on that book that
	// carry the same label and sit within windowSeconds of its position.
	// Returns the ids it deleted.
	CreateBookmarkReplacingNearby(ctx context.Context, audiobookID, userID string, positionSeconds float64, label string, windowSeconds float64) (Bookmark, []string, error)
	ListBookmarks(ctx context.Context, audiobookID, userID string) ([]Bookmark, error)
	DeleteBookmark(ctx context.Context, audiobookID, id, userID string) error
	// TouchBookmark marks a bookmark as just used (jumped to), restarting its
	// expiry clock. ErrBookmarkNotFound if it is not the user's, not
	// on that audiobook, or last used at or before usedSince (already
	// expired). A zero usedSince skips the expiry check.
	TouchBookmark(ctx context.Context, audiobookID, id, userID string, usedSince time.Time) (Bookmark, error)
	// DeleteExpiredBookmarks removes every bookmark last used before cutoff
	// and reports how many went.
	DeleteExpiredBookmarks(ctx context.Context, cutoff time.Time) (int64, error)

	// HeartbeatPlaybackSession records this device's current playback state for
	// an audiobook and reports whether another device has asked it to stop
	// (clearing that request as it does so). resumed marks the heartbeat sent
	// the moment the listener pressed play on this device: any stop request
	// still sitting on the row predates that press and is dropped instead of
	// immediately pausing the playback they just started.
	HeartbeatPlaybackSession(ctx context.Context, audiobookID, userID, deviceID string, positionSeconds float64, isPlaying, resumed bool) (stopRequested bool, err error)
	// OtherActivePlaybackSession returns the most recently updated OTHER
	// device's playback session for this audiobook+user that is still playing
	// and newer than activeSince, or ok=false if there is none.
	OtherActivePlaybackSession(ctx context.Context, audiobookID, userID, deviceID string, activeSince time.Time) (session PlaybackSession, ok bool, err error)
	// RequestOtherPlaybackSessionsStop asks every other device that is still
	// playing this audiobook+user to pause on its next heartbeat.
	RequestOtherPlaybackSessionsStop(ctx context.Context, audiobookID, userID, deviceID string) error
	// OtherPlaybackStopPending reports whether a stop request is still waiting
	// on another device that has heartbeated since activeSince - i.e. that
	// device hasn't picked it up yet. A row that has gone quiet past activeSince
	// no longer counts: that device is gone, not just slow.
	OtherPlaybackStopPending(ctx context.Context, audiobookID, userID, deviceID string, activeSince time.Time) (bool, error)

	// GetListeningOverview summarizes a user's listening activity across
	// their whole library: all-time total seconds listened, the current
	// day-streak, the last 30 days of daily totals, and every book they've
	// finished (most recently finished first). restrictToTags mirrors
	// ListFilter.RestrictToTags: when non-empty, the finished-books
	// list is narrowed to books carrying one of those tags, the same
	// tag-restriction a tag-restricted account sees everywhere else.
	GetListeningOverview(ctx context.Context, userID string, restrictToTags []string) (ListeningOverview, error)
	// GetBookListeningHistory returns one user's day-by-day listened seconds
	// for a single audiobook, most recent day first.
	GetBookListeningHistory(ctx context.Context, audiobookID, userID string) ([]ListeningDay, error)
}

// ListeningDay is one day's worth of accumulated listening time,
// either for a single book (GetBookListeningHistory) or summed across the
// whole library (ListeningOverview.DailyTotals).
type ListeningDay struct {
	Date            string  `json:"date"`
	SecondsListened float64 `json:"seconds_listened"`
}

// FinishedBook is one entry in a user's finished-books history.
type FinishedBook struct {
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	Author     string    `json:"author"`
	CoverPath  string    `json:"cover_path"`
	FinishedAt time.Time `json:"finished_at"`
}

// ListeningOverview is the payload behind the audiobooks "Stats"
// view.
type ListeningOverview struct {
	TotalSecondsListened float64        `json:"total_seconds_listened"`
	StreakDays           int            `json:"streak_days"`
	DailyTotals          []ListeningDay `json:"daily_totals"`
	FinishedBooks        []FinishedBook `json:"finished_books"`
}

type PostgresStore struct {
	pool      *pgxpool.Pool
	dir       string
	tmpDir    string
	coversDir string
}

// Pool is the store's connection pool. Tests seed fixture rows through it.
func (s *PostgresStore) Pool() *pgxpool.Pool { return s.pool }

// CoversDir is where uploaded and extracted cover art is kept.
func (s *PostgresStore) CoversDir() string { return s.coversDir }

// Close releases the store's database connections.
func (s *PostgresStore) Close() { s.pool.Close() }

func NewPostgresStore(ctx context.Context, databaseURL, dataDir string) (Store, error) {
	if strings.TrimSpace(databaseURL) == "" {
		return nil, nil
	}

	pool, err := accessor.NewPool(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("connect audiobook store: %w", err)
	}

	dir := filepath.Join(dataDir, "audiobooks")
	tmpDir := filepath.Join(dir, "tmp")
	coversDir := filepath.Join(dir, "covers")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		pool.Close()
		return nil, fmt.Errorf("create audiobooks directory: %w", err)
	}
	if err := os.MkdirAll(coversDir, 0o755); err != nil {
		pool.Close()
		return nil, fmt.Errorf("create audiobook covers directory: %w", err)
	}

	store := &PostgresStore{pool: pool, dir: dir, tmpDir: tmpDir, coversDir: coversDir}
	if err := dbschema.Apply(ctx, pool, "015_audiobooks.sql", "016_audiobook_cover_art.sql", "017_audiobook_chapters.sql", "018_audiobook_narrator.sql", "019_audiobook_bookmarks.sql", "021_audiobook_series.sql", "022_audiobook_favorites.sql", "024_audiobook_upload_ranges.sql", "025_audiobook_playback_sessions.sql", "026_audiobook_tags.sql", "028_audiobook_listening_stats.sql", "029_audiobook_bookmark_last_used.sql"); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ensure audiobooks schema: %w", err)
	}
	return store, nil
}

func (s *PostgresStore) CreateUpload(ctx context.Context, seed UploadSeed) (Upload, error) {
	id := accessor.NewID()
	tempPath := filepath.Join(s.tmpDir, id+".part")

	file, err := os.OpenFile(tempPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return Upload{}, fmt.Errorf("create upload temp file: %w", err)
	}
	// Pre-size the temp file to its final length up front. Chunks now land at
	// arbitrary offsets from several concurrent requests instead of only ever
	// being appended, so every chunk writer needs the file already long enough
	// to seek into - there is no single "end" to append to anymore.
	truncErr := file.Truncate(seed.TotalBytes)
	closeErr := file.Close()
	if truncErr != nil {
		_ = os.Remove(tempPath)
		return Upload{}, fmt.Errorf("preallocate upload temp file: %w", truncErr)
	}
	if closeErr != nil {
		_ = os.Remove(tempPath)
		return Upload{}, fmt.Errorf("create upload temp file: %w", closeErr)
	}

	var upload Upload
	err = s.pool.QueryRow(ctx, `
		INSERT INTO audiobook_uploads (id, user_id, title, author, filename, mime_type, total_bytes, temp_path)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id, user_id, title, author, filename, mime_type, total_bytes, received_bytes, temp_path, created_at, updated_at
	`, id, seed.UserID, seed.Title, seed.Author, seed.Filename, seed.MimeType, seed.TotalBytes, tempPath).Scan(
		&upload.ID, &upload.UserID, &upload.Title, &upload.Author, &upload.Filename, &upload.MimeType,
		&upload.TotalBytes, &upload.ReceivedBytes, &upload.TempPath, &upload.CreatedAt, &upload.UpdatedAt,
	)
	if err != nil {
		_ = os.Remove(tempPath)
		return Upload{}, fmt.Errorf("record audiobook upload: %w", err)
	}
	upload.ReceivedRanges = []ByteRange{}
	return upload, nil
}

func (s *PostgresStore) GetUpload(ctx context.Context, id, userID string) (Upload, error) {
	return s.getUpload(ctx, `WHERE id = $1 AND user_id = $2`, id, userID)
}

func (s *PostgresStore) GetUploadByID(ctx context.Context, id string) (Upload, error) {
	return s.getUpload(ctx, `WHERE id = $1`, id)
}

func (s *PostgresStore) getUpload(ctx context.Context, where string, args ...any) (Upload, error) {
	var upload Upload
	var rangesJSON []byte
	err := s.pool.QueryRow(ctx, `
		SELECT id, user_id, title, author, filename, mime_type, total_bytes, received_bytes, received_ranges, temp_path, created_at, updated_at
		FROM audiobook_uploads
		`+where, args...).Scan(
		&upload.ID, &upload.UserID, &upload.Title, &upload.Author, &upload.Filename, &upload.MimeType,
		&upload.TotalBytes, &upload.ReceivedBytes, &rangesJSON, &upload.TempPath, &upload.CreatedAt, &upload.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Upload{}, ErrUploadNotFound
	}
	if err != nil {
		return Upload{}, fmt.Errorf("get audiobook upload: %w", err)
	}
	if err := json.Unmarshal(rangesJSON, &upload.ReceivedRanges); err != nil {
		return Upload{}, fmt.Errorf("decode audiobook upload ranges: %w", err)
	}
	return upload, nil
}

// RecordUploadRange merges [start, end) into the upload's received-ranges
// set and recomputes received_bytes from the merged result. The caller is
// expected to have already written those bytes to the upload's temp file at
// that exact offset before calling this. The read-modify-write happens under
// a row lock (SELECT ... FOR UPDATE) rather than a single compare-and-set,
// because chunks can now arrive out of order from several concurrent
// requests for the same upload - merging is idempotent, so a retried or
// overlapping range is simply absorbed rather than rejected.
func (s *PostgresStore) RecordUploadRange(ctx context.Context, id, userID string, start, end int64) (Upload, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Upload{}, fmt.Errorf("begin audiobook upload range: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var rangesJSON []byte
	var upload Upload
	err = tx.QueryRow(ctx, `
		SELECT id, user_id, title, author, filename, mime_type, total_bytes, received_bytes, received_ranges, temp_path, created_at, updated_at
		FROM audiobook_uploads
		WHERE id = $1 AND user_id = $2
		FOR UPDATE
	`, id, userID).Scan(
		&upload.ID, &upload.UserID, &upload.Title, &upload.Author, &upload.Filename, &upload.MimeType,
		&upload.TotalBytes, &upload.ReceivedBytes, &rangesJSON, &upload.TempPath, &upload.CreatedAt, &upload.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Upload{}, ErrUploadNotFound
	}
	if err != nil {
		return Upload{}, fmt.Errorf("lock audiobook upload: %w", err)
	}

	var ranges []ByteRange
	if err := json.Unmarshal(rangesJSON, &ranges); err != nil {
		return Upload{}, fmt.Errorf("decode audiobook upload ranges: %w", err)
	}
	merged := MergeUploadRanges(ranges, start, end)
	mergedJSON, err := json.Marshal(merged)
	if err != nil {
		return Upload{}, fmt.Errorf("encode audiobook upload ranges: %w", err)
	}
	receivedBytes := SumUploadRanges(merged)

	if _, err := tx.Exec(ctx, `
		UPDATE audiobook_uploads
		SET received_ranges = $3, received_bytes = $4, updated_at = NOW()
		WHERE id = $1 AND user_id = $2
	`, id, userID, mergedJSON, receivedBytes); err != nil {
		return Upload{}, fmt.Errorf("update audiobook upload range: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Upload{}, fmt.Errorf("commit audiobook upload range: %w", err)
	}

	upload.ReceivedRanges = merged
	upload.ReceivedBytes = receivedBytes
	return upload, nil
}

func (s *PostgresStore) CompleteUpload(ctx context.Context, id, userID string, fallbackDurationSeconds float64) (Record, error) {
	// Completing moves the temp file into the library before the row that
	// points at it is written, and removes the moved file again on any
	// failure. Stopped part-way by a cancelled request it would lose the upload
	// (the temp file is gone, the upload row still points at it), and a commit
	// cancelled in flight may have been applied before the cleanup deletes the
	// file it points at. Every byte is already on disk, so finish it even if
	// the uploader has gone away.
	ctx = context.WithoutCancel(ctx)
	upload, err := s.GetUpload(ctx, id, userID)
	if err != nil {
		return Record{}, err
	}
	if upload.ReceivedBytes != upload.TotalBytes {
		return Record{}, fmt.Errorf("%w: received %d of %d bytes", ErrUploadIncomplete, upload.ReceivedBytes, upload.TotalBytes)
	}

	// The extension is cleaned the way a meme's stored name is, since the
	// filename comes from the client. A rename silently replaces a file that
	// is already there, so check first: a new ID cannot name an existing
	// book's file, but if it ever did (see accessor.NewID) the upload fails
	// instead of overwriting that book.
	ext := accessor.StoredFileExtension(upload.Filename, "")
	finalID := accessor.NewID()
	finalPath := filepath.Join(s.dir, finalID+ext)
	if _, err := os.Lstat(finalPath); err == nil {
		return Record{}, fmt.Errorf("move completed audiobook: %s already exists", filepath.Base(finalPath))
	} else if !errors.Is(err, os.ErrNotExist) {
		return Record{}, fmt.Errorf("move completed audiobook: %w", err)
	}
	if err := os.Rename(upload.TempPath, finalPath); err != nil {
		return Record{}, fmt.Errorf("move completed audiobook: %w", err)
	}
	// Rename keeps the .part file's old mtime; refresh it so the orphan scan's
	// grace window protects a just-completed upload.
	now := time.Now()
	if err := os.Chtimes(finalPath, now, now); err != nil {
		log.Printf("audiobooks: refresh mtime of %s failed: %v", finalPath, err)
	}

	// The client-supplied mimeType (the browser's File.type, trivially
	// overridable by anyone calling the API directly) is never trusted as the
	// Content-Type the media endpoint later serves - that would let an
	// uploader stage stored XSS against any other viewer by claiming
	// "text/html" for a file full of markup. Sniff it from the file's actual
	// bytes instead, the same way direct_media.go does for linked media.
	//
	// Sniffing alone is not enough, though: http.DetectContentType happily
	// reports markup as text/html, so a file that is plainly not audio is
	// refused outright, and whatever is stored is narrowed to a type that can
	// only ever play, never render (see ServableMimeType).
	sniffed := SniffMimeType(finalPath)
	if !SniffLooksLikeMedia(sniffed) {
		_ = os.Remove(finalPath)
		_ = s.DiscardUpload(ctx, id)
		return Record{}, ErrNotAudio
	}
	mimeType := ServableMimeType(sniffed, upload.Filename)

	// Prefer whatever the file itself says over a user-typed title/author and
	// the client's best-effort duration: an audiobook's ID3/MP4 tags are
	// usually more complete and more accurate than what someone would bother
	// typing into an upload form.
	title, author, duration := upload.Title, upload.Author, fallbackDurationSeconds
	var narrator string
	var chapters []Chapter
	if probed, probeErr := accessor.ProbeAudioMetadata(finalPath); probeErr == nil {
		if title == "" {
			title = probed.Title
		}
		if author == "" {
			author = probed.Artist
		}
		narrator = probed.Narrator
		if probed.DurationSeconds > 0 {
			duration = probed.DurationSeconds
		}
		for _, c := range probed.Chapters {
			chapters = append(chapters, Chapter{Title: c.Title, StartSeconds: c.StartSeconds, EndSeconds: c.EndSeconds})
		}
	} else {
		log.Printf("audiobooks: metadata probe for %s failed (continuing without it): %v", upload.Filename, probeErr)
	}
	if title == "" {
		title = strings.TrimSuffix(upload.Filename, ext)
	}
	if title == "" {
		title = upload.Filename
	}

	// Reject (and discard) a file that duplicates an audiobook already in the
	// library, rather than silently stacking two copies of the same title.
	if duplicate, err := s.audiobookTitleExists(ctx, title); err != nil {
		_ = os.Remove(finalPath)
		return Record{}, fmt.Errorf("check for duplicate audiobook: %w", err)
	} else if duplicate {
		_ = os.Remove(finalPath)
		_ = s.DiscardUpload(ctx, id)
		return Record{}, ErrDuplicateTitle
	}

	chaptersJSON, err := json.Marshal(chapters)
	if err != nil {
		return Record{}, fmt.Errorf("encode audiobook chapters: %w", err)
	}

	coverPath := filepath.Join(s.coversDir, finalID+".jpg")
	if err := accessor.ExtractEmbeddedCoverArt(finalPath, coverPath); err != nil {
		// Most audio files simply have no embedded picture - this is the
		// common case, not a problem worth logging.
		coverPath = ""
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		_ = os.Remove(finalPath)
		if coverPath != "" {
			_ = os.Remove(coverPath)
		}
		return Record{}, fmt.Errorf("begin complete upload: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var record Record
	var recordChaptersJSON []byte
	err = tx.QueryRow(ctx, `
		INSERT INTO audiobooks (id, title, author, narrator, filename, mime_type, size_bytes, duration_seconds, storage_path, cover_path, chapters, uploaded_by_user_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		RETURNING id, title, author, narrator, filename, mime_type, size_bytes, duration_seconds, storage_path, cover_path, chapters, uploaded_by_user_id, created_at
	`, finalID, title, author, narrator, upload.Filename, mimeType, upload.TotalBytes, duration, finalPath, coverPath, chaptersJSON, userID).Scan(
		&record.ID, &record.Title, &record.Author, &record.Narrator, &record.Filename, &record.MimeType,
		&record.SizeBytes, &record.DurationSeconds, &record.StoragePath, &record.CoverPath, &recordChaptersJSON, &record.UploadedByUserID, &record.CreatedAt,
	)
	if err == nil {
		if unmarshalErr := json.Unmarshal(recordChaptersJSON, &record.Chapters); unmarshalErr != nil {
			err = fmt.Errorf("decode audiobook chapters: %w", unmarshalErr)
		}
	}
	if err != nil {
		_ = os.Remove(finalPath)
		if coverPath != "" {
			_ = os.Remove(coverPath)
		}
		return Record{}, fmt.Errorf("record completed audiobook: %w", err)
	}

	if _, err := tx.Exec(ctx, `DELETE FROM audiobook_uploads WHERE id = $1`, id); err != nil {
		_ = os.Remove(finalPath)
		if coverPath != "" {
			_ = os.Remove(coverPath)
		}
		return Record{}, fmt.Errorf("clear audiobook upload: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		_ = os.Remove(finalPath)
		if coverPath != "" {
			_ = os.Remove(coverPath)
		}
		return Record{}, fmt.Errorf("commit completed audiobook: %w", err)
	}
	return record, nil
}

// M4BMimeType is set directly for files the server remuxed itself,
// rather than sniffed: http.DetectContentType reports any MP4 as video/mp4.
const M4BMimeType = "audio/mp4"

// RemuxedFilename is the display/download filename for a remuxed
// book: the uploaded name with its extension swapped for .m4b.
func RemuxedFilename(filename string) string {
	return strings.TrimSuffix(filename, filepath.Ext(filename)) + ".m4b"
}

// audiobookTitleExists reports whether the library already has an audiobook
// with the given title, compared case-insensitively.
func (s *PostgresStore) audiobookTitleExists(ctx context.Context, title string) (bool, error) {
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM audiobooks WHERE lower(title) = lower($1))`, title).Scan(&exists); err != nil {
		return false, fmt.Errorf("check duplicate audiobook title: %w", err)
	}
	return exists, nil
}

// SniffMimeType reads the stored file's own leading bytes to
// determine its Content-Type, rather than trusting whatever the uploading
// client claimed. Falls back to a generic binary type if the file can't be
// read, which is safe to serve but never renders as anything interactive.
func SniffMimeType(path string) string {
	const fallback = "application/octet-stream"
	file, err := os.Open(path)
	if err != nil {
		return fallback
	}
	defer func() { _ = file.Close() }()

	prefix := make([]byte, 512)
	n, err := file.Read(prefix)
	if err != nil && !errors.Is(err, io.EOF) {
		return fallback
	}
	return http.DetectContentType(prefix[:n])
}

func (s *PostgresStore) AbortUpload(ctx context.Context, id, userID string) (Upload, error) {
	// The row goes first and the temp file after it; a request cancelled in
	// between would leave a temp file no sweep knows about, so run to the end.
	ctx = context.WithoutCancel(ctx)
	upload, err := s.GetUpload(ctx, id, userID)
	if err != nil {
		return Upload{}, err
	}
	if err := s.DiscardUpload(ctx, id); err != nil {
		return Upload{}, err
	}
	_ = os.Remove(upload.TempPath)
	return upload, nil
}

func (s *PostgresStore) DiscardUpload(ctx context.Context, id string) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM audiobook_uploads WHERE id = $1`, id); err != nil {
		return fmt.Errorf("discard audiobook upload: %w", err)
	}
	return nil
}

// StaleUploads returns upload sessions that have not received a chunk since
// before the given time, i.e. a tab closed or a device went away mid-upload
// and left a temp file behind. The caller removes the temp file and the row
// via DiscardUpload once it has acted on each one.
func (s *PostgresStore) StaleUploads(ctx context.Context, olderThan time.Time) ([]Upload, error) {
	return s.listUploads(ctx, "stale", `WHERE updated_at < $1`, olderThan)
}

func (s *PostgresStore) ListInProgressUploads(ctx context.Context) ([]Upload, error) {
	return s.listUploads(ctx, "in-progress", `ORDER BY updated_at DESC, id`)
}

func (s *PostgresStore) listUploads(ctx context.Context, label, clause string, args ...any) ([]Upload, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, user_id, title, author, filename, mime_type, total_bytes, received_bytes, temp_path, created_at, updated_at
		FROM audiobook_uploads
		`+clause, args...)
	if err != nil {
		return nil, fmt.Errorf("list %s audiobook uploads: %w", label, err)
	}
	defer rows.Close()

	out := []Upload{}
	for rows.Next() {
		var upload Upload
		if err := rows.Scan(
			&upload.ID, &upload.UserID, &upload.Title, &upload.Author, &upload.Filename, &upload.MimeType,
			&upload.TotalBytes, &upload.ReceivedBytes, &upload.TempPath, &upload.CreatedAt, &upload.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan %s audiobook upload: %w", label, err)
		}
		out = append(out, upload)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate %s audiobook uploads: %w", label, err)
	}
	return out, nil
}

// FinishedFraction is the fraction of an audiobook's duration at or
// past which it is considered "finished" rather than merely "started" - the
// same 99% threshold the frontend uses to decide between a "Resume" and a
// "Play" label on the card.
const FinishedFraction = 0.99

// ListAudiobooks returns the books matching filter with userID's progress and
// favorite on each. It does not load chapters: every Record.Chapters is empty
// and ChapterCount says how many the book has (GetAudiobook loads them).
func (s *PostgresStore) ListAudiobooks(ctx context.Context, userID string, filter ListFilter) ([]WithProgress, error) {
	query := strings.Builder{}
	// The chapter count is read without decoding the JSONB array. A value that
	// is not an array counts as none, as decoding it as a list would have.
	query.WriteString(`
		SELECT
			a.id, a.title, a.author, a.narrator, a.filename, a.mime_type, a.size_bytes, a.duration_seconds,
			a.storage_path, a.cover_path,
			CASE WHEN jsonb_typeof(a.chapters) = 'array' THEN jsonb_array_length(a.chapters) ELSE 0 END,
			a.uploaded_by_user_id, a.created_at,
			a.series_id, COALESCE(s.name, ''), a.series_sequence,
			COALESCE((SELECT array_agg(t.name ORDER BY t.name) FROM audiobook_tags at JOIN tags t ON t.id = at.tag_id WHERE at.audiobook_id = a.id), '{}'),
			COALESCE(p.position_seconds, 0), p.updated_at,
			(f.audiobook_id IS NOT NULL)
		FROM audiobooks a
		LEFT JOIN audiobook_progress p ON p.audiobook_id = a.id AND p.user_id = $1
		LEFT JOIN audiobook_favorites f ON f.audiobook_id = a.id AND f.user_id = $1
		LEFT JOIN audiobook_series s ON s.id = a.series_id
		WHERE 1 = 1
	`)
	args := []any{userID}
	if filter.Favorite {
		query.WriteString(" AND f.audiobook_id IS NOT NULL")
	}
	if filter.Started {
		_, _ = fmt.Fprintf(&query, " AND p.position_seconds > 0 AND (a.duration_seconds <= 0 OR p.position_seconds < a.duration_seconds * %v)", FinishedFraction)
	}
	if filter.Finished {
		_, _ = fmt.Fprintf(&query, " AND a.duration_seconds > 0 AND p.position_seconds >= a.duration_seconds * %v", FinishedFraction)
	}
	if filter.SeriesID != "" {
		args = append(args, filter.SeriesID)
		_, _ = fmt.Fprintf(&query, " AND a.series_id = $%d", len(args))
	}
	if filter.Author != "" {
		args = append(args, filter.Author)
		_, _ = fmt.Fprintf(&query, " AND lower(a.author) = lower($%d)", len(args))
	}
	if filter.Tag != "" {
		args = append(args, filter.Tag)
		_, _ = fmt.Fprintf(&query, " AND EXISTS (SELECT 1 FROM audiobook_tags at2 JOIN tags t2 ON t2.id = at2.tag_id WHERE at2.audiobook_id = a.id AND t2.name = $%d)", len(args))
	}
	if filter.Search != "" {
		args = append(args, "%"+filter.Search+"%")
		n := len(args)
		_, _ = fmt.Fprintf(&query, ` AND (
			a.title ILIKE $%d OR a.author ILIKE $%d OR a.narrator ILIKE $%d
			OR EXISTS (SELECT 1 FROM audiobook_tags at3 JOIN tags t3 ON t3.id = at3.tag_id WHERE at3.audiobook_id = a.id AND t3.name ILIKE $%d)
		)`, n, n, n, n)
	}
	if len(filter.RestrictToTags) > 0 {
		args = append(args, filter.RestrictToTags)
		_, _ = fmt.Fprintf(&query, " AND EXISTS (SELECT 1 FROM audiobook_tags at4 JOIN tags t4 ON t4.id = at4.tag_id WHERE at4.audiobook_id = a.id AND t4.name = ANY($%d::text[]))", len(args))
	}
	// Series groups come in the order the series were created. Not by
	// series_id alone: IDs made before accessor.NewID (UUIDv6, "01f...") sort
	// after the UUIDv7 ones made since ("01a..."), which would put every
	// series created after an upgrade ahead of all the older ones. series_id
	// still follows, to keep each group together on a created_at tie.
	// a.id last so the order is total - otherwise rows tied on everything else
	// could swap between two page queries and be skipped or shown twice.
	query.WriteString(" ORDER BY s.created_at NULLS LAST, a.series_id NULLS LAST, a.series_sequence NULLS LAST, a.created_at DESC, a.id")
	if filter.Limit > 0 {
		args = append(args, filter.Limit, max(filter.Offset, 0))
		_, _ = fmt.Fprintf(&query, " LIMIT $%d OFFSET $%d", len(args)-1, len(args))
	}

	rows, err := s.pool.Query(ctx, query.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list audiobooks: %w", err)
	}
	defer rows.Close()

	out := []WithProgress{}
	for rows.Next() {
		var item WithProgress
		var progressAt *time.Time
		var seriesID *string
		if err := rows.Scan(
			&item.ID, &item.Title, &item.Author, &item.Narrator, &item.Filename, &item.MimeType, &item.SizeBytes, &item.DurationSeconds,
			&item.StoragePath, &item.CoverPath, &item.ChapterCount, &item.UploadedByUserID, &item.CreatedAt,
			&seriesID, &item.SeriesName, &item.SeriesSequence,
			&item.Tags,
			&item.PositionSeconds, &progressAt,
			&item.IsFavorite,
		); err != nil {
			return nil, fmt.Errorf("scan audiobook: %w", err)
		}
		if seriesID != nil {
			item.SeriesID = *seriesID
		}
		if progressAt != nil {
			item.ProgressAt = *progressAt
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate audiobooks: %w", err)
	}
	return out, nil
}

func (s *PostgresStore) GetAudiobook(ctx context.Context, id string) (Record, error) {
	var record Record
	var chaptersJSON []byte
	var seriesID *string
	err := s.pool.QueryRow(ctx, `
		SELECT a.id, a.title, a.author, a.narrator, a.filename, a.mime_type, a.size_bytes, a.duration_seconds,
			a.storage_path, a.cover_path, a.chapters, a.uploaded_by_user_id, a.created_at,
			a.series_id, COALESCE(s.name, ''), a.series_sequence,
			COALESCE((SELECT array_agg(t.name ORDER BY t.name) FROM audiobook_tags at JOIN tags t ON t.id = at.tag_id WHERE at.audiobook_id = a.id), '{}')
		FROM audiobooks a
		LEFT JOIN audiobook_series s ON s.id = a.series_id
		WHERE a.id = $1
	`, id).Scan(
		&record.ID, &record.Title, &record.Author, &record.Narrator, &record.Filename, &record.MimeType,
		&record.SizeBytes, &record.DurationSeconds, &record.StoragePath, &record.CoverPath, &chaptersJSON, &record.UploadedByUserID, &record.CreatedAt,
		&seriesID, &record.SeriesName, &record.SeriesSequence,
		&record.Tags,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Record{}, ErrNotFound
	}
	if err != nil {
		return Record{}, fmt.Errorf("get audiobook: %w", err)
	}
	if err := json.Unmarshal(chaptersJSON, &record.Chapters); err != nil {
		return Record{}, fmt.Errorf("decode audiobook chapters: %w", err)
	}
	if seriesID != nil {
		record.SeriesID = *seriesID
	}
	return record, nil
}

func (s *PostgresStore) DeleteAudiobook(ctx context.Context, id string) (Record, error) {
	record, err := s.GetAudiobook(ctx, id)
	if err != nil {
		return Record{}, err
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM audiobooks WHERE id = $1`, id); err != nil {
		return Record{}, fmt.Errorf("delete audiobook: %w", err)
	}
	return record, nil
}

func (s *PostgresStore) GetProgress(ctx context.Context, audiobookID, userID string) (float64, bool, error) {
	var position float64
	err := s.pool.QueryRow(ctx, `
		SELECT position_seconds FROM audiobook_progress
		WHERE audiobook_id = $1 AND user_id = $2
	`, audiobookID, userID).Scan(&position)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("get audiobook progress: %w", err)
	}
	return position, true, nil
}

func (s *PostgresStore) SaveProgress(ctx context.Context, audiobookID, userID string, positionSeconds float64) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO audiobook_progress (audiobook_id, user_id, position_seconds, updated_at, finished_at)
		VALUES ($1, $2, $3, NOW(), CASE WHEN EXISTS (
			SELECT 1 FROM audiobooks a WHERE a.id = $1 AND a.duration_seconds > 0 AND $3 >= a.duration_seconds * $4
		) THEN NOW() ELSE NULL END)
		ON CONFLICT (audiobook_id, user_id) DO UPDATE
		SET position_seconds = EXCLUDED.position_seconds,
			updated_at = NOW(),
			finished_at = COALESCE(audiobook_progress.finished_at, EXCLUDED.finished_at)
	`, audiobookID, userID, positionSeconds, FinishedFraction)
	if err != nil {
		return fmt.Errorf("save audiobook progress: %w", err)
	}
	return nil
}

// ListeningStatsMaxGap caps how much elapsed time a single
// heartbeat-to-heartbeat gap can add to audiobook_listening_stats. Normal
// gaps are one heartbeat interval (a couple of seconds); a much larger gap
// means the device's timers were suspended (backgrounded tab, sleeping
// phone) rather than that it was actually playing the whole time, so it's
// clamped instead of being credited as listening time.
const ListeningStatsMaxGap = 30 * time.Second

func (s *PostgresStore) HeartbeatPlaybackSession(ctx context.Context, audiobookID, userID, deviceID string, positionSeconds float64, isPlaying, resumed bool) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("heartbeat audiobook playback session (begin): %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Read this device's previous heartbeat, locked, before writing the new
	// one - the read-then-write happens as two plain statements in one
	// transaction rather than two writable CTEs touching the same row in one
	// statement. The latter used to be how this worked, and Postgres only
	// guarantees well-defined behavior for ONE writable CTE per row in a
	// single statement: a second one touching the same row could silently
	// match zero rows, which is exactly how stop_requested once failed to
	// clear ("pause there, play here" looked like it worked - is_playing
	// flipped to false immediately - but the other device's heartbeat never
	// saw the request and kept playing).
	// now comes from Postgres's own clock (read in the same query as the old
	// row), not the app process's - the two can drift, and that drift would
	// otherwise leak directly into the elapsed-time math below as spurious
	// listening time (or negative/dropped time).
	var now time.Time
	var oldIsPlaying, oldStopRequested bool
	var oldUpdatedAt time.Time
	hadRow := true
	err = tx.QueryRow(ctx, `
		SELECT NOW(), is_playing, stop_requested, updated_at
		FROM audiobook_playback_sessions
		WHERE audiobook_id = $1 AND user_id = $2 AND device_id = $3
		FOR UPDATE
	`, audiobookID, userID, deviceID).Scan(&now, &oldIsPlaying, &oldStopRequested, &oldUpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		hadRow = false
	} else if err != nil {
		return false, fmt.Errorf("heartbeat audiobook playback session (read): %w", err)
	}

	// A stop that this heartbeat delivers (honored) is recorded as
	// is_playing = FALSE right here, even though the device reported itself
	// playing: it is about to pause, and writing TRUE would make it show up as
	// "playing elsewhere" again on the device that just took over until its
	// own pause heartbeat lands. A resumed heartbeat drops the stop instead.
	honored := hadRow && oldStopRequested && !resumed

	_, err = tx.Exec(ctx, `
		INSERT INTO audiobook_playback_sessions (audiobook_id, user_id, device_id, position_seconds, is_playing, stop_requested, updated_at)
		VALUES ($1, $2, $3, $4, $5, FALSE, NOW())
		ON CONFLICT (audiobook_id, user_id, device_id) DO UPDATE
		SET position_seconds = EXCLUDED.position_seconds,
			is_playing = EXCLUDED.is_playing,
			stop_requested = FALSE,
			updated_at = NOW()
	`, audiobookID, userID, deviceID, positionSeconds, isPlaying && !honored)
	if err != nil {
		return false, fmt.Errorf("heartbeat audiobook playback session (write): %w", err)
	}

	// This device was playing as of its previous heartbeat, so the time since
	// then (capped) was spent listening - credit it to today's bucket for
	// this book, regardless of whether the new heartbeat itself is still
	// "playing" (the final heartbeat before a pause reports is_playing=false
	// but still needs to credit the time since the last one).
	if hadRow && oldIsPlaying {
		elapsed := now.Sub(oldUpdatedAt)
		if elapsed > ListeningStatsMaxGap {
			elapsed = ListeningStatsMaxGap
		}
		if elapsed > 0 {
			// Bucketed by the Go process's own UTC calendar day, not Postgres's
			// CURRENT_DATE - the streak/chart math in ListeningStreak
			// and the frontend both reason in UTC days, and CURRENT_DATE follows
			// whatever timezone the Postgres server happens to be configured
			// with, which would otherwise disagree near midnight.
			listenDate := now.UTC().Truncate(24 * time.Hour)
			if _, err := tx.Exec(ctx, `
				INSERT INTO audiobook_listening_stats (user_id, audiobook_id, listen_date, seconds_listened)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (user_id, audiobook_id, listen_date) DO UPDATE
				SET seconds_listened = audiobook_listening_stats.seconds_listened + EXCLUDED.seconds_listened
			`, userID, audiobookID, listenDate, elapsed.Seconds()); err != nil {
				return false, fmt.Errorf("heartbeat audiobook playback session (record stats): %w", err)
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("heartbeat audiobook playback session (commit): %w", err)
	}
	return honored, nil
}

func (s *PostgresStore) OtherActivePlaybackSession(ctx context.Context, audiobookID, userID, deviceID string, activeSince time.Time) (PlaybackSession, bool, error) {
	var session PlaybackSession
	err := s.pool.QueryRow(ctx, `
		SELECT position_seconds, updated_at
		FROM audiobook_playback_sessions
		WHERE audiobook_id = $1 AND user_id = $2 AND device_id != $3 AND is_playing = TRUE AND updated_at > $4
		ORDER BY updated_at DESC
		LIMIT 1
	`, audiobookID, userID, deviceID, activeSince).Scan(&session.PositionSeconds, &session.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return PlaybackSession{}, false, nil
	}
	if err != nil {
		return PlaybackSession{}, false, fmt.Errorf("get other active audiobook playback session: %w", err)
	}
	return session, true, nil
}

func (s *PostgresStore) RequestOtherPlaybackSessionsStop(ctx context.Context, audiobookID, userID, deviceID string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE audiobook_playback_sessions
		SET stop_requested = TRUE, is_playing = FALSE
		WHERE audiobook_id = $1 AND user_id = $2 AND device_id != $3 AND is_playing = TRUE
	`, audiobookID, userID, deviceID)
	if err != nil {
		return fmt.Errorf("request audiobook playback sessions stop: %w", err)
	}
	return nil
}

func (s *PostgresStore) OtherPlaybackStopPending(ctx context.Context, audiobookID, userID, deviceID string, activeSince time.Time) (bool, error) {
	var pending bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM audiobook_playback_sessions
			WHERE audiobook_id = $1 AND user_id = $2 AND device_id != $3 AND stop_requested = TRUE AND updated_at > $4
		)
	`, audiobookID, userID, deviceID, activeSince).Scan(&pending)
	if err != nil {
		return false, fmt.Errorf("check pending audiobook playback stop: %w", err)
	}
	return pending, nil
}

func (s *PostgresStore) GetListeningOverview(ctx context.Context, userID string, restrictToTags []string) (ListeningOverview, error) {
	overview := ListeningOverview{
		DailyTotals:   []ListeningDay{},
		FinishedBooks: []FinishedBook{},
	}

	// One pass over every day this user has ever listened on gives both the
	// all-time total and the set of days the streak needs, instead of
	// querying each separately against the same table.
	allDaysRows, err := s.pool.Query(ctx, `
		SELECT listen_date::text, SUM(seconds_listened)
		FROM audiobook_listening_stats
		WHERE user_id = $1
		GROUP BY listen_date
	`, userID)
	if err != nil {
		return overview, fmt.Errorf("audiobook listening days: %w", err)
	}
	listenedOn := map[string]bool{}
	for allDaysRows.Next() {
		var date string
		var seconds float64
		if err := allDaysRows.Scan(&date, &seconds); err != nil {
			allDaysRows.Close()
			return overview, fmt.Errorf("scan audiobook listening day: %w", err)
		}
		overview.TotalSecondsListened += seconds
		if seconds > 0 {
			listenedOn[date] = true
		}
	}
	allDaysErr := allDaysRows.Err()
	allDaysRows.Close()
	if allDaysErr != nil {
		return overview, fmt.Errorf("iterate audiobook listening days: %w", allDaysErr)
	}
	overview.StreakDays = ListeningStreak(listenedOn, time.Now())

	// The cutoff is computed here in Go (UTC), not via Postgres's
	// CURRENT_DATE, to stay on the same UTC-day boundaries listen_date is
	// now written with and ListeningStreak reasons in - CURRENT_DATE
	// follows the Postgres server's configured timezone, which won't always
	// agree with UTC near midnight.
	chartCutoff := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -29)
	dailyRows, err := s.pool.Query(ctx, `
		SELECT listen_date::text, SUM(seconds_listened)
		FROM audiobook_listening_stats
		WHERE user_id = $1 AND listen_date >= $2
		GROUP BY listen_date
		ORDER BY listen_date
	`, userID, chartCutoff)
	if err != nil {
		return overview, fmt.Errorf("audiobook daily listening totals: %w", err)
	}
	defer dailyRows.Close()
	for dailyRows.Next() {
		var day ListeningDay
		if err := dailyRows.Scan(&day.Date, &day.SecondsListened); err != nil {
			return overview, fmt.Errorf("scan audiobook daily listening total: %w", err)
		}
		overview.DailyTotals = append(overview.DailyTotals, day)
	}
	if err := dailyRows.Err(); err != nil {
		return overview, fmt.Errorf("iterate audiobook daily listening totals: %w", err)
	}

	// restrictToTags mirrors the same tag-restriction ListAudiobooks applies
	// (ListFilter.RestrictToTags) - a tag-restricted account must
	// not see a finished book here that it couldn't otherwise see or open.
	finishedQuery := strings.Builder{}
	finishedQuery.WriteString(`
		SELECT a.id, a.title, a.author, a.cover_path, p.finished_at
		FROM audiobook_progress p
		JOIN audiobooks a ON a.id = p.audiobook_id
		WHERE p.user_id = $1 AND p.finished_at IS NOT NULL
	`)
	finishedArgs := []any{userID}
	if len(restrictToTags) > 0 {
		finishedArgs = append(finishedArgs, restrictToTags)
		_, _ = fmt.Fprintf(&finishedQuery, " AND EXISTS (SELECT 1 FROM audiobook_tags at JOIN tags t ON t.id = at.tag_id WHERE at.audiobook_id = a.id AND t.name = ANY($%d::text[]))", len(finishedArgs))
	}
	finishedQuery.WriteString(" ORDER BY p.finished_at DESC")

	finishedRows, err := s.pool.Query(ctx, finishedQuery.String(), finishedArgs...)
	if err != nil {
		return overview, fmt.Errorf("audiobook finished books: %w", err)
	}
	defer finishedRows.Close()
	for finishedRows.Next() {
		var book FinishedBook
		if err := finishedRows.Scan(&book.ID, &book.Title, &book.Author, &book.CoverPath, &book.FinishedAt); err != nil {
			return overview, fmt.Errorf("scan audiobook finished book: %w", err)
		}
		overview.FinishedBooks = append(overview.FinishedBooks, book)
	}
	if err := finishedRows.Err(); err != nil {
		return overview, fmt.Errorf("iterate audiobook finished books: %w", err)
	}

	return overview, nil
}

// ListeningStreak counts consecutive calendar days, ending today,
// on which listenedOn (keyed by "YYYY-MM-DD") has an entry. If today has no
// entry yet (the listener just hasn't opened the app today), it starts
// counting from yesterday instead, so a streak isn't broken by the time of
// day the stats are checked.
func ListeningStreak(listenedOn map[string]bool, now time.Time) int {
	cursor := now.UTC().Truncate(24 * time.Hour)
	if !listenedOn[cursor.Format("2006-01-02")] {
		cursor = cursor.AddDate(0, 0, -1)
	}
	streak := 0
	for listenedOn[cursor.Format("2006-01-02")] {
		streak++
		cursor = cursor.AddDate(0, 0, -1)
	}
	return streak
}

func (s *PostgresStore) GetBookListeningHistory(ctx context.Context, audiobookID, userID string) ([]ListeningDay, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT listen_date::text, seconds_listened
		FROM audiobook_listening_stats
		WHERE user_id = $1 AND audiobook_id = $2
		ORDER BY listen_date DESC
		LIMIT 60
	`, userID, audiobookID)
	if err != nil {
		return nil, fmt.Errorf("audiobook listening history: %w", err)
	}
	defer rows.Close()
	history := []ListeningDay{}
	for rows.Next() {
		var day ListeningDay
		if err := rows.Scan(&day.Date, &day.SecondsListened); err != nil {
			return nil, fmt.Errorf("scan audiobook listening history: %w", err)
		}
		history = append(history, day)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate audiobook listening history: %w", err)
	}
	return history, nil
}

func (s *PostgresStore) BackfillMetadata(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, storage_path, filename, title, author, narrator
		FROM audiobooks
		WHERE cover_path = '' OR chapters = '[]'::jsonb OR duration_seconds <= 0
		   OR title = '' OR title = filename OR author = '' OR narrator = ''
	`)
	if err != nil {
		return 0, fmt.Errorf("list audiobooks needing backfill: %w", err)
	}
	type candidate struct {
		id, storagePath, filename, title, author, narrator string
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.storagePath, &c.filename, &c.title, &c.author, &c.narrator); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan audiobook backfill candidate: %w", err)
		}
		candidates = append(candidates, c)
	}
	closeErr := rows.Err()
	rows.Close()
	if closeErr != nil {
		return 0, fmt.Errorf("iterate audiobook backfill candidates: %w", closeErr)
	}

	updated := 0
	for _, c := range candidates {
		if s.backfillOne(ctx, c.id, c.storagePath, c.filename, c.title, c.author, c.narrator) {
			updated++
		}
	}
	return updated, nil
}

func (s *PostgresStore) ListStoredMP3s(ctx context.Context) ([]StoredMP3, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, title, filename, storage_path, mime_type, size_bytes
		FROM audiobooks
		WHERE mime_type = 'audio/mpeg' OR lower(storage_path) LIKE '%.mp3'
		ORDER BY created_at
	`)
	if err != nil {
		return nil, fmt.Errorf("list mp3 audiobooks: %w", err)
	}
	defer rows.Close()
	var books []StoredMP3
	for rows.Next() {
		var b StoredMP3
		if err := rows.Scan(&b.ID, &b.Title, &b.Filename, &b.StoragePath, &b.MimeType, &b.SizeBytes); err != nil {
			return nil, fmt.Errorf("scan mp3 audiobook: %w", err)
		}
		books = append(books, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate mp3 audiobooks: %w", err)
	}
	return books, nil
}

func (s *PostgresStore) RecordRemuxedM4B(ctx context.Context, book StoredMP3, m4bPath string, sizeBytes int64) error {
	// Guarded on the old storage_path so a book deleted or replaced while its
	// remux ran isn't pointed at the new file.
	tag, err := s.pool.Exec(ctx, `
		UPDATE audiobooks
		SET storage_path = $2, mime_type = $3, size_bytes = $4, filename = $5
		WHERE id = $1 AND storage_path = $6
	`, book.ID, m4bPath, M4BMimeType, sizeBytes, RemuxedFilename(book.Filename), book.StoragePath)
	if err != nil {
		return fmt.Errorf("record remuxed audiobook: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) RecordRewrittenFile(ctx context.Context, id, storagePath string, sizeBytes int64) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE audiobooks SET size_bytes = $3
		WHERE id = $1 AND storage_path = $2
	`, id, storagePath, sizeBytes)
	if err != nil {
		return fmt.Errorf("record rewritten audiobook: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrNotFound
	}
	return nil
}

// backfillOne re-probes a single already-stored audiobook file and applies
// whatever new cover art, chapters, duration, author, or narrator it finds.
// Title is only replaced when it is blank or still exactly the original
// filename - the signature an upload left behind before this extraction
// existed, when the client always filled the title field in with the
// filename itself. Author/narrator are safe to fill in whenever blank: nothing
// ever auto-filled those from a filename, so blank genuinely means unknown. A
// title that differs from the filename is left alone, since at that point it
// cannot be distinguished from one someone typed by hand.
func (s *PostgresStore) backfillOne(ctx context.Context, id, storagePath, filename, currentTitle, currentAuthor, currentNarrator string) bool {
	probed, probeErr := accessor.ProbeAudioMetadata(storagePath)

	var chaptersJSON []byte
	if probeErr == nil && len(probed.Chapters) > 0 {
		chapters := make([]Chapter, 0, len(probed.Chapters))
		for _, c := range probed.Chapters {
			chapters = append(chapters, Chapter{Title: c.Title, StartSeconds: c.StartSeconds, EndSeconds: c.EndSeconds})
		}
		if encoded, err := json.Marshal(chapters); err == nil {
			chaptersJSON = encoded
		}
	}

	coverPath := filepath.Join(s.coversDir, id+".jpg")
	hasCover := accessor.ExtractEmbeddedCoverArt(storagePath, coverPath) == nil
	if !hasCover {
		coverPath = ""
	}

	var duration float64
	var title, author, narrator string
	if probeErr == nil {
		duration = probed.DurationSeconds
		if currentTitle == "" || currentTitle == filename {
			title = probed.Title
		}
		if currentAuthor == "" {
			author = probed.Artist
		}
		if currentNarrator == "" {
			narrator = probed.Narrator
		}
	}

	_, err := s.pool.Exec(ctx, `
		UPDATE audiobooks
		SET
			cover_path = CASE WHEN cover_path = '' THEN COALESCE(NULLIF($2, ''), cover_path) ELSE cover_path END,
			chapters = CASE WHEN chapters = '[]'::jsonb AND $3::jsonb IS NOT NULL THEN $3::jsonb ELSE chapters END,
			duration_seconds = CASE WHEN duration_seconds <= 0 AND $4 > 0 THEN $4 ELSE duration_seconds END,
			title = CASE WHEN (title = '' OR title = filename) AND $5 <> '' THEN $5 ELSE title END,
			author = CASE WHEN author = '' AND $6 <> '' THEN $6 ELSE author END,
			narrator = CASE WHEN narrator = '' AND $7 <> '' THEN $7 ELSE narrator END
		WHERE id = $1
	`, id, coverPath, chaptersJSON, duration, title, author, narrator)
	if err != nil {
		log.Printf("audiobooks: backfill metadata for %s failed: %v", id, err)
		if hasCover {
			_ = os.Remove(coverPath)
		}
		return false
	}
	return hasCover || len(chaptersJSON) > 0 || duration > 0 || title != "" || author != "" || narrator != ""
}

// audiobookBookmarkColumns is the column list every bookmark query returns,
// in the order scanAudiobookBookmark reads it.
const audiobookBookmarkColumns = `id, audiobook_id, user_id, position_seconds, label, created_at, last_used_at`

func scanAudiobookBookmark(row pgx.Row) (Bookmark, error) {
	var bookmark Bookmark
	err := row.Scan(&bookmark.ID, &bookmark.AudiobookID, &bookmark.UserID, &bookmark.PositionSeconds, &bookmark.Label, &bookmark.CreatedAt, &bookmark.LastUsedAt)
	return bookmark, err
}

// insertAudiobookBookmark runs on the pool or inside a transaction.
func insertAudiobookBookmark(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, audiobookID, userID string, positionSeconds float64, label string) (Bookmark, error) {
	bookmark, err := scanAudiobookBookmark(q.QueryRow(ctx, `
		INSERT INTO audiobook_bookmarks (id, audiobook_id, user_id, position_seconds, label)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING `+audiobookBookmarkColumns,
		accessor.NewID(), audiobookID, userID, positionSeconds, label))
	if err != nil {
		return Bookmark{}, fmt.Errorf("create audiobook bookmark: %w", err)
	}
	return bookmark, nil
}

func (s *PostgresStore) CreateBookmark(ctx context.Context, audiobookID, userID string, positionSeconds float64, label string) (Bookmark, error) {
	return insertAudiobookBookmark(ctx, s.pool, audiobookID, userID, positionSeconds, label)
}

func (s *PostgresStore) CreateBookmarkReplacingNearby(ctx context.Context, audiobookID, userID string, positionSeconds float64, label string, windowSeconds float64) (Bookmark, []string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Bookmark{}, nil, fmt.Errorf("begin bookmark replace: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Serialize replaces for this user+book: without it, two overlapping
	// sleep-timer starts each delete before the other's insert commits, and
	// both new bookmarks survive.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('audiobook-bookmark-replace:' || $1::text || ':' || $2::text, 0))`, audiobookID, userID); err != nil {
		return Bookmark{}, nil, fmt.Errorf("lock bookmark replace: %w", err)
	}

	rows, err := tx.Query(ctx, `
		DELETE FROM audiobook_bookmarks
		WHERE audiobook_id = $1 AND user_id = $2 AND label = $3
		  AND ABS(position_seconds - $4) <= $5
		RETURNING id
	`, audiobookID, userID, label, positionSeconds, windowSeconds)
	if err != nil {
		return Bookmark{}, nil, fmt.Errorf("delete nearby audiobook bookmarks: %w", err)
	}
	replaced, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return Bookmark{}, nil, fmt.Errorf("delete nearby audiobook bookmarks: %w", err)
	}

	bookmark, err := insertAudiobookBookmark(ctx, tx, audiobookID, userID, positionSeconds, label)
	if err != nil {
		return Bookmark{}, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Bookmark{}, nil, fmt.Errorf("commit bookmark replace: %w", err)
	}
	return bookmark, replaced, nil
}

func (s *PostgresStore) ListBookmarks(ctx context.Context, audiobookID, userID string) ([]Bookmark, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+audiobookBookmarkColumns+`
		FROM audiobook_bookmarks
		WHERE audiobook_id = $1 AND user_id = $2
		ORDER BY created_at DESC
	`, audiobookID, userID)
	if err != nil {
		return nil, fmt.Errorf("list audiobook bookmarks: %w", err)
	}
	defer rows.Close()

	out := []Bookmark{}
	for rows.Next() {
		bookmark, err := scanAudiobookBookmark(rows)
		if err != nil {
			return nil, fmt.Errorf("scan audiobook bookmark: %w", err)
		}
		out = append(out, bookmark)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate audiobook bookmarks: %w", err)
	}
	return out, nil
}

func (s *PostgresStore) DeleteBookmark(ctx context.Context, audiobookID, id, userID string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM audiobook_bookmarks WHERE id = $1 AND user_id = $2 AND audiobook_id = $3`, id, userID, audiobookID)
	if err != nil {
		return fmt.Errorf("delete audiobook bookmark: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrBookmarkNotFound
	}
	return nil
}

func (s *PostgresStore) TouchBookmark(ctx context.Context, audiobookID, id, userID string, usedSince time.Time) (Bookmark, error) {
	// A zero usedSince means expiry is off; otherwise an already-expired
	// bookmark the sweeper hasn't reached yet is treated as gone, matching
	// the list endpoint, rather than revived by a jump from a stale list.
	var cutoff *time.Time
	if !usedSince.IsZero() {
		cutoff = &usedSince
	}
	bookmark, err := scanAudiobookBookmark(s.pool.QueryRow(ctx, `
		UPDATE audiobook_bookmarks SET last_used_at = NOW()
		WHERE id = $1 AND user_id = $2 AND audiobook_id = $3
		  AND ($4::timestamptz IS NULL OR last_used_at > $4)
		RETURNING `+audiobookBookmarkColumns,
		id, userID, audiobookID, cutoff))
	if errors.Is(err, pgx.ErrNoRows) {
		return Bookmark{}, ErrBookmarkNotFound
	}
	if err != nil {
		return Bookmark{}, fmt.Errorf("touch audiobook bookmark: %w", err)
	}
	return bookmark, nil
}

func (s *PostgresStore) DeleteExpiredBookmarks(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM audiobook_bookmarks WHERE last_used_at < $1`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("delete expired audiobook bookmarks: %w", err)
	}
	return tag.RowsAffected(), nil
}

func (s *PostgresStore) AddFavorite(ctx context.Context, audiobookID, userID string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO audiobook_favorites (audiobook_id, user_id)
		VALUES ($1, $2)
		ON CONFLICT (audiobook_id, user_id) DO NOTHING
	`, audiobookID, userID)
	if err != nil {
		return fmt.Errorf("add audiobook favorite: %w", err)
	}
	return nil
}

func (s *PostgresStore) RemoveFavorite(ctx context.Context, audiobookID, userID string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM audiobook_favorites WHERE audiobook_id = $1 AND user_id = $2`, audiobookID, userID)
	if err != nil {
		return fmt.Errorf("remove audiobook favorite: %w", err)
	}
	return nil
}

func (s *PostgresStore) CreateSeries(ctx context.Context, name, createdByUserID string) (Series, error) {
	var series Series
	err := s.pool.QueryRow(ctx, `
		INSERT INTO audiobook_series (id, name, created_by_user_id)
		VALUES ($1, $2, $3)
		RETURNING id, name, created_by_user_id, created_at
	`, accessor.NewID(), name, createdByUserID).Scan(
		&series.ID, &series.Name, &series.CreatedByUserID, &series.CreatedAt,
	)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return Series{}, ErrSeriesNameTaken
		}
		return Series{}, fmt.Errorf("create audiobook series: %w", err)
	}
	return series, nil
}

// ListSeries lists every series along with a visible-only book count and
// cover preview. restrictToTags, when non-empty, is the same tag allow-list
// as ListFilter.RestrictToTags: books outside it are excluded from
// both the count and the preview, and a series left with zero visible books
// is dropped entirely, so a tag-restricted account never sees a series
// gallery entry hinting at books it isn't allowed to open.
func (s *PostgresStore) ListSeries(ctx context.Context, restrictToTags []string) ([]Series, error) {
	var tagsArg []string
	if len(restrictToTags) > 0 {
		tagsArg = restrictToTags
	}
	rows, err := s.pool.Query(ctx, `
		SELECT s.id, s.name, s.created_by_user_id, s.created_at, COUNT(vis.id), COALESCE(top.books, '[]'::jsonb)
		FROM audiobook_series s
		LEFT JOIN LATERAL (
			SELECT a.id
			FROM audiobooks a
			WHERE a.series_id = s.id
			  AND ($1::text[] IS NULL OR EXISTS (
					SELECT 1 FROM audiobook_tags at1 JOIN tags tg1 ON tg1.id = at1.tag_id
					WHERE at1.audiobook_id = a.id AND tg1.name = ANY($1::text[])
			  ))
		) vis ON true
		LEFT JOIN LATERAL (
			SELECT jsonb_agg(jsonb_build_object('id', t.id, 'cover_path', t.cover_path) ORDER BY t.series_sequence NULLS LAST, t.created_at) AS books
			FROM (
				SELECT id, cover_path, series_sequence, created_at
				FROM audiobooks a2
				WHERE a2.series_id = s.id
				  AND ($1::text[] IS NULL OR EXISTS (
						SELECT 1 FROM audiobook_tags at2 JOIN tags tg2 ON tg2.id = at2.tag_id
						WHERE at2.audiobook_id = a2.id AND tg2.name = ANY($1::text[])
				  ))
				ORDER BY series_sequence NULLS LAST, created_at
				LIMIT 4
			) t
		) top ON true
		GROUP BY s.id, top.books
		HAVING $1::text[] IS NULL OR COUNT(vis.id) > 0
		ORDER BY lower(s.name) ASC
	`, tagsArg)
	if err != nil {
		return nil, fmt.Errorf("list audiobook series: %w", err)
	}
	defer rows.Close()

	out := []Series{}
	for rows.Next() {
		var series Series
		var topBooksJSON []byte
		if err := rows.Scan(&series.ID, &series.Name, &series.CreatedByUserID, &series.CreatedAt, &series.BookCount, &topBooksJSON); err != nil {
			return nil, fmt.Errorf("scan audiobook series: %w", err)
		}
		if err := json.Unmarshal(topBooksJSON, &series.TopBooks); err != nil {
			return nil, fmt.Errorf("decode audiobook series top books: %w", err)
		}
		out = append(out, series)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate audiobook series: %w", err)
	}
	return out, nil
}

func (s *PostgresStore) RenameSeries(ctx context.Context, id, name string) (Series, error) {
	var series Series
	err := s.pool.QueryRow(ctx, `
		UPDATE audiobook_series SET name = $2 WHERE id = $1
		RETURNING id, name, created_by_user_id, created_at
	`, id, name).Scan(&series.ID, &series.Name, &series.CreatedByUserID, &series.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Series{}, ErrSeriesNotFound
	}
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return Series{}, ErrSeriesNameTaken
		}
		return Series{}, fmt.Errorf("rename audiobook series: %w", err)
	}
	return series, nil
}

func (s *PostgresStore) DeleteSeries(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM audiobook_series WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("delete audiobook series: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrSeriesNotFound
	}
	return nil
}

// SetAudiobookSeries assigns (or clears, when seriesID is nil) an audiobook's
// series membership and its position within it.
func (s *PostgresStore) SetAudiobookSeries(ctx context.Context, audiobookID string, seriesID *string, sequence *float64) (Record, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE audiobooks SET series_id = $2, series_sequence = $3 WHERE id = $1
	`, audiobookID, seriesID, sequence)
	if err != nil {
		return Record{}, fmt.Errorf("set audiobook series: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return Record{}, ErrNotFound
	}
	return s.GetAudiobook(ctx, audiobookID)
}

// UpdateAudiobookMetadata overwrites title/author/narrator with whichever of
// the three pointers are non-nil; pgx binds a nil *string as SQL NULL, and
// COALESCE(NULL, column) leaves that column untouched, so this is a true
// partial update - a caller can fix just the author without resending title.
func (s *PostgresStore) UpdateAudiobookMetadata(ctx context.Context, id string, title, author, narrator *string) (Record, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE audiobooks SET
			title = COALESCE($2, title),
			author = COALESCE($3, author),
			narrator = COALESCE($4, narrator)
		WHERE id = $1
	`, id, title, author, narrator)
	if err != nil {
		return Record{}, fmt.Errorf("update audiobook metadata: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return Record{}, ErrNotFound
	}
	return s.GetAudiobook(ctx, id)
}

// CoverExtensionForBytes sniffs the real image format from a cover's bytes
// rather than trusting a client-supplied filename, mirroring how
// SniffMimeType treats the audio file itself.
func CoverExtensionForBytes(data []byte) string {
	prefix := data
	if len(prefix) > 512 {
		prefix = prefix[:512]
	}
	switch http.DetectContentType(prefix) {
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	default:
		return ".jpg"
	}
}

// SetAudiobookCover replaces an audiobook's cover image on disk and updates
// cover_path, then removes whatever cover file - embedded at upload time or
// set by an earlier call to this method - it had before.
func (s *PostgresStore) SetAudiobookCover(ctx context.Context, id string, imageBytes []byte) (Record, error) {
	// The new cover file is written before cover_path points at it and
	// removed if that update fails. An update cancelled in flight may still
	// have been applied, and removing the file then would leave the row
	// pointing at nothing, so this runs to completion once started.
	ctx = context.WithoutCancel(ctx)
	existing, err := s.GetAudiobook(ctx, id)
	if err != nil {
		return Record{}, err
	}

	coverPath := filepath.Join(s.coversDir, id+CoverExtensionForBytes(imageBytes))
	if err := os.WriteFile(coverPath, imageBytes, 0o644); err != nil {
		return Record{}, fmt.Errorf("write audiobook cover: %w", err)
	}

	if _, err := s.pool.Exec(ctx, `UPDATE audiobooks SET cover_path = $2 WHERE id = $1`, id, coverPath); err != nil {
		_ = os.Remove(coverPath)
		return Record{}, fmt.Errorf("update audiobook cover path: %w", err)
	}

	if existing.CoverPath != "" && existing.CoverPath != coverPath {
		if err := os.Remove(existing.CoverPath); err != nil && !os.IsNotExist(err) {
			log.Printf("audiobooks: remove old cover failed: %v", err)
		}
	}
	return s.GetAudiobook(ctx, id)
}

// RemoveAudiobookCover clears an audiobook's cover, falling back to the
// default placeholder art in the UI.
func (s *PostgresStore) RemoveAudiobookCover(ctx context.Context, id string) (Record, error) {
	// cover_path is cleared before the file is removed; stopped in between,
	// the file would stay on disk with nothing pointing at it.
	ctx = context.WithoutCancel(ctx)
	existing, err := s.GetAudiobook(ctx, id)
	if err != nil {
		return Record{}, err
	}
	if _, err := s.pool.Exec(ctx, `UPDATE audiobooks SET cover_path = '' WHERE id = $1`, id); err != nil {
		return Record{}, fmt.Errorf("clear audiobook cover path: %w", err)
	}
	if existing.CoverPath != "" {
		if err := os.Remove(existing.CoverPath); err != nil && !os.IsNotExist(err) {
			log.Printf("audiobooks: remove cover failed: %v", err)
		}
	}
	return s.GetAudiobook(ctx, id)
}

func (s *PostgresStore) ListAudiobookTags(ctx context.Context, audiobookID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT t.name FROM audiobook_tags at JOIN tags t ON t.id = at.tag_id WHERE at.audiobook_id = $1 ORDER BY t.name
	`, audiobookID)
	if err != nil {
		return nil, fmt.Errorf("list audiobook tags: %w", err)
	}
	defer rows.Close()

	tags := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan audiobook tag: %w", err)
		}
		tags = append(tags, name)
	}
	return tags, rows.Err()
}

// NormalizeTags lowercases, trims, de-duplicates and sorts tag
// names - the same normalization meme tags use (see normalizeTags in
// internal/accessor/meme_store.go), reimplemented here since it is an
// unexported helper in a different package.
func NormalizeTags(tags []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(tags))
	for _, tag := range tags {
		normalized := strings.ToLower(strings.TrimSpace(tag))
		if normalized == "" {
			continue
		}
		if _, exists := seen[normalized]; exists {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	sort.Strings(out)
	return out
}

// ReplaceAudiobookTags overwrites an audiobook's whole tag set, reusing the
// same shared `tags` table memes tag into, and drops any tag row left with no
// remaining links (to a meme, an audiobook or an account restriction). Tags
// are locked and cleaned up through accessor.LockTagsForLink and
// accessor.DeleteOrphanTags, so an orphan-tag cleanup running at the same
// moment can never cascade away the links written here.
func (s *PostgresStore) ReplaceAudiobookTags(ctx context.Context, audiobookID string, tags []string) ([]string, error) {
	names := NormalizeTags(tags)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin replace audiobook tags: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the new tags before touching any audiobook_tags row, the order
	// every tag-linking path follows.
	tagIDs, err := accessor.LockTagsForLink(ctx, tx, names)
	if err != nil {
		return nil, fmt.Errorf("lock audiobook tags: %w", err)
	}

	previousTagIDs, err := ScanInt64List(ctx, tx, `SELECT tag_id FROM audiobook_tags WHERE audiobook_id = $1`, audiobookID)
	if err != nil {
		return nil, fmt.Errorf("list previous audiobook tag ids: %w", err)
	}

	if _, err := tx.Exec(ctx, `DELETE FROM audiobook_tags WHERE audiobook_id = $1`, audiobookID); err != nil {
		return nil, fmt.Errorf("clear audiobook tags: %w", err)
	}

	if len(tagIDs) > 0 {
		if _, err := tx.Exec(ctx, `
			INSERT INTO audiobook_tags (audiobook_id, tag_id)
			SELECT $1, unnest($2::bigint[])
			ON CONFLICT DO NOTHING
		`, audiobookID, tagIDs); err != nil {
			return nil, fmt.Errorf("link audiobook tags: %w", err)
		}
	}

	if err := accessor.DeleteOrphanTags(ctx, tx, previousTagIDs); err != nil {
		return nil, fmt.Errorf("delete orphaned audiobook tags: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit replace audiobook tags: %w", err)
	}
	return names, nil
}

func ScanInt64List(ctx context.Context, tx pgx.Tx, sql string, args ...any) ([]int64, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// StoragePath is one audiobook's on-disk file locations.
type StoragePath struct {
	ID          string
	Title       string
	StoragePath string
	CoverPath   string
	SizeBytes   int64
	UploadedBy  string
}

// UserTotals is one user's audiobook activity for the admin
// User Activity page.
type UserTotals struct {
	Uploaded       int
	Seconds30d     float64
	SecondsAllTime float64
	Finished       int
}

// AdminUserAudiobookTotals returns per-user uploads, listening seconds (all
// time and since `since`, by listen_date) and finished-book counts.
func (s *PostgresStore) AdminUserAudiobookTotals(ctx context.Context, since time.Time) (map[string]UserTotals, error) {
	totals := map[string]UserTotals{}

	uploads, err := s.pool.Query(ctx, `SELECT uploaded_by_user_id, COUNT(*) FROM audiobooks WHERE uploaded_by_user_id <> '' GROUP BY uploaded_by_user_id`)
	if err != nil {
		return nil, fmt.Errorf("audiobook uploads by user: %w", err)
	}
	for uploads.Next() {
		var id string
		var n int
		if err := uploads.Scan(&id, &n); err != nil {
			uploads.Close()
			return nil, fmt.Errorf("scan audiobook uploads: %w", err)
		}
		t := totals[id]
		t.Uploaded = n
		totals[id] = t
	}
	uploads.Close()
	if err := uploads.Err(); err != nil {
		return nil, fmt.Errorf("iterate audiobook uploads: %w", err)
	}

	listening, err := s.pool.Query(ctx, `
		SELECT user_id, COALESCE(SUM(seconds_listened), 0),
			COALESCE(SUM(seconds_listened) FILTER (WHERE listen_date >= $1), 0)
		FROM audiobook_listening_stats GROUP BY user_id`, since.UTC().Format("2006-01-02"))
	if err != nil {
		return nil, fmt.Errorf("audiobook listening by user: %w", err)
	}
	for listening.Next() {
		var id string
		var all, recent float64
		if err := listening.Scan(&id, &all, &recent); err != nil {
			listening.Close()
			return nil, fmt.Errorf("scan audiobook listening: %w", err)
		}
		t := totals[id]
		t.SecondsAllTime, t.Seconds30d = all, recent
		totals[id] = t
	}
	listening.Close()
	if err := listening.Err(); err != nil {
		return nil, fmt.Errorf("iterate audiobook listening: %w", err)
	}

	finished, err := s.pool.Query(ctx, `SELECT user_id, COUNT(*) FROM audiobook_progress WHERE finished_at IS NOT NULL GROUP BY user_id`)
	if err != nil {
		return nil, fmt.Errorf("audiobook finished by user: %w", err)
	}
	for finished.Next() {
		var id string
		var n int
		if err := finished.Scan(&id, &n); err != nil {
			finished.Close()
			return nil, fmt.Errorf("scan audiobook finished: %w", err)
		}
		t := totals[id]
		t.Finished = n
		totals[id] = t
	}
	finished.Close()
	if err := finished.Err(); err != nil {
		return nil, fmt.Errorf("iterate audiobook finished: %w", err)
	}
	return totals, nil
}
