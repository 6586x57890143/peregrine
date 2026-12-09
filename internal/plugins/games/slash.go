package games

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/6586x57890143/peregrine/internal/discordguard"
	"github.com/6586x57890143/peregrine/internal/names"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"

	"github.com/6586x57890143/skua/game/party"
	"github.com/6586x57890143/skua/game/quickdraw"
	"github.com/6586x57890143/skua/game/scramble"
)

// The slash command: the first application command peregrine has ever registered.
//
// SPEC.md section 10 has carried "whether it should be a real slash command, which is
// registration work peregrine has never done" as an open question since M11b. This settles half
// of it, on the feature that wanted it most rather than on the kill switch, because a word game
// is a safe place to learn the surface: the worst outcome of getting it wrong is a puzzle that
// does not start.
//
// # What the slash command buys that the bang command cannot
//
// An EPHEMERAL refusal. M21b had to make !wordgame refuse in silence, because answering a
// non-admin in the channel advertises that the command exists and that they are not allowed to
// use it, which is an invitation. The cost was that a legitimate operator whose command did
// nothing had to read the log to find out why, and the case that actually bit was theirs: with
// PEREGRINE_BOOTSTRAP_ADMIN_USER_ID unset, Authorized fails closed and refuses everybody
// including the person who deployed the bot. An ephemeral reply says no to the person who asked
// and to nobody else, which is the answer that dilemma never had.
//
// Permissions arrive already computed in the interaction payload, so this path needs no state
// cache lookup and no REST call at all. The bang path resolves the same Requester from the state
// cache; both feed the one Authorized.
//
// # The bang command is not removed
//
// A soft move. !wordgame still works, so nobody's muscle memory breaks and a server whose members
// have not refreshed their client is not locked out. The slash command is the blessed path, and
// the one that gets the ephemeral answers.

// commandName is /game, and every game is a subcommand of it (M37): /game wordgame, /game
// wheel, and whatever comes next is one more subcommand rather than one more top-level command
// in everybody's picker. The scramble's subcommand keeps the bang command's name, so
// !wordgame and /game wordgame are visibly the same thing.
//
// Registration is a bulk overwrite, so the old /wordgame and /wheel disappear on the first
// start with this build rather than lingering beside it.
const commandName = "game"

// subWordgame is the scramble's subcommand. The wheel's is wheelCommandName.
const subWordgame = "wordgame"

// configCommandName is the settings command. A SECOND command rather than a subcommand tree or
// more options on the first, because the two are different jobs with different audiences: one
// starts a puzzle everybody sees, the other changes where puzzles happen and answers only the
// operator. Overloading /wordgame would also have meant every start of a game carrying four
// options that have nothing to do with starting one.
//
// There is deliberately no bang equivalent. commandFor accepts exactly two tokens whose first is
// the command, which is what keeps "you should try !wordgame sometime" ordinary chat, and
// "mode interval" is three; and a settings answer wants to be ephemeral for the reason M21b
// states about refusals.
const configCommandName = "wordgame-config"

// boardCommandName is /leaderboard, M32.
//
// A THIRD command rather than an option on either of the other two, for the reason
// wordgame-config is separate from wordgame: these are different jobs with different
// audiences. It is also the only command here that answers PUBLICLY, because a leaderboard is
// the one thing this package produces that the whole channel wants to see.
//
// !leaderboard is not removed, exactly as !wordgame was not. It posts the same board with the
// same buttons; what the slash form adds is the scope option, which a bang command whose
// arguments must stay one token cannot carry.
const boardCommandName = "leaderboard"

const (
	optWord  = "word"
	optCount = "count"

	optChannel  = "channel"
	optGame     = "game"
	optMode     = "mode"
	optInterval = "interval"
	optReset    = "reset"
	optAllow    = "allow"
	optDeny     = "deny"

	optScope = "scope"
)

// The channel option's three verbs. Verbs rather than a channel argument, because the answer is
// almost always "here": an operator types the command in the channel they want puzzles in, and a
// channel picker would let them bind a voice channel or a category the bot cannot post to.
const (
	channelBind     = "bind"
	channelUnbind   = "unbind"
	channelAnywhere = "anywhere"
)

// The game option's values: which allowlist the channel verb edits. The scramble is the
// default, so every /wordgame-config written before the wheel existed means what it meant.
const (
	gameScramble = "scramble"
	gameWheel    = "wheel"
)

// offered is which games' commands exist.
type offered struct {
	scramble, math, quickdraw, wheel bool
	party                            []string
}

// definitions is what gets registered.
//
// /game wordgame has two optional options, mirroring the bang command's single argument:
// "!wordgame banana" and "!wordgame 5" are one command with an argument, and the slash form
// should not be a different shape of it. The subcommand level is per GAME, not per argument.
//
// on FILTERS rather than decorating, and it exists because /leaderboard does not belong
// to the word-game feature. !leaderboard has never been gated on which games are on,
// since its chat half reads the stats bucket, which is populated on every message; registering
// the slash form only when games are on would have made the two disagree. The other direction is
// the knob-wired-to-nothing shape: a /game wordgame visible in every client for a feature that is off
// is a command whose only possible answer is a refusal.
func definitions(on offered) []discord.ApplicationCommandCreate {
	guildOnly := []discord.InteractionContextType{discord.InteractionContextTypeGuild}
	defs := []discord.ApplicationCommandCreate{discord.SlashCommandCreate{
		Name:        boardCommandName,
		Description: "Show this week's leaderboard",
		Contexts:    guildOnly,
		Options: []discord.ApplicationCommandOption{
			discord.ApplicationCommandOptionString{
				Name:        optScope,
				Description: "This server, or every server the bot is in",
				Choices: []discord.ApplicationCommandOptionChoiceString{
					{Name: "this server", Value: string(scopeLocal)},
					{Name: "every server", Value: string(scopeGlobal)},
				},
			},
		},
	}}
	if on.wheel || on.quickdraw {
		defs = append(defs, discord.SlashCommandCreate{
			Name:        walletCommandName,
			Description: "Your gold in this server, and what you won this week",
			Contexts:    guildOnly,
		})
	}
	if !on.scramble && !on.math && !on.quickdraw && !on.wheel && len(on.party) == 0 {
		return defs
	}
	game := discord.SlashCommandCreate{Name: commandName, Description: "Start a game", Contexts: guildOnly}
	if on.scramble {
		game.Options = append(game.Options, wordgameSubcommand())
	}
	if on.math {
		game.Options = append(game.Options, discord.ApplicationCommandOptionSubCommand{
			Name:        gameMath,
			Description: "Start a mental math puzzle",
			Options:     []discord.ApplicationCommandOption{countOption()},
		})
	}
	if on.wheel {
		game.Options = append(game.Options, discord.ApplicationCommandOptionSubCommand{
			Name:        wheelCommandName,
			Description: "Open a wheel lobby in this channel",
		})
	}
	if on.quickdraw {
		game.Options = append(game.Options, discord.ApplicationCommandOptionSubCommand{
			Name:        quickdrawCommandName,
			Description: "Open a quickdraw: first shot after the draw takes the pot",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionInt{
					Name:        optStake,
					Description: "Gold each player puts in (default: the server's ante; 0 plays for the record)",
					MinValue:    new(0),
					MaxValue:    new(int(quickdraw.Standard().MaxStake)),
				},
			},
		})
	}
	for _, p := range partyGames {
		if slices.Contains(on.party, p.name) {
			game.Options = append(game.Options, discord.ApplicationCommandOptionSubCommand{
				Name: p.name, Description: p.about,
			})
		}
	}
	return append(defs, game, configCommand(on.wheel))
}

func wordgameSubcommand() discord.ApplicationCommandOptionSubCommand {
	return discord.ApplicationCommandOptionSubCommand{
		Name:        subWordgame,
		Description: "Start a word scramble puzzle",
		Options: []discord.ApplicationCommandOption{
			discord.ApplicationCommandOptionString{
				Name:        optWord,
				Description: "Plant a specific word instead of drawing one",
			},
			countOption(),
		},
	}
}

func countOption() discord.ApplicationCommandOptionInt {
	return discord.ApplicationCommandOptionInt{
		Name:        optCount,
		Description: "Run a gauntlet of this many puzzles, back to back",
		MinValue:    new(1),
		MaxValue:    new(50),
	}
}

// configCommand is /wordgame-config. The game option picks between the two channel lists, so it
// exists only while the wheel, the one game with its own list, does.
func configCommand(wheelOn bool) discord.SlashCommandCreate {
	def := discord.SlashCommandCreate{
		Name:        configCommandName,
		Description: "Show or change where and how games run",
		Contexts:    []discord.InteractionContextType{discord.InteractionContextTypeGuild},
		Options: []discord.ApplicationCommandOption{
			discord.ApplicationCommandOptionString{
				Name:        optChannel,
				Description: "Bind games to this channel, unbind them, or allow anywhere",
				Choices: []discord.ApplicationCommandOptionChoiceString{
					{Name: "bind this channel", Value: channelBind},
					{Name: "unbind this channel", Value: channelUnbind},
					{Name: "allow anywhere", Value: channelAnywhere},
				},
			},
			discord.ApplicationCommandOptionString{
				Name:        optMode,
				Description: "Start games when a channel is busy, or on a timer",
				Choices: []discord.ApplicationCommandOptionChoiceString{
					{Name: "activity", Value: string(ModeActivity)},
					{Name: "interval", Value: string(ModeInterval)},
				},
			},
			discord.ApplicationCommandOptionInt{
				Name:        optInterval,
				Description: "Minutes between games in interval mode",
				MinValue:    new(int(minInterval / time.Minute)),
				MaxValue:    new(int(maxInterval / time.Minute)),
			},
			discord.ApplicationCommandOptionBool{
				Name:        optReset,
				Description: "Write the environment's values back over the stored ones",
			},
			discord.ApplicationCommandOptionMentionable{
				Name:        optAllow,
				Description: "Let this role or member start puzzles",
			},
			discord.ApplicationCommandOptionMentionable{
				Name:        optDeny,
				Description: "Stop this role or member starting puzzles",
			},
		},
	}
	if wheelOn {
		def.Options = append(def.Options, discord.ApplicationCommandOptionString{
			Name:        optGame,
			Description: "Which games the channel option applies to (default: all but the wheel)",
			Choices: []discord.ApplicationCommandOptionChoiceString{
				{Name: "all but the wheel", Value: gameScramble},
				{Name: "the wheel", Value: gameWheel},
			},
		})
	}
	return def
}

func (s *Service) registerCommands() {
	if s.client == nil || s.client.ApplicationID == 0 {
		log.Println("[WORDGAME] No application identity, so /game was not registered. The bang " +
			"command still works.")
		return
	}
	defs := definitions(offered{scramble: s.opts.Enabled, math: s.mathOn(),
		quickdraw: s.quickdrawOn(), wheel: s.wheelOn(), party: s.opts.Party})
	if s.opts.Learning != nil {
		defs = append(defs, learnCommand())
	}
	s.guard.RegisterCommands(s.client.ApplicationID, defs)
}

// users is the REST that resolves a name nobody's member cache has, or nil with no client.
func (s *Service) users() names.Users {
	if s.client == nil {
		return nil
	}
	return s.client.Rest
}

// onInteraction is the gateway handler, registered in Init.
//
// Init rather than Start, for the reason chat.Init states about its own handlers: disgo
// begins dispatching inside OpenGateway, which happens between Init and Start, so a handler
// registered in Start drops everything that arrived in that window.
//
// It rejects cheaply and then hands off to the dispatcher, matching tuning.onReaction. The
// dispatcher drops rather than blocking, which for an interaction means the person who ran the
// command sees Discord's own "did not respond" after three seconds. That is worse than for a
// reaction and still better than growing goroutines without bound: a queue full enough to drop
// interactions is a bot in trouble, and the drop count is reported.
func (s *Service) onInteraction(e *events.InteractionCreate) {
	if e == nil || e.Interaction == nil {
		return
	}
	i := discordguard.FromDiscord(e.Interaction)
	// The member rides on every guild interaction; noting it is one map write, and it is what
	// lets the leaderboard name the people who play without asking Discord.
	if n, ok := s.members.(names.Noter); ok && i.Member != nil {
		if g, err := snowflake.Parse(i.GuildID); err == nil {
			m := *i.Member
			m.User, m.GuildID = i.User, g
			n.Note(g, m)
		}
	}
	s.route(i)
}

// route hands an interaction to its handler. Split from onInteraction so tests drive it with a
// plain Interaction.
func (s *Service) route(i *discordguard.Interaction) {
	var name string
	var handle func(*discordguard.Interaction)
	switch i.Type {
	case discord.InteractionTypeApplicationCommand:
		name = i.Command
		switch name {
		case commandName:
			sub := i.Sub
			name += " " + sub
			switch sub {
			case subWordgame:
				handle = s.handleInteraction
			case gameMath:
				handle = s.handleMath
			case wheelCommandName:
				handle = s.handleWheel
			case quickdrawCommandName:
				handle = s.handleQuickdraw
			case party.Fuse, party.Dive, party.Flash, party.Closest:
				handle = s.handleParty
			default:
				// A subcommand this build does not register: a client with a stale command
				// list, since registration is a bulk overwrite and propagation is not instant.
				return
			}
		case configCommandName:
			handle = s.handleConfig
		case learnCommandName:
			if s.opts.Learning == nil {
				return
			}
			handle = s.handleLearnConfig
		case boardCommandName:
			handle = s.handleLeaderboard
		case walletCommandName:
			handle = s.handleWallet
		default:
			return
		}
	case discord.InteractionTypeComponent:
		// M32's buttons and M35's. Routed on the custom_id prefix, and each handler checks its
		// own prefix again, so a press on somebody else's message is ignored rather than
		// answered with the wrong thing.
		name = i.CustomID
		handle = s.handleBoardButton
		switch {
		case strings.HasPrefix(name, wheelPrefix+":"):
			handle = s.handleWheelButton
		case strings.HasPrefix(name, qdPrefix+":"):
			handle = s.handleQuickdrawButton
		case strings.HasPrefix(name, partyPrefix+":"):
			handle = s.handlePartyButton
		case strings.HasPrefix(name, learnPrefix+":"):
			handle = s.handleLearnSelect
		}
	case discord.InteractionTypeModalSubmit:
		// Only the wheel opens forms, and its handler ignores an id that is not its own.
		name = i.CustomID
		handle = s.handleWheelModal
	default:
		// Autocomplete is not registered, so anything else is either another application's
		// event or a shape this build does not know.
		return
	}

	if s.dispatcher == nil {
		// No dispatcher means Init never ran, which cannot happen in production. Handled
		// inline rather than dropped, so a test does not need one.
		handle(i)
		return
	}
	if !s.dispatcher.Submit(func(context.Context) { handle(i) }) {
		log.Printf("[WORDGAME] Dropped an interaction (%s): the work queue is full.", name)
	}
}

// handleInteraction runs the command and answers the person who ran it.
//
// EVERY exit answers. An interaction that is never responded to shows the caller a red "the
// application did not respond" after three seconds, which is the slash-command version of
// finding 32: the bot's silence in a channel is a design decision, and a caller unable to tell
// whether their command worked is a bug. That is the opposite discipline from the bang command,
// which stays silent on purpose, and the difference is exactly that this answer is private.
func (s *Service) handleInteraction(i *discordguard.Interaction) {
	if !s.scrambleOn() {
		s.guard.Respond(i, "word games are off right now", true)
		return
	}
	s.handlePuzzle(i, "")
}

// handleMath is /game math, on the scramble's rules.
func (s *Service) handleMath(i *discordguard.Interaction) {
	if !s.mathOn() {
		s.guard.Respond(i, "math is off right now", true)
		return
	}
	s.handlePuzzle(i, gameMath)
}

func (s *Service) handlePuzzle(i *discordguard.Interaction, kind string) {
	who := interactionRequester(i)
	if !s.MayStart(i.GuildID, who) {
		if len(s.opts.AdminUserIDs) == 0 {
			log.Printf("[WORDGAME] /%s in %s was refused because "+
				"PEREGRINE_BOOTSTRAP_ADMIN_USER_ID is unset, the caller is not a guild "+
				"administrator, and no role or member has been granted it with /%s, so the "+
				"check fails closed and refuses everyone.",
				commandName, i.ChannelID, configCommandName)
		} else {
			log.Printf("[WORDGAME] /%s in %s from %s was refused: not the configured admin, "+
				"not a guild administrator, and not granted.",
				commandName, i.ChannelID, who.UserID)
		}
		// Ephemerally, which is the whole point: the person who asked learns why, and nobody
		// else learns that the command exists.
		s.guard.Respond(i, "you need Administrator here, or a role an admin has allowed with /"+
			configCommandName+", to start a puzzle", true)
		return
	}

	if !s.allowed(i.GuildID, i.ChannelID) {
		s.guard.Respond(i, "word games are restricted to another channel", true)
		return
	}

	word, count := interactionArgs(i)
	switch {
	case count > 0:
		s.startGauntletFor(i, kind, count)
	default:
		s.startWordFor(i, kind, word)
	}
}

// startWordFor starts one puzzle, for the scramble optionally on a planted word.
//
// The acknowledgement is ephemeral and the PUZZLE is a normal channel post, which is the split
// that makes a slash command better than a bang command here: the thing everybody is meant to
// see goes to the channel, and the thing only the operator needs goes to the operator. It also
// means the command does not leave its own invocation sitting above the puzzle.
func (s *Service) startWordFor(i *discordguard.Interaction, kind, word string) {
	g, err := s.claimPuzzle(i.ChannelID, kind, word)
	switch {
	case err == nil:
	case inProgress(err):
		s.guard.Respond(i, "a game is already running here", true)
		return
	case errors.Is(err, scramble.ErrUnusableWord):
		minLen, maxLen := s.manager.WordBounds()
		s.guard.Respond(i, fmt.Sprintf(
			"cannot scramble that. a puzzle word is %d to %d letters, letters only, and "+
				"needs at least two different ones", minLen, maxLen), true)
		return
	default:
		log.Printf("[WORDGAME] /%s failed to start a game: %v", commandName, err)
		s.guard.Respond(i, "something went wrong starting that", true)
		return
	}

	if !s.announce(g) {
		s.manager.Abandon(i.ChannelID)
		// The guard refused the puzzle, so the operator is told rather than left watching an
		// empty channel. This is the case M21b could only put in the log.
		s.guard.Respond(i, "could not post there: the channel is on the ignore list, or "+
			"writes are paused", true)
		return
	}
	s.guard.Respond(i, "posted", true)
	log.Printf("[WORDGAME] Started a game in channel %s from /%s.", i.ChannelID, commandName)
}

// startGauntletFor is /game wordgame or /game math with count:<n>.
func (s *Service) startGauntletFor(i *discordguard.Interaction, kind string, n int) {
	queued, err := s.claimRun(i.ChannelID, kind, n)
	switch {
	case err == nil:
	case errors.Is(err, errPlaying):
		s.guard.Respond(i, "a game is already running here", true)
		return
	case errors.Is(err, scramble.ErrGauntletInProgress):
		remaining, total := s.manager.Gauntlet(i.ChannelID)
		s.guard.Respond(i, fmt.Sprintf(
			"a gauntlet is already running here: %d of %d to go", remaining, total), true)
		return
	default:
		log.Printf("[WORDGAME] /%s failed to queue a gauntlet: %v", commandName, err)
		s.guard.Respond(i, "something went wrong starting that", true)
		return
	}

	// Answered BEFORE the first puzzle goes up, because an interaction has three seconds and
	// starting a puzzle is a REST call of its own. The alternative is a deferred response, which
	// is a second shape of answer to maintain for no gain here.
	msg := fmt.Sprintf("gauntlet of %d starting", queued)
	if queued < n {
		// Said, rather than silently clamped. An operator who asked for fifty and got ten
		// should learn that from the bot rather than by counting.
		msg = fmt.Sprintf("gauntlet of %d starting (%d is the most I queue at once)",
			queued, queued)
	}
	s.guard.Respond(i, msg, true)

	s.start(i.ChannelID)
	log.Printf("[WORDGAME] Gauntlet of %d queued in channel %s from /%s.",
		queued, i.ChannelID, commandName)
}

// interactionRequester reads who ran the command and what they may do.
//
// Member.Permissions is Discord's own computed permission set for this user in this channel,
// shipped in the payload, so this path makes no REST call and consults no cache. The bang path
// has to ask the state cache for the same number; both feed the one Authorized.
//
// A DM has no Member and therefore no permissions, which leaves the zero value and fails closed.
// That is right rather than merely safe: there is no channel for a puzzle to be posted in.
func interactionRequester(i *discordguard.Interaction) Requester {
	if i == nil || i.User.ID == 0 {
		return Requester{}
	}
	return Requester{UserID: i.User.ID.String(), Permissions: int64(i.Permissions), Roles: i.Roles}
}

// interactionArgs pulls the two optional options out, with the same meanings the bang command's
// single argument has.
//
// A count wins over a word when somebody supplies both, because a gauntlet of planted words is
// not a thing this feature does and refusing the combination would mean an error message for a
// request that has an obvious reading.
func interactionArgs(i *discordguard.Interaction) (word string, count int) {
	if i == nil {
		return "", 0
	}
	return strings.ToLower(strings.TrimSpace(i.Options[optWord].String)), i.Options[optCount].Int
}

// handleConfig is /wordgame-config: show the settings, or change them.
//
// # It is NOT gated on allowed()
//
// Every other path here refuses a channel that is not on the allowlist, and this one must not:
// the command an operator runs to bind the channel they are standing in cannot require that
// channel to already be bound. That is the same trap as an authorization check that fails open on
// an empty string, in the other direction, and it would make the feature unrecoverable from
// Discord once somebody bound the wrong channel.
//
// Every exit answers, ephemerally, for the reason handleInteraction states: an interaction with no
// response shows the caller Discord's own red failure after three seconds, and a settings command
// that appears to do nothing is worse than one that says no.
func (s *Service) handleConfig(i *discordguard.Interaction) {
	who := interactionRequester(i)
	if !s.Authorized(who) {
		if len(s.opts.AdminUserIDs) == 0 {
			log.Printf("[WORDGAME] /%s in %s was refused because "+
				"PEREGRINE_BOOTSTRAP_ADMIN_USER_ID is unset and the caller is not a guild "+
				"administrator, so the check fails closed and refuses everyone.",
				configCommandName, i.ChannelID)
		} else {
			log.Printf("[WORDGAME] /%s in %s from %s was refused: not the configured admin and "+
				"not a guild administrator.", configCommandName, i.ChannelID, who.UserID)
		}
		s.guard.Respond(i, "you need Administrator here to change word-game settings", true)
		return
	}

	a := readConfig(i)
	if a == (configArgs{}) {
		// No options is a read. The command with nothing filled in is how an operator asks what
		// the bot is currently doing, which is the question the log line at startup answers once
		// and then scrolls away.
		s.guard.RespondCard(i, true, s.snapshot(i.GuildID).panel(nil, s.wheelOn())...)
		return
	}

	var notes []string
	set := s.update(i.GuildID, func(set *settings) {
		if a.reset {
			// Applied FIRST, so an operator can reset and set something in one command rather
			// than watching their change be overwritten by the reset in the same call.
			//
			// The grants SURVIVE it, which is the one asymmetry here. Reset means "write the
			// environment's values back", and the environment has nothing to say about who may
			// start a game: there is no value to write back, so the alternative is not a reset
			// but a silent mass revocation, in the command an operator reaches for when they
			// are trying to make an .env edit take effect.
			roles, users := set.StarterRoles, set.StarterUsers
			*set = s.seed()
			set.StarterRoles, set.StarterUsers = roles, users
			notes = append(notes, "reset to the values this process started with, keeping who "+
				"may start games")
		}
		if a.allow.id != "" {
			set.grant(a.allow, true)
			notes = append(notes, "granted "+a.allow.String()+" the right to start word games")
		}
		if a.deny.id != "" {
			// After allow, so passing the same target to both is a revoke rather than whichever
			// the option order happened to be.
			set.grant(a.deny, false)
			notes = append(notes, "revoked "+a.deny.String())
		}
		// The game picks the list; the three verbs are the same for both. An unknown game is
		// refused rather than defaulted, because binding the scramble when the operator meant
		// the wheel is a change they did not ask for.
		list, game := &set.Channels, "games"
		switch a.game {
		case "", gameScramble:
		case gameWheel:
			list, game = &set.WheelChannels, "the wheel"
		default:
			notes = append(notes, "ignored an unknown game "+strconv.Quote(a.game))
			a.channel = ""
		}
		switch a.channel {
		case channelBind:
			if !slices.Contains(*list, i.ChannelID) {
				*list = append(*list, i.ChannelID)
			}
			notes = append(notes, game+" bound to this channel")
		case channelUnbind:
			*list = slices.DeleteFunc(*list, func(id string) bool {
				return id == i.ChannelID
			})
			// Said out loud, because an empty allowlist means ANYWHERE and unbinding the last
			// channel therefore does the opposite of what "unbind" sounds like. An operator who
			// tightened the list one channel at a time should not discover that by watching a
			// puzzle appear somewhere else.
			if len(*list) == 0 {
				notes = append(notes, "unbound this channel, and that was the last one, so "+
					game+" can now run anywhere")
			} else {
				notes = append(notes, game+" unbound from this channel")
			}
		case channelAnywhere:
			*list = nil
			notes = append(notes, game+" can run anywhere")
		}
		// Checked against the two known modes rather than trusted, even though Discord only
		// offers those two choices: an interaction payload is user input at a trust boundary, and
		// an unrecognized mode is neither activity nor interval, so puzzles would simply stop
		// starting with nothing to say why.
		switch Mode(a.mode) {
		case ModeActivity, ModeInterval:
			set.Mode = Mode(a.mode)
			notes = append(notes, "mode is "+a.mode)
		case "":
		default:
			notes = append(notes, "ignored an unknown mode "+strconv.Quote(a.mode))
		}
		if a.minutes > 0 {
			set.Interval = clampInterval(time.Duration(a.minutes) * time.Minute)
			notes = append(notes, "interval is "+set.Interval.String())
		}
	})

	log.Printf("[WORDGAME] %s changed the settings via /%s: %s",
		who.UserID, configCommandName, set)
	// The change AND the resulting state, because a diff alone leaves an operator guessing at
	// what the other two dials are, and interval mode with an interval nobody has checked is the
	// combination that surprises people.
	s.guard.RespondCard(i, true, set.panel(notes, s.wheelOn())...)
}

// clampInterval keeps a requested period inside the bounds Discord's own option only asks
// politely about. An interaction payload is user input at a trust boundary like any other.
func clampInterval(d time.Duration) time.Duration {
	return min(max(d, minInterval), maxInterval)
}

// configArgs is one invocation of /wordgame-config.
//
// A struct rather than a return list, because it is six values now and a caller passing an
// adjacent pair of strings in the wrong order is exactly what Requester is a struct to avoid.
// Comparable on purpose: handleConfig tests it against its zero value to recognize the
// no-options form, which is how an operator asks what the bot is currently doing.
type configArgs struct {
	channel string
	game    string
	mode    string
	minutes int
	reset   bool

	allow mention
	deny  mention
}

// readConfig reads the optional options.
//
// All of them are optional and any combination is legal, because they are independent dials
// rather than alternatives: "bind here, switch to interval every 20 minutes and let the mods
// start puzzles" is one intention and should be one command.
func readConfig(i *discordguard.Interaction) configArgs {
	var a configArgs
	if i == nil {
		return a
	}
	o := i.Options
	a.channel = o[optChannel].String
	a.game = o[optGame].String
	a.mode = o[optMode].String
	a.minutes = o[optInterval].Int
	a.reset = o[optReset].Bool
	a.allow = mention{id: o[optAllow].Mention, isRole: o[optAllow].Role}
	a.deny = mention{id: o[optDeny].Mention, isRole: o[optDeny].Role}
	return a
}
