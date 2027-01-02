package migrate

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"nshc/internal/backend"
	"nshc/internal/conformance"
	"nshc/internal/files"
	"nshc/internal/project"
	"nshc/internal/provider"
)

type testCreds map[string]string

func (m testCreds) Lookup(_, key string) string { return m[key] }

// mailbox is a mail server that accepts every message and keeps the last
// body. It listens on every interface, so a container reaches it too.
type mailbox struct {
	port string
	mu   sync.Mutex
	last string
	got  chan struct{}
}

func newMailbox(t *testing.T) *mailbox {
	t.Helper()
	l, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	_, port, _ := net.SplitHostPort(l.Addr().String())
	m := &mailbox{port: port, got: make(chan struct{}, 16)}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go m.serve(c)
		}
	}()
	return m
}

func (m *mailbox) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	say := func(s string) { fmt.Fprintf(c, "%s\r\n", s) }
	say("220 test mailbox")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		switch cmd := strings.ToUpper(strings.TrimSpace(line)); {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			say("250 test")
		case strings.HasPrefix(cmd, "DATA"):
			say("354 go on")
			var body strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil || l == ".\r\n" {
					break
				}
				body.WriteString(l)
			}
			m.mu.Lock()
			m.last = body.String()
			m.mu.Unlock()
			m.got <- struct{}{}
			say("250 kept")
		case strings.HasPrefix(cmd, "QUIT"):
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

var codeInMail = regexp.MustCompile(`[0-9]{6}`)

// A docker target is a PostgreSQL database and the entry function in a
// container that nshc builds and runs. The app moves there from Cloudflare
// with its data, the entry is deployed during the migration, a member signs
// in with a code that the container sent by SMTP, and the entry passes the
// protocol's checks over HTTP, writes included.
func TestDockerTarget(t *testing.T) {
	if os.Getenv("NSHC_SKIP_PG") != "" {
		t.Skip("NSHC_SKIP_PG set")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("docker is not running")
	}
	ctx := context.Background()
	admin, err := backend.EnsurePG(ctx, os.Getenv("NSHC_PG_URL"), func(s string) { t.Log(s) })
	if err != nil {
		t.Skipf("no PostgreSQL: %v", err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	mail := newMailbox(t)
	dir := filepath.Join(t.TempDir(), "boxed")
	must(project.Init(dir, "a@x.io", "todo.example.com"))
	must(os.WriteFile(filepath.Join(dir, "cloud.ts"), []byte(`import { app, auth, collection, field, storage } from 'nsh-cloud'
export default app({
  auth: auth.emailOTP(),
  todos: collection({ title: field.string().trim().min(1).max(200), done: field.boolean(false) }).owner(),
  photos: storage({ maxSize: '1MB' }).owner(),
})
`), 0o644))
	env := func() *Env {
		e := newEnv(t, dir)
		e.Creds = testCreds{
			provider.KeyPGURL:    os.Getenv("NSHC_PG_URL"),
			provider.KeyMailFrom: "login@example.com",
			provider.KeySMTPURL:  "smtp://127.0.0.1:" + mail.port,
		}
		return e
	}
	t.Cleanup(func() {
		box := "nshc-" + strings.ReplaceAll(newEnv(t, dir).Slug(), "_", "-") + "-docker-01"
		exec.Command("docker", "rm", "--force", box).Run()
		exec.Command("docker", "rmi", "--force", box).Run()
		for _, tg := range newEnv(t, dir).S.Targets {
			if tg.Kind == "docker" {
				_ = backend.DropPGDatabase(context.Background(), admin, tg.Locator)
			}
		}
	})

	must(env().Deploy(ctx, "cf"))
	e := env()
	b, err := e.Open(ctx, e.S.ActiveTarget())
	must(err)
	id := backend.OTPIdentity("cf", "a@x.io")
	must(b.API().SignIn(ctx, id))
	_, err = b.API().Create(ctx, id, "todos", map[string]any{"title": "moved in a box"}, "req-box-1")
	must(err)
	// A file, too: its record, its content, and the word that it is whole.
	sum := sha256.Sum256([]byte("kept"))
	in := files.Info{Name: "k.txt", Type: "text/plain", Size: 4, SHA256: hex.EncodeToString(sum[:])}
	file, err := b.API().Create(ctx, id, "photos", map[string]any{"name": in.Name, "type": in.Type, "size": "4", "sha256": in.SHA256}, "req-box-2")
	must(err)
	store, err := e.Files(ctx, e.S.ActiveTarget())
	must(err)
	must(store.Put(ctx, files.Key("photos", file.ID), in, strings.NewReader("kept")))
	_, err = b.API().Update(ctx, id, "photos", file.ID, map[string]any{"ready": true})
	must(err)
	b.Close()

	must(env().Migrate(ctx, Options{To: "docker"}))
	e = env()
	tg := e.S.ActiveTarget()
	if tg == nil || tg.Kind != "docker" || !strings.HasPrefix(tg.Entry, "http://127.0.0.1:") {
		t.Fatalf("after the migration the write end is %+v", tg)
	}

	results := conformance.Run(ctx, conformance.Options{
		Origin: tg.Entry, Email: "a@x.io", Write: true, Collection: e.P.App.Collection("todos"), Storage: e.P.App.Collection("photos"),
		Code: func() (string, error) {
			<-mail.got
			mail.mu.Lock()
			defer mail.mu.Unlock()
			if strings.Contains(mail.last, "password") {
				return "", fmt.Errorf("the mail carries more than a code")
			}
			return codeInMail.FindString(mail.last[strings.Index(mail.last, "\r\n\r\n")+4:]), nil
		},
	})
	ran := 0
	for _, r := range results {
		if r.Skipped != "" {
			continue
		}
		ran++
		if !r.OK {
			t.Errorf("✗ %s: %s", r.Name, r.Got)
		}
	}
	if ran < 45 {
		t.Errorf("only %d checks ran against the container", ran)
	}

	// The record made on Cloudflare is there, behind the container.
	b, err = e.Open(ctx, tg)
	must(err)
	defer b.Close()
	recs, err := b.API().List(ctx, backend.OTPIdentity("aws", "a@x.io"), "todos")
	must(err)
	if len(recs) != 1 || recs[0].Fields["title"] != "moved in a box" {
		t.Errorf("records after the move: %+v", recs)
	}

	store, err = e.Files(ctx, tg)
	must(err)
	if err := store.Check(ctx, files.Key("photos", file.ID), in); err != nil {
		t.Errorf("the file after the move: %v", err)
	}

	// Deployed without a sender, the entry cannot sign anyone in. The
	// transcript says so, and how to sign in on this machine meanwhile.
	var with, without bytes.Buffer
	e = env()
	e.Yes, e.Out = true, &with
	must(e.Deploy(ctx, "docker"))
	e = env()
	e.Yes, e.Out = true, &without
	e.Creds = testCreds{provider.KeyPGURL: os.Getenv("NSHC_PG_URL")}
	must(e.Deploy(ctx, "docker"))
	if strings.Contains(with.String(), "mail_not_configured") {
		t.Errorf("a deploy with a sender warns about mail:\n%s", with.String())
	}
	if out := without.String(); !strings.Contains(out, "mail_not_configured") || !strings.Contains(out, "nshc serve --target "+tg.Name+" --dev-code") {
		t.Errorf("a deploy without a sender does not say so:\n%s", out)
	}
}

// An update that cannot work leaves the container in service as it was, one
// that fails at the switch puts it back, and one that works replaces it at the
// same address after a short gap.
func TestContainerUpdate(t *testing.T) {
	needStandIn(t, "docker")
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("docker is not running")
	}
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "update")
	if err := project.Init(dir, "a@x.io", ""); err != nil {
		t.Fatal(err)
	}
	deploy := func(more testCreds) error {
		e := newEnv(t, dir)
		c := testCreds{provider.KeyPGURL: os.Getenv("NSHC_PG_URL")}
		maps.Copy(c, more)
		e.Creds = c
		return e.Deploy(ctx, "docker")
	}
	t.Cleanup(func() {
		e := newEnv(t, dir)
		e.Creds = testCreds{provider.KeyPGURL: os.Getenv("NSHC_PG_URL")}
		if err := e.Destroy(context.Background(), "docker-01", true); err != nil {
			t.Error(err)
		}
	})
	if err := deploy(nil); err != nil {
		t.Fatal(err)
	}
	box := "nshc-" + strings.ReplaceAll(newEnv(t, dir).Slug(), "_", "-") + "-docker-01"
	id := func() string {
		out, _ := exec.Command("docker", "inspect", "--format", "{{.Id}} {{.State.Status}}", box).Output()
		return strings.TrimSpace(string(out))
	}
	at := newEnv(t, dir).S.ActiveTarget().Entry
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	answers := func() bool {
		res, err := client.Get(at + "/api/health")
		if err != nil {
			return false
		}
		res.Body.Close()
		return res.StatusCode == 200
	}
	first := id()

	// The new entry gives up at its start: the old one is not touched.
	err := deploy(testCreds{provider.KeyMailFrom: "nobody", provider.KeySMTPURL: "smtp://127.0.0.1:1"})
	if err == nil || !strings.Contains(err.Error(), "nothing was replaced") || !strings.Contains(err.Error(), "mail:") {
		t.Errorf("an entry that cannot start: %v", err)
	}
	if id() != first || !answers() {
		t.Errorf("the container in service was %s, is %s", first, id())
	}

	// It works, and its place is taken: the old one comes back.
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	err = deploy(testCreds{provider.KeyDockerPublish: busy.Addr().String()})
	if err == nil || !strings.Contains(err.Error(), "runs again") {
		t.Errorf("a port that is taken: %v", err)
	}
	for range 50 {
		if answers() {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if id() != first || !answers() {
		t.Errorf("the container in service was %s, is %s", first, id())
	}

	// A good one, watched from outside all the while.
	stop, gap := make(chan struct{}), make(chan time.Duration)
	go func() {
		var longest time.Duration
		last := time.Now()
		for {
			select {
			case <-stop:
				gap <- longest
				return
			case <-time.After(20 * time.Millisecond):
				if answers() {
					longest = max(longest, time.Since(last))
					last = time.Now()
				}
			}
		}
	}()
	err = deploy(nil)
	close(stop)
	longest := <-gap
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("longest gap between two answers: %s", longest.Round(time.Millisecond))
	if longest > 10*time.Second {
		t.Errorf("the app was away for %s", longest)
	}
	if id() == first || newEnv(t, dir).S.ActiveTarget().Entry != at || !answers() {
		t.Errorf("after the update: %s at %s, was at %s", id(), newEnv(t, dir).S.ActiveTarget().Entry, at)
	}
	if out, _ := exec.Command("docker", "ps", "-a", "--filter", "name="+box+"-", "--format", "{{.Names}}").Output(); len(out) > 0 {
		t.Errorf("left behind: %s", out)
	}
}
