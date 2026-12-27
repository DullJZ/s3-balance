package storage_test

import (
	"errors"
	"testing"
	"time"

	"github.com/DullJZ/s3-balance/internal/config"
	"github.com/DullJZ/s3-balance/internal/database"
	"github.com/DullJZ/s3-balance/internal/storage"
	"gorm.io/gorm"
)

func replicaStore(t *testing.T) *storage.Service {
	t.Helper()
	mustReplica(t, database.Initialize(&config.DatabaseConfig{Type: "sqlite", DSN: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, AutoMigrate: true, LogLevel: "silent"}))
	t.Cleanup(func() { _ = database.Close() })
	s := storage.NewService(database.DB)
	if !s.ReplicaSchemaReady() {
		t.Fatal("replica schema not migrated")
	}
	return s
}

func mustReplica(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func targetsFor(id string) []storage.Replica {
	key := storage.ReplicaPrefix + id
	return []storage.Replica{{Bucket: "z", Key: key, ETag: "primary"}, {Bucket: "a", Key: key, ETag: "secondary"}}
}
func jobs(t *testing.T, s *storage.Service, want int) []storage.Replica {
	t.Helper()
	rows, err := s.PendingReplicaCleanup(100)
	mustReplica(t, err)
	if len(rows) != want {
		t.Fatalf("want %d jobs, got %+v", want, rows)
	}
	return rows
}

func TestReplicaPublicationAndSharedRetirement(t *testing.T) {
	s := replicaStore(t)
	first, next := targetsFor("first"), targetsFor("next")
	mustReplica(t, s.StageReplicas(first))
	if err := s.StageReplicas(first); err == nil {
		t.Fatal("staged twice")
	}
	jobs(t, s, 0)
	obj := storage.Object{Size: 17, ContentType: "text/plain", Metadata: storage.JSON{"k": "v"}}
	mustReplica(t, s.PublishReplicas("v", "x", first, obj, ""))
	mustReplica(t, s.DiscardReplicas(first[0].Key))
	mustReplica(t, s.CreateVirtualBucketMapping("other", "alias", "z", first[0].Key))
	mustReplica(t, s.StageReplicas(next))
	if err := s.PublishReplicas("v", "x", next, obj, "missing"); err == nil {
		t.Fatal("published without upload")
	}
	mapping, err := s.GetVirtualBucketMapping("v", "x")
	mustReplica(t, err)
	if mapping.RealObjectKey != first[0].Key {
		t.Fatal("failed publish changed mapping")
	}
	mustReplica(t, s.PublishReplicas("v", "x", next, obj, ""))
	rows, err := s.ReadyReplicas("z", first[0].Key)
	mustReplica(t, err)
	if len(rows) != 2 || rows[0].Bucket != "z" || rows[1].ETag != "secondary" {
		t.Fatalf("ready: %+v", rows)
	}
	for _, r := range rows {
		o, err := s.GetObjectInfoInBucket(r.Key, r.Bucket)
		mustReplica(t, err)
		if o.Size != 17 || o.Metadata["k"] != "v" || o.ContentType != "text/plain" || o.ETag != r.ETag {
			t.Fatalf("object: %+v", o)
		}
	}
	jobs(t, s, 0)
	mustReplica(t, s.DeleteMappedObject("other", "alias", func(string, string) error { return errors.New("unexpected callback") }))
	for _, r := range jobs(t, s, 2) {
		if r.Size != 17 || r.Key != first[0].Key {
			t.Fatalf("retired: %+v", r)
		}
		if _, err := s.GetObjectInfoInBucket(r.Key, r.Bucket); err == nil {
			t.Fatal("active retired object")
		}
		mustReplica(t, s.FinishReplicaCleanup(r))
		if err := s.FinishReplicaCleanup(r); !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("stale finish: %v", err)
		}
	}
	jobs(t, s, 0)
}

func TestLegacyReplacementAndReuse(t *testing.T) {
	s := replicaStore(t)
	rows := targetsFor("new")
	mustReplica(t, s.RecordObject("k", "old", 19, nil))
	mustReplica(t, s.CreateVirtualBucketMapping("v", "k", "old", "k"))
	mustReplica(t, s.StageReplicas(rows))
	mustReplica(t, s.PublishReplicas("v", "k", rows, storage.Object{}, ""))
	job := jobs(t, s, 1)[0]
	ok, err := s.ReplicaCleanupAllowed(job)
	mustReplica(t, err)
	if !ok || job.Size != 19 {
		t.Fatalf("legacy cleanup: %+v", job)
	}
	mustReplica(t, s.RecordObject("k", "old", 30, nil))
	ok, err = s.ReplicaCleanupAllowed(job)
	mustReplica(t, err)
	if ok {
		t.Fatal("stale job allowed")
	}
	jobs(t, s, 0)
}

func TestReplicaRecoveryAndSession(t *testing.T) {
	s := replicaStore(t)
	live, orphan := targetsFor("live"), targetsFor("orphan")
	mustReplica(t, s.StageReplicas(live))
	mustReplica(t, s.StageReplicas(orphan))
	const id = "replica-123"
	if err := s.SaveReplicaUpload(id, nil); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("missing save: %v", err)
	}
	mustReplica(t, s.RecordBucketUploadSession(id, "k", "z", "v", 0))
	data, err := s.LoadReplicaUpload(id)
	mustReplica(t, err)
	if data != nil {
		t.Fatal("expected nil for legacy session")
	}
	raw := `{"generation":"` + live[0].Key + `"}`
	mustReplica(t, s.SaveReplicaUpload(id, []byte(raw)))
	data, err = s.LoadReplicaUpload(id)
	mustReplica(t, err)
	if string(data) != raw {
		t.Fatal("session data lost")
	}
	mustReplica(t, database.DB.Model(&storage.UploadSession{}).Where("upload_id = ?", id).Update("expires_at", time.Now().Add(-time.Hour)).Error)
	mustReplica(t, s.CleanExpiredSessions())
	expired, err := s.ExpiredReplicaUploads()
	mustReplica(t, err)
	if len(expired) != 1 {
		t.Fatal("expired session lost")
	}
	mustReplica(t, s.RecoverStagedReplicas())
	for _, r := range jobs(t, s, 2) {
		if r.Key != orphan[0].Key || r.Size != 0 {
			t.Fatalf("bad orphan job: %+v", r)
		}
	}
	mustReplica(t, s.PublishReplicas("v", "k", live, storage.Object{Size: 3}, id))
	session, err := s.GetUploadSession(id)
	mustReplica(t, err)
	if session.Status != "completed" {
		t.Fatal("pending session after publish")
	}
}

func TestReplicaCleanupFairnessAndConflicts(t *testing.T) {
	s := replicaStore(t)
	targets := targetsFor("abandoned")
	mustReplica(t, s.StageReplicas(targets))
	if err := s.PublishReplicas("v", "x", targets[:1], storage.Object{}, ""); err == nil {
		t.Fatal("accepted missing replica")
	}
	mustReplica(t, s.CreateVirtualBucketMapping("v", "x", "one", "k"))
	mustReplica(t, s.CreateVirtualBucketMapping("v", "x", "two", "k"))
	if err := s.PublishReplicas("v", "x", targets, storage.Object{}, ""); err == nil {
		t.Fatal("accepted conflicting mappings")
	}
	mustReplica(t, s.DiscardReplicas(targets[0].Key))
	rows := jobs(t, s, 2)
	mustReplica(t, s.DeferReplicaCleanup(rows[0]))
	next, err := s.PendingReplicaCleanup(1)
	mustReplica(t, err)
	if len(next) != 1 || next[0].ID != rows[1].ID || next[0].Size != 0 {
		t.Fatalf("starved job: %+v", next)
	}
}

func TestLegacyServiceWithoutReplicaSchema(t *testing.T) {
	replicaStore(t)
	mustReplica(t, database.DB.Migrator().DropTable(&storage.Replica{}))
	mustReplica(t, database.DB.Exec("ALTER TABLE upload_sessions DROP COLUMN replica_data").Error)
	s := storage.NewService(database.DB)
	if s.ReplicaSchemaReady() || s.RecoverStagedReplicas() == nil {
		t.Fatal("missing schema not detected")
	}
	mustReplica(t, s.RecordBucketUploadSession("id", "key", "b", "v", 0))
	data, err := s.LoadReplicaUpload("id")
	mustReplica(t, err)
	if data != nil {
		t.Fatal("unexpected replica state")
	}
	mustReplica(t, s.RecordObject("key", "b", 4, nil))
	mustReplica(t, s.CreateVirtualBucketMapping("v", "key", "b", "key"))
	called := false
	mustReplica(t, s.DeleteMappedObject("v", "key", func(string, string) error { called = true; return nil }))
	if !called {
		t.Fatal("legacy delete did not call backend")
	}
}
