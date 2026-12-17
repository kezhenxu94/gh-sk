// Package cli implements the gh sk CLI.
package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/kezhenxu94/gh-sk/internal/remote"
	"github.com/kezhenxu94/gh-sk/internal/scope"
	"github.com/kezhenxu94/gh-sk/internal/store"
)

// Dependencies, replaced in tests.
var (
	st        store.Store // opened before the first command runs
	newRemote             = func() (remote.Remote, error) { return remote.New() }
	stdin     *os.File    = os.Stdin
	stdout    io.Writer   = os.Stdout
	stderr    io.Writer   = os.Stderr
	execve                = syscall.Exec
)

// newRoot builds a fresh command tree, so flag values never leak between runs.
func newRoot() *cobra.Command {
	root := &cobra.Command{
		Use:         "sk",
		Annotations: map[string]string{cobra.CommandDisplayNameAnnotation: "gh sk"},
		Short:       "Keep GitHub Actions and Dependabot secrets and Actions variables in the macOS Keychain or gopass and push them to GitHub",
		Long: `gh sk stores GitHub Actions secrets and variables, and Dependabot secrets,
locally under GitHub-like scopes and pushes them to GitHub.

Storage: the macOS Keychain by default on macOS, gopass (or a pass store)
elsewhere. Set GH_SK_STORE=gopass (or keychain) to choose.

Scopes:
  github.com/<org>                          organization
  github.com/<org>/<repo>                   repository
  github.com/<org>/<repo>/env/<environment> environment
  github.com/<org>[/<repo>]/@dependabot     Dependabot secrets; same as --app dependabot
The github.com/ prefix is optional. When the scope is omitted, it is the
current repository, resolved like gh does (GH_REPO, gh repo set-default,
then the git remotes).`,
		SilenceUsage: true,
		PersistentPreRunE: func(*cobra.Command, []string) (err error) {
			if st == nil {
				st, err = store.New()
			}
			return err
		},
	}
	root.AddCommand(setCmd(), getCmd(), lsCmd(), rmCmd(), importCmd(), exportCmd(), execCmd(),
		statusCmd(), pushCmd(), pullCmd(), migrateCmd())
	return root
}

func Execute() {
	if err := newRoot().Execute(); err != nil {
		os.Exit(1)
	}
}

var errDependabotVars = errors.New("Dependabot has no variables, only secrets")

func kindOf(sc scope.Scope, isVar bool) (store.Kind, error) {
	if !isVar {
		return store.Secret, nil
	}
	if sc.Dependabot {
		return "", errDependabotVars
	}
	return store.Variable, nil
}

func addAppFlag(c *cobra.Command, app *string) {
	c.Flags().StringVarP(app, "app", "a", "", "application the secrets are for: actions (default) or dependabot")
}

// resolveScope parses s, or falls back to the git origin remote when empty, and applies --app.
func resolveScope(s, app string) (scope.Scope, error) {
	var sc scope.Scope
	var err error
	if s == "" {
		sc, err = scope.Current()
	} else {
		sc, err = scope.Parse(s)
	}
	if err != nil {
		return sc, err
	}
	return sc.WithApp(app)
}

// checkAll rejects what cannot be combined with --all, which covers every scope of every app.
func checkAll(args []string, app string) error {
	if len(args) > 0 {
		return errors.New("--all takes no scope argument")
	}
	if app != "" {
		return errors.New("--all covers every app; it cannot be combined with --app")
	}
	return nil
}

// scopeAndName handles the "[scope] NAME" argument form.
func scopeAndName(args []string, app string) (scope.Scope, string, error) {
	sArg, name := "", args[len(args)-1]
	if len(args) == 2 {
		sArg = args[0]
	}
	sc, err := resolveScope(sArg, app)
	if err != nil {
		return sc, "", err
	}
	name, err = store.NormalizeName(name)
	return sc, name, err
}

// readValue prompts without echo on a terminal, or reads stdin (minus one trailing newline).
func readValue(name string) (string, error) {
	fd := int(stdin.Fd())
	if term.IsTerminal(fd) {
		fmt.Fprintf(stderr, "Value for %s: ", name)
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(stderr)
		return string(b), err
	}
	b, err := io.ReadAll(stdin)
	if err != nil {
		return "", err
	}
	s := strings.TrimSuffix(string(b), "\n")
	return strings.TrimSuffix(s, "\r"), nil
}

// parseDotenv reads KEY=VALUE lines, skipping blanks and comments and
// stripping an optional "export " prefix and matching surrounding quotes.
func parseDotenv(r io.Reader) (map[string]string, error) {
	vals := map[string]string{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if !ok {
			return nil, fmt.Errorf("line %d: missing '='", n)
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		vals[strings.TrimSpace(k)] = v
	}
	return vals, sc.Err()
}
