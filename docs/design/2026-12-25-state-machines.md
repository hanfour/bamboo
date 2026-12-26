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
| One server action at a time | idle → running(name) → idle / failed(name) | `apps/web/src/lib/action.ts`, `hooks/useAction.ts` |
| Device terminal (console) | idle → open → idle / dropped | `apps/web/src/lib/deskTerminal.ts` |
| Device drawer | settled(url) → asked(intent) → settled | `apps/web/src/components/PeersView.tsx` |
| Copy button | idle → copied / failed → idle | `apps/web/src/hooks/useCopy.ts` |
| Who is signed in | signed in / signed out / unknown | `apps/web/src/lib/api.ts` (`fetchMe`) |
| Relay session (server) | registered → ended (`done`, closed once) | `apps/relay/server/server.go` |
| Relay session (client) | watching → lost → redialling → watching | `clients/cli/cmd/bamboo/relay_watch.go` |
| Peer on a relay swap | direct / relayed, kept across sessions | `clients/cli/cmd/bamboo/device_reapplier.go` (`replaceRelay`) |
| Peer membership | approval × status, one predicate `Peer.InMesh()` | `apps/controller/internal/db/repo/peers.go` |
| Subnet route | advertised × approved, in effect with both | `apps/controller/internal/handlers/coordinator.go` (`effectiveRoutes`) |
| Screen sharing | waiting for a desktop → serving (ports bound) → retry | `clients/cli/cmd/bamboo/screen_cmd.go` |

The viewer's machines share `web/machine.js`: a table of moves, a
refusal (with a console warning) for anything else, and the current
state written to `<html data-session|library|sound>`. Style sheets,
the browser check and an agent driving the page read the state there
instead of inferring it from which elements are visible.

In the console the machines are pure reducers in `src/lib`, each with a
test beside it, and a thin hook in `src/hooks`. They do not use
`useTransition`'s pending flag: Next's bundled React and the React the
tests run on treat an async transition differently, so a state built on
that flag cannot be asserted in a test.

To add a state: add it to the table or the union, handle it where the
state is rendered, and add a case to the test beside the reducer. The
compiler (TypeScript) or the table (viewer) refuses what was forgotten.

## Fixed where wrong, shape unchanged

- **Watch stream** (`clients/cli/internal/sync/daemon.go`): "opened" was
  treated as "working", so a controller that refused the device at the
  first read was asked again without a wait. Every reconnect now waits,
  and the wait starts over only after an event has arrived. A reopened
  stream refreshes the peer list (events lost in the gap, a removal
  among them, were never learned), and so does news that this device
  was approved.
- **Desk connection** (`clients/cli/internal/sync/operate.go`): the
  reconnect wait only grew. It starts over after a connection that
  lasted a minute.
- **Session token** (`clients/cli/cmd/bamboo/heartbeat.go`): the refresh
  was triggered by the text "401" in an error; it is the status now. A
  403 or 404 is said once, with what to do.
- **Relay client** (`clients/core/relay/client.go`): reports its end
  (`Done`) and pings the relay, so a connection that died silently ends
  the session.
- **Public endpoint** (`up.go`): discovery is tried three times while
  nothing is known, since start-up is the only moment it can work.
- **Peer deletion** (`apps/controller/internal/server/api.go`): said
  nothing to connected devices; it now publishes the same removal that
  disabling does.
- **Ingress token** and **Register**: compared approval but not
  `disabled`; a disabled device kept a working ingress token and was
  still given the peer list. Both use `InMesh()`.
- **Desk terminal hub** (`operate/hub.go`): a start the device refused
  left an entry that looked like an open session.
- **Console**: `error.tsx` and `loading.tsx`; a failed read is no longer
  shown as "nothing here" (`/ingress`) or "signed out" (`/me`); the
  relays page keeps refreshing through an error (`AutoRefresh`); the
  device drawer's error stays in view; the secret dialogs trap focus.

## Known, not changed here

Each of these is a real implicit machine. They are listed so the next
change starts from the list and not from a re-audit.

Clients and controller:

- The controller sends no snapshot when a watch stream opens. The
  client now refreshes after reopening, which leaves a short window
  between its refresh and the server's subscribe; a snapshot on
  subscribe would close it and needs a protocol change.
- The CLI has no visible "waiting for approval" state; it now picks up
  its peers when approved, but `bamboo status` does not say it waits.
- Peers that join after start-up get no relay proxy until the next
  relay session is opened.
- The REST register response carries no relay list; without
  `BAMBOO_RELAY_URL` a CLI has no relay until the first relays event.
- Desk terminal hub: a start that times out (neither accepted nor
  refused) keeps its entry until the next start replaces it.
- A NAT change while the tunnel is up is not noticed: WireGuard holds
  the port STUN would need.
- `status` and `approval_status` are still compared as string literals
  in about twenty other places; replace them with the constants and
  `InMesh()` as each is touched. The policy simulator includes disabled
  peers, which may be intended.
- An online peer that stops reporting decays to offline only where the
  WireGuard reporter runs.

Admin console (`apps/web`):

- About eighteen `useTransition` + `error` call sites remain (PeerDrawer
  fields, WebhooksView, APITokensView, IngressView, UsersTable,
  PreAuthKeyTable, InvitationsTable). `error.tsx` catches a request that
  throws; moving them to `useAction` is mechanical and wants a
  characterisation test per component first.
- Nine hand-written inline "confirm, then delete" machines that differ
  after a failure.
- PeerDrawer: two quick route approvals can lose one (accepted in a
  code comment); the tags editor leaves edit mode before saving.
- DeviceDesk: one pending flag still covers message, upload, download
  and terminal.
- The full message file is sent to every page; the peer drawer's code
  loads with the devices page.

Left alone on purpose: invitations and pre-auth keys (guarded in SQL),
the ingress poller, the peer-refresh coalescer, `CandidateRotator`
(already the best-tested of them), the NAT64 manager.
