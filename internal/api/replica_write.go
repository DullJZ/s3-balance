package api

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/DullJZ/s3-balance/internal/bucket"
	"github.com/DullJZ/s3-balance/internal/storage"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
)

// Striped locks bound memory even for arbitrarily many concurrent upload IDs.
// Publication never holds a database transaction across remote writes.
type replicaState struct {
	uploads  [64]sync.Mutex
	legacy   [64]sync.Mutex
	publish  sync.Mutex
	cleanup  sync.Mutex
	quota    sync.Mutex
	reserved map[string]int64
}

func lockStripe(locks *[64]sync.Mutex, key string) func() {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(key))
	mu := &locks[hash.Sum32()%uint32(len(locks))]
	mu.Lock()
	return mu.Unlock
}

func (h *S3Handler) lockReplica(id string) func() { return lockStripe(&h.replication.uploads, id) }
func (h *S3Handler) lockLegacyObject(key string) func() {
	return lockStripe(&h.replication.legacy, key)
}

var errReplicaCapacity = errors.New("insufficient capacity for a new replica generation")

func (h *S3Handler) replicaTargets(virtual string) ([]storage.Replica, error) {
	b, ok := h.bucketManager.GetBucket(virtual)
	if !ok || !b.IsVirtual() {
		return nil, errors.New("unknown virtual bucket")
	}
	policy := b.Config.Replication
	if policy == nil {
		return nil, nil
	}
	if !h.storage.ReplicaSchemaReady() {
		return nil, errors.New("replication schema is missing; migrate the database")
	}
	generation := storage.ReplicaPrefix + uuid.NewString()
	targets := []storage.Replica{{Bucket: policy.Primary, Key: generation}}
	for _, name := range policy.Backups {
		targets = append(targets, storage.Replica{Bucket: name, Key: generation})
	}
	return targets, h.checkReplicaTargets(targets, 0)
}

func (h *S3Handler) checkReplicaTargets(targets []storage.Replica, size int64) error {
	if len(targets) < 2 || size < 0 {
		return errors.New("invalid replica set or object length")
	}
	for _, target := range targets {
		b, ok := h.bucketManager.GetBucket(target.Bucket)
		if !ok || b.Client == nil || !b.CanStoreReplica(size) {
			if ok && b.IsAvailable() && (b.GetAvailableSpace() <= 0 || b.GetAvailableSpace() < size) {
				return errReplicaCapacity
			}
			return fmt.Errorf("replica bucket %q is unavailable", target.Bucket)
		}
	}
	return nil
}

// Reserve the full new generation: an overwrite cannot reclaim its old bytes
// until all targets have committed. Reservations are local to this gateway.
func (h *S3Handler) reserveReplicaSpace(targets []storage.Replica, size int64) (func(), error) {
	state := &h.replication
	state.quota.Lock()
	defer state.quota.Unlock()
	if err := h.checkReplicaTargets(targets, size); err != nil {
		return nil, err
	}
	if state.reserved == nil {
		state.reserved = make(map[string]int64)
	}
	for _, target := range targets {
		b, ok := h.bucketManager.GetBucket(target.Bucket)
		if !ok || b.GetAvailableSpace()-state.reserved[target.Bucket] < size {
			return nil, errReplicaCapacity
		}
	}
	for _, target := range targets {
		state.reserved[target.Bucket] += size
	}
	return func() {
		state.quota.Lock()
		defer state.quota.Unlock()
		for _, target := range targets {
			state.reserved[target.Bucket] -= size
			if state.reserved[target.Bucket] == 0 {
				delete(state.reserved, target.Bucket)
			}
		}
	}, nil
}

func (h *S3Handler) replicaTargetError(w http.ResponseWriter, key string, err error) {
	if errors.Is(err, errReplicaCapacity) {
		h.sendS3Error(w, "InsufficientStorage", "A required replica has insufficient space", key)
	} else {
		h.sendS3Error(w, "ServiceUnavailable", "A required replica is unavailable", key)
	}
}

// Reuse already decoded aws-chunked payloads. Ordinary requests need one
// seekable spool, not a separate in-memory buffer for every destination.
func spoolReplicaPayload(ctx context.Context, payload uploadPayload) (io.ReaderAt, func(), error) {
	if payload.length < 0 || payload.length > maxStreamedUpload {
		return nil, nil, errors.New("invalid replica upload length")
	}
	if payload.length == 0 {
		return bytes.NewReader(nil), func() {}, nil
	}
	if f, ok := payload.body.(*os.File); ok {
		if stat, err := f.Stat(); err == nil && stat.Size() == payload.length {
			return f, func() {}, nil
		}
	}
	file, err := os.CreateTemp("", "s3-balance-replica-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { file.Close(); os.Remove(file.Name()) }
	if _, err := io.CopyN(file, payload.body, payload.length); err != nil {
		cleanup()
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		cleanup()
		return nil, nil, err
	}
	return file, cleanup, nil
}

func (h *S3Handler) copyReplicated(w http.ResponseWriter, r *http.Request, source *storage.VirtualBucketMapping, virtual, key string) {
	body, size, headers, err := h.openReplicaCopy(r.Context(), source)
	if err != nil {
		h.sendS3Error(w, "ServiceUnavailable", "Copy source is unavailable", key)
		return
	}
	defer body.Close()
	if r.Header.Get("X-Amz-Metadata-Directive") == "REPLACE" {
		headers = r.Header
	}
	payload := uploadPayload{body: body, length: size, contentEncoding: headers.Get("Content-Encoding")}
	h.putReplicated(w, r, virtual, key, payload, headers, true)
}

func (h *S3Handler) putReplicated(w http.ResponseWriter, r *http.Request, virtual, key string, payload uploadPayload, headers http.Header, copying bool) {
	if payload.length > maxStreamedUpload {
		h.sendS3Error(w, "EntityTooLarge", "Use multipart upload for objects larger than 5 GiB", key)
		return
	}
	targets, err := h.replicaTargets(virtual)
	if err == nil {
		err = h.checkReplicaTargets(targets, payload.length)
	}
	if err != nil {
		h.replicaTargetError(w, key, err)
		return
	}
	data, cleanup, err := spoolReplicaPayload(r.Context(), payload)
	if err != nil {
		log.Printf("Replica upload spool failed: %v", err)
		h.sendS3Error(w, "InternalError", "Failed to stage the request body", key)
		return
	}
	defer cleanup()
	metadata := transferMetadata(headers)
	obj := storage.Object{Size: payload.length, ContentType: headers.Get("Content-Type"), Metadata: storage.JSON{}}
	for k, v := range metadata {
		obj.Metadata[k] = v
	}
	release, err := h.reserveReplicaSpace(targets, obj.Size)
	if err != nil {
		h.replicaTargetError(w, key, err)
		return
	}
	defer release()
	if err := h.storage.StageReplicas(targets); err != nil {
		log.Printf("Failed to stage replica records: %v", err)
		h.sendS3Error(w, "InternalError", "Failed to stage object replicas", key)
		return
	}
	published := false
	defer func() {
		if !published {
			h.discardReplicas(targets)
		}
	}()
	for i, target := range targets {
		b, ok := h.bucketManager.GetBucket(target.Bucket)
		if !ok || b.Client == nil || !b.CanStoreReplica(obj.Size) {
			h.sendS3Error(w, "ServiceUnavailable", "A required replica is unavailable", key)
			return
		}
		input := &s3.PutObjectInput{
			Bucket: aws.String(target.Bucket), Key: aws.String(target.Key),
			Body: io.NewSectionReader(data, 0, obj.Size), ContentLength: aws.Int64(obj.Size),
			Metadata: metadata,
		}
		if obj.ContentType != "" {
			input.ContentType = aws.String(obj.ContentType)
		}
		if payload.contentEncoding != "" {
			input.ContentEncoding = aws.String(payload.contentEncoding)
		}
		h.recordBackendOperation(b, bucket.OperationTypeA)
		out, err := b.Client.PutObject(r.Context(), input, func(o *s3.Options) { o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired })
		if err != nil || aws.ToString(out.ETag) == "" {
			log.Printf("Replica write to %s failed: %v", target.Bucket, err)
			h.sendS3Error(w, "ServiceUnavailable", "Could not write all object replicas", key)
			return
		}
		targets[i].ETag = aws.ToString(out.ETag)
	}
	obj.ETag = targets[0].ETag
	if err := h.publishReplicas(virtual, key, targets, obj, ""); err != nil {
		log.Printf("Failed to publish object replicas: %v", err)
		h.sendS3Error(w, "InternalError", "Failed to publish object replicas", key)
		return
	}
	published = true
	if copying {
		h.sendXMLResponse(w, http.StatusOK, struct {
			XMLName      xml.Name `xml:"CopyObjectResult"`
			LastModified string   `xml:"LastModified"`
			ETag         string   `xml:"ETag,omitempty"`
		}{LastModified: time.Now().UTC().Format(time.RFC3339), ETag: obj.ETag})
		return
	}
	copyUploadResultHeaders(w.Header(), http.Header{"Etag": {obj.ETag}}, payload)
	w.WriteHeader(http.StatusOK)
}

func (h *S3Handler) publishReplicas(virtual, key string, targets []storage.Replica, obj storage.Object, uploadID string) error {
	// Do not race a pre-policy legacy PUT or multipart completion for this key.
	release := h.lockLegacyObject(key)
	h.replication.publish.Lock()
	err := h.storage.PublishReplicas(virtual, key, targets, obj, uploadID)
	if err == nil {
		for _, target := range targets {
			if b, ok := h.bucketManager.GetBucket(target.Bucket); ok {
				b.UpdateUsedSize(obj.Size)
			}
		}
	}
	h.replication.publish.Unlock()
	release()
	if err == nil {
		h.tryReplicaCleanup()
	}
	return err
}
