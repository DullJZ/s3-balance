package api

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/DullJZ/s3-balance/internal/storage"
)

const s3Namespace = "http://s3.amazonaws.com/doc/2006-03-01/"

type listingCursor struct {
	Bucket, Prefix, Delimiter, After string
}

func (h *S3Handler) handleListObjectsV2(w http.ResponseWriter, r *http.Request, bucketName string) {
	q := r.URL.Query()
	res := ListBucketV2Result{
		Xmlns: s3Namespace, Name: bucketName, Prefix: q.Get("prefix"), Delimiter: q.Get("delimiter"),
		StartAfter: q.Get("start-after"), ContinuationToken: q.Get("continuation-token"),
		EncodingType: q.Get("encoding-type"),
	}
	maxKeys, err := listingMaxKeys(q)
	if err != nil {
		h.sendS3Error(w, "InvalidArgument", "Invalid max-keys", bucketName)
		return
	}
	res.MaxKeys = maxKeys
	if q.Has("encoding-type") && res.EncodingType != "url" {
		h.sendS3Error(w, "InvalidArgument", "Unsupported encoding-type", bucketName)
		return
	}
	var owner *Owner
	if q.Has("fetch-owner") {
		switch q.Get("fetch-owner") {
		case "true":
			owner = &Owner{ID: "s3-balance", DisplayName: "S3 Balance Service"}
		case "false":
		default:
			h.sendS3Error(w, "InvalidArgument", "Invalid fetch-owner", bucketName)
			return
		}
	}
	cursor := listingCursor{Bucket: bucketName, Prefix: res.Prefix, Delimiter: res.Delimiter, After: res.StartAfter}
	if q.Has("continuation-token") {
		var decoded listingCursor
		data, err := base64.RawURLEncoding.DecodeString(res.ContinuationToken)
		if err != nil || json.Unmarshal(data, &decoded) != nil || decoded.After == "" ||
			decoded.Bucket != cursor.Bucket || decoded.Prefix != cursor.Prefix || decoded.Delimiter != cursor.Delimiter ||
			!strings.HasPrefix(decoded.After, cursor.Prefix) {
			h.sendS3Error(w, "InvalidArgument", "Invalid continuation-token", bucketName)
			return
		}
		cursor.After = decoded.After
	}
	if res.MaxKeys > 0 {
		objects, err := h.storage.ListMappedObjects(bucketName)
		if err != nil {
			h.sendS3Error(w, "InternalError", "Failed to list virtual bucket objects", bucketName)
			return
		}
		page := buildListingPage(cursor, objects, res.MaxKeys, owner)
		res.Contents, res.CommonPrefixes = page.contents, page.commonPrefixes
		res.KeyCount = len(page.contents) + len(page.commonPrefixes)
		if page.nextAfter != "" {
			cursor.After = page.nextAfter
			data, _ := json.Marshal(cursor)
			res.IsTruncated = true
			res.NextContinuationToken = base64.RawURLEncoding.EncodeToString(data)
		}
	}
	if res.EncodingType == "url" {
		encodeListingFields(res.Contents, res.CommonPrefixes, &res.Prefix, &res.Delimiter, &res.StartAfter)
	}
	h.sendXMLResponse(w, http.StatusOK, res)
}

func listingMaxKeys(q url.Values) (int, error) {
	const limit = 1000
	if !q.Has("max-keys") {
		return limit, nil
	}
	maxKeys, err := strconv.Atoi(q.Get("max-keys"))
	if err != nil || maxKeys < 0 {
		return 0, fmt.Errorf("invalid max-keys")
	}
	return min(maxKeys, limit), nil
}

func encodeListingFields(contents []ObjectInfo, commonPrefixes []CommonPrefix, fields ...*string) {
	encode := func(value string) string { return strings.ReplaceAll(url.QueryEscape(value), "+", "%20") }
	for _, field := range fields {
		*field = encode(*field)
	}
	for i := range contents {
		contents[i].Key = encode(contents[i].Key)
	}
	for i := range commonPrefixes {
		commonPrefixes[i].Prefix = encode(commonPrefixes[i].Prefix)
	}
}

type listingPage struct {
	contents       []ObjectInfo
	commonPrefixes []CommonPrefix
	nextAfter      string // Nonempty only when the page is truncated.
}

func buildListingPage(cursor listingCursor, objects []*storage.Object, maxKeys int, owner *Owner) listingPage {
	var page listingPage
	if maxKeys == 0 {
		return page
	}
	// Use one ordered key space for objects and rolled-up common prefixes.
	// Compare the rolled-up name (not the underlying key) to the page cursor.
	entries := make(map[string]*storage.Object)
	for _, obj := range objects {
		tail, matches := strings.CutPrefix(obj.Key, cursor.Prefix)
		if !matches {
			continue
		}
		name := obj.Key
		entry := obj
		if cursor.Delimiter != "" {
			if index := strings.Index(tail, cursor.Delimiter); index >= 0 {
				name = cursor.Prefix + tail[:index+len(cursor.Delimiter)]
				entry = nil
			}
		}
		if _, present := entries[name]; name > cursor.After && !present {
			entries[name] = entry
		}
	}
	keys := make([]string, 0, len(entries))
	for name := range entries {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	if len(keys) > maxKeys {
		keys = keys[:maxKeys]
		page.nextAfter = keys[len(keys)-1]
	}
	for _, name := range keys {
		if obj := entries[name]; obj != nil {
			page.contents = append(page.contents, ObjectInfo{
				Key: name, LastModified: obj.UpdatedAt.UTC(), ETag: listingETag(obj), Size: obj.Size, StorageClass: "STANDARD", Owner: owner,
			})
		} else {
			page.commonPrefixes = append(page.commonPrefixes, CommonPrefix{Prefix: name})
		}
	}
	return page
}

func listingETag(obj *storage.Object) string {
	if obj.ETag != "" {
		return `"` + strings.Trim(obj.ETag, `"`) + `"`
	}
	return fmt.Sprintf("\"%x\"", obj.ID)
}
