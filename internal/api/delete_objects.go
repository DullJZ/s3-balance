package api

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/DullJZ/s3-balance/internal/bucket"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gorilla/mux"
)

func (h *S3Handler) handleDeleteObjects(w http.ResponseWriter, r *http.Request) {
	bucketName := mux.Vars(r)["bucket"]
	requestedBucket, ok := h.bucketManager.GetBucket(bucketName)
	if !ok || !requestedBucket.IsVirtual() {
		h.sendS3Error(w, "NoSuchBucket", "The specified bucket does not exist", bucketName)
		return
	}

	var req deleteObjectsRequest
	body := http.MaxBytesReader(w, r.Body, 8<<20)
	defer body.Close()
	data, err := io.ReadAll(body)
	if err != nil {
		h.sendS3Error(w, "MalformedXML", "Unable to read Delete document", bucketName)
		return
	}
	if code := deleteChecksumError(r, data); code != "" {
		h.sendS3Error(w, code, "Invalid or mismatched request checksum", bucketName)
		return
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&req); err != nil || len(req.Objects) == 0 || len(req.Objects) > 1000 || !endOfDeleteXML(dec) {
		h.sendS3Error(w, "MalformedXML", "Expected a Delete document with between 1 and 1000 objects", bucketName)
		return
	}

	res := deleteObjectsResult{Xmlns: s3Namespace}
	for _, obj := range req.Objects {
		switch {
		case obj.Key == "" || len(obj.Key) > 1024:
			res.Errors = append(res.Errors, deleteError{Key: obj.Key, Code: "InvalidArgument", Message: "Invalid object key"})
		case obj.VersionID != nil:
			res.Errors = append(res.Errors, deleteError{Key: obj.Key, VersionID: obj.VersionID, Code: "NotImplemented", Message: "Versioned deletion is not supported"})
		case obj.ETag != nil || obj.LastModifiedTime != nil || obj.Size != nil:
			res.Errors = append(res.Errors, deleteError{Key: obj.Key, Code: "NotImplemented", Message: "Conditional batch deletion is not supported"})
		default:
			if err := h.deleteMappedKey(r.Context(), bucketName, obj.Key); err != nil {
				log.Printf("Failed to delete %s/%s: %v", bucketName, obj.Key, err)
				res.Errors = append(res.Errors, deleteError{Key: obj.Key, Code: "InternalError", Message: "Failed to delete object"})
			} else if !req.Quiet {
				res.Deleted = append(res.Deleted, deletedKey{Key: obj.Key})
			}
		}
	}
	h.tryReplicaCleanup()
	h.sendXMLResponse(w, http.StatusOK, res)
}

func deleteChecksumError(r *http.Request, data []byte) string {
	for _, name := range []string{"content-md5", "x-amz-checksum-crc32", "x-amz-checksum-crc32c", "x-amz-checksum-crc64nvme", "x-amz-checksum-sha1", "x-amz-checksum-sha256"} {
		values := append(append([]string(nil), r.Header.Values(name)...), r.Trailer.Values(name)...)
		if len(values) == 0 {
			continue
		}
		digest := trailerChecksum(name)
		if name == "content-md5" {
			digest = md5.New() // Legacy S3 Content-MD5 is a wire integrity check.
		}
		if len(values) != 1 {
			return "InvalidDigest"
		}
		want, err := base64.StdEncoding.Strict().DecodeString(values[0])
		if err != nil || len(want) != digest.Size() {
			return "InvalidDigest"
		}
		_, _ = digest.Write(data)
		if !bytes.Equal(want, digest.Sum(nil)) {
			return "BadDigest"
		}
	}
	return ""
}

func endOfDeleteXML(dec *xml.Decoder) bool {
	for {
		tok, err := dec.Token()
		if err != nil {
			return err == io.EOF
		}
		switch value := tok.(type) {
		case xml.Comment:
		case xml.CharData:
			if strings.TrimSpace(string(value)) != "" {
				return false
			}
		default:
			return false
		}
	}
}

func (h *S3Handler) deleteMappedKey(ctx context.Context, bucketName, key string) error {
	var backend *bucket.BucketInfo
	h.replication.publish.Lock()
	err := h.storage.DeleteMappedObject(bucketName, key, func(realBucket, realKey string) error {
		target, ok := h.bucketManager.GetBucket(realBucket)
		if !ok || target.IsVirtual() || target.Client == nil {
			return fmt.Errorf("mapped backend %q unavailable", realBucket)
		}
		backend = target
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		_, err := target.Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(realBucket), Key: aws.String(realKey)})
		return err
	})
	h.replication.publish.Unlock()
	if backend != nil {
		h.recordBackendOperation(backend, bucket.OperationTypeA)
	}
	return err
}
