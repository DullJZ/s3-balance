package api

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/DullJZ/s3-balance/internal/bucket"
	"github.com/DullJZ/s3-balance/internal/config"
	"github.com/gorilla/mux"
)

func sigV2ListingRequest(target string, query bool, when time.Time) *http.Request {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	date := when.UTC().Format(http.TimeFormat)
	if query {
		date = strconv.FormatInt(when.Unix(), 10)
	}
	// Both addressing styles sign the same canonical bucket resource.
	mac := hmac.New(sha1.New, []byte("test-secret"))
	mac.Write([]byte("GET\n\n\n" + date + "\n/logical/"))
	signature := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if query {
		q := req.URL.Query()
		q.Set("AWSAccessKeyId", "test")
		q.Set("Expires", date)
		q.Set("Signature", signature)
		req.URL.RawQuery = q.Encode()
	} else {
		req.Header.Set("Date", date)
		req.Header.Set("Authorization", "AWS test:"+signature)
	}
	return req
}

func TestSigV2BucketAuthentication(t *testing.T) {
	defaultRouter, store := bucketRoutesFixture(t, "")
	manager, err := bucket.NewManager(&config.Config{Buckets: []config.BucketConfig{
		{Name: "logical", Enabled: true, Virtual: true},
	}}, nil, store)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.S3APIConfig{
		AccessKey: "test", SecretKey: "test-secret", AuthRequired: true,
		VirtualHost: true, AllowSigV2: true, Host: "proxy.example.test",
	}
	h := NewS3HandlerWithConfig(manager, nil, nil, store, nil, &cfg)
	router := mux.NewRouter()
	h.RegisterS3Routes(router)

	for _, target := range []string{"http://example.test/logical/", "http://logical.example.test:8080/"} {
		for _, tc := range []struct {
			name         string
			query        bool
			disabledCode string
		}{
			{"header", false, "AuthorizationHeaderMalformed"},
			{"query", true, "AuthorizationQueryParametersError"},
		} {
			t.Run(target+tc.name, func(t *testing.T) {
				now := time.Now()
				valid := now
				if tc.query {
					valid = now.Add(time.Hour)
				}
				check := func(handler http.Handler, when time.Time, status int, code string) {
					t.Helper()
					resp := httptest.NewRecorder()
					handler.ServeHTTP(resp, sigV2ListingRequest(target, tc.query, when))
					if resp.Code != status {
						t.Fatalf("got %d, want %d: %s", resp.Code, status, resp.Body)
					}
					if code != "" {
						checkAuthFailure(t, resp, code, "")
					}
				}
				check(defaultRouter, valid, http.StatusBadRequest, tc.disabledCode)
				check(router, valid, http.StatusOK, "")
				if tc.query {
					check(router, now.Add(-time.Hour), http.StatusForbidden, "AccessDenied")
				} else {
					check(router, now.Add(-time.Hour), http.StatusForbidden, "RequestTimeTooSkewed")
				}
				cfg.AllowSigV2 = false
				h.UpdateS3APIConfig(&cfg)
				check(router, valid, http.StatusBadRequest, tc.disabledCode)
				cfg.AllowSigV2 = true
				h.UpdateS3APIConfig(&cfg)
				check(router, valid, http.StatusOK, "")
			})
		}
	}
}
