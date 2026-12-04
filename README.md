# fediweb-realm-server

`realmd` is the server behind the fediweb realm SDK. It gives visitors of static websites
anonymous sessions and pseudonyms, fediverse sign-in, an ActivityPub outbox of what they
announce, live rooms, and groups of shared data that fediverse accounts can follow.

A realm is run like a fediverse instance, by a person, a family, friends or a company, and hosts
many sites. The sites are static pages; the SDK talks to the realm over CORS, and the realm
config lists each site's id and the browser origins allowed to use it. Portals between sites of
one realm are local. Portals to other realms use federation: a signed `Travel` and a one-time
handoff token between peered realms. `realmd` needs Go 1.22 or later, uses only the standard
library and keeps its state in memory.

```sh
cp realm.config.example.json realm.config.json     # register your sites and portals
REALM_CONFIG=realm.config.json REALM_SECRET=$(openssl rand -hex 32) go run ./cmd/realmd
go test ./...
```

Env: `REALM_CONFIG` (JSON file), `REALM_BASE_URL`, `REALM_ADDR` or `PORT`, `REALM_SECRET`,
`REALM_SIGNIN_INSECURE=1` (local dev only: sign-in over plain http and to private addresses, for a local or fake Mastodon).

Logs go to stderr through `log/slog`. `REALM_LOG_FORMAT` is `text` (default) or `json`,
`REALM_LOG_LEVEL` is `debug`, `info` (default), `warn` or `error`. At `debug` every request is
logged by its route pattern, never its path or query. Logs carry ids, handles and activity types,
never tokens, secrets or the content of posts.

## Endpoints

| Method | Path | What |
|---|---|---|
| POST | `/sessions` | `{siteId, resume?}`. `Origin` must be one of the site's registered origins. Returns `{token, expiresAt, sessionId, visitor, nick, realm, stream, profile?}`. `nick` is the visitor's public pseudonym ("Velvet Finch"). `resume` (from `/auth/redeem`, 30 days, bound to the origin) signs the session in; a bad one gives an anonymous session plus `resumeError`. Token lives 15 min. 30 sessions/min per IP. |
| POST | `/auth/start` | Bearer token. `{handle: "alice@mastodon.social", returnTo?}` → `{method: "oauth", url, instance, actor}`: send the browser to `url` (the person's server asks them to allow). `returnTo` must be on the session's origin (default: the site's `url`). Servers without Mastodon-style OAuth, or `method: "code"`: `{method: "code", code: "4F7-K2Q", to: "@realm@host", message}`: the person sends `message` as a direct message from their account. 10/min per IP. |
| POST | `/auth/code` | Bearer token, `{code}` → `{status: "waiting"}` until the direct message arrived, then `{status: "ok", token}` for `/auth/redeem`. 410 once expired (10 min). |
| GET | `/auth/callback` | Where the person's server sends the browser back. Exchanges the code (PKCE), reads `verify_credentials`, checks it is the account the handle resolved to, revokes the access token, then 303 to `returnTo#signin=<one-time token>` (or `#signin-error=<message>`). |
| POST | `/auth/redeem` | `{token}` from the `#signin=` fragment, same origin. → a signed-in session (same shape as `POST /sessions`, plus `profile` and `resume`). Single use, 2 min. |
| POST | `/auth/signout` | Bearer token. The session is anonymous again. |
| GET | `/groups` | `{groups: [{id, uri, name, summary, sites, kinds, visibility}]}`: the realm's public groups. |
| GET | `/groups/{id}/items` | `{group, context, total, items: [item]}`, newest change first. `?context=` one context (else all), `?author=` actor URL or handle, `?limit=` up to 100. An item is `{id, uri, group, type: "Note" \| "Data", context, content?, data?, key?, site, author: {actor, name, handle, avatar?, url?}, published, updated?}`. Anyone for a public group; a `realm` group needs a session token of one of its sites (also for the AS2 routes below). |
| POST | `/groups/{id}/items` | Bearer token of one of the group's sites, **signed in** (else 403). `{type: "Note", content, context}` (plain text) or `{type: "Data", data, context, key?}` (any JSON but null). A Data write with the same author, context and key replaces that item (200, else 201). Limits from the config (below). |
| DELETE | `/groups/{id}/items/{item}` | The author, or one of the group's moderators. |
| GET | `/groups/{id}/stream` | Server-Sent Events: `item` (new or changed item) and `remove` `{id, context}`. `?context=` only that context. |
| GET | `/groups/{id}` | AS2 `Group` actor (`inbox`, `outbox`, `followers`, `fw:sites`, `fw:kinds`, `fw:write: "signed-in"`, `fw:visibility`, `fw:moderators`). `/outbox`: the group's `Announce`s of `Create` / `Update` / `Delete`, newest first (last 500). `/followers`: how many follow it. `/items/{item}`: the item as AS2 `Note` or `fw:Data`. `/posts/{item}`: a Note item as the group's own post to its followers. `POST /inbox`: signed `Follow` / `Undo` from any fediverse account (501 without federation). |
| POST | `/sessions/refresh` | Bearer token → fresh token, same session and visitor. |
| POST | `/events` | Bearer token, same `Origin`. Body: `{type:"arrive", place, name?}`, `{type:"interact", object, place?, action?, name?, result?: {on}}` or `{type:"private", object, place?, action?, name?}`. Any other field → 400. 30 events / 10 s per session. |
| GET | `/outbox` | AS2 `OrderedCollection`; `?page=n` → `OrderedCollectionPage`, newest first. Local federated activities only. |
| GET | `/stream` | Server-Sent Events. Public: federated activities (`event: activity`). `?site=<id>` filters. `?token=<session token>` adds that site's private interactions (`event: private`). `Last-Event-ID` replays. |
| GET | `/room?token=<session token>&name=<room>` | Server-Sent Events: a live room of the token's site (`name` optional: `""` is the site's room, anything else, up to 80 of `A-Z a-z 0-9 . _ ~ / : -`, a room the site names itself). One member per open stream. `hello` `{you, room, members, shard: {id, n, size}, shards, shardSize}` first (again with `reshard: true` after a move to another shard), then `join` (member), `state` `{id, state}`, `update` (member signed in or out), `leave` `{id}`, `message` `{from, data, direct?}` and `shards` `{count, shard}`. Members see only their own shard. A member is `{id, name, anonymous, handle?, avatar?, url?, state?}`: the fediverse display name when signed in, else the pseudonym. Closing the stream leaves. 1000 members per room. A visitor may join a room 5 times at once, then once every 20 s more (else 429 with `Retry-After`), so a page that rejoins in a loop doesn't flood the others with arrivals. |
| POST | `/room/state` | Bearer token, same `Origin`. `{member, state}`: the member's state now, a JSON object of at most 1 KB that the realm doesn't look into (a game's position, a "reading" flag, a voice flag, …). Replaces the last one; relayed to the others in the shard and given to joiners with the member. Updates under 45 ms apart are dropped (204 either way). Nothing is stored, nothing reaches the outbox, presence or peers. |
| POST | `/room/send` | Bearer token, same `Origin`. `{member, to?, data}`: passes `data` (any JSON up to 16 KB, e.g. a WebRTC offer or a chat line) to `to`, a member of the same shard (else 409), or to all the others without `to`. 200 per 10 s per member. |
| POST | `/room/reshard` | Bearer token, same `Origin`. `{member, with?}`: "find more people" now. The member's whole shard joins the fullest shard that has room for all of it; else the member moves to a shard with more people, taking along the members of their shard named in `with` (whom the site keeps together, e.g. a call). `{shard, moved}`, or 409 when there's nowhere better. |
| GET | `/actor` | Realm actor (`Service`) with inbox/outbox, plus `ActorExtensions`. |
| GET | `/activities/{id}`, `/visitors/{id}`, `/sites/{id}`, `/sites/{id}/places/{key}`, `/sites/{id}/objects/{key}` | Dereferenceable AS2 objects. Private activities 404. |
| GET | `/api/presence` | `{realm, actor, generatedAt, connected: {<site>: n}, visitors: [{visitor, site, place: {id, site, key, name}, since, lastSeen}]}`. `connected` counts the sessions of each site seen in the last 5 minutes, whether their page announced anything or not. `visitors` lists only sessions whose last public arrival is still their place (announcing is the site's choice). No "leave" exists, so judge freshness by `lastSeen`. |
| GET | `/api/map` | `{realm, actor, outbox, stream, presence, sites: [{id, uri, name, url, links, places: [{id, key, name, arrivals, lastVisit}]}], portals: [{id, name, from, targetRealm, targetPlace, targetName, targetSite}]}`. Places are those seen in local public activities plus portal origins. `url` and `links` come from the site config. A local portal has `targetRealm` set to this realm's own actor. |
| GET | `/api/page-images?url=<page>` | **Optional helper, off unless the config has `"pageImages": true`; not part of the realm protocol.** `{url, images: [...]}`: the first 60 `<img>` URLs of a public web page (skipping ones declared smaller than 32px), as candidates, for sites that can't read other sites' HTML themselves (CORS), such as a memory game. Only browsers on a registered site origin may ask; the realm refuses non-http(s) URLs and any connection to loopback, private, link-local or similar addresses (checked at dial time, redirects too), reads at most 2 MiB of HTML in 8 s, allows 12 requests per minute per IP and caches results for 10 minutes. The browser loads the images itself. |
| GET | `/health` | Session and outbox counts. |

Site config may also carry `url` (the site's page) and `links`, named URLs the realm passes
through to `/api/map` without reading them, e.g. `"links": {"world": ".../world.json"}` so a
map viewer can draw the site (`world` on its own is still read as `links.world`). `url` is also
where a local portal sends the visitor. `roomShardSize` (default 9) is how many visitors share
one shard of a live room.

### Groups

A group holds persistent shared data: a guestbook, a leaderboard, a lamp's last state, a vote. It is an
ActivityPub `Group` actor; a write from a page is a `Create` (or `Update`, `Delete`) by the
visitor's fediverse account, and the group `Announce`s what it accepts in its outbox
(FEP-1b12 style). Only signed-in visitors write, so every item has an account behind it. The
realm doesn't interpret items; `context` (a page, a book, a topic) and `key` are the site's.
Groups are defined in the realm config; there is no API to create them:

```json
"groups": [{
  "id": "my-guestbook", "name": "Guestbook",
  "sites": ["my-site"],
  "kinds": ["Note"],
  "visibility": "public",
  "moderators": ["https://social.example/users/alice"],
  "limits": {"perPersonDay": 5, "minGapSeconds": 20, "maxItems": 300}
}]
```

`sites`: site ids whose pages read and write it, `"*"` for all. `kinds`: `Note` (default)
and/or `Data`. `visibility`: `public` (default) or `realm` (only pages of its sites read it).
`limits` (defaults): `perPersonDay` 50 writes, `minGapSeconds` 2, `maxItems` 1000 (the oldest
go), `maxText` 500 characters, `maxData` 2048 bytes. `peers` is reserved and unused: a group
accepts writes only from its own realm's visitors. Items are kept in memory and lost on restart.

With federation on, every public group is also a fediverse account with its own key:
`@my_guestbook@realm.example` (the id with `_` for `-`; WebFinger answers for both).
Mastodon or GoToSocial users follow it like anyone else, and each new Note shows up in their
home timeline as a post by the group ("Alice (@alice@social.example) in Guestbook: …"), with
a `Delete` when it is removed. Data items are not sent. Keys and followers are kept in the
federation `dataDir`. Following was tested with GoToSocial 0.22.3 on 4 December 2026.

### Rooms

A room relays what a site's pages share while they are open and does not read it
([docs/realm-boundaries.md](docs/realm-boundaries.md)). Pages put what they like in their member
state and messages. A site can build positions, nearness and groups of speakers on the member
state, which the browsers agree on among themselves, and signal WebRTC calls with direct
messages; the audio then goes browser to browser.

### Shards

A busy room splits into shards of `roomShardSize` visitors; each member sees only their own
shard. Newcomers go to the fullest shard with room. When a shard could fit into another one (the
other at least as big), the realm waits 10 minutes (`room.DefaultGrace`) before merging them,
so nobody is moved mid-conversation; a visitor can skip the wait with `/room/reshard` and take
along whom they're with. Merges move whole shards, with every member's state.

## Portals

Top-level `portals` connect two sites of this realm:

```json
{ "id": "ferry", "name": "Ferry to Driftwood Pier",
  "from": { "site": "lantern-hill", "place": "/portal-circle", "name": "Portal circle" },
  "to":   { "site": "driftwood-pier", "place": "/ferry-circle", "name": "Ferry circle" } }
```

`id` is what the site's `world.json` names in a zone's `"portal"`; it only has to be unique
per `from.site`. `POST /portal/{id}/enter` (bearer token, visitor standing in `from.place`)
writes a `Travel` and returns `{url, travel}`: the target site's `url` with
`#handoff=<one-time token>`. The target page redeems it with `POST /portal/arrive {token}`
from one of the target site's origins and gets a session for the target site with the same
anonymous visitor id, plus an `Arrive` with `origin` and `inReplyTo` the `Travel`.

Portals to another realm live under `federation.portals` (`targetRealm`, `targetPlace`,
`targetSite`) and need that realm in `federation.peers`. There the visitor gets a fresh
anonymous id on the other realm.

## Visitors and sign-in

Every visitor gets an anonymous id per visit and a pseudonym derived from it ("Velvet Finch").
Public activities embed the visitor as `{id, type: "Person", name: <pseudonym>, anonymous: true}`
and summaries read "Velvet Finch, an anonymous visitor, arrived at …". Portals keep the pseudonym,
also across realms (it rides in the handoff token).

Visitors can sign in with a fediverse account through Mastodon-API OAuth (Mastodon, GoToSocial,
Akkoma/Pleroma, Pixelfed, Friendica; see `/auth/*` above). The realm reads the account once
(name, avatar, actor URL), revokes the access token and never posts as anyone. The profile lives
on the session (in memory) and in the self-contained `resume` token, so a restart does not sign
people out when `REALM_SECRET` is set. Public activities of a signed-in visitor carry their
fediverse display name; anonymous visitors keep the pseudonym. Local portals keep the visitor
signed in. A federated portal carries the profile only when the page
asks for it (`POST /portal/{id}/enter {"asMe": true}`); the destination realm trusts its peer,
signs the new session in and returns a `resume` token for its own origin.

Sign-in by direct message works with any ActivityPub server (Lemmy, Misskey, Hubzilla, ...): the
realm shows a code, the person sends it to the realm's handle, the HTTP-signed `Create` in the
inbox proves the account. Groups, and the guestbooks on them, accept writes only from
signed-in visitors. Design decisions: [`docs/visitor-identity.md`](docs/visitor-identity.md).

## Activity shapes

```json
{ "@context": ["https://www.w3.org/ns/activitystreams", { "fw": "https://fediweb.manno.name/ns#", "Interact": "fw:Interact", "action": "fw:action", "anonymous": "fw:anonymous" }],
  "id": "http://localhost:8080/activities/<uuid>",
  "type": "Arrive",
  "actor": "http://localhost:8080/visitors/anon-<uuid>",
  "generator": "http://localhost:8080/sites/lantern-hill",
  "location": { "id": "http://localhost:8080/sites/lantern-hill/places/%2Fabout", "type": "Place", "name": "About" },
  "published": "2026-11-30T17:40:00Z",
  "to": ["https://www.w3.org/ns/activitystreams#Public"] }
```

`Interact` has `object` (the thing touched), `location` (given place, else the visitor's
last arrival), optional `action` and optional `result: {"on": true|false}` (a toggle's new
state, so other sites of the realm can follow it through `/stream`). A `private` event builds an `Interact` with `to: []`: never
in the outbox, never dereferenceable, only streamed to clients holding a token for that site.

These shapes, the `POST /events` body and the `/api/*` responses are pinned by the shared JSON
Schema in `fediweb-realm-sdk/events.schema.json` (vendored at `as2/eventschema/`). The contract
test `TestEmittedEventsMatchSchema` (`federation/realmfed`) runs two federated realms through
every event type and a portal trip and validates everything they emit;
`as2.TestParseEventAgreesWithSchema` keeps `ParseEvent` and the schema in step. Change the
canonical file in the realm SDK, then `make schema-sync` in fediweb-dev.

## Packages

- `config` — settings, `FromEnv()`.
- `as2` — `Activity` (map), `URIs`, `Context`, `ParseEvent`, `Build`.
- `as2/eventschema` — embedded copy of the event schema, `Validate(def, v)` (used by tests).
- `token` — HMAC session tokens bound to session, site and origin.
- `session` — `Store`: `Create`, `Get`, `SetPlace`, `Consume` (rate limit). `VisitorID` is
  separate from the session id, so a sign-in changes the profile without a new session.
- `store` — `Store` interface + `Memory`: `Append`, `Get`, `OutboxPage`, `Since`, `OnAppend`.
  Set `ReceivedFrom` for peer activities; deliver only `Federated && ReceivedFrom == ""`.
- `server` — `server.New(cfg, store)` → `*Realm{Mux, Store, Sessions, ActorExtensions, URIs}`,
  `IssueSession(...)` for portal handoff arrivals, `SessionFromRequest(r)` for bearer auth,
  `Handler()` (mux + CORS), `Close()`.
- `federation` — peering, `/inbox`, portals, WebFinger, followers and the groups' fediverse
  accounts, on `Realm.Mux` ([federation/README.md](federation/README.md)).
- `nickname` — the visitors' pseudonyms, same as the viewer's.
- `identity` — fediverse sign-in (`/auth/*`, OAuth and direct-message codes, resume tokens). Design: `docs/visitor-identity.md`.
- `group` — `/groups/*`: persistent shared data (Notes and Data items) written by signed-in
  visitors, as AS2 Group actors with an outbox of Announces.
- `pageimages` — optional, off unless the config says `"pageImages": true`: `/api/page-images`,
  a helper for sites, not part of the realm protocol.
- `room` — `/room`, `/room/state`, `/room/send`, `/room/reshard`: live rooms of a site, opaque member state and messages relayed among the visitors there, shards, in memory only.
- `cmd/realmd` — the binary.

## Limits

- Origin locking keeps other websites' pages from using a site's realm connection. A script
  outside a browser can forge `Origin`; rate limits are the only guard against it.
- `X-Forwarded-For` is trusted for the per-IP limits, so `realmd` must run behind a proxy that
  sets it.
- The extension namespace is `https://fediweb.manno.name/ns#`; `Interact` is a custom verb.
- State is in memory: a restart loses it. The realm keeps the last 10,000 activities and drops
  sessions idle for 2 hours.
- HTTP signatures live in the `federation` package.
