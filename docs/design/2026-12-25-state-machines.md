# State machines

A state machine is implicit when its state is spread over several flags,
timers and nullable fields, and the legal moves exist only as the order
in which callbacks happen to run. This is the inventory of the ones in
this repository: which are now explicit, which were only fixed where
they were wrong, and which are left as they are, with the reason.

"Explicit" means one value names the state, the moves are listed in one
place, and a move that is not listed cannot happen.

## Explicit

| Machine | States | Where |
|---|---|---|
| Viewer session | idle → connecting → login / live → reconnecting → failed | `clients/core/screen/web/app.js` (`SESSION_MOVES`) |
| Viewer device list | loading → ready / failed | same file (`libraryState`) |
| Viewer sound | off → starting → on | same file (`sound.state`) |
| ACL draft | none → draft(text, base revision) → stale | `apps/web/src/lib/aclDraft.ts` |
| Create-and-reveal dialog (new device, invite) | closed → form → submitting → revealed | `apps/web/src/lib/secretDialog.ts`, `hooks/useSecretDialog.ts` |
| Relay session | registered → ended (`done`, closed once) | `apps/relay/server/server.go` |
| Peer membership | approval × status, one predicate `Peer.InMesh()` | `apps/controller/internal/db/repo/peers.go` |

The viewer's machines share `web/machine.js`: a table of moves, a
refusal (with a console warning) for anything else, and the current
state written to `<html data-session|library|sound>`. Style sheets,
the browser check and an agent driving the page read the state there
instead of inferring it from which elements are visible.

To add a state: add it to the table, handle it where the state is
rendered, and add a case to the test beside the reducer. The compiler
(TypeScript) or the table (viewer) refuses what was forgotten.

## Fixed where wrong, shape unchanged

- **Watch stream** (`clients/cli/internal/sync/daemon.go`): "opened" was
  treated as "working", so a controller that refused the device at the
  first read was asked again without a wait. Every reconnect now waits,
  and the wait starts over only after an event has arrived.
- **Desk connection** (`clients/cli/internal/sync/operate.go`): the
  reconnect wait only grew. It starts over after a connection that
  lasted a minute.
- **Peer deletion** (`apps/controller/internal/server/api.go`): said
  nothing to connected devices; it now publishes the same removal that
  disabling does.
- **Ingress token**: issue and per-request check compared approval but
  not `disabled`; both use `InMesh()`.

## Known, not changed here

Each of these is a real implicit machine. They are listed so the next
change starts from the list and not from a re-audit.

Clients and controller:

- The CLI's peer cache is not refreshed after a reconnect, and the
  controller sends no snapshot on subscribe: events lost in a gap stay
  lost until the next policy change. Needs a protocol decision
  (snapshot on subscribe, or refresh on reconnect).
- A device approved while its policy revision is 0 does not learn of
  its peers until restart; the CLI has no "waiting for approval" state.
- Relay lifecycle in the CLI (`up.go`, `relay_transition.go`,
  `device_reapplier.go`): a dead relay connection is not noticed, a
  relay swap moves direct peers onto the relay, peers that join later
  get no fallback. The rollback order there is delicate; fix one case
  at a time with a test each.
- Session token (`peer_session.go`, `heartbeat.go`): refresh is
  triggered by the text "401" in an error; 403/404 have no end state.
- Desk terminal hub (`operate/hub.go`): a start the device refuses
  leaves an entry that looks running.
- Screen sharing loop (`screen_cmd.go`): reports "sharing" before the
  ports are bound.
- `endpointCache`: one failed STUN at start-up means the public
  endpoint is never learned once WireGuard holds the port.
- Advertised routes: dropping `--advertise-routes` sends nothing, so
  the old routes stay approved.
- `status` and `approval_status` are still compared as string literals
  in about twenty other places. Replace them with the constants and
  `InMesh()` as each is touched; the Register self-check and the policy
  simulator ignore `disabled` and need a decision, not a rename.

Admin console (`apps/web`):

- About twenty `useTransition` + `error` call sites. `error.tsx` now
  catches a request that throws; a shared `useAction` that records
  which action is running would remove the remaining "two buttons share
  one pending flag" cases (PendingPeersList, PeerRowMenu, WebhooksView).
- PeerDrawer: nine writers share one error slot; inline editors do not
  reseed their draft; the drawer opens only after a server round trip.
- DeviceDesk terminal: a dropped stream keeps the session id, so the
  panel is stuck until the drawer is reopened; closing the drawer
  leaves the remote shell running.
- Nine hand-written inline "confirm, then delete" machines and six
  copy-to-clipboard implementations with three behaviours.
- Failed reads shown as empty: `/me`, presence, route conflicts.
- Relative times rendered in client components differ between server
  and browser (hydration mismatch); the full message file is sent to
  every page; `qrcode.react` and the peer drawer load before they are
  needed.

Left alone on purpose: invitations and pre-auth keys (guarded in SQL),
the ingress poller, the peer-refresh coalescer, `CandidateRotator`
(already the best-tested of them), the NAT64 manager.
