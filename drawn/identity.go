package drawn

import (
	"strings"

	"github.com/nmeilick/wisp/api"
)

// A session says where it runs with meta keys: "env" names its environment (such as "prod" or "staging") and
// "host" the machine. The bar shows both; an env in Options.ProdEnv marks the session as production.

// prodEnvs returns the env values that mark production: list, or "prod" and "production" when it is empty.
func prodEnvs(list []string) []string {
	if len(list) == 0 {
		return []string{"prod", "production"}
	}
	return list
}

// isProd reports whether a session's env meta key is one of envs.
func isProd(in api.SessionInfo, envs []string) bool {
	env := strings.TrimSpace(in.Meta["env"])
	if env == "" {
		return false
	}
	for _, e := range envs {
		if strings.EqualFold(env, e) {
			return true
		}
	}
	return false
}

// prod reports whether the view takes a session for production.
func (v *view) prod(in api.SessionInfo) bool { return isProd(in, prodEnvs(v.o.ProdEnv)) }
