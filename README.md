# Triangle CMS (Delta)

Headless CMS replacement for The Triangle.

- `server/` Go API
- `frontend/` React dashboard
- `scripts/` setup and data helpers

The observability stack (Prometheus, Loki, Promtail, Alertmanager, blackbox,
Grafana dashboards) lives in
[`triangle-infrastructure`](https://github.com/DrexelTriangle/triangle-infrastructure).
The backend still exposes `GET /metrics`; scrape it directly in local dev.

API reference and data models: https://github.com/DrexelTriangle/triangle-cms/wiki

## Prerequisites

Python 3.10+, Go 1.24+, Node.js 20+, Docker with Compose, Git.

## First-time setup

Clone into a `triangle/` parent directory; the setup script clones
`wordpress-etl` and `Scalene` as siblings and installs dependencies for all
three.

```bash
mkdir triangle && cd triangle
git clone https://github.com/DrexelTriangle/triangle-cms.git
cd triangle-cms
python ./scripts/first_time_setup.py
```

Flags: `--target-dir` for a custom location, `--pull` to update already-cloned
repos, `--skip-embeddings` to skip `sentence-transformers` in `wordpress-etl`.

## First local run

1. Create `.env` and set strong values:

   ```bash
   cp .env.example .env
   ```

2. Generate ETL SQL (add `--generate-embeddings` for semantic search):

   ```bash
   cd ../wordpress-etl && .venv/bin/python main.py
   ```

   On Windows, `.venv/Scripts/python.exe main.py`.

3. Copy it into the CMS bootstrap files:

   ```bash
   cd ../triangle-cms && python ./scripts/generate_wordpress_sql.py
   ```

4. Start the stack. Path A runs everything in Docker:

   ```bash
   python ./scripts/setup_containers.py
   ```

   Path B runs MariaDB in Docker and the backend locally:

   ```bash
   docker compose up -d mariadb
   cd server && go run ./main.go
   ```

   Compose services resolve each other by service name (`mariadb`). The dev
   stack no longer runs Loki, Promtail or Grafana; their configs moved to
   `triangle-infrastructure`. Use `docker compose logs`.

5. Verify, then start the frontends:

   ```bash
   curl -k https://localhost:8080/v1/articles/christmas
   cd frontend && npm run dev -- --port 5173   # dashboard on :5173
   cd ../Scalene && npm run dev -- --port 4321 # public site on :4321
   ```

> [!NOTE]
> Scalene only reads a local CMS on its `CMS-Testing` branch
> (`git switch CMS-Testing`). Otherwise it hits production WordPress.

## Common tasks

Reset the database and logs:

```bash
python ./scripts/setup_containers.py --reset-data
```

Run the backend locally against the Docker database: `docker compose stop cms`,
then create `server/.env`:

```env
DB_NAME=triangle
DB_USER=triangle_user
DB_PASSWORD=triangle_password
DB_HOST=127.0.0.1
DB_PORT=3306
ACTIVITY_DB_PATH=./data/activity
```

Activity events go to BadgerDB at `server/data/activity` locally, and to the
`cms_activity_data` volume under Compose.

Tracing is opt-in: add `OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318` (any
OTLP/HTTP collector, e.g. a local Jaeger or Grafana Alloy) to `server/.env` to
get request, SQL and outgoing-HTTP spans plus `trace_id`/`span_id` on request
log lines. Unset, nothing changes. Variables: `deploy/README.md`, "Tracing".

## Rebuild the local DB from the ETL

Runs the ETL, regenerates the seed SQL, recreates the database, verifies, and
restarts the CMS:

```bash
python ./scripts/reseed_from_etl.py
python ./scripts/reseed_from_etl.py --skip-etl       # reuse existing ETL output
python ./scripts/reseed_from_etl.py --no-embeddings  # skip the slow model step
python ./scripts/reseed_from_etl.py --yes            # no confirmation prompt
```

**This is destructive.** The seed files are mounted into
`docker-entrypoint-initdb.d`, which MariaDB replays only on first init, so a
real reseed deletes the `mariadb_data` volume. That takes `cms_users`,
`cms_sessions`, `cms_settings`, polls and the media catalogue with it, not just
imported content. The script prints the row counts at stake and makes you type
`reseed`; it refuses to run without a TTY unless `--yes` is passed.

`--no-embeddings` writes a placeholder that **drops** `article_embeddings`, so
related articles on `/v1/articles/{slug}` come back empty until you re-run with
embeddings.

For rebuilding production data from a fresh WordPress export, see
[`docs/ETL-REBUILD.md`](docs/ETL-REBUILD.md).

## Load an anonymized production snapshot

The alternative to the ETL: a realistic copy of production content, scrubbed by
maintainers. Where snapshots are distributed is **TBD by the maintainers**. Each
one is a `triangle-snapshot-<timestamp>.sql.gz` plus a matching
`.manifest.json`; keep both in the same directory.

```bash
python ./scripts/import_snapshot.py path/to/triangle-snapshot-<timestamp>.sql.gz
python ./scripts/import_snapshot.py --manifest path/to/triangle-snapshot-<timestamp>.manifest.json
python ./scripts/import_snapshot.py <snapshot> --yes    # no confirmation prompt
python ./scripts/import_snapshot.py <snapshot> --no-backup   # skip the pre-import backup
```

It refuses to run at all on a Triangle fleet machine: the Delta, DB1, MaxScale
and WordPress hosts by hostname, or any machine with an address in
`10.248.40.0/24`, `10.248.41.0/24` or the legacy WordPress DB host. There is no
override. If neither `ip` nor `ifconfig` can list addresses it warns and goes on.

Before touching anything it checks the manifest and sha256, then scans the SQL
and refuses anything but plain table data for one database (`USE`, `GRANT`,
database-qualified names, `LOAD DATA`, client commands like `\!` or `source`,
foreign `DEFINER`s). It only runs against the local Docker socket and refuses a
remote `DOCKER_HOST` or docker context.

**It backs up first.** After you confirm, and before anything is dropped, the
current database is dumped with `mariadb-dump` inside the container to
`db-backups/<db>-pre-snapshot-<UTC timestamp>.sql.gz` (directory mode 700, file
600; gitignored). The dump only gets its name once `gzip -t` passes and it ends
with mariadb-dump's completion line; if the backup fails, nothing is dropped.
A database that is missing or has no tables is not backed up. `--no-backup`
skips it (you still have to confirm). To put the old database back (the dump
drops and recreates it whole):

```bash
gunzip -c db-backups/triangle-pre-snapshot-<timestamp>.sql.gz | docker compose exec -T mariadb sh -c 'MYSQL_PWD="$MARIADB_ROOT_PASSWORD" exec mariadb -uroot --default-character-set=utf8mb4 --max-allowed-packet=1G'
```

**This is destructive**, like a reseed: it drops and recreates the app database
inside the compose `mariadb` container, so local users, sessions, settings,
polls and the media catalogue go. It prints what is at stake and makes you type
`import`. The volume is kept, so the mounted ETL seed files are not replayed
underneath the snapshot. The load runs as the app user, then the script checks
the anonymization (no users, sessions, activity or classifieds; scrubbed author
emails/logins and comment PII; only published articles) and the row counts
against the manifest, starts the CMS for its migrations, and checks again. On
any failure the CMS is left stopped and the database keeps a
`_snapshot_import_unverified` table: don't use it, re-import or reseed.

The `mariadb` container must already exist and be running (`docker start` it).
On a machine that has never run the ETL, compose needs the eight seed files it
mounts, so create them empty before the first start:

```bash
mkdir -p server/internal/database/wordpress_etl
for f in 01-authors 02-articles 03-articles-authors 04-seo 05-article-embeddings 06-taxonomy 07-poll-counts 08-comments; do
  touch "server/internal/database/wordpress_etl/$f.sql"
done
python ./scripts/setup_containers.py
```

**Signing in afterwards.** `cms_users` is empty, and the first account to sign
in through OIDC becomes admin; everyone after that is an editor. That needs
`OIDC_ISSUER_URL`, `OIDC_CLIENT_ID` and `OIDC_CLIENT_SECRET` in `.env` (ask a
maintainer for a dev client). Without them the CMS runs with auth disabled and
serves only public read routes, which is enough for Scalene and the public API.
Snapshot authors have no email, so your account is not linked to a byline
automatically.

**Images are not included.** Article `photo_url`s and `<img>` tags in bodies
already point at the public production media host, so they load from there,
read-only. Media library URLs are built from `MEDIA_BASE_URL`, which the local
stack leaves unset (they come out root-relative and 404). To read them from
production too, add an untracked `docker-compose.override.yml`:

```yaml
services:
  cms:
    environment:
      MEDIA_BASE_URL: https://delta.thetriangle.org
```

Environment is read at container creation, so recreate the cms container (or
put `MEDIA_BASE_URL` in `server/.env` when running the backend with `go run`).
Leave it unset if you test uploads: a local upload would get a production URL
for a file that only exists on your machine.

**If the CMS won't come up after the import** (the importer exits 3: data
loaded and verified, CMS unhealthy), `docker compose logs cms` usually shows one
of these:

- `failed to initialize OIDC provider`: `OIDC_ISSUER_URL` in `.env` points at an
  issuer you can't reach. Blank it (or set `OIDC_ISSUER_URL: ""` under
  `cms.environment` in the override) to run read-only.
- `bind: address already in use` on 8080: something else owns the port. Publish
  the CMS elsewhere, loopback-only, in the override (`!override` replaces the
  base port list instead of appending to it):

  ```yaml
  services:
    cms:
      ports: !override
        - "127.0.0.1:28080:8080"
  ```

Recreate the container after editing the override: `docker compose up -d --no-deps cms`.

## ETL SQL generator

```bash
python ./scripts/generate_wordpress_sql.py [source_sql_dir] [output_dir]
WP_ETL_SQL_DIR=... WP_ETL_OUT_DIR=... python ./scripts/generate_wordpress_sql.py
```

Writes `01-authors.sql`, `02-articles.sql`, `03-articles-authors.sql`,
`04-seo.sql`, `05-article-embeddings.sql`, `06-taxonomy.sql`,
`07-poll-counts.sql`, `08-comments.sql`. Embeddings and comments fall back to
placeholders when the ETL did not produce them.

## API docs (Swagger)

The interactive UI is at `https://localhost:8080/swagger/index.html` while the
server runs. A read-only copy is published to
<https://drexeltriangle.github.io/triangle-cms/> from the `server/docs/swagger.json`
committed on `main`, so it is only as current as the last committed `swag init`,
and "Try it out" is disabled there.

The Docker build regenerates the docs. Running locally (Path B), regenerate them
after changing handler annotations:

```bash
cd server && swag init --parseDependency --parseInternal
```

Document an endpoint with swaggo annotations above its handler in
`server/internal/handlers/handlers.go`:

```go
// @Summary My endpoint
// @Tags mytag
// @Produce json
// @Success 200 {object} map[string]string
// @Router /v1/my-endpoint [get]
func MyHandler(...) {
```

Tag order in the UI comes from the `@tag.name` lines in `main.go`.

## Testing

```bash
cd server
go test ./...
go test -coverprofile=cover.out ./...
```

## Media and embeds

The editor supports audio and embedded media. The editor's Embed button accepts YouTube, SoundCloud, Spotify, TikTok and Instagram links and stores them as shortcodes ([youtube URL], [spotify url="..." /] and so on) that the public site expands. MP3 files upload through the same media endpoint as images and are stored as [audio src="..." /]. The URL rules live in frontend/src/lib/embedUrl.ts and must stay identical to Scalene's copy; frontend/src/lib/embed-vectors.json is the shared test set. MP3 uploads require MEDIA_BASE_URL to be set to an https origin; the editor refuses to save an article whose audio URL is not https.

Quizzes. Editors build trivia and personality quizzes on the Quizzes page and insert them with the editor's Quiz button, which stores [quiz id="N"]. The public site reads GET /v1/quiz/{slug} and GET /v1/quiz?ids= and posts answers to POST /v1/quiz/{id}/answers (60 per minute per address). Answer counts are keyed by definition_version; a change to the questions' shape resets them after a confirm. The quiz shortcode shape lives in frontend/src/lib/embedUrl.ts beside the embed rules and must stay identical to Scalene's copy.
