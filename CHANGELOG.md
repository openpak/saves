# Changelog — saves

Generated from git history on 2026-09-15. `git log` stays the source
of truth; this file is the readable summary.

## v0.9.2 — 2026-12-15

- **Fix `extend_upload_timeout` lock contention and nil-pointer panic (prds#366):**
  - `store.WritePart` now defers `FOR UPDATE OF p, v` row locks until after the blob upload callback completes (while keeping the account advisory lock and re-validating `v.status = 'uploading' AND NOT p.shared` before commit), so concurrent `POST .../extend_upload_timeout` updates on `versions.timeout_at` no longer block behind in-flight remote-storage uploads or time out in Postgres.
  - `switchscsi` (`extend_upload_timeout` and `start_upload`) now checks errors from `ExtendTimeout` and `Version` before passing the version to `archiveOf`, eliminating the nil-pointer panic when a store query fails or is canceled.

## v0.9.1 — 2026-12-14

- Handle termination during service restarts. Allow active requests up to six seconds to finish. Long-lived connections can close at the deadline.

## v0.9.0 — 2026-12-13

- **Single connected drive with automatic drive-to-drive transfer:** accounts have at most one connected drive at a time; connecting a different drive automatically transfers all saves from the old drive (and any OpenPak-hosted allowance) to the new drive (verified by read-back), deletes the old copies from the old drive as each version completes, and disconnects/clears the old drive's credentials automatically once empty. Switching again mid-transfer is refused with HTTP `409`.
- **Nextcloud Login Flow v2:** added automated browser-approval Nextcloud connection (`POST /internal/accounts/{account}/storage/nextcloud/start` and `/poll`, `kind="nextcloud"`), always enabled in `/internal/storage/kinds` with SSRF checks on every URL and redirect hop. Mints a dedicated Nextcloud App Password automatically and stores encrypted saves under `/OpenPak`.

## v0.8.0 — 2026-12-13

- **Dropbox & pCloud automated cloud drives:** added sandboxed App folder OAuth2 backends for Dropbox (`SAVES_DROPBOX_CLIENT_ID` / `SAVES_DROPBOX_CLIENT_SECRET`, chunked upload sessions, offline refresh tokens) and pCloud (`SAVES_PCLOUD_CLIENT_ID` / `SAVES_PCLOUD_CLIENT_SECRET`, US/EU region routing via allowlisted `locationid`, streaming `nopartial=1` uploads). Both receive the same server-side AEAD encryption, tamper verification, and automatic migration on connect as Google Drive.
- **OneDrive hardening:** `createUploadSession` now sends `Content-Type: application/json` with automatic `401` token refresh retry, simple uploads send `application/octet-stream`, and unknown-length uploads under 4 MiB fall back cleanly to simple PUT.

## v0.7.3 — 2026-12-13

- **Auto-move on storage connect:** connecting a cloud drive (or other storage) immediately copies any live saves still stored on OpenPak's own allowance onto the connected storage (encrypted and verified by read-back) and deletes the source bytes from OpenPak's database as each version finishes.
- **Prevent legacy `/app/data` re-import:** `ImportDir` tracks imported keys in `blob_imported_keys` so files previously migrated from `/app/data` are never resurrected into Postgres after being moved to user storage or deleted.
- **25 MiB default hosted allowance & automated drives only:** lowered default `SAVES_ALLOWANCE_BYTES` from 1 GiB to 25 MiB (`26214400` bytes) and stopped advertising manual S3/WebDAV in `/internal/storage/kinds` (only automated OAuth drives such as Google Drive are offered; existing S3/WebDAV connections remain readable and disconnectable).

## v0.7.0 — 2026-12-11

- **Google Drive hardening:** uploads larger than 4 MiB or without a known length now stream through Google Drive resumable upload sessions (`uploadType=resumable`, 4 MiB chunks, `308` -> `200`/`201`) so Switch 8 MiB component uploads never hit Drive's 5 MiB multipart cap; `"OpenPak saves"` folder lookup/creation is mutex-serialized; expired access tokens (`401`) and trashed cached folder IDs (`404`) refresh and recover automatically; queries order by `modifiedTime desc`.
- **Server-side AEAD encryption and tamper detection:** every save component and neutral blob written to player-connected remote storage (`gdrive`, `onedrive`, `s3`, `webdav`) is now encrypted with streaming 64 KiB chunked AES-256-GCM (`v1-aes256gcm-64k`, `OPSV` header) using a per-blob HKDF key and AAD bound to the immutable blob key, chunk index, and final-chunk flag; `Put` presigned URLs are bypassed on encrypted backends so all transfers pass through `saves`.
- **Read-time verification & audit:** downloads, exports, Switch fetches, and storage migrations verify AEAD authentication tags plus recorded plaintext and ciphertext sizes and SHA-256 digests (pre-verifying parts up to 16 MiB before sending HTTP `200`). Any modification, truncation, trailing bytes, or file swap inside Google Drive is rejected with HTTP `502` and logged to `audit` as `tamper_detected`.
- **Migrations & key rotation:** Postgres `parts` gains `content_sha256`, `enc_scheme`, `enc_key_id`, `cipher_size`, and `cipher_sha256` automatically at startup; `SAVES_BLOB_ENCRYPTION_KEY` configures the primary master key and `SAVES_BLOB_ENCRYPTION_KEY_OLD` accepts comma-separated prior keys while moving storage (`Move`) decrypts/re-encrypts and verifies read-back atomically.
- Previously unreleased: `DELETE /internal/accounts/{account}/saves` account erasure (fails with 503 if OpenPak-hosted bytes remain).

## v0.6.2 — 2026-11-05

- `app rekey`: re-seals every stored storage setting from `SAVES_CREDENTIAL_KEY_OLD` to `SAVES_CREDENTIAL_KEY`, one row at a time (compare-and-swap, read back and opened under the new key); repeatable, prints counts only. Run with the service stopped, then start it on the new key

## v0.6.1 — 2026-11-03

- v0.6.0 did not build (its `main.go` referenced the request logger package, committed only now); same content as v0.6.0 plus `internal/httplog`: one log line per request (method, path, status, duration; never query, headers or bodies)

## v0.6.0 — 2026-11-03

- the OpenPak-hosted allowance now stores its bytes in Postgres (tables `blob_objects` and `blob_chunks`, 4 MiB chunk rows, streamed both ways, a pool of 3 connections of its own), so one database backup covers the saves too. Created at start, nothing to run
- at start, every file under `SAVES_LOCAL_DIR` is imported once: each copy is read back and checked by size and sha256, a part already stored identically is skipped (restarts change nothing), a part the database holds with other content is kept as the newer one, and the files are never modified or deleted. A failed verification stops the service. The log line gives found / copied / already-there counts
- the player's own S3, WebDAV, Google Drive and OneDrive backends are unchanged

## v0.5.0 — 2026-11-03

- neutral blob routes for networks that are not the Switch (first user: PS3 Online Storage via `np-ubs`): `PUT|GET|DELETE /internal/accounts/{account}/blobs/{platform}/{title}/{name}`, a paged list with totals and a folder `seq`, `GET .../usage`, and `GET /internal/blobs/icons/{icon_id}`. See docs/protocol.md "Neutral blobs". The `/scsi` routes are unchanged.
- blobs are ordinary saves and versions (`title_id` is `<title>:<name>`, `meta` carries the caller's JSON, icon id and md5), so they count against the same per-account allowance as Switch backups, honour the player's own S3/WebDAV storage, are erased with the account, and appear in `GET .../saves` and the website listing labelled with their console (`PS3`)
- per-platform retention for blobs: `SAVES_BLOB_KEEP` (`ps3=1,default=1`); the Switch retention (newest two) and the emulator retirement skip blobs
- `SAVES_BLOB_MAX_BYTES` caps one upload (icon + data), default 2 GiB; bodies are streamed to the backend and never held in memory
- new table `blob_seq` and an index on the icon id (created at start, nothing to run)

## v0.4.5 — 2026-10-12

- ACNH recovery grants (`/permissions`) expose the current island backup within the authenticated account; device-scoped archive lists distinguish a local backup cache from cross-device recovery
- ACNH island backups and other console archives charge compressed component bytes against quota instead of reserving the expanded save-image size; concurrent uploads, retries and chunked requests enforce the same account allowance

## v0.4.3 — 2026-10-09

- a delta upload keeps the previous archive's untouched chunks: they are shared (not copied) until `finish_upload` makes them part of the new archive, so the delta lists, downloads and exports whole
- a chunk the console replaces (`component_files/<id>/update`) gets its own blob key first; the previous archive's bytes are never overwritten
- retention and deletes remove a blob only when no live or uploading archive still points at it

## v0.4.2 — 2026-10-08

- `start_upload` answers a real `num_of_partitions` (one per 8 MiB of `data_size`, 1..64; a delta repeats its previous archive's)
- `generate_key_seed_package` builds the real KeySeedPackageV0 (AES-128-GCM body, RSA-PSS-SHA256 signature) from keys in files named by `SAVES_KSP_SIGNING_KEY_FILE` and `SAVES_KSP_PACKAGE_KEY_FILE`; without them it answers 503 as before
- the M0 random-package experiment (`SAVES_M0_KEY_SEED`) is gone

## v0.4.1 — 2026-10-08

- `DELETE /internal/accounts/{account}/saves/{platform}/{title}` deletes every backup of a title
- listed versions carry `console` ("Harbor" or "Switch") instead of the device id
- start_upload records which client uploaded (`X-OpenPak-Client`) so the website can say Harbor

## v0.4.0 — 2026-10-08

- breaking: the emulator save API is retired; `PUT`/`GET /internal/accounts/{account}/saves/{platform}/{title}` answer 410 Gone with a JSON reason
- the cloud holds console archives only; versions the old API stored are marked `retired` at start (hidden from lists, downloads, restore and the console)
- `app purge-retired` deletes retired versions, their bytes and emptied save records
- retention is again the plain last 10 per title (no per-kind split); the emulator "newest" is gone

## v0.3.2 — 2026-10-08

- retention keeps the last 10 versions of each kind (console archives, emulator saves) per title, so neither pushes the other out
- the emulator API's newest save is the newest emulator-format save, never a console archive

## v0.3.1 — 2026-10-08

- scsi: the console list holds only archives made through the console protocol; emulator-API saves are no longer sent as incomplete console records (one made firmware 23.0.1 refuse the whole list, 2179-3201)
- scsi: listed records are complete for the 23.0.1 record check (32-byte `encoded_digest`, no `component_files`); an older 8-byte digest is zero-padded
- scsi: error bodies carry the console's `code` (`0001` = no such archive)
- scsi: `component_files/create` answers an index the archive already has instead of adding it twice
- scsi: `finish_upload` keeps `encoded_key_seed` and `encoded_mac` (a delta keeps its series' seed)
- scsi: no account ids in log lines

## v0.3.0 — 2026-09-16

- scsi: v2 and v3 prefixes, POST-only actions, and a fixed archive that stays fixed
- the allowance is reserved by the upload, not recomputed after it
- a stale upload is a conflict at commit, and a conflict is never the current version
- the sweep retries deletions a backend refused
- every version records the storage location it was written to; changing storage no longer moves old backups
- ci: vet, race tests and a Postgres that a skip cannot hide
- a rotated OAuth refresh token is sealed back into the settings it came from
- console backups export whole, as a zip of their components
- player storage on this deployment’s own network is refused unless an administrator allows it
- restore writes a new version over the same bytes; the one it came from keeps its number
- the move verifies every object by reading it back, can be run again, and goes both ways
- the console can delete a backup (firmware 22.5.0: `save_data_archives/<id>/delete`)
- the M0 key-seed experiment is off unless SAVES_M0_KEY_SEED says otherwise
- release: job-scoped registry auth file [989d4b7]
- release: build on the self-hosted runner with podman; private-repo minutes are metered [1f2bc15]
- Go 1.26, the house version [f2b0613]
- ci: a port podman picks, and a release workflow that starts [41f4d25]

## v0.2.1 — 2026-09-10

- WebDAV: create the share's own folder, not only a key's parents [caa9b0e]

## v0.2.0 — 2026-09-10



## v0.1.0 — 2026-09-10



## v0.1.0 — 2026-09-10

- The saves service: index, allowance, and the player's own storage [5e0d425]
- seed: empty saves, AGPL-3.0-only, clean-room gate [2709589]

