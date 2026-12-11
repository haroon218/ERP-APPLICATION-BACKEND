# ERP backend

The Go API of a multi-tenant ERP: a modular monolith on PostgreSQL 16 with Row-Level Security
(chi, pgx v5, goose migrations embedded in the binary). The web app is in the `ERP-APPLICATION` repository.

| Command | What it is |
|---------|------------|
| `cmd/api` | HTTP API. Runs the migrations and the first sign-in seed on start. |
| `cmd/worker` | Scheduled jobs (mail, MRP, fiscal submissions, report schedules) and the outbox dispatcher. |
| `cmd/migrate` | `migrate up` / `migrate status`. |

## Run locally

Go 1.27. Without `ERP_DB_URL`, the API starts its own embedded PostgreSQL in `.data/pg`, so it needs no
Docker and no database install.

```bash
go run ./cmd/api              # http://localhost:8080, API under /api/v1
go test ./...                 # every package; each test binary starts its own embedded PostgreSQL
```

To get a sign-in locally, set `ERP_ADMIN_EMAIL` and `ERP_ADMIN_PASSWORD` (10+ characters) before
starting. Then sign in with company account `main`.

## Deploy

See [DEPLOY.md](DEPLOY.md): Neon (database), Render (`render.yaml`, free Docker web service) and
Vercel (web).
