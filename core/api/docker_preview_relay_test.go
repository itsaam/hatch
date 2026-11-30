package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

func TestDockerPreviewOnlyRelayJoinsRoutingNetwork(t *testing.T) {
	ref := PreviewRef{Repo: "acme/app", PR: 7}
	slug := dockerRepoSlug(ref.Repo)
	private := networkName(slug, ref.PR)
	const public = "hatch_public"
	const alias = "hatch-upstream-exampleabc"
	image := "sha256:" + strings.Repeat("a", 64)
	relImage := "sha256:" + strings.Repeat("b", 64)
	var mu sync.Mutex
	created := make(map[string]composeCreateBody)
	var connections []string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1.43/containers/create", func(w http.ResponseWriter, r *http.Request) {
		var body composeCreateBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		name := r.URL.Query().Get("name")
		mu.Lock()
		created[name] = body
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"Id":%q}`, name)
	})
	mux.HandleFunc("POST /v1.43/networks/"+public+"/connect", func(w http.ResponseWriter, r *http.Request) {
		var payload struct{ Container string }
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		mu.Lock()
		connections = append(connections, payload.Container)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /v1.43/containers/{container}/start", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /v1.43/containers/{container}/json", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"State":{"Status":"running","Health":{"Status":"healthy"}}}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	d := newTestDeployer(t, srv)
	d.relayImage = relImage
	appImage := &dockerImageInfo{ID: image}
	appImage.Config.Volumes = map[string]struct{}{"/var/lib/demo": {}}
	if err := d.runComposeService(t.Context(), ref, &ComposeService{Env: map[string]string{"PREVIEW": "demo"}}, slug, "web", appImage, alias); err != nil {
		t.Fatal(err)
	}
	if err := d.runComposeRelay(t.Context(), ref, slug, "preview.example.test", alias, "3000"); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	app := created[composeContainerName(slug, ref.PR, "web")]
	relayName := fmt.Sprintf("hatch-v2-relay-%s-%d", slug, ref.PR)
	relay := created[relayName]
	if app.Image != image || app.Labels["traefik.enable"] != "false" || app.Labels["hatch.exposed"] != "true" ||
		app.HostConfig.NetworkMode != private || len(app.Networking.EndpointsConfig) != 1 {
		t.Fatalf("application was not confined to its preview network: %+v", app)
	}
	if app.HostConfig.PidsLimit != 256 || app.HostConfig.MemorySwap != app.HostConfig.Memory ||
		app.HostConfig.StorageOpt["size"] != "1G" || app.HostConfig.Tmpfs["/var/lib/demo"] != "rw,nosuid,nodev,size=256m" ||
		app.HostConfig.LogConfig.Type != "local" || app.HostConfig.LogConfig.Config["max-file"] != "3" {
		t.Fatalf("missing hard Docker preview limits: %+v", app.HostConfig)
	}
	if relay.Image != relImage || relay.Labels["traefik.enable"] != "true" || relay.HostConfig.NetworkMode != private ||
		relay.User == "" || !relay.HostConfig.ReadonlyRootfs || len(relay.Env) != 0 ||
		relay.HostConfig.Sysctls["net.ipv4.ip_forward"] != "0" || relay.Healthcheck == nil {
		t.Fatalf("unexpected relay isolation: %+v", relay)
	}
	if len(connections) != 1 || connections[0] != relayName {
		t.Fatalf("routing network connections = %v, only the relay should attach", connections)
	}
}

func TestFailedDockerPreviewStopsAppAndPreservesLogTarget(t *testing.T) {
	ref := PreviewRef{Repo: "acme/app", PR: 7}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1.43/containers/json", func(w http.ResponseWriter, _ *http.Request) {
		labels := dockerStackLabels(ref, dockerRepoSlug(ref.Repo))
		labels["hatch.exposed"] = "true"
		relayLabels := dockerStackLabels(ref, dockerRepoSlug(ref.Repo))
		relayLabels["hatch.relay"] = "true"
		_ = json.NewEncoder(w).Encode([]dockerContainer{{ID: "web", Labels: labels}, {ID: "relay", Labels: relayLabels}})
	})
	var mu sync.Mutex
	var changes []string
	mutation := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		changes = append(changes, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}
	mux.HandleFunc("DELETE /v1.43/containers/{container}", mutation)
	mux.HandleFunc("POST /v1.43/containers/{container}/stop", mutation)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	d := newTestDeployer(t, srv)
	if err := d.stopFailedStack(t.Context(), ref.Repo, ref.PR); err != nil {
		t.Fatal(err)
	}
	id, err := d.exposedContainerID(t.Context(), ref.Repo, ref.PR)
	if err != nil || id != "web" {
		t.Fatalf("log target = %q, %v, want the stopped app", id, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(changes) != 2 || changes[0] != "DELETE /v1.43/containers/relay?force=1&v=1" ||
		changes[1] != "POST /v1.43/containers/web/stop?t=0" {
		t.Fatalf("unexpected cleanup actions: %v", changes)
	}
}

func TestDockerPreviewRelayKeepsPublicRequestMetadata(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s %s %s %s", r.Host, r.URL.RequestURI(), r.Header.Get("X-Forwarded-Proto"), r.Header.Get("X-Forwarded-Host"))
	}))
	defer app.Close()
	target, err := url.Parse(app.URL)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://preview.example.test/dashboard?tab=overview", nil)
	rec := httptest.NewRecorder()
	dockerPreviewRelay(target).ServeHTTP(rec, req)
	body, err := io.ReadAll(rec.Result().Body)
	if err != nil || rec.Code != http.StatusOK || string(body) != "preview.example.test /dashboard?tab=overview https preview.example.test" {
		t.Fatalf("unexpected relayed response %d %q, %v", rec.Code, body, err)
	}
}

func TestDockerPreviewRejectsImageRoutingLabels(t *testing.T) {
	var image dockerImageInfo
	image.Config.Labels = map[string]string{"org.opencontainers.image.title": "demo"}
	if err := validatePreviewImageLabels(&image); err != nil {
		t.Fatal(err)
	}
	image.Config.Labels["Traefik.Enable"] = "true"
	if err := validatePreviewImageLabels(&image); err == nil {
		t.Fatal("an image may not provide Traefik routing labels")
	}
}
