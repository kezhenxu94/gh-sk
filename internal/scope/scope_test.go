package scope

import (
	"os/exec"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	ok := map[string]Scope{
		"github.com/o":            {Org: "o"},
		"o":                       {Org: "o"},
		"github.com/o/r":          {Org: "o", Repo: "r"},
		"o/r/":                    {Org: "o", Repo: "r"},
		"github.com/o/r/env/prod": {Org: "o", Repo: "r", Env: "prod"},
		"o/@dependabot":           {Org: "o", Dependabot: true},
		"o/r/@dependabot":         {Org: "o", Repo: "r", Dependabot: true},
		"o/r/env/@dependabot":     {Org: "o", Repo: "r", Env: "@dependabot"},
	}
	for in, want := range ok {
		got, err := Parse(in)
		if err != nil || got != want {
			t.Errorf("Parse(%q) = %+v, %v; want %+v", in, got, err, want)
		}
		if back, err := Parse(want.String()); err != nil || back != want {
			t.Errorf("Parse(%q) = %+v, %v; want %+v", want, back, err, want)
		}
	}
	for _, in := range []string{"", "github.com/", "o//r", "o/r/x", "o/r/env", "o/r/env/p/x", "o/r/env/p/@dependabot"} {
		if _, err := Parse(in); err == nil {
			t.Errorf("Parse(%q) should fail", in)
		}
	}
	if s := (Scope{Org: "o", Repo: "r", Env: "p"}).String(); s != "github.com/o/r/env/p" {
		t.Errorf("String() = %q", s)
	}
}

func TestCurrent(t *testing.T) {
	t.Setenv("GH_REPO", "o/r")
	if got, err := Current(); err != nil || got != (Scope{Org: "o", Repo: "r"}) {
		t.Errorf("Current() with GH_REPO = %+v, %v", got, err)
	}

	t.Setenv("GH_REPO", "ghe.example.com/o/r")
	if _, err := Current(); err == nil || !strings.Contains(err.Error(), "only github.com") {
		t.Errorf("non-github.com host error = %v", err)
	}

	t.Setenv("GH_REPO", "")
	t.Chdir(t.TempDir())
	if _, err := Current(); err == nil || !strings.Contains(err.Error(), "not inside a git repository") {
		t.Errorf("outside git error = %v", err)
	}
}

func TestCurrentFromGitRemote(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("GH_REPO", "")
	// gh only trusts remotes on hosts it is logged in to. Use an empty config
	// and a dummy token so the result does not depend on the machine's gh login.
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	t.Setenv("GH_HOST", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "dummy")
	dir := t.TempDir()
	t.Chdir(dir)
	for _, args := range [][]string{
		{"init", "-q"},
		{"remote", "add", "origin", "git@github.com:my-org/my-repo.git"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if got, err := Current(); err != nil || got != (Scope{Org: "my-org", Repo: "my-repo"}) {
		t.Errorf("Current() from origin = %+v, %v", got, err)
	}
}
