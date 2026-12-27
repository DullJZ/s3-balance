package api

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/DullJZ/s3-balance/internal/bucket"
	"github.com/DullJZ/s3-balance/internal/storage"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func (h *S3Handler) discardReplicas(targets []storage.Replica) {
	if len(targets) == 0 {
		return
	}
	if err := h.storage.DiscardReplicas(targets[0].Key); err != nil {
		log.Printf("Failed to queue unfinished generation for cleanup: %v", err)
		return
	}
	h.tryReplicaCleanup()
}

// The metadata transaction has already retired these copies. Do not hold the
// client request open indefinitely if a backend is offline.
func (h *S3Handler) tryReplicaCleanup() {
	if !h.storage.ReplicaSchemaReady() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	h.cleanReplicas(ctx)
}

func (h *S3Handler) cleanReplicas(ctx context.Context) {
	if !h.replication.cleanup.TryLock() {
		return
	}
	defer h.replication.cleanup.Unlock()
	jobs, err := h.storage.PendingReplicaCleanup(64)
	if err != nil {
		log.Printf("Cannot list retired replicas: %v", err)
		return
	}
	for _, job := range jobs {
		if ctx.Err() != nil {
			return
		}
		if err := h.cleanReplica(ctx, job); err != nil {
			log.Printf("Replica cleanup deferred for job %d on %s: %v", job.ID, job.Bucket, err)
			if err := h.storage.DeferReplicaCleanup(job); err != nil {
				log.Printf("Cannot defer replica cleanup: %v", err)
			}
		}
	}
}

func (h *S3Handler) cleanReplica(ctx context.Context, job storage.Replica) error {
	if job.Generation == nil {
		// Unlike random generation keys, legacy physical keys may be reused.
		defer h.lockLegacyObject(job.Key)()
	}
	ok, err := h.storage.ReplicaCleanupAllowed(job)
	if err != nil || !ok {
		return err
	}
	target, ok := h.bucketManager.GetBucket(job.Bucket)
	if !ok || target.IsVirtual() || target.Client == nil {
		return fmt.Errorf("backend unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	h.recordBackendOperation(target, bucket.OperationTypeA)
	if _, err := target.Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(job.Bucket), Key: aws.String(job.Key)}); err != nil {
		return err
	}
	if err := h.storage.FinishReplicaCleanup(job); err != nil {
		return err
	}
	if job.Size > 0 {
		target.UpdateUsedSize(-min(job.Size, max(0, target.GetUsedSize())))
	}
	return nil
}

// StartReplicaMaintenance performs exclusive startup recovery before requests
// arrive. The returned function stops the worker and waits for it to exit.
func (h *S3Handler) StartReplicaMaintenance(parent context.Context) (func(), error) {
	if !h.storage.ReplicaSchemaReady() {
		for _, b := range h.bucketManager.GetVirtualBuckets() {
			if b.Config.Replication != nil {
				return nil, fmt.Errorf("replication requires database migration")
			}
		}
		return func() {}, nil
	}
	if err := h.storage.RecoverStagedReplicas(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			sessions, err := h.storage.ExpiredReplicaUploads()
			if err != nil {
				log.Printf("Cannot list expired replicated uploads: %v", err)
			}
			for _, session := range sessions {
				if ctx.Err() != nil {
					return
				}
				if err := h.abortExpiredReplicaUpload(session); err != nil {
					log.Printf("Failed to abort expired replicated upload: %v", err)
				}
			}
			h.cleanReplicas(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() { cancel(); <-done }, nil
}
