package migrate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nshc/internal/backend"
	"nshc/internal/project"
)

// needStandIn skips the test where the stand-in database of kind is not to be had.
func needStandIn(t *testing.T, kind string) {
	t.Helper()
	skip, ensure, url := "NSHC_SKIP_PG", backend.EnsurePG, os.Getenv("NSHC_PG_URL")
	none := "no PostgreSQL"
	if kind == backend.DynamoKind {
		skip, ensure, url = "NSHC_SKIP_DDB", backend.EnsureDynamoLocal, os.Getenv("NSHC_DDB_ENDPOINT")
		none = "no DynamoDB stand-in"
	}
	if os.Getenv(skip) != "" || os.Getenv("NSHC_SKIP_PG") != "" {
		t.Skip(skip + " set")
	}
	if _, err := ensure(t.Context(), url, func(s string) { t.Log(s) }); err != nil {
		t.Skipf("%s: %v", none, err)
	}
}

// Another checkout of the same project has no .nshc/. A preview deployed
// there, with other members and every question answered yes, and then
// destroyed, leaves the first one's write end as it was.
func TestAnotherCheckoutLeavesTheWriteEndAlone(t *testing.T) {
	for _, kind := range []string{backend.DynamoKind, "aws"} {
		t.Run(strings.ReplaceAll(kind, "/", "-"), func(t *testing.T) {
			ctx := t.Context()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			a, b := filepath.Join(t.TempDir(), "todo"), filepath.Join(t.TempDir(), "todo")
			must(project.Init(a, "alice@x.io", "todo.example.com"))
			must(project.Init(b, "bob@x.io", "todo.example.com"))

			needStandIn(t, kind)
			must(newEnv(t, a).Deploy(ctx, kind))
			t.Cleanup(func() { _ = newEnv(t, a).Destroy(context.Background(), "aws-01", true) })
			id := backend.SimIdentity("aws", "alice@x.io")
			titles := func() (out []string) {
				t.Helper()
				e := newEnv(t, a)
				be, err := e.Open(ctx, e.S.ActiveTarget())
				must(err)
				defer be.Close()
				rs, err := be.API().List(ctx, id, "todos")
				must(err)
				for _, r := range rs {
					out = append(out, r.Fields["title"].(string))
				}
				return out
			}
			e := newEnv(t, a)
			be, err := e.Open(ctx, e.S.ActiveTarget())
			must(err)
			must(be.API().SignIn(ctx, id))
			_, err = be.API().Create(ctx, id, "todos", map[string]any{"title": "kept"}, "r-1")
			must(err)
			be.Close()

			must(newEnv(t, b).DeployPreview(ctx, kind, "pr-1"))
			la, lb := newEnv(t, a).S.Target("aws-01").Locator, newEnv(t, b).S.Target("aws-01").Locator
			if la == lb {
				t.Fatalf("both checkouts use %s", la)
			}
			if got := titles(); len(got) != 1 || got[0] != "kept" {
				t.Fatalf("after the other checkout's preview: %v", got)
			}
			must(newEnv(t, b).Destroy(ctx, "aws-01", false))
			if got := titles(); len(got) != 1 || got[0] != "kept" {
				t.Fatalf("after that preview was destroyed: %v", got)
			}

			// A second target keeps the name, also where the directory has another.
			moved := filepath.Join(t.TempDir(), "renamed")
			must(os.Rename(b, moved))
			if got := newEnv(t, moved).Slug(); !strings.HasPrefix(got, "todo_") {
				t.Errorf("a renamed project's resources are called %s", got)
			}
		})
	}
}

// A project from before names had a random part keeps its names, and is
// refused what another one of them has made under the same name.
func TestOlderProjectsKeepTheirNames(t *testing.T) {
	needStandIn(t, backend.DynamoKind)
	older := func() string {
		dir := filepath.Join(t.TempDir(), "older-ownership")
		if err := project.Init(dir, "a@x.io", "todo.example.com"); err != nil {
			t.Fatal(err)
		}
		st := &project.State{Targets: []project.Target{{Name: "aws-01", Kind: backend.DynamoKind, Status: "destroyed"}}}
		if err := st.Save(dir); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	a, b := older(), older()
	if err := newEnv(t, a).Deploy(t.Context(), backend.DynamoKind); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = newEnv(t, a).Destroy(context.Background(), "aws-02", true) })
	if got := newEnv(t, a).S.Target("aws-02").Locator; got != "nshc-older-ownership-aws-02" {
		t.Errorf("the table of an older project is called %s", got)
	}
	err := newEnv(t, b).DeployPreview(t.Context(), backend.DynamoKind, "pr-1")
	if err == nil || !strings.Contains(err.Error(), "already there") {
		t.Errorf("the other one's table was taken over: %v", err)
	}
	if n := len(newEnv(t, b).S.Targets); n != 1 {
		t.Errorf("a refused target was recorded: %d", n)
	}
}
