# Visitor identity

Every visitor of a realm is anonymous by default and gets a pseudonym. Visitors with a fediverse
account can sign in; they then appear under their fediverse name and can write to groups.
ActivityPub is the protocol, and Mastodon is the strictest implementation the realm is tested
against.

This file records how sign-in works, what each fediverse server supports, and the decisions
behind it, as implemented on 4 December 2026.

## Rules

- Anonymous visitors can connect, announce visits, interact and join rooms.
- Only signed-in visitors write persistent data (group items such as guestbook entries). A
  fediverse account, which can be blocked together with its server, stands behind everything
  that is kept.
- The realm talks standard ActivityPub to the rest of the fediverse and keeps its own verbs
  (`Arrive`, `Travel`, `Interact`) in the namespace `https://fediweb.manno.name/ns#`.

## Pseudonyms

Each session has an anonymous visitor id and a pseudonym derived from it ("Velvet Finch",
package `nickname`). Public activities embed the visitor as
`{id, type: "Person", name: <pseudonym>, anonymous: true}`. The pseudonym goes along through
portals, also to other realms, inside the handoff token.

## Sign-in

The realm runs the whole flow, because sites are static, and hands the result to the page in
the URL fragment, as portals do (`#signin=<one-time token>`, redeemed with `POST /auth/redeem`).
`POST /auth/start` resolves the handle with WebFinger and picks one of two methods.

### Mastodon-API OAuth

Used for Mastodon, GoToSocial, Akkoma, Pleroma, Pixelfed and Friendica (`identity/identity.go`).

1. The realm registers an app on the visitor's server (`POST /api/v1/apps`) and caches the
   client per host. It asks for the `profile` scope when the server's OAuth metadata offers it
   (Mastodon 4.3 and later) and for `read:accounts` otherwise.
2. The browser goes to the server's `/oauth/authorize` with `state` and PKCE (`S256`).
3. `/auth/callback` exchanges the code, reads `verify_credentials`, checks that the account is
   the one the handle resolved to, and revokes the access token. The realm never posts on the
   visitor's behalf.

### Direct-message code

Used for servers without the Mastodon client API, such as Lemmy, Misskey and Hubzilla, and for
anyone who chooses it (`identity/code.go`). The realm shows a code that is valid for 10 minutes,
and the visitor sends it as a direct message to the realm's handle. The HTTP-signed `Create` in
the realm's inbox proves control of the account; the code ties it to the browser. The page polls
`POST /auth/code`.

The visitor sends the message, not the realm, because Mastodon 4.3 and later filter private
mentions from accounts the recipient does not follow.

### After sign-in

The profile (name, handle, avatar, actor URL) is stored on the session and in a resume token
that the SDK keeps in `localStorage` for 30 days, per realm. The realm sets no cookie. Resume
tokens survive a restart only when `REALM_SECRET` is set.

A signed-in visitor's activities carry their fediverse display name, with handle, URL and icon
on the embedded actor, in summaries, the outbox and federation. A federated portal carries the
profile only when the page asks for it (`asMe`), and the destination realm then returns a resume
token for its own origin.

## Fediverse servers

| Software | Follows the realm or a group | Sign-in |
|---|---|---|
| Mastodon | yes; activities arrive as `Note`, because Mastodon drops unknown types such as `Arrive` | OAuth |
| GoToSocial | yes; group following tested with 0.22.3 on 4 December 2026 | OAuth |
| Akkoma, Pleroma, Friendica | yes | OAuth |
| Pixelfed | follows work, but its feeds hide text-only notes | OAuth |
| Lemmy | follows `Group` actors only; private messages are `ChatMessage` | code |
| Misskey, Sharkey, Iceshrimp | yes | code (MiAuth is not Mastodon OAuth) |
| Hubzilla, Streams | only with the `pubcrawl` add-on | code |

HTTP signatures are draft-cavage with rsa-sha256 over `(request-target) host date digest`, and
actor fetches are signed GETs. Mastodon, GoToSocial and the others in the table verify these.

## Not implemented

- Whispers between signed-in visitors, and messages to people who are not present (a prefilled
  `/share` link on the sender's own server would avoid the realm posting as anyone).
- Local `Person` actors for signed-in visitors, avatar proxying, blocks of actors and domains,
  `POST /auth/forget`, NodeInfo, and a JSON-LD context document at the namespace URL.
- OpenWebAuth (FEP-61cf) for Hubzilla and Friendica.
- Persistence: sessions, profiles and group items are in memory.

## Decisions

Made on 2 and 3 December 2026:

1. ActivityPub is the protocol; Mastodon is the baseline for tests. Sign-in is Mastodon-API
   OAuth plus the direct-message code.
2. Names are public. A signed-in visitor's display name, or their handle when they have none,
   is on their activities everywhere. Anonymous visitors keep their pseudonym. Across a portal
   the name goes along only when the visitor travels as themselves.
3. The realm sets no cookie. Sign-in is remembered per realm with a resume token in
   `localStorage`, and a portal trip "as me" hands a resume token to the next realm.
4. The extension namespace is `https://fediweb.manno.name/ns#`.
5. Durable storage, when it comes, is PostgreSQL behind the existing store interfaces.
