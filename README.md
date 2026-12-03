# MyPosts Go backend

MyPosts serves HTTP/JSON directly with Go's `net/http`. The entry point is
`cmd/gateway`. PostgreSQL stores users, posts, and refresh tokens; Redis tracks
revoked access tokens.

## Run locally

Use Go **1.26.0**, Docker with Compose v2 or newer, and Make.

```sh
install -m 600 .env.example .env
openssl rand -hex 32                        # paste into JWT_SECRET in .env
make docker-up                              # starts PostgreSQL and Redis; waits for health
make migrate-up                             # applies versioned migrations explicitly
set -a; . ./.env; set +a                      # export settings for the host process
GOTOOLCHAIN=go1.26.0 go run ./cmd/gateway
```

Check `curl -fsS http://127.0.0.1:8080/healthz` for process liveness and
`curl -fsS http://127.0.0.1:8080/readyz` for PostgreSQL and Redis readiness.
The simulator can use `http://localhost:8080`; a physical device on
the same network needs the host's reachable IP and a development-only
cleartext allowance. For host-only development set `HTTP_HOST=127.0.0.1`.

To run the app in Docker instead of on the host, use `make docker-app` **after**
`make migrate-up`. Compose publishes only HTTP from the backend, on host
loopback. Its PostgreSQL and Redis ports also bind to host loopback. `HTTP_PORT`
and `POSTGRES_PORT` control host ports; set `REDIS_PUBLISH_PORT` and update
`REDIS_ADDR` together for host runs. The backend container uses service names
and the standard container ports regardless of these host settings.

`make docker-down` stops the containers and keeps the named volumes. PostgreSQL
initialization variables only take effect on a new volume. Redis has AOF enabled
with `appendfsync always`, `noeviction`, and a persistent `/data` volume. Monitor
Redis memory and disk use: do not trade away revocation durability for eviction.

### Migrations

`make migrate-up` and `make migrate-down` run golang-migrate **v4.19.1** against
`scripts/migrations/`. Down rolls back **one migration** and can delete data.
Never edit an applied migration; add a new numbered up/down pair. The backend
does not auto-migrate. Production deploys should run the same versioned
migrations in a separate job using verified PostgreSQL TLS and migration-only
credentials. The included Compose file is for local development.

### Configuration

The backend reads environment variables, not `.env` directly. Defaults apply to
unset variables; an explicitly empty JWT secret or invalid setting fails startup.

| Settings | Default / requirement |
| --- | --- |
| `APP_ENV` | `development` (`dev`), `local`, `test`, or `production` (`prod`). |
| `HTTP_HOST`, `HTTP_PORT` | `0.0.0.0`, `8080`. Choose a private bind address for production behind ingress. |
| `POSTGRES_HOST`, `POSTGRES_PORT`, `POSTGRES_DB`, `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_SSLMODE` | `127.0.0.1`, `5432`, `myposts`, `myposts`, no password default, `disable`. The app assembles the connection URL and sets the session time zone to UTC. Production requires `verify-full`. |
| `REDIS_ADDR`, `REDIS_PASSWORD`, `REDIS_DB`, `REDIS_TLS` | `127.0.0.1:6379`, empty, `0`, `false`. Production requires TLS. |
| `JWT_SECRET` | Required random signing secret of at least 32 bytes; the example placeholder is rejected. Do not log or commit it. |
| `JWT_TTL`, `REFRESH_TOKEN_TTL`, `REFRESH_GRACE_PERIOD` | `15m` (minimum `1s`), `720h`, `5m`; this version requires exactly five minutes of refresh grace. |

The access JWT uses **HS256** with issuer **`myposts`**. Keep signing secrets,
database credentials and TLS private keys out of images, source control and log
output. In production, specify `APP_ENV=production` and use database/cache DNS
names that match their TLS certificates. Provide a PostgreSQL trust root (e.g.
via `PGSSLROOTCERT`) and install the Redis CA in the system trust store (or set
`SSL_CERT_FILE` for a mounted trust bundle). Keep Redis TLS certificate
verification enabled.

### Limits

- HTTP request bodies: **1 MiB** including JSON escaping, returning `413` on
  overflow. Handler budget: **5s**; Redis call budget: **500ms**.
- **4** concurrent bcrypt operations per process, cost **12** by default.
  Login: **3–32** ASCII characters (`[A-Za-z0-9_-]` before lowercase).
  Password: at least **8** Unicode characters and at most **72** UTF-8 bytes.
- Post title: **1–200** Unicode characters; body: **1–50,000** Unicode
  characters. Feed page size defaults to **20**, range **1–100**.
- Ingress shares **20 requests per IP per fixed minute** across Register, Login,
  and Refresh. iOS budgets are **10s** per HTTP attempt and **20s** for a
  protected operation including refresh and retry.

## Production ingress reference

[`deployments/haproxy.cfg`](deployments/haproxy.cfg) is a single-instance
HAProxy 3.2+ example. Set its PEM path and backend address, keep the backend
reachable only from the proxy, and check the rendered config with
`haproxy -c -f deployments/haproxy.cfg`. The reference terminates HTTPS and
proxies to backend HTTP on `127.0.0.1:8080` in the same network namespace.
The gateway creates an `X-Request-ID` for service logs and returns it to the client.
HAProxy removes the inbound ID and untrusted forwarding headers and logs the
captured response ID without logging the raw request URI. The routing probe uses `/healthz`
so public authentication still reaches PostgreSQL during a Redis outage.
Monitor `/readyz` separately for full dependency readiness.

The stick table keys each counter by the actual TCP peer IP and UTC Unix minute.
All requests to `/v1/auth/register`, `/v1/auth/login`, and `/v1/auth/refresh`
share one counter: the first 20 pass, and further requests get `429`. Paths must
use the API's canonical ASCII spelling; queries are permitted and do not change
the counter. Full tables fail closed for new buckets (`503`). Because the table
is in memory, restarts reset counters. Clients behind the same NAT share a
quota; a fixed window also allows a burst across a minute boundary.

Deploy this reference where the socket peer is the client. Do not put it behind
an IP-rewriting proxy and expect per-client quotas, or use client-supplied
`Forwarded`/`X-Forwarded-For` to restore them. Multiple active ingress instances
need a single quota authority or deterministic routing to one counter owner
per IP. Redis is not used for this policy.

## API behavior

| Method | Path | Request | Success body |
| --- | --- | --- | --- |
| POST | `/v1/auth/register` | `login`, `password`, `user_identify_string` | `access_token`, `refresh_token` |
| POST | `/v1/auth/login` | `login`, `password`, `user_identify_string` | `access_token`, `refresh_token` |
| POST | `/v1/auth/refresh` | `refresh_token`, `user_identify_string` | `access_token`, `refresh_token` |
| POST | `/v1/auth/logout` | `user_identify_string` | `{}` |
| GET | `/v1/posts` | Optional query: `page_size`, `next_cursor` | `items`, `next_cursor` |
| POST | `/v1/posts` | `title`, `body` | `{}` |
| GET | `/v1/posts/{post_id}` | — | `post` |
| PATCH | `/v1/posts/{post_id}` | Optional `title` and `body` | `{}` |
| DELETE | `/v1/posts/{post_id}` | — | `{}` |

Logout and all post routes require a Bearer token. Successful API requests return
`200`. Post summaries include `id`, `author_id`, `author_login`, `title`,
`created_at`, `updated_at` and `is_mine`; a detailed `post` also includes `body`.
Dates use RFC 3339 in UTC.

- Send a canonical lowercase UUID v4 as `user_identify_string` in all four
  auth operations. Generate it once per installation and keep it across logins.
  It identifies an installation; it is not a credential or proof of possession.
- Register and Login return an access JWT and an opaque refresh token. Use
  `Authorization: Bearer <access_token>`. Refresh rotates the token in PostgreSQL. For less than five minutes
  after rotation, a still-unexpired prior refresh from the same installation
  and login can recover the current pair without extending the refresh TTL.
- Logout removes the current login's refresh history, then revokes the
  presented access JWT in Redis until its expiration. Earlier access JWTs other
  than the one presented may still work until they expire. Other installations
  are unaffected; a stale Logout also leaves a newer login on the same
  installation intact. If Redis fails after the database commit, Logout returns
  `503`; a retry with the same JWT can confirm the revocation.
- Send no cursor for the first feed page and pass the response's `next_cursor`
  to get the next page. Ordering is newest first by `(created_at, id)`. New
  entries above the current position appear on a first-page reload; deleting
  the cursor post doesn't break pagination. The feed does not return `body`.
- PATCH takes `{"title":"New title"}` or `{"body":"New body"}`. Omitted and null
  fields are unchanged; at least one field must be set. Changing or deleting
  another user's post returns `403`; deleting an absent post returns `404`.
- The JSON error envelope retains the numeric `code`, safe `message`, and
  optional `details` used by existing HTTP clients. Only a `401` with detail
  type `type.googleapis.com/google.rpc.ErrorInfo`, reason `ACCESS_TOKEN_EXPIRED`,
  and domain `myposts` should trigger automatic refresh. The detail type is a
  compatibility string in JSON.

## Test

```sh
make test
# After configuring dedicated services:
export TEST_POSTGRES_URL='postgres://myposts:local-myposts-password@127.0.0.1:15432/myposts_test?sslmode=disable&timezone=UTC'
export TEST_REDIS_ADDR=127.0.0.1:16379
make test-integration
```

`make test-integration` requires both variables and runs
`go test -race -tags=integration ./...`. Use a disposable PostgreSQL database
and a reachable Redis test instance; never point the suite at production.
If using this Compose file, a separate project keeps test data and ports apart:

```sh
POSTGRES_DB=myposts_test POSTGRES_PORT=15432 REDIS_PUBLISH_PORT=16379 REDIS_PASSWORD='' \
  docker compose --env-file .env -p myposts-test -f deployments/docker-compose.yml up -d --wait postgres redis
```

Match the test URL's user and password to the local `.env` (percent-encode
reserved URI characters in a password). Remove the disposable project and its
volumes afterward with `docker compose --env-file .env -p myposts-test -f
deployments/docker-compose.yml down -v`.

## Smoke test

```sh
curl -fsS http://127.0.0.1:8080/v1/auth/register \
  -H 'Content-Type: application/json' \
  -d '{"login":"reader_one","password":"local-demo-password","user_identify_string":"c246e048-ab15-439f-9292-d11e89b083bf"}'

curl -fsS 'http://127.0.0.1:8080/v1/posts?page_size=20' \
  -H "Authorization: Bearer $ACCESS_TOKEN"
```

Set `ACCESS_TOKEN` privately from the registration response.
