package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DullJZ/s3-balance/internal/bucket"
	"github.com/DullJZ/s3-balance/internal/config"
	"github.com/DullJZ/s3-balance/internal/database"
	"github.com/DullJZ/s3-balance/internal/middleware"
	"github.com/DullJZ/s3-balance/internal/storage"
	"github.com/gorilla/mux"
)

func TestAdminReplication(t *testing.T) {
	if err := database.Initialize(&config.DatabaseConfig{Type: "sqlite", DSN: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, AutoMigrate: true, LogLevel: "silent"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	store := storage.NewService(database.GetDB())
	cfg := &config.Config{Buckets: []config.BucketConfig{
		{Name: "mirror", Virtual: true, Enabled: true, Replication: &config.ReplicationConfig{Primary: "primary", Backups: []string{"backup"}}},
		{Name: "primary", Enabled: true, Region: "us-east-1", MaxSizeBytes: 100, SecretAccessKey: "private-marker"},
		{Name: "backup", Enabled: true, Region: "us-east-1", MaxSizeBytes: 50},
	}}
	manager, err := bucket.NewManager(cfg, nil, store)
	if err != nil {
		t.Fatal(err)
	}
	router := mux.NewRouter()
	admin := router.PathPrefix("/api").Subrouter()
	admin.Use(middleware.TokenAuthMiddleware("example-token"))
	NewAdminHandler(manager, nil, cfg, nil, store).RegisterRoutes(admin)
	get := func(path string, status int, result any) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/"+path, nil)
		if status != 401 {
			r.Header.Set("Authorization", "Bearer example-token")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != status || strings.Contains(w.Body.String(), "private-marker") {
			t.Fatalf("unexpected %s response: %d %s", path, w.Code, w.Body)
		}
		if result != nil {
			if err := json.Unmarshal(w.Body.Bytes(), result); err != nil {
				t.Fatal(err)
			}
		}
	}
	get("replication/stats", 401, nil)
	get("replication/cleanup?limit=101", 400, nil)
	get("buckets/primary/replication", 404, nil)
	generation := storage.ReplicaPrefix + "private-marker"
	targets := []storage.Replica{{Bucket: "primary", Key: generation}, {Bucket: "backup", Key: generation}}
	if err := store.StageReplicas(targets); err != nil {
		t.Fatal(err)
	}
	if err := store.PublishReplicas("mirror", "file", targets, storage.Object{Size: 5}, ""); err != nil {
		t.Fatal(err)
	}
	var detail BucketResponse
	get("buckets/mirror", 200, &detail)
	if detail.Replication == nil || detail.Replication.Status != "healthy" || detail.AvailableSize != 50 || detail.ObjectCount != 1 || detail.ReplicaStats == nil || detail.ReplicaStats.PhysicalBytes != 10 {
		t.Fatalf("unexpected detail: %+v", detail)
	}
	backup, _ := manager.GetBucket("backup")
	backup.UpdateUsedSize(50)
	get("buckets/mirror/replication", 200, &detail)
	if detail.Replication.Status != "limited" || detail.Replication.AvailableSize != 0 {
		t.Fatal(detail.Replication)
	}
	var stats map[string]int64
	get("replication/stats", 200, &stats)
	if stats["degraded_buckets"] != 1 || stats["ready_copies"] != 2 {
		t.Fatal(stats)
	}
	if err := store.DeleteMappedObject("mirror", "file", nil); err != nil {
		t.Fatal(err)
	}
	var queue struct {
		Total int
		Items []map[string]any
	}
	get("replication/cleanup?limit=1", 200, &queue)
	if queue.Total != 2 || len(queue.Items) != 1 || queue.Items[0]["bucket"] != "primary" {
		t.Fatal(queue)
	}
}
