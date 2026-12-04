# realm/federation

Package `federation` connects realms with each other and with fediverse servers. It uses only
the Go standard library.

- Peering: `peers` lists the actor URLs of peered realms. Only peers may post activities to
  `/inbox`, and only peers can be portal targets.
- Delivery: every new local, public activity is POSTed, HTTP-signed, to each peer's inbox, with
  retries after 1 s, 5 s, 30 s, 2 min and 10 min (in memory). Private interactions are never
  sent.
- Inbox: the realm verifies the HTTP signature, requires `actor` and `id` to be on the signer's
  origin, and stores the activity with `ReceivedFrom = <peer actor>`, so it is never delivered
  again or put in the outbox.
- Portals: `POST /portal/{id}/enter` (the visitor must be at the portal's place) publishes a
  `Travel` and returns `{url}`, the target site with `#handoff=<token>`. The destination site
  calls `POST /portal/arrive {token}`; that realm verifies the token, publishes an `Arrive` with
  `origin` (the place the visitor came from) and `inReplyTo` (the Travel id), and returns a fresh
  session (`token`, `expiresAt`, `siteId`).
- Handoff token: a compact JWS, RS256, signed with the origin realm's actor key, carrying `iss`,
  `aud` (target realm), `jti`, `exp` (120 s), origin place, target place and Travel id. It is
  valid once.
- Feed: `GET /api/recent?limit=n` and `GET /api/recent/stream` (SSE) return local and peer
  activities with `source` and `sourceName`, for the realm SDK's `<recently-here>`.
- Fediverse followers: `/.well-known/webfinger` resolves `acct:<username>@host` to the realm
  actor. Anyone may `Follow`, and the realm answers with a signed `Accept`. Followers that are
  not peers get each public activity as a `Create` of a `Note`, because Mastodon drops unknown
  types such as `Arrive`.
- Local actors: `AddActor` gives another actor of the realm, such as a group, its own key,
  WebFinger name and followers (`local.go`). Package `group` uses it for public groups.

## Run it

With the realm server (`cmd/realmd`), add a `federation` section to the realm config.
See `examples/meadow.json` and `examples/harbor.json` (two peered realms with a ferry portal):

```sh
cd fediweb-realm-server
REALM_CONFIG=federation/examples/meadow.json go run ./cmd/realmd &
REALM_CONFIG=federation/examples/harbor.json go run ./cmd/realmd &
```

Tests (two realms, portal handoff, token checks, inbox trust, a fake Mastodon follower,
and two real `server.Realm`s with federation attached):

```sh
go test -race ./federation/...
```

## Layout

| File | What |
|---|---|
| `federation.go` | `New(Options)`, interfaces the host provides (`Store`, `Sessions`, `Places`), actor fetching, delivery |
| `handlers.go` | `Mount(mux)`: inbox, portals, WebFinger, followers, notes |
| `local.go` | `AddActor`: other actors of the realm (groups) with their own key, followers and inbox |
| `feed.go` | `/api/recent` + SSE |
| `httpsig.go`, `token.go` | HTTP signatures (draft-cavage, rsa-sha256), handoff tokens |
| `realmfed/` | Attaches federation to `server.Realm` (store, bearer sessions, place URIs, `/actor` fields) |
| `internal/fedtest/` | Minimal host for this package's own tests (two realms in one test) |

## Wire format (plain ActivityStreams 2.0)

```jsonc
// origin realm
{ "type": "Travel", "actor": {"type": "Person", "id": ".../visitors/…"},
  "origin": {"type": "Place", "id": ".../places/%2Fgate", "name": "Ferry Gate", "realmName": "meadow"},
  "target": {"type": "Place", "id": "https://harbor/.../places/%2Fpier", "name": "Pier", "realmName": "harbor"},
  "instrument": {"type": "Link", "name": "Ferry to Harbor", "href": "https://harbor-site/"} }
// destination realm
{ "type": "Arrive", "location": {…pier…}, "origin": {…gate…}, "inReplyTo": "<Travel id>" }
```

`realmName` on embedded places is the only non-AS2 field (cosmetic, for summaries).

## Design choices

- The destination realm creates a fresh anonymous visitor id. The two visits are linked only
  through `inReplyTo`, so realms never see each other's visitor ids.
- The handoff token travels in the URL fragment, which keeps it out of server logs and
  `Referer`.
- Portals are gated by place: the visitor must have arrived at the portal's place first.
- Trust is the static peer list. Peers get every public activity without following; other
  servers can only `Follow` and `Undo`.
- Place names come from the portal config (`targetName`), `placeNames`, or arrivals that carry
  `name`; otherwise the place key is shown.
- Delivery retries and the actor cache are in memory. Keys, followers and used token ids are in
  `<dataDir>` (default `data/`, relative to where realmd runs).
- Tests use a fake Mastodon-style server. Following a group was tested live with GoToSocial
  0.22.3 on 4 December 2026; GoToSocial requires an actor's `url` to be on the actor's host and
  signs with a key URL that serves an actor stub without inbox, and the code handles both.
