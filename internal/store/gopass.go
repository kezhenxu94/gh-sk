package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"github.com/gopasspw/gitconfig"
	"github.com/gopasspw/gopass/pkg/ctxutil"
	"github.com/gopasspw/gopass/pkg/fsutil"
	"github.com/gopasspw/gopass/pkg/gopass"
	"github.com/gopasspw/gopass/pkg/gopass/api"
)

// gopassPrefix is the folder of the password store that holds every gh sk entry.
const gopassPrefix = "gh-sk/"

// gopassEntry is the content of one entry. It is JSON because gopass
// normalizes line endings of raw secrets, and values must round-trip exactly.
// Modified is stored explicitly because file times do not survive git syncing.
type gopassEntry struct {
	Kind     Kind      `json:"kind"`
	Modified time.Time `json:"modified"`
	Meta     Meta      `json:"meta,omitzero"`
	Value    string    `json:"value"`
}

func (e gopassEntry) Bytes() []byte {
	b, _ := json.MarshalIndent(e, "", "  ")
	return append(b, '\n')
}

// Gopass stores each item as the entry gh-sk/<scope>/<NAME> of the gopass
// store (or a pass store: same format), through the gopass library and gpg.
// Syncing is left to gopass: core.autopush / `gopass sync`.
type Gopass struct{ s gopass.Store }

// gopassCtx reads entries raw, without gopass' secret parsing.
var gopassCtx = ctxutil.WithShowParsing(context.Background(), false)

func NewGopass() (Gopass, error) {
	// The api's background queue is only enabled through the context, which
	// gopassCtx does not do, so commits run inline and Close is not needed.
	s, err := api.New(gopassCtx)
	if err != nil {
		return Gopass{}, fmt.Errorf("open gopass store: %w", err)
	}
	return Gopass{s}, nil
}

// entryName returns the entry of scope/name, rejecting paths that would escape the prefix.
func entryName(scope, name string) (string, error) {
	p := gopassPrefix + scope + "/" + name
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("invalid gopass entry %q", p)
		}
	}
	return p, nil
}

// exists lists entries (no decryption) instead of matching Get's unexported not-found error.
func (g Gopass) exists(entry string) (bool, error) {
	names, err := g.s.List(gopassCtx)
	if err != nil {
		return false, fmt.Errorf("list gopass entries: %w", err)
	}
	for _, n := range names {
		if n == entry {
			return true, nil
		}
	}
	return false, nil
}

func (g Gopass) read(entry string) (Item, error) {
	sec, err := g.s.Get(gopassCtx, entry, "latest")
	if err != nil {
		return Item{}, fmt.Errorf("read gopass entry %s: %w", entry, err)
	}
	var e gopassEntry
	if err := json.Unmarshal(sec.Bytes(), &e); err != nil {
		return Item{}, fmt.Errorf("gopass entry %s was not written by gh sk: %w", entry, err)
	}
	if e.Kind != Secret && e.Kind != Variable {
		return Item{}, fmt.Errorf("gopass entry %s: unknown kind %q", entry, e.Kind)
	}
	rel := strings.TrimPrefix(entry, gopassPrefix)
	return Item{Kind: e.Kind, Scope: path.Dir(rel), Name: path.Base(rel), Meta: e.Meta, Modified: e.Modified, Value: e.Value}, nil
}

// lookup returns scope/name, or nil if it does not exist.
func (g Gopass) lookup(scope, name string) (*Item, error) {
	entry, err := entryName(scope, name)
	if err != nil {
		return nil, err
	}
	if ok, err := g.exists(entry); err != nil || !ok {
		return nil, err
	}
	it, err := g.read(entry)
	if err != nil {
		return nil, err
	}
	return &it, nil
}

func (g Gopass) lookupKind(kind Kind, scope, name string) (Item, error) {
	it, err := g.lookup(scope, name)
	if err != nil {
		return Item{}, err
	}
	if it == nil || it.Kind != kind {
		return Item{}, fmt.Errorf("%s %s/%s: %w", kind.Short(), scope, name, ErrNotFound)
	}
	return *it, nil
}

func (g Gopass) write(ctx context.Context, it Item) error {
	entry, err := entryName(it.Scope, it.Name)
	if err != nil {
		return err
	}
	e := gopassEntry{Kind: it.Kind, Modified: it.Modified.UTC(), Meta: it.Meta, Value: it.Value}
	if err := g.s.Set(ctx, entry, e); err != nil {
		return fmt.Errorf("save gopass entry %s: %w", entry, err)
	}
	return nil
}

// List decrypts the entries of the scope prefix, as kind and metadata are encrypted with the value.
// Scope is filtered by entry name first, so entries of other scopes are never decrypted.
func (g Gopass) List(kind Kind, prefix string) ([]Item, error) {
	names, err := g.s.List(gopassCtx)
	if err != nil {
		return nil, fmt.Errorf("list gopass entries: %w", err)
	}
	var items []Item
	for _, n := range names {
		rel, ok := strings.CutPrefix(n, gopassPrefix)
		if !ok || !InScope(path.Dir(rel), prefix) {
			continue
		}
		it, err := g.read(n)
		if err != nil {
			return nil, err
		}
		if it.Kind == kind {
			it.Value = ""
			items = append(items, it)
		}
	}
	return items, nil
}

func (g Gopass) Get(kind Kind, scope, name string) (Item, error) {
	return g.lookupKind(kind, scope, name)
}

func (g Gopass) Set(it Item) error { return g.set(gopassCtx, it, false) }

func (g Gopass) set(ctx context.Context, it Item, copying bool) error {
	old, err := g.lookup(it.Scope, it.Name)
	if err != nil {
		return err
	}
	if it, err = merge(old, it); err != nil {
		return err
	}
	writtenAt := time.Now()
	if copying {
		it.rebaseSyncTime(writtenAt)
	}
	it.Modified = writtenAt
	return g.write(ctx, it)
}

// setAll stages every item but the last without committing; the last write
// then commits them all, so core.autopush pushes once instead of per item.
func (g Gopass) setAll(items []Item) error {
	for i, it := range items {
		ctx := ctxutil.WithGitCommit(gopassCtx, false)
		if i == len(items)-1 {
			ctx = ctxutil.WithCommitMessage(gopassCtx, fmt.Sprintf("gh sk: save %d item(s)", len(items)))
		}
		if err := g.set(ctx, it, true); err != nil {
			return err
		}
	}
	return nil
}

// SetMeta keeps Modified, which tracks the value only.
func (g Gopass) SetMeta(kind Kind, scope, name string, meta Meta) error {
	return g.setMeta(gopassCtx, kind, scope, name, meta)
}

func (g Gopass) setMeta(ctx context.Context, kind Kind, scope, name string, meta Meta) error {
	it, err := g.lookupKind(kind, scope, name)
	if err != nil {
		return err
	}
	it.Meta = meta
	return g.write(ctx, it)
}

type syncMetadataBatch struct {
	Store
	updates []Item
}

func (b *syncMetadataBatch) SetMeta(kind Kind, scope, name string, meta Meta) error {
	b.updates = append(b.updates, Item{Kind: kind, Scope: scope, Name: name, Meta: meta})
	return nil
}

// BatchSyncMetadata lets a push save all its gopass metadata together.
func BatchSyncMetadata(s Store) (Store, func() error) {
	g, ok := s.(Gopass)
	if !ok {
		return s, func() error { return nil }
	}
	batch := &syncMetadataBatch{Store: s}
	return batch, func() error { return g.saveSyncMetadata(batch.updates) }
}

func (g Gopass) saveSyncMetadata(updates []Item) error {
	if len(updates) == 0 {
		return nil
	}
	// Gopass commits in the mount of the entry being written. Group updates
	// by the configured mount so each repository gets its own final write.
	cfg := gitconfig.New()
	cfg.Name = "gopass"
	cfg.EnvPrefix = "GOPASS_CONFIG"
	cfg.GlobalConfig = os.Getenv("GOPASS_CONFIG")
	cfg.SystemConfig = "/etc/gopass/config"
	cfg.LoadAll("")
	if root := cfg.Get("mounts.path"); root != "" {
		cfg.LoadAll(fsutil.CleanPath(root))
	}
	mounts := cfg.ListSubsections("mounts")
	groups := make(map[string][]Item)
	var errs []error
	for _, update := range updates {
		entry, err := entryName(update.Scope, update.Name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		mount := ""
		for _, alias := range mounts {
			alias = strings.Trim(alias, "/\\")
			if len(alias) > len(mount) && strings.HasPrefix(entry+"/", alias+"/") {
				mount = alias
			}
		}
		groups[mount] = append(groups[mount], update)
	}
	for _, batch := range groups {
		errs = append(errs, g.writeSyncMetadata(batch))
	}
	return errors.Join(errs...)
}

func (g Gopass) writeSyncMetadata(updates []Item) error {
	stage := ctxutil.WithGitCommit(gopassCtx, false)
	commit := ctxutil.WithCommitMessage(gopassCtx, "gh sk: record GitHub sync metadata")
	var lastStaged Item
	var errs []error
	last := len(updates) - 1
	for _, update := range updates[:last] {
		if err := g.setMeta(stage, update.Kind, update.Scope, update.Name, update.Meta); err != nil {
			errs = append(errs, err)
		} else {
			lastStaged = update
		}
	}
	update := updates[last]
	err := g.setMeta(commit, update.Kind, update.Scope, update.Name, update.Meta)
	// If the final entry failed, a successful earlier entry can still commit
	// the metadata staged before the failure.
	if err != nil && lastStaged.Name != "" {
		errs = append(errs, g.setMeta(commit, lastStaged.Kind, lastStaged.Scope, lastStaged.Name, lastStaged.Meta))
	}
	return errors.Join(append(errs, err)...)
}

func (g Gopass) Delete(kind Kind, scope, name string) error {
	if _, err := g.lookupKind(kind, scope, name); err != nil {
		return err
	}
	entry, _ := entryName(scope, name)
	if err := g.s.Remove(gopassCtx, entry); err != nil {
		return fmt.Errorf("delete gopass entry %s: %w", entry, err)
	}
	return nil
}
