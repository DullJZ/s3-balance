package api

import (
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/DullJZ/s3-balance/internal/balancer"
	"github.com/DullJZ/s3-balance/internal/bucket"
	"github.com/DullJZ/s3-balance/internal/config"
	"github.com/DullJZ/s3-balance/internal/database"
	"github.com/DullJZ/s3-balance/internal/storage"
	"github.com/DullJZ/s3-balance/pkg/presigner"
	"github.com/gorilla/mux"
)

const crc32Frame = "b\r\nhello world\r\n0\r\nx-amz-checksum-crc32:DUoRhQ==\r\n\r\n"

func trailerRequest(uri, encoding, checksum, length, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPut, uri, strings.NewReader(body))
	r.Header.Set("Content-Encoding", encoding)
	r.Header.Set("X-Amz-Content-Sha256", unsignedTrailerPayload)
	r.Header.Set("X-Amz-Decoded-Content-Length", length)
	r.Header.Set("X-Amz-Trailer", checksum)
	return r
}

func TestPrepareUploadPayload(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	for _, tc := range []struct {
		name, frame, trailer, length, encoding, mode, wantCode, wantBody string
	}{
		{"crc32", crc32Frame, "x-amz-checksum-crc32", "11", "aws-chunked", unsignedTrailerPayload, "", "hello world"},
		{"crc64nvme", "b\r\nhello world\r\n0\r\nx-amz-checksum-crc64nvme:jSnVw/bqjr4=\r\n\r\n", "x-amz-checksum-crc64nvme", "11", "aws-chunked", unsignedTrailerPayload, "", "hello world"},
		{"empty", "0\r\nx-amz-checksum-crc32:AAAAAA==\r\n\r\n", "x-amz-checksum-crc32", "0", "aws-chunked", unsignedTrailerPayload, "", ""},
		{"multiple chunks", "5\r\nhello\r\n6\r\n world\r\n0\r\nx-amz-checksum-crc32:DUoRhQ==\r\n\r\n", "x-amz-checksum-crc32", "11", "gzip, aws-chunked", unsignedTrailerPayload, "", "hello world"},
		{"bad crc", strings.Replace(crc32Frame, "DUoRhQ", "AAAAAA", 1), "x-amz-checksum-crc32", "11", "aws-chunked", unsignedTrailerPayload, "BadDigest", ""},
		{"truncated", crc32Frame[:len(crc32Frame)-2], "x-amz-checksum-crc32", "11", "aws-chunked", unsignedTrailerPayload, "InvalidRequest", ""},
		{"extra bytes", crc32Frame + "x", "x-amz-checksum-crc32", "11", "aws-chunked", unsignedTrailerPayload, "InvalidRequest", ""},
		{"extra trailer", strings.Replace(crc32Frame, "\r\n\r\n", "\r\nextra:value\r\n\r\n", 1), "x-amz-checksum-crc32", "11", "aws-chunked", unsignedTrailerPayload, "InvalidRequest", ""},
		{"wrong size larger", crc32Frame, "x-amz-checksum-crc32", "12", "aws-chunked", unsignedTrailerPayload, "InvalidRequest", ""},
		{"wrong size smaller", crc32Frame, "x-amz-checksum-crc32", "10", "aws-chunked", unsignedTrailerPayload, "InvalidRequest", ""},
		{"oversized", crc32Frame, "x-amz-checksum-crc32", strconv.FormatInt(maxStreamedUpload+1, 10), "aws-chunked", unsignedTrailerPayload, "EntityTooLarge", ""},
		{"unknown trailer", crc32Frame, "x-amz-checksum-unknown", "11", "aws-chunked", unsignedTrailerPayload, "InvalidRequest", ""},
		{"missing encoding", crc32Frame, "x-amz-checksum-crc32", "11", "gzip", unsignedTrailerPayload, "InvalidRequest", ""},
		{"signed mode", crc32Frame, "x-amz-checksum-crc32", "11", "aws-chunked", "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER", "InvalidRequest", ""},
		{"signed chunk extension", strings.Replace(crc32Frame, "b\r\n", "b;chunk-signature=abcd\r\n", 1), "x-amz-checksum-crc32", "11", "aws-chunked", unsignedTrailerPayload, "InvalidRequest", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := trailerRequest("/virtual/key", tc.encoding, tc.trailer, tc.length, tc.frame)
			r.Header.Set("X-Amz-Content-Sha256", tc.mode)
			payload, failure := prepareUploadPayload(r, "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY")
			if tc.wantCode != "" {
				if failure == nil || failure.code != tc.wantCode {
					t.Fatalf("error = %#v; want %s", failure, tc.wantCode)
				}
			} else {
				if failure != nil {
					t.Fatal(failure)
				}
				got, err := io.ReadAll(payload.body)
				if err != nil || string(got) != tc.wantBody || payload.length != int64(len(tc.wantBody)) {
					t.Errorf("body = %q, length = %d, err = %v", got, payload.length, err)
				}
				wantEncoding, _ := strings.CutSuffix(tc.encoding, ", aws-chunked")
				if tc.encoding == "aws-chunked" {
					wantEncoding = ""
				}
				if payload.contentEncoding != wantEncoding {
					t.Errorf("Content-Encoding = %q, want %q", payload.contentEncoding, wantEncoding)
				}
				payload.cleanup()
			}
			files, err := os.ReadDir(os.TempDir())
			if err != nil || len(files) != 0 {
				t.Errorf("spool files left after request: %v, %v", files, err)
			}
		})
	}
	r := httptest.NewRequest(http.MethodPut, "/virtual/key", strings.NewReader("ordinary body"))
	payload, failure := prepareUploadPayload(r, "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY")
	if failure != nil || payload.body != r.Body || payload.length != r.ContentLength {
		t.Fatal("ordinary upload did not retain the original body and length")
	}
}

const (
	signedTestAccessKey = "AKIAIOSFODNN7EXAMPLE"
	signedTestSecretKey = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	signedTestAuth      = "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=host;x-amz-content-sha256;x-amz-date;x-amz-decoded-content-length,Signature=b1e81bad8e91e2c3ecb398159784ee81ab5ae7ff96696e16e6db9e598b2bfe2c"
	signedPayloadFrame  = "b;chunk-signature=9acac2e235723b4a575612ae53dde870d188d94963de176b348129a15c967f54\r\nhello world\r\n0;chunk-signature=62b0a940de7877097386f3fa6cf45bdc31e6bcfe99a6b47fd9cd98703414d078\r\n\r\n"
	signedTestDate      = "20130524T000000Z"
)

func signedStreamRequest(frame, mode, trailer string) *http.Request {
	r := httptest.NewRequest(http.MethodPut, "/virtual/key", strings.NewReader(frame))
	r.Header.Set("Content-Encoding", "aws-chunked")
	r.Header.Set("X-Amz-Content-Sha256", mode)
	r.Header.Set("X-Amz-Date", signedTestDate)
	r.Header.Set("Authorization", signedTestAuth)
	r.Header.Set("X-Amz-Decoded-Content-Length", "11")
	if trailer != "" {
		r.Header.Set("X-Amz-Trailer", trailer)
	}
	return r
}

func TestPrepareSignedUploadPayload(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	valid := signedStreamRequest(signedPayloadFrame, signedPayload, "")
	payload, failure := prepareUploadPayload(valid, signedTestAccessKey, signedTestSecretKey)
	if failure != nil {
		t.Fatalf("valid signed stream rejected: %+v", failure)
	}
	body, err := io.ReadAll(payload.body)
	if err != nil || string(body) != "hello world" || payload.length != 11 || payload.contentEncoding != "" {
		t.Fatalf("decoded signed body = %q length=%d encoding=%q err=%v", body, payload.length, payload.contentEncoding, err)
	}
	payload.cleanup()

	badChunk := signedStreamRequest(strings.Replace(signedPayloadFrame, "9acac2", "000000", 1), signedPayload, "")
	if _, failure := prepareUploadPayload(badChunk, signedTestAccessKey, signedTestSecretKey); failure == nil || failure.code != "SignatureDoesNotMatch" {
		t.Fatalf("bad chunk signature error = %+v", failure)
	}
	badFinal := signedStreamRequest(strings.Replace(signedPayloadFrame, "62b0a940", "00000000", 1), signedPayload, "")
	if _, failure := prepareUploadPayload(badFinal, signedTestAccessKey, signedTestSecretKey); failure == nil || failure.code != "SignatureDoesNotMatch" {
		t.Fatalf("bad final chunk signature error = %+v", failure)
	}
	wrongLength := signedStreamRequest(signedPayloadFrame, signedPayload, "")
	wrongLength.Header.Set("X-Amz-Decoded-Content-Length", "10")
	if _, failure := prepareUploadPayload(wrongLength, signedTestAccessKey, signedTestSecretKey); failure == nil || failure.code != "InvalidRequest" {
		t.Fatalf("wrong decoded length error = %+v", failure)
	}
	truncated := signedStreamRequest(signedPayloadFrame[:len(signedPayloadFrame)-2], signedPayload, "")
	if _, failure := prepareUploadPayload(truncated, signedTestAccessKey, signedTestSecretKey); failure == nil || failure.code != "InvalidRequest" {
		t.Fatalf("truncated signed stream error = %+v", failure)
	}

	// Recreate the minio-go trailer fixture from its captured wire format.
	trailerFrame, trailerAuth, trailerSig := captureSignedTrailerFixture(t)
	trailerReq := signedStreamRequest(trailerFrame, signedTrailerPayload, "x-amz-checksum-crc32c")
	trailerReq.Header.Set("X-Amz-Date", "20261226T040211Z")
	trailerReq.Header.Set("Authorization", trailerAuth)
	payload, failure = prepareUploadPayload(trailerReq, "test", "test-secret")
	if failure != nil {
		t.Fatalf("valid signed trailer rejected: %+v", failure)
	}
	body, err = io.ReadAll(payload.body)
	if err != nil || string(body) != "hello world" || payload.checksumName != "x-amz-checksum-crc32c" || payload.checksumValue != "yZRlqg==" {
		t.Fatalf("signed trailer body=%q checksum=%q/%q err=%v", body, payload.checksumName, payload.checksumValue, err)
	}
	payload.cleanup()

	badTrailer := signedStreamRequest(strings.Replace(trailerFrame, trailerSig, "0000000000000000000000000000000000000000000000000000000000000000", 1), signedTrailerPayload, "x-amz-checksum-crc32c")
	badTrailer.Header.Set("X-Amz-Date", "20261226T040211Z")
	badTrailer.Header.Set("Authorization", trailerAuth)
	if _, failure := prepareUploadPayload(badTrailer, "test", "test-secret"); failure == nil || failure.code != "SignatureDoesNotMatch" {
		t.Fatalf("bad trailer signature error = %+v", failure)
	}
	badCRC := signedStreamRequest(strings.Replace(trailerFrame, "yZRlqg==", "AAAAAA==", 1), signedTrailerPayload, "x-amz-checksum-crc32c")
	badCRC.Header.Set("X-Amz-Date", "20261226T040211Z")
	badCRC.Header.Set("Authorization", trailerAuth)
	if _, failure := prepareUploadPayload(badCRC, "test", "test-secret"); failure == nil || failure.code != "SignatureDoesNotMatch" {
		t.Fatalf("tampered signed checksum error = %+v", failure)
	}
	// A correctly signed trailer carrying a wrong checksum must fail with BadDigest.
	wrong := &streamingSignature{
		signingKey:    deriveStreamingKey("test-secret", "20261226", "us-east-1", "s3"),
		seedSignature: "322f8928bb53447cd9725a7f4d69054e960d6f9c96a9b43ca86c7b7d989a25b2",
		amzDate:       "20261226T040211Z",
		scope:         "20261226/us-east-1/s3/aws4_request",
		verify:        true,
	}
	chunk1 := signedChunkSignature(wrong, wrong.seedSignature, sha256Sum([]byte("hello world")))
	chunk0 := signedChunkSignature(wrong, chunk1, sha256Sum(nil))
	badBlock := "x-amz-checksum-crc32c:AAAAAA==\n"
	badSig := signedTrailerSignature(wrong, chunk0, sha256Sum([]byte(badBlock)))
	badDigestFrame := "b;chunk-signature=" + chunk1 + "\r\nhello world\r\n0;chunk-signature=" + chunk0 + "\r\n" + badBlock + "\r\nx-amz-trailer-signature:" + badSig + "\r\n\r\n"
	badDigest := signedStreamRequest(badDigestFrame, signedTrailerPayload, "x-amz-checksum-crc32c")
	badDigest.Header.Set("X-Amz-Date", "20261226T040211Z")
	badDigest.Header.Set("Authorization", trailerAuth)
	if _, failure := prepareUploadPayload(badDigest, "test", "test-secret"); failure == nil || failure.code != "BadDigest" {
		t.Fatalf("bad signed checksum error = %+v", failure)
	}
	files, err := os.ReadDir(os.TempDir())
	if err != nil || len(files) != 0 {
		t.Errorf("spool files left after signed requests: %v, %v", files, err)
	}
}

// captureSignedTrailerFixture produces a deterministic minio-go style
// STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER body. The expected signatures are
// computed with the same public SigV4 formulas used by S3 clients.
func captureSignedTrailerFixture(t *testing.T) (string, string, string) {
	t.Helper()
	sign := &streamingSignature{
		signingKey:    deriveStreamingKey("test-secret", "20261226", "us-east-1", "s3"),
		seedSignature: "322f8928bb53447cd9725a7f4d69054e960d6f9c96a9b43ca86c7b7d989a25b2",
		amzDate:       "20261226T040211Z",
		scope:         "20261226/us-east-1/s3/aws4_request",
		verify:        true,
	}
	chunk1 := signedChunkSignature(sign, sign.seedSignature, sha256Sum([]byte("hello world")))
	chunk0 := signedChunkSignature(sign, chunk1, sha256Sum(nil))
	trailerBlock := "x-amz-checksum-crc32c:yZRlqg==\n"
	trailerSig := signedTrailerSignature(sign, chunk0, sha256Sum([]byte(trailerBlock)))
	frame := "b;chunk-signature=" + chunk1 + "\r\nhello world\r\n0;chunk-signature=" + chunk0 + "\r\n" + trailerBlock + "\r\nx-amz-trailer-signature:" + trailerSig + "\r\n\r\n"
	return frame, "AWS4-HMAC-SHA256 Credential=test/20261226/us-east-1/s3/aws4_request,SignedHeaders=host;x-amz-checksum-algorithm;x-amz-content-sha256;x-amz-date;x-amz-decoded-content-length;x-amz-trailer,Signature=" + sign.seedSignature, trailerSig
}

func sha256Sum(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

func TestTransferRoutes(t *testing.T) {
	var puts, heads, uploadParts atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("X-Amz-Signature") == "" && r.Header.Get("Authorization") == "" {
			t.Error("missing backend authentication")
		}
		if r.URL.Path == "/physical/multipart" {
			w.Header().Set("Content-Type", "application/xml")
			switch {
			case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
				io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>upload-test</UploadId></InitiateMultipartUploadResult>`)
			case r.Method == http.MethodPut && r.URL.Query().Get("partNumber") == "1" && r.URL.Query().Get("uploadId") == "upload-test":
				uploadParts.Add(1)
				body, err := io.ReadAll(r.Body)
				if string(body) != "hello world" || err != nil || r.ContentLength != 11 || r.Header.Get("X-Amz-Trailer") != "" {
					t.Errorf("unexpected upstream upload part: body=%q length=%d headers=%v err=%v", body, r.ContentLength, r.Header, err)
				}
				w.Header().Set("ETag", `"part-etag"`)
			case r.Method == http.MethodPost && r.URL.Query().Get("uploadId") == "upload-test":
				io.WriteString(w, `<CompleteMultipartUploadResult><ETag>"multipart-etag"</ETag></CompleteMultipartUploadResult>`)
			case r.Method == http.MethodHead:
				w.Header().Set("ETag", `"multipart-etag"`)
				w.Header().Set("Content-Length", "11")
			default:
				t.Errorf("unexpected multipart request: %s %s", r.Method, r.URL)
				w.WriteHeader(http.StatusBadRequest)
			}
			return
		}
		if r.URL.Path != "/physical/key" {
			t.Errorf("unexpected backend path %s", r.URL.Path)
		}
		w.Header().Set("ETag", `"backend-etag"`)
		switch r.Method {
		case http.MethodPut:
			if puts.Add(1) > 1 {
				w.Header().Set("ETag", `"replacement-etag"`)
			}
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != "hello world" || r.ContentLength != 11 || r.Header.Get("Content-Encoding") != "" || r.Header.Get("X-Amz-Trailer") != "" {
				t.Errorf("incorrect forwarded upload: body=%q length=%d headers=%v err=%v", body, r.ContentLength, r.Header, err)
			}
			metadata := r.Header.Get("x-amz-meta-test")
			if metadata == "" {
				metadata = r.URL.Query().Get("x-amz-meta-test")
			}
			if metadata != "value" {
				t.Errorf("incorrect backend metadata: %q", metadata)
			}
		case http.MethodHead:
			heads.Add(1)
			w.Header().Set("ETag", `"legacy-backend-etag"`)
		case http.MethodGet:
			if r.Header.Get("Accept-Encoding") != "identity" {
				t.Error("backend transport must not auto-decompress")
			}
			if r.Header.Get("If-None-Match") == `"backend-etag"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			if r.Header.Get("If-Match") != `"backend-etag"` {
				t.Errorf("missing backend If-Match: %v", r.Header)
			}
			w.Header().Set("Accept-Ranges", "bytes")
			switch r.Header.Get("Range") {
			case "bytes=0-4":
				w.Header().Set("Content-Range", "bytes 0-4/11")
				w.Header().Set("Content-Length", "5")
				w.WriteHeader(http.StatusPartialContent)
				io.WriteString(w, "hello")
			case "bytes=20-":
				w.Header().Set("Content-Range", "bytes */11")
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				io.WriteString(w, "invalid range")
			case "bytes=9-10":
				io.WriteString(w, "hello world")
			default:
				t.Errorf("unexpected GET request: %v", r.Header)
			}
		default:
			t.Errorf("unexpected backend method %s", r.Method)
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
			{Name: "virtual", Virtual: true, Enabled: true},
			{Name: "physical", Enabled: true, Endpoint: backend.URL, PathStyle: true, Region: "us-east-1", AccessKeyID: "test-key", SecretAccessKey: "test-secret", MaxSizeBytes: 22},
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
	handler := NewS3Handler(manager, balance, presigner.NewPresigner(0, 0), store, "", "", nil, false, false, true, "")
	router := mux.NewRouter()
	handler.RegisterS3Routes(router)

	invalid := trailerRequest("/virtual/bad", "aws-chunked", "x-amz-checksum-crc32", "11", strings.Replace(crc32Frame, "DUoRhQ", "AAAAAA", 1))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, invalid)
	if response.Code != http.StatusBadRequest || response.Header().Get("X-Amz-Error-Code") != "BadDigest" || puts.Load() != 0 {
		t.Fatalf("invalid trailer caused side effects: status=%d response=%s puts=%d", response.Code, response.Body, puts.Load())
	}
	if _, err := store.GetVirtualBucketMapping("virtual", "bad"); err == nil {
		t.Fatal("failed upload created a virtual mapping")
	}

	upload := trailerRequest("/virtual/key", "aws-chunked", "x-amz-checksum-crc32", "11", crc32Frame)
	upload.Header.Set("X-Amz-Meta-Test", "value")
	upload.Header.Set("Content-Type", "text/plain")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, upload)
	if response.Code != http.StatusOK || response.Header().Get("ETag") != `"backend-etag"` || puts.Load() != 1 {
		t.Fatalf("PUT status=%d headers=%v response=%s puts=%d", response.Code, response.Header(), response.Body, puts.Load())
	}

	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodHead, "http://virtual.s3.test/key", nil))
	if response.Code != http.StatusOK || response.Header().Get("ETag") != `"backend-etag"` || response.Header().Get("Content-Length") != "11" || !slices.Equal(response.Header()["x-amz-meta-test"], []string{"value"}) {
		t.Fatalf("virtual-host HEAD status=%d headers=%v response=%s", response.Code, response.Header(), response.Body)
	}

	for _, tc := range []struct {
		rangeHeader, ifMatch, ifNoneMatch, ifRange, contentRange, body string
		status                                                         int
	}{
		{"bytes=0-4", `"backend-etag"`, "", "", "bytes 0-4/11", "hello", http.StatusPartialContent},
		{"bytes=20-", `"backend-etag"`, "", "", "bytes */11", "invalid range", http.StatusRequestedRangeNotSatisfiable},
		{"", "", `"backend-etag"`, "", "", "", http.StatusNotModified},
		{"bytes=9-10", `"backend-etag"`, "", `"old-etag"`, "", "hello world", http.StatusOK},
		{"bytes=9-10", `"backend-etag"`, "", "", "", "", http.StatusBadGateway},
	} {
		get := httptest.NewRequest(http.MethodGet, "/virtual/key", nil)
		for k, v := range map[string]string{"Range": tc.rangeHeader, "If-Match": tc.ifMatch, "If-None-Match": tc.ifNoneMatch, "If-Range": tc.ifRange} {
			if v != "" {
				get.Header.Set(k, v)
			}
		}
		response = httptest.NewRecorder()
		router.ServeHTTP(response, get)
		if response.Code != tc.status || response.Header().Get("Content-Range") != tc.contentRange || (tc.status != http.StatusBadGateway && response.Body.String() != tc.body) {
			t.Errorf("GET %v: status=%d headers=%v body=%q", get.Header, response.Code, response.Header(), response.Body)
		}
		if tc.status == http.StatusPartialContent && response.Header().Get("Content-Length") != "5" {
			t.Errorf("partial Content-Length: %v", response.Header())
		}
	}

	overwrite := httptest.NewRequest(http.MethodPut, "/virtual/key", strings.NewReader("hello world"))
	overwrite.Header.Set("X-Amz-Meta-Test", "value")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, overwrite)
	if response.Code != http.StatusOK || response.Header().Get("ETag") != `"replacement-etag"` || puts.Load() != 2 {
		t.Fatalf("overwrite failed: status=%d headers=%v body=%s", response.Code, response.Header(), response.Body)
	}
	obj, err := store.GetObjectInfoInBucket("key", "physical")
	if err != nil || obj.ETag != `"replacement-etag"` || obj.Size != 11 || obj.ContentType != "" {
		t.Fatalf("persisted replacement = %+v, error = %v", obj, err)
	}

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		response = httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(method, "/physical/key", nil))
		if response.Code != http.StatusNotFound {
			t.Errorf("unexpected access to a physical bucket via %s: %d", method, response.Code)
		}
	}
	if heads.Load() != 0 {
		t.Fatalf("backend HEAD should not be needed when stored ETag exists: %d calls", heads.Load())
	}
	if err := store.RecordObjectWithETag("key", "physical", 11, nil, "", ""); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodHead, "/virtual/key", nil))
	if response.Code != http.StatusOK || response.Header().Get("ETag") != `"legacy-backend-etag"` || heads.Load() != 1 {
		t.Fatalf("legacy HEAD: status=%d headers=%v backend calls=%d", response.Code, response.Header(), heads.Load())
	}
	if obj, err := store.GetObjectInfoInBucket("key", "physical"); err != nil || obj.ETag != "" {
		t.Fatalf("legacy fallback changed persisted metadata: obj=%+v err=%v", obj, err)
	}

	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/virtual/multipart?uploads", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "upload-test") {
		t.Fatalf("multipart initiation: status=%d body=%s", response.Code, response.Body)
	}
	partURL := "/virtual/multipart?partNumber=1&uploadId=upload-test"
	badPart := trailerRequest(partURL, "aws-chunked", "x-amz-checksum-crc32", "11", strings.Replace(crc32Frame, "DUoRhQ", "AAAAAA", 1))
	response = httptest.NewRecorder()
	router.ServeHTTP(response, badPart)
	if response.Header().Get("X-Amz-Error-Code") != "BadDigest" || uploadParts.Load() != 0 {
		t.Fatalf("invalid multipart trailer: status=%d body=%s backend calls=%d", response.Code, response.Body, uploadParts.Load())
	}
	part := trailerRequest(partURL, "aws-chunked", "x-amz-checksum-crc32", "11", crc32Frame)
	response = httptest.NewRecorder()
	router.ServeHTTP(response, part)
	if response.Code != http.StatusOK || response.Header().Get("ETag") != `"part-etag"` || uploadParts.Load() != 1 {
		t.Fatalf("upload part: status=%d headers=%v body=%s backend calls=%d", response.Code, response.Header(), response.Body, uploadParts.Load())
	}
	completion := `<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"part-etag"</ETag></Part></CompleteMultipartUpload>`
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/virtual/multipart?uploadId=upload-test", strings.NewReader(completion)))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "multipart-etag") {
		t.Fatalf("complete multipart: status=%d body=%s", response.Code, response.Body)
	}
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodHead, "/virtual/multipart", nil))
	if response.Code != http.StatusOK || response.Header().Get("ETag") != `"multipart-etag"` || response.Header().Get("Content-Length") != "11" {
		t.Fatalf("completed object's HEAD: status=%d headers=%v", response.Code, response.Header())
	}
}
