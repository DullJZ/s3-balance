package storage

import "gorm.io/gorm/clause"

// ReplicaStats describes mapped objects and their registered copies, not backend health.
// Cleanup and staging are global queues and remain zero for individual buckets.
type ReplicaStats struct {
	LogicalObjects       int64 `json:"logical_objects"`
	LogicalBytes         int64 `json:"logical_bytes"`
	PhysicalObjects      int64 `json:"physical_objects"`
	PhysicalBytes        int64 `json:"physical_bytes"`
	ReplicatedObjects    int64 `json:"replicated_objects"`
	LegacyObjects        int64 `json:"legacy_objects"`
	ReadyCopies          int64 `json:"ready_copies"`
	CompleteObjects      int64 `json:"complete_objects"`
	PendingCleanup       int64 `json:"pending_cleanup"`
	StagedCopies         int64 `json:"staged_copies"`
	ReplicaOverheadBytes int64 `json:"replica_overhead_bytes"`
}

// ReplicaStats returns global totals for an empty virtual bucket name. Shared
// targets count once globally, even when mapped by different virtual buckets.
func (s *Service) ReplicaStats(virtual string) (ReplicaStats, error) {
	buckets, err := s.replicaStats(virtual, virtual == "")
	if err != nil {
		return ReplicaStats{}, err
	}
	stats := buckets[virtual]
	if virtual == "" && s.hasReplicas {
		if err := obsoleteJobs(s.db).Count(&stats.PendingCleanup).Error; err != nil {
			return ReplicaStats{}, err
		}
		if err := s.db.Model(&Replica{}).Where("state = ?", staged).Count(&stats.StagedCopies).Error; err != nil {
			return ReplicaStats{}, err
		}
	}
	return stats, nil
}

// PendingReplicaCount counts jobs eligible for cleanup without loading all objects.
func (s *Service) PendingReplicaCount() (int64, error) {
	if !s.hasReplicas {
		return 0, nil
	}
	var count int64
	err := obsoleteJobs(s.db).Count(&count).Error
	return count, err
}

// AllBucketReplicaStats returns totals for each bucket with active mappings.
func (s *Service) AllBucketReplicaStats() (map[string]ReplicaStats, error) {
	return s.replicaStats("", false)
}

func (s *Service) replicaStats(virtual string, global bool) (map[string]ReplicaStats, error) {
	scope := "m.virtual_bucket_name"
	if global {
		scope = "''"
	}
	key := func(table string) clause.Column { return clause.Column{Table: table, Name: "key"} }
	// Legacy object tables have no unique bucket/key index. Collapse active
	// registrations before joining so duplicate rows cannot multiply aliases.
	objects := s.db.Model(&Object{}).Select("bucket_name, ? AS object_key, MAX(size) AS size", key("objects")).
		Group("bucket_name, object_key")
	mapped := s.db.Table("virtual_bucket_mappings AS m").
		Joins("JOIN (?) AS o ON o.bucket_name = m.real_bucket_name AND o.object_key = m.real_object_key", objects)
	if virtual != "" {
		mapped = mapped.Where("m.virtual_bucket_name = ?", virtual)
	}
	fields := scope + ` AS scope_name, m.virtual_bucket_name, m.object_key, o.size AS logical_size, `
	if s.hasReplicas {
		// Only position zero owns a generation. Keep missing/non-ready members
		// in the join to detect incomplete sets, but never bill them as backups.
		mapped = mapped.Joins(`LEFT JOIN replicas AS p ON p.bucket = m.real_bucket_name
			AND p.generation = m.real_object_key AND p.position = 0 AND ? = m.real_object_key`, key("p")).
			Joins("LEFT JOIN replicas AS r ON r.generation = p.generation AND p.state = ?", ready).
			Joins(`LEFT JOIN (?) AS b ON r.state = ? AND b.bucket_name = r.bucket
				AND b.object_key = ?`, objects, ready, key("r")).
			Select(fields + `CASE WHEN p.id IS NULL THEN 0 ELSE 1 END AS has_generation,
				CASE WHEN b.bucket_name IS NULL THEN 0 ELSE 1 END AS is_ready,
				COALESCE(b.bucket_name, o.bucket_name) AS target_bucket,
				COALESCE(b.object_key, m.real_object_key) AS target_key,
				COALESCE(b.size, o.size) AS target_size,
				CASE WHEN r.position > 0 THEN b.size ELSE 0 END AS overhead`)
	} else {
		mapped = mapped.Select(fields + `0 AS has_generation, 0 AS is_ready,
			o.bucket_name AS target_bucket, m.real_object_key AS target_key, o.size AS target_size, 0 AS overhead`)
	}

	// Group by tuples rather than concatenating keys or summing distinct sizes.
	logical := s.db.Table("(?) AS members", mapped).
		Select(`scope_name, MAX(logical_size) AS logical_size, MAX(has_generation) AS replicated,
			MIN(is_ready) AS complete`).Group("scope_name, virtual_bucket_name, object_key")
	type row struct {
		ScopeName string
		ReplicaStats
	}
	var counts []row
	if err := s.db.Table("(?) AS logical_keys", logical).
		Select(`scope_name, COUNT(*) AS logical_objects, SUM(logical_size) AS logical_bytes,
			SUM(replicated) AS replicated_objects, SUM(complete) AS complete_objects`).
		Group("scope_name").Scan(&counts).Error; err != nil {
		return nil, err
	}
	result := make(map[string]ReplicaStats, len(counts))
	for _, c := range counts {
		c.LegacyObjects = c.LogicalObjects - c.ReplicatedObjects
		result[c.ScopeName] = c.ReplicaStats
	}

	physical := s.db.Table("(?) AS members", mapped).
		Select(`scope_name, MAX(target_size) AS target_size, MAX(is_ready) AS is_ready,
			MAX(overhead) AS overhead`).Group("scope_name, target_bucket, target_key")
	var copies []row
	if err := s.db.Table("(?) AS targets", physical).
		Select(`scope_name, COUNT(*) AS physical_objects, SUM(target_size) AS physical_bytes,
			SUM(is_ready) AS ready_copies, SUM(overhead) AS replica_overhead_bytes`).
		Group("scope_name").Scan(&copies).Error; err != nil {
		return nil, err
	}
	for _, c := range copies {
		stats := result[c.ScopeName]
		stats.PhysicalObjects, stats.PhysicalBytes = c.PhysicalObjects, c.PhysicalBytes
		stats.ReadyCopies, stats.ReplicaOverheadBytes = c.ReadyCopies, c.ReplicaOverheadBytes
		result[c.ScopeName] = stats
	}
	return result, nil
}
