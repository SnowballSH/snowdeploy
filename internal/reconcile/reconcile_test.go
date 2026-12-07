package reconcile

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SnowballSH/snowdeploy/internal/manifest"
)

const safeTemplate = `[Unit]
Description={{.Name}}

[Container]
Image={{.Image.Repository}}@{{.Image.Digest}}
PublishPort=127.0.0.1:{{.Port}}:{{.Port}}
Network={{.Network}}
{{- range $k, $v := .Env}}
Environment={{$k}}={{$v}}
{{- end}}
{{- range .EnvFiles}}
EnvironmentFile={{.}}
{{- end}}
{{- range .Volumes}}
Volume={{.}}
{{- end}}

[Install]
WantedBy=default.target
`

// escapingTemplate renders a unit the manifest checks cannot see: the manifest
// is clean, the rendered unit is not.
const escapingTemplate = safeTemplate + "Privileged=true\n"

const testDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000abc"

func testManifest() *manifest.Manifest {
	return &manifest.Manifest{
		Name:     "web",
		Image:    manifest.Image{Repository: "registry.example.com/acme/web", Digest: testDigest},
		Template: "web.container.tmpl",
		Port:     8080,
		Network:  "acme",
		Env:      map[string]string{"MODE": "production"},
		EnvFiles: []string{"/etc/acme/web.env"},
		Volumes:  []string{"/srv/acme/web:/data:Z"},
		Health:   manifest.Health{URL: "http://127.0.0.1:8080/healthz", Timeout: time.Second},
	}
}

// fakeSystemd records what the applier asked the host to do, in order.
type fakeSystemd struct {
	mu       sync.Mutex
	calls    []string
	units    map[string]string
	running  map[string]string
	writeErr error
	restErr  error
}

func newFakeSystemd() *fakeSystemd {
	return &fakeSystemd{units: map[string]string{}, running: map[string]string{}}
}

func (f *fakeSystemd) WriteUnit(name, content string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "WriteUnit:"+name)
	if f.writeErr != nil {
		return f.writeErr
	}
	f.units[name] = content
	return nil
}

func (f *fakeSystemd) ReloadAndRestart(_ context.Context, service string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "ReloadAndRestart:"+service)
	return f.restErr
}

func (f *fakeSystemd) RunningImage(_ context.Context, service string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "RunningImage:"+service)
	d, ok := f.running[service]
	if !ok {
		return "", errors.New("not running")
	}
	return d, nil
}

func (f *fakeSystemd) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func TestRenderSubstitutesManifestFields(t *testing.T) {
	unit, err := Render(safeTemplate, testManifest())
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	for _, want := range []string{
		"Image=registry.example.com/acme/web@" + testDigest,
		"PublishPort=127.0.0.1:8080:8080",
		"Network=acme",
		"Environment=MODE=production",
		"EnvironmentFile=/etc/acme/web.env",
		"Volume=/srv/acme/web:/data:Z",
		"Description=web",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("rendered unit missing %q:\n%s", want, unit)
		}
	}
}

func TestRenderRejectsMissingKey(t *testing.T) {
	if _, err := Render("Image={{.NoSuchField}}\n", testManifest()); err == nil {
		t.Fatal("template referencing an unknown field rendered")
	}
}

func TestRenderRejectsUnparseableTemplate(t *testing.T) {
	if _, err := Render("{{.Name", testManifest()); err == nil {
		t.Fatal("malformed template rendered")
	}
}

// This is the rendered-unit safety gate proving red: a template that escapes
// the manifest rules must be caught before anything reaches the host.
func TestApplyRefusesEscapingTemplateBeforeWriting(t *testing.T) {
	f := newFakeSystemd()
	a := &Applier{S: f}

	err := a.Apply(t.Context(), testManifest(), escapingTemplate, nil)
	if err == nil {
		t.Fatal("Apply accepted a template that renders Privileged=true")
	}
	if !strings.Contains(err.Error(), "Privileged") {
		t.Errorf("error does not name the offending key: %v", err)
	}
	if calls := f.recorded(); len(calls) != 0 {
		t.Fatalf("host was touched despite the gate: %v", calls)
	}
}

func TestApplyRefusesNonLoopbackPublishBeforeWriting(t *testing.T) {
	f := newFakeSystemd()
	a := &Applier{S: f}

	tmpl := "[Container]\nImage={{.Image.Repository}}@{{.Image.Digest}}\n" +
		"PublishPort=0.0.0.0:{{.Port}}:{{.Port}}\n"
	if err := a.Apply(t.Context(), testManifest(), tmpl, nil); err == nil {
		t.Fatal("Apply accepted a public publish")
	}
	if calls := f.recorded(); len(calls) != 0 {
		t.Fatalf("host was touched despite the gate: %v", calls)
	}
}

// A manifest value is data for one unit line. One that brings lines of its own
// is refused by the manifest check, before any template renders it.
func TestApplyRefusesInjectedUnitLinesBeforeWriting(t *testing.T) {
	cases := map[string]func(*manifest.Manifest){
		"env value carrying a section": func(m *manifest.Manifest) {
			m.Env["MODE"] = "a\n[Service]\nExecStartPre=/bin/true"
		},
		"env value ending in a backslash": func(m *manifest.Manifest) {
			m.Env["MODE"] = `production \`
		},
		"volume carrying a key": func(m *manifest.Manifest) {
			m.Volumes = []string{"/srv/acme/web:/data\nPrivileged=true"}
		},
		"description carrying a key": func(m *manifest.Manifest) {
			m.Description = "web\nPodmanArgs=--privileged"
		},
	}
	for label, inject := range cases {
		t.Run(label, func(t *testing.T) {
			f := newFakeSystemd()
			a := &Applier{S: f}

			m := testManifest()
			inject(m)
			err := a.Apply(t.Context(), m, fleetTemplate, nil)
			if err == nil {
				t.Fatal("Apply accepted a manifest value that adds unit lines")
			}
			if !strings.Contains(err.Error(), "manifest web is invalid") {
				t.Errorf("the refusal did not come from the manifest check: %v", err)
			}
			if calls := f.recorded(); len(calls) != 0 {
				t.Fatalf("host was touched despite the gate: %v", calls)
			}
		})
	}
}

// fleetTemplate carries what the templates this daemon really deploys set and
// no rule may refuse: a pre-start hook, in-container root, a keep-id user
// namespace, a fixed address, the template's own volumes and publishes, and a
// podman argument.
const fleetTemplate = `[Unit]
Description={{.UnitDescription}}
Requires={{.Network}}-network.service
After={{.Network}}-network.service

[Container]
ContainerName={{.Name}}
Image={{.Image.Repository}}@{{.Image.Digest}}
Network={{.Network}}.network
IP=10.89.20.2
PublishPort=127.0.0.1:{{.Port}}:8090
PublishPort=127.0.0.1:9104:9104
{{- range $name, $value := .Env}}
Environment={{$name}}={{$value}}
{{- end}}
{{- range .EnvFiles}}
EnvironmentFile={{.}}
{{- end}}
UserNS=keep-id:uid=10001,gid=10001
{{- range .Volumes}}
Volume={{.}}
{{- end}}
Volume=%t/llm-gateway/anthropic-key:/secrets/anthropic-key:ro,Z
User=0
Tmpfs=/tmp:rw,noexec,nosuid,nodev,size=16M
ReadOnly=true
NoNewPrivileges=true
DropCapability=ALL
LogDriver=journald
# Quadlet in podman 4.9 has no StopTimeout= key.
PodmanArgs=--stop-timeout=30

[Service]
RuntimeDirectory=llm-gateway
ExecStartPre=/home/snowapps/.local/bin/llm-gateway-render-secret
Restart=on-failure
RestartSec=5s
MemoryMax=512M
CPUQuota=100%
TasksMax=256

[Install]
WantedBy=default.target
`

// fleetManifest has the value shapes real manifests carry: a hyphenated name,
// punctuation in the description, URLs, comma lists and addresses in env
// values, a named volume, and host volumes with mount options.
const fleetManifest = `name: llm-gateway
description: SnowSys LLM gateway (modelgate), the fleet's model proxy
image:
  repository: ghcr.io/snowballsh/modelgate
  digest: ` + testDigest + `
template: llm-gateway.container.tmpl
port: 8090
network: llm-net
env:
  PUBLIC_ADDR: 0.0.0.0:8090
  ALLOWED_HOSTS: llm.example.com,127.0.0.1
  ORIGIN: https://llm.example.com/v1
  MODELS_CONFIG_FILE: /config/models.json
  BUDGET_MONTHLY_USD: "225"
  WARM_UP: "off"
env_files:
  - /srv/snowsys/llm-gateway/gateway.env
volumes:
  - llm-gateway-data.volume:/data
  - /srv/snowsys/llm-gateway/data:/data:Z
  - /srv/snowsys/llm-gateway/config/models.json:/config/models.json:ro,Z
  - /home/snowapps/.config/llm-gateway/admin-token:/run/llm-gateway/admin-token:ro
health:
  url: http://127.0.0.1:9104/ready
  timeout: 60s
`

// The injection rules must cost a legitimate deploy nothing: everything a real
// manifest and template pair says still reaches the unit, line for line.
func TestApplyAcceptsWhatRealManifestsAndTemplatesCarry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	m, err := manifest.Parse([]byte(fleetManifest))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	m.Health.URL = srv.URL + "/ready"

	f := newFakeSystemd()
	a := &Applier{S: f, Lim: manifest.Limits{
		VolumePrefixes:  []string{"/srv/snowsys/", "/home/snowapps/"},
		EnvFilePrefixes: []string{"/srv/snowsys/"},
	}}
	if err := a.Apply(t.Context(), m, fleetTemplate, nil); err != nil {
		t.Fatalf("Apply refused a legitimate manifest and template: %v", err)
	}

	unit := f.units["llm-gateway.container"]
	for _, want := range []string{
		"Description=SnowSys LLM gateway (modelgate), the fleet's model proxy",
		"ContainerName=llm-gateway",
		"Image=ghcr.io/snowballsh/modelgate@" + testDigest,
		"Network=llm-net.network",
		"IP=10.89.20.2",
		"PublishPort=127.0.0.1:8090:8090",
		"PublishPort=127.0.0.1:9104:9104",
		"Environment=ALLOWED_HOSTS=llm.example.com,127.0.0.1",
		"Environment=ORIGIN=https://llm.example.com/v1",
		"Environment=BUDGET_MONTHLY_USD=225",
		"Environment=WARM_UP=off",
		"EnvironmentFile=/srv/snowsys/llm-gateway/gateway.env",
		"UserNS=keep-id:uid=10001,gid=10001",
		"Volume=llm-gateway-data.volume:/data",
		"Volume=/srv/snowsys/llm-gateway/config/models.json:/config/models.json:ro,Z",
		"Volume=/home/snowapps/.config/llm-gateway/admin-token:/run/llm-gateway/admin-token:ro",
		"Volume=%t/llm-gateway/anthropic-key:/secrets/anthropic-key:ro,Z",
		"User=0",
		"PodmanArgs=--stop-timeout=30",
		"ExecStartPre=/home/snowapps/.local/bin/llm-gateway-render-secret",
	} {
		if !strings.Contains(unit, want+"\n") {
			t.Errorf("written unit is missing the line %q:\n%s", want, unit)
		}
	}
}

func TestApplyHappyPathCallOrder(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	m := testManifest()
	m.Health.URL = srv.URL + "/healthz"

	f := newFakeSystemd()
	a := &Applier{S: f}

	if err := a.Apply(t.Context(), m, safeTemplate, nil); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	want := []string{"WriteUnit:web.container", "ReloadAndRestart:web"}
	got := f.recorded()
	if len(got) != len(want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("call %d = %q, want %q", i, got[i], want[i])
		}
	}
	if !strings.Contains(f.units["web.container"], "Image=registry.example.com/acme/web@"+testDigest) {
		t.Errorf("written unit is not the rendered one:\n%s", f.units["web.container"])
	}
}

func TestApplyStopsWhenRestartFails(t *testing.T) {
	f := newFakeSystemd()
	f.restErr = errors.New("unit failed to start")
	a := &Applier{S: f}

	m := testManifest()
	m.Health.URL = "http://127.0.0.1:1/healthz"

	err := a.Apply(t.Context(), m, safeTemplate, nil)
	if err == nil {
		t.Fatal("Apply succeeded despite a failed restart")
	}
	if !strings.Contains(err.Error(), "unit failed to start") {
		t.Errorf("error = %v", err)
	}
}

func TestProbeSucceedsAfterTransientFailures(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) <= 2 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if err := Probe(t.Context(), srv.URL, 3*time.Second, 5*time.Millisecond); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if hits.Load() < 3 {
		t.Errorf("probe gave up after %d attempts", hits.Load())
	}
}

func TestProbeFailsAtDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	err := Probe(t.Context(), srv.URL, 60*time.Millisecond, 5*time.Millisecond)
	if err == nil {
		t.Fatal("Probe succeeded against a permanently failing endpoint")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("error does not carry the last status: %v", err)
	}
}

func TestProbeFailsWhenUnreachable(t *testing.T) {
	if err := Probe(t.Context(), "http://127.0.0.1:1/healthz",
		50*time.Millisecond, 5*time.Millisecond); err == nil {
		t.Fatal("Probe succeeded against a closed port")
	}
}

func TestContainerNamesTriesTheBareNameFirst(t *testing.T) {
	got := ContainerNames("portfolio")
	want := []string{"portfolio", "systemd-portfolio"}
	if len(got) != len(want) {
		t.Fatalf("ContainerNames = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ContainerNames[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	// A unit that sets ContainerName= uses the bare name, and every unit this
	// was written against does. Trying only the prefixed form reports every
	// service as not running, which reads as total drift.
	if got[0] != "portfolio" {
		t.Errorf("the bare ContainerName= form must be tried first, got %q", got[0])
	}
}

func TestUnitNameDerivesFromService(t *testing.T) {
	if got := UnitName("web"); got != "web.container" {
		t.Errorf("UnitName = %q, want web.container", got)
	}
}
