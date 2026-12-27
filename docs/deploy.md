# Deploy: saves

## Running it

```sh
cp example.env .env   # fill in; never commit it
set -a; . ./.env; set +a
go run ./cmd/saves
```

Tests need a Postgres:

```sh
podman run -d --name openpak-saves-test -e POSTGRES_PASSWORD=test -e POSTGRES_DB=saves_test \
  -p 23001:5432 docker.io/library/postgres:18-alpine
SAVES_TEST_DATABASE_URL='postgres://postgres:test@127.0.0.1:23001/saves_test?sslmode=disable' \
  go test -race ./...
```

## Deploying

Tag `v*`; the workflow publishes `ghcr.io/openpak/saves` and the host's quadlet
(`openpak-saves.container`, volume `openpak-saves` at `/app/data`, now only the legacy import source; bytes live in Postgres) auto-updates. The service
needs `SAVES_DATABASE_URL`, `SAVES_INTERNAL_KEY` and `SAVES_CREDENTIAL_KEY` in the shared
`.env`; the website and adapter need `SAVES_URL` and the same `SAVES_INTERNAL_KEY`.

`SAVES_CREDENTIAL_KEY` seals every player's bucket credentials. To change it, stop the service and run `app rekey` once with `SAVES_CREDENTIAL_KEY_OLD` set to the previous key (re-seals every row, verifies each opens under the new key), then start the service on the new key. Losing it without that disconnects them all;
rotating it means every player re-enters their secret. Back it up with the database.

`SAVES_BLOB_ENCRYPTION_KEY` (64-char hex or base64 32-byte secret) encrypts save blobs stored on player-connected storage (Google Drive, OneDrive, S3, WebDAV) using chunked AES-256-GCM bound to the blob key and verified against stored sizes/SHA-256 on every download. If unset, a domain-separated key is derived from `SAVES_CREDENTIAL_KEY`. To rotate it without rewriting remote storage, set `SAVES_BLOB_ENCRYPTION_KEY_OLD` to comma-separated previous keys so existing saves continue to decrypt. Back it up alongside `SAVES_CREDENTIAL_KEY` and the database.

To enable cloud drive connection buttons, set the corresponding OAuth credentials:
`SAVES_GOOGLE_CLIENT_ID` + `SAVES_GOOGLE_CLIENT_SECRET` (Google Drive),
`SAVES_MICROSOFT_CLIENT_ID` + `SAVES_MICROSOFT_CLIENT_SECRET` (OneDrive),
`SAVES_DROPBOX_CLIENT_ID` + `SAVES_DROPBOX_CLIENT_SECRET` (Dropbox),
and/or `SAVES_PCLOUD_CLIENT_ID` + `SAVES_PCLOUD_CLIENT_SECRET` (pCloud — register redirect URI
`https://<host>/account/saves/storage/oauth/pcloud/callback`; encrypted saves are stored inside
a dedicated `/OpenPak Saves` folder created via `createfolderifnotexists`, which works with both
App-folder and Full-access pCloud apps).

## Process termination

Send `SIGTERM` or `SIGINT` and allow at least ten seconds before forcing a stop.
Allow active requests up to six seconds to finish. Long-lived connections can close at the deadline.
Check the service logs before retrying interrupted writes.
