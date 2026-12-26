package api

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DullJZ/s3-balance/internal/balancer"
	"github.com/DullJZ/s3-balance/internal/bucket"
	"github.com/DullJZ/s3-balance/internal/config"
	"github.com/DullJZ/s3-balance/internal/database"
	"github.com/DullJZ/s3-balance/internal/storage"
	"github.com/DullJZ/s3-balance/pkg/presigner"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/gorilla/mux"
)

func desktopReplayRouter(t *testing.T) *mux.Router {
	t.Helper()
	endpoint := os.Getenv("S3_BALANCE_DESKTOP_TEST_BACKEND")
	if endpoint == "" {
		var mu sync.Mutex
		objects := make(map[string]string)
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			body, exists := objects[r.URL.Path]
			switch r.Method {
			case http.MethodPut:
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read backend PUT: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				objects[r.URL.Path] = string(data)
				w.Header().Set("ETag", fmt.Sprintf(`"%x"`, md5.Sum(data)))
			case http.MethodGet, http.MethodHead:
				if !exists {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("ETag", fmt.Sprintf(`"%x"`, md5.Sum([]byte(body))))
				http.ServeContent(w, r, "fixture.txt", time.Time{}, strings.NewReader(body))
			case http.MethodDelete:
				delete(objects, r.URL.Path)
				w.WriteHeader(http.StatusNoContent)
			default:
				t.Errorf("unexpected backend request: %s %s", r.Method, r.URL)
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
		}))
		t.Cleanup(backend.Close)
		endpoint = backend.URL
	}
	if err := database.Initialize(&config.DatabaseConfig{Type: "sqlite", DSN: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, AutoMigrate: true, LogLevel: "silent"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	store := storage.NewService(database.GetDB())
	cfg := &config.Config{
		Buckets: []config.BucketConfig{
			{Name: "logical", Virtual: true, Enabled: true},
			{Name: "physical", Endpoint: endpoint, Enabled: true, PathStyle: true, Region: "us-east-1", AccessKeyID: "test", SecretAccessKey: "test-secret", MaxSizeBytes: 1 << 30},
		},
		Balancer: config.BalancerConfig{Strategy: "round-robin"},
	}
	manager, err := bucket.NewManager(cfg, nil, store)
	if err != nil {
		t.Fatal(err)
	}
	balance, err := balancer.NewBalancer(manager, &cfg.Balancer)
	if err != nil {
		t.Fatal(err)
	}
	gateway := NewS3Handler(manager, balance, presigner.NewPresigner(0, 0), store, "test", "test-secret", nil, true, true, true, "")
	router := mux.NewRouter()
	gateway.RegisterS3Routes(router)
	return router
}

// desktopReplay signs the source-derived request shape with the project's SDK;
// it does not run either client's signing or HTTP stack.
func desktopReplay(t *testing.T, router http.Handler, method, target, body, payloadHash string, headers http.Header) *httptest.ResponseRecorder {
	t.Helper()
	if payloadHash == "" {
		return signedBucketRequest(t, router, method, target, body, true, headers)
	}
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if headers != nil {
		req.Header = headers.Clone()
	}
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if err := v4.NewSigner().SignHTTP(req.Context(), aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test-secret"}, req, payloadHash, "s3", "us-east-1", time.Now(), func(o *v4.SignerOptions) {
		o.DisableURIPathEscaping = true
	}); err != nil {
		t.Fatal(err)
	}
	out := httptest.NewRecorder()
	router.ServeHTTP(out, req)
	return out
}

func desktopStatus(t *testing.T, r *httptest.ResponseRecorder, want int) {
	t.Helper()
	if r.Code != want {
		t.Fatalf("HTTP %d, want %d: %s", r.Code, want, r.Body)
	}
}

// WinSCP 6.7.2 (980c4c55bb326c6fc97b51e1829ac0c23f5d983a):
// https://github.com/winscp/winscp/blob/980c4c55bb326c6fc97b51e1829ac0c23f5d983a/source/core/S3FileSystem.cpp
// https://github.com/winscp/winscp/blob/980c4c55bb326c6fc97b51e1829ac0c23f5d983a/libs/libs3/src/request.c
// Cyberduck 9.7.0 (dc03891393eb93e56bb63743beb3d53f24a9d6b8) with JetS3t 0.9.42:
// https://github.com/iterate-ch/cyberduck/tree/dc03891393eb93e56bb63743beb3d53f24a9d6b8/s3/src/main/java/ch/cyberduck/core/s3
func TestDesktopClientReplay(t *testing.T) {
	router := desktopReplayRouter(t)
	for _, tc := range []struct {
		name, root, bucketRoot, objectRoot string
		query                              url.Values
	}{
		{
			name: "WinSCP", root: "https://s3.test/", bucketRoot: "https://logical.s3.test/", objectRoot: "https://logical.s3.test/",
			query: url.Values{"prefix": {""}, "delimiter": {"/"}},
		},
		{
			name: "Cyberduck", root: "https://s3.test/", bucketRoot: "https://s3.test/logical", objectRoot: "https://s3.test/logical/",
			query: url.Values{"delimiter": {"/"}, "encoding-type": {"url"}, "max-keys": {"1000"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			do := func(method, target, body, hash string, headers http.Header) *httptest.ResponseRecorder {
				t.Helper()
				return desktopReplay(t, router, method, target, body, hash, headers)
			}
			if tc.name == "WinSCP" {
				desktopStatus(t, do(http.MethodGet, tc.root+"?max-keys=1", "", "", nil), http.StatusOK)
				desktopStatus(t, do(http.MethodGet, tc.bucketRoot+"?delimiter=%2F&max-keys=1&prefix=", "", "", nil), http.StatusOK)
			}
			root := do(http.MethodGet, tc.root, "", "", nil)
			desktopStatus(t, root, http.StatusOK)
			var all ListBucketsResult
			if err := xml.Unmarshal(root.Body.Bytes(), &all); err != nil || len(all.Buckets.Bucket) != 1 || all.Buckets.Bucket[0].Name != "logical" {
				t.Fatalf("service listing: %v, %s", err, root.Body)
			}

			prefix := fmt.Sprintf("%s-%d/", strings.ToLower(tc.name), time.Now().UnixNano())
			key := prefix + "fixture.txt"
			if tc.name == "WinSCP" {
				key = prefix + "fixture +.txt"
				stat := do(http.MethodGet, tc.bucketRoot+"?prefix="+strings.ReplaceAll(url.QueryEscape(key), "+", "%20")+"&delimiter=%2F&max-keys=1", "", "", nil)
				desktopStatus(t, stat, http.StatusOK)
				var existing ListBucketResult
				if err := xml.Unmarshal(stat.Body.Bytes(), &existing); err != nil || len(existing.Contents) != 0 {
					t.Fatalf("initial WinSCP overwrite check: %v, %s", err, stat.Body)
				}
			}
			objectPath := (&url.URL{Path: "/" + key}).EscapedPath()[1:]
			objectPath = strings.ReplaceAll(objectPath, "+", "%2B")
			const body = "desktop upload fixture\n"
			put := do(http.MethodPut, tc.objectRoot+objectPath, body, "UNSIGNED-PAYLOAD", http.Header{"Content-Type": {"text/plain"}})
			desktopStatus(t, put, http.StatusOK)
			if want := fmt.Sprintf(`"%x"`, md5.Sum([]byte(body))); put.Header().Get("ETag") != want {
				t.Fatalf("PUT ETag = %q, want %q", put.Header().Get("ETag"), want)
			}
			t.Cleanup(func() { do(http.MethodDelete, tc.objectRoot+objectPath, "", "", nil) })

			q := tc.query
			q.Set("prefix", prefix)
			listed := do(http.MethodGet, tc.bucketRoot+"?"+q.Encode(), "", "", nil)
			desktopStatus(t, listed, http.StatusOK)
			var list ListBucketResult
			wantKey := key
			if tc.name == "Cyberduck" {
				wantKey = strings.ReplaceAll(url.QueryEscape(key), "+", "%20")
			}
			if err := xml.Unmarshal(listed.Body.Bytes(), &list); err != nil || list.IsTruncated || len(list.Contents) != 1 || list.Contents[0].Key != wantKey || list.Contents[0].Size != int64(len(body)) {
				t.Fatalf("object listing: %v, %s", err, listed.Body)
			}
			get := do(http.MethodGet, tc.objectRoot+objectPath, "", "", nil)
			desktopStatus(t, get, http.StatusOK)
			if get.Body.String() != body {
				t.Fatalf("object bytes = %q", get.Body.String())
			}
			rangeValue := "bytes=4-"
			if tc.name == "Cyberduck" {
				rangeValue += fmt.Sprint(len(body) - 1)
			}
			part := do(http.MethodGet, tc.objectRoot+objectPath, "", "", http.Header{"Range": {rangeValue}})
			desktopStatus(t, part, http.StatusPartialContent)
			if part.Body.String() != body[4:] || part.Header().Get("Content-Range") != fmt.Sprintf("bytes 4-%d/%d", len(body)-1, len(body)) {
				t.Fatalf("resumed download: %v %q", part.Header(), part.Body.String())
			}
			if tc.name == "WinSCP" {
				dst := tc.objectRoot + prefix + "renamed.txt"
				copied := do(http.MethodPut, dst, "", "", http.Header{"X-Amz-Copy-Source": {"/logical/" + objectPath}})
				desktopStatus(t, copied, http.StatusOK)
				var result struct {
					XMLName xml.Name `xml:"CopyObjectResult"`
					ETag    string   `xml:"ETag"`
				}
				if err := xml.Unmarshal(copied.Body.Bytes(), &result); err != nil || result.ETag != put.Header().Get("ETag") {
					t.Fatalf("copy response: %v, %s", err, copied.Body)
				}
				t.Cleanup(func() { do(http.MethodDelete, dst, "", "", nil) })
				desktopStatus(t, do(http.MethodDelete, tc.objectRoot+objectPath, "", "", nil), http.StatusNoContent)
				get := do(http.MethodGet, dst, "", "", nil)
				desktopStatus(t, get, http.StatusOK)
				if get.Body.String() != body {
					t.Fatalf("renamed object bytes = %q", get.Body.String())
				}
				desktopStatus(t, do(http.MethodDelete, dst, "", "", nil), http.StatusNoContent)
			} else {
				desktopStatus(t, do(http.MethodDelete, tc.objectRoot+objectPath, "", "", nil), http.StatusNoContent)
			}
			desktopStatus(t, do(http.MethodGet, tc.objectRoot+objectPath, "", "", nil), http.StatusNotFound)
		})
	}
}

func TestDesktopClientReplayListings(t *testing.T) {
	t.Run("WinSCP_V1_next_marker", func(t *testing.T) {
		router, store := bucketRoutesFixture(t, "")
		for i := 0; i < 1001; i++ {
			key := fmt.Sprintf("paged/%04d.txt", i)
			if err := store.RecordObjectWithETag(key, "physical", 1, nil, `"fixture"`, "text/plain"); err != nil {
				t.Fatal(err)
			}
			if err := store.CreateVirtualBucketMapping("logical", key, "physical", key); err != nil {
				t.Fatal(err)
			}
		}
		const target = "https://logical.s3.test/?delimiter=%2F&prefix=paged%2F"
		first := signedBucketRequest(t, router, http.MethodGet, target, "", true)
		desktopStatus(t, first, http.StatusOK)
		var page ListBucketResult
		if err := xml.Unmarshal(first.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if !page.IsTruncated || len(page.Contents) != 1000 || page.NextMarker == "" {
			t.Fatalf("WinSCP cannot advance: IsTruncated=%t, objects=%d, NextMarker=%q", page.IsTruncated, len(page.Contents), page.NextMarker)
		}
		next := signedBucketRequest(t, router, http.MethodGet, target+"&marker="+url.QueryEscape(page.NextMarker), "", true)
		desktopStatus(t, next, http.StatusOK)
		var last ListBucketResult
		if err := xml.Unmarshal(next.Body.Bytes(), &last); err != nil || last.IsTruncated || len(last.Contents) != 1 || last.Contents[0].Key != "paged/1000.txt" {
			t.Fatalf("WinSCP second page: %v, %s", err, next.Body)
		}
	})
	t.Run("Cyberduck_V1_url_encoded_keys", func(t *testing.T) {
		router, store := bucketRoutesFixture(t, "")
		const key = "folder/a + %.txt"
		if err := store.RecordObjectWithETag(key, "physical", 1, nil, `"fixture"`, "text/plain"); err != nil {
			t.Fatal(err)
		}
		if err := store.CreateVirtualBucketMapping("logical", key, "physical", key); err != nil {
			t.Fatal(err)
		}
		r := signedBucketRequest(t, router, http.MethodGet, "https://s3.test/logical?delimiter=%2F&encoding-type=url&max-keys=1000&prefix=folder%2F", "", true)
		desktopStatus(t, r, http.StatusOK)
		var page ListBucketResult
		if err := xml.Unmarshal(r.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if page.EncodingType != "url" || len(page.Contents) != 1 || page.Contents[0].Key != "folder%2Fa%20%2B%20%25.txt" {
			t.Fatalf("ListObjects V1 ignored encoding-type=url: %s", r.Body)
		}
	})
	for _, tc := range []struct {
		name, query, root, code string
		status                  int
	}{
		{"list_multipart_uploads", "uploads=&delimiter=%2F", "ListMultipartUploadsResult", "", http.StatusOK},
		{"bucket_versioning", "versioning", "VersioningConfiguration", "", http.StatusOK},
		{"object_lock_not_configured", "object-lock=", "Error", "ObjectLockConfigurationNotFoundError", http.StatusNotFound},
	} {
		t.Run("Cyberduck_"+tc.name, func(t *testing.T) {
			router, _ := bucketRoutesFixture(t, "")
			for _, target := range []string{"https://s3.test/logical", "https://s3.test/logical/", "https://logical.s3.test/"} {
				target += "?" + tc.query
				r := signedBucketRequest(t, router, http.MethodGet, target, "", true)
				var reply struct {
					XMLName xml.Name
					Code    string `xml:"Code"`
				}
				err := xml.Unmarshal(r.Body.Bytes(), &reply)
				if err != nil || r.Code != tc.status || reply.XMLName.Local != tc.root || reply.Code != tc.code || (tc.code == "" && reply.XMLName.Space != s3Namespace) {
					t.Fatalf("%s returned HTTP %d <%s> code %q, want HTTP %d <%s> code %q (parse error: %v)", target, r.Code, reply.XMLName.Local, reply.Code, tc.status, tc.root, tc.code, err)
				}
				desktopStatus(t, signedBucketRequest(t, router, http.MethodGet, target, "", false), http.StatusForbidden)
			}
			for _, bucket := range []string{"physical", "missing"} {
				r := signedBucketRequest(t, router, http.MethodGet, "https://s3.test/"+bucket+"?"+tc.query, "", true)
				if r.Code != http.StatusNotFound || !strings.Contains(r.Body.String(), "<Code>NoSuchBucket</Code>") {
					t.Fatalf("unexpected %s response: %d %s", bucket, r.Code, r.Body)
				}
			}
		})
	}
}

func TestDesktopClientReplayMultipart(t *testing.T) {
	if os.Getenv("S3_BALANCE_DESKTOP_TEST_BACKEND") == "" {
		t.Skip("requires an isolated S3 backend with a physical bucket")
	}
	for _, resume := range []bool{false, true} {
		name := "WinSCP"
		if resume {
			name = "Cyberduck_resume"
		}
		t.Run(name, func(t *testing.T) { desktopMultipartReplay(t, resume) })
	}
}

func desktopMultipartReplay(t *testing.T, resume bool) {
	router := desktopReplayRouter(t)
	key := fmt.Sprintf("desktop-multipart-%d.bin", time.Now().UnixNano())
	target := "https://logical.s3.test/" + key
	if resume {
		target = "https://s3.test/logical/" + key
	}
	do := func(method, suffix, body string) *httptest.ResponseRecorder {
		t.Helper()
		hash := ""
		if method == http.MethodPut || method == http.MethodPost {
			hash = "UNSIGNED-PAYLOAD"
		}
		var headers http.Header
		if resume && method == http.MethodPut {
			digest := md5.Sum([]byte(body))
			headers = http.Header{"Content-Md5": {base64.StdEncoding.EncodeToString(digest[:])}}
		}
		return desktopReplay(t, router, method, target+suffix, body, hash, headers)
	}
	initQuery := "?uploads"
	if resume {
		initQuery += "="
	}
	init := do(http.MethodPost, initQuery, "")
	desktopStatus(t, init, http.StatusOK)
	var started InitiateMultipartUploadResult
	if err := xml.Unmarshal(init.Body.Bytes(), &started); err != nil || started.UploadID == "" {
		t.Fatalf("multipart initiation: %v, %s", err, init.Body)
	}
	type completedPart struct {
		PartNumber int    `xml:"PartNumber"`
		ETag       string `xml:"ETag"`
	}
	var complete struct {
		XMLName xml.Name        `xml:"CompleteMultipartUpload"`
		Parts   []completedPart `xml:"Part"`
	}
	completed := false
	defer func() {
		if !completed {
			do(http.MethodDelete, "?uploadId="+started.UploadID, "")
		}
	}()
	partSize := 5 << 20
	if resume {
		partSize = 10 << 20
	}
	parts := []string{strings.Repeat("a", partSize), "last part"}
	for i, body := range parts {
		var suffix string
		if resume {
			suffix = fmt.Sprintf("?uploadId=%s&partNumber=%d", url.QueryEscape(started.UploadID), i+1)
		} else {
			suffix = fmt.Sprintf("?partNumber=%d&uploadId=%s", i+1, started.UploadID)
		}
		r := do(http.MethodPut, suffix, body)
		desktopStatus(t, r, http.StatusOK)
		etag := r.Header().Get("ETag")
		if etag == "" {
			t.Fatal("UploadPart did not return an ETag")
		}
		complete.Parts = append(complete.Parts, completedPart{PartNumber: i + 1, ETag: etag})
		if resume && i == 0 {
			listed := desktopReplay(t, router, http.MethodGet, "https://s3.test/logical?uploads=&delimiter=%2F&prefix="+url.QueryEscape(key), "", "", nil)
			desktopStatus(t, listed, http.StatusOK)
			var uploads ListMultipartUploadsResult
			if err := xml.Unmarshal(listed.Body.Bytes(), &uploads); err != nil || len(uploads.Uploads) != 1 || uploads.Uploads[0].Key != key || uploads.Uploads[0].UploadID != started.UploadID {
				t.Fatalf("Cyberduck discovery: %v, %s", err, listed.Body)
			}
			listedParts := do(http.MethodGet, "?uploadId="+url.QueryEscape(uploads.Uploads[0].UploadID), "")
			desktopStatus(t, listedParts, http.StatusOK)
			var existing ListPartsResult
			if err := xml.Unmarshal(listedParts.Body.Bytes(), &existing); err != nil || len(existing.Parts) != 1 || existing.Parts[0].PartNumber != 1 || existing.Parts[0].ETag != etag || existing.Parts[0].Size != int64(partSize) {
				t.Fatalf("Cyberduck existing parts: %v, %s", err, listedParts.Body)
			}
			complete.Parts = []completedPart{{PartNumber: existing.Parts[0].PartNumber, ETag: existing.Parts[0].ETag}}
		}
	}
	xmlBody, err := xml.Marshal(complete)
	if err != nil {
		t.Fatal(err)
	}
	finished := do(http.MethodPost, "?uploadId="+started.UploadID, string(xmlBody))
	desktopStatus(t, finished, http.StatusOK)
	completed = true
	defer func() { do(http.MethodDelete, "", "") }()
	var result CompleteMultipartUploadResult
	if err := xml.Unmarshal(finished.Body.Bytes(), &result); err != nil || result.ETag == "" {
		t.Fatalf("multipart completion: %v, %s", err, finished.Body)
	}
	get := do(http.MethodGet, "", "")
	desktopStatus(t, get, http.StatusOK)
	if get.Body.String() != strings.Join(parts, "") {
		t.Fatalf("multipart round trip bytes differ, received %d bytes", get.Body.Len())
	}
}
