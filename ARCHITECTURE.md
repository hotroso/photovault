# PhotoVault — Architecture, Problem Statement & Design Decisions

> **Core Goal:** Maintain a **bit-exact, unmodified RAW backup** of all photos and videos from an iPhone or Android device to your own server, using the **free, official Nextcloud mobile app** as the client and a **lightweight, Nextcloud-compatible Go server** instead of the heavy PHP Nextcloud stack.
>
> Conceptually, PhotoVault behaves like plugging in a USB cable and copying the `DCIM` folder: it writes exact bytes straight to disk with no re-encoding, no format conversion, and no database lock-in. The server simply acts as an automated network receiver so mobile devices push originals automatically in the background.

---

## 1. Problem Statement & Motivation

Many self-hosted photo managers (such as Immich) are great for browsing and AI indexing, but users who want archival peace of mind often worry about two things:

- Media managers may transcode, reorganize, or tightly couple files to an application database, making it harder to verify that every file remains byte-for-byte identical to the original.
- Archival backups should be **raw, immutable, and independently verifiable** — opening the storage folder directly should give you the exact original files without depending on any specific viewer or database.

PhotoVault is **not a replacement for Immich**; it serves as either a **standalone raw backup vault** or a **second immutable safety layer alongside Immich**.

### Non-Negotiable Requirements

1. **Bit-exact storage:** Write received bytes verbatim to disk — never transcode, compress, or mutate EXIF metadata.
2. **Preserve original metadata:** Keep original filenames and capture timestamps (via `X-OC-Mtime` or Nextcloud filename timestamps).
3. **End-to-end integrity:** Compute and store a **SHA-256 checksum** for every file during upload so corruption or bit rot can be verified later.
4. **Shared infrastructure friendly:** Safely reuse an existing PostgreSQL instance (dedicated database) and Redis instance (dedicated DB index and key prefix) alongside Immich without touching Immich's data.

---

## 2. Hard Constraints & Why Nextcloud Mobile Client

Four hard constraints shaped the architecture:

| # | Constraint | Implication |
|---|---|---|
| 1 | **No macOS / Apple Developer setup** | Cannot build and sign a custom iOS app → must use an existing App Store client. |
| 2 | **Must be free** | Paid WebDAV auto-upload apps (PhotoSync, Pho, PixCarry, etc.) are ruled out. |
| 3 | **True background auto-upload** ("set and forget") | Manual file-browser WebDAV apps and ad-supported clients are ruled out. |
| 4 | **Raw files + custom layout + active integrity verification** | Requires full server control (standard Immich/Nextcloud do not provide a dedicated bit-rot verification & disk-first reindex loop). |

**Conclusion:** The official **Nextcloud mobile app** is the only free App Store / Play Store client that satisfies all four constraints simultaneously. Because the Nextcloud app requires Nextcloud's handshake endpoints before it will speak WebDAV, implementing a lightweight **Nextcloud-compatible Go server** is the direct, minimal engineering solution.

> **Clarification on choosing Go over PHP:** Switching from PHP to Go does *not* magically prevent file corruption — both ultimately call `write()`. What actually prevents silent corruption is **atomic writes + streaming SHA-256 checksums + periodic verification** (see §7). Go was chosen for full code control, single-binary simplicity, low memory footprint, and easy integration of verification/recovery tooling.

---

## 3. Solution Evaluation & Trade-offs

### Key Protocol Insight

The Nextcloud mobile app **does not speak plain WebDAV alone**. Before uploading any file, it executes a strict Nextcloud handshake sequence (`status.php`, OCS capabilities, Login Flow v2). If any required endpoint or status code diverges from expectations, the client rejects the server during login or retries indefinitely.

### Alternatives Comparison

| Approach | Pros | Cons |
|---|---|---|
| **Full Nextcloud PHP stack** | Guaranteed client compatibility | Heavy footprint (PHP + dedicated DB/Redis + large feature surface) |
| **Nextcloud-compatible Go server (chosen)** | Lightweight, single binary, bit-exact raw bytes, built-in integrity verification & fast dashboard | Must emulate Nextcloud handshake & WebDAV chunking v2 and track client protocol changes |
| **Custom iOS app** | Complete client + server control | Blocked without macOS/Xcode signing setup |
| **Plain WebDAV server** | Very simple | Nextcloud mobile client cannot connect without OCS/Login Flow handshake |

---

## 4. Core Assumptions

- **One-way raw backup:** Mobile device → self-hosted server; write exact bytes without mutating originals.
- **Metadata index:** **PostgreSQL** (can share an existing instance using a dedicated database, never touching other apps' schemas).
- **Tokens & transient state:** **Redis** (can share an existing instance using a dedicated DB index and `photovault:` key prefix).
- **Web dashboard:** `/dashboard` provides an infinite-scroll thumbnail gallery, date filtering, lightbox viewer, and soft-delete recycle bin, cleanly decoupled from Nextcloud API endpoints.
- **Authentication:** Login Flow v2 (primary for mobile apps) plus Basic Auth / App Passwords.
- **Transport:** **HTTPS** (required by iOS App Transport Security; see §8).
- **Single-user / private network scope:** Designed for personal LAN/VPN use rather than public multi-tenant hosting.

---

## 5. System Architecture

```text
┌───────────────────┐       HTTPS (LAN/VPN)       ┌──────────────────────────────────┐
│  iPhone / Android │ ──────────────────────────▶ │  PhotoVault Go Server            │
│  Nextcloud App    │  1. Handshake (status/caps) │                                  │
│  (Auto-Upload)    │  2. Login Flow v2 → token   │  ┌────────────────────────────┐  │
│                   │  3. WebDAV PUT/MKCOL/MOVE   │  │ Nextcloud-compat layer     │  │
└───────────────────┘  (photos + chunked videos)  │  │  /status.php               │  │
                                                  │  │  /ocs/.../capabilities     │  │
                                                  │  │  /index.php/login/v2       │  │
                                                  │  │  /remote.php/dav/...       │  │
                                                  │  └──────┬─────────────┬───────┘  │
                                                  │         │ raw bytes   │ tokens   │
                                                  │         ▼             ▼          │
                                                  │  ┌────────────┐  ┌──────────┐    │
                                                  │  │ Local Disk │  │  Redis   │    │
                                                  │  │ ./data/... │  │ (prefix) │    │
                                                  │  └─────┬──────┘  └──────────┘    │
                                                  │        │ index + SHA-256         │
                                                  │        ▼                         │
                                                  │  ┌──────────────┐                │
                                                  │  │ PostgreSQL   │◀── Dashboard   │
                                                  │  │ (dedicated   │    /dashboard  │
                                                  │  │  database)   │    gallery +   │
                                                  │  └──────────────┘    date filter │
                                                  └──────────────────────────────────┘
```

### Components

- **`internal/compat`**: Implements Nextcloud discovery, capabilities, user info, and Login Flow v2 endpoints.
- **`internal/webdav`**: Implements WebDAV (`PROPFIND`, `MKCOL`, `PUT`, `MOVE`, `DELETE`, `SEARCH`) and Chunked Upload v2 (`uploads/`).
- **`internal/storage`**: Writes bit-exact raw bytes to disk with atomic staging, streaming SHA-256 hashing, and timestamp preservation.
- **`internal/store`**: Manages PostgreSQL metadata index and Redis poll tokens / app passwords.
- **`internal/integrity`**: Implements `Verify` (bit-rot detection) and `Reindex` (disk-first recovery).
- **`internal/dashboard`**: Serves the `/dashboard` gallery with `libvips`/FFmpeg thumbnails and recycle bin management.

### Disk-First Principle (Disk Is Source of Truth)

Files on disk are always the authoritative source of truth; PostgreSQL is strictly a rebuildable search/metadata index. Even if PostgreSQL or Redis is lost completely, every original photo and video remains intact on disk and the database index can be reconstructed with a single `reindex` run.

---

## 6. Emulated Nextcloud Protocol Endpoints

> References: Nextcloud Developer Manual — [Login Flow](https://docs.nextcloud.com/server/stable/developer_manual/client_apis/LoginFlow/index.html), [WebDAV Basic](https://docs.nextcloud.com/server/stable/developer_manual/client_apis/WebDAV/basic.html), and [Chunked File Upload](https://docs.nextcloud.com/server/stable/developer_manual/client_apis/WebDAV/chunking.html).

### 6.1 Server Discovery

- `GET /status.php` — Returns JSON identifying a healthy Nextcloud-compatible server and version string (`installed: true`, `maintenance: false`, `needsDbUpgrade: false`, `version`, `productname`).

### 6.2 OCS Capabilities & User Info

- `GET /ocs/v1.php/cloud/capabilities` and `/ocs/v2.php/cloud/capabilities` (with `OCS-APIRequest: true`) — Declares `core` (`webdav-root`) and `files` (`bigfilechunking`) capabilities required by mobile clients.
- `GET /ocs/v1.php/cloud/user`, `/ocs/v2.php/cloud/user`, and `/ocs/v2.php/cloud/users/{id}` — Returns user identity, display name, and quota metadata.

### 6.3 Login Flow v2

1. `POST /index.php/login/v2` — Generates a poll token (20-minute TTL in Redis) and login URL, returning `{ poll: { token, endpoint }, login }`.
2. The mobile app opens the `login` URL in the system browser where the user clicks **Grant access**, generating an app password.
3. The app polls `POST /login/v2/poll` with `token=<poll-token>`:
   - Before approval: returns **HTTP 404** (per specification).
   - After approval: returns **HTTP 200 exactly once** with `{ server, loginName, appPassword }`.

The returned `server` URL must match the exact HTTPS origin used by the client, and `loginName` must match the username used in WebDAV paths.

### 6.4 App Passwords & Basic Auth

- `GET /ocs/v2.php/core/getapppassword` — Issues an app password under Basic Auth (handy for `curl` or desktop testing).
- All WebDAV endpoints authenticate via `Authorization: Basic ...` validated against stored app passwords.

### 6.5 WebDAV & Chunked Upload v2

Under `/remote.php/dav`:

- `PROPFIND /remote.php/dav/files/<user>/...` — Returns XML multistatus listings (including `mtime`, `etag`, and `oc:fileid`) so the app skips already-backed-up files.
- `MKCOL /remote.php/dav/files/<user>/<dir>` — Creates folders.
- `PUT /remote.php/dav/files/<user>/<path>` — Uploads smaller files directly, honoring `X-OC-Mtime` and computing SHA-256 while streaming.
- **Chunked Upload v2** (large videos/photos):
  - `MKCOL /remote.php/dav/uploads/<user>/<uuid>` (with `Destination`)
  - `PUT /remote.php/dav/uploads/<user>/<uuid>/<chunk>` (with `Destination`, `OC-Total-Length`)
  - `MOVE /remote.php/dav/uploads/<user>/<uuid>/.file` (with `Destination`, `X-OC-Mtime`) — Assembles chunks atomically into the final destination file.
  - `DELETE /remote.php/dav/uploads/<user>/<uuid>` — Aborts and cleans up an in-progress upload.
- `SEARCH /remote.php/dav` (RFC 5323 `basicsearch`) — Supports the Nextcloud iOS Media tab listing and pagination headers.

Exact HTTP status codes are critical (`201` on new `PUT`/`MKCOL`, `204` on overwrite/`MOVE`, `207` on `PROPFIND`/`SEARCH`); unexpected codes cause mobile clients to enter retry loops.

---

## 7. End-to-End Data Integrity Model

This 4-layer integrity pipeline is the primary reason PhotoVault exists.

### Understanding Failure Points

A photo backup can degrade at three distinct stages:

1. **Source (iOS / device export):** iCloud *"Optimize iPhone Storage"* can supply compressed or placeholder assets instead of full originals. Changing backup servers cannot fix this stage — enable **"Download and Keep Originals"** in iOS (*Settings → Photos*) so full originals are available before upload.
2. **Transport (network upload):** Dropped connections or misordered chunks can produce truncated files. PhotoVault eliminates this via atomic staging and size/checksum checks.
3. **Storage (disk aging):** Silent disk corruption (bit rot) over time. PhotoVault detects this via periodic SHA-256 verification.

### Four Defense Layers

1. **Layer 1 — Atomic Writes:** All uploads stream to temporary `*.part` files on the same filesystem, `fsync`, verify `OC-Total-Length` (when provided), and atomically `os.Rename` into place. Partial files can never appear as finalized backups.
2. **Layer 2 — Streaming SHA-256 & Deduplication:** Computes SHA-256 on the fly via `io.MultiWriter(file, hasher)` with zero extra disk read pass. Stores `rel_path`, `original_name`, `size`, `sha256`, `taken_at`, `mime`, and deduplication links in PostgreSQL.
3. **Layer 3 — Active Bit-Rot Verification (`cmd/verify`):** Walks every file under `DataDir`, recomputes SHA-256, and reports:
   - Checksum mismatches (potential corruption/bit rot)
   - Files present on disk but missing from PostgreSQL
   - Records present in PostgreSQL but missing from disk
4. **Layer 4 — Disk-First Recovery (`cmd/reindex`):** Scans `DataDir` and rebuilds the entire PostgreSQL index from disk files alone.

### Spot-Check Auditing Recommendation

Periodically copy a small random sample of original files directly from your phone over USB and compare `sha256sum` against the corresponding files in PhotoVault. Matching hashes prove the entire device-to-disk pipeline is bit-exact; any mismatch isolates the issue to iOS export settings.

### Known Trade-off

Because mobile client updates can occasionally alter Nextcloud handshake or WebDAV behavior, protocol compatibility requires light ongoing maintenance. Keeping structured request logs (`LOG_LEVEL=debug`) and comparing against a temporary official Nextcloud Docker container makes diagnosing protocol shifts straightforward. Even if a client update breaks login or upload, the integrity layer guarantees PhotoVault will **never silently corrupt stored files**.

---

## 8. HTTPS & iOS App Transport Security (ATS)

iOS strictly enforces HTTPS via App Transport Security (ATS). For private LAN/VPN deployments, two patterns work reliably:

1. **Caddy Reverse Proxy (Recommended):** Terminate TLS in Caddy in front of PhotoVault (which listens on local HTTP). For private IP addresses, use Caddy's internal CA (`tls internal`), export its root certificate, and install + trust it once on iOS. See [`Caddyfile.example`](./Caddyfile.example).
2. **Direct Go TLS:** Generate a self-signed certificate with a **Subject Alternative Name (SAN)** matching the server IP/hostname and validity **≤ 825 days** (required by iOS). Install the profile under *Settings → General → VPN & Device Management* and enable full trust under *Settings → General → About → Certificate Trust Settings*.

---

## 9. Repository Layout

```text
photovault/
├── cmd/
│   ├── server/main.go      # Nextcloud-compatible backup server & /dashboard
│   ├── verify/main.go      # SHA-256 integrity verifier (bit-rot detector)
│   └── reindex/main.go     # Disk-first PostgreSQL index rebuilder
├── internal/
│   ├── auth/               # Random token generation & WebDAV Basic Auth
│   ├── compat/             # /status.php, OCS capabilities/user, Login Flow v2
│   ├── config/             # .env configuration loader & validation
│   ├── dashboard/          # /dashboard web gallery & libvips/FFmpeg thumbnails
│   ├── httpx/              # HTTP middleware & structured request logging
│   ├── integrity/          # Verify & Reindex core logic
│   ├── server/             # HTTP router & lifecycle runner
│   ├── storage/            # Atomic staging, streaming SHA-256, stale cleanup
│   ├── store/              # PostgreSQL metadata store & Redis token store
│   └── webdav/             # WebDAV files/, Chunked Upload v2 & RFC 5323 SEARCH
├── deploy.sh               # Build, run, verify, reindex & systemd helper
├── Caddyfile.example       # Reverse-proxy TLS template
├── .env.example            # Configuration template
└── ARCHITECTURE.md         # This document
```

---

## 10. Non-Goals

To keep PhotoVault fast, minimal, and reliable as an archival vault, the following are intentionally out of scope:

- Transcoding, compressing, or mutating original photos/videos (thumbnails are generated strictly for `/dashboard` into a separate cache folder)
- Public sharing links or multi-tenant collaboration
- Two-way sync or deleting server originals from client sync rules
- CalDAV, CardDAV, Talk, Notes, or full Nextcloud app suites
- Modifying any shared Immich database tables or Redis keys

---

## 11. Summary of Architectural Decisions

1. **Client:** Official Nextcloud mobile app — the only free client with background auto-upload that requires no custom iOS signing.
2. **Database:** PostgreSQL index on a dedicated database (safely shares an existing PostgreSQL instance).
3. **Cache/Tokens:** Redis with dedicated DB index and key prefix (safely shares an existing Redis instance).
4. **Gallery:** Built-in `/dashboard` with thumbnail caching and date filtering, isolated from WebDAV/OCS handlers.
5. **Transport:** HTTPS via Caddy reverse proxy or direct TLS with SAN certificate trusted on iOS.
6. **Integrity:** Atomic writes + streaming SHA-256 + `verify` + `reindex`, with disk files always serving as the source of truth.
7. **Language:** Go — chosen for single-binary deployment, low RAM overhead, and direct control over the integrity pipeline.
