# techomato-dailyboard-api

The backend for the DailyBoard app. It keeps a copy of each person's board, syncs it between their phones item by item, and sends reminders by push when a phone could not schedule them itself.

- **Go** service (standard library HTTP), **PostgreSQL** for data, **Redis** for rate limits and the push worker lease (optional).
- **Firebase Authentication** stays the sign-in: the app sends its Firebase ID token and the server checks it against Google's public keys. Only verified email addresses are accepted.
- **Push**: Android through **Firebase Cloud Messaging** (HTTP v1, free on the Spark plan); iPhone through **Expo's push service**, which delivers with Apple's push service using the app's EAS credentials.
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
| `GET /v1/me` | Account summary: uid, email, version, item and device counts. |
| `GET /v1/sync?since=N&limit=500` | Changes after version N, oldest first: `{changes:[{col,id,ver,data,del}], cursor, more, reset}`. Repeat while `more` is true. On later pages of a download that started at 0 or after `reset`, add `full=1`. |
| `POST /v1/sync` | Body `{device, changes:[{col,id,data,del,base}]}` (up to 500 changes, 256 KB per item). Returns `{applied:[{col,id,ver}], conflicts:[{col,id,ver,data,del}]}`. |
| `POST /v1/devices` | Register a phone for push: `{id, platform: android|ios|web, kind: fcm|expo|none, token}`. |
| `DELETE /v1/devices/{id}` | Forget a phone (sign-out). |
| `PUT /v1/devices/{id}/reminders` | Replace the phone's server reminders: `{items:[{at (unix ms), title, body, loud}]}` (up to 500, within 400 days). Each is pushed once at its time; ones more than an hour late are dropped. |
| `DELETE /v1/account` | Delete everything stored for the user. The app deletes the Firebase login after this. Sign-ins made before the delete get `401`, so another phone cannot put data back. The account id and time are kept for `TOMBSTONE_DAYS`. |

Limits: 240 requests a minute per user (`RATE_LIMIT_PER_MINUTE`), 8 MB per request.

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
| `FIREBASE_SERVICE_ACCOUNT` | for Android push | Service account key JSON, raw or base64. |
| `EXPO_ACCESS_TOKEN` | no | Only if Enhanced push security is on in the Expo account. |
| `PORT`, `HOST` | no | Set by Techomato Cloud. Default `8080`, `0.0.0.0`. |
| `CORS_ORIGINS` | no | Allowed browser origins for the web app, comma separated. Default `*` (safe: requests carry a token, not cookies). |
| `PUSH_WORKER`, `PUSH_INTERVAL` | no | Turn the reminder sender off, or change how often it looks (default `true`, `20s`). The same worker removes old delete markers every hour, so turning it off stops that cleanup too. |
| `TOMBSTONE_DAYS` | no | How long delete markers are kept (default `180`). |

## Deploy on Techomato Cloud

1. **Databases.** Create a managed **PostgreSQL 17** database named `dailyboard` and a managed **Redis** named `dailyboard-redis`. Keep both private (no public port). Copy each one's *from apps* connection URL, for example `postgresql://user:pass@tc-db-dailyboard:5432/dailyboard`.
2. **App.** Create an app from this Git repository, branch `master`, runtime **Dockerfile**. Health check path: `/health`. One replica is enough to start; more are safe.
3. **Environment.** Set `DATABASE_URL`, `REDIS_URL`, `FIREBASE_PROJECT_ID=techomato-dailyboard`, and `FIREBASE_SERVICE_ACCOUNT` (see below). Mark the service account as secret.
4. **Domain.** Add a domain such as `dailyboard-api.techomato.com` with HTTPS. The app's `EXPO_PUBLIC_API_URL` is this address.
5. **Backups.** Schedule a daily dump of the `dailyboard` database in the cloud's backup settings.
6. Turn on auto-deploy for `master` if you want every push to go live.

### Firebase steps (free Spark plan)

1. Firebase console > Project settings > **Cloud Messaging**: make sure *Firebase Cloud Messaging API (V1)* is enabled.
2. Project settings > **Service accounts** > *Generate new private key*. Put the JSON in `FIREBASE_SERVICE_ACCOUNT` on Techomato Cloud (or `base64 -w0 key.json`). Never commit it.
3. Project settings > General > **Add app > Android** with package `com.techomato.dailyboard`, download `google-services.json` and give it to the app build (see the app's README). This is what lets Android phones get a push token.
4. iPhone push needs nothing in Firebase: EAS sets up the Apple push key on the next iOS build (`eas credentials`).
