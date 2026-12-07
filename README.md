# MemeIndex

MemeIndex is a self-hosted meme organizer built with Go and a lightweight frontend. It is designed for messy real-world meme folders where assets can be images, videos, audio, archives, PSDs, or whatever else needs to stay searchable.

## Backend structure

- `internal/client`: HTTP-facing layer, routing, config, and middleware
- `internal/manager`: application orchestration and normalization
- `internal/accessor`: meme persistence (Postgres) and file storage
- `internal/audiobooks`: audiobook persistence (Postgres) and its admin queries

## Frontend structure

The frontend is plain JavaScript with no build step, served from `static/`:

- `static/js/*.js`: one file per area (library, home, meme modal, reel, audiobooks, admin, and so on), holding that area's functions and any state only it uses. These files only declare things, so they never run code when they load.
- `static/app.js`: shared state, page-element lookups, event wiring, and start-up. `index.html` loads it after the area files.
- `static/admin-pages.js`: the admin workspace tabs, loaded after `app.js`.

`scripts/app-scripts.test.cjs` checks that the area files read nothing but a few built-ins (such as `Map` and `Object`) while loading, that `app.js` declares no functions, and that no name is declared twice. It cannot see inside a call to one of the app's own functions, so keep area-file state to plain values. Run the frontend tests with `node --test scripts/*.test.cjs`.

Files that begin with `// @ts-check` are type-checked by TypeScript in CI, with no build step and nothing emitted: `npx --yes -p typescript@5.9.3 tsc -p tsconfig.json`. The check catches misspelled properties and calls with the wrong arguments. To bring another file in, add the directive, fix what `tsc` reports (usually a JSDoc `/** @type {HTMLInputElement} */ (...)` cast on a `querySelector` result in `app.js`), and commit both.

## Features

- Upload any file type through the browser
- Download supported YouTube, Facebook, Reddit, Instagram, TikTok, and Twitter/X links, plus direct image and video URLs, from the Import Media Link modal
- Store metadata in Postgres (required) with a dedicated tags table for suggestions
- Compute content hashes on upload so duplicate files can be skipped
- Generate lighter grid previews: a poster frame for each video and a still of each animated GIF's first frame (the viewer still plays the original), and downscaled, upright thumbnails for large or EXIF-rotated photos. JPEG, PNG and GIF need nothing extra; videos, WebP and images over 16 megapixels need `ffmpeg`
- Upload, organize into series, and listen to audiobooks with synced progress, bookmarks, a sleep timer, and listening stats
- Suggest reviewable tags for images and videos through an optional local Ollama model, and index the text the model reads off the image (plus any video transcript) so memes are searchable by their on-image caption
- Keep the original source link attached to imported link-based memes
- Preview image and video files inline
- Create unguessable share links that point straight at the file, so chat apps such as Discord show the image or video itself. Links last one year (sharing again renews them) and fall back to the authenticated meme view once expired or revoked
- Search by filename, notes, source URL, content type, and tags, resolved in the database with pagination and facet counts pushed down to SQL. Multiple words are AND-matched; `"quoted phrases"`, `-exclusions`, and `tag:`, `type:` (image/video/audio/file), `after:YYYY-MM-DD`, and `before:YYYY-MM-DD` operators narrow further
- Mark favorites for quick filtering
- Keep favorites per Discord user
- Update notes and tags after upload
- Delete files from the archive

## Run locally

MemeIndex needs Postgres. For local development, start a throwaway one with `task dev-db-up` (or the `docker run` line below), then run the app against it:

```powershell
docker run -d --name memeindex-dev-db -e POSTGRES_USER=memeindex -e POSTGRES_PASSWORD=memeindex -e POSTGRES_DB=memeindex -p 127.0.0.1:5432:5432 postgres:17
$env:GOTELEMETRY='off'
$env:MEMEINDEX_ADDR='127.0.0.1:8080'
$env:MEMEINDEX_ALLOW_ANONYMOUS='true'
$env:MEMEINDEX_DATABASE_URL='postgres://memeindex:memeindex@localhost:5432/memeindex?sslmode=disable'
go run .
```

Then open `http://localhost:8080`. This explicitly enables anonymous local operation. Use complete Discord configuration for a shared or production instance. Go 1.27.4 or newer is required (see `go.mod`).

## Run with `.env`

This repo now includes a `Taskfile.yml` so you can keep local settings in a `.env` file and inject them automatically at runtime.

1. Install `task` if you do not already have it: https://taskfile.dev
2. Copy `.env.example` to `.env`
3. Fill in your real Discord values and allowed user IDs
4. Run:

```powershell
task run
```

To build with the same env file loaded:

```powershell
task build
```

The real `.env` file is ignored by git, so secrets stay local.

## Bulk Upload Script

This repo includes a PowerShell uploader at [`scripts/upload-memes.ps1`](scripts/upload-memes.ps1) for importing a large meme folder through the normal authenticated upload API.

Example with the raw auth token:

```powershell
.\scripts\upload-memes.ps1 `
  -FolderPath "F:\Memes\Backlog" `
  -BaseUrl "https://memes.example.com" `
  -SessionToken "PASTE_THE_RAW_TOKEN_HERE" `
  -Recurse `
  -BatchSize 10
```

Example if you copied the exact `memeindex_session` cookie value from the browser instead:

```powershell
.\scripts\upload-memes.ps1 `
  -FolderPath "F:\Memes\Backlog" `
  -BaseUrl "https://memes.example.com" `
  -CookieValue "PASTE_THE_COOKIE_VALUE_HERE" `
  -Recurse
```

Session tokens are bound to a per-user session version. Logging out in the
browser (or having the account removed and re-added) advances that version and
immediately invalidates every previously issued token, including one pasted into
this script. Copy a fresh token if a bulk run starts returning `401`.

Optional flags:

- `-Tags "tag1,tag2"` applies the same comma-separated tags to every uploaded file in the batch
- `-Notes "Imported backlog"` applies the same notes field to every uploaded file in the batch
- `-DryRun` prints the files that would be uploaded without sending anything

Leave out both `-SessionToken` and `-CookieValue` only for a server running with `MEMEINDEX_ALLOW_ANONYMOUS=true`. The script exits non-zero and lists the files that could not be saved; re-running it is safe because files already in the archive are skipped as duplicates.

## Configuration

- `MEMEINDEX_ADDR`: server bind address, default `:8080`
- `MEMEINDEX_DEBUG_ADDR`: optional bind address for a separate diagnostics listener that serves Prometheus metrics at `/metrics` and `net/http/pprof` at `/debug/pprof/`. Unset by default (nothing extra is exposed). Bind it to loopback or a private interface only, e.g. `127.0.0.1:6060`; it is never mounted on the main `MEMEINDEX_ADDR` port
- `MEMEINDEX_DATA_DIR`: data directory, default `data`
- `MEMEINDEX_DATABASE_URL`: Postgres connection string. Required: MemeIndex refuses to start without it (see [Upgrading from the JSON store](#upgrading-from-the-json-store))
- `MEMEINDEX_MEDIAFETCH_YTDLP_BINARY`: path to the `yt-dlp` binary used for social-site link downloads, default `yt-dlp`
- `MEMEINDEX_MEDIAFETCH_PROXY`: optional forward proxy for downloader egress. When set, `yt-dlp` (`--proxy`) and the Go media-fetch HTTP client both route through it, so it can be an allowlist that only permits the public media hosts. When unset, MemeIndex falls back to `HTTPS_PROXY`/`HTTP_PROXY`/`ALL_PROXY`; if none are set it pins outbound downloader connections to public IP addresses only and refuses private, loopback, link-local, and reserved ranges at connect time. See [Downloader network isolation](#downloader-network-isolation)
- Import Media Link also downloads direct picture and video URLs, including Discord CDN attachments, without `yt-dlp`. Direct downloads are limited to 256 MB, retain the source URL, and use the normal duplicate detection. Paste the complete Discord attachment URL including its query parameters; unavailable or expired attachments require a fresh link.
- `MEMEINDEX_MEDIAFETCH_RETRY_INTERVAL_SECONDS`: how long failed link imports wait before retrying, default `300`
- `MEMEINDEX_MEDIAFETCH_RETRY_MAX_ATTEMPTS`: how many retry attempts failed link imports get before moving to the rejected queue, default `3`
- `MEMEINDEX_TAGSUGGEST_OLLAMA_URL`: optional Ollama base URL, for example `http://ollama:11434`
- `MEMEINDEX_TAGSUGGEST_OLLAMA_MODEL`: optional Ollama vision model name, default compose value `qwen2.5vl:3b`
- `MEMEINDEX_TAGSUGGEST_TIMEOUT_SECONDS`: request timeout for tag suggestions, default `300`
- `MEMEINDEX_TAGSUGGEST_MAX_TAGS`: max number of suggested tags to return, default `8`
- `MEMEINDEX_TAGSUGGEST_KNOWN_TAG_BUDGET`: how many frequently used archive tags to send as optional reuse hints, default `60` and capped at `60` in the model prompt
- `MEMEINDEX_TAGSUGGEST_FAST_MODE`: when `true`, uses a cheaper video path tuned for slower hardware by defaulting to 1 smaller frame and disabling transcription
- `MEMEINDEX_TAGSUGGEST_GENERATE_ONLY`: when `true`, use Ollama's `/api/generate` endpoint with the same JSON schema instead of `/api/chat`. This is useful for models that are more stable on the generate endpoint
- `MEMEINDEX_TAGSUGGEST_VIDEO_FRAME_COUNT`: override how many video frames are sampled for tag suggestions. Defaults to `3`, or `1` in fast mode
- `MEMEINDEX_TAGSUGGEST_VIDEO_FRAME_WIDTH`: override the per-frame resize width for video tag suggestions. Defaults to `480`, or `320` in fast mode
- `MEMEINDEX_TAGSUGGEST_DISABLE_TRANSCRIPTION`: when `true`, skip optional audio transcription even if a transcription command is configured
- `MEMEINDEX_TAGSUGGEST_TRANSCRIBE_BINARY`: optional local speech-to-text command for video audio; when unset, video suggestions stay frame-only
- `MEMEINDEX_TAGSUGGEST_TRANSCRIBE_ARGS`: optional comma-separated args for that command. Use `{input}` where the extracted WAV path should be inserted; if omitted, MemeIndex appends the WAV path automatically
- `MEMEINDEX_TAGSUGGEST_TRANSCRIBE_TIMEOUT_SECONDS`: timeout for the optional transcription command, default `120`
- `MEMEINDEX_DISCORD_CLIENT_ID`: Discord OAuth application client ID
- `MEMEINDEX_DISCORD_CLIENT_SECRET`: Discord OAuth application client secret
- `MEMEINDEX_DISCORD_REDIRECT_URL`: Discord OAuth callback URL, for example `http://localhost:8080/auth/callback`
- `MEMEINDEX_DISCORD_DYNAMIC_REDIRECT`: when `true`, dev mode builds the callback URL from the current browser host, so `localhost` and your LAN IP can both work
- `MEMEINDEX_SESSION_SECRET`: random secret of at least 32 characters used to sign auth cookies; example values are rejected
- `MEMEINDEX_ALLOW_ANONYMOUS`: defaults to `false`; explicitly enable only when anonymous operation is intended. Partially configured Discord authentication is always rejected
- `MEMEINDEX_MAX_UPLOAD_BYTES`: maximum total multipart request size, default `268435456` (256 MiB), including all files in the request and form overhead. The web upload form sends each file in its own request, so there it caps each file; the share target and `scripts/upload-memes.ps1` send several files per request. Behind Cloudflare, requests over 100 MB never reach the server on the Free and Pro plans
- `MEMEINDEX_MAX_AUDIOBOOK_BYTES`: maximum size of a single audiobook, default `21474836480` (20 GiB). Audiobooks upload in resumable chunks rather than one multipart request, so this is checked against the declared file size up front instead of against a request body
- `MEMEINDEX_AUDIOBOOK_UPLOAD_CONCURRENCY`: how many chunk-upload streams the browser runs in parallel for a single audiobook upload, default `4`, clamped to `1`-`16`. Raising it can speed up large uploads over a higher-latency connection; it has little effect on a local network, where one stream is usually already saturating the link
- `MEMEINDEX_AUDIOBOOK_BOOKMARK_EXPIRY_DAYS`: how many days an audiobook bookmark can go unused before it is deleted, default `182` (about six months). Creating a bookmark or jumping to it restarts its clock, and the player warns on a bookmark in its last two weeks. Set to `0` to keep bookmarks forever; values above `36500` (100 years) are capped there. Bookmarks that existed before this setting was added start their clock on the first startup of the new version
- `MEMEINDEX_SHARE_SECRET`: optional dedicated secret used to validate signed share URLs issued by older versions (current links use a random code stored in the database). It defaults to `MEMEINDEX_SESSION_SECRET`; without either secret, MemeIndex creates `data/share_secret`. Keep it stable or those older links will stop validating
- `MEMEINDEX_SESSION_DURATION_DAYS`: how long Discord login cookies stay valid, default `30`
- `MEMEINDEX_COOKIE_SECURE`: set to `true` when serving over HTTPS so auth cookies are marked secure. Cookies are also marked secure automatically for any request your proxy reports as HTTPS (`X-Forwarded-Proto: https`, which Cloudflare Tunnel sends), so a tunnel deployment is covered even if this is left `false`
- `MEMEINDEX_RATE_LIMIT_ENABLED`: defaults to `true`. Per-identity token-bucket limits on `/auth/login` and `/auth/callback` (by client IP), on uploads and share-link creation, and a tighter limit on link imports (which spawn `yt-dlp`/remote fetches). Authenticated requests are keyed by user ID, anonymous ones by client IP. Set to `false` only for a trusted bulk import that needs the ceiling lifted
- `MEMEINDEX_CLIENT_IP_HEADER`: header your reverse proxy populates with the real client IP, default `CF-Connecting-IP` (which Cloudflare Tunnel sends), so visitors behind the tunnel get their own rate-limit buckets instead of sharing the tunnel's. Set it to another header, such as `X-Forwarded-For`, only if your proxy fills that in instead. The header is read only on connections from `MEMEINDEX_TRUSTED_PROXIES`; when it holds a list, the rightmost address that is not itself a trusted proxy wins, so a client cannot prepend a fake one. No header is trusted on the `MEMEINDEX_LOCAL_ADDR` listener
- `MEMEINDEX_TRUSTED_PROXIES`: comma-separated reverse proxies whose client-IP header is believed, as CIDR ranges (`10.0.0.0/24`), single addresses, or hostnames. Default `127.0.0.0/8,::1/128,cloudflared`: loopback plus the bundled compose file's `cloudflared` service, which reaches the app over the compose network and is found by name (hostnames are looked up again every 30 seconds, so a recreated container's new address is picked up). A connection from any other peer is keyed by its own address whatever headers it sends. Do not add a whole private range: with Docker port publishing, direct visitors often appear to come from the Docker gateway, and anyone on a trusted address can choose their own rate-limit identity. If cloudflared or another proxy runs somewhere else (on the host, or on another machine), add its address here; otherwise every visitor shares that proxy's bucket
- `MEMEINDEX_MIGRATION_SOURCE_ENABLED`: defaults to `false`. When `true`, a super admin can generate a migration token on **Admin > Backup & Restore**, and any server presenting that token can pull this server's entire library. See [Migrate directly from another server](#migrate-directly-from-another-server)
- `MEMEINDEX_MIGRATION_IMPORT_ENABLED`: defaults to `false`. When `true`, a super admin can replace this server's library with another server's by entering its address and migration token
- `MEMEINDEX_SUPER_ADMIN_USER_IDS`: comma-separated Discord user IDs that should always have full access plus user-management access
- `MEMEINDEX_VIEW_USER_IDS`: comma-separated Discord user IDs allowed to view the app
- `MEMEINDEX_ADD_USER_IDS`: comma-separated Discord user IDs allowed to view and upload memes

Startup rejects missing or incomplete authentication unless anonymous operation is explicitly enabled and Discord settings are absent. Replace the example signing key before starting an authenticated deployment.

If the Ollama env vars are not set or the model is offline, MemeIndex still works normally and only the suggested-tags button becomes unavailable.

- `VIEW`: browse memes, tags, uploads, and random reel
- `UPLOAD`: everything in `VIEW`, plus upload new memes
- `ADD TAGS`: add tags to existing memes
- `REMOVE TAGS`: remove tags from existing memes
- `DELETE`: delete memes
- `VIEW AUDIOBOOKS`: browse and play uploaded audiobooks, independent of the meme `VIEW` permission above
- `UPLOAD AUDIOBOOKS`: everything in `VIEW AUDIOBOOKS`, plus upload new audiobooks
- `SUPER ADMIN`: full access plus the users modal, where all non-super-admin permissions can be toggled and stored in Postgres

On startup, MemeIndex imports any missing IDs from `VIEW_USER_IDS` and `ADD_USER_IDS` into the users table on startup. Super admins come from env, while all other user permissions are stored in the database and recalculated on every request without rotating auth cookies.

Example local setup:

```powershell
$env:MEMEINDEX_DATABASE_URL="postgres://memeindex:memeindex@localhost:5432/memeindex?sslmode=disable"
$env:MEMEINDEX_DISCORD_CLIENT_ID="123456789012345678"
$env:MEMEINDEX_DISCORD_CLIENT_SECRET="your-discord-client-secret"
$env:MEMEINDEX_DISCORD_REDIRECT_URL="http://localhost:8080/auth/callback"
$env:MEMEINDEX_DISCORD_DYNAMIC_REDIRECT="false"
$env:MEMEINDEX_SESSION_SECRET="replace-this-with-a-long-random-string"
$env:MEMEINDEX_SESSION_DURATION_DAYS="30"
$env:MEMEINDEX_SUPER_ADMIN_USER_IDS="333333333333333333"
$env:MEMEINDEX_VIEW_USER_IDS="111111111111111111,222222222222222222"
$env:MEMEINDEX_ADD_USER_IDS="222222222222222222"
```

For local development across both your PC and phone, you can instead enable dynamic redirects:

```powershell
$env:MEMEINDEX_DISCORD_DYNAMIC_REDIRECT="true"
```

Then add both callback URLs in the Discord developer portal, for example:

- `http://localhost:8080/auth/callback`
- `http://<your-lan-ip>:8080/auth/callback`

When enabled, MemeIndex will use whichever host you started from in the browser.

## Logging

`MEMEINDEX_LOG_FORMAT` picks the log output:

- `text` (default): the plain lines MemeIndex has always written, such as `GET /api/memes 200 (12ms)`. Existing log scraping keeps working.
- `json`: one JSON object per line, for a log pipeline. Request records carry `request_id`, `method`, `path` (never the query string), `status` and `duration_ms`. Every other log line uses the same format.

Every response carries an `X-Request-ID` header that matches `request_id` in the JSON logs, so a user's error report can be traced to the server's log lines. A well-formed `X-Request-ID` from an upstream proxy (8-64 characters of letters, digits, `.`, `_` or `-`) is kept; anything else is replaced.

Authentication and authorization failures are logged at `WARN` as `security event` records, with an `event` (`login_invalid_state`, `login_missing_code`, `login_token_exchange_failed`, `login_awaiting_approval`, `permission_denied`), the client IP (resolved the same way as for rate limiting), the path and, when signed in, the user id. Alert on these to spot login probing or permission misconfiguration.

## Health checks

MemeIndex exposes two unauthenticated probes for orchestration and load balancers:

- `GET /healthz` — liveness. Returns `200` with `{"status":"ok"}` as long as the process can serve HTTP. It never touches the database.
- `GET /readyz` — readiness. Returns `200` only when the server is not draining and its backing store answers a ping (`{"checks":{"accepting_traffic":"ok","datastore":"ok"}}`). Returns `503` during shutdown or when Postgres is unreachable. When the optional `pg_trgm` search indexes could not be created (a locked-down database role), `readyz` still returns `200` but adds `"search_index":"degraded"`, and the admin dashboard's system-health panel shows **Search Index: Degraded**.

Neither path is written to the request log. The bundled `Dockerfile` and `docker-compose.yml` wire `/healthz` into their container health checks.

On `SIGINT` or `SIGTERM` the server stops accepting new connections, flips `/readyz` to `503`, drains in-flight requests for up to 30 seconds, then stops its background jobs (link imports and retries, tag suggestions, the startup thumbnail backfill, audiobook conversions and cleanup sweeps), giving work in progress a short grace period to finish before cancelling it, and closes every database pool before exiting. A server-to-server migration import still running at that point is cancelled straight away and leaves the server unchanged, unless it is already committing the restored database, which it then finishes; start it again after the restart. The whole stop can take about a minute, so give the container that long before it is killed: the bundled `docker-compose.yml` sets `stop_grace_period: 75s` (Docker's default is 10 seconds); with `docker run`, pass `--stop-timeout 75`.

A request the browser abandons (a closed tab, a page navigated away from) stops its database queries instead of leaving them to run until the 30-second statement timeout. Writes that touch files and the database together are the exception: an upload, link save or share that has been received, a meme delete or delete approval, an audiobook upload completion or delete, a cover change, and the final commit of a restore run to the end once started, so a closed tab never leaves a file without its record or a record without its file.

### Metrics and profiling

Set `MEMEINDEX_DEBUG_ADDR` (e.g. `127.0.0.1:6060`) to start a second listener, separate from the public port, that serves:

- `GET /metrics` — Prometheus text exposition: `memeindex_http_requests_total{method,code}`, the `memeindex_http_request_duration_seconds` histogram, `memeindex_http_requests_in_flight`, `memeindex_build_info{version}`, and `memeindex_search_trgm_index_available`.
- `GET /debug/pprof/` — the standard `net/http/pprof` handlers for CPU, heap, goroutine, and trace profiles.

Leave `MEMEINDEX_DEBUG_ADDR` unset in normal operation; when set, keep it on loopback or a private interface (it is unauthenticated by design, like the health probes).

## Docker Compose

This repo now includes a `docker-compose.yml` that starts:

- `app`: MemeIndex
- `postgres`: Postgres for meme metadata, favorites, and tag suggestions
- `ollama`: optional local LLM runtime for tag suggestions
- `ollama-model`: one-shot helper that pulls the configured local vision model into the shared Ollama volume
- `cloudflared`: optional Cloudflare Tunnel sidecar for exposing only the app

Bring it up with:

```powershell
docker compose pull
docker compose up -d
```

### Move or back up a MemeIndex server

Sign in as a super admin, open **Admin > Backup & Restore**, and select **Create Backup**. The export runs as a shared server-side task, so you can leave the page while it works and any super admin can monitor its status. When complete, MemeIndex keeps the backup available for download until a newer backup completes. The `.tar.gz` archive is split into parts of up to 25 GB (`memeindex-backup-<timestamp>.tar.gz.part001`, `.part002`, ...) so a large library can be downloaded over several sittings, alongside a `memeindex-backup-<timestamp>.manifest.json` that records how many parts there are and each part's size and SHA-256 checksum. Download the manifest and every part. Concatenating the parts in order (`cat memeindex-backup-<timestamp>.tar.gz.part* > memeindex-backup.tar.gz`) rebuilds the single original archive if you ever need it. The archive contains:

- all original meme files and generated thumbnails
- all meme metadata and tags
- per-user favorites and permissions
- active share links and each account's session version, so shared links keep working and sign-ins (including sign-outs) carry over. Restoring a backup made before this was added signs everyone out once
- reel sessions, moderation state, and audit history
- all audiobook files, cover art, metadata, chapters, series, bookmarks, favorites, per-user playback progress, finished-books history, and listening stats (daily totals and streaks)

Not included: an audiobook upload that is still in progress when the backup runs. That upload's tracking row and partial file are scratch state tied to the running server, the same way a staged link-import download under `data/downloads` never persists - restart the upload after a restore.

On the destination Docker instance, open the same admin page, select **Choose Backup to Import**, and pick the manifest together with the part files. The server checks each part against the manifest's size and checksum as it arrives and keeps the parts it has received, so you can upload some parts now and choose the remaining ones later - only the missing parts are sent. Once every part is present, the restore runs automatically. A single `.tar.gz` from an older MemeIndex version can still be imported on its own. Backups made by v2.27.0 or earlier did not carry listening stats or finished-books history, so restoring one leaves those empty. The destination needs free disk space for the uploaded parts plus the extracted backup while a restore runs. Import replaces the destination library and application database, so export the destination first if it contains anything you may need. The destination should run the same or a newer MemeIndex version so its database schema supports every field in the backup, and should resolve `MEMEINDEX_DATA_DIR` to the same absolute path as the source server - audiobook files are referenced by absolute path rather than by a relative name the way meme files are, so a restore is rejected if the paths cannot match up. This is a non-issue for the default Docker Compose deployment, where that path is always `/app/data` regardless of host, only something to watch for in a customized setup.

### Migrate directly from another server

When both servers can reach each other, you can skip the downloads entirely and have the new server pull everything from the old one:

1. On the **source** (old) server, set `MEMEINDEX_MIGRATION_SOURCE_ENABLED=true`, open **Admin > Backup & Restore**, and select **Generate Migration Token**. The token is shown once, is valid for 24 hours, and generating another one replaces it. It is single-use: it stops working as soon as one migration export completes (a failed transfer leaves it valid so you can retry). **Revoke Token** disables it early.
2. On the **destination** (new) server, set `MEMEINDEX_MIGRATION_IMPORT_ENABLED=true`, open the same page, and enter the source's address (`192.168.1.20` assumes port `8080`; `192.168.1.20:9000` or `https://memes.example.com` also work) and the token. **Check & Import** first shows what the source holds (memes, audiobooks, users, approximate size), then asks you to type `REPLACE`.

The destination streams a freshly built archive straight from the source and restores from it as it arrives. Neither server writes the archive to disk, and the job runs on the server, so you can close the page. The page shows the current step, bytes received against the source's media size, transfer speed, and time remaining, and reloads once the restore finishes. The destination snapshots itself first (as any restore does), holds the same maintenance lock described below, and can be cancelled at any point before the database load begins, leaving it unchanged. A connection that receives nothing for 10 minutes is abandoned. If the source fails partway through building the archive, the destination reports that the source failed; the source's own log has the reason. The destination must run the same or a newer MemeIndex version than the source. The token grants a full copy of the library and user list, so turn `MEMEINDEX_MIGRATION_SOURCE_ENABLED` back off once you are done, and prefer a LAN address or HTTPS over plain HTTP across the internet.

While an import runs, the destination server holds a process-wide maintenance lock: it truncates and reloads the database and swaps the `uploads`/`thumbnails`/`audiobooks` directories, so every state-changing request (`POST`/`PUT`/`PATCH`/`DELETE`, including uploads, link imports, tag edits, shares, and a second restore) is answered with `503` and a `Retry-After: 30` header until the restore finishes. Reads keep working. Background jobs are held for the same window: the restore first waits for whatever the tag suggestion worker, link import retries, audiobook MP3-to-M4B conversion, the upload/bookmark cleanup sweeps and the startup thumbnail backfill and tag-scratch sweep are in the middle of to finish (a long conversion can delay the start by a few minutes), then keeps them paused until the restored library is live, so none of them writes against half-restored data. A thumbnail backfill interrupted this way starts over against the restored library. The "last active" profile refresh that signed-in requests trigger is skipped for the window and resumes with the next request afterwards. Plan the restore as a short maintenance window and let clients retry.

The browser workflow requires PostgreSQL storage (the default Docker Compose configuration). Environment secrets, Discord OAuth credentials, session signing keys, the Ollama model volume, and other `.env` settings are intentionally not included; copy those deployment settings separately.

### Install on a phone

MemeIndex is an installable Progressive Web App when served over HTTPS. Open the account menu and select **Install > Add to Home Screen**.

- On Android and supported desktop browsers, MemeIndex opens the browser's native installation prompt.
- On iPhone or iPad, open MemeIndex in Safari, tap **Share**, select **Add to Home Screen**, and enable **Open as Web App** when that option is shown.

The installed app gets its own home-screen icon and standalone window. Its service worker caches only the public manifest and app icons; API responses, account details, thumbnails, and meme files remain network-only and are never placed in the offline cache.

Once installed, MemeIndex registers as a share target. From any app that can share an image, video, or link (a gallery, a browser, Discord, Reddit), choose **Share > MemeIndex** and the file or URL is handed straight to the normal import pipeline: files reuse duplicate detection and queued tag suggestions, and a shared link is routed through the same downloader as the Process Link modal. When a shared link needs downloading it is queued and appears once it finishes. Sharing in is an upload, so it needs upload permission and counts against the same upload and link-import rate limits as the in-app upload. Android and most desktop browsers expose this in the system share sheet; iOS support depends on the Safari version.

Or with Task:

```powershell
task docker-up
```

The app is exposed on `http://localhost:8080`.

To also start the optional Cloudflare Tunnel service:

```powershell
task docker-tunnel-up
```

Or directly:

```powershell
docker compose --profile tunnel pull
docker compose --profile tunnel up -d
```

Notes:

- uploaded files still live on disk under `./data/uploads`
- link downloads are staged under `./data/downloads` and cleaned up after import
- Postgres keeps metadata, favorites, and the dedicated tags table
- suggested tags come from the original image file for stills, or several sampled video frames for videos
- if you configure a local transcription command, video audio is extracted to WAV and its transcript is included as extra meme context for tagging
- the same suggestion pass asks the model for the verbatim on-image text and stores it (joined with the transcript) in a hidden `search_text` column that meme search matches against; it is never shown in the UI and is cleared when tag suggestions are reset
- the default model is `qwen2.5vl:3b`, which is a smaller vision model and usually a better fit for reading meme text than the earlier default
- the app only contacts Ollama when a meme is waiting for tags, and asks it to unload the model as soon as the tag queue is empty, so the model is not held in memory between uploads
- `OLLAMA_KEEP_ALIVE=5m` in the compose file only covers a model loaded by a manual "suggest tags" on a single meme
- the frames, resized image and audio the suggester prepares for the model are deleted after each attempt; leftovers in `data/thumbnails/tagframes`, `tagimages` and `tagaudio` are removed at startup
- if Ollama is down, still starting, or missing the configured model, the app stays online and tag suggestions simply return unavailable
- Postgres also stores random reel sessions
- on startup MemeIndex tries to create the bundled `pg_trgm` extension and trigram indexes so substring search is index-accelerated; if the database role may not create extensions this step is skipped with a log line and search still works, just with a sequential scan
- on first Postgres startup, if the database is empty and JSON store files exist in the data directory, MemeIndex imports them automatically (see [Upgrading from the JSON store](#upgrading-from-the-json-store))
- stale reel sessions are cleaned by the app every night at `00:00 UTC`
- Postgres is not exposed by the compose file, so the app remains the only service talking to the database

## Local Container Development

If you want to test changes in a local container instead of deploying first, this repo now includes a [`docker-compose.dev.yml`](/f:/GitHub/MemeIndex/docker-compose.dev.yml) override that builds the app from your local source tree.

Run it with:

```powershell
docker compose -f docker-compose.yml -f docker-compose.dev.yml up -d --build
```

Or with Task:

```powershell
task docker-dev-up
```

That keeps Postgres in Docker Compose, but swaps the app service from the published GHCR image to a local image build tagged `memeindex:dev`.

Notes:

- the local dev container defaults to `http://localhost:8081` so it can coexist with anything already using `8080`
- the shared compose file now uses `MEMEINDEX_HOST_PORT` for host port binding, defaulting to `8080`
- if you run compose directly, you can choose a different host port with `MEMEINDEX_HOST_PORT`, for example `MEMEINDEX_HOST_PORT=8090`
- this is a rebuild loop, not hot reload, so after code changes you should rerun `task docker-dev-up`
- for the fastest inner loop while editing Go or frontend files, `task run` is still quicker than rebuilding the container each time
- to stop the local dev stack, run `task docker-dev-down`
- the app env vars are declared directly in `docker-compose.yml`, and Docker Compose fills them from your shell or local `.env`
- `MEMEINDEX_IMAGE` controls which published app image Compose pulls, and defaults to `ghcr.io/your-github-user-or-org/memeindex:latest`
- if `ffmpeg` is available in the container or host environment, MemeIndex generates JPEG thumbnails for videos. On startup it backfills, in the background and one at a time at low CPU priority, thumbnails that older memes lack and video posters rendered larger than the current 480x854 bounds. A file it cannot make a thumbnail of is remembered in `data/thumbnails/preview-failures` and retried after 30 days rather than at every start
- the app container now includes `ffmpeg` plus a `yt-dlp` Linux binary (per build arch), which the upload modal uses for supported link downloads. The binary is verified against the release `SHA2-256SUMS` at build time; pass `--build-arg YTDLP_VERSION=2025.08.22` (any dated release) to pin it for a reproducible image

To verify the downloader inside the local app image:

```powershell
task docker-dev-verify-mediafetch
```

## GitHub Container Publishing

This repo includes [`.github/workflows/docker-publish.yml`](/f:/GitHub/MemeIndex/.github/workflows/docker-publish.yml), which builds the app image in GitHub Actions and pushes it to GitHub Container Registry on:

- publishing a GitHub Release (`gh release create`, or the Releases UI) - this is what moves `:latest` and tags the image with the release version, e.g. `v2.9.0`
- manual runs from the Actions tab

A plain `git push` to `master` does **not** build or publish an image by itself - cut a release when you want one.

The image is built for both `linux/amd64` and `linux/arm64`. Its entrypoint
starts as root only long enough to take ownership of the data directory, then
drops to a non-root user (`uid 10001`) via `gosu` before running the app — so an
existing root-owned `./data` bind mount keeps working with **no host `chown`
needed**, including on hosts where you have no shell access. To pin the process
to a specific uid instead, set `user: "<uid>:<gid>"` on the `app` service (that
skips the auto-chown, so `./data` must already be writable by that uid).

The published image path is:

```text
ghcr.io/<owner>/<repo>
```

For this repository, that usually means a package name like `ghcr.io/<your-github-user-or-org>/memeindex`.

### One-time setup

1. Push this repository to GitHub.
2. Update `.env` so `MEMEINDEX_IMAGE` points at your real package, for example `ghcr.io/example-org/memeindex:latest`.
3. Run the workflow once by pushing to `master` or using `workflow_dispatch`.
4. In GitHub, make the container package public if you want hosts to pull it without logging in.

If you prefer to keep the package private, log in on the deployment host first:

```powershell
echo $env:GITHUB_TOKEN | docker login ghcr.io -u YOUR_GITHUB_USERNAME --password-stdin
```

Then Compose can pull the image normally.

### Cloudflare Tunnel

The optional `cloudflared` service is meant to expose only MemeIndex, not Postgres.

Set these before starting the tunnel profile:

- `CLOUDFLARE_TUNNEL_TOKEN`: your Cloudflare tunnel token
- `MEMEINDEX_DISCORD_REDIRECT_URL`: your public HTTPS callback URL, for example `https://memes.example.com/auth/callback`
- `MEMEINDEX_COOKIE_SECURE=true`

Recommended behavior behind Cloudflare Tunnel:

- keep `MEMEINDEX_DISCORD_DYNAMIC_REDIRECT=false` in production
- use a fixed public callback URL in Discord's developer portal
- keep Postgres internal with no published `5432` port
- point the tunnel's public hostname at `http://app:8080`, so cloudflared reaches the app over the compose network. The app then sees the `cloudflared` container as the peer, which the default `MEMEINDEX_TRUSTED_PROXIES` trusts, and each visitor is rate-limited by their own address. A route through the host (`host.docker.internal`, or the host's LAN IP) arrives from the Docker gateway instead, which is deliberately not trusted

If you only want Cloudflare access and do not want local host exposure, remove or override the app's `8080:8080` port mapping in Compose for your deployment.

### Local-network access

`MEMEINDEX_LOCAL_ADDR` turns on a second listener that runs alongside the primary one (`MEMEINDEX_ADDR`) rather than replacing it: the public domain through Cloudflare Tunnel keeps working exactly as configured, while this second port gives LAN clients a direct path to the app that never touches Cloudflare at all. It is off (unset) by default.

This exists because of a real constraint: in production `MEMEINDEX_COOKIE_SECURE=true` marks the session and OAuth-state cookies `Secure`, which browsers refuse to send back over plain HTTP - so a direct `http://<lan-ip>:8080` connection could never complete Discord login, even though the data itself was reachable. Rather than weaken that setting globally (which would also affect the public, Cloudflare-fronted path), `MEMEINDEX_LOCAL_ADDR` opens a second, independent listener where only requests arriving on *that specific port* skip the Secure requirement and get their OAuth redirect computed from whatever LAN address the browser used. Nothing about this is driven by a request header (`X-Forwarded-*` or otherwise), so it cannot be triggered or spoofed by traffic arriving through the primary listener or through Cloudflare - only by a connection landing on the local port itself.

To enable it:

- `MEMEINDEX_LOCAL_ADDR=:8081` (or any port you prefer) - the app listens on it
- the compose file already publishes host port `8081` to match (override with `MEMEINDEX_LOCAL_HOST_PORT` if that collides with something else on your host); this mapping is harmless when `MEMEINDEX_LOCAL_ADDR` is unset, since nothing is listening behind it
- in the Discord Developer Portal, add a second OAuth2 redirect URI for this exact address, e.g. `http://<your-lan-ip>:8081/auth/callback` - keep your existing production redirect URI too, both can coexist
- restart the `app` container

**Never port-forward this port on your router.** It is meant purely for LAN reachability; Cloudflare Tunnel remains the only sanctioned path in from the internet. A local DNS override (Pi-hole, AdGuard Home, your router's DNS rewrites) pointing your public hostname at this port on your LAN IP is a reasonable way to use the same domain name from both places, if you want that - but the port itself is what matters here, not the hostname.

Sharing a meme (the Share button) builds its link from the request's own `Host` header by default, and the audiobook "Share"/series-link buttons build theirs from the browser's own `window.location.origin` - so either one, used over `MEMEINDEX_LOCAL_ADDR`, would otherwise produce a link using your LAN IP, unreachable to anyone outside the LAN. Set `MEMEINDEX_PUBLIC_BASE_URL` (e.g. `https://memes.example.com`) to make every one of these links use that origin instead, no matter which listener served the request that created it.

## Downloader network isolation

The Process Link modal and the PWA share target let any upload-capable user hand MemeIndex an arbitrary URL. That URL is fetched by the Go media-fetch client and, for supported social sites, by a `yt-dlp` subprocess. Both then follow redirects and download media from third-party hosts. Treat that path as attacker-influenced outbound traffic and keep it away from everything private.

**Built-in app-side guardrails (always on):**

- Supplied and resolved URLs are matched against the supported public media domains by DNS-label boundary, not substring, so lookalike hosts (`youtube.com.attacker.example`, `youtube.com@attacker.example`, non-standard ports) are rejected before any network I/O.
- Every URL is re-validated after each redirect, and DNS results are pinned so the address that passed validation is the address dialed.
- Connections to private, loopback, link-local, carrier-grade-NAT, and other reserved IP ranges are refused at connect time — including for the media-fetch dependency's internal `http.DefaultClient`, because MemeIndex replaces the process `http.DefaultTransport` with the pinned public-only transport at startup when no proxy is configured. MemeIndex's own clients that have to reach a private service or Discord (Ollama tag suggestions, Discord login and share warm-up, server-to-server migration) carry their own transports, so neither the pin nor the downloader proxy applies to them.
- The cloud instance-metadata address (`169.254.169.254`) falls inside those blocked ranges.

**Recommended deployment boundary (operator-provided):**

App-side checks cannot fully constrain the `yt-dlp` subprocess or guarantee isolation from co-located services, so also enforce egress at the network layer:

1. Run a forward proxy whose config allows only the public media hosts, for example: `youtube.com`, `youtu.be`, `googlevideo.com`, `ytimg.com`, `facebook.com`, `fbcdn.net`, `fbsbx.com`, `instagram.com`, `cdninstagram.com`, `tiktok.com`, `tiktokcdn.com`, `tiktokv.com`, `twitter.com`, `x.com`, `twimg.com`, `reddit.com`, `redd.it`, `v.redd.it`, `redditmedia.com`. Also allow `api.audible.com`: the audiobook series suggestions look titles up in Audible's public catalog, and that lookup goes through the same proxy, so without it series suggestions fail. `docker-compose.yml` ships a commented `egress-proxy` service stub for this.
2. Set `MEMEINDEX_MEDIAFETCH_PROXY=http://egress-proxy:3128`. MemeIndex passes it to `yt-dlp` as `--proxy` and, via `HTTP_PROXY`/`HTTPS_PROXY`, routes the Go media-fetch client through it too. When a proxy is set, the app trusts it as the egress boundary and does not additionally pin to public IPs.
3. Keep `NO_PROXY` (default `postgres,ollama,localhost,127.0.0.1,::1`) covering internal service names. The app's Ollama and Discord clients always connect directly and ignore `HTTP_PROXY`/`HTTPS_PROXY`, so they do not depend on it; it is a safety net for anything else that reads those variables.
4. With a container network policy or firewall, deny the app (and the proxy) egress to the Postgres subnet, the Ollama subnet, the container gateway, and `169.254.169.254`. Postgres is already not published by the Compose file.

Without a proxy the built-in public-IP pin is the fallback: it blocks SSRF into private ranges but does not restrict which public host is reached.

## GitHub Prep

For publishing this repo safely:

- commit `.env.example`
- do not commit `.env`
- do not commit `data/`

The included `.gitignore` is set up for that flow already.

## Storage layout

- `data/uploads/`: stored files
- Postgres `memes`: metadata rows
- Postgres `tags`: normalized tag catalog for suggestions, shared by meme tags, audiobook tags and account audiobook tag restrictions. A tag row is deleted once none of them uses it any more; that cleanup and every write that links a tag lock the tag row first, so a tag someone links at the same moment is kept rather than deleted along with its new link
- Postgres `meme_tags`: meme-to-tag links
- Postgres `user_favorites`: per-user favorites
- Postgres `reel_sessions`: random reel history and position state

### Upgrading from the JSON store

Older versions ran without a database when `MEMEINDEX_DATABASE_URL` was empty, keeping metadata in `data/index.json`, favorites in `data/favorites.json` and reel history in `data/reel_sessions.json`. That store has been removed, and an instance still configured that way stops at startup with an error that names the files it found.

To upgrade, point `MEMEINDEX_DATABASE_URL` at an **empty** Postgres database and keep `MEMEINDEX_DATA_DIR` where it was. On its first start MemeIndex imports, in one transaction:

- every meme's metadata, tags, suggested tags, notes, source link, content hash and auto-suggest setting
- each user's favorites
- share state and share-link codes, so links already handed out keep working

Reel sessions follow in a second transaction, which runs whenever the `reel_sessions` table is empty.

Uploaded files stay where they are under `data/uploads/`. The JSON files are left in place but no longer read, and the import never runs again once the database holds memes. Back up the data directory first; to retry an import, empty the `memes` table and restart.

## Next ideas

- Folder import in the browser (today a folder goes through `scripts/upload-memes.ps1`)
- Near-duplicate detection for resized or re-encoded reposts (exact duplicates are already skipped by content hash)
- Thumbnail generation for documents
- Discord guild and role-based authorization
