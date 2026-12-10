package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/elk-work/rein/internal/config"
	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/keyring"
	"github.com/spf13/cobra"
	gokeyring "github.com/zalando/go-keyring"
	"golang.org/x/term"
)

// connectorService is the keychain service a Wrangler queue's owner
// connector is filed under. The value is never written to config.toml.
const connectorService = "elk-connector-url"

// newQueueCommand is how a person names a queue and makes one the Wrangler
// without editing config.toml or copying a token by hand (ark:rein#232).
func newQueueCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "queue",
		Short: "Name a queue, or make one the Wrangler",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.PersistentFlags().String("queue", "", "the queue to change, as workspace/name")
	cmd.AddCommand(newQueueRenameCommand(), newQueueWranglerCommand())
	return cmd
}

func newQueueRenameCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "rename <new-address>",
		Short: "Move a queue's address. The name everyone sees stays",
		Long: `Ask Elk to move the address, then update this machine.

The address is what Rein claims by. The name on the Agents page does not
change. A name longer than 12 characters is refused before anything is
asked, and nothing here is written if Elk refuses.

Elk reaches the queue as the new address from then on. A running service
picks the new address up between tasks; other workspaces keep running.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return renameQueue(cmd, args[0])
		},
	}
}

func newQueueWranglerCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "wrangler",
		Short: "Make a Claude or Codex queue serve the Wrangler",
		Long: `Store the owner connector in the keychain and mark the queue as the Wrangler.

Pass the connector with --connector, or paste one line. It is checked with
one read before anything is stored, and it is never written into the config
file. A running service picks the designation up between tasks.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return makeWrangler(cmd)
		},
	}
	cmd.Flags().String("connector", "", "the owner connector URL (otherwise one line is read)")
	return cmd
}

func renameQueue(cmd *cobra.Command, raw string) error {
	next := strings.ToLower(strings.TrimSpace(raw))
	if err := checkNewAddress(next); err != nil {
		return err
	}
	path, cfg, q, err := loadNamedQueue(cmd)
	if err != nil {
		return err
	}
	ws := cfg.WorkspaceFor(q)
	if strings.EqualFold(q.Name, next) {
		fmt.Fprintf(cmd.OutOrStdout(), "queue %s is already that address; nothing changed\n", cfg.QueueLabel(q))
		return nil
	}
	if _, taken := cfg.QueueIn(ws, next); taken {
		return fmt.Errorf("address %s/%s is already another queue on this Mac. Nothing was changed", ws, next)
	}
	dir, err := reinHome()
	if err != nil {
		return err
	}
	store, err := keyring.Open(dir)
	if err != nil {
		return err
	}
	token, oldErr := store.Get(ws, q.Name)
	held, heldErr := store.Get(ws, next)
	switch {
	case oldErr != nil && heldErr != nil:
		return fmt.Errorf("queue %s has no token stored, so its address cannot be moved; enrol it again", cfg.QueueLabel(q))
	case oldErr != nil:
		token = held
	case heldErr == nil && held != token:
		return fmt.Errorf("address %s/%s already stores a different token. Nothing was changed", ws, next)
	}
	alreadyHeld := heldErr == nil && held == token
	client, err := elk.New(mcpURL(cfg), token, elk.WithVersion(cmd.Root().Version))
	if err != nil {
		return err
	}
	elkErr := client.RenameQueue(cmdContext(cmd), ws, q.Name, next)
	if elkErr != nil && !alreadyHeld {
		var unknown *elk.UnknownToolError
		if errors.As(elkErr, &unknown) {
			return fmt.Errorf("Elk cannot move an address yet. Nothing on this Mac was changed")
		}
		return fmt.Errorf("Elk did not move the address, so nothing on this Mac was changed: %w", elkErr)
	}
	if !alreadyHeld {
		if err := store.Set(ws, next, token); err != nil {
			return fmt.Errorf("Elk has the new address, but the token could not be stored under it: %w", err)
		}
	}
	old := q.Name
	q.Name = next
	for i := range cfg.Queues {
		if cfg.Queues[i].Name == old && cfg.WorkspaceFor(cfg.Queues[i]) == ws {
			cfg.Queues[i] = q
			break
		}
	}
	if err := cfg.SaveFile(path); err != nil {
		return fmt.Errorf("Elk has the new address and the token is stored, but the config was not updated: %w", err)
	}
	if old != next {
		_ = store.Delete(ws, old)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "address  %s/%s\n", ws, next)
	fmt.Fprintln(cmd.OutOrStdout(), "The name everyone sees is unchanged.")
	fmt.Fprintln(cmd.OutOrStdout(), "A running Rein service picks this up between tasks. Other workspaces keep running.")
	return nil
}

// checkNewAddress applies Elk's address rule before any call: 1 to 12
// characters, letters, digits and hyphens, starting and ending with a letter
// or digit. The caller has already lowercased it, which is what config.toml
// stores.
func checkNewAddress(name string) error {
	const rule = "an address is at most %d characters: letters, digits and hyphens, starting and ending with a letter or digit"
	if name == "" {
		return fmt.Errorf("the new address is empty. "+rule, elk.QueueNameMaxRunes)
	}
	if n := utf8.RuneCountInString(name); n > elk.QueueNameMaxRunes {
		return fmt.Errorf("%q is %d characters; Elk's cap is %d and a longer address is refused, not shortened", name, n, elk.QueueNameMaxRunes)
	}
	alnum := func(c byte) bool {
		return c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
	}
	for i := 0; i < len(name); i++ {
		if !alnum(name[i]) && name[i] != '-' {
			return fmt.Errorf("%q cannot be used. "+rule, name, elk.QueueNameMaxRunes)
		}
	}
	if !alnum(name[0]) || !alnum(name[len(name)-1]) {
		return fmt.Errorf("%q cannot be used. "+rule, name, elk.QueueNameMaxRunes)
	}
	return nil
}

func makeWrangler(cmd *cobra.Command) error {
	path, cfg, q, err := loadNamedQueue(cmd)
	if err != nil {
		return err
	}
	if q.AgentKind != "claude" && q.AgentKind != "codex" {
		return fmt.Errorf("queue %s is %s; only a Claude or Codex queue can serve the Wrangler. Nothing was changed", q.Name, q.AgentKind)
	}
	if len(q.MCPServers) > 0 {
		return fmt.Errorf("queue %s lists mcp servers; a Wrangler queue cannot. Nothing was changed", q.Name)
	}
	raw, err := connectorFrom(cmd)
	if err != nil {
		return err
	}
	if !validConnectorURL(raw) {
		return errors.New("the connector must be an https URL. Nothing was changed")
	}
	if err := probeConnector(cmdContext(cmd), raw); err != nil {
		return err
	}
	ws := cfg.WorkspaceFor(q)
	account := q.WranglerAccount()
	if account == "" {
		account = ws + "/" + q.Name
	}
	if err := saveConnector(account, raw); err != nil {
		return fmt.Errorf("the connector could not be stored. Nothing in the config was changed: %w", err)
	}
	q.Wrangler = true
	q.WranglerConnectorAccount = account
	cfg.SetQueue(q)
	if err := cfg.SaveFile(path); err != nil {
		return fmt.Errorf("the connector is in the keychain, but the config was not updated: %w", err)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "queue     %s\n", cfg.QueueLabel(q))
	fmt.Fprintln(out, "wrangler  yes")
	fmt.Fprintf(out, "connector stored in the keychain (%s)\n", account)
	fmt.Fprintln(out, "A running Rein service picks this up between tasks. Other workspaces keep running.")
	return nil
}

func loadNamedQueue(cmd *cobra.Command) (string, config.Config, config.Queue, error) {
	path, err := resolveConfigPath(cmd)
	if err != nil {
		return "", config.Config{}, config.Queue{}, err
	}
	cfg, err := config.LoadFile(path)
	if err != nil {
		return "", config.Config{}, config.Queue{}, err
	}
	q, err := pickQueue(cmd, cfg)
	if err != nil {
		return "", config.Config{}, config.Queue{}, err
	}
	return path, cfg, q, nil
}

func mcpURL(cfg config.Config) string {
	if cfg.Elk.MCPURL != "" {
		return cfg.Elk.MCPURL
	}
	return DefaultMCPURL
}

func reinHome() (string, error) {
	return config.Dir()
}

func connectorFrom(cmd *cobra.Command) (string, error) {
	if v, _ := cmd.Flags().GetString("connector"); strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v), nil
	}
	in := cmd.InOrStdin()
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprintln(cmd.ErrOrStderr(), "Paste the connector URL. It is stored in the keychain, not in the config file.")
	}
	var line string
	if _, err := fmt.Fscanln(in, &line); err != nil || strings.TrimSpace(line) == "" {
		return "", errors.New("a connector URL is required: pass --connector, or paste one line. Nothing was changed")
	}
	return strings.TrimSpace(line), nil
}

func validConnectorURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host != "" && !strings.ContainsAny(s, "\r\n")
}

// saveConnector files a Wrangler connector. Tests replace it; the real
// keychain is never the place a test writes.
var saveConnector = func(account, secret string) error {
	return gokeyring.Set(connectorService, account, secret)
}

// probeConnector is the one read-only call that checks a connector before
// it is stored. Tests replace it.
var probeConnector = probeConnectorURL

func probeConnectorURL(ctx context.Context, raw string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return errors.New("the connector could not be checked. Nothing was changed")
	}
	client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return errors.New("redirect left https")
		}
		if len(via) >= 3 {
			return errors.New("too many redirects")
		}
		return nil
	}}
	res, err := client.Do(req)
	if err != nil {
		return errors.New("the connector did not answer. Nothing was changed")
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	if res.StatusCode >= 500 {
		return errors.New("the connector did not answer. Nothing was changed")
	}
	return nil
}
