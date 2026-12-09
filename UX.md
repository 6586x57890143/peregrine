# UX standard

Every surface peregrine has follows this: replies, puzzles, cards, command names and
descriptions. The shared rules are in [`DESIGN.md`](./DESIGN.md), a copy of the guide every
bird follows, kept word for word. This file adds only what is peregrine's own and never
contradicts it. A shared rule changes in the guide first and is copied over this one.

## Voice

Two voices, and they must not be confused.

- **The bird** is the corpus. A reply is Markov text in the server's own register, so it is
  not written, reviewed for tone or corrected. Output that lands matters more than output
  that is grammatical (`CLAUDE.md`), and nothing here applies to it beyond the safety gates.
- **The chrome** is everything peregrine itself says: puzzle headers, game cards, refusals,
  command descriptions. It is deadpan and lowercase, in a meme server, and says the fact
  without a wink (`that game is over`, `the wheel is off right now`). An error says what
  happened and what to do, with no wit.

## Discord

- Every message carries `discordguard.NoPings()`, and names render as plain text, never
  `<@id>`.
- A reply to a command is ephemeral unless the channel seeing it is the point. A puzzle and a
  game card are the point; a refusal, an acknowledgement and a wallet are not.
- **Puzzles are plain messages**: an H2 scramble header, the mask outside backticks, deadpan
  chrome. They are posted and deleted often, and a plain message is the lightest thing that
  reads well on a phone. Math looks the same, with its hints as lines under the sum, and so do
  fuse, flash and closest.
- **A game cleans up after itself.** One that never started is deleted at once; a result stays
  for `PEREGRINE_WORDGAME_ANNOUNCE_TTL`, then goes.
- **Records are embeds**: the leaderboard and the wheel card. The wheel's strip art is a PNG
  served from `PEREGRINE_WHEEL_ASSET_URL`, never uploaded.
- **Panels are Components V2 containers**, per DESIGN.md, sent through the guard's card
  methods: the quickdraw and dive cards, `/wordgame-config` and `/peregrine-config`. A game whose state changes in place is one
  card edited, never a new post per state. Quickdraw's draw changes three things at once (the
  heading, the accent and the fire button's colour), because it is the moment the game is.

## Art

Peregrine has no art of its own yet beyond the wheel strip; the quickdraw card is text and
colour. App emoji, when they come, are hash-named and never re-uploaded, the way skua's `brand`
syncs them.
