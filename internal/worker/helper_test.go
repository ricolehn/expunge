package worker

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ricolehn/expunge/internal/brokers"
	"github.com/ricolehn/expunge/internal/config"
	"github.com/ricolehn/expunge/internal/store"
)

// The test program also plays two other roles, chosen by the environment.
const (
	asWorker  = "EXPUNGE_TEST_WORKER"  // a worker that can be killed
	asDelistd = "EXPUNGE_TEST_DELISTD" // Delistd with an imitated `confirm`
)

func TestMain(m *testing.M) {
	switch {
	case os.Getenv(asWorker) != "":
		workerProcess(os.Getenv(asWorker))
	case os.Getenv(asDelistd) != "":
		delistdProcess(os.Getenv(asDelistd))
	default:
		os.Exit(m.Run())
	}
}

// job is what a worker process has to know.
type job struct {
	Config        *config.Config
	List, Delistd string
	CA            []byte
	Clock         string // file with the time of the last step
}

func must(err error) {
	if err != nil {
		slog.Error("helper process", "error", err)
		os.Exit(1)
	}
}

// workerProcess runs one step after the other until it is killed. Its clock
// jumps from appointment to appointment.
func workerProcess(file string) {
	var j job
	doc, err := os.ReadFile(file)
	must(err)
	must(json.Unmarshal(doc, &j))
	began := time.Now()
	var base time.Time
	doc, err = os.ReadFile(j.Clock)
	must(err)
	must(base.UnmarshalText(doc))
	now := func() time.Time { return base.Add(time.Since(began)) }
	jump := func(t time.Time) {
		base = base.Add(max(0, t.Sub(now())))
		doc, err := now().MarshalText()
		must(err)
		must(os.WriteFile(j.Clock+".new", doc, 0o600))
		must(os.Rename(j.Clock+".new", j.Clock))
	}
	s, err := store.Open(j.Config.Database(), j.Config.Secret)
	must(err)
	s.Now = now
	list, err := brokers.ReadFile(j.List)
	must(err)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(j.CA)
	w := newWorker(j.Config, s, list, &tls.Config{RootCAs: pool}, j.Delistd, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	for {
		jump(w.Step(context.Background()))
	}
}

// imitation replaces `delistd confirm`, because the real one only opens pages on
// the public internet. Everything else still goes to the real program. Accept
// makes a broker's links work; without it they don't lead to a clear result.
type imitation struct {
	f   *fixture
	dir string
}

func (f *fixture) imitateLinks() *imitation {
	f.Helper()
	i := &imitation{f: f, dir: f.TempDir()}
	self, err := os.Executable()
	f.ok(err)
	f.ok(os.WriteFile(filepath.Join(i.dir, "real"), []byte(f.w.Delistd.Path), 0o600))
	script := "#!/bin/sh\n" + asDelistd + "='" + i.dir + "' exec '" + self + "' \"$@\"\n"
	path := filepath.Join(i.dir, "delistd")
	f.ok(os.WriteFile(path, []byte(script), 0o700))
	f.w.Delistd.Path = path
	return i
}

func (i *imitation) accept(broker string) {
	i.f.Helper()
	i.f.ok(os.WriteFile(filepath.Join(i.dir, "accept-"+broker), nil, 0o600))
}

// opened lists the brokers whose links were opened, once per attempt.
func (i *imitation) opened() []string {
	doc, _ := os.ReadFile(filepath.Join(i.dir, "opened"))
	return strings.Fields(string(doc))
}

func delistdProcess(dir string) {
	args := os.Args[1:]
	after := func(flag string) string {
		if n := slices.Index(args, flag); n >= 0 && n+1 < len(args) {
			return args[n+1]
		}
		return ""
	}
	exists := func(name string) bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil }

	if args[0] == "confirm" {
		broker := after("--broker")
		log, err := os.OpenFile(filepath.Join(dir, "opened"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		must(err)
		_, err = log.WriteString(broker + "\n")
		must(err)
		must(log.Close())
		if !exists("accept-" + broker) {
			os.Exit(1)
		}
		must(os.WriteFile(filepath.Join(dir, "accepted-"+broker), nil, 0o600))
		return
	}

	real, err := os.ReadFile(filepath.Join(dir, "real"))
	must(err)
	cmd := exec.Command(string(real), args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		os.Exit(1)
	}
	if args[0] != "export" {
		return
	}
	doc, err := os.ReadFile(after("-o"))
	must(err)
	var rep map[string]any
	must(json.Unmarshal(doc, &rep))
	list, _ := rep["brokers"].([]any)
	for _, b := range list {
		b := b.(map[string]any)
		if exists("accepted-" + b["broker_id"].(string)) {
			b["pipeline_status"] = "confirmed" // nothing ranks higher
		}
	}
	doc, err = json.Marshal(rep)
	must(err)
	must(os.WriteFile(after("-o"), doc, 0o600))
}
