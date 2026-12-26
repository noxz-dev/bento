# The example shop

A small platform to try Bento on. It has the parts a real one has: a gateway, a frontend, an API, a worker, a migrator, two setup jobs, an end-to-end suite, a shared sign-in service, and four stateful servers. People, tokens and passwords in it are made up.

Each folder stands for one repository on the Git host.

| Repository | Components | What it does |
| --- | --- | --- |
| `frontend` | frontend | One page. Reads the API's address when it starts |
| `api` | api | Takes orders, stores them in PostgreSQL, sends them to RabbitMQ. Accepts internal tokens only. Has an `.env.schema` |
| `worker` | worker | Takes orders from RabbitMQ, writes a receipt to MongoDB and an event to ClickHouse. Has no `.bento` folder; `catalog.yaml` describes it |
| `gateway` | gateway | Only an nginx config, no image |
| `migrator` | migrator | Applies `db/postgres`, `db/mongodb` and `db/clickhouse`, and records each file |
| `jobs` | bootstrap, seed | Two components from one repository and one image. Seed does nothing yet |
| `e2e` | e2e | Signs in with the test token, orders through the gateway, checks all four stores, writes a JUnit report and keeps the answer that a failed check got. Bento runs it after every deployment and compares it with `main` |
| `auth` | auth | The shared service: a sign-in page without passwords in place of Entra ID |

Beside them:

- `compose.yaml` and `nginx.conf` are the platform as it runs without Bento, the input of `bento init`. `nginx.conf` is a link to the file in `gateway`.
- `catalog.yaml` is the reviewed result of that import.
- `kit` and `go.mod` are the shop's Go library. The lab copies them into every repository, so that each one builds alone.
- `../features` holds patch sets over these repositories: `gift-wrap` (api and migrator, with a migration), `broken-migration` and `crashing-worker`.

## Run it without Bento

```
go run ./internal/lab/cmd/lab compose
```

This builds the images, starts `compose.yaml` and prints the address. Ctrl-C removes everything. The network uses 10.232.0.0/26; set `SHOP_SUBNET` if that range is taken.

## Run it with Bento

```
go run ./internal/lab/cmd/lab up
```

The lab starts a Git host with these repositories, a registry, and a pipeline that builds an image for every push. It writes a config for Bento and prints the next steps. `lab help` lists the commands that play the developers, such as `lab feature gift-wrap`, `lab push`, `lab comment` and `lab merge`.

## An order

1. The browser has no session, so the gateway sends it to the sign-in page. It comes back with a ticket, and `auth` turns that into a cookie for this hostname.
2. For each request the gateway asks `auth` and passes an internal token on. The API checks the token against the public keys of `auth`.
3. The API stores the order as pending and publishes it. When RabbitMQ does not take it, the order is marked as failed.
4. The worker writes the receipt and the event, then reports the order as done. The API marks it as processed.

`GET /api/orders/{id}` shows PostgreSQL and the way over RabbitMQ, `/receipt` below it shows MongoDB, and `/events` shows ClickHouse.

## What the sign-in service offers Bento

| Path | Purpose |
| --- | --- |
| `GET /check` | Called for each request. Takes the session cookie of an environment, or a test token as bearer token. Answers 200 with `X-Internal-Token`, `X-Auth-Request-*` headers and `{"email","name","roles"}`, or 401 |
| `GET /sign-in?return_to=` | The public sign-in. Returns with `ticket=`, valid once, for a minute and for that address, and only to hosts below the base domain or `.localhost` |
| `POST /redeem` | Takes `{"ticket","return_to"}` when Bento signs a person in to its own dashboard. Answers 200 with `{"email","name","roles"}`, or 401 for everything but an unused ticket for that address |
| `GET /test-token` | `{"token","expires_at"}` for the test identity. `GET /check` takes the token only for the environment it was issued for, named in `X-Bento-Environment`, except one issued for `~local`, which is good everywhere |
| `POST /hooks/environment` | Takes `{"event","name","id","hostnames"}` and logs it |
| `GET /.well-known/jwks.json` | Public keys of the internal tokens |

Every start makes a new signing key unless `SIGNING_KEY` holds 32 bytes in Base64, so a restart signs everyone out. The API fetches the new key by itself.

## Change something

Every repository with an image has a `VERSION` file. The log names the version, the services answer it at `/version`, and the page shows those of the frontend and the API. The shop's own images run as user 65532 and work on the read-only file system without capabilities that Bento gives them.
