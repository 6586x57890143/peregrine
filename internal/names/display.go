package names

import (
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

// Users is the part of disgo's REST client Display needs for somebody who is no longer a
// member. rest.Rest satisfies it.
type Users interface {
	GetUser(userID snowflake.ID, opts ...rest.RequestOpt) (*discord.User, error)
}

// Display resolves a user ID to the best available name: guild nickname, then global name,
// then username, then the raw ID.
//
// Two sources, cheapest first, and the order is the point.
//
//  1. members, which in production is NewCachedSession: bounded, with a TTL, shared with the
//     ingest and mention paths, and seeded from every message the bot sees (Note), so the
//     people a leaderboard asks about, who have just been talking, cost nothing. disgo keeps
//     no member cache without the privileged members intent, which is why the seeding exists:
//     without it every name here would be a REST call (M18's problem, back again).
//  2. A plain User lookup for somebody who has left the guild, which is the case a GLOBAL
//     leaderboard makes ordinary rather than rare: it ranks people the viewer's guild has
//     never had as members.
//
// The ID fallback is deliberate rather than an error path. A leaderboard that omits whoever has
// left the server silently loses entries, and one that fails entirely because of a single
// departed member is worse than one showing a number for them.
//
// It lives here rather than in a plugin because two of them ask the question: chat's
// !leaderboard and games' /leaderboard. Two copies of one question, differing only in what each
// throws away, is the shape Spellings above exists to have collapsed once already.
func Display(users Users, members Session, guildID, userID string) string {
	if m := member(members, guildID, userID); m != nil {
		if name := Primary(m.User, m).Name; name != "" {
			return name
		}
	}
	if users != nil {
		if id, err := snowflake.Parse(userID); err == nil {
			if u, err := users.GetUser(id); err == nil && u != nil {
				if name := Primary(*u, nil).Name; name != "" {
					return name
				}
			}
		}
	}
	return userID
}
