package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DullJZ/s3-balance/internal/bucket"
	"github.com/DullJZ/s3-balance/internal/config"
	"github.com/DullJZ/s3-balance/internal/database"
	"github.com/DullJZ/s3-balance/internal/storage"
	"github.com/DullJZ/s3-balance/pkg/presigner"
	"github.com/google/uuid"
	"github.com/gorilla/mux"
)

func TestReplicaReads(t *testing.T) {
	const logical, physical = `"original"`, `"backup"`
	generation := storage.ReplicaPrefix + uuid.NewString()
	var primaryStatus, backupCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("X-Amz-Signature") == "" || r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("expected signed request without transparent decompression")
		}
		switch r.URL.Path {
		case "/primary/" + generation:
			code := int(primaryStatus.Load())
			if code == -1 {
				panic(http.ErrAbortHandler)
			}
			if code != 0 {
				w.Header().Set("X-Amz-Meta-Source", "failed")
				w.WriteHeader(code)
				return
			}
			w.Header().Set("ETag", logical)
		case "/backup/" + generation, "/backup/legacy":
			backupCalls.Add(1)
			w.Header().Set("ETag", physical)
		default:
			t.Errorf("unexpected backend path %q", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		w.Header().Set("X-Amz-Meta-Source", "data")
		http.ServeContent(w, r, "key.txt", time.Time{}, strings.NewReader("hello"))
	}))
	defer server.Close()
	if err := database.Initialize(&config.DatabaseConfig{Type: "sqlite", DSN: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, AutoMigrate: true, LogLevel: "silent"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	store := storage.NewService(database.GetDB())
	cfg := &config.Config{Buckets: []config.BucketConfig{{Name: "virtual", Virtual: true, Enabled: true, Replication: &config.ReplicationConfig{Primary: "primary", Backups: []string{"backup"}}}}}
	for _, name := range []string{"primary", "backup"} {
		cfg.Buckets = append(cfg.Buckets, config.BucketConfig{Name: name, Enabled: true, Endpoint: server.URL, PathStyle: true, Region: "us-east-1", AccessKeyID: "test-key", SecretAccessKey: "test-secret", MaxSizeBytes: 100})
	}
	manager, err := bucket.NewManager(cfg, nil, store)
	if err != nil {
		t.Fatal(err)
	}
	h := NewS3Handler(manager, nil, presigner.NewPresigner(0, 0), store, "", "", nil, false, false, true, "")
	router := mux.NewRouter()
	h.RegisterS3Routes(router)
	copies := []storage.Replica{
		{Bucket: "primary", Key: generation, ETag: logical, Size: 5},
		{Bucket: "backup", Key: generation, ETag: physical, Size: 5},
	}
	if err := store.StageReplicas(copies); err != nil {
		t.Fatal(err)
	}
	if err := store.PublishReplicas("virtual", "key", copies, storage.Object{Size: 5, ETag: logical}, ""); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, method             string
		primary                  int32
		header, value, byteRange string
		status                   int
		body                     string
		fallback                 bool
	}{
		{"primary", "GET", 0, "", "", "", 200, "hello", false},
		{"network", "GET", -1, "", "", "", 200, "hello", true},
		{"head", "HEAD", 404, "", "", "", 200, "", true},
		{"range", "GET", 503, "If-Match", `"other,tag", ` + logical, "bytes=1-2", 206, "el", true},
		{"not modified", "HEAD", 429, "If-None-Match", "W/" + logical, "", 304, "", true},
		{"physical mismatch", "GET", 404, "If-Match", physical, "", 412, "", true},
		{"physical none match", "GET", 500, "If-None-Match", physical, "", 200, "hello", true},
		{"if range", "GET", 503, "If-Range", logical, "bytes=1-2", 206, "el", true},
		{"stale range", "GET", 503, "If-Range", physical, "bytes=1-2", 200, "hello", true},
		{"terminal 304", "GET", 304, "", "", "", 304, "", false},
		{"terminal 412", "GET", 412, "", "", "", 412, "", false},
		{"terminal 416", "GET", 416, "", "", "bytes=8-", 416, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primaryStatus.Store(tc.primary)
			for _, uri := range []string{"/virtual/key", "http://virtual.example.com/key"} {
				backupCalls.Store(0)
				req := httptest.NewRequest(tc.method, uri, nil)
				if tc.header != "" {
					req.Header.Set(tc.header, tc.value)
				}
				if tc.byteRange != "" {
					req.Header.Set("Range", tc.byteRange)
				}
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)
				if w.Code != tc.status || w.Body.String() != tc.body || w.Header().Get("ETag") != logical || (backupCalls.Load() != 0) != tc.fallback {
					t.Fatalf("%s: status=%d body=%q headers=%v backups=%d", uri, w.Code, w.Body, w.Header(), backupCalls.Load())
				}
				if tc.status == 206 && (w.Header().Get("Content-Range") != "bytes 1-2/5" || w.Header().Get("Content-Length") != "2") {
					t.Fatalf("bad range headers: %v", w.Header())
				}
				if tc.status == 200 && (w.Header().Get("Content-Length") != "5" || transferMetadata(w.Header())["source"] != "data") {
					t.Fatalf("bad object headers: %v", w.Header())
				}
			}
		})
	}

	t.Run("unavailable primary", func(t *testing.T) {
		missing := copies[0]
		missing.Bucket = "unconfigured"
		resp, err := h.fetchReplica(t.Context(), http.MethodGet, nil, []storage.Replica{missing, copies[1]})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 || resp.Header.Get("ETag") != logical {
			t.Fatalf("unexpected fallback response: %s %v", resp.Status, resp.Header)
		}
	})

	primaryStatus.Store(503)
	mapping, err := store.GetVirtualBucketMapping("virtual", "key")
	if err != nil {
		t.Fatal(err)
	}
	legacy := &storage.VirtualBucketMapping{RealBucketName: "backup", RealObjectKey: "legacy"}
	if h.serveReplicaRead(httptest.NewRecorder(), httptest.NewRequest("GET", "/virtual/legacy", nil), legacy) {
		t.Fatal("replica read intercepted legacy mapping")
	}
	for _, source := range []*storage.VirtualBucketMapping{mapping, legacy} {
		body, size, headers, err := h.openReplicaCopy(t.Context(), source)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(body)
		body.Close()
		if err != nil || string(data) != "hello" || size != 5 || headers.Get("X-Amz-Meta-Source") != "data" {
			t.Fatalf("unexpected COPY source: %q %d %v %v", data, size, headers, err)
		}
	}
}
