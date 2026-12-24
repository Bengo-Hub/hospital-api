package tenant

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"

	"github.com/bengobox/hospital-service/internal/ent"
)

// Postgres refuses ON CONFLICT DO UPDATE without a conflict target (SQLSTATE 42601), so every
// outlet upsert failed in production. SQLite accepts the target-less form, so the test reads the
// SQL ent sends and checks the target is named, then checks a second sync updates the row.
func TestSyncOutletsNamesTheConflictTarget(t *testing.T) {
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared&_pragma=foreign_keys(1)", t.Name())
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	var mu sync.Mutex
	var upserts []string
	drv := dialect.DebugWithContext(entsql.OpenDB(dialect.SQLite, db), func(_ context.Context, v ...any) {
		s := fmt.Sprint(v...)
		if strings.Contains(s, "INSERT INTO `outlets`") {
			mu.Lock()
			upserts = append(upserts, s)
			mu.Unlock()
		}
	})
	client := ent.NewClient(ent.Driver(drv))
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	if err := client.Schema.Create(ctx); err != nil {
		t.Fatalf("create schema: %v", err)
	}

	outletID := uuid.New()
	name := "Afya Clinic"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{{
			"id": outletID.String(), "code": "AFYA", "name": name, "use_case": "", "is_hq": true, "status": "active",
		}})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AUTH_API_URL", srv.URL)

	s := NewSyncer(client, srv.URL)
	tenantID := uuid.New()
	now := time.Now()
	client.Tenant.Create().SetID(tenantID).SetName("Afya").SetSlug("afya").SetStatus("active").
		SetSyncStatus("synced").SetCreatedAt(now).SetUpdatedAt(now).ExecX(ctx)
	if err := s.SyncOutlets(ctx, tenantID, "afya"); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	name = "Afya Clinic Kisumu"
	if err := s.SyncOutlets(ctx, tenantID, "afya"); err != nil {
		t.Fatalf("second sync: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(upserts) != 2 {
		t.Fatalf("outlet upserts sent = %d, want 2", len(upserts))
	}
	for _, q := range upserts {
		if !strings.Contains(q, "ON CONFLICT (`id`) DO UPDATE") {
			t.Fatalf("upsert has no conflict target: %s", q)
		}
	}
	row, err := client.Outlet.Get(ctx, outletID)
	if err != nil {
		t.Fatalf("outlet not stored: %v", err)
	}
	if row.Name != "Afya Clinic Kisumu" || row.TenantID != tenantID {
		t.Fatalf("outlet = name %q tenant %s; want the second sync's name", row.Name, row.TenantID)
	}
}
