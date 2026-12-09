package games

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"

	"github.com/6586x57890143/peregrine/internal/discordguard"
	"github.com/6586x57890143/peregrine/internal/leaderboard"
	"github.com/6586x57890143/peregrine/internal/storage"
	"github.com/6586x57890143/skua/game/quickdraw"
)

// Quickdraw is the view over skua's game/quickdraw engine: the engine decides who won and what
// moves, this file draws the card, escrows and pays gold, and stores the standings.
//
// Who was first is judged on the time Discord put in each shot's snowflake against the time
// Discord stamped on the draw edit (guard.EditCardAt), so neither the dispatcher queue nor a
// slow connection to the bot changes who won.

const (
	quickdrawCommandName = "quickdraw"
	optStake             = "stake"

	qdPrefix = "qd"
	qdJoin   = qdPrefix + ":join"
	qdFire   = qdPrefix + ":fire"
	// qdAgain is on a result card: another round, at the stake after the second colon, or the
	// server's default ante with none.
	qdAgain = qdPrefix + ":again"

	// quickdrawKey is the per-guild blob of channel standings, member records and held antes,
	// in the leaderboard bucket beside the wallet.
	quickdrawKey = "quickdraw"

	// quickdrawTick is the sweep that closes lobbies, calls the draw and settles. Fine
	// grained because the draw delay is in milliseconds; a tick with no round is a map walk.
	quickdrawTick = 100 * time.Millisecond
)

// Accents, by mood: info for the lobby, warn while it waits, ok on the draw and the result,
// idle when it was called off.
const (
	accentInfo = 0x5865F2
	accentWarn = 0xF1C40F
	accentOK   = 0x2ECC71
	accentIdle = 0x95A5A6
)

// qdBlob is what one guild stores. Escrow is the antes held for rounds in progress, written in
// the same transaction that took them from the wallet, so a process that dies mid-round gives
// them back on the next load rather than losing them: a round does not outlive the process.
type qdBlob struct {
	Channels map[uint64]quickdraw.State  `json:"channels,omitempty"`
	Members  map[uint64]quickdraw.Member `json:"members,omitempty"`
	Escrow   map[uint64]map[uint64]int64 `json:"escrow,omitempty"`
}

var errBroke = errors.New("not enough gold")

func (s *Service) quickdrawOn() bool { return s.opts.Quickdraw && s.draws != nil }

// loadQuickdraw restores a guild's standings into the engine and refunds any antes a previous
// process held when it stopped. Called once per guild, from state.
func (s *Service) loadQuickdraw(store *storage.Store, guildID string) {
	if s.draws == nil {
		return
	}
	guild, err := strconv.ParseUint(guildID, 10, 64)
	if err != nil {
		return
	}
	var refunded int64
	err = store.Update(func(w *storage.Writer) error {
		b, err := readQD(&w.Reader)
		if err != nil {
			return err
		}
		for ch, st := range b.Channels {
			// Only what there is to keep: a channel that played once and carries nothing
			// would sit in the engine's table for good.
			if st.Jackpot == 0 && st.Streak == 0 {
				delete(b.Channels, ch)
				continue
			}
			st.Guild = guild
			s.draws.Restore(ch, st)
		}
		for u, m := range b.Members {
			s.draws.RestoreMember(quickdraw.Who{Guild: guild, User: u}, m)
		}
		if len(b.Escrow) == 0 {
			return nil
		}
		wallet, err := readWallet(&w.Reader)
		if err != nil {
			return err
		}
		for _, held := range b.Escrow {
			for u, g := range held {
				wallet[strconv.FormatUint(u, 10)] += int(g)
				refunded += g
			}
		}
		b.Escrow = nil
		return writeQD(w, b, wallet)
	})
	switch {
	case err != nil:
		log.Printf("[QUICKDRAW] Could not load guild %s: %v", guildID, err)
	case refunded > 0:
		log.Printf("[QUICKDRAW] Returned %d gold held by rounds the last process did not finish in guild %s.",
			refunded, guildID)
	}
}

func readQD(r *storage.Reader) (qdBlob, error) {
	var b qdBlob
	v, err := r.GetBlob(storage.BlobLeaderboard, quickdrawKey)
	if err != nil || v == nil {
		return b, err
	}
	if err := json.Unmarshal(v, &b); err != nil {
		return b, fmt.Errorf("decode quickdraw: %w", err)
	}
	return b, nil
}

// writeQD stores the blob and, when given, the wallet, inside the caller's transaction.
func writeQD(w *storage.Writer, b qdBlob, wallet map[string]int) error {
	out, err := json.Marshal(b)
	if err != nil {
		return err
	}
	if err := w.PutBlob(storage.BlobLeaderboard, quickdrawKey, out); err != nil {
		return err
	}
	if wallet == nil {
		return nil
	}
	ws, err := json.Marshal(wallet)
	if err != nil {
		return err
	}
	return w.PutBlob(storage.BlobLeaderboard, walletKey, ws)
}

// escrow takes stake from user's wallet into the round's hold, in one transaction, refusing
// with errBroke when the wallet is short. The wallet is read here, never cached.
func (s *Service) escrow(guildID string, ch, user uint64, stake int64) error {
	if stake == 0 {
		return nil
	}
	store, err := s.corpora.For(guildID)
	if err != nil {
		return err
	}
	return store.Update(func(w *storage.Writer) error {
		wallet, err := readWallet(&w.Reader)
		if err != nil {
			return err
		}
		key := strconv.FormatUint(user, 10)
		if int64(wallet[key]) < stake {
			return errBroke
		}
		b, err := readQD(&w.Reader)
		if err != nil {
			return err
		}
		wallet[key] -= int(stake)
		if b.Escrow == nil {
			b.Escrow = map[uint64]map[uint64]int64{}
		}
		if b.Escrow[ch] == nil {
			b.Escrow[ch] = map[uint64]int64{}
		}
		b.Escrow[ch][user] += stake
		return writeQD(w, b, wallet)
	})
}

// release gives back what escrow held for user in ch, for a join that did not land.
func (s *Service) release(guildID string, ch, user uint64, stake int64) {
	if stake == 0 {
		return
	}
	store, err := s.corpora.For(guildID)
	if err == nil {
		err = store.Update(func(w *storage.Writer) error {
			b, err := readQD(&w.Reader)
			if err != nil {
				return err
			}
			wallet, err := readWallet(&w.Reader)
			if err != nil {
				return err
			}
			wallet[strconv.FormatUint(user, 10)] += int(stake)
			unhold(b.Escrow, ch, user, stake)
			return writeQD(w, b, wallet)
		})
	}
	if err != nil {
		// Still on disk as a hold, so the next load returns it.
		log.Printf("[ERROR] [QUICKDRAW] Could not release %d gold held in guild %s: %v", stake, guildID, err)
	}
}

// unhold takes stake off user's hold in ch, dropping what reaches zero.
func unhold(escrow map[uint64]map[uint64]int64, ch, user uint64, stake int64) {
	held := escrow[ch]
	if held == nil {
		return
	}
	if held[user] -= stake; held[user] <= 0 {
		delete(held, user)
	}
	if len(held) == 0 {
		delete(escrow, ch)
	}
}

// handleQuickdraw is /game quickdraw [stake]: open a lobby with the caller in it.
func (s *Service) handleQuickdraw(i *discordguard.Interaction) {
	o, named := i.Options[optStake]
	s.openQuickdraw(i, int64(o.Int), named)
}

// openQuickdraw opens a lobby for a command or a press on again, and reports whether it did.
// Every exit answers.
func (s *Service) openQuickdraw(i *discordguard.Interaction, stake int64, named bool) bool {
	if !s.quickdrawOn() {
		s.guard.Respond(i, "quickdraw is off right now", true)
		return false
	}
	if i.GuildID == "" {
		s.guard.Respond(i, "quickdraw runs in a server", true)
		return false
	}
	if !s.allowed(i.GuildID, i.ChannelID) {
		s.guard.Respond(i, "games are restricted to another channel", true)
		return false
	}
	guild, err1 := strconv.ParseUint(i.GuildID, 10, 64)
	ch, err2 := strconv.ParseUint(i.ChannelID, 10, 64)
	userID, name := interactionPlayer(i)
	user, err3 := strconv.ParseUint(userID, 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		s.guard.Respond(i, "something went wrong on peregrine's side; try again in a moment", true)
		return false
	}
	// Loads this guild's standings and refunds stale holds before anything new is held.
	if _, err := s.state(i.GuildID); err != nil {
		log.Printf("[QUICKDRAW] /%s %s: %v", commandName, quickdrawCommandName, err)
		s.guard.Respond(i, "something went wrong on peregrine's side; try again in a moment", true)
		return false
	}

	if !named {
		// The server's default ante, so a round is for something unless somebody says
		// otherwise.
		stake = s.opts.QuickdrawStake
	}
	// quickdrawLive also covers a round that ended and is still being paid, which the engine
	// has already forgotten.
	var v quickdraw.Verdict
	open := func(stake int64) error {
		return s.claim(i.ChannelID, quickdrawCommandName, func() error {
			if s.quickdrawLive(i.ChannelID) {
				return quickdraw.ErrBusy
			}
			var err error
			v, err = s.draws.Open(guild, ch, user, stake, time.Now())
			return err
		})
	}
	err := open(stake)
	switch {
	case errors.Is(err, errPlaying):
		s.guard.Respond(i, "a game is already running here", true)
		return false
	case errors.Is(err, quickdraw.ErrBusy):
		s.guard.Respond(i, "a round is already running here", true)
		return false
	case errors.Is(err, quickdraw.ErrStake):
		s.guard.Respond(i, fmt.Sprintf("a stake is 0 to %s gold", commas(int(s.draws.Rules().MaxStake))), true)
		return false
	case err != nil:
		s.guard.Respond(i, "too many rounds are running; try again in a minute", true)
		return false
	}
	if err := s.escrow(i.GuildID, ch, user, v.Debit); err != nil {
		s.draws.Leave(ch, user)
		if named || !errors.Is(err, errBroke) {
			s.refuseStake(i, err, v.Debit)
			return false
		}
		// Short of a default nobody chose: play for the record rather than refuse. Tried
		// at the hold itself, so no wallet read can go stale in between.
		if err := open(0); err != nil {
			s.guard.Respond(i, "a round is already running here", true)
			return false
		}
	}
	s.qdName(ch, user, name)

	msg, ok := s.guard.SendCard(i.ChannelID, s.qdCard(ch, v.Round)...)
	if !ok {
		// Nobody can join a lobby they cannot see; give the host's ante back.
		s.qdFinish(ch, s.draws.Abort(ch), false)
		s.guard.Respond(i, "couldn't post the round here", true)
		return false
	}
	s.mu.Lock()
	s.qdCards[ch] = msg.ID.String()
	s.mu.Unlock()
	s.noteStart(i.ChannelID, quickdrawCommandName)
	s.guard.Respond(i, "you're in; first shot after the draw wins", true)
	return true
}

func (s *Service) refuseStake(i *discordguard.Interaction, err error, stake int64) {
	if errors.Is(err, errBroke) {
		s.guard.Respond(i, fmt.Sprintf("you need %s gold for this round; check /%s", commas(int(stake)), walletCommandName), true)
		return
	}
	log.Printf("[QUICKDRAW] Could not hold a stake: %v", err)
	s.guard.Respond(i, "something went wrong on peregrine's side; try again in a moment", true)
}

// handleQuickdrawButton is a press on a card: join in the lobby, fire after it.
func (s *Service) handleQuickdrawButton(i *discordguard.Interaction) {
	ch, err1 := strconv.ParseUint(i.ChannelID, 10, 64)
	userID, name := interactionPlayer(i)
	user, err2 := strconv.ParseUint(userID, 10, 64)
	if err1 != nil || err2 != nil || s.draws == nil {
		s.guard.Acknowledge(i)
		return
	}
	if rest, ok := strings.CutPrefix(i.CustomID, qdAgain); ok {
		stake, err := strconv.ParseInt(strings.TrimPrefix(rest, ":"), 10, 64)
		if s.openQuickdraw(i, stake, err == nil) {
			s.guard.Delete(i.ChannelID, i.MessageID) // the new lobby replaces the old result
		}
		return
	}
	// A press on a card that is not this channel's live round (an old one, or one from before
	// a restart) is answered privately and changes nothing.
	s.mu.Lock()
	live := s.qdCards[ch] == i.MessageID
	s.mu.Unlock()
	if !live {
		s.guard.Respond(i, "that round is over", true)
		return
	}

	switch i.CustomID {
	case qdJoin:
		// The ante is held BEFORE the seat is taken. Seating first and escrowing after leaves a
		// window where the lobby closes in between; Leave no longer works then, and an unpaid
		// seat would be refunded or paid an ante it never put in.
		_, open := s.draws.Channel(ch)
		var stake int64
		if open != nil && open.Phase == quickdraw.Lobby && !slices.ContainsFunc(open.Players,
			func(p quickdraw.Player) bool { return p.User == user }) {
			stake = open.Stake
			if err := s.escrow(i.GuildID, ch, user, stake); err != nil {
				s.refuseStake(i, err, stake)
				return
			}
		}
		v := s.draws.Join(ch, user, time.Now())
		if v.Kind != quickdraw.Joined || v.Debit != stake {
			s.release(i.GuildID, ch, user, stake)
		}
		switch v.Kind {
		case quickdraw.Joined:
			if v.Debit != stake {
				// The round changed under the press (one ended, another opened); nothing held.
				s.draws.Leave(ch, user)
				s.guard.Respond(i, "that round is over", true)
				return
			}
			s.qdName(ch, user, name)
			_, r := s.draws.Channel(ch)
			if r == nil {
				s.guard.Acknowledge(i)
				return
			}
			s.guard.UpdateCard(i, s.qdCard(ch, *r)...)
		case quickdraw.Already:
			s.guard.Respond(i, "you're already in", true)
		case quickdraw.Full:
			s.guard.Respond(i, "this round is full", true)
		default:
			s.guard.Respond(i, "joining has closed", true)
		}
	case qdFire:
		if !s.qdArmed(ch, i.At) {
			s.guard.Respond(i, "it hasn't said steady yet", true)
			return
		}
		v := s.draws.Shoot(ch, user, uint64(i.ID), i.At, time.Now())
		switch v.Kind {
		case quickdraw.FalseStart:
			s.guard.Respond(i, "too early; you're out this round", true)
		case quickdraw.Hit:
			s.guard.Acknowledge(i)
		case quickdraw.Settled:
			if len(v.FalseStarts) > 0 {
				s.guard.Respond(i, "too early; you're out this round", true)
			} else {
				s.guard.Acknowledge(i)
			}
			s.qdFinish(ch, v, true)
		default:
			s.guard.Respond(i, "you're not in this round", true)
		}
	default:
		s.guard.Acknowledge(i)
	}
}

// Play is chat's way in: every guild message, before the learn gate, because a shot is a
// timestamp and not something to learn, "say anything" includes what the corpus refuses, and so
// does a word list: fuse takes "cracker", and the gate does not.
func (s *Service) Play(channelID, messageID, content, authorID, displayName string) {
	s.shootByMessage(channelID, messageID, authorID)
	s.partySay(channelID, messageID, content, authorID, displayName)
}

// houseReady is whether a guild's purse cooldown has passed.
//
// The purse is minted, so the cooldown is per GUILD, not per channel (busy channels must not
// multiply it), and any round ending restarts it (qdFinish).
func (s *Service) houseReady(guildID string) bool {
	guild, err := strconv.ParseUint(guildID, 10, 64)
	if err != nil || !s.opts.QuickdrawAuto {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.houseCooled(guild)
}

// houseCooled is houseReady's check. Caller holds mu.
func (s *Service) houseCooled(guild uint64) bool {
	last, seen := s.qdAuto[guild]
	return !seen || time.Since(last) >= s.opts.QuickdrawCooldown
}

// houseRound opens a free round with a purse, for the pool.
func (s *Service) houseRound(guildID, channelID string) bool {
	guild, err1 := strconv.ParseUint(guildID, 10, 64)
	ch, err2 := strconv.ParseUint(channelID, 10, 64)
	if err1 != nil || err2 != nil {
		return false
	}
	s.mu.Lock()
	if !s.houseCooled(guild) {
		s.mu.Unlock()
		return false // another channel in this guild won the race
	}
	prev, had := s.qdAuto[guild]
	s.qdAuto[guild] = time.Now()
	s.mu.Unlock()
	// A refusal before anything was posted gives the cooldown back; a refused post keeps it,
	// so an ignored or paused channel does not retry (and log) on every message.
	undo := func() {
		s.mu.Lock()
		if had {
			s.qdAuto[guild] = prev
		} else {
			delete(s.qdAuto, guild)
		}
		s.mu.Unlock()
	}

	if _, err := s.state(guildID); err != nil {
		log.Printf("[QUICKDRAW] No house round in %s: %v", channelID, err)
		undo()
		return false
	}
	var v quickdraw.Verdict
	err := s.claim(channelID, quickdrawCommandName, func() error {
		if s.quickdrawLive(channelID) {
			return quickdraw.ErrBusy
		}
		var err error
		v, err = s.draws.OpenHouse(guild, ch, 0, s.opts.QuickdrawPurse, time.Now())
		return err
	})
	if err != nil {
		undo() // a round opened in between, or too many are running
		return false
	}
	s.noteStart(channelID, quickdrawCommandName)
	msg, ok := s.guard.SendCard(channelID, s.qdCard(ch, v.Round)...)
	if !ok {
		s.draws.Abort(ch) // nothing was held, so nothing to pay back
		return false
	}
	s.mu.Lock()
	s.qdCards[ch] = msg.ID.String()
	s.mu.Unlock()
	return true
}

// shootByMessage is any message in a channel whose round is past its lobby: a shot at the time
// in the message's snowflake. It never consumes the message.
func (s *Service) shootByMessage(channelID, messageID, authorID string) {
	if !s.quickdrawOn() {
		return
	}
	ch, err1 := strconv.ParseUint(channelID, 10, 64)
	id, err2 := snowflake.Parse(messageID)
	user, err3 := strconv.ParseUint(authorID, 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return
	}
	if !s.qdArmed(ch, id.Time()) {
		return
	}
	if v := s.draws.Shoot(ch, user, uint64(id), id.Time(), time.Now()); v.Kind == quickdraw.Settled {
		s.qdFinish(ch, v, true)
	}
}

// qdArmed reports whether a shot at at counts at all: only from the moment Discord stamped the
// steady edit. The engine rules any shot in Steady a false start, and a message typed while the
// card still said lobby can reach it after the sweep closed the lobby; that is the queue's
// delay, not the player jumping the gun.
func (s *Service) qdArmed(ch uint64, at time.Time) bool {
	s.mu.Lock()
	steady, ok := s.qdSteady[ch]
	s.mu.Unlock()
	return ok && !at.Before(steady)
}

// quickdrawSweep moves every live round on by the clock. It walks the rounds with a card,
// not the engine's table, which also holds every channel's standings.
//
// The steady and draw edits run here, in order, because the draw is timed off them; the end of
// a round (a store write and an edit) goes to the dispatcher, so one channel's slow payout
// does not hold another's draw.
// ponytail: one channel's rate-limited draw edit still delays the next channel's; a worker
// per channel if that shows up as late draws.
func (s *Service) quickdrawSweep() {
	s.mu.Lock()
	live := make([]uint64, 0, len(s.qdCards))
	for ch := range s.qdCards {
		live = append(live, ch)
	}
	s.mu.Unlock()
	for _, ch := range live {
		v := s.draws.Tick(ch, time.Now())
		switch v.Kind {
		case quickdraw.Settled, quickdraw.Cancelled, quickdraw.Aborted:
			if s.dispatcher == nil || !s.dispatcher.Submit(func(context.Context) { s.qdFinish(ch, v, true) }) {
				s.qdFinish(ch, v, true)
			}
		default:
			s.qdApply(ch, v)
		}
	}
}

// qdApply shows what a clock verdict did.
func (s *Service) qdApply(ch uint64, v quickdraw.Verdict) {
	switch v.Kind {
	case quickdraw.Steadied:
		s.mu.Lock()
		msgID := s.qdCards[ch]
		s.mu.Unlock()
		at, ok := s.guard.EditCardAt(strconv.FormatUint(ch, 10), msgID, s.qdCard(ch, v.Round)...)
		if !ok {
			// The card did not change, so nobody saw steady: arm from now, and a shot from
			// before it still does not count.
			at = time.Now()
		}
		s.mu.Lock()
		s.qdSteady[ch] = at
		s.mu.Unlock()
	case quickdraw.DrawNow:
		// The verdict's round is Drawing (the edit in flight), which reads as steady; this
		// edit IS the draw, so it shows the draw.
		r := v.Round
		r.Phase = quickdraw.Live
		msg, chID := s.qdCard(ch, r), strconv.FormatUint(ch, 10)
		s.mu.Lock()
		msgID := s.qdCards[ch]
		s.mu.Unlock()
		at, ok := s.guard.EditCardAt(chID, msgID, msg...)
		if !ok {
			// No stamp, no fair judge: the round did not happen and every ante goes back.
			s.qdFinish(ch, s.draws.Abort(ch), true)
			return
		}
		s.qdApply(ch, s.draws.Drawn(ch, at, time.Now()))
	case quickdraw.Settled, quickdraw.Cancelled, quickdraw.Aborted:
		s.qdFinish(ch, v, true)
	}
}

// qdFinish pays a round that ended, stores the standings and clears the channel: a round that
// never happened takes its card with it at once, and a result stays up for the announcement
// TTL, like a solved puzzle.
//
// Credits, the cleared hold, the standings, the member records and the weekly gold go in ONE
// transaction, the wheel's rule, so a payout cannot half land. If it fails the hold is still on
// disk and comes back as a refund on the next load: the antes are safe, the winnings are not,
// which is why that is an Error.
func (s *Service) qdFinish(ch uint64, v quickdraw.Verdict, paint bool) {
	if v.Kind == quickdraw.Ignored {
		return // somebody else ended it first
	}
	st, _ := s.draws.Channel(ch)
	guildID := strconv.FormatUint(st.Guild, 10)
	names := s.qdTakeNames(ch)

	s.mu.Lock()
	msgID := s.qdCards[ch]
	delete(s.qdCards, ch)
	delete(s.qdSteady, ch)
	s.qdAuto[st.Guild] = time.Now() // any round ending restarts the house cooldown
	s.mu.Unlock()

	if store, err := s.corpora.For(guildID); err != nil {
		log.Printf("[ERROR] [QUICKDRAW] Could not pay a round in guild %s: %v", guildID, err)
	} else if err := s.qdCommit(store, guildID, ch, st, v, names); err != nil {
		log.Printf("[ERROR] [QUICKDRAW] Could not save a round in guild %s: %v", guildID, err)
	}

	if paint && msgID != "" {
		chID := strconv.FormatUint(ch, 10)
		if v.Kind == quickdraw.Settled && s.guard.EditCard(chID, msgID, s.qdResult(v, names)...) {
			s.manager.DeleteLater(chID, msgID)
		} else {
			s.guard.Delete(chID, msgID)
		}
	}
	if v.Kind == quickdraw.Settled && v.Winner != 0 {
		log.Printf("[QUICKDRAW] Round in channel %d won in %d ms, %d paid.", ch, v.MS, v.Credits[v.Winner])
	}
}

func (s *Service) qdCommit(store *storage.Store, guildID string, ch uint64, st quickdraw.State,
	v quickdraw.Verdict, names map[uint64]string) error {
	board := s.board(guildID)
	var encoded []byte
	// Weekly gold is what the round EARNED the winner: their own ante coming back is not.
	net := int64(0)
	if v.Winner != 0 {
		net = v.Credits[v.Winner] - v.Round.Stake
	}
	winner := strconv.FormatUint(v.Winner, 10)
	if board != nil && net > 0 {
		// The transaction writes a copy with the gold in; the live board takes it only once
		// that has landed, so a failed save cannot leave gold on the board and not in the
		// wallet.
		raw, err := json.Marshal(board)
		if err != nil {
			return err
		}
		var next leaderboard.Leaderboard
		if err := json.Unmarshal(raw, &next); err != nil {
			return err
		}
		next.AddGold(winner, names[v.Winner], int(net))
		if encoded, err = json.Marshal(&next); err != nil {
			return err
		}
	}
	members := s.draws.Members(st.Guild)
	err := store.Update(func(w *storage.Writer) error {
		b, err := readQD(&w.Reader)
		if err != nil {
			return err
		}
		wallet, err := readWallet(&w.Reader)
		if err != nil {
			return err
		}
		for u, g := range v.Credits {
			wallet[strconv.FormatUint(u, 10)] += int(g)
		}
		// This round's antes only: a new round in the channel may already hold its own.
		for _, p := range v.Round.Players {
			unhold(b.Escrow, ch, p.User, v.Round.Stake)
		}
		if b.Channels == nil {
			b.Channels = map[uint64]quickdraw.State{}
		}
		b.Channels[ch] = st
		b.Members = members
		if encoded != nil {
			if err := w.PutBlob(storage.BlobLeaderboard, "current", encoded); err != nil {
				return err
			}
		}
		return writeQD(w, b, wallet)
	})
	if err == nil && board != nil && net > 0 {
		board.AddGold(winner, names[v.Winner], int(net))
	}
	return err
}

// qdName remembers how to show a player for the round's life.
func (s *Service) qdName(ch, user uint64, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.qdNames[ch] == nil {
		s.qdNames[ch] = map[uint64]string{}
	}
	s.qdNames[ch][user] = name
}

func (s *Service) qdTakeNames(ch uint64) map[uint64]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.qdNames[ch]
	delete(s.qdNames, ch)
	return n
}

func (s *Service) qdNamesOf(ch uint64) map[uint64]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[uint64]string, len(s.qdNames[ch]))
	for k, v := range s.qdNames[ch] {
		out[k] = v
	}
	return out
}

// ---------------------------------------------------------------- the card

// qdCard is a running round's card. The draw is the one moment the whole game hangs on, so
// it changes the most at once: heading, accent and the button's colour.
func (s *Service) qdCard(ch uint64, r quickdraw.Round) []discord.LayoutComponent {
	names := s.qdNamesOf(ch)
	st, _ := s.draws.Channel(ch)
	head := "**quickdraw** · " + phaseWord(r.Phase)
	var sub string
	var body []discord.ContainerSubComponent
	var button discord.ButtonComponent
	accent := accentInfo

	switch r.Phase {
	case quickdraw.Lobby:
		sub = fmt.Sprintf("-# %s · closes <t:%d:R>", stakeLine(r.Stake, r.Purse), r.LobbyEnds.Unix())
		if facts := lobbyFacts(r, st, names, s.draws.Rules().BountyPer); len(facts) > 0 {
			body = append(body, discord.NewTextDisplay(readout(facts)))
		}
		body = append(body, discord.NewTextDisplay("-# when it says draw, hit fire or say anything; too early and you're out"))
		button = discord.NewPrimaryButton("join", qdJoin)
	case quickdraw.Steady, quickdraw.Drawing:
		accent = accentWarn
		sub = fmt.Sprintf("-# %s · %d in", stakeLine(r.Stake, r.Purse), len(r.Players))
		body = append(body, discord.NewTextDisplay("# steady"))
		button = discord.NewSecondaryButton("fire", qdFire)
	default: // Live: the draw.
		accent = accentOK
		sub = fmt.Sprintf("-# %s · %d in", stakeLine(r.Stake, r.Purse), len(r.Players))
		body = append(body, discord.NewTextDisplay("# draw"))
		button = discord.NewSuccessButton("fire", qdFire)
	}
	parts := append([]discord.ContainerSubComponent{discord.NewTextDisplay(head + "\n" + sub)}, body...)
	parts = append(parts, discord.NewActionRow(button))
	return []discord.LayoutComponent{discord.NewContainer(parts...).WithAccentColor(accent)}
}

// qdResult is the card a played round ends on, with one button for another.
func (s *Service) qdResult(v quickdraw.Verdict, names map[uint64]string) []discord.LayoutComponent {
	name := func(u uint64) string {
		if n := names[u]; n != "" {
			return n
		}
		return "someone"
	}
	var head, sub string
	var facts [][2]string
	accent := accentOK
	switch v.Winner {
	case 0:
		accent = accentIdle
		head, sub = "**quickdraw** · nobody hit", "-# nobody fired in time"
	default:
		head = fmt.Sprintf("**quickdraw** · %s wins", name(v.Winner))
		sub = fmt.Sprintf("-# %d ms after the draw", v.MS)
		if v.Best {
			sub += " · personal best"
		}
		facts = append(facts, runnersUp(v, name)...)
		if v.Pot > 0 {
			facts = append(facts, [2]string{"pot", commas(int(v.Pot))})
		}
		if v.Jackpot > 0 {
			facts = append(facts, [2]string{"jackpot", commas(int(v.Jackpot))})
		}
		if v.Purse > 0 {
			facts = append(facts, [2]string{"purse", commas(int(v.Purse))})
		}
		if v.Bounty > 0 {
			facts = append(facts, [2]string{"bounty", commas(int(v.Bounty))})
		}
	}
	if len(v.Credits) > 0 && v.Winner == 0 {
		facts = append(facts, [2]string{"antes", "returned"})
	}
	if out := outNames(v, name); out != "" {
		facts = append(facts, [2]string{"too early", out})
	}
	// Named only when they played: a gunslinger who sat this round out keeps the title, and
	// this round's names are all the card knows.
	if names[v.Gunslinger] != "" {
		facts = append(facts, [2]string{"gunslinger", fmt.Sprintf("%s, %d in a row", name(v.Gunslinger), v.Streak)})
	}
	parts := []discord.ContainerSubComponent{discord.NewTextDisplay(head + "\n" + sub)}
	if len(facts) > 0 {
		parts = append(parts, discord.NewTextDisplay(readout(facts)))
	}
	again := qdAgain
	if v.Round.Host != 0 { // a house round was free, so another is the default ante
		again += ":" + strconv.FormatInt(v.Round.Stake, 10)
	}
	parts = append(parts, discord.NewActionRow(discord.NewSecondaryButton("again", again)))
	return []discord.LayoutComponent{discord.NewContainer(parts...).WithAccentColor(accent)}
}

// runnersUp is second and third place with their times, which is what the losers want to see.
func runnersUp(v quickdraw.Verdict, name func(uint64) string) [][2]string {
	var shots []quickdraw.Player
	for _, p := range v.Round.Players {
		if !p.Out && p.ID != 0 && p.User != v.Winner {
			shots = append(shots, p)
		}
	}
	slices.SortFunc(shots, func(a, b quickdraw.Player) int {
		return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.ID, b.ID))
	})
	var out [][2]string
	for i, p := range shots[:min(len(shots), 2)] {
		ms := max(p.At.Sub(v.Round.Drawn).Milliseconds(), 1)
		out = append(out, [2]string{[]string{"2nd", "3rd"}[i], fmt.Sprintf("%s, %d ms", name(p.User), ms)})
	}
	return out
}

func outNames(v quickdraw.Verdict, name func(uint64) string) string {
	var out []string
	for _, p := range v.Round.Players {
		if p.Out {
			out = append(out, name(p.User))
		}
	}
	return strings.Join(out, ", ")
}

func phaseWord(p quickdraw.Phase) string {
	switch p {
	case quickdraw.Lobby:
		return "lobby"
	case quickdraw.Live:
		return "draw"
	default:
		return "steady"
	}
}

func stakeLine(stake, purse int64) string {
	line := commas(int(stake)) + " gold each"
	if stake == 0 {
		line = "for the record"
		if purse > 0 {
			line = "free to join"
		}
	}
	if purse > 0 {
		line += " · " + commas(int(purse)) + " gold to the winner"
	}
	return line
}

func lobbyFacts(r quickdraw.Round, st quickdraw.State, names map[uint64]string, bountyPer int64) [][2]string {
	in := make([]string, 0, len(r.Players))
	for _, p := range r.Players {
		if n := names[p.User]; n != "" {
			in = append(in, n)
		}
	}
	var facts [][2]string
	if len(in) > 0 {
		facts = append(facts, [2]string{"in", strings.Join(in, ", ")})
	}
	// An empty lobby's pot is the purse, which the line above already says.
	if pot := int(r.Stake)*len(r.Players) + int(r.Purse); pot > 0 && len(in) > 0 {
		facts = append(facts, [2]string{"pot", commas(pot)})
	}
	if st.Jackpot > 0 {
		facts = append(facts, [2]string{"jackpot", commas(int(st.Jackpot))})
	}
	// The engine pays a bounty only when the gunslinger is in the round and somebody else
	// wins, so the lobby promises one only then.
	if who := names[st.Gunslinger]; who != "" && st.Streak > 0 {
		facts = append(facts, [2]string{"bounty", fmt.Sprintf("%s on %s", commas(int(bountyPer*int64(st.Streak))), who)})
	}
	return facts
}

// readout is DESIGN.md's facts grid: a code block, the key column as wide as the longest key
// plus two. Backticks in a value (a name) would close the block, so they are dropped.
func readout(facts [][2]string) string {
	width := 0
	for _, f := range facts {
		width = max(width, len(f[0]))
	}
	var b strings.Builder
	b.WriteString("```\n")
	for _, f := range facts {
		fmt.Fprintf(&b, "%-*s%s\n", width+2, f[0], strings.ReplaceAll(f[1], "`", ""))
	}
	b.WriteString("```")
	return b.String()
}
