package provider

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nshc/internal/project"
)

// A new target never takes over what is already in the account under its
// name, and the app's address is never taken from a Worker that is not the
// project's. Nothing is changed by either refusal.
func TestCFLeavesAloneWhatIsNotItsOwn(t *testing.T) {
	var db, worker, service string
	var changed []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/client/v4")
		if r.Method != "GET" {
			changed = append(changed, r.Method+" "+path)
		}
		body := `[]`
		switch {
		case r.Method == "POST" && path == "/accounts/acct/d1/database":
			body = `{"uuid":"db-new"}`
		case r.Method == "PUT" && path == "/accounts/acct/workers/domains":
			body = `{}`
		case path == "/accounts/acct/d1/database" && db != "":
			body = `[{"name":"` + db + `"}]`
		case path == "/accounts/acct/workers/scripts/"+worker+"/settings":
			body = `{}`
		case strings.HasSuffix(path, "/settings"):
			w.WriteHeader(404)
			w.Write([]byte(`{"success":false,"errors":[{"code":10007,"message":"not found"}]}`))
			return
		case path == "/zones":
			body = `[{"id":"z1"}]`
		case path == "/accounts/acct/workers/domains" && service != "":
			body = `[{"hostname":"app.example.com","service":"` + service + `"}]`
		}
		w.Write([]byte(`{"success":true,"result":` + body + `}`))
	}))
	defer srv.Close()
	s := cfProject(srv.URL)
	s.Endpoint, s.Targets = "https://app.example.com", []string{"cf-01", "cf-02"}
	s.Confirm = func(string) bool { return true } // --yes

	db = "nshc-my-app-cf-02"
	if _, err := (cf{}).Allocate(t.Context(), s, "cf-02"); err == nil || !strings.Contains(err.Error(), "D1 database "+db) {
		t.Errorf("a database that is there: %v", err)
	}
	db, worker = "", "nshc-my-app-cf-02"
	if _, err := (cf{}).Allocate(t.Context(), s, "cf-02"); err == nil || !strings.Contains(err.Error(), "Worker "+worker) {
		t.Errorf("a Worker that is there: %v", err)
	}
	tg := &project.Target{Name: "cf-02", Kind: "cf", Locator: "d1:x"}
	service = "nshc-my-app-99-cf-01"
	if err := (cf{}).RouteFree(t.Context(), s); err == nil || !strings.Contains(err.Error(), service) {
		t.Errorf("an address in use, before the deploy: %v", err)
	}
	if err := (cf{}).SwitchRoute(t.Context(), s, tg); err == nil || !strings.Contains(err.Error(), service) {
		t.Errorf("an address in use was taken: %v", err)
	}
	if len(changed) > 0 {
		t.Fatalf("a refusal changed something: %v", changed)
	}

	// What is free, and what is the project's own.
	db, worker, service = "nshc-my-app-cf-020", "", "nshc-my-app-cf-01"
	if loc, err := (cf{}).Allocate(t.Context(), s, "cf-02"); err != nil || loc != "d1:db-new" {
		t.Errorf("allocate: %q, %v", loc, err)
	}
	if err := (cf{}).RouteFree(t.Context(), s); err != nil {
		t.Errorf("the project's own address: %v", err)
	}
	if err := (cf{}).SwitchRoute(t.Context(), s, tg); err != nil {
		t.Errorf("the address moves between the project's Workers: %v", err)
	}
}

func TestLambdaAndBucketThatAreThere(t *testing.T) {
	dir := installFakeAWS(t, "deploy", nil)
	there := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := &Project{Dir: t.TempDir(), Slug: "x", Log: func(string) {}, Creds: mapCreds{KeyAWSRemote: "1"}}
	tg := &project.Target{Name: "aws-01", Kind: "aws"}

	// Refused before a server is made, which takes minutes and is billed.
	there("fn")
	if _, err := (aws{}).Allocate(t.Context(), s, "aws-01"); err == nil || !strings.Contains(err.Error(), "Lambda nshc-x-aws-01") {
		t.Errorf("a Lambda that is there: %v", err)
	}
	if calls, _ := os.ReadFile(filepath.Join(dir, "calls")); strings.Contains(string(calls), "rds ") {
		t.Errorf("RDS was touched: %s", calls)
	}

	there("bucket")
	if err := ensureS3(t.Context(), s, tg); err == nil || !strings.Contains(err.Error(), "S3 bucket") || tg.Files != "" {
		t.Errorf("a bucket that is there: %v, recorded as %q", err, tg.Files)
	}
	// One the target has on record is its own.
	tg.Files = "s3:xx-test-1/nshc-x-aws-01-123456789012"
	if err := ensureS3(t.Context(), s, tg); err != nil {
		t.Errorf("the target's own bucket: %v", err)
	}
}
