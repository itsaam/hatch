package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRepositoryReadTokenScopesBuildCredential(t *testing.T) {
	for _, tc := range []struct {
		name, owner, permission string
		wantErr                 bool
	}{
		{"exact repository read", "owner", "read", false},
		{"different repository owner", "other", "read", true},
		{"write credential", "owner", "write", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Repositories []string          `json:"repositories"`
					Permissions  map[string]string `json:"permissions"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if len(request.Repositories) != 1 || request.Repositories[0] != "repo" ||
					len(request.Permissions) != 1 || request.Permissions["contents"] != "read" {
					t.Error("expected a token restricted to read-only contents of one repository")
				}
				fmt.Fprintf(w, `{"token":"test-token","repositories":[{"full_name":%q}],"permissions":{"contents":%q,"metadata":"read"}}`, tc.owner+"/repo", tc.permission)
			}))
			defer server.Close()
			app := newTestAppClient(t)
			app.baseURL = server.URL
			token, err := app.repositoryReadToken(context.Background(), 123, "owner/repo")
			if (err != nil) != tc.wantErr || (token != "") == tc.wantErr {
				t.Fatalf("token present=%v err=%v", token != "", err)
			}
		})
	}
}
