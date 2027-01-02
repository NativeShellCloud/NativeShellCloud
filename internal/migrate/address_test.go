package migrate

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nshc/internal/project"
)

// An app without a hostname of its own calls the address its write end was
// given: after the first deploy, after a migration, and after the write end
// was taken down and made again. A hostname of the operator's is never
// replaced, and a preview changes nothing.
func TestAppWithoutAHostname(t *testing.T) {
	state := "open"
	entry := func() *httptest.Server {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "write_state": state, "mail": map[string]string{"state": "ok"}})
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	first, second := entry(), entry()
	old := http.DefaultTransport
	http.DefaultTransport = first.Client().Transport // both have the test certificate
	theHosted.noRoute = true
	t.Cleanup(func() { http.DefaultTransport, theHosted.noRoute = old, false })

	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "todo")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	calls := func(want, of string) {
		t.Helper()
		st := newEnv(t, dir).S
		client, err := os.ReadFile(filepath.Join(dir, "generated", "cloud.ts"))
		must(err)
		if st.Endpoint != want || st.EndpointOf != of || !strings.Contains(string(client), `BUILT_IN: string = "`+want+`"`) {
			t.Fatalf("endpoint %q of %q, want %q of %q, and in the client", st.Endpoint, st.EndpointOf, want, of)
		}
	}
	must(project.Init(dir, "a@x.io", ""))
	if b, _ := os.ReadFile(filepath.Join(dir, "nsh.json")); !strings.Contains(string(b), `"hosts": []`) {
		t.Errorf("nsh.json of an app without an address: %s", b)
	}
	// What `nshc init` wrote for everyone until now.
	must((&project.State{Endpoint: "https://todo.example.com"}).Save(dir))

	theHosted.origin = first.URL
	must(newEnv(t, dir).DeployPreview(ctx, "hosted", "pr-1"))
	calls("https://todo.example.com", "")
	e := newEnv(t, dir)
	var out strings.Builder
	e.Out = &out
	must(e.Deploy(ctx, "hosted"))
	calls(first.URL, "nsh-cf-02")
	if !strings.Contains(out.String(), `add "127.0.0.1" to capabilities.network.hosts`) {
		t.Errorf("deploy does not say what nsh.json needs:\n%s", out.String())
	}

	// Away to a stand-in, which has no address, and back to another entry.
	must(newEnv(t, dir).Migrate(ctx, Options{To: "cf"}))
	calls(first.URL, "nsh-cf-02")
	theHosted.origin, state = second.URL, "import"
	must(newEnv(t, dir).Migrate(ctx, Options{To: "hosted"}))
	calls(second.URL, "nsh-cf-03")

	// The operator's own hostname stays.
	st := newEnv(t, dir).S
	st.Endpoint, st.EndpointOf = "https://app.notes.test", ""
	must(st.Save(dir))
	state = "open"
	must(newEnv(t, dir).Deploy(ctx, "hosted"))
	calls("https://app.notes.test", "")
}
