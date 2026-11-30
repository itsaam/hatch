package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Docker uses the repository hash to distinguish names with the same slug.
func dockerRepoSlug(repo string) string {
	repo = strings.ToLower(repo)
	slug := slugify(repo)
	if len(slug) > 14 {
		slug = strings.TrimRight(slug[:14], "-")
	}
	digest := sha256.Sum256([]byte(repo))
	return fmt.Sprintf("%s-%x", slug, digest[:12])
}

func networkName(slug string, pr int) string {
	return fmt.Sprintf("hatch-v2-net-%s-%d", slug, pr)
}

func composeContainerName(slug string, pr int, service string) string {
	return fmt.Sprintf("hatch-v2-pr-%s-%d-%s", slug, pr, service)
}

func dockerPreviewHost(slug string, pr int, domain string) string {
	return fmt.Sprintf("pv-%d-%s.%s", pr, slug, domain)
}

func stackHost(slug string, pr int, domain string) string {
	return fmt.Sprintf("pr-%d-%s.%s", pr, slug, domain)
}

func buildTag(slug string, pr int, service, sha string) string {
	return composeContainerName(slug, pr, service) + ":" + shortSHA(sha)
}

// composeCreateBody is the create payload for multi-service containers. It
// adds fields not used by the legacy single-container path (image command,
// env, named endpoints with aliases, healthcheck).
type composeCreateBody struct {
	Image        string              `json:"Image"`
	Entrypoint   []string            `json:"Entrypoint,omitempty"`
	Cmd          []string            `json:"Cmd,omitempty"`
	User         string              `json:"User,omitempty"`
	Env          []string            `json:"Env,omitempty"`
	Labels       map[string]string   `json:"Labels"`
	HostConfig   composeHostConfig   `json:"HostConfig"`
	Networking   composeNetworking   `json:"NetworkingConfig"`
	Healthcheck  *dockerHealthcheck  `json:"Healthcheck,omitempty"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts,omitempty"`
}

type composeHostConfig struct {
	RestartPolicy  restartPolicy     `json:"RestartPolicy"`
	NetworkMode    string            `json:"NetworkMode"`
	Memory         int64             `json:"Memory,omitempty"`
	MemorySwap     int64             `json:"MemorySwap,omitempty"`
	NanoCPUs       int64             `json:"NanoCpus,omitempty"`
	PidsLimit      int64             `json:"PidsLimit,omitempty"`
	StorageOpt     map[string]string `json:"StorageOpt,omitempty"`
	Tmpfs          map[string]string `json:"Tmpfs,omitempty"`
	LogConfig      dockerLogConfig   `json:"LogConfig"`
	ReadonlyPaths  []string          `json:"ReadonlyPaths,omitempty"`
	ReadonlyRootfs bool              `json:"ReadonlyRootfs,omitempty"`
	CapDrop        []string          `json:"CapDrop,omitempty"`
	SecurityOpt    []string          `json:"SecurityOpt,omitempty"`
	Sysctls        map[string]string `json:"Sysctls,omitempty"`
}

type dockerLogConfig struct {
	Type   string            `json:"Type"`
	Config map[string]string `json:"Config"`
}

func dockerPreviewLogConfig() dockerLogConfig {
	return dockerLogConfig{Type: "local", Config: map[string]string{"max-size": "8m", "max-file": "3"}}
}

// Default resource caps applied when `limits:` is absent in .hatch.yml. A
// preview that goes haywire (memory leak, runaway loop) can't starve the
// host or its neighbours out of the box.
const (
	defaultMemoryBytes int64 = 1 << 30       // 1 GiB
	defaultNanoCPUs    int64 = 1_000_000_000 // 1 CPU
)

// resolveLimits maps a service's `limits:` block to Docker HostConfig
// values, falling back to defaults when individual fields are absent.
// Memory is assumed valid here — validation happens in ParseCompose.
func resolveLimits(limits *ComposeLimits) (memBytes, nanoCPUs int64) {
	memBytes = defaultMemoryBytes
	nanoCPUs = defaultNanoCPUs
	if limits == nil {
		return
	}
	if m := strings.TrimSpace(limits.Memory); m != "" {
		if v, err := parseMemoryBytes(m); err == nil {
			memBytes = v
		}
	}
	if limits.CPU > 0 {
		nanoCPUs = int64(limits.CPU * 1_000_000_000)
	}
	return
}

type composeNetworking struct {
	EndpointsConfig map[string]composeEndpoint `json:"EndpointsConfig"`
}

type composeEndpoint struct {
	Aliases []string `json:"Aliases,omitempty"`
}

type dockerHealthcheck struct {
	Test     []string `json:"Test,omitempty"`
	Interval int64    `json:"Interval,omitempty"` // nanoseconds
	Retries  int      `json:"Retries,omitempty"`
	Timeout  int64    `json:"Timeout,omitempty"`
}

// deployCompose orchestrates a full stack deploy for a preview.
func (d *Deployer) preparePreviewSpec(ctx context.Context, ref PreviewRef, spec *ComposeSpec, host string) {
	slug := slugify(ref.Repo)

	// Load repo secrets up-front. A DB error here is non-fatal: we log and
	// carry on with no secrets — the deploy still succeeds, just without
	// env-injection.
	secrets, err := loadRepoSecrets(ctx, d.pool, ref.Repo)
	if err != nil {
		log.Printf("load secrets %s: %v (continuing without)", ref.Repo, err)
		secrets = map[string]string{}
	}

	sctx := SubstitutionContext{
		PR:          ref.PR,
		SHA:         ref.SHA,
		Repo:        ref.Repo,
		Slug:        slug,
		DBPassword:  DeriveDBPassword(webhookSecretFromEnv(), ref.Repo, ref.PR),
		Domain:      d.domain,
		PreviewHost: host,
		Secrets:     secrets,
	}
	Substitute(spec, sctx)

	// Inject every repo secret as a plain env var on every service, unless the
	// service already defines a var with that name (explicit .hatch.yml wins).
	// This means storing a STRIPE_SECRET_KEY in the DB is enough to have it
	// available in all containers without touching the yml.
	if len(secrets) > 0 {
		for _, svc := range spec.Services {
			if svc == nil {
				continue
			}
			if svc.Env == nil {
				svc.Env = make(map[string]string, len(secrets))
			}
			for k, v := range secrets {
				if _, exists := svc.Env[k]; !exists {
					svc.Env[k] = v
				}
			}
		}
	}
}

func (d *Deployer) deployCompose(ctx context.Context, ref PreviewRef, spec *ComposeSpec, app *AppClient) (result error) {
	if err := validateDockerPreviewBudget(spec); err != nil {
		return err
	}
	needsBuild, err := d.dockerPreviewNeedsBuild(spec)
	if err != nil {
		return err
	}
	slug := dockerRepoSlug(ref.Repo)
	host := dockerPreviewHost(slug, ref.PR, d.domain)
	d.preparePreviewSpec(ctx, ref, spec, host)
	order, err := TopoSortServices(spec)
	if err != nil {
		return err
	}

	cleanupRequired, err := d.reserveDockerPreviewNetwork(ctx, ref)
	defer func() {
		if result != nil && cleanupRequired {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			result = errors.Join(result, d.stopFailedStack(cleanup, ref.Repo, ref.PR))
		}
	}()
	if err != nil {
		return fmt.Errorf("reserve preview network: %w", err)
	}
	// A rebuild of the same SHA can produce a different image. Remove all
	// old aliases before the build, including the alias it will write.
	if err := d.pruneImagesByPrefix(ctx, composeContainerName(slug, ref.PR, ""), true); err != nil {
		return fmt.Errorf("prune replaced preview images: %w", err)
	}

	var builtImages map[string]string
	if needsBuild {
		builtImages, err = d.buildDockerPreviewImages(ctx, ref, spec, order, slug)
		if err != nil {
			return err
		}
	}

	exposed := ExposedService(spec)
	var relayAlias, relayPort string
	if exposed != "" {
		relayAlias = "hatch-upstream-" + strings.ToLower(rand.Text())
	}

	for _, name := range order {
		svc := spec.Services[name]
		image := strings.TrimSpace(svc.Image)
		if strings.TrimSpace(svc.Build) != "" {
			image = builtImages[name]
		} else if image != "" {
			if err := d.pullImage(ctx, image); err != nil {
				if !d.trustLocalDockerBuilds {
					return fmt.Errorf("pull service %s: %w", name, err)
				}
				log.Printf("pull image %s: %v (continuing — daemon may have it cached)", image, err)
			}
		}

		info, err := d.inspectDockerImage(ctx, image)
		if err != nil {
			return fmt.Errorf("inspect service %s: %w", name, err)
		}
		if err := validatePreviewImageLabels(info); err != nil {
			return fmt.Errorf("service %s: %w", name, err)
		}
		alias := ""
		if name == exposed {
			alias = relayAlias
			relayPort = dockerPreviewPort(svc, info)
		}
		if err := d.runComposeService(ctx, ref, svc, slug, name, info, alias); err != nil {
			return fmt.Errorf("run %s: %w", name, err)
		}

		if err := d.waitHealthy(ctx, composeContainerName(slug, ref.PR, name), svc.Healthcheck != nil); err != nil {
			return fmt.Errorf("wait healthy %s: %w", name, err)
		}

		// Seed execution happens immediately after the target service is healthy.
		if spec.Seed != nil && spec.Seed.After == name {
			if err := d.runSeed(ctx, app, ref, spec, slug, name); err != nil {
				log.Printf("seed %s (non-fatal): %v", name, err)
			}
		}
	}
	if exposed != "" {
		return d.runComposeRelay(ctx, ref, slug, host, relayAlias, relayPort)
	}
	return nil
}

// runComposeService creates + starts one container in the stack.
func (d *Deployer) runComposeService(ctx context.Context, ref PreviewRef, svc *ComposeService, slug, service string, image *dockerImageInfo, alias string) error {
	cname := composeContainerName(slug, ref.PR, service)
	labels := dockerStackLabels(ref, slug)
	labels["hatch.service"] = service
	labels["hatch.exposed"] = strconv.FormatBool(alias != "")
	labels["hatch.relay"] = "false"
	labels["traefik.enable"] = "false"
	aliases := []string{service}
	if alias != "" {
		aliases = append(aliases, alias)
	}
	privateNetwork := networkName(slug, ref.PR)

	env := make([]string, 0, len(svc.Env))
	keys := make([]string, 0, len(svc.Env))
	for k := range svc.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+svc.Env[k])
	}

	volumes, err := dockerPreviewImageVolumes(image)
	if err != nil {
		return err
	}
	memBytes, nanoCPUs := resolveLimits(svc.Limits)
	body := composeCreateBody{
		Image:  image.ID,
		Env:    env,
		Labels: labels,
		HostConfig: composeHostConfig{
			RestartPolicy: restartPolicy{Name: "unless-stopped"},
			NetworkMode:   privateNetwork,
			Memory:        memBytes,
			MemorySwap:    memBytes,
			NanoCPUs:      nanoCPUs,
			PidsLimit:     dockerServicePids,
			StorageOpt:    map[string]string{"size": dockerServiceStorage},
			Tmpfs:         volumes,
			LogConfig:     dockerPreviewLogConfig(),
			ReadonlyPaths: d.dockerReadonlyPaths,
		},
		Networking: composeNetworking{
			EndpointsConfig: map[string]composeEndpoint{privateNetwork: {Aliases: aliases}},
		},
	}

	if svc.Healthcheck != nil && strings.TrimSpace(svc.Healthcheck.Cmd) != "" {
		interval := svc.Healthcheck.IntervalSeconds
		if interval <= 0 {
			interval = 5
		}
		retries := svc.Healthcheck.Retries
		if retries <= 0 {
			retries = 10
		}
		body.Healthcheck = &dockerHealthcheck{
			Test:     []string{"CMD-SHELL", svc.Healthcheck.Cmd},
			Interval: int64(interval) * int64(time.Second),
			Retries:  retries,
			Timeout:  int64(5) * int64(time.Second),
		}
	}

	id, err := d.createComposeContainer(ctx, cname, body)
	if err != nil {
		return err
	}
	return d.startComposeContainer(ctx, cname, id)
}

func dockerStackLabels(ref PreviewRef, slug string) map[string]string {
	return map[string]string{
		"hatch.managed": "true",
		"hatch.pr":      strconv.Itoa(ref.PR),
		"hatch.slug":    slug,
		"hatch.repo":    strings.ToLower(ref.Repo),
	}
}

func (d *Deployer) createComposeContainer(ctx context.Context, name string, body composeCreateBody) (string, error) {
	buf, err := json.Marshal(body)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.dockerURL("/containers/create?name="+url.QueryEscape(name)),
		bytes.NewReader(buf))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("create %s http %d: %s", name, resp.StatusCode, truncate(string(respBody), 300))
	}

	var created struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(respBody, &created); err != nil {
		return "", err
	}
	if created.ID == "" {
		return "", errors.New("empty container id")
	}
	return created.ID, nil
}

func (d *Deployer) startComposeContainer(ctx context.Context, name, id string) error {
	startReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.dockerURL("/containers/"+url.PathEscape(id)+"/start"), nil)
	if err != nil {
		return err
	}
	startResp, err := d.http.Do(startReq)
	if err != nil {
		return err
	}
	defer startResp.Body.Close()
	if startResp.StatusCode >= 400 {
		b, _ := io.ReadAll(startResp.Body)
		return fmt.Errorf("start %s http %d: %s", name, startResp.StatusCode, truncate(string(b), 300))
	}
	return nil
}

func (d *Deployer) ensureNetwork(ctx context.Context, repo string, pr int) error {
	name := networkName(dockerRepoSlug(repo), pr)
	payload := map[string]any{
		"Name":           name,
		"Driver":         "bridge",
		"CheckDuplicate": true,
		"Labels": map[string]string{
			"hatch.managed": "true",
			"hatch.repo":    strings.ToLower(repo),
			"hatch.pr":      strconv.Itoa(pr),
		},
	}
	buf, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.dockerURL("/networks/create"), bytes.NewReader(buf))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		_ = resp.Body.Close()
		id, err := d.previewNetworkID(ctx, repo, pr)
		if err != nil {
			return err
		}
		if id == "" {
			return fmt.Errorf("preview network %s disappeared after create conflict", name)
		}
		return nil
	}
	if resp.StatusCode < 400 {
		return nil
	}
	b, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("network create http %d: %s", resp.StatusCode, truncate(string(b), 200))
}

func (d *Deployer) previewNetworkID(ctx context.Context, repo string, pr int) (string, error) {
	name := networkName(dockerRepoSlug(repo), pr)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		d.dockerURL("/networks/"+url.PathEscape(name)), nil)
	if err != nil {
		return "", err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", nil
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("network inspect http %d", resp.StatusCode)
	}
	var network struct {
		ID     string            `json:"Id"`
		Name   string            `json:"Name"`
		Labels map[string]string `json:"Labels"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&network); err != nil {
		return "", err
	}
	owner, ok := dockerPreviewOwner(network.Labels)
	if network.ID == "" || network.Name != name || !ok || owner != (previewLocator{repo: strings.ToLower(repo), pr: pr}) {
		return "", fmt.Errorf("could not verify ownership of preview network %s", name)
	}
	return network.ID, nil
}

func (d *Deployer) removePreviewNetwork(ctx context.Context, repo string, pr int) error {
	id, err := d.previewNetworkID(ctx, repo, pr)
	if err != nil || id == "" {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		d.dockerURL("/networks/"+url.PathEscape(id)), nil)
	if err != nil {
		return err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode < 400 {
		return nil
	}
	b, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("network remove http %d: %s", resp.StatusCode, truncate(string(b), 200))
}

// connectNetwork attaches the trusted ingress relay to the routing network.
func (d *Deployer) connectNetwork(ctx context.Context, network, containerID string) error {
	payload := map[string]any{"Container": containerID}
	buf, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.dockerURL("/networks/"+url.PathEscape(network)+"/connect"),
		bytes.NewReader(buf))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 400 {
		return nil
	}
	b, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("connect http %d: %s", resp.StatusCode, truncate(string(b), 200))
}

func (d *Deployer) pullImage(ctx context.Context, image string) error {
	q := url.Values{}
	repo, digest, pinned := strings.Cut(image, "@")
	q.Set("fromImage", repo)
	if pinned {
		q.Set("tag", digest)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.dockerURL("/images/create?"+q.Encode()), nil)
	if err != nil {
		return err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	const maxPullResponse = 8 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPullResponse+1))
	if err != nil || len(body) > maxPullResponse {
		return errors.New("could not read bounded Docker image pull response")
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("pull http %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	if bytes.Contains(body, []byte(`"error"`)) {
		return fmt.Errorf("pull error: %s", truncate(string(body), 200))
	}
	return nil
}

// waitHealthy polls the container until its healthcheck reports healthy, or
// until it has been running for a brief grace period when no healthcheck is
// defined. Timeout: 90 seconds.
func (d *Deployer) waitHealthy(ctx context.Context, cname string, hasHealthcheck bool) error {
	deadline := time.Now().Add(90 * time.Second)
	for {
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for %s to be healthy", cname)
		}
		status, health, err := d.inspectStatus(ctx, cname)
		if err != nil {
			return err
		}
		if status == "exited" || status == "dead" {
			return fmt.Errorf("%s exited before becoming ready", cname)
		}
		if hasHealthcheck {
			switch health {
			case "healthy":
				return nil
			case "unhealthy":
				return fmt.Errorf("%s reported unhealthy", cname)
			}
		} else {
			if status == "running" {
				// small grace period
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(2 * time.Second):
				}
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func (d *Deployer) inspectStatus(ctx context.Context, cname string) (status, health string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		d.dockerURL("/containers/"+url.PathEscape(cname)+"/json"), nil)
	if err != nil {
		return "", "", err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(resp.Body)
		return "", "", fmt.Errorf("inspect %s http %d: %s", cname, resp.StatusCode, truncate(string(b), 200))
	}
	var info struct {
		State struct {
			Status string `json:"Status"`
			Health *struct {
				Status string `json:"Status"`
			} `json:"Health"`
		} `json:"State"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return "", "", err
	}
	h := ""
	if info.State.Health != nil {
		h = info.State.Health.Status
	}
	return info.State.Status, h, nil
}

// runSeed fetches the SQL file, copies it into the target container, and
// execs psql. A seed failure is logged but does not fail the deploy.
func (d *Deployer) runSeed(ctx context.Context, app *AppClient, ref PreviewRef, spec *ComposeSpec, slug, serviceName string) error {
	seed := spec.Seed
	cname := composeContainerName(slug, ref.PR, serviceName)
	svc := spec.Services[serviceName]

	data, err := fetchRepoFile(ctx, d.httpExt, app, ref.InstallationID, ref.Repo, seed.SQL, ref.SHA)
	if err != nil {
		return fmt.Errorf("fetch seed: %w", err)
	}
	if data == nil {
		return fmt.Errorf("seed file %s not found at %s", seed.SQL, shortSHA(ref.SHA))
	}

	if err := d.uploadToContainer(ctx, cname, "/tmp", "hatch-seed.sql", data); err != nil {
		return fmt.Errorf("upload seed: %w", err)
	}

	user := svc.Env["POSTGRES_USER"]
	db := svc.Env["POSTGRES_DB"]
	if user == "" {
		user = "postgres"
	}
	if db == "" {
		db = user
	}

	if err := d.execInContainer(ctx, cname, []string{"psql", "-v", "ON_ERROR_STOP=1", "-U", user, "-d", db, "-f", "/tmp/hatch-seed.sql"}); err != nil {
		return fmt.Errorf("psql exec: %w", err)
	}
	log.Printf("seed applied on %s", cname)
	return nil
}

// uploadToContainer tars a single file into the given directory inside the
// container using the Docker archive API.
func (d *Deployer) uploadToContainer(ctx context.Context, cname, destDir, filename string, content []byte) error {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	hdr := &tar.Header{
		Name: filename,
		Mode: 0o644,
		Size: int64(len(content)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if _, err := tw.Write(content); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}

	q := url.Values{}
	q.Set("path", destDir)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		d.dockerURL("/containers/"+url.PathEscape(cname)+"/archive?"+q.Encode()),
		bytes.NewReader(buf.Bytes()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-tar")
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("archive put http %d: %s", resp.StatusCode, truncate(string(b), 200))
	}
	return nil
}

// execInContainer runs a command inside a container and waits for it to exit.
func (d *Deployer) execInContainer(ctx context.Context, cname string, cmd []string) error {
	createBody := map[string]any{
		"AttachStdout": true,
		"AttachStderr": true,
		"Cmd":          cmd,
	}
	buf, _ := json.Marshal(createBody)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.dockerURL("/containers/"+url.PathEscape(cname)+"/exec"),
		bytes.NewReader(buf))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return fmt.Errorf("exec create http %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	var created struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		return err
	}
	if created.ID == "" {
		return errors.New("empty exec id")
	}

	startPayload := map[string]any{"Detach": false, "Tty": false}
	buf, _ = json.Marshal(startPayload)
	startReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.dockerURL("/exec/"+created.ID+"/start"),
		bytes.NewReader(buf))
	if err != nil {
		return err
	}
	startReq.Header.Set("Content-Type", "application/json")
	startResp, err := d.http.Do(startReq)
	if err != nil {
		return err
	}
	defer startResp.Body.Close()
	_, _ = io.Copy(io.Discard, startResp.Body)

	// Poll exec state for a terminal result with a short timeout.
	deadline := time.Now().Add(60 * time.Second)
	for {
		if time.Now().After(deadline) {
			return errors.New("exec timeout")
		}
		inspectReq, err := http.NewRequestWithContext(ctx, http.MethodGet,
			d.dockerURL("/exec/"+created.ID+"/json"), nil)
		if err != nil {
			return err
		}
		ir, err := d.http.Do(inspectReq)
		if err != nil {
			return err
		}
		var info struct {
			Running  bool `json:"Running"`
			ExitCode int  `json:"ExitCode"`
		}
		_ = json.NewDecoder(ir.Body).Decode(&info)
		ir.Body.Close()
		if !info.Running {
			if info.ExitCode != 0 {
				return fmt.Errorf("exec exit code %d", info.ExitCode)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// --- Stack-level destroy ----------------------------------------------------

// destroyStack removes containers and the network with verified ownership.
func (d *Deployer) destroyStack(ctx context.Context, repo string, pr int) error {
	containers, err := d.listStackContainers(ctx, repo, pr)
	if err != nil {
		return err
	}
	var cleanupErr error
	for _, c := range containers {
		if err := d.remove(ctx, c.ID); err != nil {
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}
	return errors.Join(cleanupErr, d.removePreviewNetwork(ctx, repo, pr))
}

// stopFailedStack takes down ingress and stops application tasks. Keep the
// stopped application containers until normal cleanup so logs remain available.
func (d *Deployer) stopFailedStack(ctx context.Context, repo string, pr int) error {
	containers, err := d.listStackContainers(ctx, repo, pr)
	if err != nil {
		return err
	}
	var cleanupErr error
	for _, c := range containers {
		if c.Labels["hatch.relay"] == "true" {
			cleanupErr = errors.Join(cleanupErr, d.remove(ctx, c.ID))
		}
	}
	keepNetwork := false
	for _, c := range containers {
		if c.Labels["hatch.relay"] != "true" {
			keepNetwork = true
			cleanupErr = errors.Join(cleanupErr, d.stopComposeContainer(ctx, c.ID))
		}
	}
	if !keepNetwork {
		cleanupErr = errors.Join(cleanupErr, d.removePreviewNetwork(ctx, repo, pr))
	}
	return cleanupErr
}

func (d *Deployer) stopComposeContainer(ctx context.Context, id string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.dockerURL("/containers/"+url.PathEscape(id)+"/stop?t=0"), nil)
	if err != nil {
		return err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("stop failed preview container HTTP %d", resp.StatusCode)
	}
	return nil
}

type dockerContainer struct {
	ID     string            `json:"Id"`
	Labels map[string]string `json:"Labels"`
}

func dockerPreviewOwner(labels map[string]string) (previewLocator, bool) {
	repo := strings.ToLower(labels["hatch.repo"])
	pr, err := strconv.Atoi(labels["hatch.pr"])
	if _, _, ok := splitRepo(repo); !ok || labels["hatch.managed"] != "true" || err != nil || pr <= 0 {
		return previewLocator{}, false
	}
	return previewLocator{repo: repo, pr: pr}, true
}

func (d *Deployer) listStackContainers(ctx context.Context, repo string, pr int) ([]dockerContainer, error) {
	containers, err := d.listManagedContainers(ctx, pr)
	if err != nil {
		return nil, err
	}
	key := previewLocator{repo: strings.ToLower(repo), pr: pr}
	return slices.DeleteFunc(containers, func(c dockerContainer) bool {
		owner, ok := dockerPreviewOwner(c.Labels)
		return c.ID == "" || !ok || owner != key
	}), nil
}

func (d *Deployer) listManagedContainers(ctx context.Context, pr int) ([]dockerContainer, error) {
	filters := `{"label":["hatch.managed=true"]}`
	if pr > 0 {
		filters = fmt.Sprintf(`{"label":["hatch.managed=true","hatch.pr=%d"]}`, pr)
	}
	q := url.Values{}
	q.Set("all", "true")
	q.Set("filters", filters)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		d.dockerURL("/containers/json?"+q.Encode()), nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("list stack http %d: %s", resp.StatusCode, truncate(string(b), 200))
	}
	var out []dockerContainer
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}
