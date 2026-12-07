package deploy

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SnowballSH/snowdeploy/internal/gitops"
	"github.com/SnowballSH/snowdeploy/internal/journal"
	"github.com/SnowballSH/snowdeploy/internal/manifest"
	"github.com/SnowballSH/snowdeploy/internal/reconcile"
)

const (
	digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	digestC = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	digestD = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"

	testRepoWebURL = "https://github.com/acme/config"
)

func manifestYAML(digest string) string {
	return fmt.Sprintf(`name: web
image:
  repository: registry.example.com/acme/web
  digest: %s
template: web.container.tmpl
port: 8080
network: acme
health:
  url: http://127.0.0.1:8080/healthz
`, digest)
}

// ---- fakes -----------------------------------------------------------------

// fakeRepo keeps the configuration repository's main and the daemon's fetched
// mirror apart, the way the real gitops repo does: Manifest reads the mirror,
// merge lands on main, and only Sync brings the mirror up to date. A fake
// with a single view would make every staleness bug invisible.
type fakeRepo struct {
	mu        sync.Mutex
	main      map[string]string
	mirror    map[string]string
	templates map[string]string
	syncs     int
	syncErr   error

	// onSync runs after each successful sync, outside the lock, with the
	// sync's ordinal — a test's hook for moving main between two syncs.
	onSync func(syncs int)
}

func newFakeRepo(digest string) *fakeRepo {
	return &fakeRepo{
		main:      map[string]string{"web": manifestYAML(digest)},
		mirror:    map[string]string{"web": manifestYAML(digest)},
		templates: map[string]string{"web.container.tmpl": "[Container]\nImage={{.Image.Repository}}@{{.Image.Digest}}\n"},
	}
}

func (r *fakeRepo) Sync(context.Context) (string, error) {
	r.mu.Lock()
	r.syncs++
	if r.syncErr != nil {
		err := r.syncErr
		r.mu.Unlock()
		return "", err
	}
	for service, content := range r.main {
		r.mirror[service] = content
	}
	n, onSync := r.syncs, r.onSync
	r.mu.Unlock()
	if onSync != nil {
		onSync(n)
	}
	return "headsha", nil
}

// SyncState mirrors the gitops contract: the reason is safe fixed vocabulary,
// never the error Sync returned.
func (r *fakeRepo) SyncState() (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.syncErr != nil {
		return true, errors.New("the configuration repository could not be fetched")
	}
	return true, nil
}

func (r *fakeRepo) Manifest(service string) (*manifest.Manifest, []byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	raw, ok := r.mirror[service]
	if !ok {
		return nil, nil, fmt.Errorf("no manifest for %s", service)
	}
	m, err := manifest.Parse([]byte(raw))
	if err != nil {
		return nil, nil, err
	}
	return m, []byte(raw), nil
}

func (r *fakeRepo) Template(name string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.templates[name]
	if !ok {
		return "", fmt.Errorf("no template %s", name)
	}
	return t, nil
}

func (r *fakeRepo) Services() ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for name := range r.mirror {
		out = append(out, name)
	}
	return out, nil
}

// seed plants a service in both main and the mirror, as if it had always
// been there.
func (r *fakeRepo) seed(service, content string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.main[service] = content
	r.mirror[service] = content
}

// setOnSync installs the after-sync hook.
func (r *fakeRepo) setOnSync(fn func(syncs int)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onSync = fn
}

// merge simulates a PR landing on main. The mirror learns of it only when
// something syncs.
func (r *fakeRepo) merge(service string, content []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.main[service] = string(content)
}

type prCall struct {
	Service string
	Content string
	Title   string
}

type fakePR struct {
	mu sync.Mutex

	opened   []prCall
	merged   []int
	closed   []int
	comments []string
	next     int

	checksOK     bool
	checksDetail string
	checksErr    error
	mergeErr     error

	// mergeErrTimes bounds how many merges fail before succeeding; 0 with a
	// non-nil mergeErr means every merge fails. updated counts UpdateBranch
	// calls; updateErr makes them fail.
	mergeErrTimes int
	mergeFailed   int
	updated       []int
	updateErr     error

	// onOpen lets a test see the merged content land on the fake repo;
	// onMerge lets one observe the span between them. beforeOpen and
	// beforeClose run first with the call's context, so a test can stall the
	// call or inspect its deadline.
	onChecks    func(context.Context) error
	beforeOpen  func(context.Context) error
	beforeClose func(context.Context) error
	onOpen      func(service string, content []byte)
	onMerge     func()

	checkBase func(service string, expected []byte) error
}

func (p *fakePR) OpenManifestPR(
	ctx context.Context, service string, expected, content []byte, title, _ string,
) (int, error) {
	if p.beforeOpen != nil {
		if err := p.beforeOpen(ctx); err != nil {
			return 0, err
		}
	}
	if p.checkBase != nil {
		if err := p.checkBase(service, expected); err != nil {
			return 0, err
		}
	}
	p.mu.Lock()
	p.next++
	n := p.next
	p.opened = append(p.opened, prCall{Service: service, Content: string(content), Title: title})
	onOpen := p.onOpen
	p.mu.Unlock()

	if onOpen != nil {
		onOpen(service, content)
	}
	return n, nil
}

func (p *fakePR) WaitChecks(ctx context.Context, _ int, _ time.Duration) (bool, string, error) {
	if p.onChecks != nil {
		if err := p.onChecks(ctx); err != nil {
			return false, "", err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.checksOK, p.checksDetail, p.checksErr
}

func (p *fakePR) Merge(_ context.Context, n int) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.mergeErr != nil {
		if p.mergeErrTimes == 0 || p.mergeFailed < p.mergeErrTimes {
			p.mergeFailed++
			return "", p.mergeErr
		}
	}
	p.merged = append(p.merged, n)
	onMerge := p.onMerge
	if onMerge != nil {
		onMerge()
	}
	return fmt.Sprintf("mergesha%d", n), nil
}

func (p *fakePR) UpdateBranch(_ context.Context, n int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.updateErr != nil {
		return p.updateErr
	}
	p.updated = append(p.updated, n)
	return nil
}

func (p *fakePR) ClosePR(ctx context.Context, n int, comment string) error {
	if p.beforeClose != nil {
		if err := p.beforeClose(ctx); err != nil {
			return err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = append(p.closed, n)
	p.comments = append(p.comments, comment)
	return nil
}

func (p *fakePR) snapshot() ([]prCall, []int, []int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]prCall(nil), p.opened...),
		append([]int(nil), p.merged...),
		append([]int(nil), p.closed...)
}

type fakeApplier struct {
	mu         sync.Mutex
	applied    []string
	appliedBy  []string
	appliedEnv []map[string]string
	failOn     map[string]error
	gate       chan struct{}

	// host, when set, is told what each successful apply left running, so
	// the inspector answers for the host as the applier left it and not for
	// the host as the test began.
	host *fakeInspector
}

func (a *fakeApplier) Apply(
	_ context.Context, m *manifest.Manifest, _ string, onPhase reconcile.PhaseFunc,
) error {
	a.mu.Lock()
	a.applied = append(a.applied, m.Image.Digest)
	a.appliedBy = append(a.appliedBy, m.Name)
	a.appliedEnv = append(a.appliedEnv, m.Env)
	gate := a.gate
	err := a.failOn[m.Image.Digest]
	a.mu.Unlock()

	if onPhase != nil {
		onPhase(reconcile.PhaseRestarting)
	}
	if gate != nil {
		<-gate
	}
	if onPhase != nil {
		onPhase(reconcile.PhaseProbing)
	}
	if err == nil && a.host != nil {
		a.host.set(m.Name, m.Image.Digest)
	}
	return err
}

func (a *fakeApplier) calls() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.applied...)
}

// envs is each applied manifest's env map, in order.
func (a *fakeApplier) envs() []map[string]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]map[string]string(nil), a.appliedEnv...)
}

// callsFor is the digests applied for one service, in order.
func (a *fakeApplier) callsFor(name string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for i, digest := range a.applied {
		if a.appliedBy[i] == name {
			out = append(out, digest)
		}
	}
	return out
}

type fakeInspector struct {
	mu      sync.Mutex
	running map[string]string
}

func (i *fakeInspector) RunningImage(_ context.Context, service string) (string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	d, ok := i.running[service]
	if !ok {
		return "", errors.New("not running")
	}
	return d, nil
}

func (i *fakeInspector) set(service, digest string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.running[service] = digest
}

func (i *fakeInspector) stop(service string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.running, service)
}

// faultyStore is the journal with chosen writes failing: failures names how
// many of a method's next calls return an error before the real journal is
// reached again, and calls counts every attempt.
type faultyStore struct {
	Store

	mu       sync.Mutex
	failures map[string]int
	calls    map[string]int
}

func withFaults(h *harness, failures map[string]int) *faultyStore {
	s := &faultyStore{Store: h.jrnl, failures: failures, calls: map[string]int{}}
	h.engine.opts.Journal = s
	return s
}

func (s *faultyStore) fault(method string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[method]++
	if s.failures[method] == 0 {
		return nil
	}
	s.failures[method]--
	return fmt.Errorf("%s: disk I/O error", method)
}

func (s *faultyStore) attempts(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[method]
}

func (s *faultyStore) Finish(id int64, state, detail string) error {
	if err := s.fault("Finish"); err != nil {
		return err
	}
	return s.Store.Finish(id, state, detail)
}

func (s *faultyStore) SetPR(id int64, prNumber int) error {
	if err := s.fault("SetPR"); err != nil {
		return err
	}
	return s.Store.SetPR(id, prNumber)
}

func (s *faultyStore) SetMergeSHA(id int64, sha string) error {
	if err := s.fault("SetMergeSHA"); err != nil {
		return err
	}
	return s.Store.SetMergeSHA(id, sha)
}

// shutdownApplier applies like the fake it wraps and then behaves as the real
// one does when the daemon is told to stop mid-apply: the base context is
// cancelled underneath it and it returns that context's error.
type shutdownApplier struct {
	*fakeApplier
	shutdown context.CancelFunc
}

func (a shutdownApplier) Apply(
	ctx context.Context, m *manifest.Manifest, tmpl string, onPhase reconcile.PhaseFunc,
) error {
	if err := a.fakeApplier.Apply(ctx, m, tmpl, onPhase); err != nil {
		return err
	}
	a.shutdown()
	return ctx.Err()
}

// ---- harness ---------------------------------------------------------------

type harness struct {
	engine  *Engine
	repo    *fakeRepo
	pr      *fakePR
	applier *fakeApplier
	insp    *fakeInspector
	jrnl    *journal.Journal

	mu     sync.Mutex
	events []Event
	done   chan struct{}
	closed bool
}

func newHarness(t *testing.T, startDigest string) *harness {
	t.Helper()

	j, err := journal.Open(filepath.Join(t.TempDir(), "j.db"))
	if err != nil {
		t.Fatalf("journal.Open: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })

	h := &harness{
		repo:    newFakeRepo(startDigest),
		pr:      &fakePR{checksOK: true},
		applier: &fakeApplier{failOn: map[string]error{}},
		insp:    &fakeInspector{running: map[string]string{"web": startDigest}},
		jrnl:    j,
		done:    make(chan struct{}),
	}
	h.pr.onOpen = func(service string, content []byte) { h.repo.merge(service, content) }
	h.applier.host = h.insp

	h.engine = New(t.Context(), Options{
		Repo:           h.repo,
		PR:             h.pr,
		Applier:        h.applier,
		Journal:        j,
		Inspector:      h.insp,
		Notify:         h.record,
		CheckPoll:      time.Millisecond,
		RevertAttempts: 3,
		RevertBackoff:  time.Millisecond,
		MergeBackoff:   time.Millisecond,
		RepoWebURL:     testRepoWebURL,
	})
	t.Cleanup(h.engine.Wait)
	return h
}

func (h *harness) record(e Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, e)
	if !h.closed && isTerminal(e.State) {
		h.closed = true
		close(h.done)
	}
}

// reset clears the recorded events so the next flow can be observed on its own.
func (h *harness) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.done = make(chan struct{})
	h.closed = false
	h.events = nil
}

func (h *harness) eventList() []Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Event(nil), h.events...)
}

func (h *harness) states() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, e := range h.events {
		out = append(out, e.State)
	}
	return out
}

func (h *harness) waitTerminal(t *testing.T) {
	t.Helper()
	h.mu.Lock()
	done := h.done
	h.mu.Unlock()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("no terminal state within 5s; states so far: %v", h.states())
	}
}

func (h *harness) entry(t *testing.T, id int64) journal.Entry {
	t.Helper()
	entries, err := h.jrnl.Recent("web", 50)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	for _, e := range entries {
		if e.ID == id {
			return e
		}
	}
	t.Fatalf("journal entry %d not found", id)
	return journal.Entry{}
}

// ---- tests -----------------------------------------------------------------

func TestDeployHappyPathStateSequence(t *testing.T) {
	h := newHarness(t, digestA)

	id, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h.waitTerminal(t)

	want := []string{
		StateDetected, StateDetected, StatePROpen, StateChecks, StateMerged,
		StateReconciling, StateReconciling, StateProbing, StateHealthy,
	}
	got := h.states()
	if len(got) != len(want) {
		t.Fatalf("states = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("state %d = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}
	var sawRestarting bool
	for _, ev := range h.eventList() {
		if ev.State == StateReconciling && strings.Contains(ev.Detail, "restarting web") {
			sawRestarting = true
		}
	}
	if !sawRestarting {
		t.Error("the restart phase was silent: no reconciling event says it is restarting")
	}

	e := h.entry(t, id)
	if e.State != journal.StateHealthy {
		t.Errorf("journal state = %q, want healthy", e.State)
	}
	if e.OldDigest != digestA || e.NewDigest != digestB {
		t.Errorf("journal digests = %s -> %s", e.OldDigest, e.NewDigest)
	}
	if e.Actor != "admin" {
		t.Errorf("actor = %q", e.Actor)
	}
	if e.Action != journal.ActionDeploy {
		t.Errorf("action = %q", e.Action)
	}
	if e.PRNumber == 0 || e.MergeSHA == "" {
		t.Errorf("journal lost the PR trail: pr=%d merge=%q", e.PRNumber, e.MergeSHA)
	}
	if e.FinishedAt.IsZero() {
		t.Error("journal entry never finished")
	}

	if applied := h.applier.calls(); len(applied) != 1 || applied[0] != digestB {
		t.Errorf("applied = %v, want [%s]", applied, digestB)
	}

	opened, merged, closed := h.pr.snapshot()
	if len(opened) != 1 || !strings.Contains(opened[0].Content, digestB) {
		t.Errorf("PR content did not carry the new digest: %+v", opened)
	}
	if strings.Contains(opened[0].Content, digestA) {
		t.Errorf("PR content still carries the old digest: %q", opened[0].Content)
	}
	if len(merged) != 1 {
		t.Errorf("merged = %v, want one merge", merged)
	}
	if len(closed) != 0 {
		t.Errorf("a successful deploy closed a PR: %v", closed)
	}
}

// A client that joins the stream mid-deploy still needs the links, so once
// the run learns its pull request and merge commit, every later event carries
// them — not just the transition that announced them.
func TestEventsCarryThePullRequestTrail(t *testing.T) {
	h := newHarness(t, digestA)

	if _, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin"); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h.waitTerminal(t)

	wantPRURL := testRepoWebURL + "/pull/1"
	wantMergeURL := testRepoWebURL + "/commit/mergesha1"
	for _, ev := range h.eventList() {
		if ev.State == StateDetected {
			// The queue announcement precedes the proposal, so it is the one
			// event that legitimately has no trail to carry.
			if ev.PRNumber != 0 || ev.PRURL != "" || ev.MergeURL != "" {
				t.Errorf("detected event carries a trail it cannot have yet: #%d %q %q",
					ev.PRNumber, ev.PRURL, ev.MergeURL)
			}
			continue
		}
		if ev.PRNumber != 1 || ev.PRURL != wantPRURL {
			t.Errorf("%s event pr trail = #%d %q, want #1 %q",
				ev.State, ev.PRNumber, ev.PRURL, wantPRURL)
		}
		merged := ev.State != StatePROpen && ev.State != StateChecks
		if merged && ev.MergeURL != wantMergeURL {
			t.Errorf("%s event merge url = %q, want %q", ev.State, ev.MergeURL, wantMergeURL)
		}
		if !merged && ev.MergeURL != "" {
			t.Errorf("%s event carries a merge url before the merge: %q", ev.State, ev.MergeURL)
		}
	}
}

func TestFailedChecksNeverTouchTheHost(t *testing.T) {
	h := newHarness(t, digestA)
	h.pr.checksOK = false
	h.pr.checksDetail = `check "verify" concluded failure`

	id, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h.waitTerminal(t)

	if got := h.states(); got[len(got)-1] != StateFailed {
		t.Fatalf("final state = %v, want failed", got)
	}
	if applied := h.applier.calls(); len(applied) != 0 {
		t.Fatalf("host was touched on a red check: %v", applied)
	}

	_, merged, closed := h.pr.snapshot()
	if len(merged) != 0 {
		t.Errorf("a red PR was merged: %v", merged)
	}
	if len(closed) != 1 {
		t.Errorf("the red PR was not closed: %v", closed)
	}

	e := h.entry(t, id)
	if e.State != journal.StateFailed {
		t.Errorf("journal state = %q, want failed", e.State)
	}
	if !strings.Contains(e.Detail, "verify") {
		t.Errorf("journal detail lost the reason: %q", e.Detail)
	}
	if !strings.Contains(e.Detail, "#1") {
		t.Errorf("a red check does not point at its pull request: %q", e.Detail)
	}
}

func TestProbeFailureRollsBackAndRevertsMain(t *testing.T) {
	h := newHarness(t, digestA)
	h.applier.failOn[digestB] = errors.New("web did not become healthy")

	id, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h.waitTerminal(t)

	if got := h.states(); got[len(got)-1] != StateRolledBack {
		t.Fatalf("final state = %v, want rolled-back", got)
	}

	applied := h.applier.calls()
	if len(applied) != 2 || applied[0] != digestB || applied[1] != digestA {
		t.Fatalf("applied = %v, want [new old] to restore the previous digest", applied)
	}

	opened, merged, _ := h.pr.snapshot()
	if len(opened) != 2 {
		t.Fatalf("opened %d PRs, want the deploy plus the revert", len(opened))
	}
	if !strings.Contains(opened[1].Title, "revert") {
		t.Errorf("second PR is not a revert: %q", opened[1].Title)
	}
	if !strings.Contains(opened[1].Content, digestA) {
		t.Errorf("revert PR does not restore the old digest: %q", opened[1].Content)
	}
	if len(merged) != 2 {
		t.Errorf("revert PR was not merged: %v", merged)
	}

	e := h.entry(t, id)
	if e.State != journal.StateRolledBack {
		t.Errorf("journal state = %q, want rolled-back", e.State)
	}
	if !strings.Contains(e.Detail, "healthy") {
		t.Errorf("journal detail lost the probe failure: %q", e.Detail)
	}

	// The failed deploy's proposal is merged and done with by the time the
	// probe fails; an event during the undo that still links it would render
	// the revert as the deploy walking backwards through "checks".
	events := h.eventList()
	probeIdx := -1
	for i, ev := range events {
		if ev.State == StateProbing {
			probeIdx = i
			break
		}
	}
	if probeIdx == -1 {
		t.Fatalf("no probing event recorded: %v", h.states())
	}
	var sawRestore, sawRevert, sawRevertChecks bool
	for _, ev := range events[probeIdx+1:] {
		if ev.PRNumber == 1 {
			t.Errorf("%s event after probing still links the failed deploy's PR #1 (%q)",
				ev.State, ev.Detail)
		}
		if strings.Contains(ev.Detail, "restoring") {
			sawRestore = true
		}
		if strings.Contains(ev.Detail, "reverting main") {
			sawRevert = true
		}
		if ev.State == StateChecks && ev.PRNumber == 2 {
			sawRevertChecks = true
		}
	}
	if !sawRestore {
		t.Error("the host restore was silent: no event says it is restoring the old digest")
	}
	if !sawRevert {
		t.Error("the revert was silent: no event says main is being reverted")
	}
	if !sawRevertChecks {
		t.Error("no checks event links the revert's own pull request")
	}
}

func TestDeployCheckWaitHasDeadline(t *testing.T) {
	h := newHarness(t, digestA)
	h.pr.onChecks = func(ctx context.Context) error {
		if _, ok := ctx.Deadline(); !ok {
			return errors.New("check wait has no deadline")
		}
		return nil
	}
	id, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatal(err)
	}
	h.waitTerminal(t)
	if e := h.entry(t, id); e.State != journal.StateHealthy {
		t.Fatalf("deploy = %q (%s), want healthy", e.State, e.Detail)
	}
}

// stallUntilDone stands in for a GitHub that accepts the connection and then
// never answers: only the call's own context can end it.
func stallUntilDone(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// Opening a proposal runs while the shared merge queue is held, on a context
// that otherwise ends only at shutdown. A stalled call must fail the run and
// give the queue back, not park every service behind it.
func TestStalledProposalFailsTheRunAndReleasesTheMergeQueue(t *testing.T) {
	h := newHarness(t, digestA)
	h.engine.opts.PRCallTimeout = 20 * time.Millisecond
	h.pr.beforeOpen = stallUntilDone

	id, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h.waitTerminal(t)

	e := h.entry(t, id)
	if e.State != journal.StateFailed {
		t.Fatalf("state = %q (%s), want failed", e.State, e.Detail)
	}
	if !strings.Contains(e.Detail, "could not open the manifest pull request") {
		t.Errorf("detail does not name the stalled call: %q", e.Detail)
	}
	if applied := h.applier.calls(); len(applied) != 0 {
		t.Errorf("host was touched without a proposal: %v", applied)
	}

	// Wait, not waitTerminal: the stalled run must have left the pending map,
	// or the same digest clicked again would join it instead of starting.
	h.engine.Wait()
	h.pr.beforeOpen = nil
	next, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy after the stall: %v", err)
	}
	h.engine.Wait()
	if e := h.entry(t, next); e.State != journal.StateHealthy {
		t.Fatalf("the deploy after a stalled one = %q (%s), want healthy", e.State, e.Detail)
	}
}

func TestRevertProposalAndAbandonedProposalCloseCarryDeadlines(t *testing.T) {
	requireDeadline := func(ctx context.Context) error {
		if _, ok := ctx.Deadline(); !ok {
			return errors.New("call has no deadline")
		}
		return nil
	}

	t.Run("revert proposal", func(t *testing.T) {
		h := newHarness(t, digestA)
		h.pr.beforeOpen = requireDeadline
		h.applier.failOn[digestB] = errors.New("web did not become healthy")

		id, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
		if err != nil {
			t.Fatalf("Deploy: %v", err)
		}
		h.waitTerminal(t)
		e := h.entry(t, id)
		if e.State != journal.StateRolledBack || !strings.Contains(e.Detail, "main reverted") {
			t.Fatalf("deploy = %q (%s), want rolled-back with main reverted", e.State, e.Detail)
		}
	})

	t.Run("abandoned proposal close", func(t *testing.T) {
		h := newHarness(t, digestA)
		h.pr.checksOK = false
		h.pr.checksDetail = `check "verify" concluded failure`
		h.pr.beforeClose = requireDeadline

		if _, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin"); err != nil {
			t.Fatalf("Deploy: %v", err)
		}
		h.waitTerminal(t)
		if _, _, closed := h.pr.snapshot(); len(closed) != 1 {
			t.Fatalf("closed = %v, want the abandoned proposal closed under a deadline", closed)
		}
	})
}

// A deploy that waited in the queue must be computed against the manifest as
// it is when its turn comes, not as it was at click time: the frozen content
// would silently revert whatever landed in between, and a rollback would
// restore the click-time digest, undoing an interleaved healthy deploy.
func TestQueuedDeployProposesAgainstTheManifestAtTheFrontOfTheQueue(t *testing.T) {
	h := newHarness(t, digestA)
	h.applier.failOn[digestC] = errors.New("web did not become healthy")

	gate := make(chan struct{})
	var reached sync.Once
	firstOpen := make(chan struct{})
	h.pr.mu.Lock()
	h.pr.onOpen = func(service string, content []byte) {
		reached.Do(func() { close(firstOpen) })
		<-gate
		h.repo.merge(service, content)
	}
	h.pr.mu.Unlock()

	first, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy to %s: %v", digestB, err)
	}
	<-firstOpen

	// Clicked while main still pins digestA: the click-time proposal would
	// say A -> C, and the click-time rollback target would be A.
	second, _, err := h.engine.Deploy(t.Context(), "web", digestC, "admin")
	if err != nil {
		t.Fatalf("Deploy to %s: %v", digestC, err)
	}
	close(gate)
	h.engine.Wait()

	if e := h.entry(t, first); e.State != journal.StateHealthy {
		t.Fatalf("first deploy = %q (%s), want healthy", e.State, e.Detail)
	}
	e := h.entry(t, second)
	if e.State != journal.StateRolledBack {
		t.Fatalf("second deploy = %q (%s), want rolled-back", e.State, e.Detail)
	}

	if e.OldDigest != digestB || e.NewDigest != digestC {
		t.Errorf("queued journal digests = %s -> %s, want %s -> %s",
			e.OldDigest, e.NewDigest, digestB, digestC)
	}

	opened, _, _ := h.pr.snapshot()
	if len(opened) != 3 {
		t.Fatalf("opened %d PRs, want deploy, queued deploy, revert", len(opened))
	}
	if strings.Contains(opened[1].Content, digestA) {
		t.Errorf("queued proposal reverts the interleaved deploy: %q", opened[1].Content)
	}
	if !strings.Contains(opened[1].Content, digestC) {
		t.Errorf("queued proposal lost its own digest: %q", opened[1].Content)
	}
	if !strings.Contains(opened[2].Content, digestB) {
		t.Errorf("revert restores the click-time digest, not the interleaved one: %q",
			opened[2].Content)
	}

	applied := h.applier.calls()
	if len(applied) != 3 || applied[2] != digestB {
		t.Fatalf("applied = %v, want the rollback to restore %s", applied, digestB)
	}
}

// When the queued-for manifest has changed shape underneath the wait — the
// current digest no longer occurs exactly once — the deploy must refuse
// rather than guess, and say how to recover.
func TestQueuedDeployFailsWhenTheManifestChangedShape(t *testing.T) {
	h := newHarness(t, digestA)

	gate := make(chan struct{})
	var reached sync.Once
	firstOpen := make(chan struct{})
	h.pr.mu.Lock()
	h.pr.onOpen = func(service string, content []byte) {
		reached.Do(func() { close(firstOpen) })
		<-gate
		// The landing carries the digest twice, so setDigest can no longer
		// find the one occurrence to rewrite.
		h.repo.merge(service, append(content, []byte("# was "+digestB+"\n")...))
	}
	h.pr.mu.Unlock()

	if _, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin"); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	<-firstOpen
	second, _, err := h.engine.Deploy(t.Context(), "web", digestC, "admin")
	if err != nil {
		t.Fatalf("second Deploy: %v", err)
	}
	close(gate)
	h.engine.Wait()

	e := h.entry(t, second)
	if e.State != journal.StateFailed {
		t.Fatalf("state = %q (%s), want failed", e.State, e.Detail)
	}
	if !strings.Contains(e.Detail, "changed while this deploy was queued") {
		t.Errorf("detail does not explain the refusal: %q", e.Detail)
	}
	opened, _, _ := h.pr.snapshot()
	if len(opened) != 1 {
		t.Fatalf("the refused deploy still opened a proposal: %d PRs", len(opened))
	}
}

// A shutdown mid-apply is not a failed probe. Rolling back on the cancelled
// context would rewrite the old unit file and then fail every restart, so the
// run must stop where it is and say how the host is brought back to main.
func TestShutdownDuringApplyFailsTheRunWithoutRollingBack(t *testing.T) {
	h := newHarness(t, digestA)
	baseCtx, shutdown := context.WithCancel(t.Context())
	defer shutdown()
	h.engine.baseCtx = baseCtx
	h.engine.opts.Applier = shutdownApplier{fakeApplier: h.applier, shutdown: shutdown}

	id, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h.waitTerminal(t)
	h.engine.Wait()

	if applied := h.applier.calls(); len(applied) != 1 || applied[0] != digestB {
		t.Fatalf("applied = %v, want the one interrupted apply of %s and no restore",
			applied, digestB)
	}
	for _, ev := range h.eventList() {
		if strings.Contains(ev.Detail, "probe failed; restoring") {
			t.Errorf("a shutdown was treated as a failed probe: %s %q", ev.State, ev.Detail)
		}
	}
	if opened, _, _ := h.pr.snapshot(); len(opened) != 1 {
		t.Errorf("opened %d PRs, want the deploy alone and no revert", len(opened))
	}

	e := h.entry(t, id)
	if e.State != journal.StateFailed {
		t.Fatalf("journal state = %q (%s), want failed", e.State, e.Detail)
	}
	if !strings.Contains(e.Detail, "interrupted by shutdown") {
		t.Errorf("detail does not say the deploy was interrupted: %q", e.Detail)
	}
	if !strings.Contains(e.Detail, "Converge will reapply what main pins") {
		t.Errorf("detail does not name the remedy: %q", e.Detail)
	}
}

func TestRollbackAlsoFailingLeavesFailedState(t *testing.T) {
	h := newHarness(t, digestA)
	h.applier.failOn[digestB] = errors.New("probe red")
	h.applier.failOn[digestA] = errors.New("old image gone too")

	id, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h.waitTerminal(t)

	if got := h.states(); got[len(got)-1] != StateFailed {
		t.Fatalf("final state = %v, want failed", got)
	}
	e := h.entry(t, id)
	if !strings.Contains(e.Detail, "old image gone too") {
		t.Errorf("journal detail lost the rollback failure: %q", e.Detail)
	}
}

func TestSecondDeployQueuesBehindTheFirst(t *testing.T) {
	h := newHarness(t, digestA)
	gate := make(chan struct{})
	h.applier.gate = gate

	if _, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin"); err != nil {
		t.Fatalf("first Deploy: %v", err)
	}

	// Wait until the first flow is inside Apply.
	deadline := time.Now().Add(2 * time.Second)
	for len(h.applier.calls()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("first deploy never reached Apply")
		}
		time.Sleep(time.Millisecond)
	}

	if _, _, err := h.engine.Deploy(t.Context(), "web", digestC, "admin"); err != nil {
		t.Fatalf("second Deploy: %v", err)
	}

	time.Sleep(50 * time.Millisecond)
	opened, _, _ := h.pr.snapshot()
	if len(opened) != 1 {
		t.Fatalf("second deploy opened a PR while the first was in flight: %d PRs", len(opened))
	}

	close(gate)
	h.applier.mu.Lock()
	h.applier.gate = nil
	h.applier.mu.Unlock()

	deadline = time.Now().Add(5 * time.Second)
	for {
		opened, _, _ = h.pr.snapshot()
		if len(opened) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("second deploy never ran: %d PRs", len(opened))
		}
		time.Sleep(time.Millisecond)
	}
	if !strings.Contains(opened[1].Content, digestC) {
		t.Errorf("queued deploy carried the wrong digest: %q", opened[1].Content)
	}
}

func TestRollbackWithNoTargetUsesLastHealthyDigest(t *testing.T) {
	h := newHarness(t, digestA)

	if _, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin"); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h.waitTerminal(t)

	h.reset()

	// main now pins digestB. A second deploy makes digestC current and leaves
	// digestB as the newest healthy digest that is *not* running.
	if _, _, err := h.engine.Deploy(t.Context(), "web", digestC, "operator"); err != nil {
		t.Fatalf("second Deploy: %v", err)
	}
	h.waitTerminal(t)

	h.reset()

	id, _, err := h.engine.Rollback(t.Context(), "web", "", "operator")
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	h.waitTerminal(t)

	e := h.entry(t, id)
	if e.Action != journal.ActionRollback {
		t.Errorf("action = %q, want rollback", e.Action)
	}
	if e.NewDigest != digestB {
		t.Errorf("rollback target = %s, want the previous healthy digest %s", e.NewDigest, digestB)
	}
	if e.State != journal.StateHealthy {
		t.Errorf("rollback state = %q", e.State)
	}
}

func TestRollbackWithNoHistoryFailsClosed(t *testing.T) {
	h := newHarness(t, digestA)
	if _, _, err := h.engine.Rollback(t.Context(), "web", "", "operator"); err == nil {
		t.Fatal("rollback succeeded with no healthy history")
	}
	if applied := h.applier.calls(); len(applied) != 0 {
		t.Fatalf("host was touched: %v", applied)
	}
}

func TestDeployRejectsTheDigestAlreadyPinned(t *testing.T) {
	h := newHarness(t, digestA)
	_, _, err := h.engine.Deploy(t.Context(), "web", digestA, "admin")
	if !errors.Is(err, ErrAlreadyAtDigest) {
		t.Fatalf("err = %v, want ErrAlreadyAtDigest", err)
	}
}

func TestDeployRejectsInvalidDigest(t *testing.T) {
	h := newHarness(t, digestA)
	for _, d := range []string{"", "latest", "sha256:short", "registry/x:tag"} {
		if _, _, err := h.engine.Deploy(t.Context(), "web", d, "admin"); err == nil {
			t.Errorf("digest %q accepted", d)
		}
	}
}

func TestDeployRejectsUnknownService(t *testing.T) {
	h := newHarness(t, digestA)
	if _, _, err := h.engine.Deploy(t.Context(), "nope", digestB, "admin"); err == nil {
		t.Fatal("unknown service accepted")
	}
}

func TestDriftReportsMismatchAndSilenceOnMatch(t *testing.T) {
	h := newHarness(t, digestA)

	drift, err := h.engine.Drift(t.Context())
	if err != nil {
		t.Fatalf("Drift: %v", err)
	}
	if len(drift) != 0 {
		t.Fatalf("clean host reported drift: %v", drift)
	}

	h.insp.mu.Lock()
	h.insp.running["web"] = digestC
	h.insp.mu.Unlock()

	drift, err = h.engine.Drift(t.Context())
	if err != nil {
		t.Fatalf("Drift: %v", err)
	}
	if _, ok := drift["web"]; !ok {
		t.Fatalf("drift not reported: %v", drift)
	}
	if !strings.Contains(drift["web"], digestC) {
		t.Errorf("drift detail lost the running digest: %q", drift["web"])
	}
}

func TestDriftReportsAServiceThatIsNotRunning(t *testing.T) {
	h := newHarness(t, digestA)
	h.insp.mu.Lock()
	delete(h.insp.running, "web")
	h.insp.mu.Unlock()

	drift, err := h.engine.Drift(t.Context())
	if err != nil {
		t.Fatalf("Drift: %v", err)
	}
	if _, ok := drift["web"]; !ok {
		t.Fatalf("a stopped service is drift; got %v", drift)
	}
}

func TestSetDigestReplacesExactlyOneOccurrence(t *testing.T) {
	raw := []byte(manifestYAML(digestA))
	out, err := setDigest(raw, digestA, digestB)
	if err != nil {
		t.Fatalf("setDigest: %v", err)
	}
	if strings.Count(string(out), digestB) != 1 {
		t.Errorf("expected exactly one new digest:\n%s", out)
	}
	if strings.Contains(string(out), digestA) {
		t.Errorf("old digest survived:\n%s", out)
	}
	if _, err := setDigest(raw, digestC, digestB); err == nil {
		t.Error("setDigest accepted a digest that is not in the file")
	}
}

// The base moving underneath a proposal is a normal event under strict branch
// protection. One update-branch round must recover it end to end.
func TestRefusedMergeRecoversAfterBranchUpdate(t *testing.T) {
	h := newHarness(t, digestA)
	h.pr.mu.Lock()
	h.pr.mergeErr = errors.New(`405 Required status check "verify" is expected`)
	h.pr.mergeErrTimes = 1
	h.pr.mu.Unlock()

	id, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h.waitTerminal(t)

	e := h.entry(t, id)
	if e.State != journal.StateHealthy {
		t.Fatalf("journal state = %q (%s), want healthy after one retry", e.State, e.Detail)
	}
	_, _, closed := h.pr.snapshot()
	if len(closed) != 0 {
		t.Errorf("a recovered deploy closed its own pull request: %v", closed)
	}
	h.pr.mu.Lock()
	updated := len(h.pr.updated)
	h.pr.mu.Unlock()
	if updated != 1 {
		t.Errorf("UpdateBranch calls = %d, want 1", updated)
	}
}

// A merge that stays refused must end the deploy, close the proposal so it
// cannot strand as an open PR, and say how many rounds were tried.
func TestExhaustedMergeRetriesFailAndCloseThePR(t *testing.T) {
	h := newHarness(t, digestA)
	h.pr.mu.Lock()
	h.pr.mergeErr = errors.New("405 base branch was modified")
	h.pr.mu.Unlock()

	id, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h.waitTerminal(t)

	e := h.entry(t, id)
	if e.State != journal.StateFailed {
		t.Fatalf("journal state = %q, want failed", e.State)
	}
	if !strings.Contains(e.Detail, "after 3 attempts") {
		t.Errorf("detail does not say the retries were exhausted: %q", e.Detail)
	}
	_, _, closed := h.pr.snapshot()
	if len(closed) != 1 {
		t.Errorf("the stranded proposal was not closed: closed=%v", closed)
	}
}

// Two deploys of different services must not hold open proposals at the same
// time: an unserialized pair opens both from one base, and strict branch
// protection strands whichever merges second.
func TestConcurrentDeploysSerializeTheMergeSpan(t *testing.T) {
	h := newHarness(t, digestA)
	h.repo.seed("api", strings.Replace(manifestYAML(digestA), "name: web", "name: api", 1))
	h.insp.mu.Lock()
	h.insp.running["api"] = digestA
	h.insp.mu.Unlock()

	var depth, worst atomic.Int64
	h.pr.mu.Lock()
	h.pr.onOpen = func(service string, content []byte) {
		if d := depth.Add(1); d > worst.Load() {
			worst.Store(d)
		}
		h.repo.merge(service, content)
	}
	h.pr.mu.Unlock()
	h.pr.onMerge = func() { depth.Add(-1) }

	if _, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin"); err != nil {
		t.Fatalf("Deploy web: %v", err)
	}
	if _, _, err := h.engine.Deploy(t.Context(), "api", digestB, "admin"); err != nil {
		t.Fatalf("Deploy api: %v", err)
	}
	h.engine.Wait()

	if worst.Load() != 1 {
		t.Fatalf("open-to-merge spans interleaved: max concurrent proposals = %d, want 1", worst.Load())
	}
	_, merged, _ := h.pr.snapshot()
	if len(merged) != 2 {
		t.Fatalf("merged = %v, want both proposals merged", merged)
	}
}

// A second click for a target already queued must join the run that carries
// it, not journal a duplicate that later proposes an empty change.
func TestDuplicateClickJoinsThePendingDeploy(t *testing.T) {
	h := newHarness(t, digestA)
	h.applier.gate = make(chan struct{})

	first, firstJoined, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	second, secondJoined, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("second Deploy: %v", err)
	}
	close(h.applier.gate)
	h.waitTerminal(t)

	if first != second {
		t.Fatalf("duplicate click journaled a second run: %d vs %d", first, second)
	}
	if firstJoined {
		t.Error("the click that started the run reported itself as joining one")
	}
	if !secondJoined {
		t.Error("the duplicate click was not told it joined an existing deploy")
	}
	opened, _, _ := h.pr.snapshot()
	if len(opened) != 1 {
		t.Fatalf("duplicate click opened a second proposal: %d", len(opened))
	}
}

// The dedup check, the journal write, and the registration are one critical
// section: with the lock dropped around Begin, two identical clicks racing
// each other both pass the check and both journal a run.
func TestConcurrentIdenticalClicksJournalExactlyOneRun(t *testing.T) {
	h := newHarness(t, digestA)
	h.applier.gate = make(chan struct{})

	const clicks = 8
	var (
		start = make(chan struct{})
		wg    sync.WaitGroup
		mu    sync.Mutex
		ids   []int64
		fresh int
	)
	for range clicks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			id, joined, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
			if err != nil {
				t.Errorf("Deploy: %v", err)
				return
			}
			mu.Lock()
			ids = append(ids, id)
			if !joined {
				fresh++
			}
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()
	close(h.applier.gate)
	h.engine.Wait()

	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("racing clicks were answered with different runs: %v", ids)
		}
	}
	if fresh != 1 {
		t.Errorf("%d clicks believe they started the run, want exactly 1", fresh)
	}
	entries, err := h.jrnl.Recent("web", 50)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("racing clicks journaled %d runs, want 1", len(entries))
	}
	opened, _, _ := h.pr.snapshot()
	if len(opened) != 1 {
		t.Fatalf("racing clicks opened %d proposals, want 1", len(opened))
	}
}

// A click for a different digest while a run is live must neither be refused
// nor steal the live run's dedup entry: it queues as its own run, and later
// clicks for the live digest still join the original.
func TestDifferentDigestClickKeepsTheLiveDedupEntry(t *testing.T) {
	h := newHarness(t, digestA)
	h.applier.gate = make(chan struct{})

	first, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	other, otherJoined, err := h.engine.Deploy(t.Context(), "web", digestC, "admin")
	if err != nil {
		t.Fatalf("Deploy to %s: %v", digestC, err)
	}
	if otherJoined || other == first {
		t.Fatalf("a different digest was joined onto the live run: id=%d joined=%v",
			other, otherJoined)
	}
	rejoin, rejoinJoined, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("rejoin Deploy: %v", err)
	}
	if rejoin != first || !rejoinJoined {
		t.Fatalf("the live run lost its dedup entry: got id=%d joined=%v, want id=%d joined",
			rejoin, rejoinJoined, first)
	}
	close(h.applier.gate)
	h.engine.Wait()
}

// The click-time sync moved into the run so the click is visible before the
// fetch; a failed fetch must fail the row with the repository's own words,
// never the transport error, which can quote a credential-bearing URL.
func TestSyncFailureFailsTheRunWithoutLeakingTheError(t *testing.T) {
	h := newHarness(t, digestA)
	h.repo.mu.Lock()
	h.repo.syncErr = fmt.Errorf(
		"clone https://x-access-token:ghs_synthetic_never_real@github.com/acme/config.git: %w",
		gitops.ErrCredentialUnavailable)
	h.repo.mu.Unlock()

	id, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h.waitTerminal(t)

	e := h.entry(t, id)
	if e.State != journal.StateFailed {
		t.Fatalf("state = %q (%s), want failed", e.State, e.Detail)
	}
	if strings.Contains(e.Detail, "ghs_synthetic_never_real") {
		t.Errorf("the raw sync error reached the journal: %q", e.Detail)
	}
	if !strings.Contains(e.Detail, "could not be fetched") {
		t.Errorf("detail lost the repository's own reason: %q", e.Detail)
	}
	if !strings.Contains(e.Detail, "unsealed") {
		t.Errorf("a credential failure did not name its remedy: %q", e.Detail)
	}
	opened, _, _ := h.pr.snapshot()
	if len(opened) != 0 {
		t.Errorf("a deploy that could not sync opened a proposal: %d", len(opened))
	}
}

// landedWhileQueued arranges for a deploy of web to digestB to reach the front
// of the merge queue after main already pins digestB: a deploy of api holds
// the merge span while web is clicked, and the landing reaches the mirror only
// once web's run is under way. It returns web's journal id after both runs
// finished.
func landedWhileQueued(t *testing.T, h *harness) int64 {
	t.Helper()
	return landedWhileQueuedBehind(t, h, digestB)
}

// landedWhileQueuedBehind is landedWhileQueued with the digest of the api
// deploy named, so a test can fail web's apply of digestB without failing the
// deploy it queued behind.
func landedWhileQueuedBehind(t *testing.T, h *harness, apiDigest string) int64 {
	t.Helper()
	h.repo.seed("api", strings.Replace(manifestYAML(digestA), "name: web", "name: api", 1))
	h.insp.mu.Lock()
	h.insp.running["api"] = digestA
	h.insp.mu.Unlock()

	gate := make(chan struct{})
	var reached sync.Once
	firstOpen := make(chan struct{})
	h.pr.mu.Lock()
	h.pr.onOpen = func(service string, content []byte) {
		reached.Do(func() { close(firstOpen) })
		<-gate
		h.repo.merge(service, content)
	}
	h.pr.mu.Unlock()

	if _, _, err := h.engine.Deploy(t.Context(), "api", apiDigest, "admin"); err != nil {
		t.Fatalf("Deploy api: %v", err)
	}
	<-firstOpen

	// The landing precedes the click, on main only. The click validates against
	// the mirror, which nothing syncs while api sits in its gated proposal, so
	// it is still accepted; the run's own first sync then always reads the
	// landing. Merging after the click raced that sync, and a run that lost
	// saw the old pin at the front of the queue and proposed the change.
	h.repo.merge("web", []byte(manifestYAML(digestB)))
	id, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy web: %v", err)
	}
	close(gate)
	h.engine.Wait()
	return id
}

// A deploy that reaches the front of the queue after an earlier one already
// landed its digest — and the host runs it — must finish as a no-op, not
// propose an empty change.
func TestQueuedDeployWhoseDigestLandedAndRunsIsANoOp(t *testing.T) {
	h := newHarness(t, digestA)
	h.insp.mu.Lock()
	h.insp.running["web"] = digestB
	h.insp.mu.Unlock()

	id := landedWhileQueued(t, h)

	e := h.entry(t, id)
	if e.State != journal.StateHealthy {
		t.Fatalf("state = %q (%s), want healthy no-op", e.State, e.Detail)
	}
	if !strings.Contains(e.Detail, "already") {
		t.Errorf("detail does not say it was a no-op: %q", e.Detail)
	}
	if applied := h.applier.callsFor("web"); len(applied) != 0 {
		t.Errorf("a no-op deploy touched the host: %v", applied)
	}
	opened, _, _ := h.pr.snapshot()
	for _, pr := range opened {
		if pr.Service == "web" {
			t.Errorf("a no-op deploy opened a proposal: %+v", pr)
		}
	}
}

// Manifest equality alone must not produce a healthy receipt: during a revert
// window main still pins the digest that just failed its probe, and a receipt
// here would poison LastHealthyDigest with it. When the host does not run the
// pinned digest, the deploy applies the merged manifest and earns its receipt
// from the probe.
func TestQueuedDeployWhoseDigestLandedButIsNotRunningApplies(t *testing.T) {
	h := newHarness(t, digestA)

	id := landedWhileQueued(t, h)

	e := h.entry(t, id)
	if e.State != journal.StateHealthy {
		t.Fatalf("state = %q (%s), want healthy after applying", e.State, e.Detail)
	}
	if applied := h.applier.callsFor("web"); len(applied) != 1 || applied[0] != digestB {
		t.Fatalf("applied for web = %v, want [%s]: manifest equality must not "+
			"produce a receipt without the host being brought along", applied, digestB)
	}
	opened, _, _ := h.pr.snapshot()
	for _, pr := range opened {
		if pr.Service == "web" {
			t.Errorf("an already-landed deploy opened an empty proposal: %+v", pr)
		}
	}
}

// prsFor is the proposals opened for one service, in order.
func (p *fakePR) prsFor(service string) []prCall {
	opened, _, _ := p.snapshot()
	var out []prCall
	for _, pr := range opened {
		if pr.Service == service {
			out = append(out, pr)
		}
	}
	return out
}

// When main already pins the target, the manifest this run froze at click
// time describes neither main nor the host. A failed probe must go back to
// what the host was running, on main's bytes as they are now.
func TestLandedDeployThatFailsItsProbeRestoresWhatWasRunning(t *testing.T) {
	h := newHarness(t, digestA)
	h.insp.set("web", digestC)
	h.applier.failOn[digestB] = errors.New("web did not become healthy")

	id := landedWhileQueuedBehind(t, h, digestD)

	e := h.entry(t, id)
	if e.State != journal.StateRolledBack {
		t.Fatalf("state = %q (%s), want rolled-back", e.State, e.Detail)
	}
	applied := h.applier.callsFor("web")
	if len(applied) != 2 || applied[0] != digestB || applied[1] != digestC {
		t.Fatalf("applied for web = %v, want [%s %s]: the restore must be the "+
			"running digest, not the click-time pin %s", applied, digestB, digestC, digestA)
	}
	if !strings.Contains(e.Detail, "rolled back to "+digestC) {
		t.Errorf("detail does not name what was restored: %q", e.Detail)
	}

	prs := h.pr.prsFor("web")
	if len(prs) != 1 || !strings.Contains(prs[0].Title, "revert") {
		t.Fatalf("web proposals = %+v, want the one revert", prs)
	}
	if !strings.Contains(prs[0].Content, digestC) || strings.Contains(prs[0].Content, digestA) {
		t.Errorf("the revert does not bring main to the running digest: %q", prs[0].Content)
	}
}

// With main already at the target and no reading of what the host runs, there
// is no manifest that describes the host before this run. Restoring a guess
// would be worse than saying so.
func TestLandedDeployThatFailsItsProbeWithNothingRunningFailsWithoutRollback(t *testing.T) {
	h := newHarness(t, digestA)
	h.insp.stop("web")
	h.applier.failOn[digestB] = errors.New("web did not become healthy")

	id := landedWhileQueuedBehind(t, h, digestD)

	e := h.entry(t, id)
	if e.State != journal.StateFailed {
		t.Fatalf("state = %q (%s), want failed", e.State, e.Detail)
	}
	if applied := h.applier.callsFor("web"); len(applied) != 1 || applied[0] != digestB {
		t.Fatalf("applied for web = %v, want the one failed apply of %s and no restore",
			applied, digestB)
	}
	if prs := h.pr.prsFor("web"); len(prs) != 0 {
		t.Errorf("a run with nothing to restore opened proposals: %+v", prs)
	}
	for _, want := range []string{"did not become healthy", "nothing was rolled back", "Converge"} {
		if !strings.Contains(e.Detail, want) {
			t.Errorf("detail lacks %q: %q", want, e.Detail)
		}
	}
}

// After a rollback whose revert never landed, main pins the digest that failed
// while the host runs the one restored. The next deploy's rollback target is
// what runs, not the known-bad pin.
func TestProbeFailureRestoresTheRunningDigestNotAStalePin(t *testing.T) {
	h := newHarness(t, digestB)
	h.insp.set("web", digestA)
	h.applier.failOn[digestB] = errors.New("the stale pin must never be applied")
	h.applier.failOn[digestC] = errors.New("web did not become healthy")

	id, _, err := h.engine.Deploy(t.Context(), "web", digestC, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h.waitTerminal(t)
	h.engine.Wait()

	e := h.entry(t, id)
	if e.State != journal.StateRolledBack {
		t.Fatalf("state = %q (%s), want rolled-back", e.State, e.Detail)
	}
	applied := h.applier.calls()
	if len(applied) != 2 || applied[0] != digestC || applied[1] != digestA {
		t.Fatalf("applied = %v, want [%s %s]: the restore must be what was running, "+
			"not main's pin %s", applied, digestC, digestA, digestB)
	}
	if e.OldDigest != digestB || e.NewDigest != digestC {
		t.Errorf("journal digests = %s -> %s, want main's pin %s -> %s",
			e.OldDigest, e.NewDigest, digestB, digestC)
	}
	if !strings.Contains(e.Detail, "rolled back to "+digestA) {
		t.Errorf("detail does not name what was restored: %q", e.Detail)
	}

	opened, _, _ := h.pr.snapshot()
	if len(opened) != 2 {
		t.Fatalf("opened %d PRs, want the deploy and the revert", len(opened))
	}
	if !strings.Contains(opened[0].Content, digestC) {
		t.Errorf("the deploy proposal lost its digest: %q", opened[0].Content)
	}
	if !strings.Contains(opened[1].Content, digestA) || strings.Contains(opened[1].Content, digestB) {
		t.Errorf("the revert does not bring main to the running digest: %q", opened[1].Content)
	}
	h.repo.mu.Lock()
	merged := h.repo.main["web"]
	h.repo.mu.Unlock()
	if merged != manifestYAML(digestA) {
		t.Errorf("main after the revert = %q, want it pinned to %s", merged, digestA)
	}
}

// Deploying the digest the host already runs moves main onto it. If that
// apply fails, the unit the host ran before is recorded nowhere and main's old
// pin was not running, so there is nothing honest to restore.
func TestProbeFailureOnTheDigestAlreadyRunningFailsWithoutRollback(t *testing.T) {
	h := newHarness(t, digestB)
	h.insp.set("web", digestA)
	h.applier.failOn[digestA] = errors.New("web did not become healthy")

	id, _, err := h.engine.Deploy(t.Context(), "web", digestA, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h.waitTerminal(t)
	h.engine.Wait()

	e := h.entry(t, id)
	if e.State != journal.StateFailed {
		t.Fatalf("state = %q (%s), want failed", e.State, e.Detail)
	}
	if applied := h.applier.calls(); len(applied) != 1 || applied[0] != digestA {
		t.Fatalf("applied = %v, want the one failed apply of %s and no restore of the "+
			"stale pin %s", applied, digestA, digestB)
	}
	if opened, _, _ := h.pr.snapshot(); len(opened) != 1 {
		t.Errorf("opened %d PRs, want the deploy alone and no revert", len(opened))
	}
	if !strings.Contains(e.Detail, "nothing was rolled back") || !strings.Contains(e.Detail, "Converge") {
		t.Errorf("detail does not say why nothing was restored or what to do: %q", e.Detail)
	}
}

// An unreadable host must not cost an ordinary deploy its rollback: main's pin
// is about to be replaced by this run, and stands in for what was running.
func TestProbeFailureWithNothingRunningRestoresMainsPin(t *testing.T) {
	h := newHarness(t, digestA)
	h.insp.stop("web")
	h.applier.failOn[digestB] = errors.New("web did not become healthy")

	id, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h.waitTerminal(t)
	h.engine.Wait()

	if e := h.entry(t, id); e.State != journal.StateRolledBack {
		t.Fatalf("state = %q (%s), want rolled-back", e.State, e.Detail)
	}
	applied := h.applier.calls()
	if len(applied) != 2 || applied[0] != digestB || applied[1] != digestA {
		t.Fatalf("applied = %v, want [%s %s]", applied, digestB, digestA)
	}
}

func TestPlanRestore(t *testing.T) {
	raw := []byte(manifestYAML(digestA))
	twice := []byte(manifestYAML(digestA) + "# was " + digestA + "\n")

	cases := []struct {
		label      string
		raw        []byte
		pinned     string
		target     string
		running    string
		wantDigest string
		wantRaw    string
	}{
		{"the pin is what runs", raw, digestA, digestB, digestA, digestA, manifestYAML(digestA)},
		{"something else runs", raw, digestA, digestB, digestC, digestC, manifestYAML(digestC)},
		{"nothing readable runs", raw, digestA, digestB, "", digestA, manifestYAML(digestA)},
		{"the target already runs", raw, digestA, digestB, digestB, "", ""},
		{"main pins the target, another digest runs", raw, digestA, digestA, digestC, digestC, manifestYAML(digestC)},
		{"main pins the target, nothing readable runs", raw, digestA, digestA, "", "", ""},
		{"the pin cannot be rewritten", twice, digestA, digestB, digestC, "", ""},
	}
	for _, c := range cases {
		req := runRequest{newDigest: c.target, noRestore: "stale", restoreDigest: "stale"}
		req.planRestore(c.raw, c.pinned, c.running)

		if req.restoreDigest != c.wantDigest || string(req.restoreRaw) != c.wantRaw {
			t.Errorf("%s: restore = %s %q, want %s %q",
				c.label, req.restoreDigest, req.restoreRaw, c.wantDigest, c.wantRaw)
		}
		if (req.noRestore == "") != (c.wantDigest != "") {
			t.Errorf("%s: noRestore = %q with restore digest %q",
				c.label, req.noRestore, req.restoreDigest)
		}
	}
}

// ---- converge --------------------------------------------------------------

// manifestYAMLWithEnv is a manifest whose only difference from
// manifestYAML(digest) is an env block — the shape change converge exists for.
func manifestYAMLWithEnv(digest string) string {
	return manifestYAML(digest) + "env:\n  BUDGET_MONTHLY_USD: \"25\"\n"
}

func TestConvergeAppliesTheMergedManifestWithoutAPullRequest(t *testing.T) {
	h := newHarness(t, digestA)
	h.repo.merge("web", []byte(manifestYAMLWithEnv(digestA)))

	id, joined, err := h.engine.Converge(t.Context(), "web", "admin")
	if err != nil {
		t.Fatalf("Converge: %v", err)
	}
	if joined {
		t.Error("the first converge click reported itself as joining a run")
	}
	h.waitTerminal(t)

	want := []string{
		StateDetected, StateDetected, StateReconciling, StateReconciling,
		StateProbing, StateHealthy,
	}
	if got := h.states(); len(got) != len(want) {
		t.Fatalf("states = %v, want %v", got, want)
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("state %d = %q, want %q (full: %v)", i, got[i], want[i], got)
			}
		}
	}

	opened, _, _ := h.pr.snapshot()
	if len(opened) != 0 {
		t.Errorf("converge opened a pull request: %+v", opened)
	}
	if applied := h.applier.calls(); len(applied) != 1 || applied[0] != digestA {
		t.Fatalf("applied = %v, want the pinned digest once", applied)
	}
	if envs := h.applier.envs(); len(envs) != 1 || envs[0]["BUDGET_MONTHLY_USD"] != "25" {
		t.Errorf("the applied manifest lost the merged env change: %v", envs)
	}

	e := h.entry(t, id)
	if e.Action != journal.ActionConverge {
		t.Errorf("action = %q, want converge", e.Action)
	}
	if e.State != journal.StateHealthy {
		t.Errorf("journal state = %q (%s), want healthy", e.State, e.Detail)
	}
	if e.OldDigest != digestA || e.NewDigest != digestA {
		t.Errorf("journal digests = %s -> %s, want the unchanged pin", e.OldDigest, e.NewDigest)
	}
	if e.Actor != "admin" {
		t.Errorf("actor = %q", e.Actor)
	}
}

// A converge clicked while a deploy's proposal is still open journals the
// click-time pin, but by its turn the pin has moved. It must apply — and its
// receipt must record — the pin main holds at the front of the queue.
func TestConvergeAppliesTheManifestAtTheFrontOfTheQueue(t *testing.T) {
	h := newHarness(t, digestA)

	gate := make(chan struct{})
	var reached sync.Once
	firstOpen := make(chan struct{})
	h.pr.mu.Lock()
	h.pr.onOpen = func(service string, content []byte) {
		reached.Do(func() { close(firstOpen) })
		<-gate
		h.repo.merge(service, content)
	}
	h.pr.mu.Unlock()

	if _, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin"); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	<-firstOpen

	id, _, err := h.engine.Converge(t.Context(), "web", "admin")
	if err != nil {
		t.Fatalf("Converge: %v", err)
	}
	close(gate)
	h.engine.Wait()

	if applied := h.applier.calls(); len(applied) != 2 || applied[1] != digestB {
		t.Fatalf("applied = %v, want the converge to apply the moved pin %s",
			applied, digestB)
	}
	e := h.entry(t, id)
	if e.State != journal.StateHealthy {
		t.Fatalf("converge state = %q (%s), want healthy", e.State, e.Detail)
	}
	if e.OldDigest != digestB || e.NewDigest != digestB {
		t.Errorf("receipt digests = %s -> %s, want the applied pin %s twice: "+
			"a stale receipt feeds the healthy-digest queries the wrong pin",
			e.OldDigest, e.NewDigest, digestB)
	}
}

// The click-time sync happens before the queue wait, so main can move between
// it and the converge's turn. The converge must sync again at the front of
// the queue, or it applies whatever the mirror last happened to hold.
func TestConvergeSyncsTheMirrorAtTheFrontOfTheQueue(t *testing.T) {
	h := newHarness(t, digestA)
	h.repo.setOnSync(func(syncs int) {
		if syncs == 1 {
			h.repo.merge("web", []byte(manifestYAMLWithEnv(digestA)))
		}
	})

	if _, _, err := h.engine.Converge(t.Context(), "web", "admin"); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	h.waitTerminal(t)

	envs := h.applier.envs()
	if len(envs) != 1 || envs[0]["BUDGET_MONTHLY_USD"] != "25" {
		t.Fatalf("applied env = %v: the converge applied the stale mirror "+
			"instead of syncing at the front of the queue", envs)
	}
}

// A sync failure at the front of the queue must fail the run in the
// repository's own words: the transport error can quote a credential-bearing
// remote URL, and the journal detail reaches every client.
func TestConvergeFrontOfQueueSyncFailureDoesNotLeak(t *testing.T) {
	h := newHarness(t, digestA)
	transport := "clone https://x-access-token:ghs_synthetic_never_real@github.com/acme/config.git: auth failed"
	h.repo.setOnSync(func(syncs int) {
		if syncs == 1 {
			h.repo.mu.Lock()
			h.repo.syncErr = errors.New(transport)
			h.repo.mu.Unlock()
		}
	})

	id, _, err := h.engine.Converge(t.Context(), "web", "admin")
	if err != nil {
		t.Fatalf("Converge: %v", err)
	}
	h.waitTerminal(t)

	e := h.entry(t, id)
	if e.State != journal.StateFailed {
		t.Fatalf("state = %q (%s), want failed", e.State, e.Detail)
	}
	if strings.Contains(e.Detail, "ghs_synthetic_never_real") {
		t.Fatalf("the transport error reached the journal: %q", e.Detail)
	}
	if !strings.Contains(e.Detail, "could not be fetched") {
		t.Errorf("detail lost the repository's own reason: %q", e.Detail)
	}
	if applied := h.applier.calls(); len(applied) != 0 {
		t.Errorf("a converge that could not sync still applied: %v", applied)
	}
}

func TestConvergeProbeFailureFailsWithoutRollback(t *testing.T) {
	h := newHarness(t, digestA)
	h.applier.failOn[digestA] = errors.New("probe: connection refused")

	id, _, err := h.engine.Converge(t.Context(), "web", "admin")
	if err != nil {
		t.Fatalf("Converge: %v", err)
	}
	h.waitTerminal(t)

	e := h.entry(t, id)
	if e.State != journal.StateFailed {
		t.Fatalf("state = %q (%s), want failed", e.State, e.Detail)
	}
	if !strings.Contains(e.Detail, "no previous unit") {
		t.Errorf("detail does not warn that nothing can be restored: %q", e.Detail)
	}
	if applied := h.applier.calls(); len(applied) != 1 {
		t.Errorf("a failed converge applied again: %v", applied)
	}
	opened, _, _ := h.pr.snapshot()
	if len(opened) != 0 {
		t.Errorf("a failed converge opened a pull request: %+v", opened)
	}
	if _, err := h.jrnl.LastHealthyDigest("web"); !errors.Is(err, journal.ErrNoHealthyDeploy) {
		t.Errorf("a failed converge minted a healthy digest: %v", err)
	}
}

func TestDuplicateConvergeClickJoinsThePendingConverge(t *testing.T) {
	h := newHarness(t, digestA)
	h.applier.gate = make(chan struct{})

	first, firstJoined, err := h.engine.Converge(t.Context(), "web", "admin")
	if err != nil {
		t.Fatalf("Converge: %v", err)
	}
	second, secondJoined, err := h.engine.Converge(t.Context(), "web", "admin")
	if err != nil {
		t.Fatalf("second Converge: %v", err)
	}
	close(h.applier.gate)
	h.engine.Wait()

	if first != second {
		t.Fatalf("duplicate converge journaled a second run: %d vs %d", first, second)
	}
	if firstJoined || !secondJoined {
		t.Errorf("join flags = %v, %v; want the second click to join the first",
			firstJoined, secondJoined)
	}
	entries, err := h.jrnl.Recent("web", 50)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("duplicate converge journaled %d runs, want 1", len(entries))
	}
}

// A deploy whose proposal has merged still holds the pending entry for its
// digest, which by then equals the pin. A converge clicked in that window is
// asking for a fresher apply than that run will perform, so it must start its
// own run rather than join the deploy's.
func TestConvergeDoesNotJoinAPendingDeployAtTheSameDigest(t *testing.T) {
	h := newHarness(t, digestA)
	gate := make(chan struct{})
	h.applier.gate = gate

	first, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(h.applier.calls()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the deploy never reached Apply")
		}
		time.Sleep(time.Millisecond)
	}

	converge, joined, err := h.engine.Converge(t.Context(), "web", "admin")
	if err != nil {
		t.Fatalf("Converge: %v", err)
	}
	if joined || converge == first {
		t.Fatalf("converge joined the pending deploy: id=%d joined=%v", converge, joined)
	}

	close(gate)
	h.applier.mu.Lock()
	h.applier.gate = nil
	h.applier.mu.Unlock()
	h.engine.Wait()

	if e := h.entry(t, converge); e.State != journal.StateHealthy {
		t.Errorf("converge state = %q (%s), want healthy", e.State, e.Detail)
	}
}

func TestRevertKeepsAnInterveningManifestEdit(t *testing.T) {
	h := newHarness(t, digestA)
	current := []byte(manifestYAML(digestB) + "# edited while the health check was running\n")
	h.repo.merge("web", current)
	h.pr.checkBase = func(service string, expected []byte) error {
		_, raw, err := h.repo.Manifest(service)
		if err != nil {
			return err
		}
		if string(raw) != string(expected) {
			return errors.New("manifest changed")
		}
		return nil
	}
	req := runRequest{
		service:       "web",
		oldDigest:     digestA,
		newDigest:     digestB,
		restoreRaw:    []byte(manifestYAML(digestA)),
		restoreDigest: digestA,
		newContent:    []byte(manifestYAML(digestB)),
	}
	if err := h.engine.revertOnce(t.Context(), &req); err == nil {
		t.Fatal("revert ignored the intervening manifest edit")
	}
	opened, _, _ := h.pr.snapshot()
	if len(opened) != 0 {
		t.Fatalf("opened %d PRs, want none", len(opened))
	}
}

// Once the proposal has merged, main pins a digest the host does not run.
// Losing the merge SHA is a gap in the record; abandoning the run over it
// would leave that disagreement with neither an apply nor a revert.
func TestUnrecordedMergeStillAppliesTheMergedManifest(t *testing.T) {
	h := newHarness(t, digestA)
	withFaults(h, map[string]int{"SetMergeSHA": 1})

	id, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h.waitTerminal(t)

	if applied := h.applier.calls(); len(applied) != 1 || applied[0] != digestB {
		t.Fatalf("applied = %v, want the merged %s applied despite the journal error",
			applied, digestB)
	}
	e := h.entry(t, id)
	if e.State != journal.StateHealthy {
		t.Fatalf("journal state = %q (%s), want healthy", e.State, e.Detail)
	}
	if e.MergeSHA != "" {
		t.Errorf("merge sha = %q, but the write that records it was made to fail", e.MergeSHA)
	}
}

// A proposal the journal never learned about is one nothing would ever close:
// the run fails, so the pull request it just opened must go with it.
func TestUnrecordedPullRequestIsClosedBeforeTheRunFails(t *testing.T) {
	h := newHarness(t, digestA)
	withFaults(h, map[string]int{"SetPR": 1})

	id, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h.waitTerminal(t)

	e := h.entry(t, id)
	if e.State != journal.StateFailed {
		t.Fatalf("journal state = %q (%s), want failed", e.State, e.Detail)
	}
	if !strings.Contains(e.Detail, "could not record the pull request") {
		t.Errorf("detail lost the reason: %q", e.Detail)
	}
	opened, merged, closed := h.pr.snapshot()
	if len(opened) != 1 || len(closed) != 1 || closed[0] != 1 {
		t.Fatalf("opened %d, closed %v; want the one opened proposal closed", len(opened), closed)
	}
	if len(merged) != 0 {
		t.Errorf("an unrecorded proposal was merged: %v", merged)
	}
	if applied := h.applier.calls(); len(applied) != 0 {
		t.Errorf("host was touched: %v", applied)
	}
}

// An unwritten receipt leaves the row unfinished and the service reading as
// mid-deploy until the next start, so one failed write must not be the end.
func TestReceiptWriteIsRetriedAfterATransientFailure(t *testing.T) {
	h := newHarness(t, digestA)
	store := withFaults(h, map[string]int{"Finish": 1})

	id, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h.waitTerminal(t)

	e := h.entry(t, id)
	if e.State != journal.StateHealthy || e.FinishedAt.IsZero() {
		t.Fatalf("entry = %q, finished %v; want a written healthy receipt", e.State, e.FinishedAt)
	}
	if got := store.attempts("Finish"); got != 2 {
		t.Errorf("Finish attempts = %d, want the failure and one retry", got)
	}
}

func TestReceiptWriteRetriesAreBounded(t *testing.T) {
	h := newHarness(t, digestA)
	store := withFaults(h, map[string]int{"Finish": finishAttempts + 5})

	id, _, err := h.engine.Deploy(t.Context(), "web", digestB, "admin")
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h.waitTerminal(t)

	if got := store.attempts("Finish"); got != finishAttempts {
		t.Errorf("Finish attempts = %d, want exactly %d", got, finishAttempts)
	}
	if got := h.states(); got[len(got)-1] != StateHealthy {
		t.Errorf("final event = %v, want the outcome still published", got)
	}
	if e := h.entry(t, id); !e.FinishedAt.IsZero() {
		t.Errorf("entry finished at %v although every receipt write failed", e.FinishedAt)
	}
}

// A sealed receipt will not change on a second try, so it is not retried.
func TestReceiptWriteDoesNotRetryASealedRow(t *testing.T) {
	h := newHarness(t, digestA)
	store := withFaults(h, nil)
	id, err := h.jrnl.Begin(journal.Entry{Service: "web", Action: journal.ActionDeploy, State: StateDetected})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := h.jrnl.Finish(id, journal.StateFailed, "sealed first"); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	h.engine.finish(runRequest{id: id, service: "web"}, StateHealthy, "late")

	if got := store.attempts("Finish"); got != 1 {
		t.Errorf("Finish attempts = %d, want 1 for an already-finished row", got)
	}
	if e := h.entry(t, id); e.State != journal.StateFailed || e.Detail != "sealed first" {
		t.Errorf("receipt was rewritten: %+v", e)
	}
}
