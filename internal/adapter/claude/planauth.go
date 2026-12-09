package claude

import (
	"strconv"

	"github.com/elk-work/rein/internal/adapter"
)

// Plan login only. A Rein run draws on the developer's own Claude plan, the
// same limits the terminal uses; anything that would put it on metered API
// billing instead is refused, twice:
//
//   - before the process starts, against what Rein can see: the spec's Env
//     ([adapter.RunSpec.CheckPlanEnv]). The session loads no settings file
//     (--setting-sources "", buildArgs), so no repository `apiKeyHelper` or
//     `env` block reaches it to check;
//   - once it has started, against what Claude Code itself says: the
//     `apiKeySource` on its system/init line must be [planAPIKeySource]. Any
//     other value stops the session before its first tool call
//     ([Session.run]).
//
// The second check is the guarantee and the first is the kinder message: a
// managed settings file or some source nobody thought of still names itself
// on the init line.

// planAPIKeySource is the init line's `apiKeySource` on a subscription login:
// no API key from anywhere. Every Rein run on record shows it.
const planAPIKeySource = "none"

// checkPlanInit refuses an init line whose apiKeySource is anything but the
// plan login, including an absent one: a line that does not say is not
// evidence of the plan.
func checkPlanInit(apiKeySource string, api ...bool) error {
	if len(api) > 0 && api[0] {
		if apiKeySource == "ANTHROPIC_API_KEY" {
			return nil
		}
		return &adapter.APIAuthError{Because: "Claude Code did not report ANTHROPIC_API_KEY as its apiKeySource"}
	}

	if apiKeySource == planAPIKeySource {
		return nil
	}
	got := apiKeySource
	if got == "" {
		got = "(not reported)"
	}
	return &adapter.PlanAuthError{Because: "Claude Code's start-up line reports apiKeySource " +
		strconv.Quote(got) + ", not " + strconv.Quote(planAPIKeySource) + " (the subscription login)"}
}
