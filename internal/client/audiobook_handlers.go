package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"memeindex/internal/audiobooks"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// audiobookUploadChunkLimit bounds a single PATCH chunk, independent of the
// overall file size. It exists to stop one request from holding an
// unbounded amount of request body open regardless of how large the whole
// audiobook is allowed to be.
const audiobookUploadChunkLimit = 64 << 20 // 64 MiB

// audiobookUploadStaleAfter is how long an upload session can go without a
// chunk before the nightly sweep treats it as abandoned and reclaims its temp
// file.
const audiobookUploadStaleAfter = 24 * time.Hour

// audiobookUploadLocks guards each upload's temp file against being renamed
// away (complete) or deleted (abort, the stale-upload sweep) while a chunk is
// still being written to it. Chunk writes take the shared (read) side so
// several of them can run at once for the same upload - each writes to its
// own byte range of the pre-sized temp file, so they don't interfere with
// each other - while completing/aborting/reclaiming the upload takes the
// exclusive side and so waits for any in-flight chunk writes to finish first.
//
// Entries are reference-counted: every caller holds a reference from before
// it starts waiting on the mutex until after it has released it, and the
// entry is deleted when the last reference goes. So an id from the URL that
// names no upload (or one whose complete fails, or that the sweeper reclaims)
// never leaves an entry behind, and an entry is never deleted while another
// request is still queued on its mutex - which would let the next request
// create a second mutex for the same upload.
var (
	audiobookUploadLocksMu sync.Mutex
	audiobookUploadLocks   = map[string]*audiobookUploadLock{}
)

type audiobookUploadLock struct {
	mu   sync.RWMutex
	refs int // guarded by audiobookUploadLocksMu
}

func acquireAudiobookUploadLock(id string) *audiobookUploadLock {
	audiobookUploadLocksMu.Lock()
	defer audiobookUploadLocksMu.Unlock()
	lock := audiobookUploadLocks[id]
	if lock == nil {
		lock = &audiobookUploadLock{}
		audiobookUploadLocks[id] = lock
	}
	lock.refs++
	return lock
}

func releaseAudiobookUploadLock(id string, lock *audiobookUploadLock) {
	audiobookUploadLocksMu.Lock()
	defer audiobookUploadLocksMu.Unlock()
	lock.refs--
	if lock.refs == 0 {
		delete(audiobookUploadLocks, id)
	}
}

// lockAudiobookUploadShared takes the shared side of id's lock (a chunk
// write) and returns the function that releases it.
func lockAudiobookUploadShared(id string) (unlock func()) {
	lock := acquireAudiobookUploadLock(id)
	lock.mu.RLock()
	return func() {
		lock.mu.RUnlock()
		releaseAudiobookUploadLock(id, lock)
	}
}

// lockAudiobookUploadExclusive takes the exclusive side of id's lock
// (complete, abort, discard), first waiting for in-flight chunk writes, and
// returns the function that releases it.
func lockAudiobookUploadExclusive(id string) (unlock func()) {
	lock := acquireAudiobookUploadLock(id)
	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		releaseAudiobookUploadLock(id, lock)
	}
}

// audiobookUploadLockCount reports how many upload ids have a lock entry.
func audiobookUploadLockCount() int {
	audiobookUploadLocksMu.Lock()
	defer audiobookUploadLocksMu.Unlock()
	return len(audiobookUploadLocks)
}

func audiobookMaxBytes(cfg Config) int64 {
	if cfg.MaxAudiobookBytes > 0 {
		return cfg.MaxAudiobookBytes
	}
	return 20 << 30 // 20 GiB
}

func (s *Server) handleAudiobooks(w http.ResponseWriter, r *http.Request) {
	if s.audiobooks == nil {
		http.Error(w, "audiobooks require a database", http.StatusNotImplemented)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	session, _ := sessionFromContext(r.Context())
	userID := currentAudiobookUserID(r)
	filter := audiobooks.ListFilter{
		SeriesID: strings.TrimSpace(r.URL.Query().Get("series_id")),
		Author:   strings.TrimSpace(r.URL.Query().Get("author")),
		Tag:      strings.ToLower(strings.TrimSpace(r.URL.Query().Get("tag"))),
		Search:   strings.TrimSpace(r.URL.Query().Get("q")),
	}
	if s.auth.enabled() {
		filter.RestrictToTags = session.Permissions.AudiobookTagRestriction
	}
	switch strings.TrimSpace(r.URL.Query().Get("filter")) {
	case "favorites":
		filter.Favorite = true
	case "started":
		filter.Started = true
	case "finished":
		filter.Finished = true
	}
	// Paging is opt-in: without ?limit= this still returns every match. With
	// it, one extra row is fetched just to learn whether another page exists.
	limit := min(parseQueryInt(r, "limit", 0), maxAudiobookPageSize)
	if limit > 0 {
		filter.Limit = limit + 1
		filter.Offset = max(parseQueryInt(r, "offset", 0), 0)
	}
	items, err := s.audiobooks.ListAudiobooks(r.Context(), userID, filter)
	if err != nil {
		log.Printf("list audiobooks failed: %v", err)
		http.Error(w, "failed to load audiobooks", http.StatusInternalServerError)
		return
	}
	hasMore := limit > 0 && len(items) > limit
	if hasMore {
		items = items[:limit]
	}

	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		out = append(out, audiobookWithProgressJSON(item))
	}
	writeJSON(w, http.StatusOK, map[string]any{"audiobooks": out, "has_more": hasMore})
}

// maxAudiobookPageSize caps ?limit= on /api/audiobooks. It's generous because
// the client re-requests everything it has already scrolled in (from offset
// 0) when it refreshes the list after an edit, upload, or delete.
const maxAudiobookPageSize = 1000

// handleAudiobookByID serves /api/audiobooks/{id} and /api/audiobooks/{id}/progress.
func (s *Server) handleAudiobookByID(w http.ResponseWriter, r *http.Request) {
	if s.audiobooks == nil {
		http.Error(w, "audiobooks require a database", http.StatusNotImplemented)
		return
	}

	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/audiobooks/"), "/")
	if rest == "" || strings.HasPrefix(rest, "uploads") {
		http.NotFound(w, r)
		return
	}
	parts := strings.SplitN(rest, "/", 2)
	id := parts[0]
	action := ""
	if len(parts) == 2 {
		action = parts[1]
	}

	// The per-user state endpoints don't load the book themselves; without this
	// a tag-restricted account could still write progress, heartbeats and
	// favorites against (and so probe for) books it is not allowed to see.
	switch action {
	case "progress", "playback-heartbeat", "playback-elsewhere", "playback-elsewhere/pause", "favorite", "series":
		if !s.requireVisibleAudiobook(w, r, id) {
			return
		}
	}

	switch {
	case action == "" && r.Method == http.MethodGet:
		s.getAudiobook(w, r, id)
	case action == "" && r.Method == http.MethodDelete:
		s.deleteAudiobook(w, r, id)
	case action == "" && r.Method == http.MethodPatch:
		s.updateAudiobookMetadata(w, r, id)
	case action == "cover" && r.Method == http.MethodPut:
		s.replaceAudiobookCover(w, r, id)
	case action == "cover" && r.Method == http.MethodDelete:
		s.removeAudiobookCover(w, r, id)
	case action == "tags" && r.Method == http.MethodGet:
		s.listAudiobookTags(w, r, id)
	case action == "tags" && r.Method == http.MethodPut:
		s.replaceAudiobookTags(w, r, id)
	case action == "progress" && r.Method == http.MethodGet:
		s.getAudiobookProgress(w, r, id)
	case action == "progress" && r.Method == http.MethodPut:
		s.saveAudiobookProgress(w, r, id)
	case action == "playback-heartbeat" && r.Method == http.MethodPut:
		s.saveAudiobookPlaybackHeartbeat(w, r, id)
	case action == "playback-elsewhere" && r.Method == http.MethodGet:
		s.getAudiobookPlaybackElsewhere(w, r, id)
	case action == "playback-elsewhere/pause" && r.Method == http.MethodPost:
		s.pauseAudiobookPlaybackElsewhere(w, r, id)
	case action == "bookmarks" && r.Method == http.MethodGet:
		s.listAudiobookBookmarks(w, r, id)
	case action == "bookmarks" && r.Method == http.MethodPost:
		s.createAudiobookBookmark(w, r, id)
	case strings.HasPrefix(action, "bookmarks/") && strings.HasSuffix(action, "/use") && r.Method == http.MethodPost:
		s.useAudiobookBookmark(w, r, id, strings.TrimSuffix(strings.TrimPrefix(action, "bookmarks/"), "/use"))
	case strings.HasPrefix(action, "bookmarks/") && r.Method == http.MethodDelete:
		s.deleteAudiobookBookmark(w, r, id, strings.TrimPrefix(action, "bookmarks/"))
	case action == "favorite" && r.Method == http.MethodPut:
		s.favoriteAudiobook(w, r, id)
	case action == "favorite" && r.Method == http.MethodDelete:
		s.unfavoriteAudiobook(w, r, id)
	case action == "series" && r.Method == http.MethodPut:
		s.setAudiobookSeries(w, r, id)
	case action == "listening-history" && r.Method == http.MethodGet:
		s.getAudiobookListeningHistory(w, r, id)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// audiobookVisibleToSession reports whether a tag-restricted account (see
// authPermissions.AudiobookTagRestriction) is allowed to see this particular
// audiobook. An account with no restriction set, or when auth is disabled
// entirely, can see everything it otherwise has permission to.
func audiobookVisibleToSession(session authSession, record audiobooks.Record, authEnabled bool) bool {
	if !authEnabled {
		return true
	}
	restriction := session.Permissions.AudiobookTagRestriction
	if len(restriction) == 0 {
		return true
	}
	for _, tag := range record.Tags {
		for _, allowed := range restriction {
			if tag == allowed {
				return true
			}
		}
	}
	return false
}

// loadVisibleAudiobook loads an audiobook for the current session, writing a
// 404 (missing, or hidden by a tag restriction - the same answer either way,
// so a restricted account can't probe for hidden ids) or a 500 and returning
// ok=false when the caller should stop.
func (s *Server) loadVisibleAudiobook(w http.ResponseWriter, r *http.Request, id string) (audiobooks.Record, authSession, bool) {
	session, _ := sessionFromContext(r.Context())
	record, err := s.audiobooks.GetAudiobook(r.Context(), id)
	if errors.Is(err, audiobooks.ErrNotFound) {
		http.NotFound(w, r)
		return audiobooks.Record{}, session, false
	}
	if err != nil {
		log.Printf("get audiobook failed: %v", err)
		http.Error(w, "failed to load audiobook", http.StatusInternalServerError)
		return audiobooks.Record{}, session, false
	}
	if !audiobookVisibleToSession(session, record, s.auth.enabled()) {
		http.NotFound(w, r)
		return audiobooks.Record{}, session, false
	}
	return record, session, true
}

// loadEditableAudiobook is loadVisibleAudiobook plus the edit check shared by
// the metadata, cover and tag endpoints.
func (s *Server) loadEditableAudiobook(w http.ResponseWriter, r *http.Request, id string) (audiobooks.Record, bool) {
	record, session, ok := s.loadVisibleAudiobook(w, r, id)
	if !ok {
		return audiobooks.Record{}, false
	}
	if !audiobookEditAllowed(session, record, s.auth.enabled()) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "only the uploader or someone with delete-audiobooks access can edit this audiobook"})
		return audiobooks.Record{}, false
	}
	return record, true
}

func (s *Server) getAudiobook(w http.ResponseWriter, r *http.Request, id string) {
	record, _, ok := s.loadVisibleAudiobook(w, r, id)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, audiobookJSON(record))
}

func (s *Server) deleteAudiobook(w http.ResponseWriter, r *http.Request, id string) {
	record, session, ok := s.loadVisibleAudiobook(w, r, id)
	if !ok {
		return
	}

	isOwner := session.UserID != "" && session.UserID == record.UploadedByUserID
	if !isOwner && !hasPermission(session.Permissions, permissionDeleteAudiobooks) && s.auth.enabled() {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "only the uploader or someone with delete-audiobooks access can delete this audiobook"})
		return
	}

	// The row is deleted before its files are removed below; a request
	// cancelled in between would leave the files on disk with nothing pointing
	// at them, so once the delete starts it runs to the end.
	deleted, err := s.audiobooks.DeleteAudiobook(context.WithoutCancel(r.Context()), id)
	if err != nil {
		log.Printf("delete audiobook failed: %v", err)
		http.Error(w, "failed to delete audiobook", http.StatusInternalServerError)
		return
	}
	if err := os.Remove(deleted.StoragePath); err != nil && !os.IsNotExist(err) {
		log.Printf("delete audiobook file failed: %v", err)
	}
	clearAudiobookRemuxFailure(deleted.StoragePath)
	if deleted.CoverPath != "" {
		if err := os.Remove(deleted.CoverPath); err != nil && !os.IsNotExist(err) {
			log.Printf("delete audiobook cover art failed: %v", err)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// audiobookEditAllowed governs metadata/cover/tag edits: whoever is trusted
// to delete an audiobook outright is trusted to fix its metadata, which is
// strictly less destructive, so this reuses permissionDeleteAudiobooks rather
// than adding a whole separate permission just for edits.
func audiobookEditAllowed(session authSession, record audiobooks.Record, authEnabled bool) bool {
	if !authEnabled {
		return true
	}
	isOwner := session.UserID != "" && session.UserID == record.UploadedByUserID
	return isOwner || hasPermission(session.Permissions, permissionDeleteAudiobooks)
}

func (s *Server) updateAudiobookMetadata(w http.ResponseWriter, r *http.Request, id string) {
	if _, ok := s.loadEditableAudiobook(w, r, id); !ok {
		return
	}

	var payload struct {
		Title    *string `json:"title"`
		Author   *string `json:"author"`
		Narrator *string `json:"narrator"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&payload); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if payload.Title != nil {
		trimmed := strings.TrimSpace(*payload.Title)
		if trimmed == "" {
			http.Error(w, "title cannot be empty", http.StatusBadRequest)
			return
		}
		if len(trimmed) > 500 {
			trimmed = trimmed[:500]
		}
		payload.Title = &trimmed
	}
	if payload.Author != nil {
		trimmed := strings.TrimSpace(*payload.Author)
		if len(trimmed) > 300 {
			trimmed = trimmed[:300]
		}
		payload.Author = &trimmed
	}
	if payload.Narrator != nil {
		trimmed := strings.TrimSpace(*payload.Narrator)
		if len(trimmed) > 300 {
			trimmed = trimmed[:300]
		}
		payload.Narrator = &trimmed
	}

	updated, err := s.audiobooks.UpdateAudiobookMetadata(r.Context(), id, payload.Title, payload.Author, payload.Narrator)
	if errors.Is(err, audiobooks.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("update audiobook metadata failed: %v", err)
		http.Error(w, "failed to update audiobook", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, audiobookJSON(updated))
}

// audiobookCoverMaxBytes bounds a replacement cover upload. Covers are small
// images, not media files, so this is far tighter than the audiobook upload
// limit itself.
const audiobookCoverMaxBytes = 8 << 20 // 8 MiB

func (s *Server) replaceAudiobookCover(w http.ResponseWriter, r *http.Request, id string) {
	if _, ok := s.loadEditableAudiobook(w, r, id); !ok {
		return
	}
	if s.enforceRateLimit(w, r, s.writeLimiter, "audiobook-cover") {
		return
	}

	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, audiobookCoverMaxBytes))
	if err != nil {
		http.Error(w, "cover image is too large", http.StatusRequestEntityTooLarge)
		return
	}
	// Sniffed from the bytes themselves, the same reasoning as
	// audiobooks.SniffMimeType: never trust a client-supplied Content-Type for
	// something that gets served back out to other viewers.
	switch http.DetectContentType(data) {
	case "image/jpeg", "image/png", "image/webp", "image/gif":
	default:
		http.Error(w, "cover must be a JPEG, PNG, WEBP, or GIF image", http.StatusBadRequest)
		return
	}

	updated, err := s.audiobooks.SetAudiobookCover(r.Context(), id, data)
	if errors.Is(err, audiobooks.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("set audiobook cover failed: %v", err)
		http.Error(w, "failed to update cover", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, audiobookJSON(updated))
}

func (s *Server) removeAudiobookCover(w http.ResponseWriter, r *http.Request, id string) {
	if _, ok := s.loadEditableAudiobook(w, r, id); !ok {
		return
	}

	updated, err := s.audiobooks.RemoveAudiobookCover(r.Context(), id)
	if errors.Is(err, audiobooks.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("remove audiobook cover failed: %v", err)
		http.Error(w, "failed to remove cover", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, audiobookJSON(updated))
}

func (s *Server) listAudiobookTags(w http.ResponseWriter, r *http.Request, id string) {
	if _, _, ok := s.loadVisibleAudiobook(w, r, id); !ok {
		return
	}

	tags, err := s.audiobooks.ListAudiobookTags(r.Context(), id)
	if err != nil {
		log.Printf("list audiobook tags failed: %v", err)
		http.Error(w, "failed to load tags", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tags": tags})
}

func (s *Server) replaceAudiobookTags(w http.ResponseWriter, r *http.Request, id string) {
	if _, ok := s.loadEditableAudiobook(w, r, id); !ok {
		return
	}

	var payload struct {
		Tags []string `json:"tags"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&payload); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if len(payload.Tags) > 50 {
		http.Error(w, "too many tags", http.StatusBadRequest)
		return
	}

	tags, err := s.audiobooks.ReplaceAudiobookTags(r.Context(), id, payload.Tags)
	if err != nil {
		log.Printf("replace audiobook tags failed: %v", err)
		http.Error(w, "failed to update tags", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tags": tags})
}

// getAudiobookProgress lets the player read the latest saved position at open
// time, rather than trusting whatever the library list had when it was loaded
// - that copy goes stale as soon as the book is played on another device.
func (s *Server) getAudiobookProgress(w http.ResponseWriter, r *http.Request, id string) {
	position, ok, err := s.audiobooks.GetProgress(r.Context(), id, currentAudiobookUserID(r))
	if err != nil {
		log.Printf("get audiobook progress failed: %v", err)
		http.Error(w, "failed to load progress", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"found": ok, "position_seconds": position})
}

func (s *Server) saveAudiobookProgress(w http.ResponseWriter, r *http.Request, id string) {
	var payload struct {
		PositionSeconds float64 `json:"positionSeconds"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&payload); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if payload.PositionSeconds < 0 {
		payload.PositionSeconds = 0
	}

	userID := currentAudiobookUserID(r)
	if err := s.audiobooks.SaveProgress(r.Context(), id, userID, payload.PositionSeconds); err != nil {
		log.Printf("save audiobook progress failed: %v", err)
		http.Error(w, "failed to save progress", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// audiobookPlaybackActiveWindow is how recently another device's heartbeat
// must have landed for that device to still count as "playing right now"
// rather than a stale session left over from a tab that was closed without a
// clean pause.
const audiobookPlaybackActiveWindow = 20 * time.Second

// audiobookPlaybackStopPendingGrace widens the active window for the "has the
// other device picked up my stop request yet" check. A device can be flagged
// while its last heartbeat was already most of the active window old; without
// this extra time, it would age out of the check partway through the client's
// confirm loop and look like it had stopped when it simply never answered.
const audiobookPlaybackStopPendingGrace = 15 * time.Second

// audiobookDeviceIDMaxLen bounds the client-supplied device id. It's just an
// opaque label a browser invents for itself to tell its own heartbeats apart
// from another device's, not anything that needs to carry real identity.
const audiobookDeviceIDMaxLen = 128

func (s *Server) saveAudiobookPlaybackHeartbeat(w http.ResponseWriter, r *http.Request, id string) {
	var payload struct {
		DeviceID        string  `json:"deviceId"`
		PositionSeconds float64 `json:"positionSeconds"`
		IsPlaying       bool    `json:"isPlaying"`
		Resumed         bool    `json:"resumed"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&payload); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	deviceID := strings.TrimSpace(payload.DeviceID)
	if deviceID == "" || len(deviceID) > audiobookDeviceIDMaxLen {
		http.Error(w, "deviceId is required", http.StatusBadRequest)
		return
	}
	if payload.PositionSeconds < 0 {
		payload.PositionSeconds = 0
	}

	stopRequested, err := s.audiobooks.HeartbeatPlaybackSession(r.Context(), id, currentAudiobookUserID(r), deviceID, payload.PositionSeconds, payload.IsPlaying, payload.Resumed)
	if err != nil {
		log.Printf("audiobook playback heartbeat failed: %v", err)
		http.Error(w, "failed to record playback heartbeat", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"stopRequested": stopRequested})
}

func (s *Server) getAudiobookPlaybackElsewhere(w http.ResponseWriter, r *http.Request, id string) {
	deviceID := strings.TrimSpace(r.URL.Query().Get("deviceId"))
	if deviceID == "" || len(deviceID) > audiobookDeviceIDMaxLen {
		http.Error(w, "deviceId is required", http.StatusBadRequest)
		return
	}

	now := time.Now()
	activeSince := now.Add(-audiobookPlaybackActiveWindow)
	userID := currentAudiobookUserID(r)
	session, ok, err := s.audiobooks.OtherActivePlaybackSession(r.Context(), id, userID, deviceID, activeSince)
	if err != nil {
		log.Printf("get other audiobook playback session failed: %v", err)
		http.Error(w, "failed to check other devices", http.StatusInternalServerError)
		return
	}
	stopPending, err := s.audiobooks.OtherPlaybackStopPending(r.Context(), id, userID, deviceID, activeSince.Add(-audiobookPlaybackStopPendingGrace))
	if err != nil {
		log.Printf("check pending audiobook playback stop failed: %v", err)
		http.Error(w, "failed to check other devices", http.StatusInternalServerError)
		return
	}
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"active": false, "stop_pending": stopPending})
		return
	}
	// age_seconds is measured here rather than left to the client to work out
	// from updated_at, so a phone whose clock is a few seconds off doesn't
	// resume a takeover from the wrong spot.
	ageSeconds := now.Sub(session.UpdatedAt).Seconds()
	if ageSeconds < 0 {
		ageSeconds = 0
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"active":           true,
		"position_seconds": session.PositionSeconds,
		"updated_at":       session.UpdatedAt,
		"age_seconds":      ageSeconds,
		"stop_pending":     stopPending,
	})
}

func (s *Server) pauseAudiobookPlaybackElsewhere(w http.ResponseWriter, r *http.Request, id string) {
	var payload struct {
		DeviceID string `json:"deviceId"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&payload); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	deviceID := strings.TrimSpace(payload.DeviceID)
	if deviceID == "" || len(deviceID) > audiobookDeviceIDMaxLen {
		http.Error(w, "deviceId is required", http.StatusBadRequest)
		return
	}

	if err := s.audiobooks.RequestOtherPlaybackSessionsStop(r.Context(), id, currentAudiobookUserID(r), deviceID); err != nil {
		log.Printf("request audiobook playback stop failed: %v", err)
		http.Error(w, "failed to pause other devices", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// requireVisibleAudiobook writes a 404 and returns false when the audiobook
// doesn't exist or this session's tag restriction hides it - the same answer
// either way, so a restricted account can't probe for hidden ids.
func (s *Server) requireVisibleAudiobook(w http.ResponseWriter, r *http.Request, id string) bool {
	_, _, ok := s.loadVisibleAudiobook(w, r, id)
	return ok
}

func (s *Server) listAudiobookBookmarks(w http.ResponseWriter, r *http.Request, id string) {
	if !s.requireVisibleAudiobook(w, r, id) {
		return
	}
	bookmarks, err := s.audiobooks.ListBookmarks(r.Context(), id, currentAudiobookUserID(r))
	if err != nil {
		log.Printf("list audiobook bookmarks failed: %v", err)
		http.Error(w, "failed to load bookmarks", http.StatusInternalServerError)
		return
	}
	out := make([]map[string]any, 0, len(bookmarks))
	now := time.Now()
	for _, bookmark := range bookmarks {
		// The sweeper runs daily - anything already past its expiry is
		// hidden now rather than lingering until the next pass.
		if s.audiobookBookmarkExpired(bookmark, now) {
			continue
		}
		out = append(out, s.audiobookBookmarkJSON(bookmark))
	}
	writeJSON(w, http.StatusOK, map[string]any{"bookmarks": out})
}

func (s *Server) createAudiobookBookmark(w http.ResponseWriter, r *http.Request, id string) {
	if s.enforceRateLimit(w, r, s.writeLimiter, "audiobook-bookmark") {
		return
	}

	var payload struct {
		PositionSeconds float64 `json:"positionSeconds"`
		Label           string  `json:"label"`
		// SleepTimer marks the automatic bookmark dropped when a sleep timer
		// starts. It replaces any earlier sleep-timer bookmark close by.
		SleepTimer bool `json:"sleepTimer"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&payload); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if payload.PositionSeconds < 0 {
		payload.PositionSeconds = 0
	}
	label := strings.TrimSpace(payload.Label)
	if len(label) > 200 {
		label = label[:200]
	}
	if !s.requireVisibleAudiobook(w, r, id) {
		return
	}

	userID := currentAudiobookUserID(r)
	var (
		bookmark audiobooks.Bookmark
		replaced []string
		err      error
	)
	if payload.SleepTimer {
		// Night after night of "start a timer, doze off, rewind a bit" would
		// otherwise pile up a sleep-timer bookmark every few minutes of the
		// book. Only other sleep-timer bookmarks are replaced, never ones
		// made by hand.
		bookmark, replaced, err = s.audiobooks.CreateBookmarkReplacingNearby(r.Context(), id, userID, payload.PositionSeconds,
			audiobookSleepTimerBookmarkLabel, audiobookSleepTimerBookmarkReplaceWindow.Seconds())
	} else {
		bookmark, err = s.audiobooks.CreateBookmark(r.Context(), id, userID, payload.PositionSeconds, label)
	}
	if err != nil {
		log.Printf("create audiobook bookmark failed: %v", err)
		http.Error(w, "failed to create bookmark", http.StatusInternalServerError)
		return
	}
	out := s.audiobookBookmarkJSON(bookmark)
	if replaced == nil {
		replaced = []string{}
	}
	out["replaced_bookmark_ids"] = replaced
	writeJSON(w, http.StatusCreated, out)
}

// The label the sleep timer's automatic bookmark always carries; it is also
// how earlier sleep-timer bookmarks are recognized for replacement.
const audiobookSleepTimerBookmarkLabel = "Sleep timer started"

// A new sleep-timer bookmark replaces earlier ones within this much of the
// book on either side of it.
const audiobookSleepTimerBookmarkReplaceWindow = 20 * time.Minute

// useAudiobookBookmark records a jump to a bookmark, which is what keeps it
// from expiring.
func (s *Server) useAudiobookBookmark(w http.ResponseWriter, r *http.Request, audiobookID, bookmarkID string) {
	if bookmarkID == "" || strings.Contains(bookmarkID, "/") {
		http.NotFound(w, r)
		return
	}
	// Its own bucket: jumping between bookmarks shouldn't use up the budget
	// that creating one (including the sleep timer's automatic bookmark)
	// draws from.
	if s.enforceRateLimit(w, r, s.writeLimiter, "audiobook-bookmark-use") {
		return
	}
	if !s.requireVisibleAudiobook(w, r, audiobookID) {
		return
	}
	var usedSince time.Time
	if s.config.AudiobookBookmarkExpiry > 0 {
		usedSince = time.Now().Add(-s.config.AudiobookBookmarkExpiry)
	}
	bookmark, err := s.audiobooks.TouchBookmark(r.Context(), audiobookID, bookmarkID, currentAudiobookUserID(r), usedSince)
	if errors.Is(err, audiobooks.ErrBookmarkNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("use audiobook bookmark failed: %v", err)
		http.Error(w, "failed to update bookmark", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, s.audiobookBookmarkJSON(bookmark))
}

func (s *Server) deleteAudiobookBookmark(w http.ResponseWriter, r *http.Request, audiobookID, bookmarkID string) {
	if bookmarkID == "" || strings.Contains(bookmarkID, "/") {
		http.NotFound(w, r)
		return
	}
	// Same rules as list/create/use: only through a book this account can
	// see, and only a bookmark that is on that book.
	if !s.requireVisibleAudiobook(w, r, audiobookID) {
		return
	}
	err := s.audiobooks.DeleteBookmark(r.Context(), audiobookID, bookmarkID, currentAudiobookUserID(r))
	if errors.Is(err, audiobooks.ErrBookmarkNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("delete audiobook bookmark failed: %v", err)
		http.Error(w, "failed to delete bookmark", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) favoriteAudiobook(w http.ResponseWriter, r *http.Request, id string) {
	if err := s.audiobooks.AddFavorite(r.Context(), id, currentAudiobookUserID(r)); err != nil {
		log.Printf("favorite audiobook failed: %v", err)
		http.Error(w, "failed to favorite audiobook", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) unfavoriteAudiobook(w http.ResponseWriter, r *http.Request, id string) {
	if err := s.audiobooks.RemoveFavorite(r.Context(), id, currentAudiobookUserID(r)); err != nil {
		log.Printf("unfavorite audiobook failed: %v", err)
		http.Error(w, "failed to unfavorite audiobook", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAudiobookStatsOverview serves GET /api/audiobooks/stats/overview: the
// payload behind the audiobooks "Stats" view (total time listened, current
// streak, last 30 days of daily totals, and finished-books history) for the
// signed-in user.
func (s *Server) handleAudiobookStatsOverview(w http.ResponseWriter, r *http.Request) {
	if s.audiobooks == nil {
		http.Error(w, "audiobooks require a database", http.StatusNotImplemented)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	session, _ := sessionFromContext(r.Context())
	var restrictToTags []string
	if s.auth.enabled() {
		restrictToTags = session.Permissions.AudiobookTagRestriction
	}
	overview, err := s.audiobooks.GetListeningOverview(r.Context(), currentAudiobookUserID(r), restrictToTags)
	if err != nil {
		log.Printf("get audiobook listening overview failed: %v", err)
		http.Error(w, "failed to load listening stats", http.StatusInternalServerError)
		return
	}
	finished := make([]map[string]any, 0, len(overview.FinishedBooks))
	for _, book := range overview.FinishedBooks {
		entry := map[string]any{
			"id":          book.ID,
			"title":       book.Title,
			"author":      book.Author,
			"finished_at": book.FinishedAt,
		}
		if book.CoverPath != "" {
			entry["cover_url"] = "/audiobook-cover/" + book.ID
		}
		finished = append(finished, entry)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"total_seconds_listened": overview.TotalSecondsListened,
		"streak_days":            overview.StreakDays,
		"daily_totals":           overview.DailyTotals,
		"finished_books":         finished,
	})
}

// getAudiobookListeningHistory serves GET /api/audiobooks/{id}/listening-history:
// one book's day-by-day listened seconds for the signed-in user.
func (s *Server) getAudiobookListeningHistory(w http.ResponseWriter, r *http.Request, id string) {
	session, _ := sessionFromContext(r.Context())
	record, err := s.audiobooks.GetAudiobook(r.Context(), id)
	if errors.Is(err, audiobooks.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("get audiobook (for listening history) failed: %v", err)
		http.Error(w, "failed to load listening history", http.StatusInternalServerError)
		return
	}
	if !audiobookVisibleToSession(session, record, s.auth.enabled()) {
		http.NotFound(w, r)
		return
	}
	history, err := s.audiobooks.GetBookListeningHistory(r.Context(), id, currentAudiobookUserID(r))
	if err != nil {
		log.Printf("get audiobook listening history failed: %v", err)
		http.Error(w, "failed to load listening history", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"history": history})
}

// setAudiobookSeries handles PUT /api/audiobooks/{id}/series: assigning (or,
// with a blank seriesId, clearing) an audiobook's series membership and its
// position within it. Locked down to permissionManageAudiobookSeries since
// it reorganizes a shared library, not just the caller's own view of it.
func (s *Server) setAudiobookSeries(w http.ResponseWriter, r *http.Request, id string) {
	session, _ := sessionFromContext(r.Context())
	if s.auth.enabled() && !hasPermission(session.Permissions, permissionManageAudiobookSeries) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "managing audiobook series requires the manage-audiobook-series permission"})
		return
	}

	var payload struct {
		SeriesID string   `json:"seriesId"`
		Sequence *float64 `json:"sequence"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&payload); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	var seriesID *string
	if trimmed := strings.TrimSpace(payload.SeriesID); trimmed != "" {
		seriesID = &trimmed
	}

	record, err := s.audiobooks.SetAudiobookSeries(r.Context(), id, seriesID, payload.Sequence)
	if errors.Is(err, audiobooks.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("set audiobook series failed: %v", err)
		http.Error(w, "failed to update audiobook series", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, audiobookJSON(record))
}

// handleAudiobookSeries handles /api/audiobook-series:
//
//	GET  list every series, with how many books each has
//	POST create a new series (permissionManageAudiobookSeries)
func (s *Server) handleAudiobookSeries(w http.ResponseWriter, r *http.Request) {
	if s.audiobooks == nil {
		http.Error(w, "audiobooks require a database", http.StatusNotImplemented)
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.listAudiobookSeries(w, r)
	case http.MethodPost:
		s.createAudiobookSeries(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) listAudiobookSeries(w http.ResponseWriter, r *http.Request) {
	session, _ := sessionFromContext(r.Context())
	var restrictToTags []string
	if s.auth.enabled() {
		restrictToTags = session.Permissions.AudiobookTagRestriction
	}
	series, err := s.audiobooks.ListSeries(r.Context(), restrictToTags)
	if err != nil {
		log.Printf("list audiobook series failed: %v", err)
		http.Error(w, "failed to load series", http.StatusInternalServerError)
		return
	}
	out := make([]map[string]any, 0, len(series))
	for _, item := range series {
		out = append(out, audiobookSeriesJSON(item))
	}
	writeJSON(w, http.StatusOK, map[string]any{"series": out})
}

func (s *Server) createAudiobookSeries(w http.ResponseWriter, r *http.Request) {
	session, _ := sessionFromContext(r.Context())
	if s.auth.enabled() && !hasPermission(session.Permissions, permissionManageAudiobookSeries) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "creating audiobook series requires the manage-audiobook-series permission"})
		return
	}
	if s.enforceRateLimit(w, r, s.writeLimiter, "audiobook-series") {
		return
	}

	var payload struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&payload); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(payload.Name)
	if name == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}
	if len(name) > 200 {
		name = name[:200]
	}

	series, err := s.audiobooks.CreateSeries(r.Context(), name, currentAudiobookUserID(r))
	if errors.Is(err, audiobooks.ErrSeriesNameTaken) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "a series with that name already exists"})
		return
	}
	if err != nil {
		log.Printf("create audiobook series failed: %v", err)
		http.Error(w, "failed to create series", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusCreated, audiobookSeriesJSON(series))
}

// handleAudiobookSeriesByID handles /api/audiobook-series/{id}:
//
//	PATCH  rename the series (permissionManageAudiobookSeries)
//	DELETE delete the series, un-assigning its books (permissionManageAudiobookSeries)
func (s *Server) handleAudiobookSeriesByID(w http.ResponseWriter, r *http.Request) {
	if s.audiobooks == nil {
		http.Error(w, "audiobooks require a database", http.StatusNotImplemented)
		return
	}

	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/audiobook-series/"), "/")
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}

	session, _ := sessionFromContext(r.Context())
	if s.auth.enabled() && !hasPermission(session.Permissions, permissionManageAudiobookSeries) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "managing audiobook series requires the manage-audiobook-series permission"})
		return
	}

	switch r.Method {
	case http.MethodPatch:
		s.renameAudiobookSeries(w, r, id)
	case http.MethodDelete:
		s.deleteAudiobookSeries(w, r, id)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) renameAudiobookSeries(w http.ResponseWriter, r *http.Request, id string) {
	var payload struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&payload); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(payload.Name)
	if name == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}
	if len(name) > 200 {
		name = name[:200]
	}

	series, err := s.audiobooks.RenameSeries(r.Context(), id, name)
	if errors.Is(err, audiobooks.ErrSeriesNotFound) {
		http.NotFound(w, r)
		return
	}
	if errors.Is(err, audiobooks.ErrSeriesNameTaken) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "a series with that name already exists"})
		return
	}
	if err != nil {
		log.Printf("rename audiobook series failed: %v", err)
		http.Error(w, "failed to rename series", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, audiobookSeriesJSON(series))
}

func (s *Server) deleteAudiobookSeries(w http.ResponseWriter, r *http.Request, id string) {
	err := s.audiobooks.DeleteSeries(r.Context(), id)
	if errors.Is(err, audiobooks.ErrSeriesNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("delete audiobook series failed: %v", err)
		http.Error(w, "failed to delete series", http.StatusInternalServerError)
		return
	}
	log.Printf("audiobooks: series %s deleted by %s", id, storageActorName(r))
	w.WriteHeader(http.StatusNoContent)
}

// handleAudiobookUploads handles POST /api/audiobooks/uploads: starting a new
// resumable upload session.
func (s *Server) handleAudiobookUploads(w http.ResponseWriter, r *http.Request) {
	if s.audiobooks == nil {
		http.Error(w, "audiobooks require a database", http.StatusNotImplemented)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.enforceRateLimit(w, r, s.writeLimiter, "audiobook-upload") {
		return
	}

	var payload struct {
		Filename   string `json:"filename"`
		MimeType   string `json:"mimeType"`
		Title      string `json:"title"`
		Author     string `json:"author"`
		TotalBytes int64  `json:"totalBytes"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&payload); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	filename := strings.TrimSpace(payload.Filename)
	if filename == "" {
		http.Error(w, "filename is required", http.StatusBadRequest)
		return
	}
	if payload.TotalBytes <= 0 {
		http.Error(w, "totalBytes must be positive", http.StatusBadRequest)
		return
	}
	if payload.TotalBytes > audiobookMaxBytes(s.config) {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "file exceeds the configured audiobook size limit"})
		return
	}

	// Title/author are left exactly as typed, including blank: CompleteUpload
	// fills in whatever ffprobe reads from the file's own tags first, and only
	// falls back to the filename if neither the user nor the file supplied one.
	upload, err := s.audiobooks.CreateUpload(r.Context(), audiobooks.UploadSeed{
		UserID:     currentAudiobookUserID(r),
		Title:      strings.TrimSpace(payload.Title),
		Author:     strings.TrimSpace(payload.Author),
		Filename:   filename,
		MimeType:   strings.TrimSpace(payload.MimeType),
		TotalBytes: payload.TotalBytes,
	})
	if err != nil {
		log.Printf("create audiobook upload failed: %v", err)
		http.Error(w, "failed to start upload", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusCreated, audiobookUploadJSON(upload))
}

// handleAudiobookUploadByID handles the per-upload routes:
//
//	GET    /api/audiobooks/uploads/{id}          status (how many bytes received so far)
//	PATCH  /api/audiobooks/uploads/{id}          append the next chunk (Upload-Offset header)
//	DELETE /api/audiobooks/uploads/{id}          abort and discard the partial upload
//	POST   /api/audiobooks/uploads/{id}/complete finalize into a saved audiobook
func (s *Server) handleAudiobookUploadByID(w http.ResponseWriter, r *http.Request) {
	if s.audiobooks == nil {
		http.Error(w, "audiobooks require a database", http.StatusNotImplemented)
		return
	}

	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/audiobooks/uploads/"), "/")
	if rest == "" {
		http.NotFound(w, r)
		return
	}
	parts := strings.SplitN(rest, "/", 2)
	id := parts[0]
	action := ""
	if len(parts) == 2 {
		action = parts[1]
	}

	switch {
	case action == "" && r.Method == http.MethodGet:
		s.getAudiobookUploadStatus(w, r, id)
	case action == "" && r.Method == http.MethodPatch:
		s.appendAudiobookUploadChunk(w, r, id)
	case action == "" && r.Method == http.MethodDelete:
		s.abortAudiobookUpload(w, r, id)
	case action == "complete" && r.Method == http.MethodPost:
		s.completeAudiobookUpload(w, r, id)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) getAudiobookUploadStatus(w http.ResponseWriter, r *http.Request, id string) {
	upload, err := s.audiobooks.GetUpload(r.Context(), id, currentAudiobookUserID(r))
	if errors.Is(err, audiobooks.ErrUploadNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("get audiobook upload failed: %v", err)
		http.Error(w, "failed to load upload", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, audiobookUploadJSON(upload))
}

func (s *Server) appendAudiobookUploadChunk(w http.ResponseWriter, r *http.Request, id string) {
	if s.enforceRateLimit(w, r, s.writeLimiter, "audiobook-upload") {
		return
	}

	offset, err := strconv.ParseInt(r.Header.Get("Upload-Offset"), 10, 64)
	if err != nil || offset < 0 {
		http.Error(w, "a valid Upload-Offset header is required", http.StatusBadRequest)
		return
	}

	userID := currentAudiobookUserID(r)
	// Shared, not exclusive: several chunks for this same upload can be in
	// flight at once (the client spreads one file over a few concurrent
	// connections for speed), each writing to its own offset of the
	// pre-sized temp file. Only completing/aborting the upload needs to wait
	// for all of them to finish, via the exclusive side of this lock.
	defer lockAudiobookUploadShared(id)()

	upload, err := s.audiobooks.GetUpload(r.Context(), id, userID)
	if errors.Is(err, audiobooks.ErrUploadNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("get audiobook upload failed: %v", err)
		http.Error(w, "failed to load upload", http.StatusInternalServerError)
		return
	}
	if offset >= upload.TotalBytes {
		http.Error(w, "upload offset is beyond the file size", http.StatusBadRequest)
		return
	}

	remaining := upload.TotalBytes - offset
	chunkLimit := remaining
	if chunkLimit > audiobookUploadChunkLimit {
		chunkLimit = audiobookUploadChunkLimit
	}

	file, err := os.OpenFile(upload.TempPath, os.O_WRONLY, 0o644)
	if err != nil {
		log.Printf("open audiobook upload temp file failed: %v", err)
		http.Error(w, "failed to write chunk", http.StatusInternalServerError)
		return
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		_ = file.Close()
		log.Printf("seek audiobook upload temp file failed: %v", err)
		http.Error(w, "failed to write chunk", http.StatusInternalServerError)
		return
	}
	written, copyErr := io.Copy(file, http.MaxBytesReader(w, r.Body, chunkLimit))
	closeErr := file.Close()
	if copyErr != nil {
		// A failed or partial write leaves stale bytes sitting at this
		// offset in the pre-sized temp file, but since we only record the
		// range as received below - never reached on this path - they are
		// simply overwritten by whatever chunk request retries this range.
		var tooLarge *http.MaxBytesError
		if errors.As(copyErr, &tooLarge) {
			http.Error(w, "chunk exceeds the remaining upload size", http.StatusRequestEntityTooLarge)
			return
		}
		log.Printf("write audiobook chunk failed: %v", copyErr)
		http.Error(w, "failed to write chunk", http.StatusInternalServerError)
		return
	}
	if closeErr != nil {
		log.Printf("close audiobook upload temp file failed: %v", closeErr)
		http.Error(w, "failed to write chunk", http.StatusInternalServerError)
		return
	}
	if written == 0 {
		http.Error(w, "chunk body was empty", http.StatusBadRequest)
		return
	}

	updated, err := s.audiobooks.RecordUploadRange(r.Context(), id, userID, offset, offset+written)
	if errors.Is(err, audiobooks.ErrUploadNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("record audiobook upload range failed: %v", err)
		http.Error(w, "failed to record chunk", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, audiobookUploadJSON(updated))
}

func (s *Server) completeAudiobookUpload(w http.ResponseWriter, r *http.Request, id string) {
	var payload struct {
		DurationSeconds float64 `json:"durationSeconds"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&payload); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
	}

	defer lockAudiobookUploadExclusive(id)()

	userID := currentAudiobookUserID(r)
	record, err := s.audiobooks.CompleteUpload(r.Context(), id, userID, payload.DurationSeconds)
	if errors.Is(err, audiobooks.ErrUploadNotFound) {
		http.NotFound(w, r)
		return
	}
	switch {
	case errors.Is(err, audiobooks.ErrDuplicateTitle), errors.Is(err, audiobooks.ErrNotAudio), errors.Is(err, audiobooks.ErrUploadIncomplete):
		// The uploader's to fix, and worded for them. code tells the client
		// which it is, because each needs something different: a duplicate or
		// a file that is not audio has been discarded, so the client drops its
		// resume marker and moves on, while an incomplete upload is still open
		// and the client re-sends the ranges it is missing.
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "code": audiobookUploadConflictCode(err)})
		return
	case err != nil:
		// Anything else (a failed rename, a database error) can carry file
		// paths and database text; that stays in the log.
		log.Printf("complete audiobook upload %s failed: %v", sanitizeLogField(id), err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to save the audiobook"})
		return
	}
	s.remuxUploadedAudiobookMP3(record)
	s.faststartUploadedAudiobook(record)

	writeJSON(w, http.StatusCreated, audiobookJSON(record))
}

// audiobookUploadConflictCode is the machine-readable code for each 409 that
// completeAudiobookUpload returns: "duplicate", "not_audio" or "incomplete".
func audiobookUploadConflictCode(err error) string {
	switch {
	case errors.Is(err, audiobooks.ErrDuplicateTitle):
		return "duplicate"
	case errors.Is(err, audiobooks.ErrNotAudio):
		return "not_audio"
	case errors.Is(err, audiobooks.ErrUploadIncomplete):
		return "incomplete"
	default:
		return ""
	}
}

func (s *Server) abortAudiobookUpload(w http.ResponseWriter, r *http.Request, id string) {
	defer lockAudiobookUploadExclusive(id)()

	_, err := s.audiobooks.AbortUpload(r.Context(), id, currentAudiobookUserID(r))
	if errors.Is(err, audiobooks.ErrUploadNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("abort audiobook upload failed: %v", err)
		http.Error(w, "failed to abort upload", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// startAudiobookUploadCleanupSweeper reclaims temp files for uploads that went
// quiet (a closed tab, a device that never came back) instead of leaving
// multi-gigabyte partial files on disk forever. It runs as tracked background
// work, so it stops with the server, and each sweep waits out a restore.
func (s *Server) startAudiobookUploadCleanupSweeper() {
	if s.audiobooks == nil {
		return
	}
	s.background.Go(func(ctx context.Context) {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-s.background.Quit():
				return
			case <-ticker.C:
			}
			s.sweepStaleAudiobookUploads(ctx)
		}
	})
}

func (s *Server) sweepStaleAudiobookUploads(ctx context.Context) {
	if !s.enterBackgroundJob() {
		return
	}
	defer s.leaveBackgroundJob()
	stale, err := s.audiobooks.StaleUploads(ctx, time.Now().Add(-audiobookUploadStaleAfter))
	if err != nil {
		log.Printf("list stale audiobook uploads failed: %v", err)
		return
	}
	for _, upload := range stale {
		if err := s.discardAudiobookUpload(ctx, upload); err != nil {
			log.Printf("discard stale audiobook upload failed: %v", err)
			continue
		}
		log.Printf("audiobooks: reclaimed stale upload %s (%d/%d bytes)", upload.ID, upload.ReceivedBytes, upload.TotalBytes)
	}
}

// startAudiobookBookmarkExpirySweeper deletes bookmarks nobody has used
// within the configured window (MEMEINDEX_AUDIOBOOK_BOOKMARK_EXPIRY_DAYS).
// It runs once at startup, so a server that was down at midnight doesn't
// skip a day, then at the top of every day (server local time). Against a
// window measured in months a day of slack is invisible, and the list
// endpoint hides anything already past its expiry in the meantime. Like the
// upload sweeper it is tracked background work: it stops with the server and
// waits out a restore before each sweep.
func (s *Server) startAudiobookBookmarkExpirySweeper() {
	if s.audiobooks == nil || s.config.AudiobookBookmarkExpiry <= 0 {
		return
	}
	s.background.Go(func(ctx context.Context) {
		for {
			if s.enterBackgroundJob() {
				s.sweepExpiredAudiobookBookmarks(ctx, time.Now())
				s.leaveBackgroundJob()
			}
			now := time.Now()
			// A fresh timer each day rather than a 24h ticker, so the run
			// stays on midnight across DST changes instead of drifting an hour.
			timer := time.NewTimer(nextAudiobookBookmarkSweep(now).Sub(now))
			select {
			case <-s.background.Quit():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	})
}

// nextAudiobookBookmarkSweep is the next midnight after now, in now's zone.
func nextAudiobookBookmarkSweep(now time.Time) time.Time {
	year, month, day := now.Date()
	return time.Date(year, month, day+1, 0, 0, 0, 0, now.Location())
}

func (s *Server) sweepExpiredAudiobookBookmarks(ctx context.Context, now time.Time) {
	removed, err := s.audiobooks.DeleteExpiredBookmarks(ctx, now.Add(-s.config.AudiobookBookmarkExpiry))
	if err != nil {
		log.Printf("delete expired audiobook bookmarks failed: %v", err)
		return
	}
	if removed > 0 {
		log.Printf("audiobooks: removed %d bookmark(s) unused for %s", removed, s.config.AudiobookBookmarkExpiry)
	}
}

// discardAudiobookUpload removes an in-progress upload's temp file and row.
// It holds the same lock a concurrent chunk append/complete/abort would hold,
// so it can't delete the temp file (or the row) out from under a request that
// is still writing to it. Used by the stale-upload sweeper and the admin
// discard endpoint.
func (s *Server) discardAudiobookUpload(ctx context.Context, upload audiobooks.Upload) error {
	defer lockAudiobookUploadExclusive(upload.ID)()
	if err := os.Remove(upload.TempPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove audiobook upload temp file: %w", err)
	}
	return s.audiobooks.DiscardUpload(ctx, upload.ID)
}

// backfillAudiobookMetadata catches up any audiobook stored before cover
// art/chapter/duration extraction existed. It re-probes the file already on
// disk - nothing needs to be re-uploaded - and runs once at startup, the same
// way EnsurePreviewAssets backfills meme video thumbnails. It runs as tracked
// background work: the metadata pass is one restore-pausable unit, and each
// remux after it another.
func (s *Server) backfillAudiobookMetadata(ctx context.Context) {
	if s.audiobooks == nil {
		return
	}
	if !s.enterBackgroundJob() {
		return
	}
	updated, err := s.audiobooks.BackfillMetadata(ctx)
	s.leaveBackgroundJob()
	if err != nil {
		log.Printf("audiobooks: metadata backfill failed: %v", err)
	} else if updated > 0 {
		log.Printf("audiobooks: backfilled cover art/chapters/duration for %d existing audiobook(s)", updated)
	}

	// After the metadata pass, which reads tags and cover art from the MP3s
	// this replaces. Once every MP3 is converted this finds nothing to do.
	s.remuxStoredAudiobookMP3s(ctx)
	// Then the books uploaded as M4Bs, whose index may be at the end.
	s.faststartStoredAudiobooks(ctx)
}

func (s *Server) withAudiobookMediaAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setProtectedAssetHeaders(w)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if !s.auth.enabled() {
			next.ServeHTTP(w, r)
			return
		}

		session, ok, err := s.auth.resolveSession(r)
		if err != nil {
			writeSessionUnavailable(w)
			return
		}
		if !ok || !hasPermission(session.Permissions, permissionViewAudiobooks) {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r.WithContext(contextWithSession(r.Context(), session)))
	})
}

func (s *Server) handleAudiobookMedia(w http.ResponseWriter, r *http.Request) {
	if s.audiobooks == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/audiobook-media/"), "/")
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}

	record, err := s.audiobooks.GetAudiobook(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if session, ok := sessionFromContext(r.Context()); ok && !audiobookVisibleToSession(session, record, s.auth.enabled()) {
		http.NotFound(w, r)
		return
	}

	file, err := os.Open(record.StoragePath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		http.Error(w, "failed to read audiobook", http.StatusInternalServerError)
		return
	}

	// Only a playable type is ever served as-is; anything else (including a
	// hostile type stored before uploads were validated) goes out as opaque
	// bytes. The sandbox CSP is a second wall: even if a document did render
	// here, it could run no script and would get a unique opaque origin.
	contentType := audiobooks.MediaTypeBase(record.MimeType)
	if !audiobooks.PlayableMimeType(contentType) {
		contentType = "application/octet-stream"
		w.Header().Set("Content-Disposition", "attachment")
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	// Auth and visibility have passed, so the listener's own browser may keep
	// what it fetched, as it does for meme media: above all an M4B's index,
	// several MB at the front of a long book that no-store made it download
	// again on every open. Every reuse still asks first and re-runs the checks
	// above, so revoked access stops at once; an unchanged file is answered
	// with a bodyless 304 (If-Modified-Since), and a cached range is resumed
	// with If-Range against the same Last-Modified. Shared caches keep the
	// no-store CDN headers, and the refusals above keep no-store.
	allowRevalidatedBrowserCache(w)
	http.ServeContent(w, r, record.Filename, info.ModTime(), file)
}

func (s *Server) handleAudiobookCover(w http.ResponseWriter, r *http.Request) {
	if s.audiobooks == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/audiobook-cover/"), "/")
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}

	record, err := s.audiobooks.GetAudiobook(r.Context(), id)
	if err != nil || record.CoverPath == "" {
		http.NotFound(w, r)
		return
	}
	if session, ok := sessionFromContext(r.Context()); ok && !audiobookVisibleToSession(session, record, s.auth.enabled()) {
		http.NotFound(w, r)
		return
	}

	file, err := os.Open(record.CoverPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		http.Error(w, "failed to read cover art", http.StatusInternalServerError)
		return
	}

	// Sniffed from the file's own bytes rather than assumed from the historical
	// ".jpg" extension - a user-replaced cover can be PNG/WEBP/GIF now too.
	coverType := audiobooks.MediaTypeBase(audiobooks.SniffMimeType(record.CoverPath))
	switch coverType {
	case "image/jpeg", "image/png", "image/webp", "image/gif":
	default:
		coverType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", coverType)
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeContent(w, r, "cover.jpg", info.ModTime(), file)
}

func currentAudiobookUserID(r *http.Request) string {
	session, ok := sessionFromContext(r.Context())
	if !ok {
		return ""
	}
	return session.UserID
}

// nonNilStrings normalizes a nil slice to an empty one so it serializes as
// `[]` rather than `null` - friendlier for a frontend that always expects an
// array to iterate.
func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func audiobookJSON(record audiobooks.Record) map[string]any {
	payload := map[string]any{
		"id":               record.ID,
		"title":            record.Title,
		"author":           record.Author,
		"narrator":         record.Narrator,
		"filename":         record.Filename,
		"mime_type":        record.MimeType,
		"size_bytes":       record.SizeBytes,
		"duration_seconds": record.DurationSeconds,
		"uploaded_by":      record.UploadedByUserID,
		"created_at":       record.CreatedAt,
		"stream_url":       "/audiobook-media/" + record.ID,
		"tags":             nonNilStrings(record.Tags),
	}
	if record.CoverPath != "" {
		payload["cover_url"] = "/audiobook-cover/" + record.ID
	}
	payload["chapter_count"] = len(record.Chapters)
	if len(record.Chapters) > 0 {
		payload["chapters"] = record.Chapters
	}
	if record.SeriesID != "" {
		payload["series_id"] = record.SeriesID
		payload["series_name"] = record.SeriesName
		if record.SeriesSequence != nil {
			payload["series_sequence"] = *record.SeriesSequence
		}
	}
	return payload
}

// audiobookWithProgressJSON is one /api/audiobooks list entry. It never
// carries chapters, only chapter_count: they were about 83% of the full
// list's bytes and only the player uses them, which fetches
// /api/audiobooks/{id} for them when a book opens.
func audiobookWithProgressJSON(item audiobooks.WithProgress) map[string]any {
	payload := audiobookJSON(item.Record)
	delete(payload, "chapters")
	payload["chapter_count"] = item.ChapterCount
	payload["position_seconds"] = item.PositionSeconds
	payload["is_favorite"] = item.IsFavorite
	if !item.ProgressAt.IsZero() {
		payload["progress_updated_at"] = item.ProgressAt
	}
	return payload
}

func audiobookSeriesJSON(series audiobooks.Series) map[string]any {
	topBooks := make([]map[string]any, 0, len(series.TopBooks))
	for _, book := range series.TopBooks {
		entry := map[string]any{"id": book.ID}
		if book.CoverPath != "" {
			entry["cover_url"] = "/audiobook-cover/" + book.ID
		}
		topBooks = append(topBooks, entry)
	}
	return map[string]any{
		"id":         series.ID,
		"name":       series.Name,
		"book_count": series.BookCount,
		"created_at": series.CreatedAt,
		"top_books":  topBooks,
	}
}

func (s *Server) audiobookBookmarkJSON(bookmark audiobooks.Bookmark) map[string]any {
	out := map[string]any{
		"id":               bookmark.ID,
		"position_seconds": bookmark.PositionSeconds,
		"label":            bookmark.Label,
		"created_at":       bookmark.CreatedAt,
		"last_used_at":     bookmark.LastUsedAt,
		"expires_at":       nil,
	}
	if expiresAt, ok := s.audiobookBookmarkExpiresAt(bookmark); ok {
		out["expires_at"] = expiresAt
	}
	return out
}

// audiobookBookmarkExpiresAt is when an unused bookmark will be deleted, or
// false when expiry is turned off.
func (s *Server) audiobookBookmarkExpiresAt(bookmark audiobooks.Bookmark) (time.Time, bool) {
	if s.config.AudiobookBookmarkExpiry <= 0 || bookmark.LastUsedAt.IsZero() {
		return time.Time{}, false
	}
	return bookmark.LastUsedAt.Add(s.config.AudiobookBookmarkExpiry), true
}

func (s *Server) audiobookBookmarkExpired(bookmark audiobooks.Bookmark, now time.Time) bool {
	expiresAt, ok := s.audiobookBookmarkExpiresAt(bookmark)
	return ok && !now.Before(expiresAt)
}

func audiobookUploadJSON(upload audiobooks.Upload) map[string]any {
	ranges := upload.ReceivedRanges
	if ranges == nil {
		ranges = []audiobooks.ByteRange{}
	}
	return map[string]any{
		"upload_id":       upload.ID,
		"filename":        upload.Filename,
		"title":           upload.Title,
		"author":          upload.Author,
		"total_bytes":     upload.TotalBytes,
		"received_bytes":  upload.ReceivedBytes,
		"received_ranges": ranges,
	}
}
