package api

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/DullJZ/s3-balance/internal/bucket"
	"github.com/DullJZ/s3-balance/internal/storage"
	"github.com/gorilla/mux"
)

type replicationTargetResponse struct {
	Name          string `json:"name"`
	Available     bool   `json:"available"`
	Writable      bool   `json:"writable"`
	AvailableSize int64  `json:"available_size"`
}

type replicationPolicyResponse struct {
	Primary       string                      `json:"primary"`
	Backups       []string                    `json:"backups"`
	Status        string                      `json:"status"`
	AvailableSize int64                       `json:"available_size"`
	Targets       []replicationTargetResponse `json:"targets"`
}

// Policy health describes configured destinations, not a probe of every stored object.
func (h *AdminHandler) replicationPolicy(b *bucket.BucketInfo) *replicationPolicyResponse {
	policy := b.Config.Replication
	if policy == nil {
		return nil
	}
	out := &replicationPolicyResponse{Primary: policy.Primary, Backups: policy.Backups, Status: "healthy", AvailableSize: -1}
	available := 0
	for _, name := range append([]string{policy.Primary}, policy.Backups...) {
		target := replicationTargetResponse{Name: name}
		if real, ok := h.bucketManager.GetBucket(name); ok && !real.IsVirtual() {
			target.Available = real.IsAvailable()
			target.Writable = real.CanStoreReplica(0)
			target.AvailableSize = -1
			if real.Config.MaxSizeBytes > 0 {
				target.AvailableSize = max(0, real.GetAvailableSpace())
			}
		}
		if target.Available {
			available++
		}
		if !target.Writable {
			out.Status = "limited"
			out.AvailableSize = 0
		}
		if target.AvailableSize >= 0 && (out.AvailableSize < 0 || target.AvailableSize < out.AvailableSize) {
			out.AvailableSize = target.AvailableSize
		}
		out.Targets = append(out.Targets, target)
	}
	if available == 0 {
		out.Status = "unavailable"
	} else if available < len(out.Targets) {
		out.Status = "degraded"
	}
	return out
}

func replicaStatsError(w http.ResponseWriter, err error) {
	log.Printf("Cannot query replica statistics: %v", err)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	json.NewEncoder(w).Encode(map[string]string{"error": "replication statistics unavailable"})
}

func (h *AdminHandler) GetBucketReplication(w http.ResponseWriter, r *http.Request) {
	name := mux.Vars(r)["name"]
	b, ok := h.bucketManager.GetBucket(name)
	if !ok || !b.IsVirtual() {
		http.Error(w, `{"error":"virtual bucket not found"}`, http.StatusNotFound)
		return
	}
	stats, err := h.storage.ReplicaStats(name)
	if err != nil {
		replicaStatsError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"name": name, "replication": h.replicationPolicy(b), "replica_stats": stats})
}

func (h *AdminHandler) GetReplicationStats(w http.ResponseWriter, r *http.Request) {
	stats, err := h.storage.ReplicaStats("")
	if err != nil {
		replicaStatsError(w, err)
		return
	}
	response := struct {
		storage.ReplicaStats
		ReplicatedBuckets int `json:"replicated_buckets"`
		DegradedBuckets   int `json:"degraded_buckets"`
	}{ReplicaStats: stats}
	for _, b := range h.bucketManager.GetVirtualBuckets() {
		if policy := h.replicationPolicy(b); policy != nil {
			response.ReplicatedBuckets++
			if policy.Status != "healthy" {
				response.DegradedBuckets++
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

func (h *AdminHandler) GetReplicaCleanup(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			http.Error(w, `{"error":"limit must be 1..100"}`, http.StatusBadRequest)
			return
		}
		limit = n
	}
	type item struct {
		ID          uint       `json:"id"`
		Bucket      string     `json:"bucket"`
		Size        int64      `json:"size"`
		LastAttempt *time.Time `json:"last_attempt"`
	}
	items := make([]item, 0, limit)
	total, err := h.storage.PendingReplicaCount()
	if err != nil {
		replicaStatsError(w, err)
		return
	}
	if total > 0 {
		jobs, err := h.storage.PendingReplicaCleanup(limit)
		if err != nil {
			replicaStatsError(w, err)
			return
		}
		for _, job := range jobs {
			row := item{ID: job.ID, Bucket: job.Bucket, Size: job.Size}
			if job.LastAttempt != 0 {
				stamp := time.Unix(0, job.LastAttempt).UTC()
				row.LastAttempt = &stamp
			}
			items = append(items, row)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"total": total, "items": items})
}
