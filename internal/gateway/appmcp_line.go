package gateway

import (
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
)

// Where an app MCP call waits its turn. A call goes in once it has passed every check that can refuse it
// (the proof, the token, its session, what the developer exposed, the arguments) and before anything is
// run for it, but for the hook that runs before a write to PostgREST. It makes one trip through one lane and
// nothing it does needs a second turn: a function it runs calls the project's API with an ordinary user
// token, which is not an app MCP call.
//
// Nothing else is in the line. The app MCP's short routes (verify, models, key, origins) and the
// project's own API traffic never come here.

// callLine is the project's lanes. They are apart so that what is slow in one cannot hold up another, and
// every cap, the per-user one included, is counted per lane for the same reason: a user with ten slow
// functions running can still read.
type callLine struct {
	// rest feeds PostgREST, whose connections the project's normal API shares.
	rest *lane
	// functions feeds the functions worker.
	functions *lane
	// transactions feeds the transaction pool (internal/txwrite): SQL tools, bulk and nested writes.
	transactions *lane
}

func newCallLine(cfg *config.Config) callLine {
	set := cfg.AppMCPLine()
	lane := func(name string, size, userMax int) *lane {
		return newLane(laneConfig{
			name: name, size: size, perUser: set.PerUser, userMax: userMax, waitingPerUser: set.WaitingPerUser,
			maxWaiting: set.MaxWaiting, maxWait: proxy.AppMCPLineWait, maxAnswer: answerTimeout,
		})
	}
	return callLine{
		rest:      lane("data", set.Rest, 0),
		functions: lane("functions", set.Functions, 0),
		// The transaction path holds each user to one connection (txwrite.userSlots). A second turn for the
		// same user would only wait there, keep another user out and then answer busy.
		transactions: lane("transactions", set.Transactions, 1),
	}
}
