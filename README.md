# techomato-dailyboard-api

The backend for the DailyBoard app. It keeps a copy of each person's board, and syncs it between their phones item by item.

- **Go** service (standard library HTTP), **PostgreSQL** for data, **Redis** for rate limits (optional).
- **Firebase Authentication** stays the sign-in: the app sends its Firebase ID token and the server checks it against Google's public keys. Only verified email addresses are accepted.
- Runs in **Docker**; built for **Techomato Cloud**. Migrations run at startup.

## How sync works

The phone is the main copy (SQLite). The server stores one row per item: `(user, col, id) → data, ver`.

- `col` is a list such as `habits` or `notes`, or `meta` (single settings like the name or currency) or `order` (the order of a list).
- Every saved change gets the user's next version number. A phone remembers the highest version it has seen (its *cursor*) and asks for everything after it.
- When a phone sends a change it also sends `base`, the version it last saw for that item. If someone else changed the item since, the change is refused as a **conflict** and the server's copy comes back. The phone merges the two field by field (both sides' edits are kept; where both changed the same field, the phone's newest edit wins) and sends the result again.
- Deletes are kept as markers for 180 days (`TOMBSTONE_DAYS`) so other phones remove the item too. A phone that was away longer is told to rebuild (`reset: true`).
- Versions come from a per-user counter under a row lock, so they are handed out in commit order and a pull can never skip a change. The phone's clock is never used.

## API

Every `/v1` call needs `Authorization: Bearer <Firebase ID token>`. Errors are `{"error": "code", "message": "text"}`.

| Method and path | What it does |
| --- | --- |
| `GET /health` | `200 {"ok":true}` when the database answers. Use as the health check path. |
| `GET /v1/sync?since=N&limit=500` | Changes after version N, oldest first: `{changes:[{col,id,ver,data,del}], cursor, more, reset}`. Repeat while `more` is true. On later pages of a download that started at 0 or after `reset`, add `full=1`. |
| `POST /v1/sync` | Body `{device, changes:[{col,id,data,del,base}]}` (up to 500 changes, 256 KB per item). Returns `{applied:[{col,id,ver}], conflicts:[{col,id,ver,data,del}]}`. |
| `DELETE /v1/account` | Delete everything stored for the user. The app deletes the Firebase login after this. Sign-ins made before the delete get `401`, so another phone cannot put data back. The account id and time are kept for `TOMBSTONE_DAYS`. |

Limits: 240 requests a minute per user (`RATE_LIMIT_PER_MINUTE`), 8 MB per request, 20,000 items per account (deleted markers count until they are cleaned up; over it, a push gets `413 too_many_items`).

The `devices` and `reminders` tables from migration `0001` are left over from the removed push feature and are no longer used. Drop them in a new migration when you are sure nothing needs them.

## Run it locally

```bash
cp .env.example .env          # set FIREBASE_PROJECT_ID
docker compose up --build     # API on http://localhost:8080 with its own Postgres and Redis
```

Without Docker: `go run ./cmd/server` with `DATABASE_URL` and `FIREBASE_PROJECT_ID` set.

## Tests

```bash
go test ./...                                   # unit tests; database tests are skipped
TEST_DATABASE_URL=postgres://postgres@localhost:5432/postgres \
TEST_REDIS_URL=redis://localhost:6379/0 go test -race ./...
```

`TEST_DATABASE_URL` must be a user that can create databases: each test makes its own and drops it.

## Settings

| Variable | Required | Meaning |
| --- | --- | --- |
| `DATABASE_URL` | yes | PostgreSQL connection URL. |
| `FIREBASE_PROJECT_ID` | yes | The Firebase project the app signs in with (`techomato-dailyboard`). |
| `REDIS_URL` | no | Redis URL. Without it, limits are kept in memory (fine for one replica). |
| `PORT`, `HOST` | no | Set by Techomato Cloud. Default `8080`, `0.0.0.0`. |
| `CORS_ORIGINS` | no | Allowed browser origins for the web app, comma separated. Default `*` (safe: requests carry a token, not cookies). |
| `TOMBSTONE_DAYS` | no | How long delete markers are kept (default `180`). The server removes older ones every hour. |

## Deploy on Techomato Cloud

1. **Databases.** Create a managed **PostgreSQL 17** database named `dailyboard` and a managed **Redis** named `dailyboard-redis`. Keep both private (no public port). Copy each one's *from apps* connection URL, for example `postgresql://user:pass@tc-db-dailyboard:5432/dailyboard`.
2. **App.** Create an app from this Git repository, branch `master`, runtime **Dockerfile**. Health check path: `/health`. One replica is enough to start; more are safe.
3. **Environment.** Set `DATABASE_URL`, `REDIS_URL` and `FIREBASE_PROJECT_ID=techomato-dailyboard`.
4. **Domain.** Add a domain such as `dailyboard-api.techomato.com` with HTTPS. The app's `DAILYBOARD_API_URL` is this address.
5. **Backups.** Schedule a daily dump of the `dailyboard` database in the cloud's backup settings.
6. Turn on auto-deploy for `master` if you want every push to go live.
