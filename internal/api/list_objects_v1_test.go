package api

import (
	"encoding/xml"
	"net/http"
	"net/url"
	"testing"
)

func TestSignedListObjectsV1CommonPrefixAndURLMarker(t *testing.T) {
	router, store := bucketRoutesFixture(t, "")
	const (
		prefix        = "root +%/"
		folder        = "a +%2F雪/"
		object        = "z +%.txt"
		encodedPrefix = "root%20%2B%25%2F"
		encodedFolder = "a%20%2B%252F%E9%9B%AA%2F"
		encodedObject = "z%20%2B%25.txt"
	)
	for _, key := range []string{prefix + object, prefix + folder + "2", prefix + folder + "1"} {
		if err := store.RecordObjectWithETag(key, "physical", 1, nil, `"fixture"`, "text/plain"); err != nil {
			t.Fatal(err)
		}
		if err := store.CreateVirtualBucketMapping("logical", key, "physical", key); err != nil {
			t.Fatal(err)
		}
	}
	for _, target := range []string{"http://example.test/logical", "http://logical.example.test:8080/"} {
		t.Run(target, func(t *testing.T) {
			list := func(query string) ListBucketResult {
				t.Helper()
				resp := signedBucketRequest(t, router, http.MethodGet, target+"?"+query, "", true)
				if resp.Code != http.StatusOK {
					t.Fatalf("%s: HTTP %d: %s", query, resp.Code, resp.Body)
				}
				var page ListBucketResult
				if err := xml.Unmarshal(resp.Body.Bytes(), &page); err != nil {
					t.Fatal(err)
				}
				return page
			}
			query := url.Values{"prefix": {prefix}, "delimiter": {"/"}, "encoding-type": {"url"}, "max-keys": {"1"}}.Encode()
			first := list(query)
			if first.EncodingType != "url" || first.Prefix != encodedPrefix || first.Delimiter != "%2F" || first.MaxKeys != 1 ||
				!first.IsTruncated || first.NextMarker != encodedPrefix+encodedFolder || len(first.Contents) != 0 ||
				len(first.CommonPrefixes) != 1 || first.CommonPrefixes[0].Prefix != first.NextMarker {
				t.Fatalf("expected a truncated common-prefix-only page, got %+v", first)
			}

			// The XML marker is already percent-encoded for the next request.
			second := list(query + "&marker=" + first.NextMarker)
			if second.Marker != first.NextMarker || second.IsTruncated || second.NextMarker != "" ||
				len(second.CommonPrefixes) != 0 || len(second.Contents) != 1 || second.Contents[0].Key != encodedPrefix+encodedObject {
				t.Fatalf("expected the remaining encoded object after the marker, got %+v", second)
			}
		})
	}
}
