# gogetit

A small self-hosted download server, in the spirit of JDownloader: a Go server that downloads files and shows their progress in a web page, plus a browser extension (Firefox and Chrome) that sends links and media found on a page to it.

The extension talks to the server directly. It is meant to run on a machine you reach over [Tailscale](https://tailscale.com/) or a similar private network: no relay, no cloud account.

- Queue with pause, resume, retry and a limit on downloads at once
- Optional parallel connections per download, chosen when the download is created
- Resumes after dropped connections and after a server restart
- Live progress, speed and time left in the web UI
- Extension: right-click a link, video, audio or image; send the current tab; or pick from media detected on the page
- Extensions are paired with a one-time code from the web UI and can be revoked one by one
- One static binary, no database, 18 MB Docker image

**What it does not do:** it downloads plain files over HTTP(S). It has no site-specific extractors and cannot assemble segmented streams (HLS/DASH), so it will not fetch videos from sites like YouTube.

## Quick start

### Docker

```sh
mkdir -p downloads
docker compose up -d --build
```

Then open `http://<server>:8080`. Files land in `./downloads`; state is kept in the `gogetit-data` volume.

The compose file runs the container as user `1000:1000` so the files belong to you. Set `PUID` and `PGID` if your user has different ids. Without compose:

```sh
docker build -t gogetit .
docker run -d --name gogetit -p 8080:8080 \
  --user "$(id -u):$(id -g)" \
  -v "$PWD/downloads:/downloads" -v gogetit-data:/data \
  gogetit
```

### From source

Needs Go 1.25 or newer. There are no third-party dependencies.

```sh
make build        # or: go build -o bin/gogetit ./cmd/gogetit
./bin/gogetit
```

By default it listens on `:8080` and uses `./downloads` and `./data`.

## Configuration

Everything is set through environment variables.

| Variable | Default | Meaning |
|---|---|---|
| `GOGETIT_LISTEN` | `:8080` | Address to listen on. Use the Tailscale address (`100.x.y.z:8080`) to serve the tailnet only. |
| `GOGETIT_DOWNLOAD_DIR` | `./downloads` (`/downloads` in Docker) | Where files are stored. |
| `GOGETIT_DATA_DIR` | `./data` (`/data` in Docker) | Job list, paired devices and settings. |
| `GOGETIT_PASSWORD` | unset | If set, the web UI asks for this password. |
| `GOGETIT_MAX_CONCURRENT` | `3` | Downloads running at once (1–20). |
| `GOGETIT_CONNECTIONS` | `1` | Default connections per download (1–16). |

The last two are starting values. Once you save the Settings dialog in the web UI, the saved values are used instead. Settings also has a global speed limit.

## Parallel connections

Each download uses a fixed number of connections, decided when it is created:

- **Web UI:** the *Connections* selector next to the Download button.
- **Extension:** the selector in the popup; right-click downloads use the value from the extension's options.
- **API:** the `connections` field.

Leaving it on *Default* uses the server's default (1 unless changed). The number stays with the download through pauses and restarts.

With more than one connection the file is split into equal ranges that download side by side. If the server does not support range requests, or the file is smaller than 2 MiB, the download quietly uses a single connection. If a server caps connections per client, the surplus ones wait and retry while the rest carry on.

## Browser extension

Build both variants (they share all code and differ only in the manifest):

```sh
make extension     # or: ./extension/build.sh
```

**Chrome, Edge, Brave and other Chromium browsers:** open `chrome://extensions`, turn on *Developer mode*, choose *Load unpacked* and select `extension/dist/chrome`.

**Firefox** (115 or newer): open `about:debugging#/runtime/this-firefox`, choose *Load Temporary Add-on* and select `extension/dist/firefox/manifest.json`. A temporary add-on is removed when Firefox closes. To keep it installed, have `extension/dist/gogetit-firefox.zip` signed as an unlisted add-on at addons.mozilla.org, or use Firefox Developer Edition or ESR with `xpinstall.signatures.required` set to `false`.

### Pairing

1. Open the gogetit web page, choose **Extensions**, then **Pair a browser**. It shows the server address and a one-time code.
2. Open the extension's options (the toolbar popup has a **Set up pairing** button while unpaired), enter the address and the code, and choose **Pair**.

The code works once and expires after five minutes. The extension receives its own token; the server only stores a hash of it. Paired browsers are listed under **Extensions**, where each can be revoked. *Unpair* in the extension's options revokes its token too.

### Using it

- **Right-click** a link, video, audio element or image and choose the gogetit entry.
- **Toolbar button:** sends the current tab's address, lists media files detected on the page (the badge shows how many), and shows what the server is downloading.

Media detection looks at response headers of the page's requests and lists audio and video files larger than 512 KiB. Playlists and stream fragments (`.m3u8`, `.mpd`, `.ts`, `.m4s`) are ignored because the server cannot assemble them. A video that plays through `blob:` has no downloadable address unless the underlying file shows up in the detected list.

With each download the extension sends the page address (as referer), the browser's user agent and the site's cookies for that file, so downloads that need a login work. Cookie forwarding can be turned off in the options. Cookies are removed from the server's state as soon as the download finishes.

## Tailscale notes

- Install Tailscale on the server and on the machines with the browser. Use the server's tailnet name or address when pairing, for example `http://myserver.tailnet-name.ts.net:8080` or `http://100.101.102.103:8080`.
- Plain `http://` is fine here: Tailscale already encrypts the connection between devices.
- With Docker the published port is reachable on all of the host's interfaces. To limit it to the tailnet, publish it on the Tailscale address only: `"100.x.y.z:8080:8080"`.

## Security

- **The web UI is open by default.** Anyone who can reach the port can add downloads and pair extensions. On a tailnet shared with other people, set `GOGETIT_PASSWORD`. A password also protects against DNS-rebinding attacks from websites.
- Requests from other websites are refused: state-changing requests without a device token must be same-origin, and only browser-extension origins receive CORS headers.
- A device token can queue and manage downloads but cannot create pairing codes, list or revoke devices, or change settings.
- The server fetches any `http(s)` URL it is given, including addresses on its own network. Only pair browsers you trust.
- File names taken from URLs and response headers are sanitised and always stay inside the download directory. Existing files are never overwritten; a number is added instead.
- State files in the data directory are readable by their owner only. Forwarded cookies are stored there while a download is unfinished.

## API

Extensions authenticate with `Authorization: Bearer <token>`. The web UI needs no header (and the session cookie when a password is set).

| Request | Who | Purpose |
|---|---|---|
| `POST /api/pair` `{"code","name"}` | anyone with a code | Exchange a pairing code for `{"token","device_id","name"}` |
| `GET /api/ping` | UI, extension | Connection check, server version |
| `POST /api/unpair` | extension | Revoke its own token |
| `GET /api/downloads` | UI, extension | List downloads |
| `POST /api/downloads` | UI, extension | Queue downloads (below) |
| `POST /api/downloads/{id}/pause` · `resume` · `retry` | UI, extension | Control one download |
| `DELETE /api/downloads/{id}` | UI, extension | Remove from the list; `?delete_file=1` also deletes a finished file |
| `POST /api/downloads/clear` | UI, extension | Drop finished downloads from the list, keep the files |
| `GET /api/events` | UI, extension | Server-sent events: `snapshot`, then `job` and `remove` |
| `POST /api/pairing-codes` | UI | Create a one-time pairing code |
| `GET /api/devices`, `DELETE /api/devices/{id}` | UI | List and revoke paired browsers |
| `GET /api/settings`, `PUT /api/settings` | UI | `max_concurrent`, `default_connections`, `speed_limit` (bytes per second, 0 = unlimited) |
| `GET /healthz` | anyone | Liveness check |

```sh
curl -X POST http://myserver:8080/api/downloads \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{
        "items": [{"url": "https://example.com/video.mp4"}],
        "connections": 4,
        "folder": "Videos"
      }'
```

Each item takes `url` and optionally `filename`, `referer`, `cookies` and `user_agent`. `connections` (1–16) and `folder` (a subfolder of the download directory) are optional and apply to every item of the request.

## Development

```sh
make test        # go vet + go test -race
make run         # run the server from source
make extension   # build extension/dist
make docker      # build the image
```

```
cmd/gogetit            entry point
internal/downloader    queue and download engine
internal/auth          pairing codes, device tokens, UI password
internal/api           HTTP API and static file serving
internal/store         atomic JSON state files
web/                   web UI, embedded in the binary
extension/             browser extension (src, per-browser manifests, build script)
```
