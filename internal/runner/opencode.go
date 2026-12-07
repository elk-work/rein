package runner

import (
	"errors"
	"strings"

	"github.com/elk-work/rein/internal/keyring"
	"github.com/elk-work/rein/internal/secretenv"
)

// opencodeKind is the opencode adapter's kind, named rather than imported:
// that package imports claude, which this package's tests fake.
const opencodeKind = "opencode"

// providerNames is each provider as a person reads it.
var providerNames = map[string]string{"openrouter": "OpenRouter", "openai": "OpenAI", "anthropic": "Anthropic"}

// storedProviderKeys reads the person's own key for each provider of an
// opencode build's models ("<provider>/<id>"), from this Mac's keychain
// (`rein secret set OPENROUTER_API_KEY`, the Elk app's managed secrets),
// fresh for each build (ark:rein#168). missing names, as a person reads it,
// the first provider with no key; a provider opencode cannot use is left for
// the adapter to refuse. The keys are never queue secrets: each name is
// metered (secretenv.ProviderKeyNames), and they travel in
// RunSpec.ProviderKeys alone.
func (qr *queueRunner) storedProviderKeys(models ...string) (keys map[string]string, missing string) {
	keys = map[string]string{}
	for _, m := range models {
		p, _, _ := strings.Cut(m, "/")
		name, ok := secretenv.ProviderKeyNames[p]
		if m == "" || !ok || keys[p] != "" {
			continue
		}
		var v string
		if src := qr.r.opts.Secrets; src != nil {
			var err error
			v, err = src.ReadItem(ManagedSecretService, name)
			if err != nil && !errors.Is(err, keyring.ErrItemNotFound) {
				qr.logf("opencode: the %s key could not be read from this computer's keychain: %v", providerNames[p], err)
			}
		}
		if v = strings.TrimSpace(v); len(v) < secretenv.MinValueLen {
			return nil, providerNames[p]
		}
		keys[p] = v
	}
	return keys, ""
}
