package api

import (
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/DullJZ/s3-balance/internal/bucket"
	"github.com/DullJZ/s3-balance/internal/config"
	"github.com/DullJZ/s3-balance/internal/database"
	"github.com/DullJZ/s3-balance/internal/storage"
	"github.com/DullJZ/s3-balance/pkg/presigner"
	"github.com/gorilla/mux"
)

type mirrorBackend struct {
	name                         string
	mu                           sync.Mutex
	objects                      map[string]string
	failPut, failGet, failDelete atomic.Bool
}

func (b *mirrorBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/"+b.name+"/")
	if key == r.URL.Path {
		http.Error(w, "wrong target", 400)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch r.Method {
	case "PUT":
		data, err := io.ReadAll(r.Body)
		if err != nil || b.failPut.Load() {
			w.WriteHeader(400)
			return
		}
		b.objects[key] = string(data)
		w.Header().Set("ETag", `"`+b.name+`"`)
	case "GET", "HEAD":
		if b.failGet.Load() {
			w.WriteHeader(503)
			return
		}
		data, ok := b.objects[key]
		if !ok {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("ETag", `"`+b.name+`"`)
		w.Header().Set("X-Amz-Meta-Example", "copied")
		io.WriteString(w, data)
	case "DELETE":
		if b.failDelete.Load() {
			w.WriteHeader(403)
			return
		}
		delete(b.objects, key)
		w.WriteHeader(204)
	default:
		w.WriteHeader(405)
	}
}

func (b *mirrorBackend) check(t *testing.T, count int, key, data string) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	got, ok := b.objects[key]
	if len(b.objects) != count || key != "" && (!ok || got != data) {
		t.Fatalf("%s: expected %d objects including %q=%q, got %v", b.name, count, key, data, b.objects)
	}
}

func TestReplicatedWrites(t *testing.T) {
	if err := database.Initialize(&config.DatabaseConfig{Type: "sqlite", DSN: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, AutoMigrate: true, LogLevel: "silent"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	store := storage.NewService(database.GetDB())
	cfg := &config.Config{Buckets: []config.BucketConfig{
		{Name: "virtual", Virtual: true, Enabled: true, Replication: &config.ReplicationConfig{Primary: "primary", Backups: []string{"second", "third"}}},
		{Name: "alias", Virtual: true, Enabled: true},
	}}
	var backends []*mirrorBackend
	for _, name := range []string{"primary", "second", "third"} {
		b := &mirrorBackend{name: name, objects: map[string]string{}}
		backends = append(backends, b)
		srv := httptest.NewServer(b)
		t.Cleanup(srv.Close)
		cfg.Buckets = append(cfg.Buckets, config.BucketConfig{Name: name, Enabled: true, PathStyle: true, Endpoint: srv.URL, Region: "us-east-1", AccessKeyID: "test", SecretAccessKey: "test-secret", MaxSizeBytes: 128})
	}
	manager, err := bucket.NewManager(cfg, nil, store)
	if err != nil {
		t.Fatal(err)
	}
	h := NewS3Handler(manager, nil, presigner.NewPresigner(0, 0), store, "test", "test-secret", nil, true, true, true, "")
	router := mux.NewRouter()
	h.RegisterS3Routes(router)
	send := func(method, url, body string, want int, headers ...http.Header) *httptest.ResponseRecorder {
		t.Helper()
		resp := signedBucketRequest(t, router, method, url, body, true, headers...)
		if resp.Code != want {
			t.Fatalf("%s %s: got %d want %d: %s", method, url, resp.Code, want, resp.Body)
		}
		return resp
	}
	path, host := "http://s3.test/virtual/file", "http://virtual.s3.test/file"
	mapping := func(key string) string {
		t.Helper()
		m, err := store.GetVirtualBucketMapping("virtual", key)
		if err != nil || m.RealBucketName != "primary" {
			t.Fatalf("bad mapping %v %v", m, err)
		}
		return m.RealObjectKey
	}
	// A pre-existing mapping is readable and is not retroactively mirrored.
	backends[0].objects["file"] = "original"
	if err := store.RecordObject("file", "primary", 8, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateVirtualBucketMapping("virtual", "file", "primary", "file"); err != nil {
		t.Fatal(err)
	}
	if got := send("GET", host, "", 200).Body.String(); got != "original" {
		t.Fatal(got)
	}
	backends[2].failPut.Store(true)
	send("PUT", path, "rejected", 503)
	backends[0].check(t, 1, "file", "original")
	backends[1].check(t, 0, "", "")
	backends[2].check(t, 0, "", "")
	if mapping("file") != "file" {
		t.Fatal("legacy mapping changed on failure")
	}
	backends[2].failPut.Store(false)
	if got := send("PUT", host, "version1", 200).Header().Get("ETag"); got != `"primary"` {
		t.Fatal(got)
	}
	first := mapping("file")
	for _, b := range backends {
		b.check(t, 1, first, "version1")
	}
	backends[2].failPut.Store(true)
	send("PUT", host, "failed overwrite", 503)
	send("PUT", "http://s3.test/virtual/never", "failed create", 503)
	send("GET", "http://virtual.s3.test/never", "", 404)
	backends[2].failPut.Store(false)
	if mapping("file") != first {
		t.Fatal("failed overwrite switched generation")
	}
	for _, b := range backends {
		b.check(t, 1, first, "version1")
	}
	backends[0].failGet.Store(true)
	backends[1].failGet.Store(true)
	if got := send("GET", path, "", 200).Body.String(); got != "version1" {
		t.Fatal(got)
	}
	send("PUT", "http://s3.test/virtual/copy", "", 200, http.Header{"X-Amz-Copy-Source": {"/virtual/file"}})
	copyKey := mapping("copy")
	if copyKey == first {
		t.Fatal("copy should be an independent generation")
	}
	for _, b := range backends {
		b.check(t, 2, copyKey, "version1")
	}
	backends[0].failGet.Store(false)
	backends[1].failGet.Store(false)
	send("PUT", "http://s3.test/alias/ref", "", 200, http.Header{"X-Amz-Copy-Source": {"/virtual/file"}})
	send("PUT", path, "version2", 200)
	second := mapping("file")
	if second == first {
		t.Fatal("overwrote a published generation")
	}
	for _, b := range backends {
		b.check(t, 3, second, "version2")
	}
	if got := send("GET", "http://alias.s3.test/ref", "", 200).Body.String(); got != "version1" {
		t.Fatal(got)
	}
	send("DELETE", "http://alias.s3.test/ref", "", 204)
	for _, b := range backends {
		b.check(t, 2, second, "version2")
	}
	var list ListBucketV2Result
	if err := xml.Unmarshal(send("GET", "http://virtual.s3.test/?list-type=2", "", 200).Body.Bytes(), &list); err != nil || len(list.Contents) != 2 {
		t.Fatalf("list: %+v, %v", list, err)
	}
	send("DELETE", "http://s3.test/virtual", "", 409)
	send("PUT", host, strings.Repeat("x", 129), 507)
	backends[1].failDelete.Store(true)
	send("DELETE", host, "", 204)
	send("GET", host, "", 404)
	if jobs, err := store.PendingReplicaCleanup(10); err != nil || len(jobs) != 1 || jobs[0].Bucket != "second" {
		t.Fatalf("pending: %v, %v", jobs, err)
	}
	backends[1].failDelete.Store(false)
	h.cleanReplicas(t.Context())
	for _, b := range backends {
		b.check(t, 1, copyKey, "version1")
	}
	send("POST", "http://s3.test/virtual?delete", "<Delete><Object><Key>copy</Key></Object></Delete>", 200)
	for _, b := range backends {
		b.check(t, 0, "", "")
	}

	// A concurrent generation must fit alongside outstanding reservations.
	targets, err := h.replicaTargets("virtual")
	if err != nil {
		t.Fatal(err)
	}
	release, err := h.reserveReplicaSpace(targets, 100)
	if err != nil {
		t.Fatal(err)
	}
	send("PUT", path, strings.Repeat("x", 40), 507)
	release()
	send("PUT", path, "", 200)
	empty := mapping("file")
	for _, b := range backends {
		b.check(t, 1, empty, "")
	}

	// Reloading placement affects subsequent writes, not the live generation.
	cfg.Buckets[0].Replication.Backups = []string{"second"}
	if err := manager.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	backends[0].failGet.Store(true)
	backends[1].failGet.Store(true)
	send("GET", host, "", 200)
	backends[0].failGet.Store(false)
	backends[1].failGet.Store(false)
	send("PUT", host, "new-policy", 200)
	newKey := mapping("file")
	backends[0].check(t, 1, newKey, "new-policy")
	backends[1].check(t, 1, newKey, "new-policy")
	backends[2].check(t, 0, "", "")
}
