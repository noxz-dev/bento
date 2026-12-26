# <img src="docs/logo.svg" alt="Bento" height="48">

Bento runs feature environments. A pull request, a person or a coding agent asks for one; Bento starts the changed components from their branches, takes everything else from the newest verified main, and gives the result an address, databases of its own and a test login. When the pull request closes, all of it is removed.

It is one binary. `bento serve` is the control service with the API, the edge proxy and the dashboard. `bento runner` starts containers on a host. `bento gate` guards the network of each environment. The other commands are for people, pipelines and agents.

## Build

You need Go 1.27.5 or newer (an older Go 1.21+ downloads it by itself), Node with pnpm, and Docker for everything that starts containers.

```
make build          # bin/bento with the dashboard inside, and bin/bento-linux
bin/bento --help
```

On a Mac or Windows the gate still runs in a Linux container. The runner finds `bento-linux` beside `bento`; `BENTO_GATE_BINARY` names another place.

## Try it on one machine

Nothing here needs a Git host, a registry or a pipeline. The lab plays all three with the repositories of [examples/shop](examples/shop/README.md).

```
go run ./internal/lab/cmd/lab up
```

It writes a config for Bento and prints the next steps: start `bento serve`, register a runner, then play a developer with `lab feature gift-wrap --tag "[env]"`, `lab push`, `lab comment` and `lab merge`.

To try Bento with a platform of your own before it may use your Git host, `lab repos <folder>` serves the bare Git repositories in a folder the way Azure DevOps Server does. Push to them as usual.

`examples/features` holds one change that works and two that have to fail: a broken migration and a worker that crashes.

## Run an environment from your checkout

```
cd api
bento local up api      # builds this checkout, starts it with what it needs
bento local describe    # addresses and the test login; bento local status is the same
bento local rm
```

The versions of all other components come from the Bento server you are logged in to. Without a server, `--catalog <file>` takes the newest main images.

## Run pull requests together

Bento lists the open pull requests of every repository in the catalog. Choose the ones you want to try together, on the page Pull requests of the dashboard or from a terminal:

```
bento pr ls --free                    # those without an environment; --mine shows yours
bento pr up api#431 web#1003          # one environment that runs both; --name chooses its name
bento pr leave gift-cards web#1003    # takes one out again
```

The environment follows every push and ends after its last pull request is closed. It works beside `[env]` in the title and `/bento` comments, and agents have the same through MCP.

## Test every pull request

A job that has `verify` in its descriptor runs by itself after every deployment. Bento compares each test case of its JUnit report with `main` and posts the result as a second status, `tests`, on the pull requests.

```yaml
kind: job
stage: on-demand
verify:
  when: ready
  covers: [api, worker]   # optional: only when one of these comes from a branch
```

Only a case that fails twice and is not broken on `main` turns the status red. The comment on the pull request names it. Flaky cases and those already broken on `main` are listed and block nothing. `main` is tested at night with the check of the newest images, or now with `bento baseline verify`.

```
bento describe checkout-v2    # the verdict, with the failed cases
bento test checkout-v2        # runs the same tests again; /bento test on the pull request does so too
```

A job writes its report to `/bento/report`. An automatic run never holds up a push, and does not keep an unused environment awake.

The page of the environment shows each failed case with its message, screenshots, other files and log. **Report** beside a run opens all its cases, to search, filter and sort, with what `main` and the second run say about each one. Every case has a link that you can send to others. `bento job report checkout-v2 <run> --file <name> --output <path>` downloads one of them.

### Write tests that work here

- They have to pass twice in a row in the same environment. A failure makes the job run again, and nothing is reset in between. Create what a test needs under a random name, and do not expect an empty list.
- People and agents may use the environment at the same time. Look for your own order, not for the first one or for a total. Do not change settings that everybody shares.
- Keep the names of the cases stable. Bento finds a case on `main` by its class and name, so a date, a random ID or an address in the name makes it a new case each time, and a new case that fails blocks.
- Attach evidence. Write the file below `/bento/report`, beside the JUnit file, and print a mark with its path in `system-out` of the case:

  ```xml
  <testcase classname="Cart" name="keeps its items">
    <failure message="expected 2 items, got 0"/>
    <system-out>[[ATTACHMENT|cart/keeps-its-items.png]]</system-out>
  </testcase>
  ```

  Playwright's JUnit reporter prints these marks by itself. Set `outputDir` to a folder below `/bento/report` and `screenshot` to `only-on-failure`. PNG, JPEG, GIF and WebP are shown as pictures, everything else is a text or a download. A file that no case names is listed below the job.
- Several browsers in one Playwright suite are fine. A test that runs in more than one project counts once for each, with the project before its file: `[firefox] cart.spec.ts`. Give each project a name.
- Stay below 4 MB for all files of a run together. Above that nothing is kept, not even the JUnit file, so leave out videos and keep traces for failures only.
- Everybody who can read the environment can read these files. Leave tokens and passwords out of them.
- Use `covers` when a suite is slow and only about some components. It then runs only in environments where one of them, or the suite itself, comes from a branch. Leave it out for a suite that goes through the whole platform.

[`examples/shop/e2e`](examples/shop/e2e/main.go) does this without a browser: it keeps the answer that a failed check got.

## Review inside the preview

Every page of an environment has a small bar at the bottom. Choose Comment (or Alt+Shift+C), click an element and write. The comment appears on the pull request with the page, the element and the commit. You can add a screenshot; for that the Azure DevOps token needs the scope Code (write), and everything else works without it. `preview_bar: false` in the config removes the bar.

## Reuse data

Prepare data once, then start other environments with it. Newer migrations run on top.

```
bento data save checkout-v2 orders    # copies the data under the name orders
bento up --data orders                # a new environment with that data
bento reset-data checkout-v2          # back to the data it started with; --empty for none
bento data ls
```

PostgreSQL is always copied. MongoDB, ClickHouse and RabbitMQ are copied where the environment has a server of its own (`dedicated`), and start empty where it uses a shared one. Copies of dedicated servers are encrypted in the bucket.

## Let services sleep

A service that nobody calls can stop and give its memory back. One line in its descriptor allows it:

```yaml
sleep: { after: 10m }      # ports: [9090] adds HTTP ports besides those of health and expose
```

The next request waits until the service is up again, and is then answered as usual. Do not use it for a service with timers, a queue consumer, or state in memory that has to stay: only an HTTP request keeps a service awake or wakes it.

## Install

```
bento init      # drafts /etc/bento/bento.yaml and the catalog, also from a Compose file and an nginx config
bento doctor    # checks the installation and names the fix for each problem
bento install   # creates the systemd units; --dry-run shows them first
```

Until DNS and the certificate are in place, or when a firewall is in the way, open the dashboard from your machine through SSH:

```
bento open myserver       # what you would type after ssh; needs Chrome or a browser built on it
```

It is for the people who run the server: it signs in as admin and needs sudo there. Everyone else needs the addresses to work by themselves, because Bento puts them into pull requests.

Add another machine as a host:

```
bento token create runner host2             # on your machine; prints the next command and a token
bento runner join https://bento.example.com # on the new host; asks for the token
sudo bento install --role runner            # on Linux; elsewhere run bento runner
```

The host gets its settings and a registry login from the server. Set `registry.runners` in `bento.yaml` to a read-only login, or the hosts get the server's own. The registry needs an address that the new host reaches, and the images have to fit its processor.

Environments there use the databases of the server through the host's connection to Bento. No database port has to be open on the network.

With more than one host, Bento moves environments away from a host that stays busy. The page Capacity shows each move and its reason. You can also move one yourself:

```
bento move checkout-v2 host2          # with its data; without a host, Bento chooses
bento host drain host1                # moves everything away before you patch a machine
```

An environment is away for a short time while it moves. Environments with a dedicated database move only when you ask or drain. `capacity.balance: false` in `bento.yaml` turns the automatic moves off, and `capacity.max_volume` (50 GB) limits how much data a copy may have. Update the runners of all hosts first (`bento host update --all`).

## Keep it running

```
bento user invite anna@example.com                 # prints a link; they choose a password with it
bento secret set oauth-client-secret --grant web   # asks for the value; it is the same in every environment
bento system                                       # versions, alerts, what expires or is missing
```

The dashboard has the same under Settings. Two settings are worth making before others rely on the server. `bento doctor` warns while they are missing:

```yaml
blob:      # snapshots and logs outlive the server
  endpoint: s3.example.internal
  bucket: bento
  access_key: bento
  secret_key_file: /etc/bento/s3-secret-key
alerts:    # otherwise alerts are only on the System page
  webhook_file: /etc/bento/chat-webhook   # Slack, Teams or Mattermost
```

Keep a copy of `/etc/bento/secret.key` in another place: a restore needs the snapshot and the key. A renewed certificate is taken over within a minute, without a restart.

To update Bento, build it for the server and let it replace itself. It checks the config, keeps a copy, and returns to the old version when the new one does not stay up:

```
make web linux LINUX_ARCH=amd64
bento update myserver --file bin/bento-linux       # --dry-run only checks, --rollback goes back
bento host update --all                            # then the runners
```

A component describes itself in the `.bento` folder of its repository. `bento init` inside a repository drafts it and `bento lint` checks it.

## Agents

`bento mcp` offers Bento's tools to a coding agent over standard input and output. `bento mcp --local` does the same for the environments on this machine.

## Tests

| Command | What it runs | Needs |
| --- | --- | --- |
| `make test` | Unit tests, the example shop, the dashboard | Go, pnpm |
| `make sim SEEDS=1-300` | The control service in a simulated world with faults, one scenario per seed | Go |
| `make test-e2e` | The real binaries against the lab, with two runners | Docker |
| `make check` | `go vet`, the race detector and the scan for known vulnerabilities | Go, internet |
| `make test-docker` | `make test-e2e`, and every driver on its real engine | Docker |

The Docker tests give everything they create a prefix of its own and remove only that.
`azure-pipelines.yml` runs all of this for every change, and thousands of new seeds every night.

Run them without other heavy work beside them: their scenarios have time limits, and an overloaded machine can miss one.

## Read on

- [docs/DESIGN.md](docs/DESIGN.md): what Bento does and why
- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md): how the code is divided, the contracts between the parts, and where they differ from the design
- [docs/design-system.md](docs/design-system.md): the look of the dashboard
