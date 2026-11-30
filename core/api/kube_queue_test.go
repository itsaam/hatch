package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestKubeQueuePostgreSQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := newTestPostgresPool(t, ctx)
	mustExec := func(pool *pgxpool.Pool, query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, migration := range []string{migrationPreviews, migrationPreviewsComment, migrationKubeOperations, migrationKubeOperationOrder, migrationKubePRSnapshot, migrationKubeGitHubDeliveries, migrationKubeGitHubDeliveryTime, migrationKubeOwnerPreviewOrder} {
		mustExec(pool, migration)
	}
	d, err := NewDeployer(pool, "unused", "hatch.example.org", 1)
	if err != nil {
		t.Fatal(err)
	}
	ref := PreviewRef{Repo: "acme/app", PR: 123, Branch: "fix", SHA: strings.Repeat("a", 40)}
	mustExec(pool, migrationKubeOwnerPreviewCommit)
	mustExec(pool, migrationOwnerPreviewHead)
	mustExec(pool, `UPDATE preview_command_activation SET enabled_at='2026-11-26T00:00:00Z'`)
	mustExec(pool, `INSERT INTO previews (repo_full_name, pr_number, branch, commit_sha, status) VALUES ($1,$2,$3,$4,'pending')`, ref.Repo, ref.PR, ref.Branch, ref.SHA)
	if !d.enqueueKubeOperation(ref, "deploy") {
		t.Fatal("enqueue initial deploy")
	}
	old, err := d.claimKubeOperation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.claimKubeOperation(ctx); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("leased op was claimed again: %v", err)
	}
	if err := d.reconcileKube(ctx); err != nil {
		t.Fatal(err)
	}
	replayed, err := d.claimKubeOperation(ctx)
	if err != nil || replayed.id != old.id {
		t.Fatalf("restart claim = %+v, %v", replayed, err)
	}
	ref.SHA = strings.Repeat("b", 40)
	mustExec(pool, `UPDATE previews SET commit_sha=$1 WHERE repo_full_name=$2 AND pr_number=$3`, ref.SHA, ref.Repo, ref.PR)
	if !d.enqueueKubeOperation(ref, "deploy") {
		t.Fatal("enqueue new deploy")
	}
	d.completeKubeOperation(ctx, old, "failed", "")
	current, err := d.claimKubeOperation(ctx)
	if err != nil || current.id == old.id || current.ref.SHA != ref.SHA {
		t.Fatalf("current claim = %+v, %v", current, err)
	}
	d.releaseKubeOperation(current, 0)
	current, err = d.claimKubeOperation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	url := "https://pr-123-acme-app.hatch.example.org"
	d.completeKubeOperation(ctx, current, "running", url)
	var state, publicURL string
	if err := pool.QueryRow(ctx, `SELECT status,url FROM previews WHERE repo_full_name=$1 AND pr_number=$2`, ref.Repo, ref.PR).Scan(&state, &publicURL); err != nil || state != "running" || publicURL != url {
		t.Fatalf("preview state = %q, %q, %v", state, publicURL, err)
	}
	open := fixturePull(ref, "open")
	closed := fixturePull(ref, "closed")
	reader := func(pr *pullState) pullStateReader {
		return func(context.Context, PreviewRef) (*pullState, error) { return pr, nil }
	}
	submit := func(event PreviewRef, intent kubePullIntent, canonical *pullState) bool {
		t.Helper()
		queued, err := d.queueKubePullRequest(ctx, event, intent, 0, reader(canonical))
		if err != nil && !errors.Is(err, errAwaitingGitHub) {
			t.Fatal(err)
		}
		return queued
	}
	mustClaim := func(kind string) kubeOperation {
		t.Helper()
		job, err := d.claimKubeOperation(ctx)
		if err != nil || job.kind != kind {
			t.Fatalf("expected %s operation, got %+v: %v", kind, job, err)
		}
		return job
	}

	submit(ref, kubePullClosed, closed)
	closing := mustClaim("close")
	if !submit(ref, kubePullChanged, open) {
		t.Fatal("reopen at the same head was not queued")
	}
	d.completeKubeOperation(ctx, closing, "closed", "")
	reopened := mustClaim("deploy")
	if reopened.id == closing.id || reopened.ref.SHA != ref.SHA {
		t.Fatalf("reopen replaced with wrong operation: %+v", reopened)
	}
	if submit(ref, kubePullChanged, open) {
		t.Fatal("redelivery requeued an active deploy")
	}
	upperCaseRef := ref
	upperCaseRef.Repo = strings.ToUpper(ref.Repo)
	if submit(upperCaseRef, kubePullChanged, open) {
		t.Fatal("repository case variation created another preview")
	}
	submit(ref, kubePullClosed, open)
	if err := d.publishCurrentKubeOperation(ctx, reopened, reader(open), func(context.Context) error { return nil }); err != nil {
		t.Fatalf("duplicate or delayed close superseded the active deploy: %v", err)
	}
	if err := d.publishCurrentKubeOperation(ctx, reopened, reader(closed), func(context.Context) error {
		t.Fatal("a closed pull request reached ingress publication")
		return nil
	}); err == nil {
		t.Fatal("expected closed publication to fail")
	}
	publicationState := open
	if err := d.publishCurrentKubeOperation(ctx, reopened, func(context.Context, PreviewRef) (*pullState, error) {
		return publicationState, nil
	}, func(context.Context) error {
		publicationState = closed
		return nil
	}); err == nil {
		t.Fatal("publication did not notice GitHub closing before webhook delivery")
	}
	if err := d.publishCurrentKubeOperation(ctx, reopened, reader(open), func(context.Context) error {
		_, err := d.queueKubePullRequest(ctx, ref, kubePullClosed, 0, reader(closed))
		return err
	}); err == nil {
		t.Fatal("publication did not notice a concurrent close")
	}
	if submit(ref, kubePullRedeploy, closed) {
		t.Fatal("ChatOps requeued a closed PR")
	}
	mustClaim("close")
	staleRef := ref
	staleRef.SHA = strings.Repeat("c", 40)
	if !d.enqueueKubeOperation(staleRef, "close") {
		t.Fatal("stop command rejected a preview from an older commit")
	}

	// Keep A's fresh observation open while another handler receives B.
	// B must not observe GitHub until A's transaction has committed.
	newHead := ref
	newHead.SHA = strings.Repeat("d", 40)
	firstRead := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondRead := make(chan struct{})
	firstDone := make(chan error, 1)
	secondDone := make(chan error, 1)
	go func() {
		_, err := d.queueKubePullRequest(ctx, ref, kubePullChanged, 0, func(ctx context.Context, _ PreviewRef) (*pullState, error) {
			close(firstRead)
			select {
			case <-releaseFirst:
				return open, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		firstDone <- err
	}()
	select {
	case <-firstRead:
	case err := <-firstDone:
		t.Fatalf("first observation failed: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	go func() {
		_, err := d.queueKubePullRequest(ctx, newHead, kubePullChanged, 0, func(context.Context, PreviewRef) (*pullState, error) {
			close(secondRead)
			return fixturePull(newHead, "open"), nil
		})
		secondDone <- err
	}()
	select {
	case <-secondRead:
		close(releaseFirst)
		t.Fatal("concurrent observation bypassed the PR lock")
	case <-time.After(100 * time.Millisecond):
		close(releaseFirst)
	}
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
	if submit(ref, kubePullChanged, fixturePull(newHead, "open")) {
		t.Fatal("late delivery of the old head replaced the latest head")
	}
	if latest := mustClaim("deploy"); latest.ref.SHA != newHead.SHA {
		t.Fatalf("concurrent observations queued the wrong head: %+v", latest)
	}
	if err := d.storeKubeWebhook(ctx, newHead, kubePullChanged, time.Time{}); err != nil {
		t.Fatal(err)
	}
	configurationFailure := errors.New("temporary config read failure")
	if worked, err := d.processKubeWebhook(ctx, commandlessReader(t), func(context.Context, PreviewRef) (bool, error) {
		return false, configurationFailure
	}); !worked || !errors.Is(err, configurationFailure) {
		t.Fatalf("configuration failure was not retried: worked=%v, err=%v", worked, err)
	}
	mustExec(pool, `UPDATE kube_github_deliveries SET available_at=NOW()`)
	if worked, err := d.processKubeWebhook(ctx, commandlessReader(t), func(context.Context, PreviewRef) (bool, error) {
		return false, nil
	}); !worked || err != nil {
		t.Fatalf("manual configuration was not ignored: worked=%v, err=%v", worked, err)
	}
	if err := d.storeKubeWebhook(ctx, newHead, kubePullChanged, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if worked, err := d.processKubeWebhook(ctx, commandlessReader(t), func(context.Context, PreviewRef) (bool, error) {
		return false, errInvalidCompose
	}); !worked || !errors.Is(err, errInvalidCompose) {
		t.Fatalf("invalid config handling: worked=%v, err=%v", worked, err)
	}
	mustExec(pool, `UPDATE kube_github_deliveries SET available_at=NOW()`)
	if worked, err := d.processKubeWebhook(ctx, commandlessReader(t), commandlessPolicy(t)); worked || err != nil {
		t.Fatalf("invalid configuration was retained: worked=%v, err=%v", worked, err)
	}
	if err := d.storeKubeWebhook(ctx, newHead, kubePullClosed, time.Time{}); err != nil {
		t.Fatal(err)
	}
	autoAllowed := func(context.Context, PreviewRef) (bool, error) { return true, nil }
	apiFailure := errors.New("temporarily unavailable")
	if worked, err := d.processKubeWebhook(ctx, func(context.Context, PreviewRef) (*pullState, error) {
		return nil, apiFailure
	}, autoAllowed); !worked || !errors.Is(err, apiFailure) {
		t.Fatalf("failed observation: worked=%v, err=%v", worked, err)
	}
	makeDeliveryReady := func() {
		t.Helper()
		mustExec(pool, `UPDATE kube_github_deliveries SET available_at=NOW()`)
	}
	makeDeliveryReady()
	mustExec(pool, `UPDATE kube_github_deliveries SET mismatches=5`)
	if worked, err := d.processKubeWebhook(ctx, reader(fixturePull(newHead, "open")), autoAllowed); !worked || err != nil {
		t.Fatalf("inconclusive observation: worked=%v, err=%v", worked, err)
	}
	makeDeliveryReady()
	if worked, err := d.processKubeWebhook(ctx, func(ctx context.Context, _ PreviewRef) (*pullState, error) {
		return fixturePull(newHead, "closed"), d.storeKubeWebhook(ctx, newHead, kubePullClosed, time.Time{})
	}, autoAllowed); !worked || err != nil {
		t.Fatalf("closure retry: worked=%v, err=%v", worked, err)
	}
	mustClaim("close")
	if worked, err := d.processKubeWebhook(ctx, reader(fixturePull(newHead, "closed")), autoAllowed); !worked || err != nil {
		t.Fatalf("replacement signal was lost during processing: worked=%v, err=%v", worked, err)
	}
	closedAt := time.Now().UTC().Truncate(time.Second)
	if err := d.storeKubeWebhook(ctx, newHead, kubePullClosed, closedAt); err != nil {
		t.Fatal(err)
	}
	laterOpen := fixturePull(newHead, "open")
	laterOpen.UpdatedAt = closedAt.Add(time.Second)
	if worked, err := d.processKubeWebhook(ctx, reader(laterOpen), autoAllowed); !worked || err != nil {
		t.Fatalf("superseded close handling: worked=%v, err=%v", worked, err)
	}
	makeDeliveryReady()
	if worked, err := d.processKubeWebhook(ctx, commandlessReader(t), commandlessPolicy(t)); worked || err != nil {
		t.Fatalf("superseded close was retained: worked=%v, err=%v", worked, err)
	}

	commandReader := reader(fixturePull(newHead, "open"))
	if queued, err := d.queueKubeObservedPullRequest(ctx, ref, kubePullRedeploy, 124, ref.SHA, nil, commandReader); queued || !errors.Is(err, errStaleOwnerApproval) {
		t.Fatalf("command for an old head queued a build: queued=%v, err=%v", queued, err)
	}
	if queued, err := d.queueKubePullRequest(ctx, newHead, kubePullRedeploy, 124, commandReader); queued || err != nil {
		t.Fatalf("redelivery of an old command queued the new head: queued=%v, err=%v", queued, err)
	}
	if queued, err := d.queueKubePullRequest(ctx, newHead, kubePullRedeploy, 125, commandReader); !queued || err != nil {
		t.Fatalf("deploy command: queued=%v, err=%v", queued, err)
	}
	mustClaim("deploy")
	if queued, err := d.queueKubeStopCommand(ctx, newHead, 126); !queued || err != nil {
		t.Fatalf("stop command: queued=%v, err=%v", queued, err)
	}
	if queued, err := d.queueKubePullRequest(ctx, newHead, kubePullRedeploy, 125, commandReader); queued || err != nil {
		t.Fatalf("redelivery replaced stop: queued=%v, err=%v", queued, err)
	}
	mustClaim("close")
	if queued, err := d.queueKubePullRequest(ctx, newHead, kubePullRedeploy, 127, commandReader); !queued || err != nil {
		t.Fatalf("new deploy command: queued=%v, err=%v", queued, err)
	}
	if queued, err := d.queueKubeStopCommand(ctx, newHead, 126); queued || err != nil {
		t.Fatalf("redelivery replaced deploy: queued=%v, err=%v", queued, err)
	}
	mustClaim("deploy")

	testOwnerWebhookEnqueue(t, d)
	testOwnerCloseOrdering(t, d)

	mustExec(pool, `ALTER TABLE kube_operations ADD CHECK (repo_full_name <> 'acme/app' OR operation <> 'close')`)
	if _, err := d.queueKubePullRequest(ctx, newHead, kubePullClosed, 0, reader(fixturePull(newHead, "closed"))); err == nil {
		t.Fatal("expected the queue write to fail")
	}
	if err := pool.QueryRow(ctx, `SELECT status FROM previews WHERE repo_full_name=$1 AND pr_number=$2`, ref.Repo, ref.PR).Scan(&state); err != nil || state != "pending" {
		t.Fatalf("failed enqueue changed the preview state to %q, %v", state, err)
	}

}

func testOwnerWebhookEnqueue(t *testing.T, d *Deployer) {
	const sha = "f2daa6382a9064a8c1086b5f669f113eb84cf719"
	const previous = "a7cafdd5af8e7ccbf70b1efdb9d5f85a06bcc796"
	const unrelated = "3a8a5f897671eb8bacc2d2b46fc2649e37013bea"
	d.kube = &kubeRuntime{}
	for i, tc := range []struct {
		repo, author, command, wantSHA string
	}{
		{"solo", "itsaam", "@hatchpr preview", sha},
		{"shared", "collaborator", "@hatchpr preview " + sha, sha},
		{"previous", "collaborator", "@hatchpr preview " + previous, previous},
		{"reopened", "collaborator", "@hatchpr preview", ""},
		{"unrelated", "itsaam", "@hatchpr preview " + unrelated, ""},
		{"before-activation", "itsaam", "@hatchpr preview", ""},
		{"observed-event", "itsaam", "@hatchpr preview", sha},
		{"unobserved", "itsaam", "@hatchpr preview", ""},
		{"new-head", "itsaam", "@hatchpr preview", ""},
		{"same-second", "itsaam", "@hatchpr preview", ""},
		{"late-delivery", "itsaam", "@hatchpr preview", ""},
		{"in-flight-head", "itsaam", "@hatchpr preview", ""},
		{"docker-stale", "itsaam", "@hatchpr preview " + sha, ""},
	} {
		t.Run(tc.repo, func(t *testing.T) {
			fullName := "itsaam/" + tc.repo
			if tc.repo == "docker-stale" {
				testRuntime := d.kube
				d.kube = nil
				defer func() { d.kube = testRuntime }()
			}
			closeDuringRead := make(chan time.Time, 1)
			headChanged := make(chan struct{})
			baseChanged := make(chan struct{})
			reopenDuringLookup := make(chan struct{}, 1)
			replyUnavailable := make(chan struct{}, 1)
			retryReply := tc.repo == "unobserved" || tc.repo == "docker-stale"
			if retryReply {
				replyUnavailable <- struct{}{}
			}
			changeDuringRead := make(chan struct{}, 1)
			if tc.repo == "in-flight-head" {
				changeDuringRead <- struct{}{}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/" + fullName + "/pulls/42":
					head := sha
					select {
					case <-changeDuringRead:
						head = previous
						ref := PreviewRef{Repo: fullName, PR: 42, Branch: "test", SHA: sha, InstallationID: 123}
						eventAt := time.Now().UTC().Truncate(time.Second).Add(-time.Second)
						if err := recordOwnerPreviewHead(r.Context(), d.pool, ref, eventAt, false, nil); err != nil {
							t.Error(err)
							w.WriteHeader(http.StatusInternalServerError)
							return
						}
					default:
					}
					fmt.Fprintf(w, `{"state":"open","user":{"login":%q},"head":{"sha":%q,"ref":"test","repo":{"full_name":%q}}}`, tc.author, head, fullName)
				case "/graphql":
					var request struct{ Query string }
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					select {
					case closedAt := <-closeDuringRead:
						ref := PreviewRef{Repo: fullName, PR: 42, SHA: sha, InstallationID: 123}
						if err := d.storeKubeWebhook(r.Context(), ref, kubePullClosed, closedAt); err != nil {
							t.Error(err)
							w.WriteHeader(http.StatusInternalServerError)
							return
						}
					default:
					}
					events := "[]"
					if tc.repo == "reopened" || tc.repo == "docker-stale" {
						events = `[{"createdAt":"2026-11-27T00:01:00Z"}]`
					}
					if strings.Contains(request.Query, "commits(last:") {
						select {
						case <-reopenDuringLookup:
							events = `[{"createdAt":"2026-11-27T00:01:00Z"}]`
						default:
						}
					}
					head := sha
					select {
					case <-headChanged:
						head = unrelated
					default:
					}
					commits := fmt.Sprintf(`[{"commit":{"oid":%q}},{"commit":{"oid":%q}}]`, previous, sha)
					select {
					case <-baseChanged:
						commits = fmt.Sprintf(`[{"commit":{"oid":%q}}]`, sha)
					default:
					}
					fmt.Fprintf(w, `{"data":{"repository":{"pullRequest":{"state":"OPEN","headRefName":"test","headRefOid":%q,
						"headRepository":{"nameWithOwner":%q},"timelineItems":{"nodes":%s},
						"commits":{"nodes":%s,"pageInfo":{"hasPreviousPage":false}}}}}}`, head, fullName, events, commits)
				case "/repos/" + fullName + "/issues/42/comments":
					select {
					case <-replyUnavailable:
						w.WriteHeader(http.StatusBadGateway)
						return
					default:
					}
					w.WriteHeader(http.StatusCreated)
					io.WriteString(w, `{"id":123}`)
				default:
					t.Errorf("unexpected GitHub request to %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			app := newTestAppClient(t)
			app.baseURL = server.URL
			app.tokens[123] = cachedToken{token: "test-token", expiresAt: time.Now().Add(time.Hour)}
			d.SetAppClient(app)
			secret := []byte("testsecret")
			h := githubWebhookHandler(d.pool, secret, d, app, parseAllowedOwners("itsaam"), "hatchpr", true)
			createdAt := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
			if tc.repo == "before-activation" {
				createdAt = createdAt.AddDate(0, 0, -2)
			}
			postHead := func(head string, at time.Time) {
				t.Helper()
				event := fmt.Sprintf(`{"action":"synchronize","number":42,"installation":{"id":123},"repository":{"full_name":%q},
					"pull_request":{"updated_at":%q,"head":{"sha":%q,"ref":"test","repo":{"full_name":%q}}}}`,
					fullName, at.Format(time.RFC3339), head, fullName)
				resp := postWebhook(t, h, secret, []byte(event))
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("head observation status = %d, want 200", resp.StatusCode)
				}
			}
			switch tc.repo {
			case "observed-event":
				createdAt = time.Now().UTC().Truncate(time.Second).Add(15 * time.Second)
				postHead(sha, createdAt.Add(-time.Second))
			case "late-delivery":
				createdAt = time.Now().UTC().Truncate(time.Second).Add(-10 * time.Second)
				postHead(previous, createdAt.Add(5*time.Second))
			case "in-flight-head":
				createdAt = time.Now().UTC().Truncate(time.Second).Add(-10 * time.Second)
			case "solo", "reopened", "before-activation", "new-head", "same-second":
				seenAt := createdAt.Add(-time.Second)
				seenSHA := sha
				if tc.repo == "new-head" {
					seenSHA = previous
				}
				if tc.repo == "same-second" {
					seenAt = createdAt
				}
				if _, err := d.pool.Exec(t.Context(), `INSERT INTO owner_preview_heads
					(repo_full_name,pr_number,installation_id,head_ref,head_sha,source_at,observed_at)
					VALUES ($1,42,123,'test',$2,$3,$3)`, fullName, seenSHA, seenAt); err != nil {
					t.Fatal(err)
				}
			}
			postCommand := func(id int, at time.Time, wantStatus int) {
				t.Helper()
				body := fmt.Sprintf(`{
				"action":"created","installation":{"id":123},"repository":{"full_name":%q},
				"issue":{"number":42,"pull_request":{},"user":{"login":%q}},
				"comment":{"id":%d,"body":%q,"created_at":%q,"user":{"login":"itsaam","type":"User"}}
				}`, fullName, tc.author, id, tc.command, at.Format(time.RFC3339))
				req := httptest.NewRequest(http.MethodPost, "/api/github/webhook", strings.NewReader(body))
				req.Header.Set(signatureHeader, signBody(secret, []byte(body)))
				req.Header.Set(eventHeader, "issue_comment")
				rec := httptest.NewRecorder()
				h(rec, req)
				if rec.Code != wantStatus {
					t.Fatalf("status = %d, want %d: %s", rec.Code, wantStatus, rec.Body.String())
				}
			}
			if retryReply {
				postCommand(200+i, createdAt, http.StatusBadGateway)
				postCommand(200+i, createdAt, http.StatusOK)
				var notified bool
				if err := d.pool.QueryRow(t.Context(), `SELECT owner_retry_notified FROM kube_chatops_commands WHERE comment_id=$1`,
					200+i).Scan(&notified); err != nil || !notified {
					t.Fatalf("redelivery should send the pending reply: notified=%t, err=%v", notified, err)
				}
			} else {
				postCommand(200+i, createdAt, http.StatusOK)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			var gotSHA, operation string
			var operationID int64
			err := d.pool.QueryRow(ctx, `SELECT p.commit_sha, k.operation, k.id FROM previews p
				JOIN kube_operations k USING (repo_full_name, pr_number)
				WHERE p.repo_full_name=$1 AND p.pr_number=42`, fullName).Scan(&gotSHA, &operation, &operationID)
			if tc.wantSHA == "" {
				if !errors.Is(err, pgx.ErrNoRows) {
					t.Fatalf("ineligible owner command queued: SHA=%q operation=%q err=%v", gotSHA, operation, err)
				}
				if tc.repo == "late-delivery" || tc.repo == "in-flight-head" {
					if tc.repo == "late-delivery" {
						postHead(previous, createdAt.Add(6*time.Second))
					}
					postCommand(800+i, time.Now().UTC().Truncate(time.Second).Add(15*time.Second), http.StatusOK)
					err := d.pool.QueryRow(ctx, `SELECT commit_sha FROM previews WHERE repo_full_name=$1 AND pr_number=42`,
						fullName).Scan(&gotSHA)
					if err != nil || gotSHA != sha {
						t.Fatalf("retry after a fresh read = (%q, %v), want %q", gotSHA, err, sha)
					}
				}
				return
			}
			if err != nil || gotSHA != tc.wantSHA || operation != "deploy" {
				t.Fatalf("queued GitHub command = (%q, %q, %v), want a deploy for %s", gotSHA, operation, err, tc.wantSHA)
			}
			ref := PreviewRef{Repo: fullName, PR: 42, SHA: tc.wantSHA, InstallationID: 123}
			job := kubeOperation{id: operationID, ref: ref}
			if _, err := d.ownerPreviewJobPullState(ctx, job); err != nil {
				t.Fatalf("valid worker approval was rejected: %v", err)
			}
			if tc.repo == "previous" {
				current := ref
				current.SHA, current.Branch = sha, "test"
				read := func(context.Context, PreviewRef) (*pullState, error) { return fixturePull(current, "open"), nil }
				if queued, err := d.queueKubeObservedPullRequest(ctx, current, kubePullRedeploy, 900, sha, &createdAt, read); queued || !errors.Is(err, errOwnerApprovalTie) {
					t.Fatalf("same-second command replaced approval: queued=%v, err=%v", queued, err)
				}
				reopenDuringLookup <- struct{}{}
				if _, err := d.ownerPreviewJobPullState(ctx, job); !errors.Is(err, errStaleOwnerApproval) {
					t.Fatalf("historical approval survived reopening during verification: %v", err)
				}
				close(baseChanged)
				if _, err := d.ownerPreviewJobPullState(ctx, job); !errors.Is(err, errStaleOwnerApproval) {
					t.Fatalf("historical approval survived a change to the PR commit list: %v", err)
				}
				close(headChanged)
				if _, err := d.ownerPreviewJobPullState(ctx, job); !errors.Is(err, errStaleOwnerApproval) {
					t.Fatalf("historical approval survived a head change: %v", err)
				}
				// The older binary recorded a selection but did not verify
				// that a bare command had observed the head before approval.
				if err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `UPDATE kube_pull_request_events SET head_sha=$3, owner_approved_at=$4
						WHERE repo_full_name=$1 AND pr_number=$2`, current.Repo, current.PR, current.SHA, createdAt.Add(time.Minute)); err != nil {
						return err
					}
					if err := queueKubePreviewTx(ctx, tx, current, true); err != nil {
						return err
					}
					_, err := tx.Exec(ctx, `UPDATE kube_operations SET owner_selection_id=id, owner_selection_sha=$3
						WHERE repo_full_name=$1 AND pr_number=$2`, current.Repo, current.PR, current.SHA)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				var legacyID int64
				if err := d.pool.QueryRow(ctx, `SELECT id FROM kube_operations WHERE repo_full_name=$1 AND pr_number=$2`,
					current.Repo, current.PR).Scan(&legacyID); err != nil {
					t.Fatal(err)
				}
				if _, _, err := d.ownerPreviewJobApproval(ctx, kubeOperation{id: legacyID, ref: current}); !errors.Is(err, errStaleOwnerApproval) {
					t.Fatalf("legacy operation should need a fresh approval: %v", err)
				}
				if _, _, err := d.ownerPreviewJobApproval(ctx, kubeOperation{id: legacyID, ref: ref}); !errors.Is(err, errStaleOwnerApproval) {
					t.Fatalf("legacy operation inherited a historical approval: %v", err)
				}
			}
			if tc.repo != "solo" {
				return
			}
			closeDuringRead <- time.Date(2026, 11, 27, 0, 0, 1, 0, time.UTC)
			if _, err := d.ownerPreviewJobPullState(ctx, job); !errors.Is(err, errStaleOwnerApproval) {
				t.Fatalf("worker ignored a close received during the GitHub read: %v", err)
			}
			if _, err := d.ownerPreviewJobPullState(ctx, job); !errors.Is(err, errStaleOwnerApproval) {
				t.Fatalf("worker ignored an acknowledged close: %v", err)
			}
			d.previewOwnerOnly = true
			defer func() { d.previewOwnerOnly = false }()
			if worked, err := d.processKubeWebhook(ctx, commandlessReader(t), commandlessPolicy(t)); !worked || err != nil {
				t.Fatalf("process close: worked=%v, err=%v", worked, err)
			}
		})
	}
}

func testOwnerCloseOrdering(t *testing.T, d *Deployer) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ref := PreviewRef{Repo: "itsaam/ordering", PR: 42, Branch: "test", SHA: strings.Repeat("f", 40)}
	closedAt := time.Now().UTC().Truncate(time.Second)
	before := closedAt.Add(-time.Second)
	after := closedAt.Add(time.Second)
	readOpen := func(context.Context, PreviewRef) (*pullState, error) {
		return fixturePull(ref, "open"), nil
	}
	assertCommand := func(id int64, at time.Time, want bool) {
		t.Helper()
		got, err := d.queueKubeObservedPullRequest(ctx, ref, kubePullRedeploy, id, ref.SHA, &at, readOpen)
		if got != want || err != nil {
			t.Fatalf("command %d queued=%v, err=%v, want %v", id, got, err, want)
		}
	}
	assertOperation := func(want string) {
		t.Helper()
		var got string
		err := d.pool.QueryRow(ctx, `SELECT operation FROM kube_operations WHERE repo_full_name=$1 AND pr_number=$2`, ref.Repo, ref.PR).Scan(&got)
		if err != nil || got != want {
			t.Fatalf("operation=%q, err=%v, want %q", got, err, want)
		}
	}
	d.previewOwnerOnly = true
	defer func() { d.previewOwnerOnly = false }()
	postClose := func(at time.Time) {
		t.Helper()
		secret := []byte("testsecret")
		h := githubWebhookHandler(d.pool, secret, d, nil, parseAllowedOwners("itsaam"), "hatchpr", true)
		body := []byte(fmt.Sprintf(`{"action":"closed","number":42,"repository":{"full_name":%q},
			"pull_request":{"closed_at":%q,"head":{"sha":%q,"ref":"test","repo":{"full_name":%q}}}}`,
			ref.Repo, at.Format(time.RFC3339), ref.SHA, ref.Repo))
		resp := postWebhook(t, h, secret, body)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("close webhook returned %d", resp.StatusCode)
		}
	}

	processClose := func() {
		t.Helper()
		worked, err := d.processKubeWebhook(ctx, commandlessReader(t), commandlessPolicy(t))
		if !worked || err != nil {
			t.Fatalf("process close: worked=%v, err=%v", worked, err)
		}
	}

	assertCommand(500, before, true)
	postClose(closedAt)
	assertCommand(506, before, false)
	assertOperation("deploy")
	processClose()
	assertOperation("close")
	assertCommand(501, closedAt, false)
	assertCommand(502, before, false)
	assertOperation("close")
	assertCommand(503, after, true)
	postClose(closedAt)
	processClose()
	assertOperation("deploy")

	// A close delivered for the first time after a newer owner command
	// fences old requests without replacing that newer preview.
	assertCommand(504, after.Add(2*time.Second), true)
	postClose(after.Add(time.Second))
	processClose()
	assertOperation("deploy")
	assertCommand(505, after, false)
}

func fixturePull(ref PreviewRef, state string) *pullState {
	pr := &pullState{State: state}
	pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName = ref.SHA, ref.Branch, ref.Repo
	return pr
}

func commandlessReader(t *testing.T) pullStateReader {
	return func(context.Context, PreviewRef) (*pullState, error) {
		t.Fatal("the manual preview policy reached the GitHub state observer")
		return nil, nil
	}
}

func commandlessPolicy(t *testing.T) func(context.Context, PreviewRef) (bool, error) {
	return func(context.Context, PreviewRef) (bool, error) {
		t.Fatal("a finished delivery was retried")
		return false, nil
	}
}
