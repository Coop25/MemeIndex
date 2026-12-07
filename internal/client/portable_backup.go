package client

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Bumped from 1 to 2 when audiobooks (files, metadata, bookmarks, series,
// favorites, progress) were added to the backup. An older format-1 archive
// has no audiobooks.csv or audiobooks/ directory at all, so it is rejected
// by format-version mismatch below rather than failing confusingly partway
// through restore.
//
// Bumped from 2 to 3 when audiobook tags and per-account audiobook tag
// restrictions were added: an older format-2 archive has no
// audiobook_tags.csv or app_user_audiobook_tag_restrictions.csv, which would
// otherwise fail the same way partway through restore.
//
// Bumped from 3 to 4 when audiobook listening stats and
// audiobook_progress.finished_at were added. Unlike the earlier bumps,
// format-3 archives (including every split backup v2.27.0 produced) are still
// accepted: the new table is simply left empty and audiobook_progress is
// loaded with its format-3 column list - see backupTable.sinceFormat and
// legacyColumns.
//
// Bumped from 4 to 5 when session versions (app_users and
// app_user_readd_required) and meme share-link state were added. Without them
// a restore reset every account to session version 1 - signing people out and
// letting a token its owner had already logged out of validate again - and
// dropped every active share link. Format 3 and 4 archives still restore with
// their own column lists; see invalidateLegacySessions for what happens to
// their sessions.
//
// Bumped from 5 to 6 when share link codes (meme_share_links) were added.
// Without the table a restore leaves every share active but with no link that
// reaches it. Older archives restore with the table left empty; their shares
// get a code the next time someone shares the meme.
const portableBackupFormatVersion = 6

// portableBackupOldestFormatVersion is the oldest archive format restore
// still accepts.
const portableBackupOldestFormatVersion = 3

type portableBackup struct {
	databaseURL string
	dataDir     string
	mu          sync.Mutex
	jobMu       sync.RWMutex
	job         backupJobStatus
	// latestDir holds the completed backup's manifest and parts.
	latestDir string
	// exportFunc builds a backup and returns a temporary directory holding
	// its raw parts (see splitPartWriter), which installExport then names.
	exportFunc func(context.Context) (string, error)
	incomingMu sync.Mutex
	// partMaxBytes overrides backupPartMaxBytes when set (tests only).
	partMaxBytes int64
}

func (b *portableBackup) partLimit() int64 {
	if b.partMaxBytes > 0 {
		return b.partMaxBytes
	}
	return backupPartMaxBytes
}

type backupJobStatus struct {
	State       string     `json:"state"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
	// Filename is the manifest that lists every part of the backup.
	Filename          string       `json:"filename,omitempty"`
	SizeBytes         int64        `json:"size_bytes,omitempty"`
	Parts             []backupPart `json:"parts,omitempty"`
	DownloadAvailable bool         `json:"download_available"`
	Error             string       `json:"error,omitempty"`
}

type portableBackupManifest struct {
	FormatVersion int       `json:"format_version"`
	CreatedAt     time.Time `json:"created_at"`
	AppVersion    string    `json:"app_version"`
}

type backupTable struct {
	name    string
	columns string
	// sinceFormat, when set, is the first format version whose archives
	// include this table. Restoring an older archive leaves the table empty
	// instead of requiring its CSV.
	sinceFormat int
	// legacyColumns maps an older format version to the column list its
	// archives wrote for this table, when that differs from columns.
	legacyColumns map[int]string
}

// inFormat reports whether archives of the given format version carry this
// table's CSV.
func (t backupTable) inFormat(version int) bool {
	return version >= t.sinceFormat
}

// columnsForFormat returns the column list an archive of the given format
// version wrote for this table, which is what restore must COPY it with.
func (t backupTable) columnsForFormat(version int) string {
	if columns, ok := t.legacyColumns[version]; ok {
		return columns
	}
	return t.columns
}

// Column lists as formats 3 and 4 wrote them, before format 5 appended the
// session-version and share-link columns.
const (
	backupMemeColumnsV4  = "id, original_name, stored_name, file_path, content_type, content_hash, size_bytes, notes, source_url, hidden_from_app, pending_delete, delete_requested_by_user_id, delete_requested_at, created_at, updated_at, suggested_tags, auto_suggest_disabled"
	backupUserColumnsV4  = "user_id, username, display_name, avatar_url, last_active_at, can_view, can_upload, can_add_tags, can_remove_tags, can_delete_memes, created_at, updated_at, can_view_audiobooks, can_upload_audiobooks, can_delete_audiobooks, can_manage_audiobook_series"
	backupReaddColumnsV4 = "user_id, blocked_at"
)

var portableBackupTables = []backupTable{
	{name: "memes", columns: backupMemeColumnsV4 + ", share_generation, share_expires_at, shared_at, shared_by_user_id", legacyColumns: map[int]string{3: backupMemeColumnsV4, 4: backupMemeColumnsV4}},
	// References memes(id), so it must load after memes.
	{name: "meme_share_links", columns: "slug, meme_id, generation, created_at", sinceFormat: 6},
	{name: "tags", columns: "id, name"},
	{name: "app_users", columns: backupUserColumnsV4 + ", session_version", legacyColumns: map[int]string{3: backupUserColumnsV4, 4: backupUserColumnsV4}},
	{name: "app_user_readd_required", columns: backupReaddColumnsV4 + ", session_version", legacyColumns: map[int]string{3: backupReaddColumnsV4, 4: backupReaddColumnsV4}},
	// References tags(id), which (like every table below referencing it) must
	// already be loaded - "tags" above satisfies that for every one of them.
	{name: "app_user_audiobook_tag_restrictions", columns: "user_id, tag_id"},
	{name: "meme_tags", columns: "meme_id, tag_id"},
	{name: "user_favorites", columns: "user_id, meme_id"},
	{name: "reel_sessions", columns: "id, history, position, last_activity"},
	{name: "meme_audit_logs", columns: "id, meme_id, action, actor_user_id, actor_username, actor_display_name, actor_avatar_url, description, created_at"},
	// audiobook_series must precede audiobooks (series_id FK), and audiobooks
	// must precede its own dependents (audiobook_id FK, ON DELETE CASCADE) -
	// restore applies this list in order via COPY FROM, so the order here is
	// load-bearing, not cosmetic. audiobook_uploads (in-progress/resumable
	// upload tracking) is deliberately excluded: its rows reference a
	// temp_path scratch file that is never part of the backup, the same way
	// data/downloads link-import staging never is - an in-progress upload is
	// just lost, same as it would be across a restart today.
	{name: "audiobook_series", columns: "id, name, created_by_user_id, created_at"},
	{name: "audiobooks", columns: "id, title, author, narrator, filename, mime_type, size_bytes, duration_seconds, storage_path, cover_path, chapters, uploaded_by_user_id, created_at, series_id, series_sequence"},
	{name: "audiobook_listening_stats", columns: "user_id, audiobook_id, listen_date, seconds_listened", sinceFormat: 4},
	{name: "audiobook_tags", columns: "audiobook_id, tag_id"},
	{name: "audiobook_bookmarks", columns: "id, audiobook_id, user_id, position_seconds, label, created_at"},
	{name: "audiobook_favorites", columns: "audiobook_id, user_id, created_at"},
	{name: "audiobook_progress", columns: "audiobook_id, user_id, position_seconds, updated_at, finished_at", legacyColumns: map[int]string{
		3: "audiobook_id, user_id, position_seconds, updated_at",
	}},
	{name: "audiobook_playback_sessions", columns: "audiobook_id, user_id, device_id, position_seconds, is_playing, stop_requested, updated_at"},
}

// backupTableColumns looks up a table's export/import column list by name,
// for callers (like validateRestoredAudiobooks) that need it without relying
// on a fixed index into portableBackupTables.
func backupTableColumns(name string) string {
	for _, table := range portableBackupTables {
		if table.name == name {
			return table.columns
		}
	}
	return ""
}

func newPortableBackup(databaseURL, dataDir string) *portableBackup {
	if strings.TrimSpace(databaseURL) == "" {
		return nil
	}
	b := &portableBackup{
		databaseURL: databaseURL,
		dataDir:     dataDir,
		job:         backupJobStatus{State: "idle"},
	}
	b.exportFunc = b.export
	b.restoreLatestExport()
	return b
}

func (b *portableBackup) backupDir() string {
	return filepath.Join(b.dataDir, "backups")
}

// restoreLatestExport picks the newest complete backup back up after a
// restart. Each backup lives in its own memeindex-backup-* directory holding
// its manifest and parts; one with a missing or truncated part is skipped.
func (b *portableBackup) restoreLatestExport() {
	entries, err := os.ReadDir(b.backupDir())
	if err != nil {
		return
	}

	var latestDir string
	var latest *backupPartsManifest
	for _, entry := range entries {
		if !entry.IsDir() || !backupIDPattern.MatchString(entry.Name()) {
			continue
		}
		dir := filepath.Join(b.backupDir(), entry.Name())
		manifest, err := readBackupPartsManifest(filepath.Join(dir, backupManifestFilename(entry.Name())))
		if err != nil || manifest.BackupID != entry.Name() || !backupPartsPresent(dir, manifest.Parts) {
			continue
		}
		if latest == nil || manifest.CreatedAt.After(latest.CreatedAt) {
			latestDir = dir
			latest = &manifest
		}
	}
	if latest == nil {
		return
	}

	completedAt := latest.CreatedAt
	b.latestDir = latestDir
	b.job = backupJobStatus{
		State:             "ready",
		CompletedAt:       &completedAt,
		Filename:          backupManifestFilename(latest.BackupID),
		SizeBytes:         latest.TotalSizeBytes,
		Parts:             latest.Parts,
		DownloadAvailable: true,
	}
}

func backupPartsPresent(dir string, parts []backupPart) bool {
	for _, part := range parts {
		info, err := os.Stat(filepath.Join(dir, part.Filename))
		if err != nil || !info.Mode().IsRegular() || info.Size() != part.SizeBytes {
			return false
		}
	}
	return true
}

func (b *portableBackup) exportStatus() backupJobStatus {
	b.jobMu.RLock()
	defer b.jobMu.RUnlock()
	return b.job
}

func (b *portableBackup) startExport() (backupJobStatus, bool) {
	b.jobMu.Lock()
	if b.job.State == "running" {
		status := b.job
		b.jobMu.Unlock()
		return status, false
	}

	startedAt := time.Now().UTC()
	b.job.State = "running"
	b.job.StartedAt = &startedAt
	b.job.Error = ""
	status := b.job
	b.jobMu.Unlock()

	go b.runExportJob()
	return status, true
}

func (b *portableBackup) runExportJob() {
	exportFunc := b.exportFunc
	if exportFunc == nil {
		exportFunc = b.export
	}
	exportDir, err := exportFunc(context.Background())
	if err != nil {
		log.Printf("backup export task failed: %v", err)
		b.failExportJob(err)
		return
	}
	if err := b.installExport(exportDir); err != nil {
		_ = os.RemoveAll(exportDir)
		log.Printf("backup export task failed while storing archive: %v", err)
		b.failExportJob(err)
		return
	}
	log.Printf("backup export task completed: %s", b.exportStatus().Filename)
}

func (b *portableBackup) failExportJob(err error) {
	logMessage := strings.TrimSpace(err.Error())
	if logMessage == "" {
		logMessage = "backup creation failed"
	}
	b.jobMu.Lock()
	b.job.State = "failed"
	b.job.Error = logMessage
	b.jobMu.Unlock()
}

// installExport names a finished export and makes it the downloadable
// backup: exportDir becomes backups/<backup id>/, its raw parts are renamed
// <backup id>.tar.gz.partNNN, and <backup id>.manifest.json records how many
// parts there are and the size and checksum of each.
func (b *portableBackup) installExport(exportDir string) error {
	parts, err := readExportParts(exportDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(b.backupDir(), 0o755); err != nil {
		return fmt.Errorf("create backup directory: %w", err)
	}

	completedAt := time.Now().UTC()
	backupID := "memeindex-backup-" + completedAt.Format("20060102-150405")
	destination := filepath.Join(b.backupDir(), backupID)
	if _, err := os.Stat(destination); err == nil {
		backupID += fmt.Sprintf("-%d", completedAt.UnixNano())
		destination = filepath.Join(b.backupDir(), backupID)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("check backup destination: %w", err)
	}
	if err := os.Rename(exportDir, destination); err != nil {
		return fmt.Errorf("store completed backup: %w", err)
	}
	installed := false
	defer func() {
		if !installed {
			_ = os.RemoveAll(destination)
		}
	}()

	var total int64
	for i := range parts {
		name := backupPartFilename(backupID, i+1)
		if err := os.Rename(filepath.Join(destination, parts[i].Filename), filepath.Join(destination, name)); err != nil {
			return fmt.Errorf("name backup part %d: %w", i+1, err)
		}
		parts[i].Index = i + 1
		parts[i].Filename = name
		total += parts[i].SizeBytes
	}
	_ = os.Remove(filepath.Join(destination, exportPartsIndexName))
	manifestName := backupManifestFilename(backupID)
	manifest := backupPartsManifest{
		Kind:               backupPartsManifestKind,
		BackupID:           backupID,
		CreatedAt:          completedAt,
		AppVersion:         BuildVersion(),
		PartCount:          len(parts),
		TotalSizeBytes:     total,
		PartSizeLimitBytes: b.partLimit(),
		Parts:              parts,
		Instructions: fmt.Sprintf("This backup is split into %d part(s). To restore, open Admin > Backup & Restore and choose this manifest together with the part files; "+
			"they can be uploaded over several sittings and the restore starts once every part has arrived. "+
			"Concatenating the parts in order (e.g. cat %s.tar.gz.part* > %s.tar.gz) also rebuilds the single original archive.", len(parts), backupID, backupID),
	}
	if err := writeJSONFile(filepath.Join(destination, manifestName), manifest); err != nil {
		return fmt.Errorf("write backup manifest: %w", err)
	}

	b.jobMu.Lock()
	previousDir := b.latestDir
	b.latestDir = destination
	b.job = backupJobStatus{
		State:             "ready",
		StartedAt:         b.job.StartedAt,
		CompletedAt:       &completedAt,
		Filename:          manifestName,
		SizeBytes:         total,
		Parts:             parts,
		DownloadAvailable: true,
	}
	b.jobMu.Unlock()
	installed = true

	if previousDir != "" && previousDir != destination {
		_ = os.RemoveAll(previousDir)
	}
	b.removeLegacyExports()
	return nil
}

// removeLegacyExports deletes single-file backups written before backups
// were split into parts; nothing tracks them anymore once a newer backup
// exists, so they would otherwise sit on disk forever.
func (b *portableBackup) removeLegacyExports() {
	entries, err := os.ReadDir(b.backupDir())
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), "memeindex-backup-") && strings.HasSuffix(entry.Name(), ".tar.gz") {
			_ = os.Remove(filepath.Join(b.backupDir(), entry.Name()))
		}
	}
}

// openLatestExport opens one file of the completed backup - its manifest or
// one of its parts - by name. Any other name reports os.ErrNotExist.
func (b *portableBackup) openLatestExport(filename string) (*os.File, backupJobStatus, error) {
	b.jobMu.RLock()
	defer b.jobMu.RUnlock()
	status := b.job
	if b.latestDir == "" || !status.DownloadAvailable {
		return nil, status, os.ErrNotExist
	}
	known := filename == status.Filename
	for _, part := range status.Parts {
		known = known || filename == part.Filename
	}
	if !known {
		return nil, status, os.ErrNotExist
	}
	file, err := os.Open(filepath.Join(b.latestDir, filename))
	if err != nil {
		return nil, status, err
	}
	return file, status, nil
}

func (b *portableBackup) export(ctx context.Context) (string, error) {
	if err := os.MkdirAll(b.dataDir, 0o755); err != nil {
		return "", err
	}
	outputDir, err := os.MkdirTemp(b.dataDir, ".memeindex-export-*")
	if err != nil {
		return "", err
	}
	output := &splitPartWriter{dir: outputDir, limit: b.partLimit()}
	if err := b.writeArchive(ctx, output); err != nil {
		_ = output.finishPart()
		_ = os.RemoveAll(outputDir)
		return "", err
	}
	if err := output.Close(); err != nil {
		_ = os.RemoveAll(outputDir)
		return "", err
	}
	return outputDir, nil
}

// writeArchive streams a complete .tar.gz backup of the server to output:
// export() points it at part files on disk, and a server-to-server migration
// points it straight at the HTTP response.
func (b *portableBackup) writeArchive(ctx context.Context, output io.Writer) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if err := os.MkdirAll(b.dataDir, 0o755); err != nil {
		return err
	}
	pool, err := pgxpool.New(ctx, b.databaseURL)
	if err != nil {
		return fmt.Errorf("connect to database: %w", err)
	}
	defer pool.Close()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire database connection: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY"); err != nil {
		return fmt.Errorf("begin database snapshot: %w", err)
	}
	defer func() { _, _ = conn.Exec(context.Background(), "ROLLBACK") }()

	gz := gzip.NewWriter(output)
	tw := tar.NewWriter(gz)
	closeArchive := func() error {
		if err := tw.Close(); err != nil {
			return err
		}
		return gz.Close()
	}

	manifest, err := json.MarshalIndent(portableBackupManifest{
		FormatVersion: portableBackupFormatVersion,
		CreatedAt:     time.Now().UTC(),
		AppVersion:    BuildVersion(),
	}, "", "  ")
	if err != nil {
		return err
	}
	manifest = append(manifest, '\n')
	if err := writeTarBytes(tw, "manifest.json", manifest); err != nil {
		return err
	}

	for _, table := range portableBackupTables {
		name := "database/" + table.name + ".csv"
		header := &tar.Header{Name: name, Mode: 0o600, ModTime: time.Now().UTC(), Typeflag: tar.TypeReg}
		// PostgreSQL COPY needs a seek-free writer, while tar requires the size first.
		csvFile, err := os.CreateTemp(b.dataDir, ".memeindex-table-*.csv")
		if err != nil {
			return err
		}
		csvPath := csvFile.Name()
		_, copyErr := conn.Conn().PgConn().CopyTo(ctx, csvFile, fmt.Sprintf("COPY (SELECT %s FROM %s) TO STDOUT WITH (FORMAT CSV, HEADER TRUE)", table.columns, table.name))
		closeErr := csvFile.Close()
		if copyErr != nil {
			_ = os.Remove(csvPath)
			return fmt.Errorf("export table %s: %w", table.name, copyErr)
		}
		if closeErr != nil {
			_ = os.Remove(csvPath)
			return closeErr
		}
		info, err := os.Stat(csvPath)
		if err != nil {
			_ = os.Remove(csvPath)
			return err
		}
		header.Size = info.Size()
		if err := tw.WriteHeader(header); err != nil {
			_ = os.Remove(csvPath)
			return err
		}
		csvFile, err = os.Open(csvPath)
		if err == nil {
			_, err = io.Copy(tw, csvFile)
			_ = csvFile.Close()
		}
		_ = os.Remove(csvPath)
		if err != nil {
			return err
		}
	}
	rows, err := conn.Query(ctx, "SELECT stored_name FROM memes")
	if err != nil {
		return fmt.Errorf("verify snapshot uploads: %w", err)
	}
	for rows.Next() {
		var storedName string
		if err := rows.Scan(&storedName); err != nil {
			rows.Close()
			return err
		}
		if !validStoredName(storedName) {
			rows.Close()
			return fmt.Errorf("database contains invalid stored file name %q", storedName)
		}
		if info, err := os.Stat(filepath.Join(b.dataDir, "uploads", storedName)); err != nil || !info.Mode().IsRegular() {
			rows.Close()
			return fmt.Errorf("meme file %q is missing from uploads", storedName)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	// Unlike memes.stored_name (a bare file name resolved against dataDir at
	// read time), audiobooks.storage_path/cover_path are stored as absolute
	// filesystem paths (see internal/audiobooks/store.go), so verify both that the file
	// exists and that it still lives under this server's own audiobooks
	// directory before it goes in the archive.
	audiobooksDir := filepath.Join(b.dataDir, "audiobooks")
	abRows, err := conn.Query(ctx, "SELECT storage_path, cover_path FROM audiobooks")
	if err != nil {
		return fmt.Errorf("verify snapshot audiobooks: %w", err)
	}
	for abRows.Next() {
		var storagePath, coverPath string
		if err := abRows.Scan(&storagePath, &coverPath); err != nil {
			abRows.Close()
			return err
		}
		if err := requireAudiobookFileUnder(audiobooksDir, storagePath); err != nil {
			abRows.Close()
			return err
		}
		if coverPath != "" {
			if err := requireAudiobookFileUnder(audiobooksDir, coverPath); err != nil {
				abRows.Close()
				return err
			}
		}
	}
	if err := abRows.Err(); err != nil {
		abRows.Close()
		return err
	}
	abRows.Close()

	for _, dir := range []string{"uploads", "thumbnails"} {
		if err := addDirectoryToTar(tw, filepath.Join(b.dataDir, dir), dir); err != nil {
			return err
		}
	}
	// audiobooks/tmp holds in-progress/resumable upload scratch files, which
	// are excluded from the backup for the same reason audiobook_uploads rows
	// are (see portableBackupTables above) - exclude it here too so a backup
	// never carries half-written uploads.
	if err := addDirectoryToTar(tw, audiobooksDir, "audiobooks", "tmp"); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("finish database snapshot: %w", err)
	}
	return closeArchive()
}

// preRestoreDir holds automatic snapshots taken immediately before an import.
// It is a sibling of backupDir so it never shadows the user-facing "latest
// backup" that restoreLatestExport scans for.
func (b *portableBackup) preRestoreDir() string {
	return filepath.Join(b.backupDir(), "pre-restore")
}

// snapshotBeforeRestore builds a full archive of the current server and stores
// its parts in a directory under preRestoreDir, keeping only the most recent
// few. It returns the path to the snapshot directory it wrote; concatenating
// its part files in order yields the .tar.gz.
func (b *portableBackup) snapshotBeforeRestore(ctx context.Context) (string, error) {
	exportFunc := b.exportFunc
	if exportFunc == nil {
		exportFunc = b.export
	}
	exportDir, err := exportFunc(ctx)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(b.preRestoreDir(), 0o755); err != nil {
		_ = os.RemoveAll(exportDir)
		return "", err
	}
	dest := filepath.Join(b.preRestoreDir(), "memeindex-pre-restore-"+time.Now().UTC().Format("20060102-150405"))
	if _, err := os.Stat(dest); err == nil {
		dest = filepath.Join(b.preRestoreDir(), fmt.Sprintf("memeindex-pre-restore-%d", time.Now().UTC().UnixNano()))
	}
	if err := os.Rename(exportDir, dest); err != nil {
		_ = os.RemoveAll(exportDir)
		return "", err
	}
	b.pruneOldPreRestoreSnapshots(3)
	return dest, nil
}

// pruneOldPreRestoreSnapshots keeps the newest keep snapshots and removes the
// rest - both current part directories and single .tar.gz files written
// before backups were split.
func (b *portableBackup) pruneOldPreRestoreSnapshots(keep int) {
	entries, err := os.ReadDir(b.preRestoreDir())
	if err != nil {
		return
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "memeindex-pre-restore-") || (!entry.IsDir() && !strings.HasSuffix(entry.Name(), ".tar.gz")) {
			continue
		}
		names = append(names, entry.Name())
	}
	if len(names) <= keep {
		return
	}
	slices.Sort(names) // timestamped names sort chronologically
	for _, name := range names[:len(names)-keep] {
		_ = os.RemoveAll(filepath.Join(b.preRestoreDir(), name))
	}
}

func (b *portableBackup) importArchive(ctx context.Context, source io.Reader) error {
	return b.importArchiveWithLimit(ctx, source, defaultMaxExtractBytes)
}

func (b *portableBackup) importArchiveWithLimit(ctx context.Context, source io.Reader, maxExtractBytes int64) error {
	b.snapshotForUndo(ctx)
	return b.restoreArchive(ctx, source, maxExtractBytes, nil)
}

// snapshotForUndo snapshots the current server before a restore replaces it,
// so a mistaken restore can be rolled back. Best-effort: a snapshot failure is
// logged loudly but must not block a deliberate restore. It must run before
// restoreArchive takes b.mu, because the export path locks b.mu itself.
func (b *portableBackup) snapshotForUndo(ctx context.Context) {
	if snapshotPath, err := b.snapshotBeforeRestore(ctx); err != nil {
		log.Printf("WARNING: could not snapshot server before restore; proceeding without an undo point: %v", err)
	} else {
		log.Printf("pre-restore snapshot saved to %s", snapshotPath)
	}
}

// restoreArchive replaces the server's database and media with the backup
// read from source. extracted, when set, is called once the whole archive has
// been read, just before the database is replaced.
func (b *portableBackup) restoreArchive(ctx context.Context, source io.Reader, maxExtractBytes int64, extracted func()) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	staging, err := os.MkdirTemp(b.dataDir, ".memeindex-import-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	if err := extractPortableArchiveWithLimits(source, staging, maxExtractBytes, defaultMaxExtractEntries); err != nil {
		return err
	}
	if extracted != nil {
		extracted()
	}

	manifestBytes, err := os.ReadFile(filepath.Join(staging, "manifest.json"))
	if err != nil {
		return userError("backup is missing manifest.json")
	}
	var manifest portableBackupManifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return userErrorWrap("backup manifest.json is not valid", err)
	}
	if manifest.FormatVersion < portableBackupOldestFormatVersion || manifest.FormatVersion > portableBackupFormatVersion {
		return userError(fmt.Sprintf("unsupported backup format version %d - this server reads versions %d to %d; update it to the same or a newer version than the server the backup came from", manifest.FormatVersion, portableBackupOldestFormatVersion, portableBackupFormatVersion))
	}
	for _, table := range portableBackupTables {
		if !table.inFormat(manifest.FormatVersion) {
			continue
		}
		if _, err := os.Stat(filepath.Join(staging, "database", table.name+".csv")); err != nil {
			return userError(fmt.Sprintf("backup is missing database/%s.csv", table.name))
		}
	}
	for _, dir := range []string{"uploads", "thumbnails", "audiobooks"} {
		if info, err := os.Stat(filepath.Join(staging, dir)); err != nil || !info.IsDir() {
			return userError(fmt.Sprintf("backup is missing %s directory", dir))
		}
	}
	if err := validateRestoredMemes(staging, manifest.FormatVersion); err != nil {
		return err
	}
	if err := validateRestoredAudiobooks(staging, b.dataDir); err != nil {
		return err
	}

	pool, err := pgxpool.New(ctx, b.databaseURL)
	if err != nil {
		return fmt.Errorf("connect to database: %w", err)
	}
	defer pool.Close()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire database connection: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "BEGIN"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.Exec(context.Background(), "ROLLBACK")
		}
	}()

	if _, err := conn.Exec(ctx, "TRUNCATE TABLE meme_share_links, meme_tags, user_favorites, reel_sessions, meme_audit_logs, tags, memes, app_user_readd_required, app_user_audiobook_tag_restrictions, app_users, audiobook_tags, audiobook_bookmarks, audiobook_favorites, audiobook_progress, audiobook_playback_sessions, audiobook_listening_stats, audiobook_uploads, audiobooks, audiobook_series RESTART IDENTITY CASCADE"); err != nil {
		return fmt.Errorf("clear current database: %w", err)
	}
	for _, table := range portableBackupTables {
		if !table.inFormat(manifest.FormatVersion) {
			continue
		}
		csvFile, err := os.Open(filepath.Join(staging, "database", table.name+".csv"))
		if err != nil {
			return err
		}
		_, copyErr := conn.Conn().PgConn().CopyFrom(ctx, csvFile, fmt.Sprintf("COPY %s (%s) FROM STDIN WITH (FORMAT CSV, HEADER TRUE)", table.name, table.columnsForFormat(manifest.FormatVersion)))
		_ = csvFile.Close()
		if copyErr != nil {
			return fmt.Errorf("restore table %s: %w", table.name, copyErr)
		}
	}
	for _, table := range []string{"tags", "meme_audit_logs"} {
		query := fmt.Sprintf("SELECT setval(pg_get_serial_sequence('%s','id'), GREATEST(COALESCE((SELECT MAX(id) FROM %s), 0), 1), (SELECT COUNT(*) > 0 FROM %s))", table, table, table)
		if _, err := conn.Exec(ctx, query); err != nil {
			return fmt.Errorf("restore %s sequence: %w", table, err)
		}
	}

	if manifest.FormatVersion < 5 {
		if err := invalidateLegacySessions(ctx, conn); err != nil {
			return err
		}
	}

	rollbackFiles, finishFiles, err := b.swapMediaDirectories(staging)
	if err != nil {
		return err
	}
	// The media directories are already swapped, and a failed commit swaps
	// them back. A commit cancelled while in flight may still have been
	// applied, which would leave the restored database pointing at the old
	// media, so once sent it is not cancelled. Up to here a cancel still
	// rolls everything back and leaves the server as it was; the swap above
	// does not watch the context, so check it once more.
	if err := ctx.Err(); err != nil {
		rollbackFiles()
		return err
	}
	if _, err := conn.Exec(context.WithoutCancel(ctx), "COMMIT"); err != nil {
		rollbackFiles()
		return fmt.Errorf("commit restored database: %w", err)
	}
	committed = true
	finishFiles()
	return nil
}

// invalidateLegacySessions runs after restoring an archive older than format
// 5, which did not record session versions: every restored account would
// otherwise sit at the schema default of 1, and a token minted at version 1
// that its owner had since logged out of (or that predates the account being
// removed) would validate again. Nothing in the archive says what the real
// versions were, so move every account past any version a token could carry.
// Everyone signs in once more after such a restore.
func invalidateLegacySessions(ctx context.Context, conn interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}) error {
	for _, table := range []string{"app_users", "app_user_readd_required"} {
		if _, err := conn.Exec(ctx, fmt.Sprintf("UPDATE %s SET session_version = EXTRACT(EPOCH FROM NOW())::BIGINT", table)); err != nil {
			return fmt.Errorf("invalidate restored sessions in %s: %w", table, err)
		}
	}
	return nil
}

func validateRestoredMemes(staging string, formatVersion int) error {
	file, err := os.Open(filepath.Join(staging, "database", "memes.csv"))
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	reader := csv.NewReader(file)
	header, err := reader.Read()
	if err != nil {
		return userErrorWrap("backup's memes CSV is unreadable", err)
	}
	// COPY imports by position, not the header labels. Validate the same schema
	// before checking stored_name so a reordered header cannot bypass the check.
	expected := strings.Split(portableBackupTables[0].columnsForFormat(formatVersion), ", ")
	if len(header) != len(expected) {
		return userError("memes CSV schema does not match backup format")
	}
	for i := range expected {
		if header[i] != expected[i] {
			return userError("memes CSV column order does not match backup format")
		}
	}
	storedNameColumn := -1
	for index, name := range header {
		if name == "stored_name" {
			storedNameColumn = index
			break
		}
	}
	if storedNameColumn < 0 {
		return userError("memes CSV is missing stored_name column")
	}
	for {
		record, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return userErrorWrap("backup's memes CSV is unreadable", err)
		}
		if storedNameColumn >= len(record) || !validStoredName(record[storedNameColumn]) {
			return userError("memes CSV contains an invalid stored file name")
		}
		storedName := record[storedNameColumn]
		if record[3] != "/uploads/"+storedName {
			return userError("memes CSV contains a noncanonical media path")
		}
		if source := strings.TrimSpace(record[8]); source != "" {
			parsed, err := url.Parse(source)
			if err != nil || parsed.Hostname() == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
				return userError("memes CSV contains an unsafe source URL")
			}
		}
		info, err := os.Stat(filepath.Join(staging, "uploads", storedName))
		if err != nil || !info.Mode().IsRegular() {
			return userError(fmt.Sprintf("backup is missing meme file uploads/%s", storedName))
		}
	}
	return nil
}

// validateRestoredAudiobooks confirms every audiobook (and cover, if set)
// referenced by the restored database has a matching file in the backup, and
// that its recorded absolute path still falls under this server's own
// audiobooks directory. Audiobooks store an absolute filesystem path rather
// than a bare file name the way memes do (see internal/audiobooks/store.go), so a
// backup taken under a different MEMEINDEX_DATA_DIR would otherwise restore
// database rows pointing at files that can never exist here.
func validateRestoredAudiobooks(staging, dataDir string) error {
	file, err := os.Open(filepath.Join(staging, "database", "audiobooks.csv"))
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	reader := csv.NewReader(file)
	header, err := reader.Read()
	if err != nil {
		return userErrorWrap("backup's audiobooks CSV is unreadable", err)
	}
	expected := strings.Split(backupTableColumns("audiobooks"), ", ")
	if len(header) != len(expected) {
		return userError("audiobooks CSV schema does not match backup format")
	}
	for i := range expected {
		if header[i] != expected[i] {
			return userError("audiobooks CSV column order does not match backup format")
		}
	}
	storagePathColumn, coverPathColumn := -1, -1
	for index, name := range header {
		switch name {
		case "storage_path":
			storagePathColumn = index
		case "cover_path":
			coverPathColumn = index
		}
	}
	if storagePathColumn < 0 || coverPathColumn < 0 {
		return userError("audiobooks CSV is missing storage_path or cover_path column")
	}
	audiobooksDir := filepath.Join(dataDir, "audiobooks")
	stagedAudiobooksDir := filepath.Join(staging, "audiobooks")
	for {
		record, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return userErrorWrap("backup's audiobooks CSV is unreadable", err)
		}
		if storagePathColumn >= len(record) {
			return userError("audiobooks CSV row is missing storage_path")
		}
		if err := requireStagedAudiobookFile(audiobooksDir, stagedAudiobooksDir, record[storagePathColumn]); err != nil {
			return err
		}
		if coverPath := strings.TrimSpace(record[coverPathColumn]); coverPath != "" {
			if err := requireStagedAudiobookFile(audiobooksDir, stagedAudiobooksDir, coverPath); err != nil {
				return err
			}
		}
	}
	return nil
}

// requireAudiobookFileUnder confirms path is a regular, existing file located
// under dir - used before a row goes into the archive on export.
func requireAudiobookFileUnder(dir, path string) error {
	rel, err := filepath.Rel(dir, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("audiobook file %q is not under the audiobooks directory", path)
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("audiobook file %q is missing", path)
	}
	return nil
}

// requireStagedAudiobookFile is requireAudiobookFileUnder's restore-side
// counterpart: storagePath is this server's own (not yet applied) absolute
// path from the restored CSV, which it maps onto the equivalent path inside
// the extracted backup to confirm the file actually came along.
func requireStagedAudiobookFile(audiobooksDir, stagedAudiobooksDir, storagePath string) error {
	rel, err := filepath.Rel(audiobooksDir, storagePath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return userError(fmt.Sprintf("audiobook file %q does not belong under this server's data directory - the backup may be from a server with a different MEMEINDEX_DATA_DIR", storagePath))
	}
	info, err := os.Stat(filepath.Join(stagedAudiobooksDir, rel))
	if err != nil || !info.Mode().IsRegular() {
		return userError(fmt.Sprintf("backup is missing audiobook file audiobooks/%s", filepath.ToSlash(rel)))
	}
	return nil
}

func validStoredName(name string) bool {
	name = strings.TrimSpace(name)
	return name != "" && name != "." && name != ".." && filepath.Base(name) == name && !strings.ContainsAny(name, `/\\`)
}

func (b *portableBackup) swapMediaDirectories(staging string) (rollback func(), finish func(), err error) {
	type swap struct{ current, old string }
	swaps := make([]swap, 0, 2)
	rollback = func() {
		for i := len(swaps) - 1; i >= 0; i-- {
			_ = os.RemoveAll(swaps[i].current)
			if swaps[i].old != "" {
				_ = os.Rename(swaps[i].old, swaps[i].current)
			}
		}
	}
	finish = func() {
		for _, item := range swaps {
			if item.old != "" {
				_ = os.RemoveAll(item.old)
			}
		}
	}

	for _, dir := range []string{"uploads", "thumbnails", "audiobooks"} {
		current := filepath.Join(b.dataDir, dir)
		incoming := filepath.Join(staging, dir)
		old := ""
		if _, statErr := os.Stat(current); statErr == nil {
			old = filepath.Join(b.dataDir, fmt.Sprintf(".%s-before-import-%d", dir, time.Now().UnixNano()))
			if err = os.Rename(current, old); err != nil {
				rollback()
				return nil, nil, fmt.Errorf("stage current %s: %w", dir, err)
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			rollback()
			return nil, nil, statErr
		}
		if err = os.Rename(incoming, current); err != nil {
			if old != "" {
				_ = os.Rename(old, current)
			}
			rollback()
			return nil, nil, fmt.Errorf("install restored %s: %w", dir, err)
		}
		swaps = append(swaps, swap{current: current, old: old})
	}
	// The backup never includes audiobooks/tmp (in-progress upload scratch
	// space, excluded as ephemeral - see export()), so recreate it now. The
	// already-running audiobook store holds this exact path from startup and
	// has no reason to re-create it later, so without this, every upload
	// would fail with ENOENT until the app restarts.
	if err = os.MkdirAll(filepath.Join(b.dataDir, "audiobooks", "tmp"), 0o755); err != nil {
		rollback()
		return nil, nil, fmt.Errorf("recreate audiobooks tmp directory: %w", err)
	}
	return rollback, finish, nil
}

func writeTarBytes(tw *tar.Writer, name string, payload []byte) error {
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(payload)), ModTime: time.Now().UTC(), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	_, err := tw.Write(payload)
	return err
}

func addDirectoryToTar(tw *tar.Writer, root, archiveRoot string, exclude ...string) error {
	if err := tw.WriteHeader(&tar.Header{Name: archiveRoot + "/", Mode: 0o755, ModTime: time.Now().UTC(), Typeflag: tar.TypeDir}); err != nil {
		return err
	}
	info, err := os.Stat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.IsDir() {
		return err
	}
	return filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			// Background work keeps running during an export: the thumbnail
			// backfill renders into a temp file and renames it over the old
			// one. A file listed a moment ago and gone now is simply no
			// longer part of the data.
			if path != root && errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		for _, skip := range exclude {
			if relSlash == skip || strings.HasPrefix(relSlash, skip+"/") {
				if info.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		if !info.Mode().IsRegular() && !info.IsDir() {
			return fmt.Errorf("cannot back up non-regular file %s", path)
		}
		name := archiveRoot + "/" + relSlash
		if !info.IsDir() {
			return addFileToTar(tw, path, name)
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = name + "/"
		return tw.WriteHeader(header)
	})
}

// addFileToTar writes the regular file at path into the archive as name. It
// takes the size from the file it opened rather than from the directory
// listing: a file renamed over in between (a re-rendered thumbnail) would
// otherwise have one size in its tar header and another in its bytes, which
// fails the whole export. A file that has vanished since the listing is
// skipped.
func addFileToTar(tw *tar.Writer, path, name string) error {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("cannot back up non-regular file %s", path)
	}
	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return err
	}
	header.Name = name
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	_, err = io.CopyN(tw, file, info.Size())
	return err
}

const (
	defaultMaxExtractBytes   int64 = 64 << 30
	defaultMaxExtractEntries       = 1000000
)

func extractPortableArchive(source io.Reader, destination string) error {
	return extractPortableArchiveWithLimits(source, destination, defaultMaxExtractBytes, defaultMaxExtractEntries)
}

// readErrorRecorder remembers the error its reader failed with, so a caller of
// io.Copy can tell a failed read from a failed write.
type readErrorRecorder struct {
	r   io.Reader
	err error
}

func (r *readErrorRecorder) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

func extractPortableArchiveWithLimits(source io.Reader, destination string, maxBytes int64, maxEntries int) error {
	// Clean first so the containment check below compares like with like: a
	// data directory configured with forward slashes on Windows would never
	// prefix-match the backslash paths filepath.Join produces.
	destination = filepath.Clean(destination)
	gz, err := gzip.NewReader(source)
	if err != nil {
		return userError("file is not a valid MemeIndex backup")
	}
	defer func() { _ = gz.Close() }()
	// A backup is one gzip member (see the export). Stop at its end, so the
	// drain after the tar loop checks its trailer and bytes after it are
	// ignored as they always were - with multistream on, gzip would try to
	// read them as the next member's header.
	gz.Multistream(false)
	tr := tar.NewReader(gz)
	var expanded int64
	entries := 0
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return userErrorWrap("the backup archive is truncated or damaged", err)
		}
		entries++
		if entries > maxEntries || header.Size < 0 || header.Size > maxBytes-expanded {
			return userError("backup exceeds extraction limits")
		}
		expanded += header.Size
		name := strings.TrimPrefix(filepath.ToSlash(header.Name), "./")
		clean := filepath.ToSlash(filepath.Clean(name))
		allowed := clean == "manifest.json" || strings.HasPrefix(clean, "database/") || clean == "uploads" || strings.HasPrefix(clean, "uploads/") || clean == "thumbnails" || strings.HasPrefix(clean, "thumbnails/") || clean == "audiobooks" || strings.HasPrefix(clean, "audiobooks/")
		if name == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || filepath.IsAbs(name) || !allowed {
			return userError(fmt.Sprintf("backup contains invalid path %q", header.Name))
		}
		target := filepath.Join(destination, filepath.FromSlash(clean))
		if target != destination && !strings.HasPrefix(target, destination+string(os.PathSeparator)) {
			return userError(fmt.Sprintf("backup path escapes destination: %q", header.Name))
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			file, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return fmt.Errorf("extract %s: %w", clean, err)
			}
			contents := &readErrorRecorder{r: tr}
			_, copyErr := io.Copy(file, contents)
			closeErr := file.Close()
			if copyErr != nil && contents.err != nil {
				// Reading the archive failed (cut short, corrupt, or the
				// connection it streams over broke), as opposed to writing
				// the file here: the admin's to sort out, like a failure
				// reading an entry's header above.
				return userErrorWrap("the backup archive is truncated or damaged", copyErr)
			}
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		default:
			return userError(fmt.Sprintf("backup contains unsupported entry %q", header.Name))
		}
	}
	// Read the gzip stream to its end. The tar reader stops at the
	// end-of-archive marker, short of the gzip trailer, and only there does
	// gzip check the CRC and length of everything decompressed: without this
	// a backup changed in storage or transit (a flipped bit in a stored
	// block, a cut-off trailer) restores silently. Only to the end of the
	// gzip member (see Multistream above); what's left of the tar stream
	// counts against the size limit.
	remaining := maxBytes - expanded
	n, err := io.Copy(io.Discard, io.LimitReader(gz, remaining+1))
	if err != nil { // io.Discard never fails, so this is the read side
		return userErrorWrap("the backup archive is truncated or damaged", err)
	}
	if n > remaining {
		return userError("backup exceeds extraction limits")
	}
	return nil
}

// adminLastBackup summarises the newest completed backup for the dashboard.
type adminLastBackup struct {
	CompletedAt time.Time `json:"completed_at"`
	SizeBytes   int64     `json:"size_bytes"`
	Stale       bool      `json:"stale"`
}

// adminBackupStaleAfter is how old the newest backup may get before the
// dashboard flags it.
const adminBackupStaleAfter = 7 * 24 * time.Hour

// lastCompletedBackup finds the newest backup directory whose manifest is
// valid and whose parts are all present. It returns nil when there is none.
func (b *portableBackup) lastCompletedBackup(now time.Time) (*adminLastBackup, error) {
	entries, err := os.ReadDir(b.backupDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var latest *backupPartsManifest
	for _, entry := range entries {
		if !entry.IsDir() || !backupIDPattern.MatchString(entry.Name()) {
			continue
		}
		dir := filepath.Join(b.backupDir(), entry.Name())
		manifest, err := readBackupPartsManifest(filepath.Join(dir, backupManifestFilename(entry.Name())))
		if err != nil || manifest.BackupID != entry.Name() || !backupPartsPresent(dir, manifest.Parts) {
			continue
		}
		if latest == nil || manifest.CreatedAt.After(latest.CreatedAt) {
			m := manifest
			latest = &m
		}
	}
	if latest == nil {
		return nil, nil
	}
	return &adminLastBackup{
		CompletedAt: latest.CreatedAt,
		SizeBytes:   latest.TotalSizeBytes,
		Stale:       now.Sub(latest.CreatedAt) > adminBackupStaleAfter,
	}, nil
}
