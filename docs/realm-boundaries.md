# Realm boundaries

The realm handles who a visitor is, which site they are on, what a page announces, who is
together right now and what visitors keep. It does not handle where anything is on a page or
what shared state means. Sites build maps, movement, games and calls on top of the realm API.

This file records that split and the reasons for it, as implemented on 4 December 2026.

## Reasons

- A blog with a "3 readers here" badge and a top-down game should use the same realm, and the
  realm should not need to know which one it serves. Earlier versions put positions, a bubble
  radius and distance rules into the room code; `room/` is now a relay of opaque state.
- Announcing a page visit publishes it to the outbox and to federated realms, so it is the
  site's choice. The script tag and `connect()` announce nothing; a page opts in with
  `data-announce="visit"` or `realm.arrive()`.
- A guestbook is one case of data that several sites of a realm keep together. Groups hold
  that data in a general form, and the guestbook widget is built on them.

## Four channels

Everything a page sends to the realm goes through one of these.

| Channel | What | Who sees it | Kept | Federated |
|---|---|---|---|---|
| Connection | a session for a site, the pseudonym, the fediverse account once signed in | the realm operator; others see a count per site | while the session lives | no |
| Room | live members, each member's state (JSON up to 1 KB), messages (up to 16 KB) | the others in the same shard | latest state, in memory, until the member leaves | no |
| Announcement | `Arrive`, `Interact`, `Travel` activities | public: outbox, `/stream`, peers, followers | the activity window (last 10,000) | yes |
| Group | notes and keyed data written by signed-in visitors | public, or only the group's sites | until deleted or pushed out by `maxItems` | notes go to the group's fediverse followers |

The realm operator can read everything that reaches the realm, room state included. Voice and
video go browser to browser and do not pass through the realm.

## What the realm server does

- Site registry: ids, origins, names, URLs, `links` passed through to `/api/map` unread, local
  and federated portals.
- Identity: sessions, pseudonyms, fediverse sign-in by OAuth or direct-message code, resume
  tokens (`identity/`, `session/`, `nickname/`; see [visitor-identity.md](visitor-identity.md)).
- Announcements: `/events`, the activity store, `/outbox`, `/stream` with replay. Activities are
  built from an allow-list of fields, so a page cannot add fields of its own.
- Presence: `/api/presence` counts open connections per site, and lists places only for
  visitors whose page announced them.
- Rooms (`room/`): members, opaque state, messages to one member or all, named rooms per site,
  shards of `roomShardSize` (default 9). A room takes up to 1,000 members; bubbles and their
  size are agreed among the browsers.
- Groups (`group/`): below.
- Federation (`federation/`): peers, signed inbox and outbox, portals and handoff tokens,
  followers, and fediverse accounts for public groups.

`/api/page-images` is a helper for one kind of site (a memory game that needs images from other
pages). It lives in package `pageimages` and is off unless the config sets
`"pageImages": true`.

## Groups

A group is an ActivityPub `Group` actor owned by one realm, with an outbox and followers, in the
shape FEP-1b12 groups use. A write from a page becomes a `Create`, `Update` or `Delete` by the
visitor's fediverse actor, and the group `Announce`s what it accepts in its outbox.

Groups are defined in the realm config, with the sites that may use them, the kinds they take
(`Note`, `Data`), their visibility, moderators and limits. Only signed-in visitors write, so a
fediverse account that can be blocked stands behind every item. Authors remove their own
items; moderators remove any item.

A `Note` is plain text, 500 characters by default. A `Data` item is opaque JSON, 2,048 bytes by
default, with an optional `key`; a write with the same author, context and key replaces the
earlier item, which covers a best time, a vote or a lamp's state.

With federation on, each public group is a fediverse account (`@my_guestbook@<realm host>`).
Followers on Mastodon or GoToSocial get each new note as a post by the group that names the
writer, and a `Delete` when it is removed. Posts come from the group itself because Mastodon and
GoToSocial reject an `Announce` of a post that the author's own server does not serve. Data
items are not sent.

Writes from visitors of other realms are not implemented. The design lets a peer realm write on
behalf of its signed-in visitor, signed with that realm's key, if the group lists the realm in
`peers`.

## Realm SDK and site code

The public realm SDK is a client for the API above, plus the one-script-tag setup and four page
elements: `<realm-here>`, `<realm-signin>`, `<realm-guestbook>` and `<recently-here>`.
Positions, nearness, calls, maps and walking figures are site code built on `room()`.

## Decisions

Made on 3 and 4 December 2026:

1. Rooms and the realm SDK have no bubble limits or per-room caps beyond the server's own
   limits. Sites decide bubbles.
2. Groups are fixed in the realm config, with limits per person per day, per group and per item.
3. Realms vouch for their own visitors when writing to another realm's group, through a trust
   relationship that both owners configure by hand, as portal handoffs already do.
4. The realm server may later be split into separate processes, for example the room relay.
   `room/` talks to the rest only through sessions, so that split needs no API change.
5. Public groups are fediverse accounts that anyone can follow.
