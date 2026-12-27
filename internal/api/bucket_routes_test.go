package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DullJZ/s3-balance/internal/bucket"
	"github.com/DullJZ/s3-balance/internal/config"
	"github.com/DullJZ/s3-balance/internal/database"
	"github.com/DullJZ/s3-balance/internal/storage"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/gorilla/mux"
)

func bucketRoutesFixture(t *testing.T, backendURL string) (*mux.Router, *storage.Service) {
	t.Helper()
	if err := database.Initialize(&config.DatabaseConfig{Type: "sqlite", DSN: "file:" + t.Name() + "?mode=memory&cache=shared", AutoMigrate: true, LogLevel: "silent", MaxOpenConns: 1, MaxIdleConns: 1}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	store := storage.NewService(database.DB)
	manager, err := bucket.NewManager(&config.Config{Buckets: []config.BucketConfig{
		{Name: "logical", Enabled: true, Virtual: true},
		{Name: "physical", Enabled: true, PathStyle: true, Endpoint: backendURL, Region: "us-east-1", AccessKeyID: "test", SecretAccessKey: "test-secret"},
	}}, nil, store)
	if err != nil {
		t.Fatal(err)
	}
	h := NewS3Handler(manager, nil, nil, store, "test", "test-secret", nil, true, true, true, "")
	router := mux.NewRouter()
	h.RegisterS3Routes(router)
	return router, store
}

func signedBucketRequest(t *testing.T, router http.Handler, method, target, body string, sign bool, headers ...http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for _, header := range headers {
		for name, values := range header {
			for _, value := range values {
				req.Header.Add(name, value)
			}
		}
	}
	if sign {
		digest := sha256.Sum256([]byte(body))
		hash := hex.EncodeToString(digest[:])
		req.Header.Set("X-Amz-Content-Sha256", hash)
		if err := v4.NewSigner().SignHTTP(context.Background(), aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test-secret"}, req, hash, "s3", "us-east-1", time.Now(), func(o *v4.SignerOptions) {
			o.DisableURIPathEscaping = true
		}); err != nil {
			t.Fatal(err)
		}
	}
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	return resp
}

func TestPresignedBucketListing(t *testing.T) {
	router, _ := bucketRoutesFixture(t, "")
	credentials := aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test-secret"}
	for _, target := range []string{"http://example.test/logical", "http://logical.example.test:8080/"} {
		t.Run(target, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				age  time.Duration
				want int
			}{
				{"still valid after five minutes", 30 * time.Minute, http.StatusOK},
				{"expired", 61 * time.Minute, http.StatusForbidden},
			} {
				t.Run(tc.name, func(t *testing.T) {
					req := httptest.NewRequest(http.MethodGet, target+"?list-type=2&X-Amz-Expires=3600", nil)
					signed, _, err := v4.NewSigner().PresignHTTP(req.Context(), credentials, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", time.Now().Add(-tc.age), func(o *v4.SignerOptions) {
						o.DisableURIPathEscaping = true
					})
					if err != nil {
						t.Fatal(err)
					}
					resp := httptest.NewRecorder()
					router.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, signed, nil))
					if resp.Code != tc.want {
						t.Fatalf("status = %d, want %d: %s", resp.Code, tc.want, resp.Body)
					}
					if tc.want == http.StatusForbidden {
						checkAuthFailure(t, resp, "AccessDenied", "Request has expired")
					}
				})
			}
		})
	}
}

func TestSignedBucketListingV2AndV1(t *testing.T) {
	router, store := bucketRoutesFixture(t, "")
	for _, key := range []string{"z", "m/2", "a", "m/1", "b"} {
		if err := store.RecordObjectWithETag(key, "physical", 10, nil, `"fixture-etag"`, ""); err != nil {
			t.Fatal(err)
		}
		if err := store.CreateVirtualBucketMapping("logical", key, "physical", key); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.CreateVirtualBucketMapping("logical", "0-wrong-bucket", "other", "a"); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"http://example.test/logical", "http://logical.example.test:8080/"} {
		t.Run(target, func(t *testing.T) {
			list := func(query string, expectedStatus int) ListBucketV2Result {
				t.Helper()
				resp := signedBucketRequest(t, router, http.MethodGet, target+"?"+query, "", true)
				if resp.Code != expectedStatus {
					t.Fatalf("%s: %d %s", query, resp.Code, resp.Body)
				}
				var result ListBucketV2Result
				if expectedStatus == 200 {
					if err := xml.Unmarshal(resp.Body.Bytes(), &result); err != nil {
						t.Fatal(err)
					}
				}
				return result
			}
			query := "list-type=2&delimiter=%2F&max-keys=2"
			first := list(query, 200)
			if first.Name != "logical" || first.KeyCount != 2 || !first.IsTruncated || first.NextContinuationToken == "" || len(first.Contents) != 2 || first.Contents[0].Key != "a" || first.Contents[1].Key != "b" || first.Contents[0].ETag != `"fixture-etag"` {
				t.Fatalf("first page: %+v", first)
			}
			token := url.QueryEscape(first.NextContinuationToken)
			second := list(query+"&continuation-token="+token, 200)
			if second.KeyCount != 2 || second.IsTruncated || len(second.Contents) != 1 || second.Contents[0].Key != "z" || !reflect.DeepEqual(second.CommonPrefixes, []CommonPrefix{{Prefix: "m/"}}) {
				t.Fatalf("second page: %+v", second)
			}
			prefixPage := list("list-type=2&delimiter=%2F&max-keys=1&start-after=b&encoding-type=url", 200)
			if prefixPage.KeyCount != 1 || !prefixPage.IsTruncated || !reflect.DeepEqual(prefixPage.CommonPrefixes, []CommonPrefix{{Prefix: "m%2F"}}) {
				t.Fatalf("encoded prefix-only page: %+v", prefixPage)
			}
			list(query+"&prefix=other&continuation-token="+token, 400)
			list(query+"&continuation-token=invalid", 400)
			zero := list("list-type=2&max-keys=0", 200)
			if zero.KeyCount != 0 || zero.IsTruncated {
				t.Fatalf("zero page: %+v", zero)
			}
			v1 := signedBucketRequest(t, router, http.MethodGet, target+"?marker=m%2F2", "", true)
			if v1.Code != 200 || !strings.Contains(v1.Body.String(), "<Marker>m/2</Marker>") || strings.Contains(v1.Body.String(), "<KeyCount>") {
				t.Fatalf("V1: %d %s", v1.Code, v1.Body)
			}
			location := signedBucketRequest(t, router, http.MethodGet, target+"?location", "", true)
			if location.Code != 200 || !strings.Contains(location.Body.String(), `<LocationConstraint xmlns="`+s3Namespace+`"`) {
				t.Fatalf("location: %d %s", location.Code, location.Body)
			}
			unsigned := signedBucketRequest(t, router, http.MethodGet, target+"?list-type=2", "", false)
			if unsigned.Code != 403 {
				t.Fatalf("unsigned listing: %d %s", unsigned.Code, unsigned.Body)
			}
		})
	}
	public := signedBucketRequest(t, router, http.MethodGet, "http://example.test/", "", false)
	if public.Code != 200 || !strings.Contains(public.Body.String(), "ListAllMyBucketsResult") {
		t.Fatalf("service root: %d %s", public.Code, public.Body)
	}
}

func TestBatchDeleteHandlesSharedAndFailingTargets(t *testing.T) {
	var mu sync.Mutex
	var deletes []string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodDelete {
			t.Errorf("unexpected backend method %s", r.Method)
		}
		deletes = append(deletes, r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/failure") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()
	router, store := bucketRoutesFixture(t, backend.URL)
	for key, target := range map[string]string{"alias": "shared", "logical/key +": "shared", "fails": "failure"} {
		if err := store.CreateVirtualBucketMapping("logical", key, "physical", target); err != nil {
			t.Fatal(err)
		}
	}
	badBody := `<Delete><Object><Key>logical/key +</Key></Object><Object><Key>alias</Key></Object></Delete>`
	for name, value := range map[string]string{"Content-MD5": "AAAAAAAAAAAAAAAAAAAAAA==", "X-Amz-Checksum-Crc32": "AAAAAA=="} {
		resp := signedBucketRequest(t, router, http.MethodPost, "http://example.test/logical/?delete", badBody, true, http.Header{name: {value}})
		if resp.Code != 400 || !strings.Contains(resp.Body.String(), "<Code>BadDigest</Code>") {
			t.Fatalf("bad %s response: %d %s", name, resp.Code, resp.Body)
		}
		if _, err := store.GetVirtualBucketMapping("logical", "alias"); err != nil {
			t.Fatalf("mismatched checksum mutated the batch: %v", err)
		}
	}
	body := `<Delete><Object><Key>alias</Key></Object><Object><Key>missing</Key></Object><Object><Key>fails</Key></Object><Object><Key>alias</Key><VersionId>1</VersionId></Object><Quiet>true</Quiet></Delete>`
	resp := signedBucketRequest(t, router, http.MethodPost, "http://example.test/logical/?delete", body, true)
	var result deleteObjectsResult
	if resp.Code != 200 || xml.Unmarshal(resp.Body.Bytes(), &result) != nil || len(result.Deleted) != 0 || len(result.Errors) != 2 || result.Errors[0].Key != "fails" || result.Errors[1].Code != "NotImplemented" {
		t.Fatalf("batch response: %d %s", resp.Code, resp.Body)
	}
	if _, err := store.GetVirtualBucketMapping("logical", "fails"); err != nil {
		t.Fatalf("failed deletion lost its mapping: %v", err)
	}
	resp = signedBucketRequest(t, router, http.MethodPost, "http://logical.example.test/?delete", `<Delete><Object><Key>absent</Key></Object></Delete>`, true)
	if resp.Code != 200 || !strings.Contains(resp.Body.String(), "<Key>absent</Key>") {
		t.Fatalf("host-style batch response: %d %s", resp.Code, resp.Body)
	}
	resp = signedBucketRequest(t, router, http.MethodDelete, "http://logical.example.test/logical/key%20%2B", "", true)
	if resp.Code != http.StatusNoContent {
		t.Fatalf("signed host-style delete: %d %s", resp.Code, resp.Body)
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(deletes, []string{"/physical/failure", "/physical/shared"}) {
		t.Fatalf("physical deletions: %v", deletes)
	}
}
