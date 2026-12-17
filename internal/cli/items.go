package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/kezhenxu94/gh-sk/internal/scope"
	"github.com/kezhenxu94/gh-sk/internal/store"
)

func orgMeta(sc scope.Scope, visibility string, repos []string) (store.Meta, error) {
	if visibility == "" && len(repos) == 0 {
		return store.Meta{}, nil
	}
	if !sc.IsOrg() {
		return store.Meta{}, errors.New("--visibility/--repos only apply to org scopes")
	}
	switch visibility {
	case "all", "private":
		if len(repos) > 0 {
			return store.Meta{}, errors.New("--repos requires --visibility selected")
		}
	case "selected":
		if len(repos) == 0 {
			return store.Meta{}, errors.New("--visibility selected requires --repos")
		}
	default:
		return store.Meta{}, fmt.Errorf("invalid --visibility %q: want all, private or selected", visibility)
	}
	return store.Meta{Visibility: visibility, Repos: repos}, nil
}

func setCmd() *cobra.Command {
	var isVar bool
	var app string
	var visibility, body string
	var repos []string
	c := &cobra.Command{
		Use:   "set [scope] NAME",
		Short: "Store a secret (or variable) in the local store; value from --body, a hidden prompt or stdin",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			sc, name, err := scopeAndName(args, app)
			if err != nil {
				return err
			}
			kind, err := kindOf(sc, isVar)
			if err != nil {
				return err
			}
			meta, err := orgMeta(sc, visibility, repos)
			if err != nil {
				return err
			}
			value := body
			if !cmd.Flags().Changed("body") {
				if value, err = readValue(name); err != nil {
					return err
				}
			}
			if value == "" {
				return errors.New("empty value: pushing it would wipe the value on GitHub")
			}
			if err := st.Set(store.Item{Kind: kind, Scope: sc.String(), Name: name, Meta: meta, Value: value}); err != nil {
				return err
			}
			fmt.Fprintf(stderr, "saved %s %s/%s (run `gh sk push` to push it to GitHub)\n", kind.Short(), sc, name)
			return nil
		},
	}
	c.Flags().BoolVar(&isVar, "var", false, "store an Actions variable instead of a secret")
	c.Flags().StringVarP(&body, "body", "b", "", "the value (visible in shell history; omit to be prompted or pipe via stdin)")
	c.Flags().StringVar(&visibility, "visibility", "", "org scopes: all, private (default on GitHub) or selected")
	c.Flags().StringSliceVar(&repos, "repos", nil, "org scopes with --visibility selected: repository names")
	addAppFlag(c, &app)
	return c
}

func getCmd() *cobra.Command {
	var isVar bool
	var app string
	c := &cobra.Command{
		Use:   "get [scope] NAME",
		Short: "Print a value from the local store",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(_ *cobra.Command, args []string) error {
			sc, name, err := scopeAndName(args, app)
			if err != nil {
				return err
			}
			kind, err := kindOf(sc, isVar)
			if err != nil {
				return err
			}
			it, err := st.Get(kind, sc.String(), name)
			if err != nil {
				return err
			}
			fmt.Fprintln(stdout, it.Value)
			return nil
		},
	}
	c.Flags().BoolVar(&isVar, "var", false, "get an Actions variable instead of a secret")
	addAppFlag(c, &app)
	return c
}

// scopePrefix returns the scope argument (default: the current repo), or "" with --all.
func scopePrefix(args []string, all bool, app string) (string, error) {
	if all {
		return "", checkAll(args, app)
	}
	sArg := ""
	if len(args) == 1 {
		sArg = args[0]
	}
	sc, err := resolveScope(sArg, app)
	return sc.String(), err
}

// listAll returns local items of both kinds, optionally limited to a scope and its children.
func listAll(s store.Store, prefix string) ([]store.Item, error) {
	var all []store.Item
	for _, k := range []store.Kind{store.Secret, store.Variable} {
		items, err := s.List(k, prefix)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Scope != all[j].Scope {
			return all[i].Scope < all[j].Scope
		}
		return all[i].Name < all[j].Name
	})
	return all, nil
}

func lsCmd() *cobra.Command {
	var all bool
	var app string
	c := &cobra.Command{
		Use:   "ls [scope]",
		Short: "List stored names (never values) of a scope and its children; defaults to the current repo",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			prefix, err := scopePrefix(args, all, app)
			if err != nil {
				return err
			}
			items, err := listAll(st, prefix)
			if err != nil {
				return err
			}
			last := ""
			for _, it := range items {
				if it.Scope != last {
					fmt.Fprintln(stdout, it.Scope)
					last = it.Scope
				}
				synced := "never synced"
				if !it.Meta.SyncedAt.IsZero() {
					synced = "synced " + it.Meta.SyncedAt.Local().Format("2006-01-02 15:04")
					if it.ChangedSinceSync() {
						synced += ", changed since"
					}
				} else if !it.Meta.GitHubUpdatedAt.IsZero() {
					synced = "changed since last sync"
				}
				extra := ""
				if it.Meta.Visibility != "" {
					extra = " visibility=" + it.Meta.Visibility
					if len(it.Meta.Repos) > 0 {
						extra += " repos=" + strings.Join(it.Meta.Repos, ",")
					}
				}
				fmt.Fprintf(stdout, "  %-6s  %-30s  %s%s\n", it.Kind.Short(), it.Name, synced, extra)
			}
			return nil
		},
	}
	c.Flags().BoolVar(&all, "all", false, "list every scope stored in the local store")
	addAppFlag(c, &app)
	return c
}

func rmCmd() *cobra.Command {
	var isVar, alsoRemote bool
	var app string
	c := &cobra.Command{
		Use:   "rm [scope] NAME",
		Short: "Delete from the local store (and from GitHub with --remote)",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(_ *cobra.Command, args []string) error {
			sc, name, err := scopeAndName(args, app)
			if err != nil {
				return err
			}
			kind, err := kindOf(sc, isVar)
			if err != nil {
				return err
			}
			if alsoRemote {
				rc, err := newRemote()
				if err != nil {
					return err
				}
				del := rc.DeleteSecret
				if isVar {
					del = rc.DeleteVar
				}
				if err := del(context.Background(), sc, name); err != nil {
					return err
				}
				fmt.Fprintf(stderr, "deleted %s %s/%s on GitHub\n", kind.Short(), sc, name)
			}
			if err := st.Delete(kind, sc.String(), name); err != nil {
				return err
			}
			fmt.Fprintf(stderr, "deleted %s %s/%s from the local store\n", kind.Short(), sc, name)
			return nil
		},
	}
	c.Flags().BoolVar(&isVar, "var", false, "delete an Actions variable instead of a secret")
	c.Flags().BoolVar(&alsoRemote, "remote", false, "also delete it on GitHub")
	addAppFlag(c, &app)
	return c
}

func importCmd() *cobra.Command {
	var isVar bool
	var app string
	var file string
	c := &cobra.Command{
		Use:   "import [scope] -f FILE",
		Short: "Store every KEY=VALUE of a dotenv file in the local store",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			sArg := ""
			if len(args) == 1 {
				sArg = args[0]
			}
			sc, err := resolveScope(sArg, app)
			if err != nil {
				return err
			}
			kind, err := kindOf(sc, isVar)
			if err != nil {
				return err
			}
			f, err := os.Open(file)
			if err != nil {
				return err
			}
			defer f.Close()
			vals, err := parseDotenv(f)
			if err != nil {
				return fmt.Errorf("%s: %w", file, err)
			}
			normalized := map[string]string{}
			for k, v := range vals {
				name, err := store.NormalizeName(k)
				if err != nil {
					return fmt.Errorf("%s: %w", file, err)
				}
				normalized[name] = v
			}
			for name, v := range normalized {
				if v == "" {
					// Never store blanks: syncing them would wipe the value on GitHub.
					fmt.Fprintf(stderr, "skipped %s %s/%s: empty value\n", kind.Short(), sc, name)
					continue
				}
				if err := st.Set(store.Item{Kind: kind, Scope: sc.String(), Name: name, Value: v}); err != nil {
					return err
				}
				fmt.Fprintf(stderr, "saved %s %s/%s\n", kind.Short(), sc, name)
			}
			return nil
		},
	}
	c.Flags().BoolVar(&isVar, "var", false, "import as Actions variables instead of secrets")
	c.Flags().StringVarP(&file, "file", "f", "", "dotenv file to import")
	_ = c.MarkFlagRequired("file")
	addAppFlag(c, &app)
	return c
}
