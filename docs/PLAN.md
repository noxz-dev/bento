# Implementation plan

The design lists eight phases. The packages are built in waves instead, because the contracts in `internal/core` let them be written in parallel; every phase's "done when" is still a check in the last column.

| Design phase | Packages | Proven by |
| --- | --- | --- |
| 1. Catalog | catalog, importer, render | descriptors of `/examples/shop` render; the shop runs hardened |
| 2. Data and config | driver, gate, secret | driver contract on four real engines; e2e: two environments side by side, no crossing |
| 3. Control service core | store, reconciler, control, pool, runner, blob, sim | e2e: create, restart control, restore from a snapshot; simulation seeds |
| 4. Intake | provider, registry, resolver, intake | e2e: two tagged pull requests give one environment that follows a push |
| 5. Routing and dashboard | proxy, auth, web | e2e: URL answers after sign-in; dashboard screenshots against a live server |
| 6. Agent interface | mcp, api, client | e2e: an agent creates, runs the e2e job, reads the result, destroys |
| 7. Hygiene and scale-out | hygiene, observe, platform | e2e with two runners: queueing, drain; tests of every brake and alert |
| 8. Local mode | local, provider/checkout | e2e: `bento local up` with a checkout, sign-in through the shared middleware, `rm` leaves nothing |

Order of the remaining work:

1. Second wave (running): control, dashboard, runner, clients, hygiene, examples and stand-ins.
2. Wiring: `serve`, `cmd/bento`, first full run against the lab.
3. Third wave: local mode, simulation, end-to-end suite.
4. Fix what the runs find, independent review, final run of every check.
