# Bento

Bento runs feature environments. A pull request, a person or a coding agent asks for one; Bento starts the changed components from their branches, takes everything else from the newest verified main, and gives the result an address, databases of its own and a test login. When the pull request closes, all of it is removed.

It is one binary. `bento serve` is the control service with the API, the edge proxy and the dashboard. `bento runner` starts containers on a host. `bento gate` guards the network of each environment. The other commands are for people, pipelines and agents.

## Build

You need Go 1.27, Node with pnpm, and Docker for everything that starts containers.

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
bento local describe    # addresses and the test login
bento local rm
```

The versions of all other components come from the Bento server you are logged in to. Without a server, `--catalog <file>` takes the newest main images.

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

## Keep it running

```
bento user invite anna@example.com                 # prints a link; they choose a password with it
bento secret set oauth-client-secret --grant web   # asks for the value; it is the same in every environment
bento system                                       # versions, alerts, what expires or is missing
```

The dashboard has the same under Settings. To update Bento, build it for the server and let it replace itself. It checks the config, keeps a copy, and returns to the old version when the new one does not stay up:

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
| `make test-docker` | The above, and every driver on its real engine | Docker |

The Docker tests give everything they create a prefix of its own and remove only that.
Run them without other heavy work beside them: their scenarios have time limits, and an overloaded machine can miss one.

## Read on

- [docs/DESIGN.md](docs/DESIGN.md): what Bento does and why
- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md): how the code is divided, the contracts between the parts, and where they differ from the design
- [docs/design-system.md](docs/design-system.md): the look of the dashboard
