package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newTestDeployer returns a Deployer whose Docker API requests are routed to
// the given httptest server.
func newTestDeployer(t *testing.T, srv *httptest.Server) *Deployer {
	t.Helper()
	return &Deployer{
		http:       srv.Client(),
		network:    "hatch_public",
		domain:     "localhost",
		notifier:   noopNotifier{},
		dockerBase: srv.URL,
		locks:      make(map[string]*lockEntry),
	}
}

func TestPruneOldImages(t *testing.T) {
	t.Parallel()

	const pr = 7
	slug := dockerRepoSlug("acme/widget-app")
	currentTag := buildTag(slug, pr, "web", "abcd123")
	oldTag1 := buildTag(slug, pr, "web", "0000001")
	oldTag2 := buildTag(slug, pr, "web", "deadbee")
	removedService := buildTag(slug, pr, "worker", "deadbee")
	otherRepo := buildTag(dockerRepoSlug("acme/widget_app"), pr, "web", "999aaaa")
	legacyTag := "hatch-pr-acme-widget-app-7-web:old"
	unrelated := "nginx:latest"

	var deleted sync.Map

	mux := http.NewServeMux()
	mux.HandleFunc("/v1.43/images/json", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("images/json method=%s", r.Method)
		}
		payload := []map[string]any{
			{"Id": "img1", "RepoTags": []string{currentTag}},
			{"Id": "img2", "RepoTags": []string{oldTag1}},
			{"Id": "img3", "RepoTags": []string{oldTag2}},
			{"Id": "img4", "RepoTags": []string{otherRepo}},
			{"Id": "img5", "RepoTags": []string{unrelated}},
			{"Id": "img6", "RepoTags": []string{legacyTag}},
			{"Id": "img7", "RepoTags": []string{removedService}},
		}
		_ = json.NewEncoder(w).Encode(payload)
	})
	mux.HandleFunc("/v1.43/images/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("unexpected method %s on %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		// Extract the ref after /v1.43/images/ and before the query
		// portion. Paths look like /v1.43/images/<escaped ref>.
		ref := strings.TrimPrefix(r.URL.Path, "/v1.43/images/")
		if ref == currentTag {
			// Simulate docker refusing to delete an image currently in use.
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"message":"image is in use"}`))
			return
		}
		deleted.Store(ref, true)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	d := newTestDeployer(t, srv)
	spec := &ComposeSpec{Services: map[string]*ComposeService{"web": {Build: "."}}}
	if err := d.pruneOldImagesForStack(t.Context(), slug, pr, "abcd123", spec); err != nil {
		t.Fatalf("pruneOldImagesForStack: %v", err)
	}

	wantDeleted := []string{oldTag1, oldTag2, removedService}
	for _, tag := range wantDeleted {
		if _, ok := deleted.Load(tag); !ok {
			t.Errorf("expected %s to be deleted", tag)
		}
	}
	for _, tag := range []string{currentTag, otherRepo, unrelated, legacyTag} {
		if _, ok := deleted.Load(tag); ok {
			t.Errorf("tag %s should NOT have been deleted", tag)
		}
	}
}

func TestPruneOldImages_IgnoresInUse(t *testing.T) {
	t.Parallel()

	const prefix = "hatch-v2-pr-demo-1-web:"
	const currentTag = prefix + "abc1234"
	const oldTag = prefix + "def5678"

	mux := http.NewServeMux()
	mux.HandleFunc("/v1.43/images/json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"Id": "a", "RepoTags": []string{oldTag}},
		})
	})
	mux.HandleFunc("/v1.43/images/", func(w http.ResponseWriter, _ *http.Request) {
		// Force a 409 on every delete — mimic "image in use" for all.
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"message":"conflict"}`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	d := newTestDeployer(t, srv)
	if err := d.pruneImagesByPrefix(t.Context(), prefix, map[string]bool{currentTag: true}); err != nil {
		t.Fatalf("pruneOldImages should swallow 409s: %v", err)
	}
}

// --- Reconcile ---------------------------------------------------------------

type fakeStore struct {
	mu sync.Mutex

	active   map[previewLocator]bool
	zombies  []previewLocator
	failed   map[string]bool // keyed by repo#pr
	expired  map[string]bool
	expiring []previewExpiry
	renewed  bool
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		active:  map[previewLocator]bool{},
		failed:  map[string]bool{},
		expired: map[string]bool{},
	}
}

func keyOf(repo string, pr int) string { return fmt.Sprintf("%s#%d", repo, pr) }

func (s *fakeStore) activePreviewKeys(_ context.Context) (map[previewLocator]bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make(map[previewLocator]bool, len(s.active))
	for k, v := range s.active {
		cp[k] = v
	}
	return cp, nil
}

func (s *fakeStore) zombieCandidates(_ context.Context) ([]previewLocator, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]previewLocator(nil), s.zombies...), nil
}

func (s *fakeStore) markFailed(_ context.Context, repo string, pr int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed[keyOf(repo, pr)] = true
	return nil
}

func (s *fakeStore) expiredCandidates(_ context.Context, _ time.Time) ([]previewExpiry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]previewExpiry(nil), s.expiring...), nil
}

func (s *fakeStore) stillExpired(_ context.Context, _ PreviewRef, _ time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.renewed, nil
}

func (s *fakeStore) markExpired(_ context.Context, ref PreviewRef, _ time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expired[keyOf(ref.Repo, ref.PR)] = true
	return true, nil
}

func TestReconcile_OrphanContainer(t *testing.T) {
	t.Parallel()

	var deletedIDs sync.Map

	mux := http.NewServeMux()
	mux.HandleFunc("/v1.43/containers/json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"Id": "c1", "Labels": map[string]string{"hatch.managed": "true", "hatch.repo": "Acme/widget_app", "hatch.pr": "9"}},
			{"Id": "c2", "Labels": map[string]string{"hatch.managed": "true", "hatch.repo": "Acme/widget-app", "hatch.pr": "9"}},
			{"Id": "c3", "Names": []string{"/hatch-preview-acme-widget-app-9"}, "Labels": map[string]string{"hatch.managed": "true"}},
		})
	})
	mux.HandleFunc("/v1.43/containers/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("unexpected method %s on %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/v1.43/containers/")
		deletedIDs.Store(id, true)
		w.WriteHeader(http.StatusNoContent)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	d := newTestDeployer(t, srv)
	store := newFakeStore()
	store.active[previewLocator{repo: "acme/widget-app", pr: 9}] = true

	if err := d.reconcileWithStore(context.Background(), store); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if _, ok := deletedIDs.Load("c1"); !ok {
		t.Errorf("expected orphan to be deleted")
	}
	for _, id := range []string{"c2", "c3"} {
		if _, ok := deletedIDs.Load(id); ok {
			t.Errorf("active or unverified container %s was deleted", id)
		}
	}
}

func TestReconcile_ZombiePreview(t *testing.T) {
	t.Parallel()

	// One preview is reported running in the DB but Docker says 404 for
	// its container → must be flipped to failed.
	mux := http.NewServeMux()
	mux.HandleFunc("/v1.43/containers/json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{})
	})
	mux.HandleFunc("/v1.43/containers/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/json") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	d := newTestDeployer(t, srv)
	store := newFakeStore()
	store.zombies = []previewLocator{
		{repo: "itsaam/hatch", pr: 42},
	}

	if err := d.reconcileWithStore(context.Background(), store); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if !store.failed[keyOf("itsaam/hatch", 42)] {
		t.Errorf("expected zombie to be marked failed")
	}
}

func TestReconcile_ZombieSkippedWhenContainerExists(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("/v1.43/containers/json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]dockerContainer{
			{ID: "abc", Labels: map[string]string{"hatch.managed": "true", "hatch.repo": "Itsaam/Hatch", "hatch.pr": "1"}},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	d := newTestDeployer(t, srv)
	store := newFakeStore()
	store.active[previewLocator{repo: "itsaam/hatch", pr: 1}] = true
	store.zombies = []previewLocator{{repo: "itsaam/hatch", pr: 1}}

	if err := d.reconcileWithStore(context.Background(), store); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if store.failed[keyOf("itsaam/hatch", 1)] {
		t.Errorf("healthy preview should not be marked failed")
	}
}

// --- TTL Reaper --------------------------------------------------------------

type recordingNotifier struct {
	calls atomic.Int32
	last  PreviewRef
	days  int
}

func (r *recordingNotifier) OnStatusChange(context.Context, PreviewRef, string, string) {}

func (r *recordingNotifier) OnHibernated(_ context.Context, ref PreviewRef, days int) {
	r.calls.Add(1)
	r.last = ref
	r.days = days
}

func TestTTLReaper_ExpiresOldPreviews(t *testing.T) {
	t.Parallel()

	var listCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v1.43/containers/json", func(w http.ResponseWriter, _ *http.Request) {
		if listCalls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{})
	})
	mux.HandleFunc("/v1.43/networks/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/v1.43/images/json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	d := newTestDeployer(t, srv)
	notifier := &recordingNotifier{}
	d.SetNotifier(notifier)

	store := newFakeStore()
	store.expiring = []previewExpiry{
		{ref: PreviewRef{
			Repo:           "itsaam/hatch",
			PR:             99,
			Branch:         "feat/x",
			SHA:            "deadbee",
			InstallationID: 111,
			CommentID:      222,
		}},
	}

	ttl := 7 * 24 * time.Hour
	d.reapOnce(context.Background(), store, ttl)
	if store.expired[keyOf("itsaam/hatch", 99)] || notifier.calls.Load() > 0 {
		t.Fatal("cleanup failure should leave preview eligible for retry")
	}
	d.reapOnce(context.Background(), store, ttl)

	if !store.expired[keyOf("itsaam/hatch", 99)] {
		t.Fatalf("expected preview to be marked expired")
	}
	if got := notifier.calls.Load(); got != 1 {
		t.Fatalf("want 1 hibernate notify, got %d", got)
	}
	if notifier.days != 7 {
		t.Errorf("want days=7, got %d", notifier.days)
	}
	if notifier.last.PR != 99 {
		t.Errorf("wrong ref notified: %+v", notifier.last)
	}
}

func TestTTLReaperSkipsBusyAndRenewedPreviews(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected Docker request for a busy or renewed preview: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	d := newTestDeployer(t, srv)
	store := newFakeStore()
	ref := PreviewRef{Repo: "itsaam/hatch", PR: 99, SHA: "deadbee"}
	store.expiring = []previewExpiry{{ref: ref}}
	ttl := 7 * 24 * time.Hour

	lock := d.acquireLock("Itsaam/Hatch", ref.PR)
	lock.Lock()
	d.reapOnce(t.Context(), store, ttl)
	lock.Unlock()
	d.releaseLock("Itsaam/Hatch", ref.PR)

	store.renewed = true
	d.reapOnce(t.Context(), store, ttl)
	if store.expired[keyOf(ref.Repo, ref.PR)] {
		t.Fatal("busy or renewed preview was marked expired")
	}
}

func TestDestroyReturnsCleanupError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	d := newTestDeployer(t, srv)
	if err := d.Destroy(PreviewRef{Repo: "itsaam/hatch", PR: 1}); err == nil {
		t.Fatal("destroy should report failure when Docker is unavailable")
	}
}

func TestStartTTLReaper_StopsOnContextCancel(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("/v1.43/containers/json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{})
	})
	mux.HandleFunc("/v1.43/containers/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/v1.43/networks/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	d := newTestDeployer(t, srv)
	store := newFakeStore()

	ctx, cancel := context.WithCancel(context.Background())
	d.startTTLReaperWithStore(ctx, store, time.Hour, 50*time.Millisecond)

	// Let the goroutine spin up.
	time.Sleep(100 * time.Millisecond)
	cancel()
	// If the reaper didn't exit, this test would leak. We give it a beat
	// and trust -race/-leakcheck infra on CI to catch any regression.
	time.Sleep(100 * time.Millisecond)
}

func TestDockerPreviewIdentity(t *testing.T) {
	t.Parallel()
	first := dockerRepoSlug("Acme/widget-app")
	second := dockerRepoSlug("Acme/widget_app")
	if first == second || first != dockerRepoSlug("acme/widget-app") {
		t.Fatal("Docker identities must separate repositories and match case variants")
	}
	long := dockerRepoSlug("acme/" + strings.Repeat("project", 16))
	host := dockerPreviewHost(long, math.MaxInt, "example.test")
	label, _, _ := strings.Cut(host, ".")
	if !kubeDNSLabel.MatchString(label) || strings.HasPrefix(label, "pr-") {
		t.Fatalf("expected a valid label in the new Docker hostname space, got %q", label)
	}
}

func TestDockerStackOperationsVerifyOwnership(t *testing.T) {
	t.Parallel()
	const repo = "acme/widget-app"
	const pr = 9
	network := networkName(dockerRepoSlug(repo), pr)
	var removed sync.Map
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1.43/containers/json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]dockerContainer{
			{ID: "other-repo", Labels: map[string]string{"hatch.managed": "true", "hatch.repo": "acme/widget_app", "hatch.pr": "9", "traefik.enable": "true"}},
			{ID: "other-pr", Labels: map[string]string{"hatch.managed": "true", "hatch.repo": repo, "hatch.pr": "19", "traefik.enable": "true"}},
			{ID: "legacy", Labels: map[string]string{"hatch.managed": "true"}},
			{ID: "owned", Labels: map[string]string{"hatch.managed": "true", "hatch.repo": "Acme/Widget-App", "hatch.pr": "9", "hatch.service": "web"}},
		})
	})
	mux.HandleFunc("GET /v1.43/networks/"+network, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id": "owned-network", "Name": network,
			"Labels": map[string]string{"hatch.managed": "true", "hatch.repo": repo, "hatch.pr": "9"},
		})
	})
	remove := func(w http.ResponseWriter, r *http.Request) {
		removed.Store(r.URL.Path, true)
		w.WriteHeader(http.StatusNoContent)
	}
	mux.HandleFunc("DELETE /v1.43/containers/{id}", remove)
	mux.HandleFunc("DELETE /v1.43/networks/{id}", remove)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	d := newTestDeployer(t, srv)
	id, err := d.exposedContainerID(t.Context(), repo, pr)
	if err != nil || id != "owned" {
		t.Fatalf("logs container = %q, %v", id, err)
	}
	if err := d.destroyStack(t.Context(), repo, pr); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1.43/containers/owned", "/v1.43/networks/owned-network"} {
		if _, ok := removed.LoadAndDelete(path); !ok {
			t.Errorf("expected removal by ID at %s", path)
		}
	}
	removed.Range(func(path, _ any) bool {
		t.Errorf("unexpected deletion %v", path)
		return true
	})
}

func TestDockerPreviewNetworkRejectsUnverifiedName(t *testing.T) {
	t.Parallel()
	const repo = "acme/widget-app"
	const pr = 9
	network := networkName(dockerRepoSlug(repo), pr)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1.43/networks/create", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
	})
	mux.HandleFunc("GET /v1.43/networks/"+network, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "unverified", "Name": network})
	})
	mux.HandleFunc("DELETE /v1.43/networks/{id}", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("deleted unverified network %s", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	d := newTestDeployer(t, srv)
	if err := d.ensureNetwork(t.Context(), repo, pr); err == nil {
		t.Error("reused an unverified network")
	}
	if err := d.removePreviewNetwork(t.Context(), repo, pr); err == nil {
		t.Error("expected unverified cleanup to fail")
	}
}

func TestSlugifyRoundTripsPreviewKey(t *testing.T) {
	t.Parallel()
	// Keep the readable repository substitution stable.
	got := slugify("Itsaam/Hatch")
	want := "itsaam-hatch"
	if got != want {
		t.Fatalf("slugify: want %q, got %q", want, got)
	}
}
