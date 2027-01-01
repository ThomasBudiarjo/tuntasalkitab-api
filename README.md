# Tuntas Alkitab Android API

Go standard library + chi JSON API for the [Android app](https://github.com/ThomasBudiarjo/tuntasalkitab-apk). Uses the same `users` and `reading_progress` tables as [tuntasalkitab.com](https://github.com/ThomasBudiarjo/tuntasalkitab); there is no separate account database. Google ID token `sub` maps to `users.google_id`, not email. No anonymous API login.

## Run locally

Requires Go 1.27. Set a **web** OAuth client ID (the same one configured in the Android app) and a random secret of at least 32 bytes:

```sh
export GOOGLE_CLIENT_ID='your-web-oauth-client-id.apps.googleusercontent.com'
export API_TOKEN_SECRET="$(openssl rand -hex 32)"
export DATABASE_PATH=./bible-tracker.db
go run .
```

Local defaults: SQLite at `./bible-tracker.db` and HTTP port `8494` (override with `PORT`). `DATABASE_PATH` is for local SQLite development only. Do not commit secrets or database files.

## Production deployment checklist

- Deploy this repository as the standalone Android API service. Do **not** deploy the website repository's closed, unmerged mobile API PR alongside it.
- Set `TURSO_DATABASE_URL` and `TURSO_AUTH_TOKEN` for the **same Turso database used by tuntasalkitab.com**. Both are required; the service rejects a partial pair.
- Set `GOOGLE_CLIENT_ID` to the web OAuth client ID supplied to Android Google Credential Manager as its server client ID.
- Set `API_TOKEN_SECRET` to a stable, random secret of at least 32 bytes. Changing it invalidates every API access and refresh token. Do not reuse or invent a placeholder secret.
- Do not run a migration or schema setup step. The Turso path executes no embedded schema, `CREATE TABLE`, or `ALTER TABLE` statements and uses only the existing `users` and `reading_progress` columns. `schema.sql` is only for local SQLite bootstrap and tests.
- Configure Android `TUNTAS_API_BASE_URL` as this service's public HTTPS **origin with a trailing slash**, for example `https://api.example.com/`. Do not append `/api/v1/`, and do not set it to `https://tuntasalkitab.com/`; the website is not this API service.
- Keep HTTPS termination enabled, optionally set `PORT` if the platform does not inject it, then verify `GET /health` returns `204` and `GET /api/v1/plan` returns `200` with an `ETag` header.

Android Google Credential Manager also requires an Android OAuth client configured with the app's package and signing certificate.

## API (`/api/v1`)

| Method and path | Purpose |
| --- | --- |
| `POST /auth/google` `{ "idToken": "…" }` | Verify Google ID token (signature, issuer, audience, expiry); return `{accessToken, refreshToken, expiresAt, user}`. |
| `POST /auth/refresh` `{ "refreshToken": "…" }` | Return a new signed access/refresh pair; the old refresh token remains valid until its original expiry. |
| `GET /me` | Bearer auth (Android JWT or personal API token); returns `{id, email, name}` for the authenticated user. |
| `GET /progress?since=0` | Bearer auth (Android JWT or personal API token); complete progress snapshot. Nonzero `since` is rejected. |
| `POST /progress` `{ "roundVersion": 0, "items": [{"dayOfYear": 12, "completed": true, "updatedAt": 1738368000200}] }` | Bearer auth (Android JWT or personal API token); batch up to 400 unique days 1–365, persist local intent and echo the stored status. |
| `GET /rounds` | Android access JWT only. Returns `{version, name, completed, finished, archives}` for this account. |
| `POST /rounds/start` `{"version":0,"name":"Bacaan 2025"}` | Android access JWT only. Archive completed days and start an empty round. |
| `POST /rounds/restore` `{"version":1767225600000,"name":"Bacaan 2026","restoreId":1}` | Android access JWT only. Archive current progress if nonempty and move the selected archive back to active progress. |
| `GET /plan` | Public reading plan `{version, days}`; supports `ETag` / `If-None-Match`. |
| `GET /openapi.yaml` | Public OpenAPI 3.1 specification (see also [`openapi.yaml`](openapi.yaml)). |

Personal API tokens (`ta_…`) are created and revoked from the website's `/api-token` page (stored as SHA-256 hashes in the shared `api_tokens` table) and grant read/write access to `/api/v1/me` and `/api/v1/progress`. CORS is enabled on `/api/v1/*` (`Access-Control-Allow-Origin: *`, `Authorization` & `Content-Type` headers) so browser-based custom interfaces can call the API directly.

`GET /health` responds 204 when the database can be reached. Progress responses include `{serverTime, roundVersion, items}`. Store `roundVersion` with the snapshot and send it unchanged with edits made to that snapshot. Omission means `0`, valid only before the first switch. A mismatch returns `409` without writing any items. Pull `since=0` and replace the local checklist, including days absent from the response. Never retry old edits under the new version. Clients that omit the version need an update before they can write after a switch. `updatedAt` in responses is the response time in epoch milliseconds, not a modification time or delta cursor. In pushes, `updatedAt` is stored as `completed_at` when a day becomes completed; a day that is already completed keeps its stored time. Times in the future or before 31 December 2025 are replaced with the time of the push.

### Reading rounds

`GET /rounds` reports the active `name`, its `completed` day count, and the number of `finished` 365-day rounds including the active one. Each archive contains `{id, name, archivedAt, days}`; each completed day contains `{day, completedAt}` with the stored completion time as a string. `archivedAt` and the last switch `version` are epoch milliseconds; `version` starts at `0`.

For both switches send the latest `version` and a `name` for the **outgoing** round (1–80 characters after trimming). For restore, send the positive archive ID as `restoreId`. Both return `204` without a body on success; reload rounds and progress. Invalid requests return `400`. A stale version, unavailable archive, or starting from an empty round returns `409`; reload history before deciding whether to retry. Missing credentials, refresh tokens and personal tokens return `401`.

## Proposed Android-side reconciliation (not implemented yet)

Every toggle should update the app's local store immediately, whether online or offline, so the UI never waits for a network request and a failed request cannot lose user intent. When online, reconcile promptly; when offline, leave it pending and reconcile when connectivity returns. Before pushing pending rows (including on first sign-in), fetch a full server snapshot and compare the **sets of completed day numbers**, not just their counts. The UI can show `Server: N days read` and `Local: M days read` when the sets differ, then let the user choose which side wins. If the sets already match, sync quietly without showing a choice. Choosing server replaces local completion state; choosing local writes the local completion state to the server (including `completed: false` for server days the user unchecked locally). An absent server row means unchecked. Keep the chosen result locally after the write and confirm it with another full pull.

The app should persist the last **successfully reconciled set of completed days per Google user** as a local baseline. `lastSyncAt` alone is only a display/checkpoint timestamp, not a change history. Relative to that baseline, if both current sets only *add* days (no days removed), union those additions and sync automatically; this covers a new day's completed count growing on either side. If a day was removed, changes conflict, or no trustworthy baseline exists and sets differ, ask the user rather than guessing from a higher count. Save a new baseline only after the API write and follow-up pull succeed. This is entirely app-side bookkeeping; it adds no Turso columns or tables.

If writes from the website or another phone can race with reconciliation, app-only comparison is insufficient: a server edit between the pull and push can still be overwritten. For robust protection **without changing the database**, a future API revision can return a hash/ETag of the complete progress set and require the same value (`If-Match`) on a transactional conditional batch write; if it differs, return `409` so the app fetches again and re-evaluates rather than overwriting unseen changes. This requires coordinated Android **and API code** changes, but no new Turso schema. A hash of current state cannot reveal intermediate edits that return to the same state.

**Current Android/API code has not implemented this flow.** Android `SyncRepository` currently pushes pending local rows first and then pulls the server snapshot; it stores `lastSyncAt`, not a per-day reconciliation baseline. The API accepts unconditional progress pushes within a round; it cannot decide which source the user prefers. Both sides need code changes before choice/automatic-addition/conditional-write behavior exists.

## Shared database

**The website owns the Turso schema.** Deploy its `reading_rounds`, `reading_archives` and `archived_days` tables before this API, since progress pushes also check `reading_rounds`. The API runs `schema.sql` only on local SQLite. `reading_progress` holds the active round. The reading plan is copied from the website's embedded `internal/reading/plan.json`, not put into a table.

**Sync tradeoff:** round switches reject stale writes independently of the device clock. Within one round the last accepted push wins. A delayed offline push can overwrite a newer website toggle because the website clears `completed_at` on uncheck and there is no modification timestamp.

**Authentication tradeoff:** access tokens expire after 15 minutes. Refresh tokens are signed JWTs valid for up to 30 days from Google sign-in; refreshing does not extend that deadline. With no token table, used refresh tokens cannot be revoked or made single-use—replays remain valid until expiry. Rotate `API_TOKEN_SECRET` to invalidate *all* tokens. There is no server logout endpoint in the Android contract; sign-out only removes local credentials. HTTPS is required outside local development.

Run checks with `go test ./...` and `go vet ./...`. Tests use an isolated SQLite file and do not connect to Turso or Google; live Turso/auth integration requires deployment credentials and a real Google sign-in.
