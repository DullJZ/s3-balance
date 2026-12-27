package api

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/DullJZ/s3-balance/internal/bucket"
	"github.com/DullJZ/s3-balance/internal/storage"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
)

const replicaMultipartPrefix = "replica-"

// IDs and part ETags are indexed by the immutable target order (primary first).
// Closing sessions can only be aborted, including after an interrupted completion.
type replicaMultipartState struct {
	Generation  string `json:"generation"`
	Targets     []storage.Replica
	IDs         []string
	Parts       map[int]replicaMultipartPart
	ContentType string
	Metadata    storage.JSON
	Closing     bool
}

type replicaMultipartPart struct {
	Size     int64
	Modified time.Time
	ETags    []string
}

func (h *S3Handler) saveReplicaMultipart(id string, state *replicaMultipartState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return h.storage.SaveReplicaUpload(id, data)
}

func (h *S3Handler) loadReplicaMultipart(session *storage.UploadSession) (*replicaMultipartState, error) {
	data, err := h.storage.LoadReplicaUpload(session.UploadID)
	if err != nil {
		return nil, err
	}
	var state replicaMultipartState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	if len(state.Targets) < 2 || len(state.IDs) != len(state.Targets) ||
		state.Targets[0].Bucket != session.BucketName || !strings.HasPrefix(state.Generation, storage.ReplicaPrefix) || state.Parts == nil {
		return nil, errors.New("invalid replica multipart state")
	}
	for i, target := range state.Targets {
		if target.Key != state.Generation || (!state.Closing && state.IDs[i] == "") {
			return nil, errors.New("invalid replica multipart target")
		}
	}
	for _, part := range state.Parts {
		if part.Size < 0 || len(part.ETags) != len(state.Targets) {
			return nil, errors.New("invalid replica multipart part")
		}
	}
	return &state, nil
}

func (h *S3Handler) requestReplicaUpload(w http.ResponseWriter, virtual, key, id string, abort bool) *replicaMultipartState {
	b, ok := h.bucketManager.GetBucket(virtual)
	session, err := h.storage.GetUploadSession(id)
	if !ok || !b.IsVirtual() || err != nil || session.Status != "pending" ||
		session.VirtualBucketName == nil || *session.VirtualBucketName != virtual || session.Key != key || (!abort && session.IsExpired()) {
		h.sendS3Error(w, "NoSuchUpload", "The specified multipart upload does not exist", id)
		return nil
	}
	state, err := h.loadReplicaMultipart(session)
	if err != nil {
		h.sendS3Error(w, "InternalError", "Failed to read multipart session", key)
		return nil
	}
	if state.Closing && !abort {
		h.sendS3Error(w, "NoSuchUpload", "The specified multipart upload is closing", id)
		return nil
	}
	return state
}

func (h *S3Handler) initiateReplicaUpload(w http.ResponseWriter, r *http.Request, virtual, key string, targets []storage.Replica) {
	id := replicaMultipartPrefix + uuid.NewString()
	defer h.lockReplica(id)()
	if err := h.storage.StageReplicas(targets); err != nil {
		h.sendS3Error(w, "InternalError", "Failed to stage multipart upload", key)
		return
	}
	state := &replicaMultipartState{
		Generation:  targets[0].Key,
		Targets:     targets,
		IDs:         make([]string, len(targets)),
		Parts:       make(map[int]replicaMultipartPart),
		Closing:     true,
		ContentType: r.Header.Get("Content-Type"),
		Metadata:    make(storage.JSON),
	}
	metadata := transferMetadata(r.Header)
	for k, v := range metadata {
		state.Metadata[k] = v
	}
	if err := h.storage.RecordBucketUploadSession(id, key, targets[0].Bucket, virtual, 0); err != nil {
		h.discardReplicas(targets)
		h.sendS3Error(w, "InternalError", "Failed to record multipart upload", key)
		return
	}
	// Persist each acquired backend ID before creating the next one so that a
	// restart or an unsuccessful rollback can still clean up incomplete uploads.
	err := h.saveReplicaMultipart(id, state)
	for i, t := range targets {
		if err != nil {
			break
		}
		b, ok := h.bucketManager.GetBucket(t.Bucket)
		if !ok || b.Client == nil || !b.CanStoreReplica(0) {
			err = fmt.Errorf("missing multipart target %s", t.Bucket)
			break
		}
		in := &s3.CreateMultipartUploadInput{Bucket: aws.String(t.Bucket), Key: aws.String(t.Key), Metadata: metadata}
		if state.ContentType != "" {
			in.ContentType = aws.String(state.ContentType)
		}
		if encoding := r.Header.Get("Content-Encoding"); encoding != "" {
			in.ContentEncoding = aws.String(encoding)
		}
		h.recordBackendOperation(b, bucket.OperationTypeA)
		var out *s3.CreateMultipartUploadOutput
		out, err = b.Client.CreateMultipartUpload(r.Context(), in)
		if err != nil {
			break
		}
		state.IDs[i] = aws.ToString(out.UploadId)
		if state.IDs[i] == "" {
			err = errors.New("missing backend upload ID")
			break
		}
		state.Closing = i != len(targets)-1
		err = h.saveReplicaMultipart(id, state)
	}
	if err != nil {
		h.failReplicaMultipart(w, key, id, state, err)
		return
	}
	h.sendXMLResponse(w, http.StatusOK, InitiateMultipartUploadResult{
		Xmlns:    "http://s3.amazonaws.com/doc/2006-03-01/",
		Bucket:   virtual,
		Key:      key,
		UploadID: id,
	})
}

func (h *S3Handler) uploadReplicaPart(w http.ResponseWriter, r *http.Request, id string, state *replicaMultipartState, number int, payload uploadPayload) {
	total := payload.length
	for n, p := range state.Parts {
		if n != number {
			total += p.Size
		}
	}
	if payload.length > maxStreamedUpload {
		h.sendS3Error(w, "EntityTooLarge", "Part exceeds 5 GiB", id)
		return
	}
	if err := h.checkReplicaTargets(state.Targets, total); err != nil {
		h.replicaTargetError(w, id, err)
		return
	}
	body, cleanup, err := spoolReplicaPayload(r.Context(), payload)
	if err != nil {
		h.sendS3Error(w, "InternalError", "Failed to buffer multipart part", id)
		return
	}
	defer cleanup()
	// Once a replacement starts, a previously acknowledged part could differ
	// across targets. Do not list or accept its old ETags after a failed retry.
	if _, exists := state.Parts[number]; exists {
		delete(state.Parts, number)
		if err := h.saveReplicaMultipart(id, state); err != nil {
			h.sendS3Error(w, "InternalError", "Failed to invalidate multipart part", id)
			return
		}
	}
	part := replicaMultipartPart{Size: payload.length, ETags: make([]string, len(state.Targets))}
	for i, t := range state.Targets {
		b, ok := h.bucketManager.GetBucket(t.Bucket)
		if !ok || b.Client == nil || !b.CanStoreReplica(total) {
			h.sendS3Error(w, "ServiceUnavailable", "Multipart target unavailable", id)
			return
		}
		h.recordBackendOperation(b, bucket.OperationTypeA)
		out, err := b.Client.UploadPart(r.Context(), &s3.UploadPartInput{
			Bucket:        aws.String(t.Bucket),
			Key:           aws.String(t.Key),
			UploadId:      aws.String(state.IDs[i]),
			PartNumber:    aws.Int32(int32(number)),
			ContentLength: aws.Int64(payload.length),
			Body:          io.NewSectionReader(body, 0, payload.length),
		}, func(o *s3.Options) { o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired })
		if err != nil || aws.ToString(out.ETag) == "" {
			h.sendS3Error(w, "InternalError", "Failed to upload multipart part to every target", id)
			return
		}
		part.ETags[i] = *out.ETag
	}
	part.Modified = time.Now().UTC()
	state.Parts[number] = part
	if err := h.saveReplicaMultipart(id, state); err != nil {
		h.sendS3Error(w, "InternalError", "Failed to record multipart part", id)
		return
	}
	copyUploadResultHeaders(w.Header(), http.Header{"Etag": {part.ETags[0]}}, payload)
	w.WriteHeader(http.StatusOK)
}

// Only parts acknowledged by every backend are resumable. A primary-only
// ListParts would expose uncommitted parts after a partial upload failure.
func (h *S3Handler) listReplicaParts(w http.ResponseWriter, virtual, key, id string, state *replicaMultipartState, marker, limit int) {
	result := ListPartsResult{
		Xmlns:            "http://s3.amazonaws.com/doc/2006-03-01/",
		Bucket:           virtual,
		Key:              key,
		UploadID:         id,
		PartNumberMarker: marker,
		MaxParts:         min(limit, 1000),
	}
	for n, p := range state.Parts {
		if n > marker {
			result.Parts = append(result.Parts, Part{PartNumber: n, LastModified: p.Modified, ETag: p.ETags[0], Size: p.Size})
		}
	}
	sort.Slice(result.Parts, func(i, j int) bool { return result.Parts[i].PartNumber < result.Parts[j].PartNumber })
	if len(result.Parts) > result.MaxParts {
		result.IsTruncated = true
		result.Parts = result.Parts[:result.MaxParts]
		result.NextPartNumberMarker = result.Parts[len(result.Parts)-1].PartNumber
	}
	h.sendXMLResponse(w, http.StatusOK, result)
}

func (h *S3Handler) completeReplicaUpload(w http.ResponseWriter, r *http.Request, virtual, key, id string, state *replicaMultipartState) {
	var req CompleteMultipartUpload
	if err := xml.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&req); err != nil || len(req.Parts) == 0 {
		h.sendS3Error(w, "MalformedXML", "Invalid multipart completion", key)
		return
	}
	var size int64
	last := 0
	for _, p := range req.Parts {
		if p.PartNumber <= last {
			h.sendS3Error(w, "InvalidPartOrder", "Parts must be in ascending order", key)
			return
		}
		saved, ok := state.Parts[p.PartNumber]
		if !ok || strings.Trim(p.ETag, `"`) != strings.Trim(saved.ETags[0], `"`) {
			h.sendS3Error(w, "InvalidPart", "Invalid part number or ETag", key)
			return
		}
		size += saved.Size
		last = p.PartNumber
	}
	release, err := h.reserveReplicaSpace(state.Targets, size)
	if err != nil {
		h.replicaTargetError(w, key, err)
		return
	}
	defer release()
	state.Closing = true
	if err := h.saveReplicaMultipart(id, state); err != nil {
		h.sendS3Error(w, "InternalError", "Failed to finalize multipart session", key)
		return
	}
	for i, t := range state.Targets {
		b, ok := h.bucketManager.GetBucket(t.Bucket)
		if !ok || b.Client == nil || !b.CanStoreReplica(size) {
			h.failReplicaMultipart(w, key, id, state, errors.New("missing multipart target"))
			return
		}
		parts := make([]types.CompletedPart, len(req.Parts))
		for j, p := range req.Parts {
			parts[j] = types.CompletedPart{
				PartNumber: aws.Int32(int32(p.PartNumber)),
				ETag:       aws.String(state.Parts[p.PartNumber].ETags[i]),
			}
		}
		h.recordBackendOperation(b, bucket.OperationTypeA)
		out, err := b.Client.CompleteMultipartUpload(r.Context(), &s3.CompleteMultipartUploadInput{
			Bucket:          aws.String(t.Bucket),
			Key:             aws.String(t.Key),
			UploadId:        aws.String(state.IDs[i]),
			MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
		})
		if err != nil {
			h.failReplicaMultipart(w, key, id, state, err)
			return
		}
		if aws.ToString(out.ETag) == "" {
			h.failReplicaMultipart(w, key, id, state, errors.New("missing completed ETag"))
			return
		}
		state.Targets[i].ETag = *out.ETag
		state.Targets[i].Size = size
	}
	obj := storage.Object{Size: size, ETag: state.Targets[0].ETag, ContentType: state.ContentType, Metadata: state.Metadata}
	if err := h.publishReplicas(virtual, key, state.Targets, obj, id); err != nil {
		h.failReplicaMultipart(w, key, id, state, err)
		return
	}
	h.sendXMLResponse(w, http.StatusOK, CompleteMultipartUploadResult{
		Xmlns:    "http://s3.amazonaws.com/doc/2006-03-01/",
		Location: "/" + virtual + "/" + key,
		Bucket:   virtual,
		Key:      key,
		ETag:     obj.ETag,
	})
}

func (h *S3Handler) failReplicaMultipart(w http.ResponseWriter, key, id string, state *replicaMultipartState, cause error) {
	log.Printf("Replica multipart upload %s failed: %v", id, cause)
	if err := h.abortReplicaUpload(id, state); err != nil {
		log.Printf("Failed to clean up replica multipart upload %s: %v", id, err)
	}
	h.sendS3Error(w, "InternalError", "Failed to write all multipart replicas", key)
}

func (h *S3Handler) abortReplicaUpload(id string, state *replicaMultipartState) error {
	state.Closing = true
	saveErr := h.saveReplicaMultipart(id, state)
	var failures []error
	for i, t := range state.Targets {
		if state.IDs[i] == "" || t.ETag != "" {
			continue
		}
		b, ok := h.bucketManager.GetBucket(t.Bucket)
		if !ok || b.IsVirtual() || b.Client == nil {
			failures = append(failures, fmt.Errorf("missing multipart target %s", t.Bucket))
			continue
		}
		h.recordBackendOperation(b, bucket.OperationTypeA)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, err := b.Client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
			Bucket:   aws.String(t.Bucket),
			Key:      aws.String(t.Key),
			UploadId: aws.String(state.IDs[i]),
		})
		cancel()
		if err != nil {
			if api, ok := getAPIError(err); !ok || api.ErrorCode() != "NoSuchUpload" {
				failures = append(failures, err)
			}
		}
	}
	// Completed or ambiguously completed targets cannot be removed by Abort.
	// Only the unpublished generation is eligible for deletion.
	h.discardReplicas(state.Targets)
	if len(failures) > 0 {
		return errors.Join(append(failures, saveErr)...)
	}
	return h.storage.UpdateUploadSession(id, 0, "aborted")
}

func (h *S3Handler) abortExpiredReplicaUpload(session *storage.UploadSession) error {
	id := session.UploadID
	defer h.lockReplica(id)()
	// A concurrent completion may have published this generation after the
	// cleaner took its snapshot. Never discard such a generation.
	current, err := h.storage.GetUploadSession(id)
	if err != nil {
		return err
	}
	if current.Status != "pending" || !current.IsExpired() {
		return nil
	}
	state, err := h.loadReplicaMultipart(current)
	if err != nil {
		return err
	}
	return h.abortReplicaUpload(id, state)
}
