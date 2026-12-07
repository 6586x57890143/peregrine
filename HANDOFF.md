# Handoff

Read with `CLAUDE.md` and `SPEC.md`. Update at the end of a milestone; keep it to the current
state, not a history (that is git log).

## Branches

`main` is the only long-lived branch. Check `gh pr list` for anything in flight.

## Last change

**Games on the shared bird game library, and quickdraw.** The scramble and wheel engines are now
`github.com/6586x57890143/skua/game` (`game/v0.1.0`), not in-tree copies; peregrine keeps the
Discord half and its board format (`internal/leaderboard`, ranked by `game.Rank`, weeks from
`game.Week`). Stored formats are unchanged.

**Quickdraw** (`/game quickdraw [stake]`, `PEREGRINE_ENABLE_QUICKDRAW`): a lobby card, steady,
then a draw after 2 to 8 s; the first shot after the draw (the fire button or any message) takes
the pot plus the channel's jackpot and any bounty on the gunslinger. Judged on Discord's
timestamps. Antes are escrowed with a journal, so a crash refunds them on the next load.
`/wordgame-config` answers with a V2 panel.

Deliberately not done: `game.Dirty` write-behind (each scramble win and quickdraw round is one
transaction; nothing on the hot path writes per message), streak tiers and the ordered reaction
queue, an activity trigger for quickdraw, the newcomer rule, the best-of-3 duel.

The disgo port before it: interactions are read once into `discordguard.Interaction`, a purge
stays one `core.MessageDeleteBulk`, `core.OpenGateway` bounds READY and names a 4014, and
shutdown closes only the gateway.

Before that, M38 made generation fast and more coherent on real text (`tools/replay`, findings 59 to 61). After
it: the invite and the Message Content intent are synced from code at boot (`core.SyncApplication`,
`peregrine.skua.lol`), and the README, SPEC and this file were cut to current state.

Measured on the main guild's snapshot, five seeds of 400 prompts, as the baseline for the next
engine change:

| replies with no unattested trigram | attested trigrams | 4-grams attested | prompt reuse | mean words | p90 latency, local |
|---|---|---|---|---|---|
| 32.2% | 76.7% | 21.9% | 73.1% | 7.0 | 32 ms |

Measured and rejected, so nobody repeats them: `PEREGRINE_KN_DISCOUNT` 0.5 or 0.3, `minCandidates`
3 or 2, a cubic length skew, a per-`Seed` memo of association reads.

## Operator notes

- The container's `mem_limit` (1536m) must stay above the combined corpus size plus a few hundred
  MB. Below it the bot looks slow, not crashed.
- A new permission goes in `core.Permissions`; it reaches the invite on the deploy that ships it.

## Not done, in priority order

1. **Confirm production latency fell** after M38: the tuning export's `took_ms` median was 2.5 s.
   Split the archive by version first. If it has not fallen, check `pgmajfault` in the container's
   `memory.stat` before the code.
2. **Measure engagement on the current version** once a week of samples exists. Short replies and
   prompt reuse are the two leads.
3. **`tools/replay` covers one guild.** The second guild's corpus has not been replayed.
4. **Unverified live:** a quickdraw round with two accounts (a false start, a fair win, a bounty
   claim, wallets after a restart). **After the port:** a chat reply and learn, ingest resuming, a scramble round,
   leaderboard paging, and REST calls per minute (names must not fall back to `GetMember` on the
   hot path). **Unverified live before it:** a full wheel match with two accounts, a stale press refused privately, a
   modal repainting the card, a restart mid-match, `/leaderboard`'s gold column and `/wallet`.
5. **Open:** no lifetime leaderboard; `-tuning-report` has no guild dimension; a Discord-reachable
   kill switch (`SPEC.md` §10).

## Checks

```sh
go build ./... && go vet ./... && golangci-lint run
go test ./... -cover
em=$'\342\200\224' ell=$'\342\200\246' ldq=$'\342\200\234' rdq=$'\342\200\235'
grep -rnI --exclude-dir=.git -e "$em" -e "$ell" -e "$ldq" -e "$rdq" .
```

`-race` needs a C toolchain and is CI-only on stock Windows. For any engine change, also run
`tools/replay` over a few seeds and compare against the table above.
