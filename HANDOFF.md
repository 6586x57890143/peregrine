# Handoff

Read with `CLAUDE.md` and `SPEC.md`. Update at the end of a milestone; keep it to the current
state, not a history (that is git log).

## Branches

`main` is the only long-lived branch. Check `gh pr list` for anything in flight.

## Last change

**Fuse, dive, flash and closest.** Four games anybody joins by playing, each two minutes or less
unless a fuse chain keeps going, in `/game` and in the pool (`skua/game` `game/v0.4.0`, package
`party`). They pay 1 to 5 weekly points and only with two players in the round. The leaderboard's
columns are now games, chat and gold. Deliberately not done: antes on them, an again button,
per-server game lists.

**One pool of games, math, and games that clean up.** `PEREGRINE_GAMES` (default:
all but the wheel) replaces the three enable flags (one still set to false keeps its game
off until the new variable is set). A busy channel gets one roll for one game from the pool, never two at once and never the same one
twice running; interval mode draws from the same pool. `/game math [count]` is generated mental
arithmetic with three worked hints (`skua/game` `game/v0.3.0`). Quickdraw deletes a lobby nobody
joined, clears a result after the announcement TTL, shows second and third, and has an **again**
button; its lobby closes 10 s after a second player joins. The wheel is off and whole: name it in
`PEREGRINE_GAMES` to bring it back.

**Quickdraw starts itself and plays for gold.** A busy channel (the word game's activity
threshold and trigger chance) now gets a free house round with a 50 gold purse for the winner,
at most one per server per 20 minutes, counted from any round ending (`PEREGRINE_QUICKDRAW_AUTO`,
`_PURSE`, `_COOLDOWN`). A
`/game quickdraw` with no stake antes 10 (`PEREGRINE_QUICKDRAW_STAKE`), or plays for the record
when the host cannot cover it. House rounds are `OpenHouse` in `skua/game` `game/v0.2.0`. The
purse is the first gold minted on a timer: watch wallets for inflation after a week.

**Markov, measured, and a per-server learn list.** On the main guild's snapshot (2026-12-06),
five seeds of 400 prompts each:

| | clean replies | attested trigrams | 4-grams | prompt reuse | distinct-2 | mean words | p90, local |
|---|---|---|---|---|---|---|---|
| before | 37.4% | 80.2% | 27.7% | 71.2% | 81.1% | 7.0 | 38 ms |
| after | 55.3% | 88.0% | 29.4% | 72.1% | 80.2% | 6.7 | 24 ms |

- Filler is kept to joins the corpus attests (`markov.AttestedFiller`): random openers and
  closers were the largest source of unattested trigrams. Filler now lands on about a quarter
  of replies instead of about 38%.
- Re-seeds prefer an attempt that chose the sentinel over a longer one that ran dry
  (`markov.Attempt`): sentinel endings went from 94% to 99%.
- One walk loop, `markov.(*Generator).Walk`, shared by `generate` and the golden harness (golden
  output was byte-identical across the move). Seed candidates are collected once per reply
  (`SeedPool`); the two-hop tier streams association ranges (`EachTopicWord`) instead of
  building maps.
- `tools/replay` reads the dials from the archive's newest snapshot, takes `-weights`, and
  reports outcomes, distinct-2, duplicates, prompt echo (12 to 16%, not acted on), seed-tier
  shares, sentinel endings and jumps.
- `/peregrine-config` opens a panel with a channel select: the channels this server learns from,
  stored in its corpus (`channels.Learning`); `PEREGRINE_LEARN_CHANNELS` is only the seed until a
  server saves one. Production runs a stopgap env list of five channels since #13.

Measured and rejected, so nobody repeats them: `PEREGRINE_KN_DISCOUNT` 0.5 or 0.3, `minCandidates`
3 or 2, a cubic length skew, a per-`Seed` memo of association reads (the per-reply `SeedPool` is a
different thing: one collection shared by the re-seeds). Not done from the plan: flattening prompt
windows (echo is not high), `bestPivot`/`attested`/`baseProb` micro-optimisations (not in the
profile; what is left is the scorer's bbolt point lookups, finding 59).

**Games on the shared bird game library, and quickdraw.** The scramble and wheel engines are now
`github.com/6586x57890143/skua/game` (`game/v0.1.0`), not in-tree copies; peregrine keeps the
Discord half and its board format (`internal/leaderboard`, ranked by `game.Rank`, weeks from
`game.Week`). Stored formats are unchanged.

**Quickdraw** (`/game quickdraw [stake]`): a lobby card, steady,
then a draw after 2 to 8 s; the first shot after the draw (the fire button or any message) takes
the pot plus the channel's jackpot and any bounty on the gunslinger. Judged on Discord's
timestamps. Antes are escrowed with a journal, so a crash refunds them on the next load.
`/wordgame-config` answers with a V2 panel.

Deliberately not done: `game.Dirty` write-behind (each scramble win and quickdraw round is one
transaction; nothing on the hot path writes per message), streak tiers and the ordered reaction
queue, the newcomer rule, the best-of-3 duel.

The disgo port before it: interactions are read once into `discordguard.Interaction`, a purge
stays one `core.MessageDeleteBulk`, `core.OpenGateway` bounds READY and names a 4014, and
shutdown closes only the gateway.

Before that, M38 made generation fast and more coherent on real text (`tools/replay`, findings 59 to 61). After
it: the invite and the Message Content intent are synced from code at boot (`core.SyncApplication`,
`peregrine.skua.lol`), and the README, SPEC and this file were cut to current state.

## Operator notes

- The container's `mem_limit` (1536m) must stay above the combined corpus size plus a few hundred
  MB. Below it the bot looks slow, not crashed.
- A new permission goes in `core.Permissions`; it reaches the invite on the deploy that ships it.

## Not done, in priority order

1. **Confirm production latency fell** after M38: the tuning export's `took_ms` median was 2.5 s.
   Split the archive by version first. If it has not fallen, check `pgmajfault` in the container's
   `memory.stat` before the code.
2. **Measure engagement on the current version** once a week of samples exists. Short replies and
   prompt reuse are the two leads; replies are a little shorter since attested filler and the
   re-seed preference.
3. **Each server picks its learn channels** with `/peregrine-config`; until then the stopgap env
   list applies, and the new server (created 2026-11-26) has learned almost nothing.
4. **`tools/replay` covers one guild.** The second guild's corpus has not been replayed.
5. **Unverified live:** a round of each party game with two accounts (the pace of dive's edits and
   of a late fuse above all), a math puzzle and a math run, quickdraw cards disappearing, the again
   button, `/peregrine-config` (the select saving, the panel repainting), and a house round opening in a busy channel, a quickdraw round with two accounts (a false start, a fair win, a bounty
   claim, wallets after a restart). **After the port:** a chat reply and learn, ingest resuming, a scramble round,
   leaderboard paging, and REST calls per minute (names must not fall back to `GetMember` on the
   hot path). **Unverified live before it:** a full wheel match with two accounts, a stale press refused privately, a
   modal repainting the card, a restart mid-match, `/leaderboard`'s gold column and `/wallet`.
6. **Open:** no lifetime leaderboard; `-tuning-report` has no guild dimension; a Discord-reachable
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
