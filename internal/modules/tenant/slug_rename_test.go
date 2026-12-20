package tenant

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"

	"github.com/bengobox/hospital-service/internal/ent"
)

// Auth renamed the tenant (same UUID, new slug). SyncTenant by the new slug reaches the
// update-by-id path, which must move the local row onto the new slug like create does.
func TestSyncTenantUpdatePathRenamesSlug(t *testing.T) {
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared&_pragma=foreign_keys(1)", t.Name())
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db)))
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	if err := client.Schema.Create(ctx); err != nil {
		t.Fatalf("create schema: %v", err)
	}

	id := uuid.New()
	now := time.Now()
	client.Tenant.Create().SetID(id).SetName("Old").SetSlug("old-clinic").SetStatus("active").
		SetSyncStatus("synced").SetCreatedAt(now).SetUpdatedAt(now).ExecX(ctx)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id.String(), "slug": "new-clinic", "name": "New", "status": "active"})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AUTH_API_URL", srv.URL)

	got, err := NewSyncer(client, srv.URL).SyncTenant(ctx, "new-clinic")
	if err != nil || got != id {
		t.Fatalf("SyncTenant = %s, %v; want %s", got, err, id)
	}
	if row := client.Tenant.GetX(ctx, id); row.Slug != "new-clinic" || row.Name != "New" {
		t.Fatalf("row = slug %q name %q; want new-clinic / New", row.Slug, row.Name)
	}
}
