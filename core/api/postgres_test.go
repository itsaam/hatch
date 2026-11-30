package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func newTestPostgresPool(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("HATCH_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("HATCH_TEST_DATABASE_URL is required for PostgreSQL integration tests")
	}
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("hatch_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := admin.Exec(cleanupCtx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestDockerExpiryPostgreSQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool := newTestPostgresPool(t, ctx)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(migrationPreviews)
	exec(migrationPreviewsComment)
	const insertPreview = `INSERT INTO previews (repo_full_name, pr_number, branch, commit_sha, status, updated_at)
		VALUES ($1, 1, 'feature', $2, 'running', $3)`
	now := time.Now()
	cutoff := now.Add(-24 * time.Hour)
	old := PreviewRef{Repo: "Acme/Widget", PR: 1, SHA: "old-commit"}
	exec(insertPreview, old.Repo, old.SHA, now.Add(-48*time.Hour))
	exec(insertPreview, "Acme/Other", "other-commit", now)

	store := &pgxStore{pool: pool}
	if eligible, err := store.stillExpired(ctx, old, cutoff); err != nil || !eligible {
		t.Fatalf("a different repository should not block expiration: %t, %v", eligible, err)
	}
	exec(insertPreview, "Acme/widget", "new-commit", now)
	if eligible, err := store.stillExpired(ctx, old, cutoff); err != nil || eligible {
		t.Fatalf("a renewed preview should block expiration: %t, %v", eligible, err)
	}
	if expired, err := store.markExpired(ctx, old, cutoff); err != nil || expired {
		t.Fatalf("a renewed preview should remain active: %t, %v", expired, err)
	}

	failed := PreviewRef{Repo: "Acme/Failed", PR: 1, SHA: "failed-commit"}
	exec(insertPreview, failed.Repo, failed.SHA, now.Add(-48*time.Hour))
	exec(`UPDATE previews SET status='failed' WHERE repo_full_name=$1`, failed.Repo)
	for _, includeFailed := range []bool{false, true} {
		store.includeFailed = includeFailed
		candidates, err := store.expiredCandidates(ctx, cutoff)
		if err != nil {
			t.Fatal(err)
		}
		var found bool
		for _, candidate := range candidates {
			if candidate.ref.Repo == failed.Repo {
				found = candidate.failed
			}
		}
		if found != includeFailed {
			t.Fatalf("failed candidate included=%t, want %t", found, includeFailed)
		}
	}
	if expired, err := store.markExpired(ctx, failed, cutoff); err != nil || !expired {
		t.Fatalf("stale failed preview should be eligible for cleanup: %t, %v", expired, err)
	}
	exec(`UPDATE previews SET status='failed', updated_at=$2 WHERE repo_full_name=$1`, failed.Repo, now.Add(-48*time.Hour))
	exec(insertPreview, "Acme/failed", "new-failed-commit", now)
	exec(`UPDATE previews SET status='failed' WHERE repo_full_name=$1`, "Acme/failed")
	if expired, err := store.markExpired(ctx, failed, cutoff); err != nil || expired {
		t.Fatalf("newer failed preview and its logs must be retained: %t, %v", expired, err)
	}
}
