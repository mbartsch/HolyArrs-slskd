# Soulseek (slskd) for HolyArrs

A standalone, dependency-free Go plugin providing a music source and downloader.
slskd runs separately; this plugin only uses its HTTP API. No changes to HolyArrs
core are needed. Install Soulseek (slskd) from the HolyArrs plugin catalog.

## Requirements

- Linux HolyArrs 1.3.17+. Enable developer plugins only for a local build.
- slskd **0.26.2+**, connected to Soulseek, with an API key permitting read/write.
  This plugin uses the batch API, not the older per-user enqueue endpoint.
- slskd's completed-download directory mounted into HolyArrs, with read access.
  Keep slskd transfer history until HolyArrs has imported the downloads.
- Go 1.23+ to build. There are no external Go dependencies or `go.sum`.

## Build and install locally

Clone this repository and build from its root:

```sh
git clone https://github.com/mbartsch/HolyArrs-slskd.git
cd HolyArrs-slskd
./build.sh
```

It runs `go vet` and `go test -race`, then builds `build/{amd64,arm64,armv7}/plugin`
next to a copy of `holyarrs-plugin.json` whose version carries the binary's short
sha256 (e.g. `0.1.1-199b1704`), so the plugin page shows which build is installed.

On the HolyArrs server, enable **Plugins → Add → Build with code → Developer
mode**. Copy `icon.svg` from the repository root and both files from the matching `build/<arch>/` folder into
`<config>/plugins/_dev/slskd/` (usually `/config/plugins/_dev/slskd/` in Docker).
Copy real files, not symlinks. Choose **Install from folder**, approve the source
and downloader permissions, and use **Reload** after rebuilding.

In this plugin's server access settings, approve your slskd hostname **and port**,
such as `slskd:5030`. HolyArrs requires a hostname in these settings. With Docker,
put both containers on the same network and use the slskd container or service name.
No outside host or filesystem grant is declared: HolyArrs reads download files
itself, and the plugin writes only its own state directory.

Set:

| Setting | Example | Meaning |
|---|---|---|
| slskd URL | `http://slskd:5030` | Server root URL, including any reverse proxy path prefix |
| slskd API key | entered in the secret setting | Read/write API key; never put it in the URL |
| Completed-download directory | `/downloads` | The absolute `directories.downloads` path **inside slskd** |
| File deletion | `remote_file_management: true` | Required in slskd to honor HolyArrs' Remove after import option |
| Keep searches in slskd | off | Leave plugin searches in slskd to investigate them; delete them there yourself |
| Audio format | any | Return only consistent FLAC or MP3 folders when selected; with `any`, a folder that mixes formats gives one result per format |
| Minimum MP3 bitrate | 0 (off) | When set, exclude MP3 folders with an unknown or lower reported bitrate, and folders that mix formats; VBR files report their average, so 256 also excludes many V0 albums |
| Maximum releases per search | 100 | Cap results at 1–100, keeping FLAC first, then peers with a free upload slot or a short queue |

Add a **Source** using `plugin://slskd` and download type **soulseek**, with music
category **3000**. Enable album searches and disable feed checks. Add a
**Downloader** of kind **Plugin**, address `plugin://slskd`, and the same download
type. Use a category such as `music` consistently. Initially select results by
hand; this plugin cannot prove that a peer's album is complete.

If `/downloads` inside slskd is `/mnt/slskd` inside HolyArrs, set a downloader path
pair from `/downloads` to `/mnt/slskd`. The plugin reports each album under
`/downloads/holyarrs/<batch UUID>/`; HolyArrs imports and names its files normally.

## Test against real servers

`e2e/` runs the plugin in HolyArrs 1.4.12 with two slskd 0.26.2 servers on a private
Soulseek server, so it needs no Soulseek account. It searches for, downloads and imports
a two-CD album made of test tones. It needs Docker and Python 3, and internet access for
HolyArrs' album metadata.

```sh
./build.sh
docker compose -f e2e/compose.yaml up -d --build
python3 e2e/run.py build/amd64
python3 e2e/run.py build/amd64 restart  # slskd restarts during the download
python3 e2e/run.py build/amd64 loose    # slskd already downloads some of the files
docker compose -f e2e/compose.yaml down
```

Run `run.py` again after each rebuild. Avoid `down -v`: it makes HolyArrs register as a
new install with its metadata server, which refuses further installs for a while after
several in a row. HolyArrs is at `http://127.0.0.1:16262` (`e2e` / `e2e-password-123`)
and slskd at `http://127.0.0.1:15030` (`slskd` / `slskd`).

## Behavior and limits

- Each search ends 15 seconds after the last peer response, or is stopped at
  about 15 seconds; the plugin then waits until slskd has saved the responses.
  Only matching audio files are included, grouped by peer, folder and format.
  Locked/private search results are not included.
- Plugin searches are deleted from slskd after their responses are read, or when
  a search fails or is cancelled, unless **Keep searches in slskd** is on. Saved offers and downloads are kept independently.
- The plugin searches artist + album + year (when supplied), artist + album, and
  album alone in parallel, merging duplicate results. Album-only searches are
  skipped for common titles such as Greatest Hits, Best Of, collections and Live;
  their results still must match artist + album in the file paths.
- If those searches find nothing, the plugin searches the artist alone and each
  name in the **Artist aliases** setting
  (`2 Minutos = Dos Minutos; Los Fabulosos Cadillacs = Fabulosos Cadillacs`),
  returning all of those folders. Pick the right album by hand.
- In **Settings → Sources**, edit the **Soulseek (slskd)** source, expand **Limits**,
  set **Timeout** to **55 seconds**, and save. HolyArrs stores this as `timeout_ms: 55000`.
  A search that needs the retries takes up to about 40 seconds, and HolyArrs' default
  Source timeout is 30 seconds: past it HolyArrs drops the search, shows no results and
  the plugin logs `releases answer failed: server returned HTTP 404`. Stay under 60
  seconds, the longest HolyArrs waits for a plugin answer.
- `CD1`, `Disc 2` and similar folders are grouped with their parent album.
- When only a few files in a folder match the search (a single, or one track in a
  folder of other music), each is offered alone, titled from its file name, instead of
  the whole folder. HolyArrs sends no track names, so this covers singles, whose album
  name is the track title, not one missing track of a bigger album.
  slskd flattens a batch's destination, so albums with colliding track filenames
  are omitted rather than risking an overwrite. Different formats stay separate.
- Results carry the peer folder's name and format. When every file reports it, the
  title also carries the peer-reported quality HolyArrs judges by: the lowest
  constant bitrate (`[MP3 320]`) or hi-res lossless (`[FLAC 24bit 96kHz]`). Variable
  bitrates, release year and track count are not guessed. Covers and non-audio
  sidecars are omitted.
- Offers remain available for up to 30 days, capped at 2,000. Expired results need
  a fresh search. Download records retain their selected files independently.
- A durable local record is written **before** enqueueing. Every album has a
  unique slskd batch and destination. Repeated adds and lost responses recover
  that batch instead of queueing another. Back up `HOLYARRS_PLUGIN_DATA/state.json`;
  losing it loses ownership and recovery information for existing downloads.
- An album finishes when every selected transfer succeeds and each expected file
  appears at the expected size in the album's slskd download folder. slskd can
  report success before moving a file, so the plugin gives slskd one minute to
  place it. Retries scheduled by slskd remain queued.
- When files fail, abort or lose their batch, the plugin waits for the album's other
  files, then queues the failed ones again in the same album folder, up to twice. If
  files still fail, so does the album. Files cancelled in slskd are not tried again.
- Do not use **Retry** in slskd for these albums. It starts a download outside the batch,
  so the file lands in slskd's default folder. slskd does the same when it restarts during
  a download. The plugin waits up to 24 hours for such copies to end and downloads the files again into
  the album folder; the extra copies stay in slskd's default folder.
- A complete transfer can still lead to a partial import. HolyArrs matches files
  to MusicBrainz tracks during import and decides when to search again for
  unfilled tracks. It may grab another full album to fill a missing track, because
  no HolyArrs release yet tells the plugin which tracks it needs. If a later one sends
  `tracks` with the download, the plugin queues only those files when each track's
  disc, number and title match exactly one file, and the whole album otherwise.
  The plugin cannot request a track by MusicBrainz ID or hold an import for a
  manual match. Check HolyArrs' import plan and keep the original files available
  for manual import if a track could not be matched.
- Downloads show the time left at the current speed. A failed album shows how many files
  failed and slskd's error for the first one.
- Grabbing a release again returns its existing download while that is in progress or its
  files are still in the album folder. If it failed or its files are gone, a new download starts.
- An album whose peer is offline when it is added shows as paused and is tried again
  for 10 minutes, then fails so HolyArrs can use another release. Adding the same release again retries it.
  Trying failed files again waits for an offline peer in the same way.
- HolyArrs matches files to the album edition selected in its library, so the disc
  numbering has to agree. Files numbered `1-01`, `2-01` or in `CD1` and `CD2` folders
  need an edition with the same discs; files numbered `1` to `13` need a one-disc
  edition. With the wrong one, the download is complete but HolyArrs can skip tracks,
  such as all of disc 2. Select the matching edition on the album page and import the
  download again. The plugin cannot rename a peer's files or choose the edition.
- A job whose status cannot be read is reported as paused with the error and
  retried on the next poll. It does not block status updates for other albums.
- Completed albums are remembered locally and no longer polled in slskd. Removing
  them with **Keep files** only hides them in HolyArrs, preserving slskd history
  and downloaded files. Remove after import; completion alone does not hide an album.
- Removing unfinished albums with **Keep files** cancels/removes only transfers
  in the recorded batches. It preserves downloaded files. Removing any album with
  file deletion, the HolyArrs default, cancels its unfinished transfers and then
  removes its unique `holyarrs/<batch UUID>` directory;
  enable `remote_file_management: true` in slskd first. Per-album pause/resume
  remain unsupported. A removal interrupted by a restart can be repeated to
  finish it.
- AcoustID matching, full decode/corruption scans, browse-based completeness
  checks, and automatic fallback to other peers are outside this first version.

Before using unattended, test a real album through search, grab, plugin restart,
completion and import on your server. Automated tests use HTTP fixtures; they
cannot exercise your Soulseek peers, Docker mounts or the kernel sandbox.

## Publishing

Source and issue reports live at [mbartsch/HolyArrs-slskd](https://github.com/mbartsch/HolyArrs-slskd).
Before submitting to the HolyArrs plugin catalog, tag a tested version and run
that catalog's schema/build checks. Publishing and signing are separate from
developer installation.

Licensed under AGPL-3.0-only; see `LICENSE`.
