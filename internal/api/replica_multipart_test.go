package api

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DullJZ/s3-balance/internal/balancer"
	"github.com/DullJZ/s3-balance/internal/bucket"
	"github.com/DullJZ/s3-balance/internal/config"
	"github.com/DullJZ/s3-balance/internal/database"
	"github.com/DullJZ/s3-balance/internal/storage"
	"github.com/DullJZ/s3-balance/pkg/presigner"
	"github.com/gorilla/mux"
)

func TestReplicaMultipartResumeAndRollback(t *testing.T) {
	var failComplete, failAbort, failPart atomic.Bool
	var aborted, completed, deleted, uploaded atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, generation, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if (name != "primary" && name != "backup") || !strings.HasPrefix(generation, storage.ReplicaPrefix) {
			t.Errorf("unexpected backend path %s", r.URL.Path)
			w.WriteHeader(400)
			return
		}
		id := "backend-" + name
		q := r.URL.Query()
		if q.Has("uploads") && r.Method == "POST" {
			fmt.Fprintf(w, `<InitiateMultipartUploadResult><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, id)
			return
		}
		if !q.Has("uploadId") && r.Method == "DELETE" {
			deleted.Add(1)
			w.WriteHeader(204)
			return
		}
		if q.Get("uploadId") != id {
			t.Errorf("wrong backend ID for %s: %v", name, r.URL)
			w.WriteHeader(400)
			return
		}
		switch r.Method {
		case "PUT":
			data, err := io.ReadAll(r.Body)
			if err != nil || string(data) != "hello world" || q.Get("partNumber") != "1" {
				t.Errorf("bad part: %q, %v, %s", data, err, r.URL)
			}
			if name == "backup" && failPart.Load() {
				w.WriteHeader(400)
				return
			}
			uploaded.Add(1)
			w.Header().Set("ETag", `"part-`+name+`"`)
		case "POST":
			var req CompleteMultipartUpload
			if err := xml.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Parts) != 1 || req.Parts[0].ETag != `"part-`+name+`"` {
				t.Errorf("bad completion for %s: %+v, %v", name, req, err)
			}
			if name == "backup" && failComplete.Load() {
				w.WriteHeader(400)
				return
			}
			completed.Add(1)
			fmt.Fprintf(w, `<CompleteMultipartUploadResult><ETag>"object-%s"</ETag></CompleteMultipartUploadResult>`, name)
		case "DELETE":
			if name == "backup" && failAbort.Load() {
				w.WriteHeader(400)
				return
			}
			aborted.Add(1)
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected backend request: %s %s", r.Method, r.URL)
			w.WriteHeader(400)
		}
	}))
	defer backend.Close()
	if err := database.Initialize(&config.DatabaseConfig{Type: "sqlite", DSN: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, AutoMigrate: true, LogLevel: "silent"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	store := storage.NewService(database.GetDB())
	cfg := &config.Config{
		Buckets: []config.BucketConfig{
			{Name: "virtual", Virtual: true, Enabled: true, Replication: &config.ReplicationConfig{Primary: "primary", Backups: []string{"backup"}}},
			{Name: "other", Virtual: true, Enabled: true},
		},
		Balancer: config.BalancerConfig{Strategy: "round-robin"},
	}
	for _, name := range []string{"primary", "backup"} {
		cfg.Buckets = append(cfg.Buckets, config.BucketConfig{Name: name, Enabled: true, Endpoint: backend.URL, PathStyle: true, Region: "us-east-1", AccessKeyID: "test", SecretAccessKey: "test-secret", MaxSizeBytes: 1 << 30})
	}
	manager, err := bucket.NewManager(cfg, nil, store)
	if err != nil {
		t.Fatal(err)
	}
	balance, err := balancer.NewBalancer(manager, &cfg.Balancer)
	if err != nil {
		t.Fatal(err)
	}
	// Recreate the gateway for each request: no process-local session state.
	send := func(req *http.Request, status int) *httptest.ResponseRecorder {
		t.Helper()
		h := NewS3Handler(manager, balance, presigner.NewPresigner(0, 0), store, "", "", nil, false, false, true, "")
		router := mux.NewRouter()
		h.RegisterS3Routes(router)
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != status {
			t.Fatalf("%s %s: want %d got %d: %s", req.Method, req.URL, status, res.Code, res.Body)
		}
		return res
	}
	start := func() string {
		t.Helper()
		req := httptest.NewRequest("POST", "/virtual/key?uploads", nil)
		req.Header.Set("Content-Type", "text/plain")
		req.Header.Set("X-Amz-Meta-Test", "value")
		res := send(req, 200)
		var created InitiateMultipartUploadResult
		if err := xml.Unmarshal(res.Body.Bytes(), &created); err != nil || !strings.HasPrefix(created.UploadID, replicaMultipartPrefix) {
			t.Fatalf("bad initiation: %s", res.Body)
		}
		return created.UploadID
	}
	part := func(id string, status int) {
		t.Helper()
		res := send(trailerRequest("/virtual/key?partNumber=1&uploadId="+id, "aws-chunked", "x-amz-checksum-crc32", "11", crc32Frame), status)
		if status == 200 && (res.Header().Get("ETag") != `"part-primary"` || res.Header().Get("X-Amz-Checksum-Crc32") == "") {
			t.Fatalf("bad part headers %v", res.Header())
		}
	}
	finish := func(id string, status int) {
		t.Helper()
		send(httptest.NewRequest("POST", "http://virtual.s3.test/key?uploadId="+id, strings.NewReader(`<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"part-primary"</ETag></Part></CompleteMultipartUpload>`)), status)
	}
	send(httptest.NewRequest("PUT", "/virtual/key?partNumber=1&uploadId=unknown", strings.NewReader("x")), 404)
	id := start()
	part(id, 200)
	if _, err := store.GetVirtualBucketMapping("virtual", "key"); err == nil {
		t.Fatal("premature publication")
	}
	for _, target := range []string{"/other/key", "/virtual/wrong"} {
		send(httptest.NewRequest("DELETE", target+"?uploadId="+id, nil), 404)
	}
	list := send(httptest.NewRequest("GET", "http://virtual.s3.test/key?uploadId="+id, nil), 200)
	var parts ListPartsResult
	if err := xml.Unmarshal(list.Body.Bytes(), &parts); err != nil || len(parts.Parts) != 1 || parts.Parts[0].ETag != `"part-primary"` || parts.Parts[0].Size != 11 {
		t.Fatalf("bad list: %s", list.Body)
	}
	failPart.Store(true)
	part(id, 500)
	finish(id, 400)
	failPart.Store(false)
	part(id, 200)
	finish(id, 200)
	mapping, err := store.GetVirtualBucketMapping("virtual", "key")
	if err != nil {
		t.Fatal(err)
	}
	if uploaded.Load() != 5 || completed.Load() != 2 || mapping.RealBucketName != "primary" {
		t.Fatalf("unexpected backend counts or mapping: %+v", mapping)
	}
	for _, name := range []string{"primary", "backup"} {
		obj, err := store.GetObjectInfoInBucket(mapping.RealObjectKey, name)
		if err != nil || obj.Size != 11 || obj.ContentType != "text/plain" || obj.Metadata["test"] != "value" || obj.ETag != `"object-`+name+`"` {
			t.Fatalf("bad published object: %+v %v", obj, err)
		}
	}
	send(httptest.NewRequest("DELETE", "/virtual/key?uploadId="+id, nil), 404)
	id = start()
	part(id, 200)
	failComplete.Store(true)
	finish(id, 500)
	if aborted.Load() != 1 || deleted.Load() == 0 {
		t.Fatalf("partial completion not cleaned up: aborts=%d deletes=%d", aborted.Load(), deleted.Load())
	}
	id = start()
	failAbort.Store(true)
	send(httptest.NewRequest("DELETE", "/virtual/key?uploadId="+id, nil), 500)
	failAbort.Store(false)
	send(httptest.NewRequest("DELETE", "/virtual/key?uploadId="+id, nil), 204)
	session, err := store.GetUploadSession(id)
	if err != nil || session.Status != "aborted" {
		t.Fatalf("failed to retry abort: %+v %v", session, err)
	}
	id = start()
	if err := database.GetDB().Model(&storage.UploadSession{}).Where("upload_id = ?", id).Update("expires_at", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	session, err = store.GetUploadSession(id)
	if err != nil {
		t.Fatal(err)
	}
	send(httptest.NewRequest("GET", "/virtual/key?uploadId="+id, nil), 404)
	cleaner := NewS3Handler(manager, balance, presigner.NewPresigner(0, 0), store, "", "", nil, false, false, true, "")
	before := aborted.Load()
	if err := cleaner.abortExpiredReplicaUpload(session); err != nil {
		t.Fatal(err)
	}
	if err := cleaner.abortExpiredReplicaUpload(session); err != nil {
		t.Fatal(err)
	}
	if aborted.Load() != before+2 {
		t.Fatal("expired session was not cleaned exactly once")
	}
	// A legacy ID must not delete or complete over the live generation.
	for _, method := range []string{"DELETE", "POST"} {
		send(httptest.NewRequest(method, "/virtual/key?uploadId=legacy", nil), 404)
	}
	current, err := store.GetVirtualBucketMapping("virtual", "key")
	if err != nil || current.RealObjectKey != mapping.RealObjectKey {
		t.Fatalf("lost old generation: %+v %v", current, err)
	}
}
