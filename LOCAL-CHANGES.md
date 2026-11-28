# Local sidecar support

Patch originally developed and deployed on Miyabi v1.0.3 (e0920c58b0d5d9294b725c2dc251c235602ac397).
Repository patch rebased onto fork master a6e56744c41c9a474c24bf70e13f9b32fbfef356, including unreleased upstream changes.
The running container remains the previously deployed v1.0.3 customization.
Commit message: Fix local STRM sidecar publishing and rebuild task propagation

Local auto-complete writes NFO and artwork beside existing media. Original STRM
names and contents are preserved. Single-media folders use poster.jpg and
fanart.jpg; shared folders use per-media artwork names. NFO names match media
stems. Existing NFO/artwork are replaced only when contents change.

Local rebuild now propagates the rebuild flag, queues completed movies even with
NFOs, and does not reuse ordinary scrape jobs in place of fresh rebuild jobs.
Local-only metadata mode remains local-only.

Build dependencies: `go mod download` (requires Go 1.27 or later).
Validation: `go test -tags dev ./internal/export ./internal/library ./internal/library/scan ./internal/library/scrape ./internal/app`.
Build: `CGO_ENABLED=0 go build -mod=readonly -trimpath -ldflags='-s -w' -o build/miyabi ./cmd`.
Image: `docker build --pull=false -f Dockerfile.local -t miyabi:local-sidecars-v1.0.3 .`.
Before building, provide the v1.0.3 frontend in web/dist (the deployed build used the installed official frontend assets).
The standard Dockerfile can rebuild the frontend from web/.

Compose: /home/yzfh/docker/miyabi/docker-compose.yml.
Source STRMs: /media/zl/miyabi inside the container.
Emby notifications remain disabled in the current deployment. If enabled later,
use matching /media paths in both containers and an empty media_path, or configure
a mapping whose local_dir covers the actual source directory.

Deployment backups and preserved frontend: /home/yzfh/data/codex/miyabi/backups and web/dist.
Rollback image on the deployment host: miyabi-upstream:v1.0.3-backup.
Changing back to the upstream image removes this customization.

## Automatic Chinese subtitles

Commit message: Add automatic Chinese subtitles for local media libraries

Chinese subtitle checks now run only for durable first-import or rebuild events,
or a manual request. Ordinary scans, restarts, and elapsed time never re-search
already checked movies. Failures require a rebuild or manual retry. Pending
work survives restarts and library pause; metadata must complete before search.

Manual search, preview and download use the existing movie subtitle dialog.
Downloaded copies now accompany the original local media filename. A new POST
`/api/library/movies/:id/subtitles/auto` checks one local movie immediately; GET
on the same path returns its latest check status. No Picix account/API is used.

SubtitleCat parsing supports plain SRT links and language tags in target filenames.
Only exact HTTPS subtitlecat.com/www.subtitlecat.com /subs/*.srt downloads use a
provider-specific transport compatible with router fake-IP DNS. Other URLs retain
the generic SSRF-protected transport. Network proxy settings are reused.

Deployment image: miyabi:local-subtitles-v1.0.3. The official frontend is unchanged.
Backups for this deployment are under backups/subtitle-deploy-*.

## Scheduled local directory discovery

Commit message: Add configurable local scans and event-driven subtitle checks

Open /local-scan-settings to enable/disable scans and configure an interval of
1–10080 minutes (default enabled, 30 minutes). Settings persist in SQLite and
changes reset the timer immediately. GET/PUT /api/settings/local-scan exposes
the same setting. Only enabled local sources are scheduled, using incremental
scans that reuse active tasks. Existing startup/manual scan behavior remains.

Subtitle events are written atomically with first local file ingestion or
local scrape publication. The event worker polls pending intent only, never the
whole movie library. No repeated online searches after failures or empty results.

Deployment image: miyabi:local-schedule-v1.0.3.

## Realtime discovery and integrated settings

Commit message: Watch local media directories and integrate discovery settings

Settings → Data → Media library synchronization now contains independent
realtime monitoring and scheduled fallback controls. Legacy /local-scan-settings
bookmarks redirect there. Existing settings migrate with realtime monitoring on;
timed fallback retains its previous value and interval.

Linux inotify watches enabled local sources recursively. New media writes,
moved-in files and directories are coalesced; newly created media wait for close,
and media facts must remain unchanged across the debounce window. Existing
readers do not block discovery. Watches repair after directory moves, overflow,
or registration failures. Only queued scans are reused, so a running scan cannot
swallow a later change. Pause retains pending work. Symlink directories are not
traversed. Other platforms retain scheduled discovery.

The frontend is built from this repository (pnpm install --frozen-lockfile,
pnpm run build). No prebuilt upstream UI is required anymore. The existing
first-import/rebuild/manual subtitle event rules remain unchanged.
Deployment image: miyabi:local-watch-v1.0.3.

## Cloud-only organization (test deployment)

Commit message: Add cloud-only organization to existing 115 offline workflows

The existing offline download submission, state machine, retry recovery, polling
and task table are reused. Organize tasks carry a target directory checkpoint;
completion moves the explicit task folder/file in 115 with its name retained.
There is no media indexing, scraping, STRM export or subtitle acquisition.

Settings → Download contains the organizer. Log into 115, enable download-only
account mode BEFORE selecting a staging mount, then select a non-overlapping
target folder. This account mode excludes mount callbacks, configured cloud
sources and queued scan/scrape execution from the media library. An account in
this mode cannot use ordinary scrape-oriented download submission.

Only explicit staging-directory children are moved; ambiguous nested outputs
remain untouched. Same-name conflicts never intentionally merge or overwrite.
After a remote move, stable file identity/location is verified before marking
organized, so retry/restart does not repeat a confirmed move. Cancellation of an
already downloaded organize task preserves the files and stops organization.

Test container: miyabi-test, http://192.168.2.6:8081, compose and fresh data at
/home/yzfh/docker/miyabi-test. No production volume or credentials are shared.
Production deployment requires the user's explicit instruction.
