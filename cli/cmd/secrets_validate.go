package cmd

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v2/cli/internal/cachehandler"
	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
)

// errQuotedSecret means a value NextDeploy checks still has the quotes of
// the .env line it came from; they would be stored as part of the value.
var errQuotedSecret = errors.New("value is wrapped in quotes")

// checkSecretValues refuses values that would break the app on every server
// that gets them: a Server Actions key Next cannot import (every Server
// Action fails) and a shared cache URL the handler cannot read (every server
// silently keeps its own cache). Other keys are not looked at. The errors
// never repeat a value.
func checkSecretValues(values map[string]string) error {
	for _, key := range slices.Sorted(maps.Keys(values)) {
		err := checkSecretValue(key, values[key])
		if err != nil {
			return err
		}
	}

	return nil
}

func checkSecretValue(key, value string) error {
	var check func(string) error

	switch key {
	case fleet.ActionsKeyEnv:
		check = fleet.ValidateActionsKey
	case cachehandler.RedisURLEnv:
		check = cachehandler.ValidateRedisURL
	default:
		return nil
	}

	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		return fmt.Errorf("%s: %w; remove them", key, errQuotedSecret)
	}

	return check(value)
}

// secretArgValues reads KEY=VALUE arguments into a map. Arguments without
// "=" are left out; `secrets set` reports them on its own.
func secretArgValues(args []string) map[string]string {
	values := make(map[string]string, len(args))

	for _, arg := range args {
		key, value, ok := strings.Cut(arg, "=")
		if ok {
			values[key] = value
		}
	}

	return values
}
