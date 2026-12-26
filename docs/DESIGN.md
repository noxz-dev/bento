

# Feature environment orchestrator: design

15. Dez. 2026 · @Finn Beer

## Summary

The orchestrator turns a set of tagged pull requests from different repositories into one running feature environment, and keeps that environment in sync until the work merges. People and AI agents operate it through the same API.

Today the platform is about 20 containers: frontend, APIs, microservices, workers, a migration container, PostgreSQL, MongoDB, ClickHouse and RabbitMQ. Each component lives in its own repository on a self-hosted Azure DevOps Server, and everything runs on Docker Compose. Sign-in uses Entra ID, and a custom middleware in the nginx API gateway exchanges Entra tokens for internal tokens. None of these numbers or names is built into the orchestrator: the catalog describes the platform, so the core works for any number and kind of components.

### Goals

- Combine branches from several repositories in one environment, including a schema migration.

- Create, update and destroy environments automatically from pull request tags, and redeploy on every new commit.

- Run 10 to 25 environments at once at acceptable cost by sharing the stateful servers. The whole system can run on a single server, and more hosts can be added later without redesign.

- Give the dashboard, a CLI and AI agents one API, so an agent can spin up an environment and verify a feature end to end.

- Keep components separate behind narrow interfaces, so the container runtime, Git host and CI system can each be replaced.

- Be simple to set up and use. A first environment needs a handful of settings and no change to how the platform is described today; every further capability has a working default.

### Non-goals

- Seed data. The design provides bootstrap and seed stages, but the seed job ships empty. An environment starts with a migrated schema, and its users come from the shared authentication service. People prepare data in one environment and save it for others; see [Saved data](#saved-data). Bento does not copy data from staging or production, because it cannot know what has to be masked.

- Building images. Each repository's pipeline keeps building its own image. Only local mode builds, and only the developer’s own checkout.

- Production or staging deployment.

- Spreading one environment across several hosts.

### Decisions at a glance

Topic | Decision | 
--- | --- | 
Unit of deployment | One environment is one Compose project on one Docker host | 
Default isolation | Own stateless containers per environment; own databases and vhost on shared servers | 
Spec author | The control service only, composed from defaults, pull request tags and explicit API changes | 
Trigger | [env:<name>] in the pull request title. A bare [env] takes its name from the branch | 
Updates | Automatic redeploy when a new image arrives for a tracked branch | 
Migrations | The existing migration container, run as a job before services start | 
Git host | Azure DevOps Server behind a provider adapter, accessed with a personal access token at the start | 
Agent access | Full control over environments an agent created, read-only on others | 
Topology | One control process and one or more runners. The smallest installation puts both on one server | 
Implementation | One static Go binary: control service, dashboard, host runner, edge proxy, MCP server and CLI | 
Orchestrator state | One embedded SQLite file, with snapshots in the external S3 bucket; the orchestrator needs no database server of its own | 
Dashboard | Vue single-page app, embedded in the binary and served by it | 
Sandboxing | Every environment is untrusted: an internal network, one gate for all traffic, hardened containers | 
Secrets | No env files. Values come from an encrypted store and are injected at container start | 
Data setup | Migrate, bootstrap and seed run as job stages before an environment is ready | 
Resource limits | Set per component in the orchestrator’s config, with defaults. Repositories cannot raise their own | 
Testing | Seeded simulation of the control plane under faults, contract tests for every fake, end-to-end tests with real Docker and two runners | 
Authentication | Entra ID through the existing token-exchange middleware, which runs once as a shared service. The nginx gateway still runs in each environment for path routing | 
Baseline | Only a set of main images that has run together in bento’s own environment | 
Schema changes | Compared by migration files. A version that lacks an applied migration needs a data reset | 
Setup | The catalog is drafted from the existing Compose file and nginx config. Four groups of settings are required, the rest have defaults | 
Local use | The same binary runs an environment on a developer’s machine, with the same catalog and sign-in | 

## Core concepts

An environment is described as a baseline plus overrides, and the orchestrator's only job is to make running containers match that description.

Term | Meaning | 
--- | --- | 
Environment | A named copy of the platform's stateless components, with its own databases and RabbitMQ vhost | 
Baseline | The version every component runs unless overridden. It is the last set of main commits that ran together successfully, pinned per revision | 
Override | One component pointed at a branch or a commit | 
Spec | The desired state of one environment. Every change creates an immutable revision | 
Intent | A request to change a spec. It comes from a pull request tag, a person or an agent | 
Catalog | The registry of component descriptors. A repository describes its components in its .bento folder | 
Plan | The ordered steps that move an environment from its actual state to the desired one | 
Host runner | The process on each Docker host that applies Compose projects and reports container state | 
Gate | A small container in every environment that carries all traffic into and out of it | 

### Component kinds

Kind | Behaviour | Examples | 
--- | --- | --- | 
Service | Long-running, has a health check | Frontend, APIs, microservices, workers | 
Job | Runs to completion and returns an exit code | Migration container, bootstrap and seed jobs, end-to-end test suite | 
Dependency | Stateful server that services connect to | PostgreSQL, MongoDB, ClickHouse, RabbitMQ | 
Shared service | Runs once for all environments, outside any of them | The authentication middleware | 

### Isolation modes

The mode is set per dependency or shared service in the spec, so one environment can mix them.

Mode | What the environment gets | Use it when | 
--- | --- | --- | 
Shared (default) | Its own databases, vhost and credentials on a shared server | The feature changes schema, data or code | 
Dedicated | Its own server container and volume inside the Compose project | The feature changes the engine version, server settings or topology | 

A third mode, overlay, would deploy only the changed services and route everything else to a shared baseline. It needs request and queue routing between versions, so it is deferred.

## Simple by default

Bento starts from what the platform already has, a Compose file and an nginx config, and asks only for what it cannot know. Everything else works with defaults and is changed when there is a reason to.

### Setup by import

bento init reads the existing files and writes a draft catalog. A person reviews the draft; nothing is applied until then.

It reads | It drafts | 
--- | --- | 
Services in the Compose file | One component each, with command, health check and environment | 
Known database and broker images | Shared dependencies | 
Environment values that point at a service or a database | Generated values, so nothing is hard-coded to one environment | 
Memory limits | The limits section of the config | 
The nginx config | The gateway: which services it routes to, its port, and where it calls the authentication | 

What the import cannot decide is listed as a question in the draft. It never guesses silently.

### Required settings

```
base_domain: envs.example.internal
certificate: { cert: /etc/bento/tls.crt, key: /etc/bento/tls.key }
git:         { kind: azuredevops, url: https://devops.example.internal/Platform, token_file: /etc/bento/git-token }
registry:    { url: registry.internal/platform, token_file: /etc/bento/registry-token }
```

### Defaults and when to change them

Topic | Out of the box | Change it when | 
--- | --- | --- | 
Descriptors | One central catalog file, written by the import. No repository has to change | A team wants to manage its own component. A .bento folder in the repository then replaces the central entry | 
Runners | One, on the same server | Memory runs out | 
Shared servers | Created and managed by bento | Suitable servers already exist | 
Snapshots and logs | A local directory | A bucket is available | 
Dashboard sign-in | The first admin, through a one-time link printed by the install command. That admin adds people, who choose a password through a link | Entra ID is connected | 
Memory limits | One default for every component. Placement counts what a component was seen to use, once that is known | The capacity view shows that a component needs another limit, or suggests another reserve | 
Outbound calls | Refused, and listed in the dashboard with a button for admins to allow the host | A component’s needs are known and go into its descriptor | 
Bar in previews | Shown to people who open a page in a browser | An application cannot work with it: preview_bar: false | 
Webhooks and .env.schema files | Not needed | Faster reactions or checked config are wanted | 

### Everyday use

Three commands cover most days: bento up, bento logs and bento rm. People who prefer the browser or the pull request never need the command line.

### Rules that keep it simple

- No setting without a default. A new option may not become a fifth required setting.

- One way to ask what is wrong. bento doctor checks Docker, DNS, certificate, Git host, registry and shared servers, and names the fix for each failure.

- Errors say what to do. Every reason code comes with a next step, for people and agents alike.

## Architecture

The system ships as one Go binary with three roles: the control service, which also hosts the edge proxy, the dashboard and the MCP server for agents; the host runner; and the environment gate. All decisions are made in the control service; runners and gates only execute. The control service and each runner are separate processes that speak one protocol, whether they share a server or not.

![architecture · clients, control service, hosts](diagrams/architecture.png)

Clients and pipelines talk only to the control service. Each environment reaches the shared servers only through its gate. The three host boxes are roles: one server can hold all of them.

Component | Lives in | Responsibility | 
--- | --- | --- | 
Environment API | Control service | The single entry point for people, agents and pipelines. Enforces identity, rights and limits | 
Intake | Control service | Watches pull requests through a provider adapter and receives image hints from pipelines. Turns both into intents | 
Spec store | Embedded SQLite file | Holds specs, revisions, the image index, placements and the audit log | 
Catalog | Control service | Validates and serves component descriptors | 
Resolver | Control service | Turns branches into commits and commits into image tags. Waits for images that are not built yet | 
Reconciler | Control service | Compares desired and actual state per environment, builds a plan and executes it | 
Drivers | Control service | One per resource type: PostgreSQL, MongoDB, ClickHouse, RabbitMQ, config and routing. Each exposes create, check, reset and remove | 
Host runner | Each Docker host | Applies a rendered Compose project, runs jobs, reports container state, captures container logs and carries proxied traffic to its environments | 
Edge proxy | Control service process | Routes one hostname per exposed service per environment | 
MCP server | Control service process | Gives coding agents a small set of tools that call the same API | 
Dashboard | Embedded in the binary | Vue single-page app. Lists environments, shows per-component status and calls the API for actions | 
Blob store | External S3 bucket | Keeps what must outlive the server: SQLite snapshots, job reports and archived logs | 
Gate | One container per environment | The only path into and out of an environment: proxied requests in, the shared servers, and allowlisted outbound calls | 
Secret store | Control service | Keeps generated credentials and named secrets encrypted, and hands values to runners when a container starts | 
Health and alerts | Control service and every runner | Health endpoints, metrics and built-in alert rules. Each side reports the other's failure | 
Authenticator | Edge proxy | Authenticates requests for hostnames whose component does not do it itself, by calling the shared authentication service. A built-in OpenID Connect sign-in is the alternative | 

### Design rules

- One writer. Only the control service writes specs. Everything else submits intents.

- Level-based. The reconciler acts on the difference between desired and actual state, never on single events. A lost event delays a change; it cannot corrupt an environment.

- Idempotent steps. Every plan step can run again safely, so retry, update and crash recovery are the same code path.

- Replaceable edges. The Git host, the CI system and the container runtime are each behind one interface: provider adapter, commit-tagged image and host runner.

- Running environments survive outages. If the control service or a runner is down, containers keep running and only changes pause. Public URLs are unavailable for the seconds the control process takes to restart, because it hosts the edge proxy.

- No fixed shape. The core knows no component by name and no count. Components, dependencies, shared services and job stages all come from the catalog, so a platform of five containers and one of five hundred use the same code.

### Single and multiple runners

The design has one topology: a control process and one or more runners. The smallest installation puts the control process and one runner on the same server, and a larger one adds runners on other hosts. Nothing in the control service distinguishes the two cases.

On the server | Runs as | 
--- | --- | 
Orchestrator | Two systemd units from the same Go binary: the control process (API, dashboard, edge proxy, MCP server) and a runner. State is one SQLite file | 
Shared servers | One Compose project named platform, created by the runner on this server at first start: PostgreSQL, MongoDB, ClickHouse and RabbitMQ, each with a memory limit | 
Environments | One Compose project per environment, started by the runner through the docker compose command | 

- One code path. The local runner connects to the control process exactly like a remote one, with a token and the same protocol. Automated tests always run two runners, so the multi-runner path cannot rot.

- Bootstrap. Installing the system means placing the binary and one config file and running the install command, which creates both systemd units. The first start creates the shared servers and registers the local runner.

- Protected platform. A fixed share of memory is reserved for the orchestrator and the shared servers. Placement hands out only the rest.

- Trade-off. The server is a single point of failure: while it is down, no environment is reachable. Environment data is rebuildable from migrations, so only the SQLite file needs a backup, and its snapshots go to the external S3 bucket.

- Privilege separation. The control process faces the network and has no Docker access. The runner has Docker access and listens on no port.

- No inbound ports on runner hosts. Runners connect outward to the control process. Proxied requests to environments travel back through the connections that the runner opened.

- Shared servers. Environments on another host reach the servers that Bento manages through the connection of their runner. That host needs a network path of its own to external servers and external shared services. It needs one to the ports of the managed ones, and to nothing else on that machine, only when shared_servers.address gives them an address of their own. Connections use TLS and per-environment credentials.

- Versions. The control process accepts runners of its own minor version and the one before, so it can be upgraded first and the runners after it. An older runner is refused with the version it needs.

- Joining. bento runner join with a one-time token registers a new host and brings it the settings it shares with the server, including a read-only registry login. The login travels only over TLS or within one machine. Placement uses it at once.

## Environment spec

Nobody writes a spec by hand. The control service composes it from three layers and stores each result as an immutable revision.

Layer | Source | Typical content | 
--- | --- | --- | 
1. Defaults | Platform settings and the catalog | Baseline main, shared mode for every dependency, lifetime policy | 
2. Tags | Pull requests carrying the same [env:<name>] tag | One override per tagged pull request | 
3. Explicit changes | A person in the dashboard or an agent through the API | Pinned commits, branches without a pull request, dependency modes, lifetime extensions | 

A later layer wins over an earlier one for the same field. Layers are stored separately, so a tag change never erases an explicit pin.

### Example revision

```
name: checkout-v2
id: k3f9q2                 # fixed at creation, used for every resource
revision: 7
creator: { kind: user, id: anna }
cause: { actor: "pr:api#412", intent: override-updated }
baseline:
  ref: main
  pinned_at: 2026-12-15T09:12:00Z
overrides:
  api:      { ref: feature/checkout-v2, commit: 4f9c2e1, source: "pr:api#412" }
  migrator: { ref: feature/checkout-v2, commit: 91ab03d, source: "pr:migrator#88" }
  worker:   { ref: fix/retry, commit: a1b2c3d, source: "agent:review-bot", pinned: true }
dependencies:
  postgres:   { mode: shared }
  mongodb:    { mode: shared }
  clickhouse: { mode: shared }
  rabbitmq:   { mode: shared }
policy:
  auto_update: true
  idle_stop_after: 4h
  on_schema_conflict: ask  # or: reset
  seed: none
```

### Rules

- Names. Lowercase letters, digits and hyphens, at most 30 characters. The name appears in hostnames, is unique among existing environments and can be used again after a teardown. The name main is reserved.

- Every component is pinned. A revision records a commit for each component, baseline included. An environment can be rebuilt exactly from any revision.

- Baseline refresh. The baseline is pinned when the environment is created. It moves to the latest verified baseline on a refresh action or a nightly refresh, each as a new revision. A refresh that would fail the consistency check below is skipped, and the environment is flagged as behind.

- Tracked branches. An override with a ref follows that branch. With pinned: true it stays on its commit until changed.

- Rollback. Rolling back creates a new revision that copies an older one. History is never rewritten.

- Provenance. Each override names its source, and each revision names the actor and intent that caused it.

### Names and IDs

Every environment has a short random ID beside its name, fixed at creation. Names are for people and URLs; databases, vhosts, projects and logs carry the ID.

Resource | Named | 
--- | --- | 
Compose project | env-<name>-<id> | 
Database | env_<id>_<db> | 
Database user and vhost | env_<id> and env-<id> | 
Logs and job reports | <name>-<id>/ | 

- No ambiguity. With names alone, database b_app of environment a and database app of environment a-b would be the same database. An ID cannot collide.

- Safe reuse. An environment can be destroyed and created again under the same name while the old teardown is still running.

- Several installations. The env prefix is a setting. Two bento installations that share a database server must use different prefixes, so neither cleans up the other’s resources.

### Baseline and override consistency

A pinned baseline and moving branches can disagree. Rules in the resolve step catch this, so an inconsistent environment is never started.

Situation | Rule | 
--- | --- | 
A tagged pull request is merged while others are still open | The override keeps its last commit. Once the registry has an image of main that contains the merge commit reported by the Git host, that one component's baseline moves to it and the override is removed. This also works for squash merges, where the branch’s own commits never reach main | 
The migrator branch lacks a migration that the baseline has | The plan stops with override_behind_baseline and names the missing migrations | 
The new migrator version lacks a migration that this environment has already applied | The plan stops with data_reset_required. Databases only move forward, so the environment needs a data reset | 
Any other override is behind the baseline | Allowed. The dashboard and the pull request comment show how many commits it is behind | 
A baseline refresh would put the migrator override behind | The refresh is skipped and the environment is flagged as behind main | 

- Branch head, not merge result. An override deploys the head of its branch, which is what the developer sees. The pipeline has to build that commit, as described under Images.

- One fix for a branch that is behind. Merge main into the branch or rebase it, then push. The new commit resumes the plan.

### Comparing schemas

Both schema rules compare migration files, not commits. The migrator’s descriptor names its migration folders. Bento lists the files in them with their content hashes and records which set each environment has applied.

- Why not commits. A rebase or a squash merge changes commits without changing migrations. Comparing commits would block those cases, and would block a branch whenever anything else changed in the migrator’s repository.

- When a reset is needed. A pull request with a migration leaves the environment, an applied migration is edited, a rebase renames one, or a rollback goes back past one.

- Who decides. With on_schema_conflict: ask, the default for people, the environment keeps running on its last good revision and the people are asked in the pull request comment. With reset, the default for environments that agents create, bento resets the data by itself.

- What it cannot see. Some migration tools refuse a migration that arrives out of order. That shows up as a failed migrate step, and a data reset fixes it.

- Without folders. If a descriptor names no migration folders, bento falls back to comparing commits.

### Verified baseline

A set of main images becomes the baseline only after it has run together. Repositories are built independently, so the newest image of each may not work with the others. Without this check a broken main would break every environment and look like a fault in the feature.

- How. Bento keeps one environment of its own, named main, without overrides. Every night, and on request, it moves to the newest images first. When it is ready, and an optional test job has passed, that set becomes the verified baseline.

- What passes on main. Every job that checks pull requests also runs in main then, a second time when a case failed. Bento keeps which cases pass and fail together with the baseline, and compares every other environment with them, see The verdict on a revision. Only the test job of the config can refuse a baseline. The failures of other jobs are recorded as broken on main.

- Who uses it. New environments start from it, and a baseline refresh moves to it.

- If it fails. The previous verified baseline stays in use and operators are alerted.

- Refresh manners. The nightly refresh skips an environment that is running a job or whose policy turns automatic updates off, and does not wake a stopped one.

- Cost. The memory of one environment while the check runs. It is stopped afterwards.

## Intake

A pull request joins an environment by carrying [env:<name>] in its title. The intake finds tags by polling open pull requests and treats webhooks only as a hint to poll sooner.

### Tag rules

Situation | Effect | 
--- | --- | 
First pull request with a new tag | The environment is created with that repository's component as an override | 
Pull request in another repository with the same tag | Its override is added to the same environment | 
New commit on a tagged pull request | The override moves to the new commit and the component redeploys | 
Tag removed, or pull request abandoned | That component falls back to the baseline | 
Last tagged pull request gone | The environment is destroyed after a 30 minute grace period, unless a lifetime set through the API is still running | 
Two pull requests from one repository with the same tag | The environment is marked conflicted and keeps its current state until one tag is removed | 
Pull request without a tag | No environment | 
Pull request completed | The override holds its last commit until the registry has an image of main that contains the merge. Then that component's baseline moves to it and the override is removed | 
Somebody destroys the environment while tagged pull requests are open | It stays destroyed. Those tags count again only after a new action, see below | 

Draft pull requests count, so an environment can exist before review starts. Title was chosen over branch name because a title can be tagged and untagged at any time, and Git does not allow square brackets in branch names.

### Automatic names

The name in the tag is optional. A bare [env] tag asks for an environment and takes its name from the branch.

Tag in the title | Environment name | 
--- | --- | 
[env] | Derived from the pull request’s source branch | 
[env:checkout-v2] | checkout-v2, as written. An explicit name always wins | 

- From the branch. The last segment of the branch name is cleaned to fit the naming rules, so feature/Checkout_V2 becomes checkout-v2.

- Grouping. Pull requests with a bare tag join the same environment when their full branch names are equal, in any repository. feature/login and bugfix/login shorten to the same name but are different branches, so the second gets a short suffix. A branch with a different name joins by using the explicit form.

- Explicit names join, derived names check. An explicit name always refers to the environment of that name. A derived name joins an existing environment only if that environment already has a member with the same full branch name.

- Long names. A derived name over 30 characters is cut and ends in a short hash of the full branch name.

- API. The name is optional in the create call as well. If the overrides share one branch name, that name is used. If they differ, the name is built from the first branch and a short hash of the whole set. Either way the call returns the name, and repeating it returns the same environment.

- Visible. The comment on each pull request shows the name and every member, so a wrong grouping is noticed at once.

- Work items. Naming an environment after a linked work item is possible through the provider adapter. It is switched off by default.

### Joining without a tag

Four more paths add a pull request or a branch to an environment without typing a tag. None of them depends on branch names matching across repositories.

Path | Effort | Needs matching branch names | 
--- | --- | --- | 
Bare [env] tag | One tag per pull request | Yes | 
Choosing in Bento | One click per pull request | No | 
Suggested join | One click | No | 
bento up in a checkout | One command | No | 
Explicit [env:<name>] tag | A tag with a name | No | 
Comment command | One comment on the pull request | No | 

Choosing in Bento works the other way round: the pull requests come to Bento. The dashboard, bento pr and the MCP tools list the open pull requests of every repository in the catalog, and anyone who may create environments chooses which ones run together.

- Create. One pull request or several make a new environment. The name is optional: it is the one a title asks for, or it comes from the branch. If that environment exists, the pull requests join it.

- Add and take out. Pull requests can be added to an environment that runs, and taken out again. Taking one out counts as a dismissal, so its tag does not bring it back.

- One place at a time. A pull request that is chosen for another environment leaves the one it is in, and the dialog says so first. An environment runs one open pull request per repository.

- The title wins. A pull request whose title names another environment is refused, with the hint to change the title. The next poll would move it back otherwise.

- Lifetime. An environment made only of pull requests has no expiry. It ends like a tagged one, after its last pull request is closed.

- Free to look at. The list is what the intake read last, at most about a minute old, so opening it costs the Git host nothing. It names repositories that cannot be read at the moment.

A suggested join is a comment that bento posts on a pull request, offering to add it to an environment its author already has.

- When. An author who owns an active environment opens a pull request in another repository. Bento comments once, naming the environment and linking to the action that adds the pull request.

- Nothing happens by itself. The link opens the dashboard, which asks for confirmation after sign-in. Replying to the comment with the join command does the same. An ignored suggestion changes nothing.

- Quiet by design. One comment per pull request, and none for authors without an active environment. An author with several environments sees all of them listed.

- Same as a tag. A pull request joined this way behaves exactly like a tagged one: its override follows the pull request and ends when it is completed or abandoned.

- Identity. The pull request’s author on the Git host is matched to a sign-in by e-mail address, or by a mapping in the config, because a self-hosted server may know people by a domain account. The suggestion names only environments that person created or has work in. Without a match there are no suggestions.

A suggested join needs nothing installed in the Git host. The suggestion is an ordinary pull request comment created through the REST API, and its link points to bento’s own dashboard, where the join is confirmed and carried out.

From a checkout, bento up creates or joins an environment using what Git already knows.

- No arguments. It reads the repository from the Git remote and the branch from the working copy, then creates or reuses the environment named after the branch.

- With a name. bento up checkout-v2 adds the current branch to that environment, whatever the branch is called.

- No pull request needed. The branch is added as an override. When a pull request is opened for it later, the override attaches to that pull request.

- Pushed commits only. It deploys the head of the branch on the Git host. Uncommitted or unpushed changes are not part of the environment, and the command says so when it finds any.

- Made for agents too. The command prints the plan, waits until the environment is ready or failed, and returns the name and URLs, as text or as JSON.

### Comment commands

A comment on a pull request can create, join or leave an environment. Bento reads the comment, acts on it and answers in the same thread.

Command | Effect | 
--- | --- | 
/bento up | Creates the environment named after the branch, or joins it if it exists | 
/bento join <name> | Adds this pull request to that environment. In a reply to a suggested join the name can be left out | 
/bento leave | Removes this pull request from its environment | 
/bento redeploy | Redeploys this pull request’s component, without on-demand jobs | 
/bento test | Forgets the verdict on the newest revision and runs its tests again | 
/bento status | Replies with the environment’s state, members and URLs | 

- Strict grammar. Only a comment whose first line starts with /bento and matches a command counts. All other text is ignored, and bento never reacts to its own comments.

- Who may command. The pull request’s author, and everybody whose account on the Git host matches a sign-in. Anyone else gets a reply that says why nothing happened.

- The reply. Bento answers in the thread with the environment’s name, its members and its URL, or with the reason for a refusal.

- Nothing destructive. Reset data and destroy are not available by comment. They stay in the dashboard, the CLI and the API, where the plan and a confirmation are shown.

- Same as a tag. A pull request that joined by comment behaves like a tagged one. If it also carries a title tag, the tag wins and the reply says so.

- Reading comments. The intake checks the comments of every open pull request every three minutes. The optional “pull request commented on” webhook makes it immediate (Microsoft Learn: service hook events).

- Replayable. Comments stay on the pull request, so membership by tag or comment can always be recomputed, with the last command winning. Joins made by click or CLI live in the store and its snapshots. A command from before such a join counts no longer, also when bento reads it afterwards.

- Provenance. Bento’s summary comment shows how each pull request joined: tag, comment, dashboard or CLI. Dashboard covers suggested joins and everything chosen from the list of pull requests.

### What re-reading must not repeat

The intake reads the same titles and comments again on every poll, so it records what has already been dealt with.

- Destroyed stays destroyed. When somebody destroys an environment, or it expires, its open pull requests are marked as dismissed. Their existing tags and comments no longer count. A new comment command, a changed tag, bento up or choosing the pull request in Bento ends the dismissal. A pull request that somebody takes out of an environment is dismissed in the same way. One that went to another environment before is left alone in both cases.

- One-time commands run once. redeploy, test and status are recorded by comment ID and ignored when they are more than an hour old, so a restore does not repeat them.

- Edits do not count. Changing an old comment does nothing. A new comment does.

### Polling first, webhooks second

Every 60 seconds the intake lists open pull requests for each registered repository, compares them with its last snapshot and emits intents for the differences. A webhook triggers the same poll immediately.

This matters on Azure DevOps Server. Its pull-request-updated hook is documented to fire on status, reviewer, vote and source-branch changes, with no mention of title edits (Microsoft Learn: service hook events). A tag added after creation is therefore only guaranteed to be seen by the poll.

If the Git host cannot be reached, the intake changes nothing. A failed poll is never read as "all pull requests are closed".

### Provider adapter

Everything specific to the Git host sits behind nine operations. Azure DevOps Server is the first implementation. An adapter uses only the host’s REST API with an access token: no extension, no marketplace install and no custom pipeline task. Webhooks are optional, because polling already finds every change.

Operation | Used for | 
--- | --- | 
List open pull requests | Repository, source branch, title, head commit, draft flag and state | 
Accept a webhook | Turns a host-specific payload into "poll this repository now" | 
Resolve a ref | Branch name to head commit, for branches without a pull request | 
Read files at a commit | The .bento folder, files it refers to, and the list of migration files with their content hashes | 
Report back | Posts a status by name, environment or tests, and one updatable comment with the environment URL and state | 
Compare two commits | Whether a branch contains the baseline commit, and how many commits it is behind | 
List pull request comments | Comment commands and their authors, and the thread to reply in | 
Attach a file to a pull request | The screenshot of a comment from a preview. May be refused | 
Read a pull request | Whether one that left the open list was completed or abandoned, and its merge commit | 

Azure DevOps Server is accessed with a personal access token at the start. A dedicated service account can replace it later without any other change.

- Scopes. Read code, read and write pull request comments, and write pull request status. Nothing more is needed.

- Screenshots are the exception. Azure DevOps accepts a file on a pull request only from a token that may write code. Bento works without that scope: a comment from a preview then arrives without its screenshot, and its author is told. Whoever wants screenshots gives the token Code (write).

- Whose name. Comments and statuses appear under the token owner’s name. Bento marks its own comments with a signature line and recognises them by that line, not by author, so the token’s owner can still use comment commands.

- Storage. The token is an infrastructure credential. It is read from a file or an environment variable and never leaves the control process.

- Expiry. Personal access tokens expire. The expiry date is entered together with the token, and bento alerts 14 days before it and whenever the host rejects the token.

- While it is invalid. The intake pauses and running environments are unaffected. Nothing is destroyed because pull requests could not be read.

- Rotation. Write the new token to git.token_file. Bento reads it without a restart.

### Images

The registry is the source of truth for which images exist. Every pipeline pushes its image under a tag equal to the full commit hash, so the resolver can ask the registry whether the image for a commit is there. Each pipeline also ends with one HTTP call to the control service that names repository, commit and branch. That call only tells the resolver to look sooner, and a pipeline never fails because the call did.

In Azure DevOps a pull request build runs on a temporary merge commit, not on the branch’s own commit (Microsoft Learn: predefined variables). An image tagged with Build.SourceVersion would then never be found. Pipelines therefore build on pushes to the branch, or check out System.PullRequest.SourceCommitId and use it as the tag.

If the registry does not have a commit's image yet, the resolver checks again every 30 seconds while the environment waits in resolving and names the image it is waiting for. After 30 minutes it fails with reason image_timeout.

The pipeline’s call also says whether the build succeeded. A failed build ends the wait at once with reason image_build_failed. An environment that is already running keeps serving its old revision while it waits.

The image index in the store is only a cache of the registry's answers. A new installation, or one restored from a snapshot, rebuilds it on demand, including the current main image of every component.

A new environment does not wait for one download after the other. As soon as a run knows its host, that host fetches every image of the run while the databases are created and the jobs run. A step that finds its image missing still pulls it itself, so a fetch that fails costs time and nothing else.

Hosts also keep the images that a new environment starts from: those of the verified baseline, or of the newest main while nothing is verified. Only what a branch changes is left to download. A host gets the list when it connects and when the baseline changes, within a minute. A host that is being drained, or has less than 15% of its disk free, gets none.

## Component catalog

Each component has one descriptor file that tells the orchestrator how to run it. It lives in the .bento folder of the component’s repository and is read at the commit being deployed, so a branch can change its own runtime needs together with its code.

### The .bento folder

The folder sits at the root of the repository and holds everything bento needs to know about it. There is nothing to register: bento finds the folder by its name.

```
.bento/
  api.yaml          # one file per component, named after it
  worker.yaml       # a second component from the same repository
  nginx.conf        # any file a descriptor refers to
```

- One file, one component. The file name is the component’s name, so the component field can be left out. Most repositories have a single file.

- Where bento looks. First in the branch’s own folder, then in the folder on main, then in the central catalog that bento init wrote. The first one that describes the component is used as a whole; entries are never mixed. The dashboard shows which one applies.

- When main cannot be read. The catalog then shows the central entries only, and says that the rest is missing.

- Optional and gradual. A repository without the folder keeps working from the central catalog. A team can add the folder on a branch and try it in that branch’s environment before merging it.

- Getting started. bento init inside a repository writes the folder from the component’s central entry.

- Paths. Files that a descriptor names are given from the root of the repository, so an existing nginx config or migration folder can stay where it is.

- What it cannot change. The folder is under a branch’s control. Memory and CPU limits, access to named secrets, the shared servers and shared services therefore stay in the central config, and the sandbox rules apply to everything the folder asks for.

### Service descriptor

```
component: api
kind: service
image: registry.internal/platform/api     # tag is injected from the spec
compose:                                   # plain Compose service fields
  command: ["serve"]
  environment:
    LOG_LEVEL: info
needs:
  postgres: { databases: [app] }
  rabbitmq: {}
  shared: [auth]
config:                                    # filled by the config driver
  DATABASE_URL: "{{ postgres.app.url }}"
  AMQP_URL:     "{{ rabbitmq.url }}"
  AUTH_URL:     "{{ shared.auth.url }}"
  PUBLIC_URL:   "{{ expose.app.url }}"
health: { http: /healthz, port: 8080, timeout: 60s }
sleep: { after: 10m, ports: [9090] }       # optional; health and expose ports always count
# no expose: reached through the gateway
```

The gateway is a service as well, and the one that is exposed:

```
component: gateway
kind: service
image: registry.internal/platform/gateway
needs:
  services: [frontend, api]
  shared: [auth]
config:
  AUTH_EXCHANGE_URL: "{{ shared.auth.url }}"
health: { http: /healthz, port: 8080, timeout: 30s }
writable: [/var/cache/nginx, /var/run]     # mounted in memory
expose: { name: app, port: 8080, auth: self }   # app-<env>.<base domain>
```

### Job descriptor

```
component: migrator
kind: job
image: registry.internal/platform/migrator
stage: migrate        # or: bootstrap, seed, on-demand
rerun: on-image-change
timeout: 10m
migrations: [db/postgres, db/mongodb, db/clickhouse]
needs:
  postgres:   { databases: [app] }
  mongodb:    { databases: [app] }
  clickhouse: { databases: [analytics] }
config:
  POSTGRES_URL:   "{{ postgres.app.url }}"
  MONGODB_URL:    "{{ mongodb.app.url }}"
  CLICKHOUSE_URL: "{{ clickhouse.analytics.url }}"
```

### What a descriptor declares

Field | Purpose | 
--- | --- | 
kind | Service or job. Decides how the reconciler waits: health check or exit code | 
compose | An allowlist of Compose fields: command and static environment. Memory and CPU limits come from the orchestrator’s config. Any field that would weaken the sandbox is rejected | 
needs | The dependencies, databases and other services the component uses. Drives provisioning and what the gate opens. It does not order services, which start together | 
config | Environment variables whose values the orchestrator generates per environment | 
health | How readiness is checked and how long to wait | 
expose | Whether the component gets a public hostname, and whether the edge proxy or the component itself authenticates requests | 
sleep | Lets the service stop while nobody sends it a request, and how long that has to last: at least 10 seconds. Lists further HTTP ports that callers use. Off by default, see Sleeping components | 
stage, rerun, timeout | Jobs only: the stage the job belongs to (migrate, bootstrap, seed or on-demand), when it runs again and how long it may take | 
verify | On-demand jobs only: the job tests every revision by itself. when: ready is required, covers is an optional list of components. See The verdict on a revision | 
egress | The outbound hosts the component may call. The gate refuses everything else | 
scope | Per environment, which is the default, or shared. A shared component runs once and serves every environment | 
migrations | Migrate jobs only: the folders with migration files, used to compare schemas | 
writable, capabilities | Paths that must be writable, and Linux capabilities from a short permitted list. The plan shows both | 
build | Local mode only: the Dockerfile that builds the component from a checkout. The server ignores it | 

### Ownership and validation

- Component descriptors belong to the repository that builds the image.

- Dependency entries for PostgreSQL, MongoDB, ClickHouse and RabbitMQ belong to the platform team. They list the supported modes and the shared server address.

- Lint in the pipeline. Each pipeline validates its descriptor against the catalog schema, so a broken descriptor fails the build before it reaches an environment.

- Checks at plan time. The reconciler rejects unknown dependencies, duplicate hostnames and names that are too long for an engine, each with a structured error.

- Limits come from the control plane. Memory and CPU limits are set in the orchestrator’s config, not in the descriptor, so a component cannot raise its own limit.

### Repositories and components

- Several components per repository. The folder can hold more than one descriptor. An override by pull request then covers all of its components.

- Components that exist only on a branch. A new descriptor on a tagged branch adds its component to that environment. It joins the baseline when it reaches main.

- Services may call each other in a circle. Only the job stages have an order. Services start together and become ready through their health checks.

- Cached by commit. A descriptor never changes for a given commit, so bento reads it from the Git host once. Restarts, moves and redeploys work while the Git host is down.

## Reconciler

The reconciler runs one loop per environment: read the latest revision, read the actual state, build a plan for the difference, execute it. Creating, updating and recovering an environment all use this loop.

![environment lifecycle · 6 steps, 4 side states](diagrams/environment-lifecycle.png)

A new revision sends a ready environment back through the same steps, and only the steps with a difference do any work.

### Triggers and concurrency

- Triggers. A new revision, a state report from a host runner, or a 60 second timer per environment.

- One at a time per environment. A per-environment lock inside the control process guarantees a single active reconcile per environment.

- Global limit. At most four environments reconcile at once, so a burst of pushes cannot overload the hosts or the shared servers. An environment that waits for an image, for capacity or for a person’s decision does not hold one of the four places.

- Coalescing. If several revisions arrive during a run, the next run jumps straight to the newest. A newer revision also ends the wait for an image that only an older one needed.

### Plan steps

Step | Runs in | Done when | Fails with | 
--- | --- | --- | --- | 
1. Resolve | Control service | Every component has a commit, the registry has its image, and the overrides pass the baseline check | image_timeout, image_build_failed, override_behind_baseline, data_reset_required | 
2. Place | Control service | A runner has reserved memory for the environment | no_capacity or no_host (queued, not failed) | 
3. Provision | Drivers | Databases, users, vhost and generated credentials exist | provision_failed | 
4. Render | Control service | A hardened Compose project exists for this revision, holding variable names but no secret values | catalog_invalid, sandbox_violation | 
5. Migrate | Runner | The migrate job exited with code 0 | job_exit_nonzero, job_timeout | 
6. Bootstrap | Runner | The bootstrap job exited with code 0 | job_exit_nonzero, job_timeout | 
7. Start | Runner | The gate is up and every service passed its health check | health_timeout | 
8. Seed | Runner | The seed job exited with code 0 | job_exit_nonzero, job_timeout | 
9. Expose | Routing driver | Routes exist and answer through the edge proxy and the gate | route_failed | 
10. Report | Provider adapter | State and URL are posted on the pull requests | Retried in the background, never fails the environment | 

The migrating state covers the migrate and bootstrap steps, and starting covers start and seed.

### Updates

The plan for an update contains only what differs between two revisions.

Change | Plan | 
--- | --- | 
A service's commit | Pull the image and recreate that container | 
The migrator's commit | Run the migrator, then restart the services that declare the migrated databases | 
A generated config value | Recreate the services that use it | 
A dependency's mode | Provision the new target, run the migrator, recreate all services. Marked destructive because data is not carried over | 
Baseline refresh | Treated as commit changes for every component whose baseline commit moved | 
The bootstrap or seed job's commit | Takes effect at the next data reset. A running environment is not touched | 

Services are recreated in place, so an updating component is briefly unavailable. That is acceptable for feature environments and keeps the runner simple.

An update waits while an on-demand job runs that somebody started, so a push never replaces containers in the middle of a test. The wait ends at the job’s timeout, and a flag skips it. Every job report names the revision it ran against.

A test that bento started by itself keeps nothing away. An update, stop, move or teardown cancels it, also on its host, and goes on at once without waiting for that. A cancelled run is no result, and the new revision is tested in turn.

### Health after ready

The runner keeps reporting container health. A ready environment with an unhealthy or restarting service moves to degraded and names the service; it returns to ready by itself when the service recovers.

### Stop and start

Stopping an idle environment stops its containers and releases its memory reservation. Databases, vhost and routes stay. Starting it runs the normal loop from the place step, which may put it on a different host.

- What counts as idle. No request through the edge proxy, no deployment, no job that somebody started and no change through the API within the idle time. The tests that bento runs by itself do not count, and neither do requests while they run, because a browser test looks like a visitor. A person who clicks in just these minutes counts with the next click. An open browser tab that only holds a connection, and reading the status, do not count as use.

- What starts it again. Opening its address, the start operation, or a push to a member branch. The visitor sees which services are up until it opens. An environment that a person stopped shows a button instead. The nightly refresh does not.

- Forgotten environments. One that stays stopped for 14 days is destroyed after a warning, even if its pull request is still open. /bento up brings it back with fresh data.

### Sleeping components

A service whose descriptor says sleep stops when no request has reached it for that time, and gives its memory back. The next request wakes it. The caller notices only that the answer takes longer.

- The door. Callers reach a small container that has the name of the service: the door, started from the bento binary like the gate. It passes requests on, to one service only. The service itself runs under another name, which only the door uses, so no request goes past the door.

- A few at a time. Those who waited go in eight at once, and the next as soon as the service answers one or after 100 milliseconds. A service has room for few connections that it has not accepted yet, and would otherwise cut the rest at the moment it wakes up.

- Held, not refused. While the service does not run, a request waits in the door until the health check passes. The door does not read the body meanwhile, so a large upload waits at its sender and not in memory. Then the request goes to the service as it came. The door sends no request twice, adds no headers and has no limits on size or time.

- In use. A request counts from its arrival until its answer is complete, however long the pauses in it are. A WebSocket or a stream keeps the service awake while it is open.

- Falling asleep. The door first lets nobody in any more, and only when nobody is inside does the runner stop the container. A request that arrives in that moment waits and wakes the service again.

- Who decides. The runner, on its host. Services sleep and wake while the control service is away. After a restart of the runner or the door each asks the other how things are. In doubt the service stays awake.

- What does not wake it. Bento's own health checks, metrics, status and logs. They go past the door. Requests from other services and through the edge proxy do.

- How it looks. The component is asleep, which counts as healthy: the environment stays ready, and nothing gets repaired. Its log stays readable. A deployment may start the service, which then falls asleep again by itself.

- When it does not get healthy. Callers get a 503 with the reason after its health timeout, and the environment shows the service as unhealthy, as after any other start.

- Beside the idle stop. Stopping an idle environment works as before and also frees what sleeping leaves: the doors, the gate and the services that never sleep. A request to a sleeping service counts as use of the environment.

What sleep is not suited for. Bento sees requests only. It cannot know what else a service does, so a team decides this for each service, and the default is to stay awake.

- Timers and work that goes on after the answer. They stop with the container.

- Consumers of a queue. A message wakes nobody. bento lint warns when a service that sleeps needs the message broker.

- State in memory, such as sessions or a cache that is slow to fill. It is gone after a sleep, as after any restart.

- Ports without HTTP. The door speaks HTTP/1.1, WebSocket and unencrypted HTTP/2, which gRPC uses. Other ports, and HTTP ports that sleep.ports does not list, cannot be reached.

- Callers with a shorter patience than the start takes. The gateway's own timeout counts while a request waits. For nginx that is 60 seconds.

A component that is only an nginx config cannot sleep. A runner from before this feature runs the service without a door, always awake.

## Host runners and placement

Each environment is one Compose project on exactly one Docker host. A host runner on that host applies the project and reports back; it holds no logic of its own.

### Runner contract

Direction | Message | Content | 
--- | --- | --- | 
Runner to control | Register and heartbeat | Host identity, total memory, Docker version, every 10 seconds | 
Control to runner | Apply project | Environment, revision and Compose file | 
Control to runner | Run job | Environment, job component, image and timeout | 
Control to runner | Stop or remove project | Environment | 
Control to runner | Fetch logs | Environment, component, time window or line count | 
Runner to control | State report | Per container: state, health, exit code, restart count, memory use, and the gate's loopback port | 
Control to runner | Deliver values | Config and secret values for one container start, held in memory only | 
Control to runner | Open stream | Environment and service. Carries one proxied connection to that environment's gate | 
Control to runner | Fetch images | Images that a run is about to need, or the whole list of those to keep. Touches no project and waits for none | 
Control to runner | Prepare project | The project of an environment that is about to move here. Fetches its images and starts nothing | 
Control to runner | Read, write or remove volume | The data of a dedicated server, as a stream. Read refuses a volume that is in use | 
Runner to control | Dial shared server | Only from a host without the shared servers. Carries one connection of an environment to a server that it uses | 

- Host token. A runner joins with a one-time token and receives a token of its own. It renews that token every day, and the one before stops working as soon as the new one is used. A runner that was away for 90 days has to join again, and the System page warns three weeks earlier. When an admin revokes the token, the host is disconnected at once. The connection is always encrypted with TLS, so no VPN is needed between a runner and the control service.

- Outbound only. The runner opens every connection to the control service itself. Runner hosts accept no inbound traffic at all: proxied requests to environments travel back through these connections.

- Separate connections. Control messages and heartbeats have a connection of their own. Proxied traffic and logs use others, so a large download cannot delay a heartbeat and make a healthy host look lost.

- Idempotent apply. The runner compares the actual containers with the project and changes only what differs, so applying a revision again repairs a container that was removed by hand. The revision number only protects against an older revision that arrives late.

- Local files. The runner writes each project to its own directory with the Compose file, readable only by the runner user. The file holds variable names, never secret values.

- Images. The runner pulls with a read-only registry credential and prunes images that no project on the host uses, except those it was asked to keep. Everything that needs the same image at the same time shares one pull.

### What Compose gives each environment

- A private network per project, so service names such as api and auth resolve inside the environment and nowhere else.

- Container and volume names prefixed with the project name, so 25 copies of the same service do not collide.

- No shared Docker network between environments. Each project network is internal, so its containers have no route to the host, the internet or another environment. The gate is the only container with a second network, and that network belongs to its environment alone.

### Docker settings a host needs

Docker’s defaults do not give the isolation or the number of networks this design needs. The install command checks the following and shows the changes it would make. It applies them only after confirmation, because Docker has to restart and the server may run other containers. A runner refuses to start on a host that fails a required check.

Setting | Why | 
--- | --- | 
Docker 28 or newer | In older releases, machines on the same network segment can reach ports that are published to loopback only | 
Gateway mode isolated on every project network | On a plain internal network, containers can still reach services on the host through the network’s bridge address, which would include the control service. In isolated mode the bridge has no address | 
Larger address pools | Docker’s default pools run out at about 30 networks. Each environment needs two, so 25 environments would not fit | 
User-namespace remapping | Recommended, see Container hardening. Until it is decided for these hosts, a missing setting is a warning and does not stop the runner | 

The first two are documented under Docker: port publishing.

### Placement

- The size of an environment is the sum of the memory reservations of its services and its gate, plus its largest job. A component without a reserve in the config counts with its learned one, see Learned reservations.

- A host's free capacity is its total memory, minus a reserve for the system and for the orchestrator and shared servers if they run on that host, minus the sizes of the running environments placed on it.

- A new or restarted environment goes to the host with the most free capacity that fits it. Its limits must also fit within the host’s overcommit factor.

- A service that is asleep gives its reservation back. Its limit still counts, and so does its door. Waking never waits for room, so after wake-ups the reservations on a host can add up to more than it has. New environments then go elsewhere, and what runs there stays. Hard limits and the balancer deal with real use, see Balancing hosts.

- If no host fits, the environment is queued with a position and placed when capacity frees up.

### Moving and losing hosts

An environment runs on one host as a whole and can move to another. In shared mode it keeps no state on its host. The data of a dedicated server moves along.

- How a move goes. The new host fetches the images while the environment still serves. Then the environment stops, its volumes are copied, and it starts on the new host. Addresses stay the same, and visitors see the page for a starting environment. The two copies never overlap: both would consume the same queues, and only one may hold valid credentials.

- A move that fails. The old host keeps everything until the new placement is stored. If a copy breaks or the images cannot be fetched, the environment starts again where it was, and its history says why. A new change to the environment also ends a move that is under way.

- By hand. A person can move a ready environment to a host of their choice, or let Bento choose. The plan says which data is copied and that the environment is away meanwhile.

- Drain. An admin marks a host as draining. Its environments are re-placed one by one, with the data of dedicated servers, and the host can then be patched or removed.

- Host lost. After three minutes without a heartbeat, the host's environments are marked unreachable and re-placed on other hosts. The time counts only while the control process itself is up. On a single server they wait until it returns.

- No two copies at work. A host that is cut off may still run its containers. Before an environment is re-placed, its database and broker credentials are replaced and open connections are closed, so a left-over worker cannot consume the same queues. When the host returns, its runner removes the old containers.

- Dedicated dependencies. The data of a dedicated server lies on one host only. When that host is lost, the data is lost with it, and the environment starts with a reset. Saved data survives, because it lies in the bucket.

### Balancing hosts

Placement counts reservations, which are estimates. Every runner also reports the memory and CPU that are really in use, and Bento moves environments when a host stays too busy.

- When. The memory or CPU in use reaches 90 percent of a host and does not fall below 80 for 5 minutes. A move also happens when it makes room for a queued environment that otherwise fits nowhere.

- What. One environment at a time: the one that uses the most of what is short. It has to use at least 5 percent of the host, and the host it goes to has to stay below 75 percent. One that somebody used within the last 5 minutes is left alone until the host has been busy for 15.

- What stays. An environment with a running job, a change under way or a dedicated server, and the environment main. Copying a database takes a while, so a person decides about that. A drain moves them all.

- Not too often. An environment that moved stays for at least an hour. After each move Bento waits 5 minutes to see what it changed.

- Visible. The history of the environment and the audit log give the reason of every move. The capacity view lists the last ones and the hosts that are busy now.

- Switch. capacity.balance: false turns it off. Moving by hand and draining still work.

## Data, messaging and migrations

In shared mode every environment gets its own databases, RabbitMQ vhost and credentials on servers that all feature environments share. The databases start empty, or with saved data. Three job stages then prepare them: migrate, bootstrap and seed.

The shared servers serve feature environments only. They are separate from any staging or production server, so a faulty migration or a heavy query cannot touch those.

### One driver per engine

All four drivers implement the same operations: create, check, reset and remove.

Engine | Per environment | Naming | Guard rails on the shared server | 
--- | --- | --- | --- | 
PostgreSQL | One database per declared name, one owner role | env_<id>_<db> | Role can only connect to its own databases; connection limit per role | 
MongoDB | One database per declared name, one user | env_<id>_<db> | User has roles on its own databases only. MongoDB has no per-user resource limits, so heavy cases use dedicated mode | 
ClickHouse | One database per declared name, one user | env_<id>_<db> | Grants limited to its own databases; memory and query limits per user | 
RabbitMQ | One vhost, one user | env-<id> | User has permissions on its own vhost only; limits on connections and queues; a policy that caps the length and age of every queue | 

The ID contains only lowercase letters and digits, so the names are valid in every engine. Credentials are generated per environment, kept in the secret store and injected into containers at start.

### Details that decide whether sharing works

- Owner, not administrator. The migrator and the services use the environment’s own login, which owns its databases and nothing else. Anything that needs server rights, such as a PostgreSQL extension, is listed in the dependency entry and done by the driver when it creates the database.

- Names in certificates. Services connect to fixed names such as postgres. The shared servers’ certificates have to contain those names.

- MongoDB replica sets. A client normally follows the address that a replica set advertises, which does not exist inside an environment. The generated URL therefore asks for a direct connection.

- All ports. A dependency entry lists every port the gate forwards, for example both the HTTP and the native port of ClickHouse.

- One broker for everyone. When RabbitMQ reaches its memory or disk limit it blocks every publisher on the server, not only the one that caused it (RabbitMQ: alarms). The queue policy exists to prevent that.

- Disk. The size of each environment’s databases is measured daily and shown in the dashboard. Free disk space on the shared servers raises an alert.

### Migrations

The existing migration container is a catalog job with stage: migrate. It migrates PostgreSQL, MongoDB and ClickHouse in one run.

- Gate. Services start only after the migrator exits with code 0. A failure stops the plan at the migrate step with the job's log attached.

- Override. The migrator is overridable like any component, so a feature with a schema change tags the migrator's pull request with the same environment name.

- Rerun. The migrator runs again when its image changes, and after every data reset.

- Version match. The baseline pins the migrator together with the services. An overridden migrator must contain every migration of the baseline, which the resolve step checks.

- Edited or removed migrations. If an applied migration is changed or no longer present, the databases do not match the branch. The resolve step notices this before anything runs and asks for a data reset.

### Bootstrap and seed

Data setup has three job stages that always run in the same order. Bootstrap and seed exist in every plan from the first version, even though the seed job does nothing yet.

Stage | Runs | Purpose | Ships as | 
--- | --- | --- | --- | 
Migrate | Before services start | Brings every database to the schema of the revision | The existing migration container | 
Bootstrap | After migrate, before services start | Creates the minimum needed to use the environment: a first admin, a tenant, an API client | A small job owned by the platform team | 
Seed | After services are healthy | Loads optional data, directly or through the platform's own APIs | A job that does nothing and exits with code 0 | 

- Bootstrap credentials. The orchestrator generates an admin login per environment and hands it to the bootstrap job. Describe returns the same login, so people, test jobs and agents can sign in. On a platform with shared authentication, as this one has, no login is generated: people use their own accounts, and describe returns a short-lived token for a test identity.

- Seed is a hook. Filling it later needs no change to the orchestrator: the seed job's image is replaced, like any other component.

- Seed sets. The spec has a seed field that is passed to the seed job as a parameter. Its default is none.

- Safe to repeat. Both jobs must tolerate running twice, because a retried plan runs them again.

- Reset. Reset data runs migrate, bootstrap and seed again, in that order.

- Overridable. Both are catalog jobs with stage: bootstrap and stage: seed, so a tagged pull request can override them like the migrator.

### Reset data

Reset stops all services, drops and recreates the environment's databases and vhost, runs migrate and bootstrap, starts the services and runs seed. It is marked destructive in every plan that contains it.

### Saved data

The PostgreSQL databases of an environment and the data of its dedicated servers can be saved under a name. Other environments start with that copy instead of empty databases.

- Save. The environment has to be ready. Its services stop until the copy is made, so nobody writes meanwhile, and start again. If the copy fails, the environment runs on and the copy is listed as failed.

- Start. The copy is loaded before the migrate stage, so migrations that are newer than the copy run on top of it. Data that is newer than the version of the environment is refused before anything changes.

- Reset. An environment that started with saved data gets it again with each reset. A person can choose other saved data, or empty databases.

- What travels along. The generated login and the generated secrets are saved with the data, because rows may depend on them, such as a password hash or an encrypted column. Passwords of databases stay with their environment.

- Dedicated servers. Their whole volume is copied to the bucket, for every engine. It can only be loaded into an environment where that server is dedicated as well. The plan warns when the image is another one, because a server refuses the files of another major version. The administrator's password is part of the volume and travels with it, but no component ever gets it. The login that the components use gets a new password.

- What does not. MongoDB, ClickHouse and RabbitMQ on shared servers are left out and start empty. The plan and the list name them. Data that refers to left-out databases can point to nothing. Volumes that a component declares itself do not exist: the catalog refuses them.

- Keeping and deleting. Copies stay until somebody deletes them, also when the environment they came from is gone. One person or agent keeps at most 20. Environments that started with a deleted copy keep their data; their next reset brings empty databases.

- Rights. Everybody may start from saved data. Saving needs the right to change the environment. People may delete every copy, an agent only its own.

### Dedicated mode

In dedicated mode the dependency runs as a container with a named volume inside the environment's Compose project. The catalog entry for the dependency carries the Compose fragment. Everything else is unchanged: same config keys, same migrator run, same reset.

A dependency whose catalog entry lists only dedicated runs that way in every environment, without a request. For such a ClickHouse, full_access: true gives the environment's generated login every right on its server, which replicated tables and cluster queries need. Turning it off takes them back when the environment is provisioned again. The catalog refuses it for a server that environments could share.

When the entry of a server that environments shared changes to dedicated only, each environment gets its own empty server with its next revision. Bento does not run the shared one any more, so what the environments had on it stays there, and neither an update nor a teardown waits for it.

## Config and routing

Services stay configured through environment variables, as they are today. The config driver computes the values per service and revision, and the runner injects them when a container starts. No env files are written, and no service discovery system is added.

### Where each value comes from

Value | Source | Example | 
--- | --- | --- | 
Static settings | The descriptor's compose.environment | LOG_LEVEL=info | 
Other services inside the environment | The Compose service name on the project network | API_URL=http://api:8080 | 
Database and broker URLs | The data and messaging drivers | DATABASE_URL=postgres://env_k3f9q2:...@postgres:5432/env_k3f9q2_app | 
Public URLs | The routing driver | PUBLIC_URL=https://app-checkout-v2.envs.example.internal | 
External secrets | The secret store, referenced by name in the descriptor | Sandbox keys for payment or email providers | 

Internal addresses are identical in every environment because each environment has its own network. The shared servers are reached under fixed names through the gate, so only credentials, database names and public URLs differ.

### Public routing

- Hostnames. Each exposed service gets <expose name>-<environment>.<base domain>. The name is a single label because a wildcard certificate covers only one level. One wildcard DNS record and one wildcard certificate then serve every environment.

- No clashes. An expose name contains no hyphen, so the first hyphen always separates it from the environment’s name.

- Ports. No service publishes a port. The gate of each environment listens on one loopback port of its host, known only to the runner.

- Routes. The routing driver writes one route per exposed service to the edge proxy: hostname to runner, environment and service. The proxy opens a stream through the runner's connection, and the gate forwards it to the service.

- Stopped environments. Opening the address of one that was stopped for being idle starts it and shows the progress. Otherwise the page names the environment and how to start it.

### Requirements on services

- Frontend. The frontend reads its API address at startup, so one image serves every environment.

- Origins and cookies. Allowed origins, cookie domains and callback URLs come from config, because every environment has different hostnames.

- No hard-coded names. Database, vhost and queue prefixes come from config. This already holds for the current services.

## Shared services and authentication

Some components run once and serve every environment. Authentication is the first: the token-exchange middleware stays outside the environments, so each new environment has every development user with their permissions and workspaces from its first request.

### Shared services

A shared service is a catalog entry with scope: shared. The mechanism is general; authentication is its first use.

- Runs once. It lives in the platform project next to the shared servers, or outside bento entirely with its address in the config. It is not part of any environment’s Compose project and is not counted in an environment’s size.

- Reached in two ways. Services inside an environment call it through the gate under a fixed name, declared under needs. The edge proxy can call it before a request enters an environment.

- Follows the verified baseline. A shared service runs the version of the verified baseline and is updated with it, not on every merge. It cannot be overridden by a tag, because a change would hit every environment at once.

- One port. Everything that calls a managed shared service finds it at the shared.port of the central catalog. A version whose .bento folder names another port is reported and not started, and the running one stays.

- Dedicated mode for changes. A feature that changes a shared service gets a private copy inside its own environment, the same mode that dependencies have.

- Knows the environment. Every call from the edge or a gate carries the environment’s name, so a shared service can scope what it returns.

- Told about environments. A shared service can ask to be called when an environment is created or destroyed, with its name and hostnames. The environment becomes ready only after that call succeeded.

- Watched. Its failure affects every environment, so it is checked and alerted like a shared server.

### Authentication on this platform

Piece | Today | With bento | 
--- | --- | --- | 
Identity provider | Entra ID | Unchanged, with one app registration and one redirect address | 
Token exchange | A custom middleware in the nginx API gateway turns an Entra token into an internal token | Runs once as a shared service. It is never started inside an environment | 
Users, permissions and workspaces | Held on the authentication side | Shared, so every environment sees the same people and rights as the development system | 
Services | Accept internal tokens | Unchanged. They verify tokens against the middleware’s keys, fetched through the gate | 
Path routing | nginx routes paths to services | Stays in nginx. One gateway runs in each environment as an ordinary component | 

### The API gateway

The nginx gateway does two jobs today: it exchanges tokens and it routes paths to services. With bento the two separate. The exchange is the shared service described above, and the routing stays in nginx, which runs once per environment as an ordinary component.

- Same routing as production. Service names resolve inside each environment’s network, so the gateway’s routing rules work unchanged in every environment.

- One entry point. The gateway is the component that declares expose. An environment has one application hostname, and services are reached through the gateway by path, as today.

- Testable. The gateway comes from its own repository like any component, so a tagged pull request can override it and a routing change is tested like any other change.

- One setting differs. The gateway calls the middleware at a configured address, reached through the gate, in place of running it locally.

- It authenticates for itself. The gateway’s expose entry says so, and the edge proxy then passes requests through without authenticating them a second time.

Once the token exchange has moved out, the gateway may be nothing more than nginx with a config file. For that case the descriptor only names the file:

```
component: gateway
nginx: .bento/nginx.conf        # or any other path in the repository
needs: { shared: [auth] }
expose: { name: app, auth: self }
```

- Real nginx, no image to build. Bento starts the standard nginx image, taken from the company registry like every other image, with the config from the branch. A routing change needs no pipeline run.

- Checked first. The config is tested with nginx itself before the gateway is replaced, so a typo stops the update and leaves the old gateway running.

- Follows its services. nginx looks up service addresses when it starts. Bento reloads it whenever a service behind it has been replaced.

- Own image still possible. A gateway with its own modules is described like any other component.

Alternative | Why it was not chosen | 
--- | --- | 
Path routing in bento’s edge proxy | Bento would have to copy what nginx does today, such as rewrites, headers, limits and WebSockets. Environments would stop matching production, and a routing change could not be tested | 
One shared nginx for all environments | A routing change in one branch would reach everyone, and the config would have to know every environment | 
Teaching bento’s edge proxy to run nginx configs | Reading the syntax is easy, behaving like nginx is not: location matching, rewrites, variables and modules follow nginx’s own processing order. Small differences would show up only after a merge. It would save one small container per environment. Bento reads nginx configs only for the import, where a directive it does not know becomes a question in the draft | 

Path routes in expose remain a possible later addition for platforms that have no gateway of their own.

### Request path

Every request enters the environment through its own gateway, which authenticates it against the shared middleware and then routes it by path.

![request path · authentication outside the environment](diagrams/request-path.png)


- The edge proxy routes the environment’s hostname to that environment’s gateway, through the runner and the gate.

- The gateway hands the request to the shared middleware, which it reaches through the gate under a fixed name. A browser without a session is sent to the middleware’s one fixed sign-in address and returns to the environment’s URL afterwards.

- The middleware answers with an internal token, and the gateway routes the request by path to a service in the same environment.

- The service verifies the internal token and reads the user, permissions and workspaces from it or from the shared service.

### Where the sign-in starts

The request path assumes that the middleware or the gateway runs the Entra ID sign-in. If the frontend does it in the browser, its redirect address is the environment’s own hostname, and Entra ID refuses addresses that are not registered.

Who starts the sign-in today | What it means for environments | 
--- | --- | 
The middleware or the gateway | Works as described, with one registered address | 
The frontend, in the browser | Either the sign-in moves to the middleware’s fixed address, or the middleware registers each environment’s address in Entra ID when bento tells it about a new environment, and removes it afterwards | 

This is tested by hand in phase 1, before anything is built on it.

### Rules

- One redirect address. Entra ID only redirects to addresses registered on the app, and Microsoft recommends one shared redirect address that carries the original location in the state parameter (Microsoft Learn: redirect URI restrictions). The middleware’s fixed address is that one, so a new environment needs no change in Entra ID.

- Checked return. After sign-in the middleware returns the browser only to a hostname under the environments’ base domain or, for local mode, to a .localhost address, which always means the person's own machine. So the sign-in cannot be used as an open redirect.

- Separate cookies. A session cookie is valid for one hostname only. Bento’s own dashboard lives outside the environments’ base domain, so no environment receives another environment’s session or bento’s.

- Where the Entra token ends. The gateway inside the environment receives the Entra token and has it exchanged. Services behind the gateway see only the internal token, as in production.

- Token scope is a later option. Branch code is trusted for now, so environments accept the same internal tokens as the development system. Tokens that name one environment can be added later if less trusted code ever runs here.

- Test jobs and agents. They cannot use a browser, so bento asks the middleware for a token for a test identity. Describe returns it.

- Local users and workspaces. On this platform users and workspaces live outside the environments, so they are simply there and bootstrap has nothing to do for identity. A platform that keeps users or workspaces inside each environment creates them in its bootstrap or seed stage, with no change to bento.

- One interface. For hostnames whose component does not authenticate for itself, the edge proxy talks to an Authenticator. The call to this middleware is the first implementation, and a built-in OpenID Connect sign-in serves platforms that have no such middleware. Bento’s own dashboard and API use the same authenticator.

### What the middleware has to provide

Need | Why | 
--- | --- | 
An endpoint that a gateway or the edge proxy can call to authenticate a request | The exchange runs once and is called from each environment’s gateway | 
A token for a test identity without a browser | Test jobs and agents verify features end to end | 
Its public keys under a fixed address | Services in every environment verify tokens the same way | 
Permission to return the browser to a .localhost address | Developers sign in to a local environment. Needed for local mode only | 

The endpoint and the public keys probably exist already in some form. The token for a test identity and the return to a local address are the two possible changes to the middleware, and both are listed as open questions.

## Sandboxing

Every environment is treated as untrusted code. Anyone who can push a branch, a person or an agent, runs code inside one, so an environment gets no access that was not explicitly given to it.

### What an environment might try

Attempt | What stops it | 
--- | --- | 
Reach another environment's services | Each project network is internal. There is no route between environments | 
Read another environment's data | Per-environment users on every shared server, limited to their own databases and vhost | 
Reach the host, the control API or the company network | The only way out of the project network is the gate, which forwards to a fixed list | 
Call arbitrary hosts on the internet | Outbound calls pass the gate's allowlist. Everything else is refused and logged | 
Break out of its container | Hardened container settings on every container, and an optional sandbox runtime | 
Exhaust the server | Memory, CPU, process-count and log-size limits on every container | 
Read secrets it was not given | Values are scoped per component, injected at start and redacted from logs | 
Run an unknown image | Only images from the company registry run, referenced by digest | 

### The gate

Each environment gets one extra container, the gate, started from the bento binary. It is the only container attached to both the environment's internal network and the outside, so every connection in or out passes through it.

![environment gate · one way in, two ways out](diagrams/environment-gate.png)

The services have no network path of their own to anything outside. Without its gate an environment is fully isolated.

Direction | What the gate allows | 
--- | --- | 
In | Streams from the runner to services that declare expose. The gate listens on one loopback port of its host | 
To the shared servers | TCP to PostgreSQL, MongoDB, ClickHouse and RabbitMQ, reachable inside the environment under the fixed names postgres, mongodb, clickhouse and rabbitmq | 
Out | HTTP and HTTPS to the hosts listed under egress in a descriptor | 
To shared services | The shared services a descriptor names under its needs, such as the authentication service, each under a fixed name | 

- No credentials. The gate forwards connections and holds no credentials of databases or services. Its only secret is the key of its own tunnel, on a host without the shared servers. Database access still needs the environment's own login.

- Proxy variables. Services receive the standard proxy variables that point at the gate, with every name inside the environment and every shared server listed as an exception, so calls between services stay direct. A client that ignores the variables cannot connect out at all, which fails safe.

- Other protocols. An outbound connection that is not HTTP is declared in egress with host and port and forwarded as plain TCP.

- No detours inside. The gate resolves outbound names itself and refuses private and loopback addresses, unless an admin has allowed that host. An allowed name that suddenly points into the company network therefore leads nowhere.

- Cost. One small process per environment, counted in its memory size.

### Container hardening

The renderer applies these settings to every container, including jobs. Except where noted, a descriptor cannot turn them off.

- No privileged mode, every Linux capability dropped, and no gaining of new privileges. A descriptor can ask for capabilities from a short permitted list, such as switching to another user at start. Whoever may switch also gets KILL, which reaches only its own container: without it, a stop would not reach the program and would cut it off.

- No host network, process or IPC namespace, no devices and no access to the Docker socket.

- No bind mounts from the host. Only named volumes that belong to the project.

- A read-only root filesystem with an in-memory temp directory. A descriptor names further writable paths, which are mounted in memory. As a last resort it can opt the component out, and the plan shows it.

- Memory, CPU and process-count limits, and a cap on log size.

- User-namespace remapping on the Docker daemon, so root inside a container is an unprivileged user on the host.

- Optionally a sandbox runtime such as gVisor, set per runner, for hosts that run less trusted work.

Official database images need more rights than this to start in dedicated mode. Those exceptions stand in the platform team’s dependency entries, never in a component’s descriptor.

### Images and jobs

- Registry only. A component's image must come from the configured registry and is pinned by digest when the revision is resolved.

- Job overrides. A job's image override follows the same rule, so an agent cannot run an arbitrary image.

- The gate’s image. The runner builds it from its own binary, so it always matches the runner’s version. It is the one image that does not come from the registry.

- Descriptor allowlist. The descriptor's compose block accepts a fixed list of fields. A field outside it fails the plan with sandbox_violation.

### Access to environment URLs

- Signed-in by default. A request through the edge proxy is authenticated by the shared authentication service, or carries a bento API token, before it reaches the environment.

- Public paths are declared. A descriptor can mark single paths as public, for example a webhook receiver. The plan lists them. A component can also be declared as authenticating for itself, as the API gateway does on this platform.

### Review inside the preview

A page of an environment carries a small bar. It names the environment and its open pull requests, and lets a reviewer point at an element and comment on it. The comment appears on the pull request with the address of the page, the element, the commit that ran, the size of the window and, if the reviewer adds one, a screenshot.

- How it gets there. The edge proxy appends one script to HTML pages that a person opens in a browser. Requests of programs and agents, frames, downloads, and everything else pass unchanged. So does a page for a browser that a test controls: the script does nothing there.

- Where the comment is written. In a window of Bento, on Bento’s own hostname. The page runs branch code, which could otherwise write comments in the name of whoever opens it. The bar only opens that window and says which element was chosen.

- What the page can influence. The path and the name of the element. Both are shown before sending and are written as plain text. The rest of the address, the pull request and the commit come from the store.

- Whose name. Azure DevOps shows the owner of the token as the author, so the comment begins with the name of the person and quotes their words. A quoted command is not carried out.

- Rights. Everybody who is signed in may comment on every environment, as they could on the pull request. An agent may only on its own ones. The titles of the pull requests are shown to signed-in people only, also where a component authenticates for itself.

- Content policy. The bar never changes the policy of a page, because the policy is part of what is tested. It uses the nonce of the page if there is one. A policy that forbids the script leaves the page without the bar.

### The control plane

- Control process. Runs as an unprivileged user, has no Docker access, and is the only part that listens on the network.

- Runner. Has Docker access and listens on nothing. It acts only on messages from the control process it is joined to.

- Agents. An agent's token covers the environments it created. It never receives infrastructure credentials.

### Copies of volumes

A volume holds what branch code wrote, and it travels between hosts and to the bucket. Each part of the way distrusts the one before.

- Only the control process asks. Volumes are read and written on its request alone. A runner cannot ask for one, and no runner connects to another.

- Only own volumes. A runner touches a volume only when its labels name this installation and that project. It never reads one that is in use, because the copy would be incomplete.

- No program runs. The runner copies through a container that is created without a network and never started, so nothing inside the volume or its image can act.

- The archive is checked where it arrives. The runner refuses names and hard links that lead outside the volume, and devices. It takes away the bits that let a program run as somebody else, and all extended attributes except those of users.

- Limits. capacity.max_volume, 50 GB by default, bounds each copy on the control process, so that a host in the wrong hands cannot fill other disks. A runner stops before its own disk is full.

- All or nothing. A copy that breaks off is removed, so that half a volume never looks like a whole one.

- Sealed in the bucket. Each saved volume is encrypted with AES-256-GCM under a random key of its own, before it leaves the control process. The seal also covers which copy and which server it belongs to, and its end. A changed, shortened or exchanged file is refused. The key lies in the secret store, so it needs the key file and follows a change of that key.

- Deleted for good. Deleting saved data also deletes its key. What is left of the file, for example in a backup of the bucket, cannot be read any more. A daily check deletes files without a record. A note in the bucket keeps a restore from offering deleted data again.

- One valid copy. After a restore from an older snapshot, the store may name a host that the environment has left. Bento starts an environment then only when every host has reported or counts as lost. It removes the other copy, or replaces the credentials when it cannot reach it.

- People only. Agents and pipelines cannot move environments. Every move and every copy is in the history with who asked for it.

### What the sandbox does not cover

Containers share the host's kernel, so a kernel vulnerability can defeat container isolation; the sandbox runtime option narrows that risk. The shared database servers are a shared surface as well: an engine flaw that is exploitable with a valid login could cross environments. Dedicated mode avoids that for sensitive work.

On this platform branch code is trusted for now. Two protections are therefore left out on purpose: internal tokens are not tied to one environment, and requests reach an environment’s gateway before they are authenticated. The network isolation, the hardening and the secret handling stay in place either way.

## Secrets and config delivery

No secret is written in readable form to a Compose file, a log or the S3 bucket. Env files are replaced by values that the runner injects when a container starts. One readable copy remains: Docker keeps a container’s environment in its own data directory, which only root can read.

### Three parts

Part | Design | Status | 
--- | --- | --- | 
Contract: which variables a component needs | A committed .env.schema file in each repository, in the format that Varlock uses. It declares every variable with its type, whether it is required and whether it is sensitive | Decided | 
Store: where values live | A SecretSource interface. The built-in implementation keeps values encrypted in the SQLite file, with the key in a separate file | Decided | 
Delivery: how values reach a container | The control service sends values to the runner over their connection, and the runner hands them to Docker in memory at container start | Decided | 

### Where Varlock fits

Varlock is a command-line tool and library built around the .env.schema file. The schema is committed because it holds no secret values, so people and agents can read what a component needs without seeing any value.

- Use it for the contract. The schema replaces guesswork about a component's config. bento lint checks that every required variable is covered by a static value, a generated value in the descriptor's config block or a named secret.

- Sensitivity drives handling. A variable marked sensitive in the schema is stored encrypted, never shown in a plan and redacted from logs.

- It is not the store. Varlock resolves values from an external provider and injects them into a process with varlock run. It does not keep secrets itself, so the store above is still needed.

- Not needed for delivery here. Inside an environment the orchestrator already knows every value and injects it. Developers can use Varlock on their own machines against the same schema.

- To validate. Starting services under varlock run inside the container would add type checks at start and Varlock's own log redaction. It needs the Varlock binary in every image, so it is an open question, not part of the design.

### Kinds of secret

Kind | Created by | Reaches | 
--- | --- | --- | 
Generated credentials: database users, vhost users, bootstrap credentials | The orchestrator, per environment | The components of that one environment. Deleted at teardown | 
Generated values: a session secret, an encryption key, a password between two components. Written as {{ generated.NAME }} | The orchestrator, per environment | The components of that one environment that name it. Kept over redeploys, replaced by a data reset, deleted at teardown | 
Named secrets, the same in every environment: sandbox keys for payment or email providers | An admin, with bento secret set or in the dashboard | Only components that an admin has granted that name. Asking for it in the repository is not enough | 
Infrastructure credentials: admin logins of the shared servers, registry, S3, Git host token | Install-time config, from files or environment variables | The control process, except for the read-only registry login and the alert address, which runners need too. Never an environment, a runner's disk or an agent | 

### Rules

- Encrypted at rest. Values are encrypted before they reach SQLite, so the snapshots in S3 hold ciphertext only. A restore needs both the snapshot and the key file.

- Key file. The key lives outside the data directory and never enters a snapshot. The operator backs it up separately.

- Changing the key. sudo bento secret rotate-key on the server encrypts every stored value with a new key. The control service is away for some seconds, and environments keep running. The key file holds both keys until the database has changed, so a crash at any point leaves a working installation, and running the command again finishes the change. The old key is kept beside the file, because snapshots from before need it: to restore one, add the old key to the key file as a second line. A new key protects what is stored from then on. Whoever has the old key and an old copy of the database can still read the values in it, so after a leak the secrets themselves are changed too.

- Injection. The Compose file lists variable names. The runner supplies the values through the environment of its docker compose call. Docker stores them with the container, which is also what lets it restart containers after a reboot. The disk that holds Docker's data directory is encrypted for that reason.

- Least privilege. A component receives the variables its schema declares and nothing else.

- Redaction. The runner replaces every sensitive value it injected in captured logs before they are stored or returned, including the URL-encoded and Base64 forms. After a restart it reads the values back from Docker, so redaction never pauses. Generated passwords are long and random; a named secret shorter than eight characters is refused, because replacing it would garble ordinary text.

- Write-only API. Named secrets can be set, listed by name and deleted. No API call, tool or dashboard view returns a value.

- Missing or refused. The list also names secrets that the catalog uses and nobody has set, which components use each one, which of those have no grant, and the environments that run with it. So a gap shows before an environment fails, and deleting says what stops working.

- Same or own. A value that has to match something outside, such as the client secret of a sign-in provider, is a named secret: {{ secret.NAME }}. A value that only the environment itself has to agree on is generated: {{ generated.NAME }} is 40 random characters, and {{ generated.NAME.base64 }} is a key of 32 bytes in Base64. Components that use the same name get the same value, and nobody has to set it.

- Rotation. Generated credentials are replaced on every data reset. Changing a named secret redeploys the components that use it. Value and grants can be changed apart from each other.

- Replaceable store. An external secret manager can take the place of the built-in store behind SecretSource without touching delivery.

## API and agent interface

One HTTP API serves the dashboard, the CLI and AI agents. Agents reach it through the built-in MCP server, a small set of tools that call the same API. Nothing an agent does bypasses identity, rights or the audit log.

### Operations

Operation | Effect | Destructive | 
--- | --- | --- | 
List pull requests | Returns the open pull requests of every repository in the catalog, with the environment each one is in | No | 
Create environment | Creates an environment from a list of overrides, of pull requests, or both. The name is optional and is derived from the branch names when left out. Repeating the call with the same name and content changes nothing | No | 
Join, leave | Adds an open pull request to an environment or takes it out | No | 
Update overrides | Adds, changes, pins or removes overrides and dependency modes | Only when a mode changes | 
Plan | Returns the steps, recreated containers, data effects and memory need of a change without applying it | No | 
Describe | Returns state, revision, per-component status, URLs and bootstrap credentials | No | 
Wait | Blocks until the environment is ready or failed at the commits the caller names, or a timeout passes | No | 
Events | Streams state changes for one environment or all | No | 
Logs | Returns log lines for one component by time window or line count, from the current container instance or any earlier one | No | 
Run job | Runs a catalog job inside the environment, optionally with an image override | No | 
Test report | Returns the test cases of one job run, each compared with main and with the other run of the same verdict | No | 
Report file | Returns one file of a job’s report, such as a screenshot | No | 
Test again | Forgets the verdict on the newest revision and runs its tests again. Whoever may run a job may do this | No | 
Redeploy | Recreates one component or all on the current revision | No | 
Refresh baseline | Moves the baseline to the latest verified baseline | No | 
Stop, start | Stops or starts the containers, keeps the data | No | 
Reset data | Drops and recreates databases and vhost, empty or from saved data, then runs migrate, bootstrap and seed | Yes | 
Save data | Copies the PostgreSQL databases and the dedicated servers under a name, for others to start with. The services stop meanwhile | No | 
Move | Moves the environment to another host with its data. It is away for a short time. Only for people, in the API, the command line and the dashboard | No | 
Saved data | Lists the copies with size, origin and the environments that use them, or deletes one | Deleting | 
Comment on a preview | Writes what a reviewer says about a page on one of its open pull requests. Only in the API and the dashboard, because agents comment on the Git host themselves | No | 
Extend lifetime | Moves the expiry | No | 
Destroy | Removes containers, routes, databases and vhost | Yes | 
Catalog and schema | Lists components, their kinds and what can be overridden | No | 

### Properties that make it usable by agents

- Declarative and idempotent. A caller states the result it wants. Retrying after a timeout is always safe.

- Plan before apply. Every changing operation accepts a dry-run flag and returns the same plan the reconciler would execute.

- Structured state. Every status carries a state, the failing step, a reason code from a fixed list and suggested next actions.

- No polling loops. Wait and the event stream replace sleep-and-retry.

- Wait for what was pushed. Bento can take a minute to notice a push. A caller that pushes and then waits names the commits it expects, so it is not told “ready” about the previous revision. bento up does this by itself.

- Bounded output. Logs and job results are returned in limited, addressable pieces, so they fit in an agent's working context.

- Discoverable. The catalog and the API schema are queryable, so an agent can find components and valid overrides without prior knowledge.

### The MCP server

MCP, the Model Context Protocol, is the common way for coding agents to use outside tools. Bento’s MCP server is part of the control service, so there is nothing extra to install. It offers fourteen tools, one per task an agent has, instead of one per API operation.

Tool | What it does | Destructive | 
--- | --- | --- | 
list_components | Lists the catalog and what can be overridden | No | 
list_environments | Lists environments with state, creator and branches | No | 
list_pull_requests | Lists the open pull requests with branch, author, components and environment | No | 
start_environment | Creates an environment from a list of branches or pull requests, changes an existing one or starts a stopped one, then waits for the result. With plan_only it returns the plan and changes nothing | Only when a dependency mode changes | 
get_environment | Returns state, failing step, next actions, URLs, the test login and the verdict of the tests with the failed cases. Can wait for named commits and for the verdict | No | 
read_logs | Returns a limited piece of one component’s log | No | 
run_job | Runs a catalog job, such as the end-to-end tests, and returns its result. Also reads a text file from the report of a run | No | 
run_tests | Runs the tests of the newest revision again | No | 
redeploy | Recreates one component or all, on request with a refreshed baseline | No | 
extend_environment | Moves the expiry, up to the agent limit | No | 
list_saved_data | Lists the saved copies that an environment can start with | No | 
save_data | Saves the PostgreSQL databases and dedicated servers of an environment under a name | No | 
reset_data | Rebuilds the environment’s databases and vhost, empty or from saved data | Yes, needs confirm | 
destroy_environment | Removes the environment | Yes, needs confirm | 

There are two ways to connect:

- Over the network. The address is the dashboard’s own hostname followed by /mcp, using MCP’s Streamable HTTP transport. The agent sends its own token. This suits agents that run on a server or in a pipeline.

- On a developer’s machine. The agent starts bento mcp, which offers the same tools locally. It uses the person’s bento login to get a short-lived agent token, so no token is copied into a config file.

Rules for both:

- An agent stays an agent. With bento mcp the agent does not get the person’s own rights. It changes only environments it created, under the limits for agents. People can manage those environments too.

- Waiting is limited per call. A call waits up to one minute, then returns the current state, and the agent calls again. If the connection drops, the environment keeps building and repeating the call is safe.

- Admin work stays out. Moving environments, granting secrets and changing hosts, limits or the central catalog are not offered as tools. An agent’s token is refused for them in the API as well.

- Logs are data. Branch code writes the logs, so the tools return them marked as program output, never as instructions.

- Official Go library. The server is built on the MCP Go SDK, which speaks the current protocol version and older ones.

### Status of a failed environment

```
{
  "name": "checkout-v2",
  "state": "failed",
  "revision": 7,
  "step": "migrate",
  "reason": "job_exit_nonzero",
  "message": "migrator exited with code 1",
  "components": {
    "migrator": { "state": "failed", "commit": "91ab03d", "exit_code": 1 },
    "api":      { "state": "pending", "commit": "4f9c2e1" }
  },
  "logs": "/environments/checkout-v2/logs?component=migrator&tail=200",
  "next_actions": ["read-logs", "redeploy", "reset-data"]
}
```

### Verifying a feature end to end

- Create. The agent pushes its branches and creates an environment with those overrides, or tags its pull requests.

- Wait. One call, naming the pushed commits, returns when the environment is ready or failed at those commits.

- Diagnose. On failure the agent reads the step, reason and log excerpt, pushes a fix, and the automatic redeploy picks it up.

- Verify. Jobs with verify run by themselves, and the agent waits for their verdict. It can run any other job inside the environment, or call the environment's URLs directly with the bootstrap credentials from describe.

- Inspect. For a failing test it reads the text files that the test left, and the logs of the involved components for the test's time window. It gets the names of pictures, not the pictures.

- Report. The result and the environment URL are posted on the pull requests through the provider adapter.

- Clean up. The agent destroys the environment, or the lifetime policy does.

Every environment accepts all development users through the shared authentication service, and describe returns a token for a test identity. Test jobs create any further data they need through the platform's own APIs, unless a seed set provides it.

### Job results

A job run returns its exit code, duration, a log reference and an optional machine-readable report that the job writes to a known path. In place of a report that is too large or cannot be read there is a text that says so. Reports and logs are stored in the S3 bucket, so they stay available after the environment is destroyed. The end-to-end suite is registered once as a catalog job with stage: on-demand.

### The verdict on a revision

A job with verify runs by itself in every environment except main, once for each revision, as soon as that revision is ready. Bento reads its JUnit report, compares each test case with main by class and name, and reports the result as a second status on the pull requests. It is called tests, next to environment.

```
component: e2e
kind: job
stage: on-demand
verify:
  when: ready            # the only value for now
  covers: [api, worker]  # optional
```

- Which jobs run. Without covers, always. With it, when one of the components it names, or the job itself, comes from a branch in this environment. It does not ask what changed since the last revision: a push to something else must not turn a red result green. A name that the catalog does not know is a warning.

- At most two runs. A failure that could block makes the job run once more. Jobs of one environment run one after another, and at most two environments are tested at once on each host.

Case here | Case on main | Verdict | Blocks | 
--- | --- | --- | --- | 
Failed in both runs | Passed | Broken | Yes | 
Failed in both runs | Not known | Broken, marked as new | Yes | 
Failed in one run | Passed or not known | Flaky | No | 
Failed | Failed | Already broken on main | No | 
Not in the report | Passed or failed | Counted as missing | No | 

- The whole job. A report that is missing or is not JUnit stands for one case, which the exit code decides. A timeout, or an exit code other than 0 without a failed case, adds such a case.

- Could not run. A run without an exit code, because the host was lost or the image is missing, says nothing about the code. Bento tries again after one minute and after five. After the third time the verdict is that the job could not run, which blocks and says why.

- Without main. Until main has been tested, every case counts as new, and the summary says that there is nothing to compare with yet.

- Pending comes first. A push turns the status to pending until there is a verdict on that commit. It is also pending while the environment is queued, failed or degraded. An environment without such a job gets no status. One that a pull request had before becomes “not applicable” when the pull request leaves the environment, or is closed before its tests ended. A verdict that was reached stays.

- In the comment. The kept comment lists broken cases first, with the first line of their message, then flaky ones and those already broken on main. The list is short, and names and messages appear only as code, because a branch controls them. It links to the environment’s page for logs and screenshots, and uploads no picture to the Git host.

- Again. /bento test, bento test, the API and the tool run_tests forget the verdict and test the same revision again.

- It survives a restart. The verdict and the runs it stands on are in the store. A control service that starts again goes on from there, and repeats at most the run that it lost.

### Evidence of a failed test

A job may leave more files in its report directory than the JUnit file: screenshots, answers, traces. The runner packs them into one report, up to 4 MiB in all.

- Tests that run in several browsers. Playwright gives a test the same class and name in each of its projects and names the project only in `hostname` of the suite. Bento puts it before the class then, as in `[firefox] cart.spec.ts`. Other tools write the machine there, which is a new one in every container, so it counts only when the same case is in the report under two of them.
- Which file belongs to which case. The mark `[[ATTACHMENT|path]]` in the output of a case, which Playwright and others write. The path was valid in the container, so Bento looks for a file of the report with the same end. A path that could mean several files means none. Files that no case names are listed with their run. The verdict keeps names only, a limited number of them.

- One file at a time. The API, the command line and the tool run_job return one file by its name, to whoever may read the report. The name is only compared with those in the report, so it cannot lead anywhere else.

- Never as a page. A branch controls these files, and the dashboard’s hostname holds the sessions of people. Only a PNG, JPEG, GIF or WebP, recognised by its content, is sent as a picture. Everything else, also HTML and SVG, is a download that no browser may run. The dashboard shows a text as plain text.

- On the page of the environment. The section Tests shows the state, the jobs with broken cases first, each with its message, pictures, files and log, then what is flaky or already broken on main. A case opens in the report of its run. The list of environments has a short mark for running, passed and failed.

### The report of a run

Every job run that has ended, automatic or not, has a page that shows its JUnit report case by case. It has an address of its own, and so has each case in it, with the filter and the search, so people can send each other a link. The report itself stays available as a download.

- Facts, not verdicts. The page says what the case did here, what it did in the latest good check of main, and what it did in the other run when the run belongs to a verdict. The words broken and flaky need all runs of a verdict, so only the section Tests uses broken, and the page calls a case flaky only when the two runs disagree.

- Times. A case is slower when it passed here and on main, and took at least one second longer and at least one and a half times as long. Times change no verdict. A time that is missing, negative or absurd is unknown. The check of main keeps the time of each case; results from before that have none, and then nothing is compared.

- Without a report. The page says whether the job wrote none, whether it was not JUnit, or whether it is no longer stored, and shows the exit code and the problem of the run. An exit code other than 0 without a failed case is said as well.

- Bounds. A report shows at most 10,000 cases and an answer of limited size. Failed cases get their share first. When something is left out, the page says so and points to the download.

- Untrusted. A branch writes the report, so every text of it is shown as text. A HTML report inside it is a download like any other file.

## Identity, rights and guardrails

Every caller has its own identity. People share all environments: whoever can sign in may do everything with each of them. An agent changes only environments it created and reads the others.

### Identities

Identity | Authenticates with | Can do | 
--- | --- | --- | 
Person | Entra ID sign-in, or a password of Bento's own when no provider is connected | Everything with every environment | 
Agent | A token issued per agent, linked to a responsible person or team. bento mcp gets a short-lived one through the person’s login | Everything with environments it created; read the others | 
Pipeline | A token per repository | Post image hints for its own repository only | 
Host runner | A token per host | Receive projects for its host, report state | 
Admin | Like a person, with the admin role from the provider, from auth.admins in the config, or from another admin | Everything, plus hosts, people, secrets, versions and the catalog's dependency entries | 

### People

Admins see everyone who may use Bento, with role, state, environments, agents and the time they were last seen.

- Without a provider. An admin adds a person and sends them a link, which works once and for seven days. The person chooses a password of at least 12 characters. Bento sends no mail. A forgotten password needs a new link; an admin who is locked out gets one on the server with bento admin-link.

- With a provider. Everyone the provider lets through is added at the first sign-in. A switch admits only people on the list. The admin role from the provider counts only as long as Bento signs people in through one.

- At once. Every request reads the person's record, so taking a role away, blocking or removing counts for sessions that are open already. Blocking stops the person's agents too. Removing deletes their sessions and the tokens of their agents; their environments stay.

- No lock-out. Nobody can block, demote or remove themselves, and what auth.admins names can only be changed there. So one admin always remains. An admin role from the sign-in provider can only be taken away at the provider.

### Rights in an environment

Who | May | 
--- | --- | 
People | Everything with every environment: redeploy, change overrides, roll back, reset data, move, extend and destroy it | 
An agent | The same except moving, but only with environments it created. It reads the status, logs and history of the others, without the test login | 
Admins | The same as other people, and also change the environment main, which bento keeps for itself | 

An environment is shared work, and usually one pull request brings a branch, so nobody has to ask its creator before they can go on. What protects the work of others:

- A confirmation that names them. Reset data, destroy and a rollback that deletes data ask first, and say who else has work in the environment.

- A history. Every change is recorded with who made it.

- A creator. Bento records who created an environment; for a tag, that is the author of the first tagged pull request. It gives no further rights. It decides which defaults and idle limit apply, and who hears about it.

Messages about an environment go to everybody with work in it: its creator, or the person behind the agent that created it, the authors of its pull requests, and whoever added a branch by hand.

### Limits

The numbers below are proposed starting values.

Limit | People | Agents | 
--- | --- | --- | 
Default lifetime of an environment created through the API | 72 hours | 8 hours | 
Longest lifetime after extension | 14 days | 24 hours | 
Idle time before automatic stop | 4 hours | 1 hour | 
Changes per minute | 30 | 10 | 

Nobody has a limit on the number of environments. The platform caps running environments at the number in the config, or derives the cap from memory. A request beyond free capacity is queued with a position instead of rejected, and idle environments are stopped first to make room.

### Guardrails

- Destructive actions are explicit. Destroy and reset data need a confirm flag, and the plan shows what is lost. Agents may use both on their own environments without human approval.

- Blast radius. Per-environment database users and vhost users cannot reach other environments. Agents receive only their environment's bootstrap credentials, never the shared servers' admin credentials.

- Webhooks are untrusted. A webhook can only trigger a poll. It never carries data the system acts on.

- Audit. Every revision, job run and destructive action is recorded with actor, time and cause, and is visible in the dashboard.

- Rate limits. Create and redeploy are rate limited per identity, so a looping agent cannot starve the reconciler.

## Capacity and scaling

At 10 to 25 environments the limit is host memory, not control-plane throughput. Sharing the stateful servers is what makes 25 environments affordable.

### Memory estimate

A full environment with its own databases needs 8 to 16 GB. The split between databases and stateless services has not been measured; the shared row assumes services are half of the footprint.

Mode | Per environment | 25 environments | 
--- | --- | --- | 
Dedicated everything | 8 to 16 GB | 200 to 400 GB | 
Shared servers (assumed half) | 4 to 8 GB | 100 to 200 GB, plus the shared servers once | 

With 20% headroom the services need 48 to 96 GB for 10 environments and 120 to 240 GB for 25. Allowing an assumed 32 GB for the shared servers and the orchestrator, a single server needs 80 to 128 GB for 10 environments and 152 to 272 GB for 25. The same total can instead be split across several smaller hosts.

On today’s platform, with about 4 of its 20 containers being the shared servers, an environment runs about 16 containers, so 25 environments are about 400 containers across the pool.

### Limits in the control plane

Memory and CPU limits are defined in one place, the orchestrator’s config, and not in each repository. The operator who owns the server decides how it is divided.

```
limits:
  defaults:   { reserve: 256m, memory: 512m, cpus: 1 }
  components:
    api:      { reserve: 512m, memory: 768m }
    frontend: { reserve: 128m, memory: 256m }
    worker:   { reserve: 256m, memory: 512m, cpus: 2 }
    migrator: { memory: 1g }
  gate:       { reserve: 32m, memory: 64m }
  learn: true               # count measured memory where no reserve is set
capacity:
  system_reserve: 8g        # operating system and orchestrator
  shared_servers: 24g       # PostgreSQL, MongoDB, ClickHouse, RabbitMQ
  max_environments: auto    # or a fixed number
  overcommit: 3             # sum of limits, as a multiple of free memory
  max_volume: 50g           # largest data of a dedicated server that is copied
  balance: true             # move environments away from busy hosts
```

- Reserve and limit. reserve is what placement counts for a component. memory is the hard limit Docker enforces, and caps reserve. Separating them keeps placement from overcounting, because limits are sized for peaks.

- Overcommit. Limits may add up to more than the host has, because not every service peaks at once. The factor bounds that. If memory still runs out, environment containers are ended first; the shared servers, the runner and the control process are protected.

- Defaults. A component that is not listed gets the defaults, so a new repository works without a config change.

- Capacity. With max_environments: auto the cap follows from the hosts’ memory, the reserves and the sum of reservations per environment.

- No restart. The limits section is reloaded while the orchestrator runs. New values apply the next time a container starts, and a plan shows the change.

- Visible. The dashboard’s capacity view shows each component’s reservation, limit and measured use side by side, which is how the numbers get tuned.

### Learned reservations

Nobody tunes a default. Runners report the memory of every container anyway, so placement uses it.

- What is learned. One sample a minute of every running container except those that sleep, kept per component for 7 days, over all environments. The learned reservation is what 95 percent of the samples stay within, plus 10 percent, rounded up to 16 MiB. It is at least 32 MiB and never above the component’s limit.

- When it counts. After a component was seen running in 60 separate minutes, and only if limits.components names no reserve for it. A reserve that an admin wrote always wins. The gate and dedicated servers keep their configured sizes.

- What it changes. Only the size that placement counts. The container’s own settings stay as configured, so learning never restarts a container and never starts a run. A running environment gets its new size with its next change.

- When use grows. An environment that runs and has no room for its larger size keeps the old one, instead of waiting for memory or moving. The larger size counts at its next start.

- What it does not change. Limits are never learned, and their sum still has to fit within the overcommit factor. The factor is 3 by default, so that learned reservations decide what fits. With a factor of 1.5 the default limits, twice the default reserve, would fill a host first, and learning would not make room for a single environment.

- Visible. The capacity view and bento host ls show the learned value beside the configured one, and which of them counts. For a configured reserve that is more than 1.5 times too high or too low they suggest the learned value.

- Switch. limits.learn: false goes back to the configured values. The learned ones are still shown. Local mode always uses the configured ones.

### What keeps usage below the worst case

- Idle stop. Stopped environments hold no memory. 25 existing environments are rarely 25 active ones.

- Sleeping components. In an environment that is in use, the services that nobody calls hold no memory where their descriptor allows it. A door remains, which counts with 16 MiB and took about 6.5 MiB in a test.

- Mandatory memory limits. Every container gets a limit from the orchestrator’s config, with a default for components that are not listed. Placement counts reservations and keeps the sum of all limits within the overcommit factor.

- Queueing. When the pool is full, new environments wait instead of degrading the running ones.

### How each part scales

Part | Scales by | Note | 
--- | --- | --- | 
Docker hosts | Adding a host with a runner | The runner registers itself; placement uses it at once | 
Control service | Not needed at this size | One process handles 25 environments with ease. A second instance would first need the store moved to a database server | 
PostgreSQL | Connection limits per role, small pools in service config | Total connections grow with environments × services × pool size. A pooler is the next step if limits are hit | 
ClickHouse | Memory and concurrency limits per user | One heavy query must not starve other environments | 
MongoDB and RabbitMQ | Server size | 25 small databases and 25 vhosts are well within one server | 
Registry and image cache | Retention rules and runner pruning | Images of open pull request branches must be kept | 

### First measurement

Bento measures the memory use of each service by itself and learns its reservation. Look at the capacity view after a normal test run and set the hard limits and the overcommit factor in the orchestrator’s config from it. That replaces the assumed split and fixes the size of the host pool.

## Observability

The orchestrator reports its own health, exposes metrics and sends its own alerts, and the control process and runners watch each other. Container logs are captured continuously, so they outlive the container that wrote them.

### Health

Endpoint | Answers | 
--- | --- | 
/healthz | The process is running and its main loops are making progress | 
/readyz | The store is open, at least one runner is connected, every shared server passes its check and the last snapshot is recent. A failing check is named in the response | 

Both the control process and each runner report to the systemd watchdog, so a hung process is restarted, not only a crashed one.

### Metrics

The control process serves /metrics in the Prometheus text format. Nothing has to scrape it for alerts to work.

- Environments by state, queue length and time spent waiting.

- The time from the creation of a revision until it is ready for the first time, which is the whole wait after a push. A revision that was created while its environment was stopped does not count.

- Reconcile runs, their duration and their failures by step and reason code.

- Memory per runner: total, reserved and in use.

- Intake: time since the last successful poll per repository, and failed registry checks.

- Snapshots: age of the last successful upload.

- Proxy: requests and errors per environment.

- Runner connections, heartbeats and versions.

### Alerts

Alert rules are built in and need no monitoring system. Notifications go to a chat webhook and to email, configured once in the config file. Without a channel an alert is only on the System page. It is sent once a channel exists, if it still holds then.

Condition | Raised by | Sent to | 
--- | --- | --- | 
Control process unreachable for 2 minutes | Every runner | Operators | 
Runner silent for 3 minutes | Control process | Operators | 
Last snapshot older than 30 minutes | Control process | Operators | 
Git host or registry unreachable for 10 minutes | Control process | Operators | 
A shared server fails its check | Control process | Operators | 
Free capacity below 10%, or a queued environment waiting over 30 minutes | Control process | Operators | 
Environment failed, or degraded for 15 minutes | Control process | The people with work in the environment | 
Git host token rejected, or expiring within 14 days | Control process | Operators | 
The certificate in use ends within 14 days | Control process | Operators | 
Free disk below 15% on a Docker host or a shared server | Control process | Operators | 
The newest main images do not pass as a baseline | Control process | Operators | 
The orphan sweep stopped itself | Control process | Operators | 

Because the control process and the runners are separate processes, each can report the other's failure. One case remains: when a single server is down entirely, nothing on it can alert. For that, the control process can send a heartbeat to an external URL every minute, and the missing heartbeat raises the alarm there.

### Logs

- Orchestrator logs. Structured lines in the system journal, each with environment, revision and step, so one environment's history can be filtered out.

- Captured, not fetched. The runner follows the output of every container from its first line. It redacts secrets, keeps the result on local disk and streams it to the control process, which writes it to the bucket in chunks.

- Drained before removal. Compose deletes a container when it replaces it, and its log with it. The runner therefore stops the old container, reads its output to the end, and only then lets Compose replace it. After its own restart it continues from the last line it stored.

- Container instances. Every container start is an instance, identified by environment, component and revision. Replacing a container closes its instance, and its logs stay readable.

- Failed updates. The status of a failed update links to the logs of the instance that failed and of the one it replaced.

- Reading. The logs operation takes a component and, optionally, a revision or instance. Without one it returns the current instance.

- Retention. A runner keeps seven days locally, within a size cap. The bucket keeps logs until 30 days after the environment is destroyed.

- Control outage. While the control process is unreachable, runners keep capturing to local disk and catch up afterwards.

### Events

Every state change of an environment is stored as an event with its cause. The dashboard's timeline, the event stream and the audit view read the same records.

## Failure handling and cleanup

A failure stops the plan at the failing step, records why, and leaves everything already running untouched. Nothing is rolled back automatically, because the next reconcile continues from the same step once the cause is fixed.

### Failures

Failure | Detected by | Behaviour | 
--- | --- | --- | 
Image never arrives | Resolver timeout | Environment fails with image_timeout. A redeploy or a new commit resumes it | 
Migrator exits non-zero | Runner state report | Plan stops before services start. On an update, services keep running on the old revision, but the databases may be migrated halfway. A fixed migration or a data reset resolves it | 
Service never becomes healthy | Health timeout | Environment fails with health_timeout and names the service. Other services stay up for inspection | 
Service crashes after ready | Runner state report | Environment becomes degraded. Docker restarts the container; the state clears by itself | 
Service does not wake up | Health timeout of its door | Waiting callers get a 503 with the reason. The environment becomes degraded and names the service | 
Runner is away while a service sleeps | The door | Requests wait up to five minutes for the runner, then get a 503 | 
Runner offline | Missed heartbeats | Changes for that host wait. After three minutes its environments get new credentials and are re-placed | 
Move breaks off | The copy or the images fail | The environment starts again on its old host and stays there. Nothing is lost | 
Shared server down | Driver check | Provisioning steps fail and retry with backoff. Running environments report degraded | 
Control service down | A runner's alert and the systemd watchdog | Containers keep running, but URLs are unreachable until systemd restarts the process. Intents queue at the source: the next poll and the next registry check catch up | 
Git host unreachable | Failed poll | Nothing changes. No environment is destroyed on missing data | 
Tag conflict | Intake | Environment is marked conflicted, keeps its last good revision, and the pull requests get a comment | 
Migrator override behind the baseline | Resolve check | The plan stops with override_behind_baseline and names the branch. Updating the branch resumes it | 
Gate down | Runner state report | The environment is unreachable and marked degraded. Docker restarts the gate | 
Schema no longer matches | Resolve check | The environment keeps its last good revision and asks the people for a data reset, or resets by itself where the spec allows it | 
Shared authentication down | Health check | Nobody can sign in to any environment. Operators are alerted; environments keep running | 

Retries use exponential backoff with a cap. A step that failed five times in a row stops retrying until a new revision or a manual redeploy.

With everything on one server, an outage of that server stops all environments and the control service together. No manual repair is needed afterwards: systemd restarts the orchestrator, Docker restarts the shared servers, and the reconciler brings each environment back to its last revision. A snapshot of the SQLite file goes to the external S3 bucket every five minutes, because it is the only state that cannot be rebuilt.

### Lifetime

Origin | Stopped when | Destroyed when | 
--- | --- | --- | 
Pull request tags | Idle for the configured time | The last tagged pull request is completed or abandoned, plus the grace period | 
API, by a person or agent | Idle for the configured time | Its lifetime expires, or somebody destroys it | 

An environment exists as long as one reason holds: a member pull request is open, or a lifetime set through the API has not expired. One that started with bento up and later gained pull requests therefore lives until both are over.

A warning goes to the people with work in it 24 hours before an API-created environment expires, or one hour before for agent lifetimes.

### Teardown order

- Mark the environment destroying and reject new changes.

- Remove its routes from the edge proxy.

- Remove the Compose project, its network and volumes on the host.

- Drop its databases, users and vhost on the shared servers.

- Release the memory reservation and delete its generated credentials.

- Keep the spec history and audit log for 30 days.

Each step is idempotent, so an interrupted teardown resumes where it stopped.

### Orphan sweep

Once an hour a sweep lists what exists and compares it with the spec store: Compose projects on every host, and databases, users and vhosts that carry this installation’s prefix. Anything whose ID belongs to no environment and that is older than one hour is removed and logged.

The sweep is the one part that deletes without being asked, so it has brakes.

- Prefix and ID. Only names of the form prefix plus ID are considered. Nothing else is ever touched.

- After a restore or an empty start. The sweep only reports for the first 24 hours, because the store may know less than what is really running.

- Too many at once. If one run would remove more than three environments, it stops and alerts an operator, who can confirm.

## Implementation and deployment

The orchestrator is one statically linked Go binary. A server needs Docker with the Compose plugin, the binary and one config file; nothing else is installed for the orchestrator itself.

### One binary, several roles

The binary is called bento. The full product name is vconnect bento.

Command | Role | 
--- | --- | 
bento serve | Control service, API, dashboard, MCP server and edge proxy. Has no Docker access | 
bento runner | The runner for one Docker host, on the control server or elsewhere. Connects outward to a serve instance | 
bento ls, bento logs, bento rm, bento catalog, bento host | Command-line client for the API | 
bento lint | Validates the .bento folder, on a developer's machine or in a pipeline | 
bento gate | The environment gate. Runs as a container inside each environment | 
bento install | Creates the systemd units for the control process, a runner or both | 
bento open | Opens the dashboard and environments of a server through SSH, in a separate browser window, for the time before DNS and the certificate are in place. For admins only; it changes no address and exposes nothing | 
bento secret | Sets and lists named secrets. Values can be written but not read back | 
bento up | Creates or joins an environment from the current checkout, reading repository and branch from Git | 
bento pr | Lists the open pull requests, runs chosen ones together and takes one out of its environment | 
bento login | Signs a person in through the browser and stores a short-lived token. Agents and pipelines use their own tokens | 
bento mcp | Offers the MCP tools to an agent on the developer’s machine, using their login | 
bento init | Asks for the required settings and drafts the catalog from an existing Compose file and nginx config. Inside a repository it writes the .bento folder | 
bento doctor | Checks the installation and names the fix for each problem | 
bento local | Runs an environment on a developer’s machine instead of the server | 

### Choices that keep deployment simple

- Embedded state. Specs, revisions, the image index and the audit log live in one SQLite file, accessed through a pure-Go driver so the binary stays static. The store sits behind an interface and can move to a database server if a second control instance is ever needed.

- Built-in proxy. The edge proxy is the Go standard library's reverse proxy inside the same process. Routes are held in memory and rebuilt from the store at start. The wildcard certificate is read from files, and read again when they change.

- Compose through the command line. The runner writes the Compose file to disk and calls docker compose. A person can inspect any environment's files and run the same commands by hand.

- Shared servers bootstrapped. On first start the control process renders the platform Compose project from the dependency entries and has the runner marked for it start the project. Existing servers can be used instead by giving their addresses and admin credentials in the config.

- One config file. Base domain, certificate paths, Git host address, registry, S3 bucket, memory reserve and limits. Secrets come from environment variables or files, never from the config file.

- One runner protocol. The runner is always its own process, on the control server or elsewhere, and always connects the same way. There is no in-process shortcut to maintain or to drift apart.

### Dashboard

The dashboard is a Vue single-page app that ships inside the binary. bento serve serves it on the control service's own hostname, so there is nothing separate to deploy or to keep in step.

- Build. The pipeline builds the app to static files with Vite, then compiles the Go binary with those files included through Go's embed package. One artifact comes out.

- Serving. Files are served from memory, with long cache lifetimes for content-hashed assets. Unknown paths fall back to the app's entry page so client-side routes work.

- Same API as every other client. The app calls the public HTTP API and subscribes to the event stream. It has no private endpoints, so anything the dashboard can do, the CLI and agents can do too.

- Sign-in. Sign-in goes through the edge authenticator, the same as for environment URLs. The app holds only a session cookie.

- One version. App and API always come from the same build, so no compatibility handling is needed between them.

- Development. Vite's dev server runs the app with hot reload and proxies API calls to a local bento serve. A flag makes the binary serve the files from disk instead of the embedded copy.

View | Shows | Actions | 
--- | --- | --- | 
Environments | Every environment with state, creator, age, host and reserved memory | Create, stop, start, destroy | 
Pull requests | Every open pull request with components, author, build and the environment it is in | Create an environment from the chosen ones, add them to one, take one out | 
Environment detail | Per-component state and commit, the verdict of the tests with its evidence, revision history, plan preview, URLs | Run the tests again, change overrides, redeploy, refresh baseline, save data, reset data, move to another host, extend lifetime | 
Saved data | Every copy with its databases, size, origin and the environments that use it | Start an environment with it, delete it | 
Comment on a preview | The page, element and window size that the bar passed on | Write a comment with a screenshot, choose its pull request | 
Logs and jobs | Live and archived logs per component, job runs | Run a job | 
Test report | Every case of one job run, with search and filters, its message, pictures and files, and what main and the other run say about it | Copy a link, download the report | 
Capacity | Hosts, reserved and used memory, configured and learned reservations, CPU, the queue, hosts that are too busy, the last moves with their reasons | Drain a host (admin) | 
Settings, People | Who may use Bento, their role and state | Add, new link, change role, block, sign out, remove (admin) | 
Settings, Tokens | Tokens of agents, pipelines and hosts | Create, revoke | 
Settings, Secrets | Named secrets with grants, use and gaps; the names of generated values | Set, change access, delete (admin) | 
Settings, System | Versions of the control service and every runner, open alerts, what waits for an admin, snapshots, expiry dates | Update runners, take a snapshot, check the baseline (admin) | 
Catalog | Components, kinds and dependencies | Read-only | 
Audit | Who changed what, and when | Read-only | 

### External object storage

The orchestrator uses the existing external S3 bucket for everything that must outlive the server. SQLite stays the working store; the bucket holds copies and large files.

In the bucket | Written | Used for | 
--- | --- | --- | 
SQLite snapshots | Every five minutes and at shutdown, as a consistent online copy | Restoring the orchestrator on a fresh server | 
Job reports | When a job finishes | Test results that agents and the dashboard read | 
Archived logs | In chunks while a container runs, and when its instance ends | Diagnosis after the containers are gone | 

- One interface. BlobStore has an S3 implementation and a local-directory implementation. The local one keeps tests and a first trial free of external dependencies.

- Layout. One prefix per installation, with state/, jobs/<environment>/<run>/ and logs/<environment>/ beneath it.

- Retention. Every snapshot is kept for 24 hours, then one per day for 30 days. The control service removes none in the first hour after a start, because its clock may still be wrong then. Reports and logs are kept for 30 days after their environment is destroyed. Bucket lifecycle rules can enforce both.

- Credentials. An access key limited to the installation's prefix, read from an environment variable or a file.

- Bucket outage. Environments are unaffected. Uploads retry, and the dashboard shows the age of the last successful snapshot.

- Recovery point. A restore loses at most five minutes of changes. Tag-based environments are then re-derived from the open pull requests. Continuous replication with Litestream can replace the snapshots later without touching the store.

### Alternatives considered for the store

Alternative | Why not now | 
--- | --- | 
Raft-replicated store inside the binary | Needs three servers to survive one failure. On one server it adds complexity and no availability | 
A separate replicated database server | Adds the database server that the single-binary design avoids | 
Object storage as the primary store | No queries or transactions. Indexes for the audit log and the image index would be hand-built | 

### Install, upgrade, back up

- Install Docker with the Compose plugin on the server.

- Place the binary and run bento init, which asks for the required settings and drafts the catalog. Point the wildcard DNS record at the server.

- Run the install command, which starts both units. The first start creates the data directory and the shared servers. It restores the latest SQLite snapshot if the bucket holds one, and begins empty only if the bucket answers that there is none. If the bucket cannot be read, it refuses to start.

Task | Procedure | 
--- | --- | 
Update | bento update on the server, or bento update <ssh host> from a computer, then the runners from the dashboard. See below | 
Back up | Automatic: a snapshot of the SQLite file goes to the S3 bucket every five minutes. Keep the config file with your other infrastructure config | 
Restore | On a fresh server, start the service with the same config. It fetches the latest snapshot from the bucket, and the reconciler recreates whatever is missing. A note in the bucket tells it when data was reset or loaded after the snapshot, because the credentials of the snapshot do not fit then. That data is reset once more | 
Add a host | Run bento token create runner with the name of the host. There, install Docker, run bento runner join with the address of the server, which asks for the one-time token, and then bento install --role runner | 
Remove the system | Destroy all environments, stop the service, remove the platform project | 

### Update Bento itself

The new program updates the old one: copy it to the server and run sudo ./bento update. With an SSH host as argument, bento does the copying. --dry-run only checks.

- Check first. The new program reads the config and the catalog of the server. If it would not start with them, nothing changes.

- Way back. The program, the units and the database are copied to /var/backups/bento, which keeps the last five. If the service does not answer or does not stay up, the update takes itself back. bento update --rollback does it later, including the database when its schema is newer; what happened since the update is lost then, and the command says so. Once it has stopped the service, neither Ctrl-C nor a lost connection ends the command: it finishes, or takes itself back.

- Runners after it. The System page compares each runner's program with the control service's by checksum. An update makes the runner download the program over its own connection, check the checksum and start it. After three starts without a connection, or five minutes of silence, the runner returns to the last program that worked and reports why. A runner for another processor or system than the control service's is updated by hand, and so is one more than a minor version behind, because it is refused.

- Containers keep running. Neither step touches environments. Gates are replaced at the next deployment.

- No search for new versions. There is no release server, so Bento does not know of newer versions.

### What waits for an admin

The System page lists the open alerts and what nobody is alerted about: a changed config or catalog that is not valid and therefore not used, a setting whose format cannot be read, settings that count only after a restart, a certificate or Git token that ends soon, secrets that are missing or not granted, a key file that cannot be read, environments on an older catalog, runners of another build, alerts without a channel, and snapshots that stay on the server they are to replace.

Environments keep the catalog they were created with. An edit of the central catalog reaches them with a refresh, and an environment that differs says so.

The binary runs on the host under systemd, not in a container. A containerised runner would need the Docker socket and identical file paths inside and outside the container, which adds failure modes without a benefit.

### Code structure

One Go module. Each replaceable edge is an interface in internal/core. [ARCHITECTURE.md](ARCHITECTURE.md) lists the packages and what each one exposes.

- Concurrency. One goroutine per reconciling environment, a per-environment mutex and a pool of four. Every step takes a context, so timeouts and shutdown cancel cleanly.

- Testing. The reconciler is tested against fake Driver and Runner implementations. Each driver is tested against a real server started in a container. End-to-end tests always start two runners. The control plane’s behaviour under faults is covered by simulation testing.

## Local mode

Local mode runs an environment on a developer’s machine instead of the server. It is made for daily work with a normal network connection; working offline is a possible extra. It uses the same binary, catalog, migrations, startup order and sign-in, so a service behaves the same way in both places.

```
bento local up                      # main plus this checkout
bento local up --from checkout-v2   # the versions of an existing environment plus this checkout
bento local up api --with ../frontend
bento local logs api
bento local rm                      # removes the containers and their data
```

### What differs from the server

Topic | On the server | In local mode | 
--- | --- | --- | 
Processes | Control process and runner under systemd | One background process that ends with the last environment | 
Images | From the registry only | main images from the same registry, downloaded when missing; the checkout is built by the local Docker | 
Databases and RabbitMQ | Shared servers | Small containers inside the environment, as in dedicated mode | 
Sign-in | Entra ID through the shared middleware | The same: people sign in with their own account | 
Addresses | app-<env>.<base domain> with a certificate | app-<env>.localhost on one port, reachable only from this machine | 
Intake, rights, limits, dashboard sign-in | Yes | No | 
Gate | One per environment | None. Outbound calls are not filtered | 
Container hardening | Yes | The same, so a service that breaks under it breaks early | 
Sleeping components | Where the descriptor says so | Ignored; services stay awake | 

### Rules

- One command. up gets the catalog, the limits and the tested main versions from the bento server, using the person’s bento login, and downloads missing images with their registry login. Until a bento server exists, a catalog file does the same job. A local environment keeps its versions until bento local up --refresh, or until up names another source for them.

- Start only what is needed. bento local up api starts the API and everything it needs. Without a name, all components start. This matters because a full environment needs 8 to 16 GB, plus its databases.

- Left-out services answer clearly. nginx refuses to start when a service in its config cannot be found. The names of left-out services therefore point to a small responder that returns an error naming the missing service.

- Several repositories. --with adds the checkout of another repository, so a feature that spans two of them can be tried before anything is pushed.

- Building the checkout. The descriptor’s build field names the Dockerfile. Running up again rebuilds and replaces only what changed.

- Secrets stay on the server. Generated values are created locally. Named secrets are never downloaded. up lists the ones a component needs, and the developer sets local values for them.

- Real sign-in, same users. The local gateway calls the shared middleware over the company network, so users, permissions and workspaces are simply there, as on the server. The middleware has to be reachable from developer machines and must be allowed to return the browser to a .localhost address. If the frontend starts the sign-in, its local address has to be registered in Entra ID once.

- Agents. bento mcp --local offers the tools that make sense on one machine. A token for the test identity comes from the bento server.

Local mode is not proof that a feature works on the server: outbound calls are unfiltered, and images built for the server’s processor type run slowly, or not at all, on a different one. The shared environment that bento up creates remains the place for the final check.

### Working offline

Offline work is not part of phase 8. An environment that is already running keeps working without a network, except for new sign-ins and calls to outside services. Full offline use would need two additions later: a bento local pull that downloads everything in advance, and a test mode in the middleware that issues tokens without Entra ID, signed with a local key that no server accepts.

## Simulation testing

The control plane is tested by running its real code against a simulated world: Git host, registry, runners, shared servers, object storage, clock and network. One random seed drives every action and every fault, so a failing run is replayed exactly from its seed.

### The simulated world

Real thing | Simulated by | Faults it injects | 
--- | --- | --- | 
Git host | An in-memory Provider | Timeouts, stale lists, title edits with no webhook, a rejected token | 
Registry | An in-memory Registry | An image that appears late or never, a lost image hint | 
Runners and Docker | An in-memory Runner that holds container states | Slow starts, failing health checks, job exit codes, a crash, a disconnect, a reconnect that reports old state, a cut-off host whose containers keep running, services that fall asleep and wake at any time | 
Shared servers | In-memory Driver implementations | A create that fails halfway, a server that is down, an object that already exists | 
Object storage | An in-memory BlobStore | Failed uploads, a missing or outdated snapshot, a bucket that cannot be read at start | 
Time | A virtual clock | Hours pass in milliseconds; timers fire in a controlled order | 
Control process | The real code with a real SQLite store | Killed at any step and restarted; restored from an older snapshot | 

### One run

- The seed generates a scenario: repositories and components, a sequence of actions, and a schedule of faults.

- Actions are what people and agents do: open, tag, push to, merge and abandon pull requests, write comment commands, call the API, save and load data, move environments, add and drain runners. Hosts get busy and quiet again.

- The simulator applies one event at a time, waits until the system is idle, and checks every invariant.

- At the end the faults stop, and the system must settle within a bounded amount of virtual time.

- A failure prints the seed and the shortest event trace that still fails. Running the same seed reproduces it.

### Invariants

- Convergence. Once faults stop, every environment reaches ready, stopped or a failed state with a reason. None stays in between.

- Spec equals reality. A settled environment runs exactly the commits of its latest revision.

- No orphans. Every project, database and vhost belongs to a live environment, or is removed by the sweep within its window.

- No crossing. No credential, secret value or route of one environment ever reaches another.

- No destruction on missing data. An unreachable Git host or a rejected token never destroys or changes an environment.

- Order. No service starts before migrate and bootstrap succeeded for its revision.

- Merged features stay. A component never falls back to a baseline that lacks its merged pull request.

- Capacity. An environment is only placed where its reservation fits beside those of everything awake there at that moment. Only services that wake up may take a host beyond its capacity. The limits placed on a host never exceed its overcommit factor. One environment never has two reconciles at once.

- Secrets stay hidden. No injected sensitive value appears in a plan, a Compose file, a stored log or an API response.

- Recovery. After a restart, or a restore from a snapshot up to five minutes old, the system settles without manual action.

- Destroyed stays destroyed. Reading the same tag or comment again never brings an environment back.

- One copy at work. At most one copy of an environment holds valid credentials, also after a host was lost and returned, after a move, and after a restore from before a move.

- Data stays. The data of a dedicated server survives every move. It is lost only with its host or by a reset.

- Schema fits. No environment runs with a migration applied that its migrator does not contain.

- Saved data is there. What counts as saved can be read and is complete.

- The sweep is harmless. Starting with an empty or outdated store never removes a running environment.

- Every revision is tested. A settled environment that is ready has a verdict on its newest revision.

- Tests give way. No update waits for a test that nobody asked for, and none changes containers while such a test goes on.

### Rules the code follows to be simulable

- All input and output behind interfaces. Core packages reach the outside only through Provider, Registry, Driver, Runner, Store, BlobStore, SecretSource and Authenticator. Local mode depends on the same seams: the local checkout takes the place of the Git host without touching the core.

- Fake time from the standard library. Tests run inside a testing/synctest bubble, which gives the time package a fake clock and can wait until every goroutine is blocked (Go blog: Testing Time). The package is generally available since Go 1.25, so core code keeps using ordinary timers.

- In-memory transport. Network input and output do not count as blocked inside a bubble, so the runner protocol runs over an in-memory connection in simulation. The same connection injects delays, drops and disconnects.

- Seeded randomness. Core code takes its random source as a parameter. Nothing reads the global one.

- The real protocol. Simulated runners speak the actual runner protocol, so message encoding and version checks are exercised too.

### Where it runs

When | What | 
--- | --- | 
Every change to bento | A few hundred seeds, taking minutes | 
Every night | Many thousands of seeds. A failure is filed with its seed | 
After a production bug | The scenario is added as a fixed regression seed before the fix | 

### What it does not cover

Simulation finds logic errors in the control plane: races, lost updates, wrong ordering, missed recovery. It cannot find errors in Docker, the kernel or the real database engines, because those are replaced by fakes. Two things close that gap. Contract tests run one test suite against each fake and its real counterpart, so a fake cannot drift from reality. End-to-end tests with real Docker and two runners cover the sandbox, the gate and the drivers.

## Build plan

The phases are ordered so that each one produces something usable and tests the riskiest assumption still open. The first three give a working environment from an API call; the tag automation and the agent interface build on that.

Phase | Delivers | Done when | 
--- | --- | --- | 
1. Catalog | The import from the existing Compose file and nginx config, and the reviewed catalog for every component and dependency. A command-line renderer that turns a hand-written spec into a hardened Compose project on an internal network. By hand: sign-in through the gateway on a second hostname, against the shared middleware | One full environment runs on one host with dedicated dependencies, and a person can sign in to it | 
2. Data and config | PostgreSQL, MongoDB, ClickHouse and RabbitMQ drivers. The gate's forwarding to the shared servers. Config generation and the secret store. Migrate, bootstrap and seed as gated job stages, and the schema comparison | Two environments run side by side on shared servers with migrated, bootstrapped databases, and neither can reach the other | 
3. Control service core | Spec store, reconciler, the runner protocol with two runners in tests, S3 snapshots and restore, health endpoints, log capture and the simulation harness with its first invariants. Create, describe, wait, logs and destroy in the API, and the same from a checkout in the CLI | An environment is created and destroyed through the API alone, survives a control service restart, and is restored from a snapshot on a fresh machine | 
4. Intake | Azure DevOps adapter, tag rules, registry checks, image hints, automatic redeploy, report back to pull requests, suggested joins, comment commands | Tagging pull requests in two repositories yields one environment that follows new commits | 
5. Routing and dashboard | Edge proxy, gate ingress, hostnames, sign-in at the edge through the shared authentication service, event stream, dashboard views and actions | Every exposed service is reachable by URL and the dashboard shows per-component state | 
6. Agent interface | Plan, run job, structured errors, MCP server, agent identities and limits | An agent creates an environment, runs the end-to-end job, reads the result and destroys it unaided | 
7. Hygiene and scale-out | Queueing, idle stop, orphan sweep, verified baseline, metrics and alerts. A second runner on another host, placement and drain | The target number of environments runs on one server within its memory. With a second host attached, a drained host empties without data loss | 
8. Local mode | Up, logs and rm on a developer’s machine, building the checkout, sign-in through the shared middleware, the tools for local agents | A developer starts main plus a checkout with one command, signs in with their own account and removes everything again | 

Phases 4 and 5 are independent of each other and can run in parallel once phase 3 is done. Phases 1 to 6 need only one server. Phase 8 needs only phases 1 to 3 and a simple form of the edge proxy, plus phase 6 for local agents. It can therefore move to directly after phase 3, with the agent tools added later.

Until phase 7 delivers the verified baseline, the baseline is the newest image of each component.

## Open questions and risks

None of the open questions blocks phase 1. The first two decide details of phase 2.

### Open questions

-  Which values go into the limits config? Reservations are learned. The capacity view after a normal test run gives the starting numbers for the hard limits, and the server’s memory then decides how many environments fit.

-  Do services declare their own queues and exchanges at startup? If not, the messaging driver needs a definitions step.

-  Which environment paths, if any, must be reachable without sign-in, for example webhook receivers?

-  Which external integrations need sandbox credentials, and can all environments share one set?

-  Which base domain and wildcard certificate do environments use?

-  Which Azure DevOps Server version is installed? It decides which REST API version the adapter targets.

-  How long does the registry keep branch images, and does that cover the longest-lived pull request?

-  What connection pool sizes do the services use against PostgreSQL today?

-  Should services also start under varlock run inside their containers, or is injection by the runner enough?

-  Where is the encryption key file backed up, and who may read it?

-  Is user-namespace remapping, or a sandbox runtime, acceptable on the Docker hosts?

-  Which outbound hosts does each component need?

-  What does the bootstrap job create, and which repository owns it?

-  Do pipelines build every pushed branch, or only pull requests? In the second case each pipeline has to check out and tag the branch’s own commit.

-  Does the middleware offer a way to get a token for a test identity without a browser, for test jobs and agents?

-  Who starts the Entra ID sign-in today: the middleware, the gateway or the frontend in the browser?

-  Does the migration container need server rights, for example to create databases, users or extensions?

-  Where do the migration files lie in the migrator’s repository, and does the tool accept migrations that arrive out of order?

-  Do accounts on the Azure DevOps Server carry the same e-mail address as in Entra ID?

-  Can developer machines reach the middleware, and may it return the browser to a .localhost address after the sign-in?

-  Which operating systems and processor types do the developer machines have, and do the pipelines build images for them?

### Risks

Risk | Effect | Mitigation | 
--- | --- | --- | 
Noisy neighbour on a shared server | One environment's query or migration slows all others | Per-user limits on every engine; dedicated mode for heavy cases | 
Long-lived environments drift from main | A feature passes in its environment and breaks after merge | Nightly baseline refresh; the dashboard shows the baseline's age | 
Tag typo | Two environments are created where one was meant | The report-back comment lists every member of the environment; names are validated | 
Agents exhaust capacity | People wait for environments | Short agent lifetimes, a limit on changes per minute, queueing, idle stop | 
Edited migrations | Schema and code disagree in one environment | The migrator's failure names the cause; reset data is one call | 
Polling load on the Git host | Slow API for developers | One list call per repository per minute, and one comment call per open pull request every three minutes; webhooks allow longer intervals | 
Single control service | No changes and no URLs while it is down | Containers keep running, and systemd restarts the process within seconds | 
Single server | All environments and the control service are down together | Environments are rebuildable; SQLite snapshots go to the external S3 bucket every five minutes; a second host can be added without redesign | 
The gate sits in every request path | A gate fault cuts one environment off | It is a small forwarder from the same binary, restarted by Docker and exercised by every end-to-end test | 
Hardening breaks a service | A component that writes to its root filesystem or calls an undeclared host fails | Phase 1 runs every component hardened; the read-only setting has a per-component opt-out, and refused outbound calls are logged by host | 

## Sources

- Microsoft Learn: service hook events, for the triggers of the Azure DevOps pull-request-updated hook.

- Varlock, for the .env.schema contract and varlock run.

- Go blog: Testing Time, for testing/synctest, its fake clock and its limits.

- Microsoft Learn: redirect URI restrictions, for registered redirect addresses and the shared redirect with state.

- Docker: port publishing, for internal networks, isolated gateway mode and loopback ports before version 28.

- Microsoft Learn: predefined variables, for the commit a pull request build runs on.

- RabbitMQ: alarms, for blocked publishers.

