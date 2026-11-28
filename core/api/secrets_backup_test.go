package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestImportRejectsUnreadableCiphertextBeforeOpeningTransaction(t *testing.T) {
	key := secretKey()
	valid, err := EncryptSecret(key, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	other := bytes.Clone(key)
	other[0] ^= 1
	wrongKey, err := EncryptSecret(other, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	corrupt := bytes.Clone(valid)
	corrupt[len(corrupt)-1] ^= 1

	for name, ciphertext := range map[string][]byte{"wrong key": wrongKey, "corruption": corrupt} {
		t.Run(name, func(t *testing.T) {
			dump := secretBackupDump{
				Version: secretsBackupVersion,
				Secrets: []secretBackupItem{
					{Repo: "owner/repo", Name: "FIRST", ValueEncryptedB64: base64.StdEncoding.EncodeToString(valid)},
					{Repo: "owner/repo", Name: "SECOND", ValueEncryptedB64: base64.StdEncoding.EncodeToString(ciphertext)},
				},
			}
			body, err := json.Marshal(dump)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/api/secrets/import?overwrite=true", bytes.NewReader(body))
			response := httptest.NewRecorder()
			// A nil pool asserts that the handler returns before starting a transaction.
			importSecretsHandler(nil)(response, req)
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "owner/repo/SECOND") {
				t.Fatalf("unexpected response: %d %s", response.Code, response.Body.String())
			}
		})
	}
}
