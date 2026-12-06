# Cloud Saves Server

OpenPak's Cloud Saves Server.

| | |
| --- | --- |
| Network | Switch (`*.scsi.srv.nintendo.net`), Harbor; PS3 Online Storage through [`np-ubs`](https://github.com/openpak/np-ubs) |
| Role | Cloud saves: the index of every save under an account, an OpenPak-hosted allowance, and the player's own S3-compatible or WebDAV storage |
| Depends on | PostgreSQL |
| Used by | [`nx-baas`](https://github.com/openpak/nx-baas), [`np-ubs`](https://github.com/openpak/np-ubs), website |
| Image | `ghcr.io/openpak/saves` |
| Licence | AGPL-3.0-only |

## What it serves

| Endpoint | What |
| --- | --- |
| `/internal/*` | Save index and deletion for the website (`X-Internal-Key`) |
| `/internal/accounts/{account}/blobs/*` | Neutral blobs for adapters (PS3 saves), same index and allowance |
| `/scsi/*` | Switch archives and component files, forwarded by nx-baas |
| `/healthz` | Health check |

## Run

```sh
cp example.env .env   # fill in; never commit it
set -a; . ./.env; set +a
go run ./cmd/saves
```

## Docs

- [Protocol](docs/protocol.md)
- [Deploy](docs/deploy.md)

PRDs: openpak/prds (private)

## Local testing and contributing

Run the clean-checkout check without owner credentials or production access:

```sh
GOWORK=off go vet ./... && GOWORK=off go test -race ./...
```

Use `example.env` and local throwaway storage/Postgres; never test against production buckets.

- **Quickstart & starter tasks:** [Repository quickstarts](https://docs.openpak.org/contributors/quickstarts/) · [Contributor backlog](https://docs.openpak.org/contributors/backlog/) · [Ports](https://docs.openpak.org/contributors/ports/)
- **Owner & triage:** `core` team · [Issues](https://github.com/openpak/saves/issues) · [CONTRIBUTING.md](https://github.com/openpak/.github/blob/main/CONTRIBUTING.md) · [SECURITY.md](https://github.com/openpak/.github/blob/main/SECURITY.md)

## Licence

AGPL-3.0-only. See [LICENSE](LICENSE).
