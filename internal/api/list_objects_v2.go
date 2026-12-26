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
		MaxKeys: 1000, StartAfter: q.Get("start-after"), ContinuationToken: q.Get("continuation-token"),
		EncodingType: q.Get("encoding-type"),
	}
	if q.Has("max-keys") {
		maxKeys, err := strconv.Atoi(q.Get("max-keys"))
		if err != nil || maxKeys < 0 {
			h.sendS3Error(w, "InvalidArgument", "Invalid max-keys", bucketName)
			return
		}
		if maxKeys < res.MaxKeys {
			res.MaxKeys = maxKeys
		}
	}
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
		fillListingPage(&res, cursor, objects, owner)
	}
	if res.EncodingType == "url" {
		encode := func(key string) string { return strings.ReplaceAll(url.QueryEscape(key), "+", "%20") }
		res.Prefix, res.Delimiter, res.StartAfter = encode(res.Prefix), encode(res.Delimiter), encode(res.StartAfter)
		for i := range res.Contents {
			res.Contents[i].Key = encode(res.Contents[i].Key)
		}
		for i := range res.CommonPrefixes {
			res.CommonPrefixes[i].Prefix = encode(res.CommonPrefixes[i].Prefix)
		}
	}
	h.sendXMLResponse(w, http.StatusOK, res)
}

func fillListingPage(res *ListBucketV2Result, cursor listingCursor, objects []*storage.Object, owner *Owner) {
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
	if len(keys) > res.MaxKeys {
		keys = keys[:res.MaxKeys]
		cursor.After = keys[len(keys)-1]
		data, _ := json.Marshal(cursor)
		res.IsTruncated = true
		res.NextContinuationToken = base64.RawURLEncoding.EncodeToString(data)
	}
	for _, name := range keys {
		if obj := entries[name]; obj != nil {
			res.Contents = append(res.Contents, ObjectInfo{
				Key: name, LastModified: obj.UpdatedAt.UTC(), ETag: listingETag(obj), Size: obj.Size, StorageClass: "STANDARD", Owner: owner,
			})
		} else {
			res.CommonPrefixes = append(res.CommonPrefixes, CommonPrefix{Prefix: name})
		}
	}
	res.KeyCount = len(keys)
}

func listingETag(obj *storage.Object) string {
	if obj.ETag != "" {
		return `"` + strings.Trim(obj.ETag, `"`) + `"`
	}
	return fmt.Sprintf("\"%x\"", obj.ID)
}
