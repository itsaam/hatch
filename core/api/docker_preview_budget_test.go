package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDockerPreviewBudget(t *testing.T) {
	for _, tc := range []struct {
		name    string
		count   int
		build   bool
		limits  *ComposeLimits
		wantErr string
	}{
		{"eight small services", 8, false, &ComposeLimits{Memory: "512m", CPU: .5}, ""},
		{"nine small services", 9, false, &ComposeLimits{Memory: "256m", CPU: .25}, "at most 8 services"},
		{"memory total", 2, false, &ComposeLimits{Memory: "3g", CPU: 1}, "total budget"},
		{"CPU total", 2, false, &ComposeLimits{Memory: "1g", CPU: 3}, "total budget"},
		{"minimum CPU quota", 1, false, &ComposeLimits{Memory: "1g", CPU: .01}, ""},
		{"CPU below Docker minimum", 1, false, &ComposeLimits{Memory: "1g", CPU: .005}, "at least 0.01 CPUs"},
		{"five builds", 5, true, &ComposeLimits{Memory: "512m", CPU: .5}, "at most 4 build services"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := &ComposeSpec{Services: make(map[string]*ComposeService)}
			for i := range tc.count {
				svc := &ComposeService{Limits: tc.limits, Image: "nginx"}
				if tc.build {
					svc.Build, svc.Image = ".", ""
				}
				spec.Services[fmt.Sprintf("service-%d", i)] = svc
			}
			err := validateDockerPreviewBudget(spec)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("budget validation = %v, want %q", err, tc.wantErr)
			}
		})
	}
	if _, err := parseMemoryBytes("10000000000g"); err == nil {
		t.Error("a memory quantity outside the supported range must be rejected")
	}
}

func TestDockerDefaultBuildPolicyRejectsBeforeCreatingResources(t *testing.T) {
	d := &Deployer{}
	spec := &ComposeSpec{Services: map[string]*ComposeService{"app": {Build: "."}}}
	if err := d.deployCompose(t.Context(), PreviewRef{}, spec, nil); err == nil || !strings.Contains(err.Error(), "isolated BuildKit") {
		t.Fatalf("default Docker builder returned %v", err)
	}
	d.trustLocalDockerBuilds = true
	if needs, err := d.dockerPreviewNeedsBuild(spec); err != nil || !needs {
		t.Fatalf("explicit trusted local build mode = %t, %v", needs, err)
	}
}

func TestDockerPreviewNetworkReservesCapacityAtomically(t *testing.T) {
	var mu sync.Mutex
	count := maxDockerPreviewStacks - 1
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1.43/networks", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Query().Get("filters"), "hatch.managed=true") {
			t.Error("managed network filter missing")
		}
		mu.Lock()
		defer mu.Unlock()
		networks := make([]map[string]any, count)
		for i := range networks {
			networks[i] = map[string]any{"Name": fmt.Sprintf("hatch-v2-net-test-%d", i), "Labels": map[string]string{"hatch.managed": "true"}}
		}
		_ = json.NewEncoder(w).Encode(networks)
	})
	mux.HandleFunc("POST /v1.43/networks/create", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		count++
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("GET /v1.43/containers/json", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "[]")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	d := newTestDeployer(t, srv)

	result := make(chan error, 2)
	for pr := 1; pr <= 2; pr++ {
		go func() {
			_, err := d.reserveDockerPreviewNetwork(t.Context(), PreviewRef{Repo: "acme/app", PR: pr})
			result <- err
		}()
	}
	first, second := <-result, <-result
	if (first == nil) == (second == nil) {
		t.Fatalf("one free slot should have one winner, got %v and %v", first, second)
	}
}

func TestDockerRedeployKeepsItsSlotAtCapacity(t *testing.T) {
	old := PreviewRef{Repo: "acme/app", PR: 7}
	slug := dockerRepoSlug(old.Repo)
	oldName := networkName(slug, old.PR)
	owned := dockerPreviewNetwork{Name: oldName, Labels: dockerStackLabels(old, slug)}
	var mu sync.Mutex
	networks := []dockerPreviewNetwork{owned}
	for i := 1; i < maxDockerPreviewStacks; i++ {
		networks = append(networks, dockerPreviewNetwork{
			Name: fmt.Sprintf("hatch-v2-net-other-%d", i), Labels: map[string]string{"hatch.managed": "true"},
		})
	}
	unlinked := make(chan struct{})
	proceed := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1.43/networks", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.NewEncoder(w).Encode(networks)
	})
	mux.HandleFunc("GET /v1.43/containers/json", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "[]")
	})
	mux.HandleFunc("GET /v1.43/networks/"+oldName, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "old-network", "Name": oldName, "Labels": owned.Labels})
	})
	mux.HandleFunc("DELETE /v1.43/networks/old-network", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		networks = networks[1:]
		mu.Unlock()
		close(unlinked)
		select {
		case <-proceed:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /v1.43/networks/create", func(w http.ResponseWriter, r *http.Request) {
		var created dockerPreviewNetwork
		if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
			t.Error(err)
		}
		mu.Lock()
		networks = append(networks, created)
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	d := newTestDeployer(t, srv)
	replacement, newcomer := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := d.reserveDockerPreviewNetwork(ctx, old)
		replacement <- err
	}()
	select {
	case <-unlinked:
	case <-ctx.Done():
		t.Fatal("replacement did not reach network recreation")
	}
	if d.dockerPreviewMu.TryLock() {
		d.dockerPreviewMu.Unlock()
		t.Error("the coordinator released admission during network replacement")
	}
	go func() {
		_, err := d.reserveDockerPreviewNetwork(ctx, PreviewRef{Repo: "acme/another-app", PR: 7})
		newcomer <- err
	}()
	close(proceed)
	if err := <-replacement; err != nil {
		t.Fatalf("replacement lost its slot: %v", err)
	}
	if err := <-newcomer; err == nil || !strings.Contains(err.Error(), "slots are occupied") {
		t.Fatalf("new preview should wait for a free slot: %v", err)
	}
}

func TestDockerReconcileReleasesAnOrphanNetworkWithoutContainers(t *testing.T) {
	ref := PreviewRef{Repo: "acme/app", PR: 7}
	slug := dockerRepoSlug(ref.Repo)
	orphan := networkName(slug, ref.PR)
	labels := dockerStackLabels(ref, slug)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1.43/containers/json", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "[]")
	})
	mux.HandleFunc("GET /v1.43/networks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]dockerPreviewNetwork{{Name: orphan, Labels: labels}})
	})
	mux.HandleFunc("GET /v1.43/networks/"+orphan, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "owned-network", "Name": orphan, "Labels": labels})
	})
	deleted := make(chan bool, 1)
	mux.HandleFunc("DELETE /v1.43/networks/owned-network", func(w http.ResponseWriter, _ *http.Request) {
		deleted <- true
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	d := newTestDeployer(t, srv)
	store := newFakeStore()
	store.active[previewLocator{repo: ref.Repo, pr: ref.PR}] = true
	if _, err := d.reconcileOrphanContainers(t.Context(), store); err != nil || len(deleted) != 0 {
		t.Fatalf("network was cleaned while the preview was active: %v", err)
	}
	delete(store.active, previewLocator{repo: ref.Repo, pr: ref.PR})
	if _, err := d.reconcileOrphanContainers(t.Context(), store); err != nil || len(deleted) != 1 {
		t.Fatalf("missing cleanup of the orphan reservation: %v", err)
	}
}

func TestDockerPreviewRejectsUnsupportedStorageDriver(t *testing.T) {
	for _, tc := range []struct {
		driver, filesystem string
		supported          bool
	}{
		{"overlayfs", "xfs", false},
		{"overlay2", "extfs", false},
		{"overlay2", "xfs", true},
		{"btrfs", "btrfs", true},
	} {
		t.Run(tc.driver+"/"+tc.filesystem, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Driver": tc.driver, "DriverStatus": [][2]string{{"Backing Filesystem", tc.filesystem}},
					"MemoryLimit": true, "SwapLimit": true, "CpuCfsQuota": true, "PidsLimit": true,
				})
			}))
			defer srv.Close()
			d := newTestDeployer(t, srv)
			if err := d.checkDockerResourceSupport(t.Context()); (err == nil) != tc.supported {
				t.Fatalf("storage driver support = %v, want supported=%t", err, tc.supported)
			}
		})
	}
}

func TestDockerStorageProbeRetainsEngineReadonlyPaths(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1.43/containers/create", func(w http.ResponseWriter, r *http.Request) {
		var body composeCreateBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body.HostConfig.StorageOpt["size"] != "1G" || len(body.HostConfig.ReadonlyPaths) != 0 ||
			body.HostConfig.NetworkMode != "none" {
			t.Errorf("incorrect storage probe config: %+v", body.HostConfig)
		}
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"Id":"preflight"}`)
	})
	mux.HandleFunc("GET /v1.43/containers/preflight/json", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"HostConfig":{"ReadonlyPaths":["/proc/sys","/proc/irq"]}}`)
	})
	removed := make(chan struct{}, 1)
	mux.HandleFunc("DELETE /v1.43/containers/preflight", func(w http.ResponseWriter, _ *http.Request) {
		removed <- struct{}{}
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	d := newTestDeployer(t, srv)
	d.relayImage = "sha256:" + strings.Repeat("a", 64)
	paths, err := d.prepareDockerPreviewStorage(t.Context())
	want := []string{"/proc/sys", "/proc/irq", "/etc/hostname", "/etc/hosts", "/etc/resolv.conf"}
	if err != nil || !slices.Equal(want, paths) || len(removed) != 1 {
		t.Fatalf("storage probe paths = %v, removed=%t, err=%v", paths, len(removed) == 1, err)
	}
}

func TestDockerBuildArchiveCancelsAtTheSizeLimit(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var file bytes.Buffer
	archive := &boundedDockerImage{dst: &file, remaining: 4, cancel: cancel}
	if n, err := archive.Write([]byte("test")); n != 4 || err != nil {
		t.Fatalf("allowed write returned %d, %v", n, err)
	}
	if n, err := archive.Write([]byte("!")); n != 0 || !errors.Is(err, errDockerBuildImageTooLarge) {
		t.Fatalf("write above limit returned %d, %v", n, err)
	}
	if ctx.Err() == nil || !archive.exceeded || file.String() != "test" {
		t.Fatal("archive limit must cancel the producer without writing extra data")
	}
}

func TestDockerBuildArchiveIsNotReadAsLogOutput(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var file bytes.Buffer
	archive := &boundedDockerImage{dst: &file, remaining: 20, cancel: cancel}
	cmd := exec.CommandContext(ctx, "sh", "-c", "printf archive; printf 'building\\n' >&2")
	cmd.Stdout = archive
	var logs strings.Builder
	if err := (&Deployer{}).runKubeBuild(ctx, cmd, 0, &logs); err != nil {
		t.Fatal(err)
	}
	if file.String() != "archive" || logs.String() != "building\n" {
		t.Fatalf("archive=%q logs=%q", file.String(), logs.String())
	}
}

func TestDockerImageImportStreamsAnArchiveToTheLocalEngine(t *testing.T) {
	const artifact = "built image archive"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1.43/images/load" || r.Header.Get("Content-Type") != "application/x-tar" {
			t.Errorf("unexpected local import: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != artifact || r.ContentLength != -1 || !slices.Equal(r.TransferEncoding, []string{"chunked"}) {
			t.Errorf("unexpected archive import: %q length=%d err=%v", body, r.ContentLength, err)
		}
		io.WriteString(w, `{"stream":"Loaded image"}`)
	}))
	defer srv.Close()
	if err := newTestDeployer(t, srv).loadDockerPreviewImage(t.Context(), strings.NewReader(artifact), int64(len(artifact))); err != nil {
		t.Fatal(err)
	}
}

func TestRepeatedFailedDockerDeploysReclaimPreviousBuildImages(t *testing.T) {
	t.Setenv("HATCH_BUILDKIT_SESSION", "0")
	var mu sync.Mutex
	images := make(map[string]bool)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		path := r.URL.Path
		switch {
		case r.Method == http.MethodGet && (path == "/v1.43/networks" || path == "/v1.43/containers/json"):
			io.WriteString(w, "[]")
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1.43/networks/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && path == "/v1.43/networks/create":
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && path == "/v1.43/images/json":
			var tags []string
			for tag := range images {
				tags = append(tags, tag)
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{{"RepoTags": tags}})
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "/v1.43/images/"):
			delete(images, strings.TrimPrefix(path, "/v1.43/images/"))
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && path == "/v1.43/build":
			tag := r.URL.Query().Get("t")
			if images[tag] {
				t.Error("a rebuild would overwrite the same commit tag")
			}
			images[tag] = true
			io.WriteString(w, "{\"stream\":\"fixture built\"}\n")
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1.43/images/") && strings.HasSuffix(path, "/json"):
			fmt.Fprintf(w, `{"Id":%q,"Config":{}}`, "sha256:"+strings.Repeat("a", 64))
		case r.Method == http.MethodPost && path == "/v1.43/containers/create":
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"Id":"app"}`)
		case r.Method == http.MethodPost && path == "/v1.43/containers/app/start":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1.43/containers/") && strings.HasSuffix(path, "/json"):
			io.WriteString(w, `{"State":{"Status":"exited"}}`)
		default:
			t.Errorf("unexpected Docker fixture request %s %s", r.Method, path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	d := newTestDeployer(t, srv)
	d.trustLocalDockerBuilds = true
	d.httpExt = &http.Client{Transport: kubeTestTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
	})}
	spec := &ComposeSpec{Version: 1, Services: map[string]*ComposeService{"web": {Build: "."}}}
	ref := PreviewRef{Repo: "acme/demo", PR: 7}
	for _, sha := range []string{"deadbee", "deadbee", "abcdefa", "cafe123"} {
		ref.SHA = sha
		if err := d.deployCompose(t.Context(), ref, spec, nil); err == nil || !strings.Contains(err.Error(), "exited before becoming ready") {
			t.Fatalf("expected an application failure after the successful build: %v", err)
		}
		tag := buildTag(dockerRepoSlug(ref.Repo), ref.PR, "web", sha)
		mu.Lock()
		retained, count := images[tag], len(images)
		mu.Unlock()
		if !retained || count != 1 {
			t.Fatalf("failed revision retained %d tags, expected only %s", count, tag)
		}
	}
}
