package api

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

func checkAuthFailure(t *testing.T, resp *httptest.ResponseRecorder, code, message string) {
	t.Helper()
	var result ErrorResponse
	if err := xml.Unmarshal(resp.Body.Bytes(), &result); err != nil {
		t.Fatalf("invalid S3 error: %v: %s", err, resp.Body)
	}
	if result.Code != code || resp.Header().Get("X-Amz-Error-Code") != code || result.Message == "" || result.Message != resp.Header().Get("X-Amz-Error-Message") || (message != "" && result.Message != message) {
		t.Fatalf("expected %s %q, got %s, headers %v", code, message, resp.Body, resp.Header())
	}
	if strings.Contains(result.Message, "private-marker") {
		t.Fatal("response included private diagnostic details")
	}
}

func TestBucketAuthenticationErrors(t *testing.T) {
	router, _ := bucketRoutesFixture(t, "")
	for _, target := range []string{"http://example.test/logical", "http://logical.example.test:8080/"} {
		t.Run(target, func(t *testing.T) {
			for _, tc := range []struct {
				name   string
				status int
				code   string
			}{
				{"unsigned", 403, "AccessDenied"},
				{"invalid authorization", 400, "AuthorizationHeaderMalformed"},
				{"bad date", 400, "AuthorizationHeaderMalformed"},
				{"malformed query", 400, "AuthorizationQueryParametersError"},
				{"invalid key", 403, "InvalidAccessKeyId"},
				{"wrong secret", 403, "SignatureDoesNotMatch"},
				{"clock skew", 403, "RequestTimeTooSkewed"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					req := httptest.NewRequest(http.MethodGet, target, nil)
					creds := aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test-secret"}
					now := time.Now()
					switch tc.name {
					case "invalid key":
						creds.AccessKeyID = "private-marker"
					case "wrong secret":
						creds.SecretAccessKey = "private-marker"
					case "clock skew":
						now = now.Add(-time.Hour)
					}
					if err := v4.NewSigner().SignHTTP(req.Context(), creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", now); err != nil {
						t.Fatal(err)
					}
					switch tc.name {
					case "unsigned":
						req.Header = make(http.Header)
					case "invalid authorization":
						req.Header.Set("Authorization", "AWS4-HMAC-SHA256 private-marker")
					case "bad date":
						req.Header.Set("X-Amz-Date", "private-marker")
					case "malformed query":
						req.Header = make(http.Header)
						req.URL.RawQuery = "X-Amz-Signature=private-marker"
					}
					resp := httptest.NewRecorder()
					router.ServeHTTP(resp, req)
					if resp.Code != tc.status {
						t.Fatalf("got %d, want %d: %s", resp.Code, tc.status, resp.Body)
					}
					checkAuthFailure(t, resp, tc.code, "")
				})
			}
		})
	}
}
