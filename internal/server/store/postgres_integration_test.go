//go:build integration

package store

import (
	"context"
	"os"
	"testing"
)

func TestPostgresConformance(t *testing.T) {
	dsn := os.Getenv("BILGE_PUMP_IT_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("BILGE_PUMP_IT_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	st, err := OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	db := st.(*sqlStore).db
	for _, tbl := range []string{"job_events", "jobs", "api_tokens", "sessions", "users", "config_versions", "snapshots_cache", "audit_log", "settings"} {
		if _, err := db.ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
			t.Fatal(err)
		}
	}
	// Second open must not re-apply migrations.
	st2, err := OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	st2.Close()
	RunConformance(t, st)
}
