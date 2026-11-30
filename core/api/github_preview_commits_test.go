package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPullRequestContainsCommit(t *testing.T) {
	head := strings.Repeat("a", 40)
	selected := strings.Repeat("b", 40)
	for _, tc := range []struct {
		name, secondPageHead string
		want                 bool
		wantErr              error
	}{
		{"historical commit on second page", head, true, nil},
		{"head changed during pagination", strings.Repeat("c", 40), false, errStaleOwnerApproval},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/graphql" || r.Header.Get("Authorization") != "Bearer test-token" {
					t.Error("expected an authenticated GraphQL request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var input struct {
					Variables struct {
						Owner, Repo string
						Number      int
						Before      *string
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				v := input.Variables
				if v.Owner != "itsaam" || v.Repo != "demo" || v.Number != 42 {
					t.Errorf("unexpected pull request %s/%s#%d", v.Owner, v.Repo, v.Number)
				}
				if v.Before != nil && *v.Before != "older-commits" {
					t.Errorf("unexpected cursor %q", *v.Before)
				}
				pageHead, pageSHA := head, head
				hasPrevious := v.Before == nil
				if !hasPrevious {
					pageHead, pageSHA = tc.secondPageHead, selected
				}
				fmt.Fprintf(w, `{"data":{"repository":{"pullRequest":{"state":"OPEN","headRefOid":%q,
					"headRepository":{"nameWithOwner":"itsaam/demo"},
					"commits":{"nodes":[{"commit":{"oid":%q}}],"pageInfo":{"hasPreviousPage":%t,"startCursor":"older-commits"}}}}}}`,
					pageHead, pageSHA, hasPrevious)
			}))
			defer server.Close()

			app := newTestAppClient(t)
			app.baseURL = server.URL
			app.tokens[123] = cachedToken{token: "test-token", expiresAt: time.Now().Add(time.Hour)}
			ref := PreviewRef{Repo: "itsaam/demo", PR: 42, SHA: selected, InstallationID: 123}
			got, err := app.pullRequestContainsCommit(context.Background(), ref, head, time.Time{})
			if got != tc.want || !errors.Is(err, tc.wantErr) {
				t.Fatalf("contains commit = (%v, %v), want (%v, %v)", got, err, tc.want, tc.wantErr)
			}
		})
	}
}
