package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	githubAPIBaseDefault = "https://api.github.com"
	githubUserAgent      = "hatch-preview/0.1"
	githubAcceptHeader   = "application/vnd.github+json"
	githubAPIVersion     = "2022-11-28"

	appJWTTTL           = 9 * time.Minute
	tokenSafetyMargin   = 60 * time.Second
	defaultHTTPTimeout  = 15 * time.Second
	maxGitHubResponseSz = 1 << 20
)

// AppClient is a minimal GitHub App client with installation token caching.
type AppClient struct {
	appID      int64
	privateKey *rsa.PrivateKey
	httpClient *http.Client
	baseURL    string

	mu     sync.Mutex
	tokens map[int64]cachedToken
}

type cachedToken struct {
	token     string
	expiresAt time.Time
}

// NewAppClient loads the RSA PEM private key and returns a ready client.
func NewAppClient(appID int64, pemPath string) (*AppClient, error) {
	if appID <= 0 {
		return nil, errors.New("github app: invalid app id")
	}
	raw, err := os.ReadFile(pemPath)
	if err != nil {
		return nil, fmt.Errorf("github app: read pem: %w", err)
	}
	key, err := parseRSAPrivateKey(raw)
	if err != nil {
		return nil, fmt.Errorf("github app: parse pem: %w", err)
	}
	return &AppClient{
		appID:      appID,
		privateKey: key,
		httpClient: &http.Client{Timeout: defaultHTTPTimeout},
		baseURL:    githubAPIBaseDefault,
		tokens:     make(map[int64]cachedToken),
	}, nil
}

func parseRSAPrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("no PEM block found")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	keyAny, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse key: %w", err)
	}
	rsaKey, ok := keyAny.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("key is not RSA")
	}
	return rsaKey, nil
}

// appJWT mints a short-lived RS256 JWT signed with the App private key.
func (c *AppClient) appJWT() (string, error) {
	now := time.Now()
	header := map[string]string{"alg": "RS256", "typ": "JWT"}
	claims := map[string]any{
		"iat": now.Add(-30 * time.Second).Unix(),
		"exp": now.Add(appJWTTTL).Unix(),
		"iss": c.appID,
	}
	headerJSON, err := json.Marshal(header)
	if err != nil {
		return "", fmt.Errorf("jwt header: %w", err)
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("jwt claims: %w", err)
	}
	signingInput := b64url(headerJSON) + "." + b64url(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, c.privateKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("jwt sign: %w", err)
	}
	return signingInput + "." + b64url(sig), nil
}

func b64url(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

// installationToken returns a cached or freshly issued installation access token.
func (c *AppClient) installationToken(ctx context.Context, installationID int64) (string, error) {
	c.mu.Lock()
	if t, ok := c.tokens[installationID]; ok && time.Now().Before(t.expiresAt) {
		c.mu.Unlock()
		return t.token, nil
	}
	c.mu.Unlock()

	issued, err := c.issueInstallationToken(ctx, installationID, "")
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	c.tokens[installationID] = issued
	c.mu.Unlock()
	return issued.token, nil
}

func (c *AppClient) repositoryReadToken(ctx context.Context, installationID int64, fullName string) (string, error) {
	if _, _, ok := splitRepo(fullName); !ok {
		return "", errors.New("invalid repository")
	}
	issued, err := c.issueInstallationToken(ctx, installationID, fullName)
	return issued.token, err
}

func (c *AppClient) issueInstallationToken(ctx context.Context, installationID int64, fullName string) (cachedToken, error) {
	var payload io.Reader
	if fullName != "" {
		_, repo, _ := splitRepo(fullName)
		b, err := json.Marshal(struct {
			Repositories []string          `json:"repositories"`
			Permissions  map[string]string `json:"permissions"`
		}{[]string{repo}, map[string]string{"contents": "read"}})
		if err != nil {
			return cachedToken{}, err
		}
		payload = bytes.NewReader(b)
	}
	jwtTok, err := c.appJWT()
	if err != nil {
		return cachedToken{}, err
	}

	endpoint := fmt.Sprintf("%s/app/installations/%d/access_tokens", c.baseURL, installationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, payload)
	if err != nil {
		return cachedToken{}, fmt.Errorf("installation token req: %w", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+jwtTok)
	c.setCommonHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return cachedToken{}, fmt.Errorf("installation token do: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return cachedToken{}, fmt.Errorf("installation token HTTP %d", resp.StatusCode)
	}
	var out struct {
		Token        string    `json:"token"`
		ExpiresAt    time.Time `json:"expires_at"`
		Repositories []struct {
			FullName string `json:"full_name"`
		} `json:"repositories"`
		Permissions map[string]string `json:"permissions"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxGitHubResponseSz)).Decode(&out); err != nil {
		return cachedToken{}, fmt.Errorf("installation token decode: %w", err)
	}
	if out.Token == "" {
		return cachedToken{}, errors.New("installation token: empty token")
	}
	if fullName != "" {
		if len(out.Repositories) != 1 || !strings.EqualFold(out.Repositories[0].FullName, fullName) ||
			out.Permissions["contents"] != "read" {
			return cachedToken{}, errors.New("installation token: unexpected repository or contents permission")
		}
		for name, level := range out.Permissions {
			if (name != "contents" && name != "metadata") || level != "read" {
				return cachedToken{}, errors.New("installation token: unexpected permission")
			}
		}
	}
	exp := out.ExpiresAt.Add(-tokenSafetyMargin)
	if out.ExpiresAt.IsZero() {
		exp = time.Now().Add(50 * time.Minute)
	}
	return cachedToken{token: out.Token, expiresAt: exp}, nil
}

func (c *AppClient) setCommonHeaders(req *http.Request) {
	req.Header.Set("Accept", githubAcceptHeader)
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	req.Header.Set("User-Agent", githubUserAgent)
}

type commentBody struct {
	Body string `json:"body"`
}

type commentResp struct {
	ID int64 `json:"id"`
}

// CommentPR posts a new issue comment on the given PR.
func (c *AppClient) CommentPR(ctx context.Context, installationID int64, owner, repo string, prNumber int, body string) (int64, error) {
	tok, err := c.installationToken(ctx, installationID)
	if err != nil {
		return 0, err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments",
		c.baseURL, url.PathEscape(owner), url.PathEscape(repo), prNumber)
	payload, err := json.Marshal(commentBody{Body: body})
	if err != nil {
		return 0, fmt.Errorf("comment encode: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, fmt.Errorf("comment req: %w", err)
	}
	req.Header.Set("Authorization", "token "+tok)
	req.Header.Set("Content-Type", "application/json")
	c.setCommonHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("comment do: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxGitHubResponseSz))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("comment http %d: %s", resp.StatusCode, truncate(string(respBody), 300))
	}
	var out commentResp
	if err := json.Unmarshal(respBody, &out); err != nil {
		return 0, fmt.Errorf("comment decode: %w", err)
	}
	if out.ID == 0 {
		return 0, errors.New("comment: empty id")
	}
	return out.ID, nil
}

// UpdateComment patches an existing issue comment body.
func (c *AppClient) UpdateComment(ctx context.Context, installationID int64, owner, repo string, commentID int64, body string) error {
	tok, err := c.installationToken(ctx, installationID)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/comments/%d",
		c.baseURL, url.PathEscape(owner), url.PathEscape(repo), commentID)
	payload, err := json.Marshal(commentBody{Body: body})
	if err != nil {
		return fmt.Errorf("update comment encode: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("update comment req: %w", err)
	}
	req.Header.Set("Authorization", "token "+tok)
	req.Header.Set("Content-Type", "application/json")
	c.setCommonHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("update comment do: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxGitHubResponseSz))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("update comment http %d: %s", resp.StatusCode, truncate(string(respBody), 300))
	}
	return nil
}

// splitRepo splits "owner/name" into its two parts.
func splitRepo(full string) (owner, repo string, ok bool) {
	idx := strings.IndexByte(full, '/')
	if idx <= 0 || idx == len(full)-1 {
		return "", "", false
	}
	return full[:idx], full[idx+1:], true
}

// prFile is the subset of GitHub's PR files payload we care about.
type prFile struct {
	Filename string `json:"filename"`
}

// ListPRFiles returns the changed file paths of a PR, paginated. Hard-capped
// at 3000 files: above that, GitHub stops returning more pages anyway, and we
// would rather just build than scan a megacommit forever.
func (c *AppClient) ListPRFiles(ctx context.Context, installationID int64, owner, repo string, prNumber int) ([]string, error) {
	tok, err := c.installationToken(ctx, installationID)
	if err != nil {
		return nil, err
	}
	const perPage = 100
	const maxPages = 30
	var out []string
	for page := 1; page <= maxPages; page++ {
		endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/files?per_page=%d&page=%d",
			c.baseURL, url.PathEscape(owner), url.PathEscape(repo), prNumber, perPage, page)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, fmt.Errorf("pr files req: %w", err)
		}
		req.Header.Set("Authorization", "token "+tok)
		c.setCommonHeaders(req)
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("pr files do: %w", err)
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxGitHubResponseSz))
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("pr files http %d: %s", resp.StatusCode, truncate(string(body), 300))
		}
		var batch []prFile
		if err := json.Unmarshal(body, &batch); err != nil {
			return nil, fmt.Errorf("pr files decode: %w", err)
		}
		for _, f := range batch {
			if f.Filename != "" {
				out = append(out, f.Filename)
			}
		}
		if len(batch) < perPage {
			break
		}
	}
	return out, nil
}

// IsCollaborator reports whether `username` has push access to `owner/repo`.
// GitHub returns 204 for "yes", 404 for "no". Any other status is an error.
func (c *AppClient) IsCollaborator(ctx context.Context, installationID int64, owner, repo, username string) (bool, error) {
	tok, err := c.installationToken(ctx, installationID)
	if err != nil {
		return false, err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/collaborators/%s",
		c.baseURL, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(username))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, fmt.Errorf("collab req: %w", err)
	}
	req.Header.Set("Authorization", "token "+tok)
	c.setCommonHeaders(req)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("collab do: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxGitHubResponseSz))
	return false, fmt.Errorf("collab http %d: %s", resp.StatusCode, truncate(string(body), 200))
}

// pullState is the slice of GET /pulls/{n} we need when an issue_comment
// event triggers a deploy: the head SHA + branch + state, since the comment
// payload only carries the issue/PR number.
type pullState struct {
	State     string    `json:"state"`
	UpdatedAt time.Time `json:"updated_at"`
	Head      struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
}

func (c *AppClient) queryGraphQL(ctx context.Context, installationID int64, query string, variables map[string]any, data any) error {
	token, err := c.installationToken(ctx, installationID)
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/graphql", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	c.setCommonHeaders(req)
	res, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("query GitHub GraphQL: HTTP %d", res.StatusCode)
	}
	result := struct {
		Errors []json.RawMessage
		Data   any
	}{Data: data}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxGitHubResponseSz)).Decode(&result); err != nil {
		return err
	}
	if len(result.Errors) != 0 || result.Data == nil {
		return errors.New("GitHub returned incomplete GraphQL data")
	}
	return nil
}

type pullRequestTimeline struct {
	Nodes []struct{ CreatedAt time.Time }
}

func (t *pullRequestTimeline) checkApproval(approvedAt time.Time) error {
	if t == nil || t.Nodes == nil {
		return errors.New("GitHub returned incomplete pull request lifecycle")
	}
	for _, event := range t.Nodes {
		if event.CreatedAt.IsZero() || !approvedAt.After(event.CreatedAt) {
			return errStaleOwnerApproval
		}
	}
	return nil
}

func (c *AppClient) ownerPreviewPullState(ctx context.Context, ref PreviewRef, approvedAt time.Time) (*pullState, error) {
	owner, repo, ok := splitRepo(ref.Repo)
	if !ok || ref.PR <= 0 || approvedAt.IsZero() {
		return nil, errStaleOwnerApproval
	}
	const query = `query($owner: String!, $repo: String!, $number: Int!) {
		repository(owner: $owner, name: $repo) {
			pullRequest(number: $number) {
				state headRefName headRefOid headRepository { nameWithOwner }
				timelineItems(last: 1, itemTypes: [CLOSED_EVENT, REOPENED_EVENT, HEAD_REF_FORCE_PUSHED_EVENT]) {
					nodes { ... on ClosedEvent { createdAt } ... on ReopenedEvent { createdAt } ... on HeadRefForcePushedEvent { createdAt } }
				}
			}
		}
	}`
	var result struct {
		Repository struct {
			PullRequest *struct {
				State, HeadRefName, HeadRefOid string
				HeadRepository                 struct{ NameWithOwner string }
				TimelineItems                  *pullRequestTimeline
			}
		}
	}
	variables := map[string]any{"owner": owner, "repo": repo, "number": ref.PR}
	if err := c.queryGraphQL(ctx, ref.InstallationID, query, variables, &result); err != nil {
		return nil, err
	}
	pr := result.Repository.PullRequest
	if pr == nil {
		return nil, errors.New("GitHub returned incomplete pull request lifecycle")
	}
	if pr.State != "OPEN" || !strings.EqualFold(pr.HeadRepository.NameWithOwner, ref.Repo) || pr.HeadRefOid != ref.SHA {
		return nil, errStaleOwnerApproval
	}
	if err := pr.TimelineItems.checkApproval(approvedAt); err != nil {
		return nil, err
	}
	state := &pullState{State: "open"}
	state.Head.SHA, state.Head.Ref, state.Head.Repo.FullName = pr.HeadRefOid, pr.HeadRefName, pr.HeadRepository.NameWithOwner
	return state, nil
}

// GetPullRequest returns the canonical state of a PR (state, head sha/ref,
// author). Used by the issue_comment handler since comment payloads only
// reference the PR by number.
func (c *AppClient) GetPullRequest(ctx context.Context, installationID int64, owner, repo string, prNumber int) (*pullState, error) {
	tok, err := c.installationToken(ctx, installationID)
	if err != nil {
		return nil, err
	}
	return fetchPullRequest(ctx, c.httpClient, c.baseURL, tok, owner, repo, prNumber)
}

func fetchPullRequest(ctx context.Context, client *http.Client, baseURL, token, owner, repo string, prNumber int) (*pullState, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d",
		baseURL, url.PathEscape(owner), url.PathEscape(repo), prNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("get pr req: %w", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "token "+token)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	req.Header.Set("User-Agent", githubUserAgent)
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get pr do: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxGitHubResponseSz))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("get pr http %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	var out pullState
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("get pr decode: %w", err)
	}
	return &out, nil
}
