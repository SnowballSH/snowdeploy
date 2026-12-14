package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SnowballSH/snowdeploy/internal/config"
	"github.com/SnowballSH/snowdeploy/internal/journal"
)

const orphanDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func orphanReceipt(t *testing.T, e journal.Entry) journal.Entry {
	t.Helper()
	j, err := journal.Open(filepath.Join(t.TempDir(), "journal.db"))
	if err != nil {
		t.Fatalf("journal.Open: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })

	e.Service, e.Action, e.Actor = "web", journal.ActionDeploy, "admin"
	e.NewDigest = orphanDigest
	if _, err := j.Begin(e); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := failOrphanedDeploys(j); err != nil {
		t.Fatalf("failOrphanedDeploys: %v", err)
	}
	got, err := j.Recent("web", 1)
	if err != nil || len(got) != 1 {
		t.Fatalf("Recent = %+v, %v", got, err)
	}
	if got[0].State != journal.StateFailed || got[0].FinishedAt.IsZero() {
		t.Fatalf("orphan was not closed out as failed: %+v", got[0])
	}
	return got[0]
}

// A run that died after its merge cannot be re-run: main already pins the
// digest, so the same deploy is refused. The receipt must point at Converge.
func TestOrphanedDeployPastItsMergePointsAtConverge(t *testing.T) {
	got := orphanReceipt(t, journal.Entry{
		State: "reconciling", PRNumber: 7, MergeSHA: "abc1234",
	})
	for _, want := range []string{"abc1234", "main already pins " + orphanDigest, "Converge will apply it"} {
		if !strings.Contains(got.Detail, want) {
			t.Errorf("detail = %q, want it to contain %q", got.Detail, want)
		}
	}
	if strings.Contains(got.Detail, "re-run") {
		t.Errorf("detail tells the operator to re-run a deploy main already pins: %q", got.Detail)
	}
}

func TestOrphanedDeployBeforeItsMergeStillSaysToReRun(t *testing.T) {
	proposed := orphanReceipt(t, journal.Entry{State: "checks", PRNumber: 7})
	if !strings.Contains(proposed.Detail, "PR #7 may still be open") ||
		!strings.Contains(proposed.Detail, "re-run") {
		t.Errorf("detail = %q, want the open pull request and a re-run", proposed.Detail)
	}

	early := orphanReceipt(t, journal.Entry{State: "detected"})
	if !strings.HasSuffix(early.Detail, "; re-run") {
		t.Errorf("detail = %q, want a plain re-run", early.Detail)
	}
}

// The deploy page holds /api/v1/events open for as long as it is up, and
// http.Server.Shutdown waits for every active request to finish. A stop with
// the page open used to wait out the whole grace and exit 1 with "context
// deadline exceeded".
func TestAStopWithAnEventStreamOpenDrainsPromptly(t *testing.T) {
	cfg, token := daemonConfig(t)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()

	d, err := build(ctx, cfg, nil)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	defer d.close()

	served := make(chan error, 1)
	go func() { served <- d.serve(ctx, cfg) }()

	base := "http://" + cfg.Listen
	waitUntilServing(t, base)
	stream := openEventStream(t, base, token)

	stop()
	stopped := time.Now()
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("stopping with an event stream open failed after %s: %v",
				time.Since(stopped).Round(time.Millisecond), err)
		}
	case <-time.After(2 * shutdownGrace):
		t.Fatal("the daemon never finished stopping")
	}
	if took := time.Since(stopped); took > shutdownGrace/3 {
		t.Errorf("stopping took %s with an event stream open; it must not wait out the %s grace",
			took, shutdownGrace)
	}
	if _, err := io.Copy(io.Discard, stream); err != nil {
		t.Errorf("the event stream was cut instead of ended: %v", err)
	}
}

// daemonConfig is a configuration the daemon starts on with no network: the
// GitHub App key is absent, so every sync fails closed before dialling out,
// which the daemon tolerates as a sealed secret store.
func daemonConfig(t *testing.T) (*config.Config, string) {
	t.Helper()
	dir := t.TempDir()

	const token = "shutdown-test-token"
	sum := sha256.Sum256([]byte(token))
	tokenHashFile := filepath.Join(dir, "cli-tokens.sha256")
	writeFile(t, tokenHashFile, hex.EncodeToString(sum[:])+" ci\n")

	addrs := freeLoopbackAddrs(t, 2)
	configFile := filepath.Join(dir, "config.yaml")
	writeFile(t, configFile, fmt.Sprintf(`listen: %s
metrics_listen: %s
repo_url: https://config.invalid/example/config
cache_dir: %s
unit_dir: %s
journal_path: %s
github_app_id: 1
github_install_id: 1
github_key_file: %s
github_owner: example
github_repo: config
cli_token_hash_file: %s
`,
		addrs[0], addrs[1],
		filepath.Join(dir, "repo"), filepath.Join(dir, "units"),
		filepath.Join(dir, "journal.db"), filepath.Join(dir, "absent.pem"),
		tokenHashFile))

	cfg, err := config.Load(configFile)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg, token
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// freeLoopbackAddrs picks n distinct loopback ports. Every listener stays open
// until all n are chosen, so the kernel cannot hand the same port out twice.
func freeLoopbackAddrs(t *testing.T, n int) []string {
	t.Helper()
	addrs := make([]string, 0, n)
	for range n {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("reserve a loopback port: %v", err)
		}
		defer func() { _ = ln.Close() }()
		addrs = append(addrs, ln.Addr().String())
	}
	return addrs
}

func waitUntilServing(t *testing.T, base string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/healthz", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the daemon never answered %s/healthz: %v", base, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func openEventStream(t *testing.T, base, token string) io.Reader {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open the event stream: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/events = %d, want 200", resp.StatusCode)
	}
	return resp.Body
}
