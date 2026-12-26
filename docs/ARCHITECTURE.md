# Bento architecture

`docs/DESIGN.md` says what Bento does. This file says how the code is divided and settles what the design leaves open. When the two disagree, DESIGN.md wins, except under "Deviations".

## Rules for all code

- Shared types live in `internal/core`, config in `internal/config`. Core imports nothing from Bento.
- Errors that can reach a user are `*core.Error` with a `Reason`. Every reason has a hint in `reasons.go`.
- Core packages (`control`, `reconciler`, `resolver`, `intake`, `hygiene`, `pool`) reach the outside only through interfaces in `core`. They use the standard `time` package directly, so they run inside a `testing/synctest` bubble. They take an `io.Reader` for randomness and never use a global random source.
- Every goroutine ends when its context ends. No fire-and-forget goroutine. No polling with `time.Sleep` in tests; use synctest or channels.
- Log with `log/slog` and the attributes `env`, `revision`, `step`. Never log a `core.Value` content, a token or a password.
- Comments say why, not what. No comment that repeats the code.
- Tests check behaviour through the package's public functions.

## Packages

| Package | Exposes |
| --- | --- |
| `core`, `config` | types, interfaces, config |
| `catalog` | `ParseCentral`, `LoadCentral`, `Validate`, `Loader`, `Lint`, `ParseEnvSchema` |
| `importer` | `bento init` drafts from Compose and nginx |
| `render` | `Render(Input) (Output, error)`, `Platform(...)`, template evaluation |
| `store` | `Open(path) (*Store, error)` implements `core.Store` |
| `secret` | `New(store, key, rand)` implements `core.SecretSource`; `Redactor` |
| `blob` | `NewDir`, `NewS3` implement `core.BlobStore`; `Snapshotter`, `Restore` |
| `driver` | `Factory` implements `core.DriverFactory`; sub-packages `postgres`, `mongodb`, `clickhouse`, `rabbitmq`; `drivertest.Contract` |
| `protocol` | runner wire protocol, both ends |
| `pool` | control side: `Pool` implements `core.RunnerPool`, HTTP upgrade handlers |
| `runner` | runner process, Docker and Compose calls, log capture |
| `gate` | the environment gate, the door of a service that sleeps, and their config types |
| `logs` | `Archive` keeps the output of containers in `core.BlobStore`; `Reader`; `Refused` counts refused outbound calls |
| `provider/azuredevops`, `registry` | `core.Provider`, `core.Registry` |
| `provider/fakehost` | a Git host in memory with the API of Azure DevOps, for `lab` and tests |
| `resolver` | composition of revisions, images, schema comparison |
| `intake` | polling, tags, comments, suggestions, reports |
| `control` | `Service` implements `core.Operations`; rights, limits, plans |
| `reconciler` | loop, steps, placement, teardown; `learn` turns measured memory into reservations |
| `verdict` | reads JUnit reports and judges their cases next to those of main; pure but for `Fetch` |
| `verifier` | runs the jobs with `verify` after each deployment and keeps one `core.Verdict` for each environment |
| `api`, `client` | HTTP handlers; `client.Client` implements `core.Operations` |
| `mcp` | MCP server over any `core.Operations` |
| `auth` | `Service` implements `core.Authenticator`: admin link, passwords, OIDC, shared service, people, sessions, tokens |
| `selfupdate`, `build` | the runner's downloaded program and its way back; version and checksum of the running program |
| `proxy` | edge proxy |
| `urls` | the public addresses of an installation, and a transport that reaches `.localhost` names |
| `atomicfile` | `Write` replaces a file in one step |
| `cli` | every command except the bodies of `serve`, `runner`, `gate`, `local` and `mcp --local` |
| `web` | embedded dashboard, source in `/web` |
| `hygiene`, `observe`, `platform` | lifetimes, sweep, baseline; health, metrics, alerts; shared servers |
| `lab`, `/examples` | stand-ins for Git host, pipelines and registry; example repositories |
| `serve`, `cmd/bento` | wiring of the control process and the runner |
| `local`, `provider/checkout` | local mode |
| `sim`, `e2e`, `lab/labtest` | simulation; end-to-end tests on real Docker, and what they share with those of local mode |

## Constructors other packages rely on

```go
// catalog
func LoadCentral(path string) (core.Catalog, error)
func MarshalCentral(core.Catalog) ([]byte, error)                           // round-trips through LoadCentral
func Validate(components map[string]core.Descriptor, cat core.Catalog, registry, baseDomain string) []*core.Error
func ParseEnvSchema(raw []byte) ([]core.SchemaVar, error)
type Loader struct{ Provider core.Provider; Store core.Store; Central func() core.Catalog }
// Load returns every component the repository describes at commit: the branch's folder, else
// main's folder, else the central entries of that repository. Cached by commit.
func (l *Loader) Load(ctx context.Context, repo core.RepoName, at, main core.Commit) (map[string]core.Descriptor, error)

// render
func Render(in Input) (Output, error)                                        // the fields are documented in render.go
func Platform(cfg *config.Config, cat core.Catalog, digests map[string]core.Digest, admin map[string]string, secrets func(name, component string) (string, error)) (core.Project, core.Values, error)

// store, secret, blob
func store.Open(path string) (*store.Store, error)
func secret.LoadKeys(path string, create bool) ([][]byte, error) // the first key writes, all of them read
func secret.New(s core.Store, key []byte, rand io.Reader, earlier ...[]byte) *secret.Source
func secret.Reseal(ctx, rows secret.Rows, keys [][]byte, rand io.Reader) (int, error) // bento secret rotate-key
func secret.NewRedactor(values []string) *secret.Redactor    // (r) Redact(string) string; ignores values shorter than 8
func blob.NewDir(dir string) core.BlobStore
func blob.NewS3(config.Blob) (core.BlobStore, error)
type blob.Snapshotter struct{ Store core.Store; Blobs core.BlobStore; Dir string }  // Run(ctx) every 5 min and at shutdown; Now(ctx); Last() time.Time
func blob.Restore(ctx context.Context, b core.BlobStore, dbPath string, prepare func(path string) error) (restored bool, at time.Time, err error)  // err when the bucket cannot be read

// driver
func driver.NewFactory(n core.Naming) core.DriverFactory

// pool, runner, gate
func pool.New(st core.Store, ev core.RunnerEvents, version string, tokens func(ctx context.Context, token string) (core.Identity, error)) *pool.Pool
func (p *Pool) Handler() http.Handler            // serves /runner/v1/*
func (p *Pool) Serve(ctx context.Context, host core.HostID, kind string, conn net.Conn) error  // for in-memory transports
func runner.Run(ctx context.Context, opts runner.Options) error
func gate.Run(ctx context.Context, cfg gate.Config) error

// provider, registry, resolver, intake
func azuredevops.New(cfg config.Git, token func() (string, error)) (*azuredevops.Provider, error)
func registry.New(cfg config.Registry, token func() (string, error)) *registry.Client
func resolver.New(d resolver.Deps) *resolver.Resolver   // Deps{Provider, Registry, Store, Loader, Central func() core.Catalog, Config *config.Config}
func (r *Resolver) Compose(ctx context.Context, e core.Environment, cause core.Cause) (core.Revision, error) // no Number; pure over layers + git at pinned commits
func (r *Resolver) Images(ctx context.Context, rev core.Revision) (digests map[string]core.Digest, waiting []string, err error)
func (r *Resolver) CheckSchema(ctx context.Context, e core.Environment, rev core.Revision) (migrations []core.FileHash, err error) // override_behind_baseline, data_reset_required
func (r *Resolver) NewestMain(ctx context.Context) (core.Baseline, error)
func (r *Resolver) Behind(ctx context.Context, rev core.Revision) (map[string]int, error)
func intake.New(d intake.Deps) *intake.Intake           // Deps{Provider, Store, Resolver, Control intake.Control, Config, Central, Identity func(core.GitUser) (core.Identity, bool)}; Run(ctx); Poke(repo); PollOnce(ctx) error; Open() the open pull requests as last read, by repository, and which repositories fail

// control, reconciler
func control.New(d control.Deps) *control.Service
func (s *Service) Intake() intake.Control               // system-side intents, below
func reconciler.New(d reconciler.Deps) *reconciler.Manager // Run(ctx); Notify(id core.EnvID); implements parts of core.RunnerEvents

// verdict, verifier
func verdict.Read(run core.JobRun, name string, report []byte) verdict.Report    // JUnit or not, bounded; never fails
func verdict.Files(name string, report []byte) []string                          // the files in it, bounded
func verdict.File(name string, report []byte, want string) ([]byte, bool)        // one of them
func verdict.Judge(job string, main *core.MainJob, runs ...verdict.Report) core.TestJob // main is nil without results of main
func verdict.Tests(run core.JobRun, report verdict.Report, main *core.MainJob, other *verdict.Report, pair []core.JobRun) core.JobTests // case by case, for the page of a run; bounded
func verdict.View(e core.Environment, rev core.Revision, rec *core.Verdict) *core.Verdict // what the status shows
func verifier.New(d verifier.Deps) *verifier.Verifier                          // Deps{Store, Blobs, Reconciler, Log}; Run(ctx); Pass(ctx); Stored(ctx, id); Retest(ctx, id, by)
```

`intake.Control`, the intents of the system, is declared by `intake` and implemented by `control`.

## Resolution decisions

- A revision is composed when an intent changes the layers: commits come from the layers, descriptors from the Git host (cached by commit). If the Git host cannot be read, the change is refused with `git_unavailable` and nothing is stored. Intake retries on its next poll.
- Image digests are resolved in the resolve step, not stored in the revision. They are cached in the image index.
- Precedence per component: explicit override, then pull request member, then baseline. A repository's pull request covers every component the repository describes at that commit.
- A component's newest `main` commit is the newest commit seen on the default branch that has an image. Intake records the head of main on each poll and checks remembered heads newest to oldest.
- Migration comparison uses path plus hash. `applied - new` not empty means `data_reset_required`. `baseline - new` not empty means `override_behind_baseline`. The first is checked first only when an update of an environment with data; the baseline rule applies to overridden migrators only.
- A blocked update keeps the running containers. State goes back to `ready` (if the previous revision is healthy) with `Problem` set for `data_reset_required` and `override_behind_baseline`; other failures set `failed`.

## Rendering

- One Compose project per environment, named `Naming.Project(name, id)`. File header `name:`. Jobs carry `profiles: [job]` and run with `docker compose run`.
- Networks: `inside` (`internal: true`, driver option `com.docker.network.bridge.gateway_mode_ipv4: isolated`) for everything, `outside` (plain bridge) for the gate only.
- Every environment variable of every service is written as `NAME: ${BENTO_<service>__NAME}` using `core.ComposeVar`; its value is in `Output.Values`. Static, non-sensitive values go the same way, so there is one path.
- Labels on every container: `bento.prefix`, `bento.env` (ID), `bento.name`, `bento.component`, `bento.commit`, and `bento.host`, which the runner adds. A runner only reports, stops or removes containers and networks with its own `bento.host`, so several runners can share one daemon. No revision label, because it would recreate every container on each revision.
- Hardening on every container, jobs included: `cap_drop: [ALL]`, `security_opt: [no-new-privileges:true]`, `read_only: true`, tmpfs `/tmp` plus each writable path (`mode=1777`), `mem_limit`, `mem_reservation`, `cpus`, `pids_limit`, json-file logging with `max-size: 10m, max-file: 3`, `oom_score_adj: 500`, `restart: unless-stopped` for services, `init: true`. No `ports` except the gate's `127.0.0.1::19000`. Permitted capabilities: CHOWN, SETUID, SETGID, DAC_OVERRIDE, FOWNER, NET_BIND_SERVICE, KILL.
- Images are always `image@digest`. The registry prefix must match `registry.url`. Exceptions: the gate image, and dependency images in dedicated mode.
- Job containers get a named volume at `/bento/report`; the runner copies it out after the run and deletes it.
- `nginx: <path>` components run `config.Nginx` with the config content in `BENTO_NGINX_CONF`. The command copies `/etc/nginx` to a tmpfs, writes the config there and execs nginx. A file without an `http {` block is wrapped in one. `Precheck` runs `nginx -t` the same way; `ReloadAfter` lists the services it needs. The image listens on 8080 unless the config says otherwise.
- Proxy variables on every service: `HTTP_PROXY`, `HTTPS_PROXY` (both cases) set to `http://gate:3128`, `NO_PROXY` lists every service, dependency and shared service name plus `localhost,127.0.0.1`.
- Template values: `{{ <dependency>.url }}`, `{{ <dependency>.<db>.url }}` and every other key of `Driver.Outputs`; `{{ shared.<name>.url }}`; `{{ expose.<name>.url }}`; `{{ services.<name>.host }}`; `{{ secret.<NAME> }}`; `{{ generated.<NAME> }}`, `{{ generated.<NAME>.base64 }}`; `{{ env.name }}`, `{{ env.id }}`, `{{ env.base_domain }}`; `{{ bootstrap.username }}`, `{{ bootstrap.password }}`; `{{ seed }}`. An unknown key is `catalog_invalid` naming the component and key.
- Dedicated dependencies are services in the project named after the dependency, with a named volume. Dedicated shared services are ordinary services under their fixed name.
- Environment size is the sum of service reservations and the gate, plus the largest job. Dedicated servers count with their memory. `Input.Learned` replaces a default reservation in that sum only: `mem_reservation` keeps the config value, because a changed definition would recreate the container.

- A service with `sleep` becomes two services of the project. `core.Sleeper(name)` is the real one, with the label `bento.component=<name>`. The door takes over the name `<name>` and has the label `<name>-door`, so a gateway that resolves names once, like nginx, keeps working. `ProjectEntry.Door` joins the two. `Input.CanSleep` is false for a host whose runner does not know doors, and for local mode: then the service is rendered as if `sleep` was not there.
- `render.DoorLimit` is what one door counts with. `Output.Sleepers` holds the part of the reservation that each service gives back while it sleeps.

- Networks get explicit subnets. The runner keeps one free /26 of `config.NetworkPool` per project network and passes it in a second Compose file, so neither Docker's default pools nor a daemon restart is needed.

### Shared servers

The platform project has two networks.

| Network | Who is on it | Way out |
| --- | --- | --- |
| `platform` | managed shared services | yes, like any Docker network |
| `servers` | managed database servers and managed shared services | none: `com.docker.network.bridge.enable_ip_masquerade: "false"` |

- The rule: a database server is on `servers` only. A tenant's statement can make some servers open a connection (ClickHouse table functions, engines and dictionaries), and a server runs outside every gate. Without masquerading no answer comes back. `dns: ["127.0.0.1"]` leaves a server only the container names, which Docker answers itself. The published ports work as before, so gates and drivers notice nothing.
- A shared service joins both, because Bento cannot see which of them use a database: their connection details come as a secret. Docker takes the default route from the first network by name, so `servers` must sort after `platform`.
- The limits: this stops connections, not single packets. A server can still send a packet that needs no answer to the local network, and on Linux it reaches the host itself through the bridge address, so services on the host need their own firewall or sign-in. Shared services keep their way out. External servers are the operator's.
- The drivers close the same door in the server. ClickHouse tenants get no `SOURCES` and no `CREATE DICTIONARY`, and only table engines that stay on the server. Engine grants count only when `access_control_improvements.table_engines_require_grant` is on. Bento starts its managed server with it; whoever runs an external one has to set it. Every creation replaces the rights of the login, so a right that an operator granted to it by hand goes. Needs a version newer than ClickHouse 24.3.
- PostgreSQL: statements of the admin run with `search_path = pg_catalog, pg_temp`, sent as a startup parameter, because a tenant can put functions into `public` of its own database and set defaults for it.
- A new PostgreSQL database belongs to the admin until it is finished: created with `ALLOW_CONNECTIONS false`, rights of `PUBLIC` revoked, extensions installed, and only then given to its tenant. An interrupted creation is recognised by the owner and continues. Extensions are installed in that window only. When the catalog adds one later, an existing database is refused with `data_reset_required`; a data reset installs it.
- A managed PostgreSQL has 1000 connections, 10 of them for the admin, and a role gets 50. `command` in the catalog can change the first two. An external server needs about 50 connections for each environment that runs at the same time.
- The admin sends a SCRAM verifier instead of a password, so `log_statement` shows none.

## Gate

`gate.Config` is JSON in the environment variable `BENTO_GATE_CONFIG`. It is not secret, except for `tunnel_key`. `internal/gate/config.go` documents the fields. A runner stream may reach exposes, health ports and dedicated dependencies. The names of the shared servers and shared services are network aliases of the gate, set in Compose.

- Ingress listens on 19000. A stream starts with one line `CONNECT <service> <port>\n`, the gate answers `OK\n` or `ERR <message>\n`, then bytes are copied both ways with half-close.
- The HTTP proxy listens on 3128: `CONNECT` and absolute-form requests. A refused call is logged to stdout as one JSON line `{"bento":"refused","host":"...","port":443}`; the runner's log capture makes them visible and the control service counts them, until the destination is allowed.
- Two TCP forwards may not share a port in one environment; the renderer reports `catalog_invalid`. Shared HTTP services may share a port.
- On a host without the shared servers, which is any runner that did not join with `--platform`, the gate has no way to them and the runner lends its own. The runner keeps four connections parked at the ingress port of each gate: `TUNNEL <key>\n`, answered with `OK\n`. When a service connects to a shared server, the gate takes one and writes `DIAL <name> <port>\n`; the runner opens `dial_shared` to the control service, answers `OK\n` or `ERR <message>\n`, and parks another. The key is a generated secret of the environment, because its services reach the same port. The renderer sets this up when `shared_servers.address` is the default; an address of its own there, and external servers, are reached directly.
- Outbound names are resolved by the gate; it dials the address it checked, so a second lookup cannot change it. Loopback, link-local, private, CGNAT and unique-local addresses are refused unless allowed.

## Sleeping services

`gate/door.go` and `runner/sleep.go` each hold one half of a state machine. The door alone lets callers in, the runner alone starts and stops the container.

| Door | Callers | Goes on when |
| --- | --- | --- |
| `waking` | wait | the run that the runner named passes its health check: `awake` |
| `awake` | pass | nobody was inside for `after`, and the runner asks for the run back: `closing` |
| `closing` | wait | the runner names no run: `asleep`, or `waking` when somebody waits. It names a run again: `waking` |
| `asleep` | none | a caller arrives: `waking` |

- A run is one start of a container: its ID and start time. The runner posts `gate.Tell{Run, Close}` to port 19001 of the door through the ingress of the gate, and the door answers with a `Wish`: nothing, `wake`, `sleep` or `closed`. The question stays open for up to 20 s. Both say what is, not what changed, so either may restart at any point.
- The runner's half is one mark for each service in `project.json`: the run that it ended, stored before `docker stop`. A container that is down with a mark sleeps, one that is down without a mark has crashed. After a restart of the runner a marked run that still runs is stopped, because its door is closed. If the mark cannot be stored, the door opens again.
- `keepers.sync` gives every service one goroutine, and another one when a fact it relies on changed. Only `act` changes a container. It holds the lock of the service, which `Apply` and `Stop` take as well, and looks at Docker again first.
- The runner folds door and service into one `core.ContainerState` with the name of the component. Reconciler, repair, sweep and log capture know nothing of doors. While the service sleeps its state is `core.Asleep` and healthy. A missing door is a missing component, which a repair puts back.
- The door opens one connection for each request, with `http.ClientConn`. A pool would hold connections to a container that is gone, and `http.Transport` sends some requests again by itself.
- `HostInfo.Sleeps` says that a runner knows all this.

## Runner protocol

- The runner dials `wss://<control>/runner/v1/connect?kind=control` and a second connection with `kind=data`, `Authorization: Bearer <host token>` and `X-Bento-Version`. Over each WebSocket runs yamux; the control process is the yamux client on both, the runner the server, and either side opens streams.
- Every call is one yamux stream: a 4-byte big-endian length and a JSON frame `{"method": "...", "body": {...}}`, then a reply frame `{"body": {...}}` or `{"error": {core.Error}}`. `open_stream` answers and then turns into a raw byte pipe. Large replies stay within 8 MiB.
- Control to runner on the control connection: `apply`, `run_job`, `cancel_job`, `stop`, `remove`, `projects`, `fetch`, `prepare`, `remove_volume`, `update`. On the data connection: `logs`, `open_stream`, `read_volume`, `write_volume`.
- A volume travels as a tar stream after the frames, in pieces with a length, so that a connection that breaks is not taken for the end. A runner that does not know a method answers so, and `core.Unsupported` tells; moves with data and dedicated copies then fail with the advice to update the runner.
- `fetch` with `keep` replaces the list in `keep-images.json` in the runner's data directory, which pruning reads. A pull belongs to the runner, not to the call: it goes on when the caller is gone, and the next one who needs the image finds it or joins the pull.
- `update` names a version and a checksum. The runner downloads that program from `GET /runner/v1/program`.
- Runner to control on the control connection: `hello`, `heartbeat` (every 10 s), `state` (on change, at most once a second, and every 30 s). On the data connection: `log_chunk`.
- A runner without the shared servers keeps a third connection with `kind=tunnel`. On it the runner opens `dial_shared` streams with an environment, a name and a port. The control service connects only when that environment is placed on that host, its present or started revision uses that managed server or shared service, and the port is one of its ports. The address comes from the config, never from the runner. Raw streams have a limit of their own, 4096 for each connection.
- If the control connection drops during `apply` or `run_job`, the runner finishes the work. The repeated call finds it done. Job results are kept on disk for 24 hours by run ID.
- `cancel_job` names a run. The runner stores the result `cancelled` for it before it removes the container, so a call for the same run that arrives late does not start it again. A runner of the version before does not know the method; the job then runs to its end, and nobody waits for it.
- `bento runner join <server>` exchanges a one-time token at `POST /runner/v1/join` for a host token. The answer also has what the host shares with the server: its name, its role, `prefix`, `network_pool`, `sandbox_runtime` and the registry with a login. The flags of `runner join` replace single values.
- The registry login is the one under `registry.runners` in the server's config, else the server's own. It is sent only over TLS, or when the request comes from the same machine and asks for a loopback name. Otherwise the join is refused before the token is spent, unless the host brings its own login with `--registry-token-file`. The runner keeps it in `registry-token` in its data directory, readable by its user only. A new login reaches a host when it joins again.
- `POST /runner/v1/renew` with the host token returns a new one. Both work until the runner uses the new one for anything, which deletes the older ones of that host; the runner does so at once with `{"stored": true}`. The runner renews when its token file is a day old. A host token lasts 90 days (`core.HostTokenLife`). One from before host tokens ended gets 90 days from the upgrade (migration `0006`). Revoking a host token, or removing the host, ends every token of that host and closes its connections; a connection that was being opened is refused at `hello`.
- Whether a host may run the shared servers is decided by its join token (`bento token create runner <name> --platform`) and stored with the host token. The host takes the role from the answer; `bento runner join --platform` only refuses a token without it. A `hello` or heartbeat that claims another role is refused.
- Every container gets all `bento.*` labels the runner reads from the renderer, empty when unused, because an image can bring labels of its own. Empty means absent.
- What a program printed travels in `core.Error.Output`, apart from the message. Branch code controls it. It is redacted, `Error()` leaves it out, and every surface marks it as printed by a program: MCP puts it into a frame that says it is data, the CLI and the dashboard set it apart. MCP frames the messages of `catalog_invalid` and `sandbox_violation` as well, because they quote files of a branch.
- `core.Value.Pieces` are parts of a value that are secret by themselves, such as the password in a URL. The redactor removes them like the value; pieces shorter than 8 characters are ignored.
- Version rule: same major.minor, or the minor before. `dev` accepts anything.

## HTTP API

Base path `/api/v1` on the control hostname. JSON with the types of `core/ops.go`. Errors: status from `Reason.Info().HTTP` and body `{"error": {"reason","message","component","missing","output","hint","next_actions"}}`. Authentication: `Authorization: Bearer <token>` or the session cookie; cookie requests that change something need `X-Bento-CSRF: 1`.

| Method and path | Operation |
| --- | --- |
| `GET /me` | `{identity, quota, password, version}` |
| `GET, POST /environments` | List, Create |
| `GET, PATCH, DELETE /environments/{env}` | Describe, Update, Destroy (`?confirm=true&dry_run=true`) |
| `POST /environments/{env}/wait` | Wait |
| `GET /environments/{env}/events`, `GET /events` | Server-sent events, `Last-Event-ID` or `?after=` |
| `GET /audit` | Timeline (`env, actor, type, before, limit`) |
| `GET /environments/{env}/revisions` | Revisions |
| `GET /environments/{env}/logs` | Logs (`component, instance, revision, since, until, tail`) |
| `GET /environments/{env}/logs/instances` | LogInstances (`component`) |
| `GET, POST /environments/{env}/jobs`, `GET .../jobs/{id}`, `GET .../jobs/{id}/report` | JobRuns, RunJob, JobRun, JobReport |
| `GET /environments/{env}/jobs/{id}/tests` | JobTests. The JUnit report of the run case by case, compared with main and the other run of its verdict |
| `GET /environments/{env}/jobs/{id}/report/file?name=` | ReportFile. A picture inline, everything else as a download |
| `POST /environments/{env}/test` | Retest. Answers the new `Verdict`, which then follows in `tests` of the status |
| `POST /environments/{env}/redeploy, refresh, rollback, stop, start, reset-data, extend, join, leave` | the operation; bodies `RedeployRequest`, `{dry_run}`, `{revision, confirm, dry_run}`, `{dry_run}`, `{dry_run}`, `ResetRequest`, `{by, dry_run}`, `PRKey` and `{dry_run}` (join and leave) |
| `POST /environments/{env}/save-data` `{name, dry_run}`, `GET /saved-data`, `DELETE /saved-data/{name}` | SaveData, SavedData, DeleteSavedData. `POST /environments` takes `data`, a name |
| `POST /environments/{env}/move` `{host, dry_run}` | Move. Without `host`, Bento chooses. People only |
| `POST /environments/{env}/comments` `{repo, number, text, expose, path, element, width, height, screenshot}` | CommentOnPreview. `screenshot` is a PNG or JPEG in base64, at most 700 KB. Answers `{url, screenshot_problem}` |
| `GET /pull-requests` | PullRequests: what the intake read last, joined with the store. `POST /environments` takes `pull_requests: [PRKey]` |
| `GET /catalog`, `GET /capacity`, `GET /schema` | Catalog, Capacity, JSON schema of requests and descriptors |
| `POST /hosts/{host}/drain` `{drain}`, `DELETE /hosts/{host}` | DrainHost, RemoveHost |
| `GET /system`, `POST /hosts/{host}/update`, `POST /snapshot` | System, UpdateHost, Snapshot |
| `GET, POST /users`, `PATCH, DELETE /users/{id}`, `POST /users/{id}/link, sign-out`, `PUT /access` `{invited_only}` | Users, InviteUser, ChangeUser, RemoveUser, UserLink, SignOutUser, SetAccess |
| `GET /secrets`, `PUT, DELETE /secrets/{name}` | Secrets; a `PUT` without `value` changes the grants only |
| `GET, POST /tokens`, `DELETE /tokens/{id}` | Tokens |
| `GET, POST /egress` | RefusedEgress, AllowEgress |
| `POST /sweep/confirm`, `POST /baseline/verify` | ConfirmSweep, VerifyBaseline |
| `POST /images` `{repository, commit, branch, succeeded}` | pipeline hint, pipeline token of that repository only |
| `POST /webhooks/git` | triggers a poll, carries no trusted data. With `git.webhook_secret_file` the secret has to come as the password of basic authentication or in `X-Bento-Webhook-Secret` |

Outside the base path: `/healthz`, `/readyz`, `/metrics`, `/mcp`, `/auth/*`, `/runner/v1/*`, everything else is the dashboard. `/metrics` needs an administrator's token. For a scraper without one, `metrics_listen` in the config opens a second address that serves `/metrics` only, without sign-in; bind it to a private interface.

## Edge proxy

- Environments are sibling sites under one domain, so `SameSite` does not keep the page of one from sending requests to another with the visitor's cookies. A request that can change something, or that opens a WebSocket, needs an `Origin` of the same environment. Without `Origin`, `Sec-Fetch-Site` must be missing, `same-origin` or `none`. A bearer token replaces the check, because a page cannot send one to another site unasked. An environment therefore cannot accept a form or a WebSocket from a page of another site.
- An environment that Bento stopped because nobody used it is `Asleep`. The next visit starts it: a top-level navigation, no prefetch, frame, script or program, by somebody signed in to Bento who may start it. Others are sent through the sign-in once a minute at most. One that a person stopped keeps the button.
- While an environment starts from nothing, visitors get a page with the box of the logo, which fills with up to five pieces as the services become healthy (`internal/auth/progress.go`). It asks `/.bento/status` every second, closes into the logo when the environment is ready, and loads the address again. Names of services are for signed-in people only. Its script is allowed by its hash. Programs reach the services as soon as they answer.
- The bar for reviewers is `internal/proxy/bar.go` and `bar.js`. `wantsBar` decides by the request, `addBar` by the answer: the script tag is appended after the last byte, so streaming stays, `Content-Length` grows, a strong `ETag` becomes weak, and `Accept-Encoding` is removed from the request of the page alone. `/.bento/bar` tells the script what it shows. The script opens `/comment` on the control hostname, whose `Cross-Origin-Opener-Policy` cuts the page off from that window. `preview_bar: false` switches it off.
- The start button of a stopped environment accepts only a session or token of Bento itself. Every environment sees what its visitors send to the shared authentication service, and could use that on another environment.
- Only WebSockets become tunnels. The proxy drops every other `Upgrade` header, and a service that answers 101 anyway gives a 502.

## Shared authentication service

With `auth.kind: shared`, people sign in at the platform's own authentication service, the catalog entry that `auth.service` names. Other values of `auth.kind` need none of this, and neither do environments that call the service themselves. The admin link works without the service, so a broken service locks nobody out of Bento.

Branch code sees the session cookies and test tokens of everybody who opens its environment. So a credential of an environment never opens Bento, and the two hostnames use two different calls. The catalog entry names their paths:

```yaml
shared:
  port: 8080
  sign_in: https://login.example.com/sign-in   # where browsers sign in
  authorize: /check
  redeem: /redeem
```

`bento serve` reports a missing field when it loads the catalog, `bento doctor` as a failed check, and `bento lint` warns when `redeem` is missing next to `sign_in`.

**Who sends a request to an environment: `GET <service><authorize>`.** Bento passes on the headers of the original request, cookies and `Authorization` included, without Bento's own credentials, and adds `X-Original-Method`, `X-Original-Url`, `X-Forwarded-Host`, `X-Forwarded-Proto` and `X-Bento-Environment` (the environment's name). A positive answer is reused for 30 seconds.

**Who signs in to Bento: `POST <service><redeem>`.**

1. Bento sends the browser to `<sign_in>?return_to=<address>`. The address is on Bento's control hostname and has a `state` that only this browser's sign-in knows, for example `https://bento.example.com/auth/shared/callback?state=k3J…`.
2. The service signs the person in and sends the browser to that address with `ticket=<ticket>` added to the query. It must check that `return_to` is on a hostname it serves.
3. Bento exchanges the ticket. The request carries no cookie and no token of the browser:

   ```http
   POST /redeem
   Content-Type: application/json

   {"ticket": "…", "return_to": "https://bento.example.com/auth/shared/callback?state=k3J…"}
   ```

What the service has to guarantee for a ticket:

- It works once. A second call with it is refused, also when both calls come at the same moment.
- It expires after about a minute.
- It is bound to the complete `return_to` it was issued for, `state` included. The service compares the string as it is.
- Nothing else is accepted in its place: no test token, no session of an environment, no token the service gives to applications.
- The sign-in page recognises a returning person by a session of its own hostname only. It never accepts the session cookie of an environment.

Both calls have the same answers:

| Status | Meaning |
| --- | --- |
| 200 | The person, as JSON `{"email": "ada@example.com", "name": "Ada", "roles": ["developer"]}` or as `X-Auth-Request-Email`, `X-Auth-Request-Preferred-Username` and `X-Auth-Request-Groups` (separated by commas). The e-mail address is required |
| 401, 403 or a redirect | Nobody. For `redeem`: the ticket is unknown, used, expired or issued for another address |
| anything else | The service is down |

**What environments can reach.** The gate forwards every path of a shared service except `env_hook` and `redeem`, which only the control service may call: `gate.Shared.Refuse`, with everything below them. The gate sets `X-Bento-Environment` itself on every request and drops what the caller sent. It passes `X-Forwarded-Host` and `X-Forwarded-Proto` on as the caller sent them, because the service needs them for the way back after a sign-in. They are no proof of who calls. `X-Forwarded-For` is dropped.

That holds only on the way over `needs.shared`. A descriptor in a repository may therefore not list an egress host, also not by a wildcard, that covers the `url` or `sign_in` host of a shared service or the address of the shared servers. An admin can still allow such a host, in the central catalog or with `bento egress allow`. The check compares names: another name for the same address passes, and so does everybody who reaches the service without a gate, such as local mode. A service that can be reached from outside the platform network therefore has to protect `env_hook` and `test_token` itself, for example by accepting them on an internal address only or behind a secret in its ingress. `X-Bento-Environment` is no proof there. `redeem` protects itself, because it takes nothing but a ticket.

`test_token` stays open, because test jobs fetch their token there. So the code of a branch can always get the test token of its own environment. The service has to issue it for the environment named in `X-Bento-Environment` and accept it for that environment only. For local mode Bento asks under the name `~local`, which no environment can have. Only a signed-in person gets such a token, and the service has to accept it under every name, because it does not know the environments on people's machines.

`examples/shop/auth` is an implementation with tests.

## Local mode

`bento local` runs an environment on a developer's machine. It is the same control service, reconciler, renderer, runner and proxy in one background process, with other implementations behind four seams. No core package asks "am I local". Every environment has a `serve.System` and a runner of its own in that process, because each one keeps the catalog, limits and versions it was started with.

| Seam | On the server | In local mode |
| --- | --- | --- |
| `core.Provider` | Azure DevOps | `provider/checkout`: working copies on disk. A working copy with changes gets a pseudo commit, the hash of its content. Every other repository answers from the bundle |
| `core.Registry` | registry client | `local.Images`: the IDs of the images that `up` built from the checkouts, and the digests in the bundle. It asks nobody; Docker pulls with the person's login |
| `core.Store`, `BlobStore`, `SecretSource` | data directory | the same implementations below the person's config directory; named secrets come from `bento local secret set <name> <component>...`, and only the named components get them |
| runner transport | WebSocket | `net.Pipe` with the same protocol |

- **Bundle.** `GET /api/v1/local/bundle?from=<env>` returns the central catalog, the effective limits, the verified baseline with descriptors and digests (or the revision of `from`), the registry and nginx image, and the address of each shared service. `POST /api/v1/local/test-token` returns a token for the test identity, issued for `~local`. Without a server, `--catalog <file>` takes its place and the newest main images are used. The bundle is kept with the environment until `--refresh`, or until `--from`, `--server` or `--catalog` names another source. The certificate authorities of the shared services are kept with it; a service that does not answer is named, and the next `up` asks it again. It holds a snapshot of every repository: the descriptors, the files they name, and the hashes of the migrations. The registry, limits and nginx image for `--catalog` come from a `bento.yaml` next to the file; without one, the registry is what the images have in common. The other repositories are found next to the checkout's `origin`.
- **Renderer.** `render.Input.Local` renders without the gate: the project network is a normal bridge, there are no proxy variables, every dependency is dedicated, and exposed ports, health ports and server ports are published on random loopback ports. Hardening stays the same. The runner opens a stream to a published port when a project has no gate.
- **Up.** The command does everything that needs the person: it asks the server, reads the working copies, asks for missing secrets, and runs `docker build`. Then it hands a finished description to the background process, which calls `control.Service.Arrange`. A component whose image and description did not change keeps its commit, so nothing about it is replaced.
- **Selection.** `up api` starts the component, the services and dependencies it needs (transitively), the job stages those dependencies need, and the shared services by address.
- **Stand-in container.** One nginx container carries the names of left-out services and of shared services. For a left-out service it answers 503 with a text and JSON naming the service and the command that starts it. For a shared service it forwards to the real address and sets `X-Bento-Environment`. It uses the nginx image the gateway needs anyway, so a Mac needs no Linux build of Bento. For the reconciler it takes the place of the gate (`reconciler.Deps.GateService`).
- **Addresses.** `http://<expose>-<env>.localhost:<port>`, one loopback port for all local environments, no sign-in at the edge. The port serves environments only, never the API. While another program has the port, a different one is used until the next start, with a warning. `config.yaml` in the `local` folder of the config directory can set `port`, `prefix` and `network_pool`.
- **Process.** `up` starts `bento local daemon` when none runs, talks to it over a Unix socket in the config directory (or in a private folder below `/tmp`, when that path is too long for a socket) with the ordinary HTTP API, and the daemon ends when the last environment is removed. A crash leaves the containers running; the next command starts the daemon again on the same store. `up`, `rm` and the clean-up of old images hold one lock per environment. A runner that ends, because Docker does not answer, starts again by itself. All local environments are on one Docker; `up` refuses another one, and replaces a daemon that was started with other Docker settings. `rm` works without a readable description, from the store of the environment. It removes the images whose IDs `up` wrote down and the tags below `bento-local/<env>/`, and no image that has another name.
- **Agents.** `bento mcp --local` serves the tools that make sense on one machine: list_components, list_environments, start_environment, get_environment, read_logs, run_job, redeploy, reset_data, destroy_environment.

## Reconciler

One goroutine per environment. It loads the environment, plans, runs steps, and writes what each step made true to `Applied` before the next step. It holds one of four slots only while it works; it gives the slot back while it waits for an image, capacity or an answer.

Order of a run with goal `running`: resolve, place, provision, render, start gate and dedicated servers (`Apply` with `Services`), create tenants on dedicated servers, migrate, bootstrap, start, seed, expose, report. Shared servers are provisioned before the gate starts, because the drivers reach them directly. The gate must run before migrate because jobs reach the databases through it.

- `run.fetch` runs beside the steps from the moment the host is known. It asks for `plan.Plan.Images`, in the order of the steps, and ends with the run. Its errors are only logged. A runner of the version before does not know `fetch`, and its steps pull as they did.
- `hygiene.KeepImages` looks every minute whether a host has to be told which images of main to keep. The list is what the planner says about an environment that is created now. It is sent again when it changed or when the runner started again (`HostInfo.StartedAt`), and ten minutes after a failure.
- A reset runs when `Applied.DataEpoch < ResetWanted`: stop the project, `RotateGenerated`, `Driver.Reset`, clear `Applied.Migrations` and `JobDigests`, raise `DataEpoch`, continue with migrate.
- Saved data is a `core.SavedData` with an `EnvID` of its own, so its databases carry names of this installation, and `List` and `Remove` of every driver work as for an environment. The sweep counts its ID as alive. `Environment.Data` names what a reset loads; a new environment starts with `ResetWanted = 1`. `Driver.Reset` is then `Copier.Copy`, and `Applied.Migrations` is what the copy holds, so that the migrator and the schema check see it.
- Saving is `Environment.Saving`, with a record that is not `Ready` stored before it. The run stops the project, copies, stores the record as ready and clears `Saving`, in that order, so every step may run twice. A copy that fails is given up, except when the server is down.
- `Copier` is optional for a driver; `Engine.Copies` says which engines have it. PostgreSQL copies with `CREATE DATABASE ... TEMPLATE` and then gives the new objects to the new owner.
- `control.Service.naming` is held while saved data is chosen or deleted, so none is deleted between the check and the use. Deleting takes `Ready` away first; a deletion that fails leaves a record that can be deleted again.
- A job stage runs when its digest differs from `Applied.JobDigests`, with these exceptions: bootstrap and seed run only when absent from `JobDigests` (once per data epoch), a migrator with `rerun: always` runs for each new revision, and a redeploy that names a job runs it again.
- `Manager.RunTest` starts a job that nobody asked for. Its `JobRun` is `Automatic`, and so is its `jobHold`: `beginChange` cancels such a run and goes on without waiting for its host, `JobRunning` does not count it, and it leaves `LastUsed` alone. The proxy takes out the requests that were sent while such a run was open (`Proxy.lastUse`), because a browser test calls the public address like a visitor. The run ends as `cancelled`, which is no result. `Attempt` in the run ties it to one verdict.
- `verifier.Pass` looks at every environment every five seconds. What runs next follows from the revision, the automatic runs with the same `Revision` and `Attempt`, and the verdict in the KV record `verdict/<environment>`. So there is nothing to repair after a crash. The store deletes the record with the environment. Times of a run come from its host, so they decide nothing.
- `TestCase.Files` and `TestJob.Files` are names in the report of the run beside them, never paths. `internal/verdict/files.go` reads the tar, which a branch wrote: at most 1000 entries, no entry that claims more than the archive holds, and only names that stay below a directory and have no control characters. `api.sendUntrusted` answers with such a file: the type comes from the content, and `nosniff`, a policy with `sandbox` and `default-src 'none'`, and `attachment` keep the rest from running on the control hostname.
- `control.JobTests` reads the stored report again for each call and keeps nothing. `verdict.Pair` finds the runs of the same revision, attempt and job, by the same rule as `verifier`. `JobTests.Report` says why there are no cases: `pending`, `none`, `gone` or `unreadable`. `verdict.fit` bounds the answer to 6 MiB of names and 6 MiB of texts. Failed cases get their share first. A case that does not fit loses its texts (`shortened`), or is left out (`more_cases`).
- `MainTests` keeps the seconds of each case and which cases main skips. Records from older versions lack both, which reads as unknown. A verdict uses neither.
- `Summary.TestState` is filled by `List` only, for the mark in the dashboard's list. A `Status` has the whole verdict.
- `hygiene.testMain` runs the jobs with `verify` in `main` and gives `core.MainTests` to `Store.SaveVerifiedBaseline`, which stores them in one transaction with the baseline.
- `intake` posts the verdict as the status `tests`. `PRRecord.LastTests` is the hash of the last one, and `TestsPending` says that it has to be ended when the pull request closes. The verdict counts for a pull request only when the environment has its newest commit.
- A step that fails is retried with backoff 5 s doubling to 5 min, five attempts, then `failed` until a new revision or a redeploy. Failures that a retry cannot fix (`job_exit_nonzero`, `job_timeout`, `health_timeout`, `catalog_invalid`, `sandbox_violation`, `image_build_failed`, `image_timeout`, `secret_missing`, `ref_not_found`, schema reasons) are not retried. Outages (`no_capacity`, `no_host` when no connected host takes environments, `runner_unavailable`, `shared_server_down`, `git_unavailable`, `registry_unavailable`) are retried without a limit, because they end without a change to the environment.
- `Environment.RoleOf` alone decides who may change an environment. `Creator` gives rights to agents only; `People` is who hears about it and whom a confirmation names.
- Re-placement of a lost host rotates credentials on every shared server before the new placement is stored.
- A move is `Environment.MoveTo`, set by a person or the balancer (`balance.go`). `prefetch` calls `Runner.Prepare` on the target, `carry` stops the project and copies the volumes, then the placement is stored and the old project removed. `stay` undoes a move that failed and clears `MoveTo`; after that the balancer leaves the environment alone, and a drain tries again after an hour. `MoveTo` is a wish: a new intent ends the copy, and the next run decides again.
- The balancer looks every 30 s. `host.feel` decides whether a host is hot, at 90 %, and it stays hot until it is below 80 %. Its thresholds are constants, because nobody could say which numbers to choose.
- Learned reservations: `reconciler/memory.go` samples the newest reports once a minute into a `learn.Memory`, a histogram per component and day, and writes it to the KV record `memory-use` every five minutes. `Manager.Learned` decides whether it counts. An environment whose host has no room for a size that only grew by estimate keeps its reservation (`Manager.reserve`).
- `Environment.Sleepers` is stored with `Reserved`. `Manager.held` subtracts those that the newest report calls asleep. A placement compares with what is held at that moment. An environment that runs keeps its host when others woke up since (`stays`). `StateReported` wakes the queue when something fell asleep.
- A dedicated server's data is the volume `core.DataVolume(dep)`. `volume.go` streams it through gzip and `secret.Seal` to `volumes/<saved ID>/<dep>` in the bucket and back. `Applied.Names` holds whose names the databases on a loaded volume carry. `Credentials.CarryAdmin` copies the administrator's password with it.
- A volume is copied only after the server ended by itself. Its container has `KILL` for that, because `init` runs as root and the server does not, and `stop_grace_period` is a minute.
- `resetData` writes a note `plan.ResetKey` to the bucket before it touches data and deletes it when the environment is ready. `hygiene.MarkRestored` compares it with `Applied.DataEpoch` of the restored store and resets again where they differ. After loading a volume the note stays, because an older store has the wrong administrator for it.
- `DropSaved` writes a note `plan.DroppedKey` first. A store restored from before the deletion would list the copy as ready; `MarkRestored` reads the notes and marks it as deleted. The daily check removes a note when no snapshot is that old any more. `loadVolume` opens the copy before it removes the present volume.
- After a restore every environment is marked with stale fingerprints (`plan.AnyStale`). `worker.adrift` then waits until every host has reported or is lost, and `disown` removes copies on other hosts, or rotates the credentials when a host is out of sight.

## Deviations from the design

- Bento's managed shared servers speak plain TCP. External servers support TLS with a CA file. With `tls: true` and no `ports` an entry has the engine's TLS ports: 8443 and 9440 for ClickHouse, 5671 for RabbitMQ. Its dedicated containers always have the plain ones. On another machine they are reached through the tunnel of the runner, which runs inside its TLS connection.
- The runner assigns project subnets itself, so the installer does not have to enlarge Docker's address pools.
- Health checks run from the runner through the gate, so images need no HTTP client.
- Config values and secrets travel with the apply message instead of a separate message.
- An environment is never named after a work item. The design offers it as an option that is off by default; it waits until somebody wants it.
- The project of the shared servers is named `<prefix>-platform`. External servers are described in the catalog, not in the config.
- The control hostname defaults to `bento.<base_domain>`. Bento's cookies are bound to one host, so no environment receives them.
- Job reports are stored under `logs/<environment>/reports/`, beside the logs of the same environment, so one prefix is deleted with it.
- User-namespace remapping is recommended by `bento install` and `bento doctor`, but not required, because it hides the images and containers a host already has.
- `/healthz`, `/readyz` and metrics exist on the control service only. A runner listens on nothing; it reports through its connection and raises its own alert when the control service is away.
- Dependencies have the four engines of the drivers. Another engine needs a driver, not a Compose fragment in the catalog.
- Free disk is measured on runner hosts. External database servers are only checked for an answer.
- Bento takes the head of a pull request from the Git host's last trial merge, which Azure DevOps renews after each push. A push can so be seen one poll late.
