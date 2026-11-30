package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const dockerAPIVersion = "v1.43"

// PreviewRef carries enough context for status callbacks (PR comment updates).
type PreviewRef struct {
	Repo           string
	PR             int
	Branch         string
	SHA            string
	InstallationID int64
	CommentID      int64
}

// StatusNotifier is called by the deployer when a preview status transitions.
// Implementations MUST NOT block the deploy loop for long; they may run in a
// goroutine if they do remote I/O.
type StatusNotifier interface {
	OnStatusChange(ctx context.Context, ref PreviewRef, status, publicURL string)
}

type noopNotifier struct{}

func (noopNotifier) OnStatusChange(context.Context, PreviewRef, string, string) {}

type Deployer struct {
	http                   *http.Client
	httpExt                *http.Client // external (non-Docker) HTTP client, used for GitHub raw/contents fetches
	pool                   *pgxpool.Pool
	network                string
	domain                 string
	notifier               StatusNotifier
	dockerBase             string // e.g. "http://docker"; tests override this.
	relayImage             string // immutable Docker image ID for the trusted preview relay.
	dockerPreviewMu        sync.Mutex
	trustLocalDockerBuilds bool
	dockerReadonlyPaths    []string
	app                    *AppClient
	kube                   *kubeRuntime
	kubeBuilder            *kubeBuilder

	previewOwnerOnly bool
	monitor          *errorMonitor

	// locks serializes concurrent Deploy() calls for the same (repo, pr) so
	// two near-simultaneous webhooks (e.g. reopen + synchronize) don't race
	// on container names or the per-PR network. Entries are refcounted: a
	// long-lived service that processes thousands of PRs would otherwise
	// see locks grow without bound.
	locksMu sync.Mutex
	locks   map[string]*lockEntry

	// deploySem is a counting semaphore that caps the number of Deploy()
	// calls executing concurrently across the whole process. It defends
	// the host against sudden PR bursts (say a repo that opens 20 PRs in
	// rapid succession): without this, the Docker daemon would try to
	// build 20 stacks at once and thrash the box. A nil channel means
	// "no limit" (only used in tests).
	deploySem chan struct{}

	// queueSlots bounds the number of in-flight async Deploy/Destroy
	// goroutines (those queued before the deploySem plus those actively
	// running). Without this, a webhook flood from an allow-listed owner
	// could spawn unbounded goroutines all blocked on deploySem. A nil
	// channel means "no limit" (only used in tests). DeployAsync and
	// DestroyAsync acquire one slot non-blockingly and release it when the
	// goroutine returns.
	queueSlots chan struct{}

	// wg tracks every goroutine spawned by DeployAsync / DestroyAsync.
	// Shutdown waits on it so an in-flight build isn't abruptly killed at
	// process exit (mid-build → orphan containers / images on the host).
	wg sync.WaitGroup

	// closed is set to true by Shutdown. New DeployAsync / DestroyAsync
	// calls observe it and return false (rejected) instead of spawning.
	closed atomic.Bool
}

type lockEntry struct {
	m    *sync.Mutex
	refs int
}

// SetAppClient wires the GitHub App client used to fetch `.hatch.yml` and
// seed files with an installation token. Nil is allowed — the deployer then
// falls back to unauthenticated GitHub raw fetches (public repos only).
func (d *Deployer) SetAppClient(app *AppClient) { d.app = app }

// HTTPExt exposes the deployer's external HTTP client (used for GitHub
// contents/files fetches). Reused by the webhook handler so we share the
// same connection pool / timeout settings.
func (d *Deployer) HTTPExt() *http.Client { return d.httpExt }

func NewDeployer(pool *pgxpool.Pool, netName, domain string, maxConcurrent int) (*Deployer, error) {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", "/var/run/docker.sock")
		},
	}
	var sem chan struct{}
	if maxConcurrent > 0 {
		sem = make(chan struct{}, maxConcurrent)
	}
	// Queue depth: leave headroom for bursts but reject past a hard cap.
	// 8× the concurrent slots covers typical "open 20 PRs at once" without
	// letting a webhook flood spawn unbounded goroutines. Floor at 16.
	queueCap := maxConcurrent * 8
	if queueCap < 16 {
		queueCap = 16
	}
	var queueSlots chan struct{}
	if maxConcurrent > 0 {
		queueSlots = make(chan struct{}, queueCap)
	}
	return &Deployer{
		// Timeout=0 : request lifetime is bound by the caller's context,
		// which is sized per operation (25min for deploys, 1min for destroys).
		// A client-level timeout would just add a second deadline to debug.
		http:       &http.Client{Transport: tr},
		httpExt:    &http.Client{Timeout: 30 * time.Second},
		locks:      make(map[string]*lockEntry),
		pool:       pool,
		network:    netName,
		domain:     domain,
		notifier:   noopNotifier{},
		dockerBase: "http://docker",
		deploySem:  sem,
		queueSlots: queueSlots,
	}, nil
}

// dockerURL builds a Docker Engine API URL anchored at the configured base.
func (d *Deployer) dockerURL(path string) string {
	return d.dockerBase + "/" + dockerAPIVersion + path
}

// SetNotifier wires a status notifier. Nil is coerced to a no-op.
func (d *Deployer) SetNotifier(n StatusNotifier) {
	if n == nil {
		d.notifier = noopNotifier{}
		return
	}
	d.notifier = n
}

// acquireLock returns a mutex unique to (repo, pr), refcounted. Callers must
// pair it with releaseLock once the mutex is unlocked, otherwise the entry
// stays in the map forever (a repo doing thousands of PRs over the service
// lifetime would otherwise leak entries).
func (d *Deployer) acquireLock(repo string, pr int) *sync.Mutex {
	key := fmt.Sprintf("%s#%d", strings.ToLower(repo), pr)
	d.locksMu.Lock()
	defer d.locksMu.Unlock()
	e, ok := d.locks[key]
	if !ok {
		e = &lockEntry{m: &sync.Mutex{}}
		d.locks[key] = e
	}
	e.refs++
	return e.m
}

func (d *Deployer) releaseLock(repo string, pr int) {
	key := fmt.Sprintf("%s#%d", strings.ToLower(repo), pr)
	d.locksMu.Lock()
	defer d.locksMu.Unlock()
	e, ok := d.locks[key]
	if !ok {
		return
	}
	e.refs--
	if e.refs <= 0 {
		delete(d.locks, key)
	}
}

// DeployAsync spawns a tracked goroutine that runs Deploy(ref). Returns false
// if the queue is full (caller should reply 503 so the upstream can retry) or
// if the deployer has been shut down. Panics inside the goroutine are
// recovered and logged so a single bad build can't take down the API.
func (d *Deployer) DeployAsync(ref PreviewRef) bool {
	if d.kube != nil {
		return d.enqueueKubeOperation(ref, "deploy")
	}
	return d.spawn(ref, "deploy", d.Deploy)
}

// DestroyAsync is the async counterpart to Destroy. Same contract as
// DeployAsync.
func (d *Deployer) DestroyAsync(ref PreviewRef) bool {
	if d.kube != nil {
		return d.enqueueKubeOperation(ref, "close")
	}
	return d.spawn(ref, "destroy", func(ref PreviewRef) {
		if err := d.Destroy(ref); err != nil {
			log.Printf("destroy stack %s#%d: %v", ref.Repo, ref.PR, err)
		}
	})
}

func (d *Deployer) spawn(ref PreviewRef, kind string, fn func(PreviewRef)) bool {
	if d.closed.Load() {
		return false
	}
	if d.queueSlots != nil {
		select {
		case d.queueSlots <- struct{}{}:
		default:
			log.Printf("%s rejected (queue full): %s#%d", kind, ref.Repo, ref.PR)
			return false
		}
	}
	// Re-check after acquiring the slot: Shutdown may have flipped the flag
	// concurrently. Releasing the slot keeps the queue accurate.
	if d.closed.Load() {
		if d.queueSlots != nil {
			<-d.queueSlots
		}
		return false
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		if d.queueSlots != nil {
			defer func() { <-d.queueSlots }()
		}
		defer func() {
			if r := recover(); r != nil {
				log.Printf("PANIC in %s %s#%d: %v\n%s",
					kind, ref.Repo, ref.PR, r, debug.Stack())
			}
		}()
		fn(ref)
	}()
	return true
}

// Shutdown marks the deployer closed (no new async jobs accepted) and waits
// for in-flight Deploy/Destroy goroutines to finish, or until ctx is done.
// Returns ctx.Err() if the deadline fired with goroutines still running.
func (d *Deployer) Shutdown(ctx context.Context) error {
	d.closed.Store(true)
	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *Deployer) Deploy(ref PreviewRef) {
	// Bound the number of deploys running concurrently across the whole
	// process. We block here *before* taking the per-PR lock: holding the
	// lock while waiting in the queue would serialise further PR events
	// for free, but it also blocks Destroy for the same PR — we'd rather
	// take the semaphore, then the lock, in that order.
	if d.deploySem != nil {
		d.deploySem <- struct{}{}
		defer func() { <-d.deploySem }()
	}

	lock := d.acquireLock(ref.Repo, ref.PR)
	lock.Lock()
	defer func() {
		lock.Unlock()
		d.releaseLock(ref.Repo, ref.PR)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()

	slug := dockerRepoSlug(ref.Repo)
	host := dockerPreviewHost(slug, ref.PR, d.domain)
	publicURL := "https://" + host

	log.Printf("deploy start: %s#%d → %s", ref.Repo, ref.PR, publicURL)
	d.setStatus(ctx, ref, "building", "")

	spec, hadFile, err := loadComposeForRef(ctx, d.httpExt, d.app, ref.InstallationID, ref.Repo, ref.SHA)
	if err != nil {
		log.Printf("load .hatch.yml %s#%d: %v", ref.Repo, ref.PR, err)
		d.finishDockerDeploy(ctx, ref, "failed", "")
		return
	}
	if hadFile {
		log.Printf("using .hatch.yml for %s#%d (%d services)", ref.Repo, ref.PR, len(spec.Services))
	} else {
		log.Printf("no .hatch.yml for %s#%d — falling back to single Dockerfile", ref.Repo, ref.PR)
	}

	if err := d.deployCompose(ctx, ref, spec, d.app); err != nil {
		log.Printf("deploy failed %s#%d: %v", ref.Repo, ref.PR, err)
		d.finishDockerDeploy(ctx, ref, "failed", "")
		return
	}

	log.Printf("deploy ok: %s#%d → %s", ref.Repo, ref.PR, publicURL)
	d.finishDockerDeploy(ctx, ref, "running", publicURL)
	go d.healthCheckAfterDeploy(ref, publicURL)
}

func (d *Deployer) finishDockerDeploy(ctx context.Context, ref PreviewRef, status, publicURL string) {
	finalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	d.setStatus(finalCtx, ref, status, publicURL)
}

func (d *Deployer) Destroy(ref PreviewRef) error {
	lock := d.acquireLock(ref.Repo, ref.PR)
	lock.Lock()
	defer func() {
		lock.Unlock()
		d.releaseLock(ref.Repo, ref.PR)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Minute)
	defer cancel()
	if err := d.releaseDockerStack(ctx, ref); err != nil {
		return err
	}
	log.Printf("preview destroyed %s#%d", ref.Repo, ref.PR)
	d.setStatus(ctx, ref, "closed", "")
	return nil
}

// pruneOldImagesForStack prunes outdated tags for every service in the spec
// that has a build context. Services running from a pulled image are left
// untouched.
func (d *Deployer) pruneOldImagesForStack(ctx context.Context, slug string, pr int, sha string, spec *ComposeSpec) error {
	current := make(map[string]bool)
	for name, svc := range spec.Services {
		if svc != nil && strings.TrimSpace(svc.Build) != "" {
			current[buildTag(slug, pr, name, sha)] = true
		}
	}
	return d.pruneImagesByPrefix(ctx, composeContainerName(slug, pr, ""), current)
}

func (d *Deployer) releaseDockerStack(ctx context.Context, ref PreviewRef) error {
	if err := d.destroyStack(ctx, ref.Repo, ref.PR); err != nil {
		return err
	}
	return d.pruneImagesByPrefix(ctx, composeContainerName(dockerRepoSlug(ref.Repo), ref.PR, ""), nil)
}

func (d *Deployer) build(ctx context.Context, repo string, pr int, sha, service, tag, dockerfile string, installationID int64) error {
	// For private repos, embed the installation token in the clone URL so
	// the Docker daemon can fetch the tree without prompting.
	// Public repos still work with the plain URL.
	authPrefix := ""
	if d.app != nil && installationID != 0 {
		if tok, err := d.app.repositoryReadToken(ctx, installationID, repo); err == nil {
			authPrefix = "x-access-token:" + tok + "@"
		} else {
			log.Printf("build %s: installation token unavailable, trying unauth clone: %v", repo, err)
		}
	}
	remote := fmt.Sprintf("https://%sgithub.com/%s.git#%s", authPrefix, repo, sha)
	q := url.Values{}
	q.Set("remote", remote)
	q.Set("t", tag)
	q.Set("q", "1")
	q.Set("forcerm", "1")
	q.Set("version", "2") // BuildKit: required for Docker 29+ containerd snapshotter and --mount=type=cache syntax
	if dockerfile != "" {
		q.Set("dockerfile", dockerfile)
	}

	// Optional gRPC session. When enabled, BuildKit can resolve secrets via
	// --mount=type=secret and stream a richer trace. Layer cache invalidation
	// is unchanged: BuildKit still derives layer keys from the build context
	// content, so a lockfile or source change still busts the relevant
	// layer. Cache mounts (RUN --mount=type=cache,target=...) live outside
	// the layer cache and only persist package download state, never install
	// results — they cannot serve a stale binary across builds.
	//
	// nocache=1 is intentionally NOT set:
	//   - When the session is OFF the legacy behaviour is preserved by the
	//     fact that base images are pre-pulled and BuildKit still hashes by
	//     content. Cross-PR layer reuse is desirable for speed and the per-
	//     PR tag (buildTag) keeps images isolated for cleanup.
	//   - When the session is ON we want layer cache reuse so npm/pip/gem
	//     reinstall steps actually skip on unchanged lockfiles.
	var stopSession func()
	if buildKitSessionEnabled() {
		secrets := loadBuildSecretsForRepo(repo)
		sess, sessID, sessErr := newBuildSession(ctx, secrets)
		if sessErr != nil {
			log.Printf("buildkit session %s: %v (falling back to no-session build)", repo, sessErr)
		} else {
			stop, runErr := runBuildSession(ctx, sess, dockerSocketPath)
			if runErr != nil {
				log.Printf("buildkit session run %s: %v (falling back)", repo, runErr)
				_ = sess.Close()
			} else {
				stopSession = stop
				q.Set("session", sessID)
				if len(secrets) > 0 {
					log.Printf("buildkit session %s: id=%s with %d build secret(s)", repo, sessID, len(secrets))
				} else {
					log.Printf("buildkit session %s: id=%s (no build secrets)", repo, sessID)
				}
			}
		}
	} else {
		// Legacy behaviour: no cross-build layer cache, no cache mounts —
		// keeps the historic correctness story that predates the session
		// work. Set nocache=1 to mirror the pre-flag default.
		q.Set("nocache", "1")
	}
	if stopSession != nil {
		defer stopSession()
	}

	// Insert a build_logs row upfront so the dashboard can show "running"
	// status and stream output as it arrives. Best-effort — failures here
	// don't block the build.
	var logID int64
	if d.pool != nil {
		_ = d.pool.QueryRow(ctx,
			`INSERT INTO build_logs (repo_full_name, pr_number, commit_sha, service, status)
			 VALUES ($1,$2,$3,$4,'running') RETURNING id`,
			repo, pr, sha, service,
		).Scan(&logID)
	}

	req, err := http.NewRequestWithContext(ctx, "POST",
		d.dockerURL("/build?"+q.Encode()),
		bytes.NewReader(nil))
	if err != nil {
		d.finishBuildLog(ctx, logID, "", "failed", err.Error())
		return err
	}
	req.Header.Set("Content-Type", "application/tar")

	resp, err := d.http.Do(req)
	if err != nil {
		err = fmt.Errorf("build request: %w", scrubToken(err))
		d.finishBuildLog(ctx, logID, "", "failed", err.Error())
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		msg := truncateTail(scrubString(string(body)), 800)
		d.finishBuildLog(ctx, logID, msg, "failed", msg)
		return fmt.Errorf("build http %d: %s", resp.StatusCode, msg)
	}

	// Stream the build output line by line. Each line is a JSON object; we
	// extract the human-readable fields (stream/error) and best-effort
	// buildkit vertex names. Raw bytes are retained so the dashboard can
	// show everything even if parsing misses something.
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var pretty strings.Builder
	var streamErr string
	var lastFlush time.Time
	for scanner.Scan() {
		line := scanner.Bytes()
		extractBuildLine(line, &pretty, &streamErr)
		// Periodic flush so the dashboard sees live progress.
		if d.pool != nil && logID > 0 && time.Since(lastFlush) > 1500*time.Millisecond {
			_, _ = d.pool.Exec(ctx,
				`UPDATE build_logs SET raw_output=$1 WHERE id=$2`,
				scrubString(pretty.String()), logID,
			)
			lastFlush = time.Now()
		}
	}
	if err := scanner.Err(); err != nil {
		streamErr = fmt.Sprintf("scan build stream: %v", err)
	}

	finalStatus := "success"
	if streamErr != "" {
		finalStatus = "failed"
	}
	d.finishBuildLog(ctx, logID, pretty.String(), finalStatus, streamErr)

	if streamErr != "" {
		return fmt.Errorf("build stream error: %s", truncateTail(scrubString(streamErr), 1200))
	}
	return nil
}

// finishBuildLog marks a build_logs row completed. Best-effort; errors
// are logged but never propagated — persistence must not break the build.
func (d *Deployer) finishBuildLog(ctx context.Context, id int64, output, status, errMsg string) {
	if d.pool == nil || id == 0 {
		return
	}
	// Use a background ctx so failed ctx cancellations from the outer
	// request don't leave a "running" row hanging forever.
	bgCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var errPtr any
	if errMsg != "" {
		errPtr = scrubString(errMsg)
	}
	_, err := d.pool.Exec(bgCtx,
		`UPDATE build_logs
		   SET raw_output=$1, status=$2, error=$3, completed_at=NOW()
		 WHERE id=$4`,
		scrubString(output), status, errPtr, id,
	)
	if err != nil {
		log.Printf("finish build log %d: %v", id, err)
	}
	_ = ctx
}

// extractBuildLine parses a single Docker /build stream JSON line and
// appends any human-readable content to pretty. Captures error text in
// streamErr for the first fatal line seen.
func extractBuildLine(line []byte, pretty *strings.Builder, streamErr *string) {
	var obj map[string]any
	if err := json.Unmarshal(line, &obj); err != nil {
		pretty.Write(line)
		pretty.WriteByte('\n')
		return
	}
	if s, _ := obj["stream"].(string); s != "" {
		pretty.WriteString(s)
	}
	if s, _ := obj["status"].(string); s != "" {
		pretty.WriteString(s)
		pretty.WriteByte('\n')
	}
	if e, _ := obj["error"].(string); e != "" {
		if *streamErr == "" {
			*streamErr = e
		}
		pretty.WriteString("\n[ERROR] ")
		pretty.WriteString(e)
		pretty.WriteByte('\n')
	}
	// Best-effort buildkit vertex extraction: the base64 aux blob is a
	// protobuf, but step names appear inline as readable substrings. We
	// scan for runs of printable bytes starting with "[" or capital/lower
	// letters that look like "[internal] load ..." or "[build x/y] ...".
	if auxS, _ := obj["aux"].(string); auxS != "" && obj["id"] == "moby.buildkit.trace" {
		if raw, err := base64DecodeLoose(auxS); err == nil {
			for _, frag := range readableFragments(raw) {
				pretty.WriteString(frag)
				pretty.WriteByte('\n')
			}
		}
	}
}

// base64DecodeLoose tolerates padding variants that Docker occasionally
// emits. Returns an error only if the input is complete garbage.
func base64DecodeLoose(s string) ([]byte, error) {
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

// readableFragments pulls out human-readable substrings (>=12 chars) from
// a protobuf payload. Used to surface buildkit vertex names without a
// full proto dependency. Filters to fragments that look like step names.
func readableFragments(b []byte) []string {
	var out []string
	start := -1
	emit := func(end int) {
		if start < 0 || end-start < 12 {
			start = -1
			return
		}
		frag := string(b[start:end])
		// Keep if it looks like a step name: starts with [ or capital or
		// contains "load"/"RUN"/"COPY"/"FROM".
		if strings.HasPrefix(frag, "[") ||
			strings.Contains(frag, " load ") ||
			strings.Contains(frag, "RUN ") ||
			strings.Contains(frag, "COPY ") ||
			strings.Contains(frag, "FROM ") ||
			strings.Contains(frag, "resolve image") ||
			strings.Contains(frag, "docker-image://") {
			out = append(out, frag)
		}
		start = -1
	}
	for i, c := range b {
		printable := c >= 0x20 && c < 0x7f
		if printable {
			if start < 0 {
				start = i
			}
		} else {
			emit(i)
		}
	}
	emit(len(b))
	return out
}

// scrubToken redacts GitHub credentials from error strings so tokens never
// leak into logs. Handles:
//   - plain clone URLs:      x-access-token:ghs_XXX@github.com
//   - URL-encoded URLs:      x-access-token%3Aghs_XXX%40github.com
//     (Go's http.Client surfaces this form when wrapping errors)
//   - raw token tokens in prose: ghs_XXX, ghu_XXX, gho_XXX, github_pat_XXX
var scrubREs = []*regexp.Regexp{
	regexp.MustCompile(`x-access-token[:%]3?[Aa]?[^@%]+(?:@|%40)`),
	regexp.MustCompile(`ghs_[A-Za-z0-9_.-]{16,}`),
	regexp.MustCompile(`gh[puo]_[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),
}

func scrubToken(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(scrubString(err.Error()))
}

func scrubString(s string) string {
	for _, re := range scrubREs {
		s = re.ReplaceAllString(s, "REDACTED")
	}
	return s
}

// truncateTail keeps the last n chars — Docker build errors are typically
// at the END of the stream, not the beginning.
func truncateTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

// restartPolicy is the Docker HostConfig.RestartPolicy shape used by the
// compose-aware create path in deploy_compose.go.
type restartPolicy struct {
	Name string `json:"Name"`
}

type dockerImageInfo struct {
	ID     string `json:"Id"`
	Config struct {
		ExposedPorts map[string]struct{} `json:"ExposedPorts"`
		Labels       map[string]string   `json:"Labels"`
		Volumes      map[string]struct{} `json:"Volumes"`
	} `json:"Config"`
}

func (d *Deployer) inspectDockerImage(ctx context.Context, ref string) (*dockerImageInfo, error) {
	req, err := http.NewRequestWithContext(ctx, "GET",
		d.dockerURL("/images/"+url.PathEscape(ref)+"/json"), nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("inspect image HTTP %d", resp.StatusCode)
	}
	var info dockerImageInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return nil, err
	}
	if !buildDigestPattern.MatchString(info.ID) {
		return nil, errors.New("Docker did not return an immutable image ID")
	}
	return &info, nil
}

func (d *Deployer) remove(ctx context.Context, name string) error {
	req, err := http.NewRequestWithContext(ctx, "DELETE",
		d.dockerURL("/containers/"+url.PathEscape(name)+"?force=1&v=1"), nil)
	if err != nil {
		return err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 || resp.StatusCode < 400 {
		return nil
	}
	b, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("remove http %d: %s", resp.StatusCode, truncate(string(b), 200))
}

// healthCheckAfterDeploy probes the public URL for up to 60s after a
// preview is marked "running". If nothing responds, the preview is
// transitioned to "failed" — the dashboard then surfaces the crashloop
// instead of showing a misleading "running" state. A non-5xx response
// counts as healthy (401/404/301 still prove the app bound its port).
func (d *Deployer) healthCheckAfterDeploy(ref PreviewRef, publicURL string) {
	if publicURL == "" {
		return
	}
	time.Sleep(3 * time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 70*time.Second)
	defer cancel()

	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if d.probeURL(ctx, publicURL) {
			log.Printf("healthcheck %s#%d: %s responded OK", ref.Repo, ref.PR, publicURL)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}

	// Guarded UPDATE: transition only from running → failed. Avoids
	// clobbering a concurrent Destroy() or a fresh redeploy that already
	// moved the row back to "building".
	markCtx, markCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer markCancel()
	tag, err := d.pool.Exec(markCtx,
		`UPDATE previews SET status='failed', updated_at=NOW()
		 WHERE repo_full_name=$1 AND pr_number=$2 AND status='running'`,
		ref.Repo, ref.PR)
	if err != nil {
		log.Printf("healthcheck mark failed %s#%d: %v", ref.Repo, ref.PR, err)
		return
	}
	if tag.RowsAffected() > 0 {
		log.Printf("healthcheck %s#%d: no HTTP response within 60s, marked failed", ref.Repo, ref.PR)
		if d.notifier != nil {
			d.notifier.OnStatusChange(markCtx, ref, "failed", publicURL)
		}
	}
}

func (d *Deployer) probeURL(ctx context.Context, url string) bool {
	reqCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := d.httpExt.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode < 500
}

func (d *Deployer) setStatus(ctx context.Context, ref PreviewRef, status, publicURL string) {
	var err error
	if publicURL == "" {
		_, err = d.pool.Exec(ctx,
			`UPDATE previews SET status=$1, updated_at=NOW() WHERE repo_full_name=$2 AND pr_number=$3`,
			status, ref.Repo, ref.PR)
	} else {
		_, err = d.pool.Exec(ctx,
			`UPDATE previews SET status=$1, url=$2, updated_at=NOW() WHERE repo_full_name=$3 AND pr_number=$4`,
			status, publicURL, ref.Repo, ref.PR)
	}
	if err != nil {
		log.Printf("setStatus: %v", err)
	}
	if d.notifier != nil {
		d.notifier.OnStatusChange(ctx, ref, status, publicURL)
	}
}

var slugRE = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(s string) string {
	s = strings.ToLower(s)
	s = slugRE.ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}

// pruneImagesByPrefix removes matching tags that the current preview does not
// need. Docker preserves images with remaining references.
func (d *Deployer) pruneImagesByPrefix(ctx context.Context, prefix string, keep map[string]bool) error {
	req, err := http.NewRequestWithContext(ctx, "GET",
		d.dockerURL("/images/json?all=0"), nil)
	if err != nil {
		return fmt.Errorf("prune list req: %w", err)
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return fmt.Errorf("prune list do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("prune list http %d: %s", resp.StatusCode, truncate(string(b), 200))
	}

	var images []struct {
		ID       string   `json:"Id"`
		RepoTags []string `json:"RepoTags"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&images); err != nil {
		return fmt.Errorf("prune list decode: %w", err)
	}

	var failed error
	for _, img := range images {
		for _, tag := range img.RepoTags {
			if !strings.HasPrefix(tag, prefix) || keep[tag] {
				continue
			}
			if err := d.removeImage(ctx, tag); err != nil {
				failed = errors.Join(failed, fmt.Errorf("prune image %s: %w", tag, err))
			} else {
				log.Printf("pruned image %s", tag)
			}
		}
	}
	return failed
}

func (d *Deployer) removeImage(ctx context.Context, ref string) error {
	req, err := http.NewRequestWithContext(ctx, "DELETE",
		d.dockerURL("/images/"+url.PathEscape(ref)+"?force=0&noprune=0"), nil)
	if err != nil {
		return fmt.Errorf("remove image req: %w", err)
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return fmt.Errorf("remove image do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		// Image in use by a running container — expected for the current tag.
		return nil
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode < 400 {
		return nil
	}
	b, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("remove image http %d: %s", resp.StatusCode, truncate(string(b), 200))
}

// previewStore is the narrow DB contract used by reconciliation and the TTL
// reaper. It lets tests swap in an in-memory fake without spinning up
// Postgres or mocking pgx internals.
type previewStore interface {
	activePreviewKeys(ctx context.Context) (map[previewLocator]bool, error)
	zombieCandidates(ctx context.Context) ([]previewLocator, error)
	markFailed(ctx context.Context, repo string, pr int) error
	expiredCandidates(ctx context.Context, cutoff time.Time) ([]previewExpiry, error)
	stillExpired(ctx context.Context, ref PreviewRef, cutoff time.Time) (bool, error)
	markExpired(ctx context.Context, ref PreviewRef, cutoff time.Time) (bool, error)
}

type previewLocator struct {
	repo string
	pr   int
}

type previewExpiry struct {
	ref    PreviewRef
	failed bool
}

// pgxStore adapts a *pgxpool.Pool to previewStore.
type pgxStore struct {
	pool          *pgxpool.Pool
	includeFailed bool
}

func (s *pgxStore) activePreviewKeys(ctx context.Context) (map[previewLocator]bool, error) {
	return loadActivePreviewKeys(ctx, s.pool)
}

func (s *pgxStore) zombieCandidates(ctx context.Context) ([]previewLocator, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT repo_full_name, pr_number
		FROM previews
		WHERE status IN ('running','building','pending')
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []previewLocator
	for rows.Next() {
		var l previewLocator
		if err := rows.Scan(&l.repo, &l.pr); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *pgxStore) markFailed(ctx context.Context, repo string, pr int) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE previews SET status='failed', updated_at=NOW() WHERE repo_full_name=$1 AND pr_number=$2`,
		repo, pr)
	return err
}

func (s *pgxStore) expiredCandidates(ctx context.Context, cutoff time.Time) ([]previewExpiry, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT repo_full_name, pr_number, branch, commit_sha,
		       COALESCE(installation_id, 0), COALESCE(comment_id, 0), status!='running'
		FROM previews
		WHERE (status='running' OR ($2 AND status IN ('failed','building'))) AND updated_at < $1
	`, cutoff, s.includeFailed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []previewExpiry
	for rows.Next() {
		var candidate previewExpiry
		ref := &candidate.ref
		if err := rows.Scan(&ref.Repo, &ref.PR, &ref.Branch, &ref.SHA, &ref.InstallationID, &ref.CommentID, &candidate.failed); err != nil {
			return nil, err
		}
		out = append(out, candidate)
	}
	return out, rows.Err()
}

// GitHub can change a repository's capitalization without changing its Docker
// identity. Only the latest active row for that identity can drive cleanup.
const dockerExpiryFilter = `
	p.repo_full_name=$1 AND p.pr_number=$2 AND p.commit_sha=$3
	AND p.status IN ('running','failed','building') AND p.updated_at<$4
	AND NOT EXISTS (
		SELECT 1 FROM previews newer
		WHERE LOWER(newer.repo_full_name)=LOWER(p.repo_full_name) AND newer.pr_number=p.pr_number
		AND newer.status IN ('running','building','pending','failed')
		AND (newer.updated_at, newer.repo_full_name) > (p.updated_at, p.repo_full_name)
	)`

func (s *pgxStore) stillExpired(ctx context.Context, ref PreviewRef, cutoff time.Time) (bool, error) {
	var eligible bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM previews p WHERE `+dockerExpiryFilter+`)`,
		ref.Repo, ref.PR, ref.SHA, cutoff).Scan(&eligible)
	return eligible, err
}

func (s *pgxStore) markExpired(ctx context.Context, ref PreviewRef, cutoff time.Time) (bool, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE previews p SET status='expired', updated_at=NOW() WHERE `+dockerExpiryFilter,
		ref.Repo, ref.PR, ref.SHA, cutoff)
	return tag.RowsAffected() > 0, err
}

// Reconcile aligns Docker containers labelled hatch.managed=true with the
// previews table. Orphan containers (no DB row with an active status) are
// destroyed. Zombie DB rows (status=running/building/pending but the
// container vanished) are flipped to failed. Best-effort: each error is
// logged and does not abort the reconciliation.
func (d *Deployer) Reconcile(ctx context.Context, pool *pgxpool.Pool) error {
	if d.kube != nil {
		return d.reconcileKube(ctx)
	}
	// Docker deploy goroutines cannot survive a coordinator restart. The
	// orphan pass can reclaim their reservations before accepting new work.
	if _, err := pool.Exec(ctx, `UPDATE previews SET status='failed', updated_at=NOW() WHERE status='building'`); err != nil {
		return fmt.Errorf("recover interrupted Docker previews: %w", err)
	}
	return d.reconcileWithStore(ctx, &pgxStore{pool: pool})
}

func (d *Deployer) reconcileWithStore(ctx context.Context, store previewStore) error {
	removedContainers, err := d.reconcileOrphanContainers(ctx, store)
	if err != nil {
		log.Printf("reconcile orphan containers: %v", err)
	}
	markedZombies, err := d.reconcileZombiePreviews(ctx, store)
	if err != nil {
		log.Printf("reconcile zombie previews: %v", err)
	}
	log.Printf("reconciled: removed %d orphan containers, marked %d zombie previews as failed",
		removedContainers, markedZombies)
	return nil
}

func (d *Deployer) reconcileOrphanContainers(ctx context.Context, store previewStore) (int, error) {
	containers, err := d.listManagedContainers(ctx, 0)
	if err != nil {
		return 0, err
	}

	activeKeys, err := store.activePreviewKeys(ctx)
	if err != nil {
		return 0, fmt.Errorf("load active previews: %w", err)
	}

	removed := 0
	for _, c := range containers {
		key, ok := dockerPreviewOwner(c.Labels)
		if c.ID == "" || !ok || activeKeys[key] {
			continue
		}
		if err := d.remove(ctx, c.ID); err != nil {
			log.Printf("reconcile remove %s: %v", c.ID, err)
			continue
		}
		removed++
		log.Printf("reconciled: removed orphan container %s", c.ID)
	}
	// An interrupted deploy can leave only its network reservation behind.
	networks, err := d.listDockerPreviewNetworks(ctx)
	if err != nil {
		return removed, err
	}
	for _, network := range networks {
		key, ok := dockerPreviewOwner(network.Labels)
		if !ok || activeKeys[key] || network.Name != networkName(dockerRepoSlug(key.repo), key.pr) {
			continue
		}
		if err := d.removePreviewNetwork(ctx, key.repo, key.pr); err != nil {
			log.Printf("reconcile remove network %s#%d: %v", key.repo, key.pr, err)
			continue
		}
		if err := d.pruneImagesByPrefix(ctx, composeContainerName(dockerRepoSlug(key.repo), key.pr, ""), nil); err != nil {
			log.Printf("reconcile prune images %s#%d: %v", key.repo, key.pr, err)
		}
	}
	return removed, nil
}

func loadActivePreviewKeys(ctx context.Context, pool *pgxpool.Pool) (map[previewLocator]bool, error) {
	rows, err := pool.Query(ctx,
		`SELECT repo_full_name, pr_number FROM previews WHERE status IN ('running','building','pending')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[previewLocator]bool)
	for rows.Next() {
		var repo string
		var pr int
		if err := rows.Scan(&repo, &pr); err != nil {
			return nil, err
		}
		out[previewLocator{repo: strings.ToLower(repo), pr: pr}] = true
	}
	return out, rows.Err()
}

func (d *Deployer) reconcileZombiePreviews(ctx context.Context, store previewStore) (int, error) {
	list, err := store.zombieCandidates(ctx)
	if err != nil {
		return 0, fmt.Errorf("query zombies: %w", err)
	}

	marked := 0
	for _, p := range list {
		stack, err := d.listStackContainers(ctx, p.repo, p.pr)
		if err != nil {
			log.Printf("reconcile list containers for %s#%d: %v", p.repo, p.pr, err)
			continue
		}
		if len(stack) > 0 {
			continue
		}
		if err := store.markFailed(ctx, p.repo, p.pr); err != nil {
			log.Printf("reconcile mark failed %s#%d: %v", p.repo, p.pr, err)
			continue
		}
		marked++
		log.Printf("reconciled: marked zombie preview %s#%d as failed", p.repo, p.pr)
	}
	return marked, nil
}

// StartTTLReaper launches a goroutine that periodically expires inactive
// running previews. It returns immediately; the goroutine shuts down when
// ctx is cancelled.
func (d *Deployer) StartTTLReaper(ctx context.Context, pool *pgxpool.Pool, ttl, interval time.Duration) {
	d.startTTLReaperWithStore(ctx, &pgxStore{pool: pool, includeFailed: d.kube == nil}, ttl, interval)
}

func (d *Deployer) startTTLReaperWithStore(ctx context.Context, store previewStore, ttl, interval time.Duration) {
	if ttl <= 0 || interval <= 0 {
		log.Printf("ttl reaper disabled (ttl=%s interval=%s)", ttl, interval)
		return
	}
	go func() {
		log.Printf("ttl reaper started (ttl=%s interval=%s)", ttl, interval)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		// Run one pass immediately so a freshly-booted server honors TTL
		// without waiting a full interval.
		d.reapOnce(ctx, store, ttl)
		for {
			select {
			case <-ctx.Done():
				log.Printf("ttl reaper stopped")
				return
			case <-ticker.C:
				d.reapOnce(ctx, store, ttl)
			}
		}
	}()
}

func (d *Deployer) reapOnce(ctx context.Context, store previewStore, ttl time.Duration) {
	passCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	cutoff := time.Now().Add(-ttl)
	batch, err := store.expiredCandidates(passCtx, cutoff)
	if err != nil {
		log.Printf("reaper query: %v", err)
		return
	}

	days := int(ttl.Hours() / 24)
	for _, candidate := range batch {
		d.expirePreview(passCtx, store, candidate, cutoff, days)
	}
}

func (d *Deployer) expirePreview(ctx context.Context, store previewStore, candidate previewExpiry, cutoff time.Time, days int) {
	ref := candidate.ref
	if d.kube != nil {
		if err := d.enqueueKubeExpiry(ctx, ref, days); err != nil {
			log.Printf("queue Kubernetes expiry %s#%d: %v", ref.Repo, ref.PR, err)
		}
		return
	}
	lock := d.acquireLock(ref.Repo, ref.PR)
	defer d.releaseLock(ref.Repo, ref.PR)
	if !lock.TryLock() {
		return
	}
	defer lock.Unlock()

	eligible, err := store.stillExpired(ctx, ref, cutoff)
	if err != nil {
		log.Printf("reaper recheck %s#%d: %v", ref.Repo, ref.PR, err)
		return
	}
	if !eligible {
		return
	}
	if err := d.releaseDockerStack(ctx, ref); err != nil {
		log.Printf("reaper destroy stack %s#%d: %v", ref.Repo, ref.PR, err)
		return
	}
	expired, err := store.markExpired(ctx, ref, cutoff)
	if err != nil {
		log.Printf("reaper mark expired %s#%d: %v", ref.Repo, ref.PR, err)
		return
	}
	if !expired {
		return
	}
	log.Printf("reaper: expired preview %s#%d after %dd inactivity", ref.Repo, ref.PR, days)

	if d.notifier == nil || candidate.failed {
		return
	}
	if _, _, ok := splitRepo(ref.Repo); !ok {
		return
	}
	if ref.InstallationID == 0 || ref.CommentID == 0 {
		return
	}
	if setter, ok := d.notifier.(hibernateNotifier); ok {
		setter.OnHibernated(ctx, ref, days)
	}
}

// hibernateNotifier is an optional extension to StatusNotifier so the reaper
// can post a dedicated "hibernated" comment without polluting the main
// status state machine.
type hibernateNotifier interface {
	OnHibernated(ctx context.Context, ref PreviewRef, days int)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
