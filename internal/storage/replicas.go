package storage

import (
	"database/sql"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	ReplicaPrefix = ".s3-balance/replicas/"
	staged        = "staged"
	ready         = "ready"
	cleanup       = "cleanup"
)

// Replica is both a physical generation member and its durable cleanup job.
// A nil Generation identifies a retired legacy key, which can be reused.
type Replica struct {
	ID          uint    `gorm:"primaryKey"`
	Bucket      string  `gorm:"size:255;not null;uniqueIndex:idx_replica_target"`
	Key         string  `gorm:"size:512;not null;uniqueIndex:idx_replica_target"`
	ETag        string  `gorm:"size:128"`
	Size        int64   `gorm:"not null"`
	Generation  *string `gorm:"size:512;uniqueIndex:idx_replica_order"`
	Position    int     `gorm:"not null;uniqueIndex:idx_replica_order"`
	State       string  `gorm:"size:16;not null;index"`
	LastAttempt int64   `gorm:"not null;default:0"`
}

func (s *Service) ReplicaSchemaReady() bool { return s.hasReplicas && s.hasReplicaData }

func (s *Service) StageReplicas(targets []Replica) error {
	if len(targets) == 0 || targets[0].Key == "" {
		return fmt.Errorf("missing replica generation")
	}
	key := targets[0].Key
	rows := make([]Replica, len(targets))
	for i, t := range targets {
		if t.Bucket == "" || t.Key != key {
			return fmt.Errorf("invalid replica target %d", i)
		}
		rows[i] = Replica{Bucket: t.Bucket, Key: key, Generation: &key, Position: i, State: staged}
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&rows).Error; err != nil {
			return err
		}
		return checkGenerationFree(tx, key)
	})
}

func checkGenerationFree(tx *gorm.DB, key string) error {
	var n int64
	if err := tx.Model(&Object{}).Where(map[string]any{"key": key}).Count(&n).Error; err != nil {
		return err
	}
	if n != 0 {
		return fmt.Errorf("generation already has object metadata")
	}
	if err := tx.Model(&VirtualBucketMapping{}).Where("real_object_key = ?", key).Count(&n).Error; err != nil {
		return err
	}
	if n != 0 {
		return fmt.Errorf("generation already mapped")
	}
	return nil
}

func (s *Service) ReadyReplicas(primaryBucket, primaryKey string) ([]Replica, error) {
	if !s.hasReplicas {
		return nil, nil
	}
	return readyReplicas(s.db, primaryBucket, primaryKey)
}

func readyReplicas(tx *gorm.DB, bucket, key string) ([]Replica, error) {
	var rows []Replica
	if err := tx.Where("generation = ? AND state = ?", key, ready).Order("position ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 || rows[0].Bucket != bucket || rows[0].Position != 0 {
		return nil, nil
	}
	return rows, nil
}

// PublishReplicas switches the mapping, all metadata and optional multipart
// session together. Serializable isolation also protects absent logical keys.
func (s *Service) PublishReplicas(virtual, key string, targets []Replica, obj Object, uploadID string) error {
	if virtual == "" || key == "" || len(targets) == 0 || obj.Size < 0 {
		return fmt.Errorf("invalid replica publication")
	}
	primary := targets[0]
	var retired []Replica
	err := s.db.Transaction(func(tx *gorm.DB) error {
		old, err := detachMapping(tx, virtual, key)
		if err != nil {
			return err
		}
		var rows []Replica
		if err := tx.Where("generation = ?", primary.Key).Order("position ASC").Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) != len(targets) {
			return fmt.Errorf("replica set differs from staged generation")
		}
		if err := checkGenerationFree(tx, primary.Key); err != nil {
			return err
		}
		if old != nil {
			retired, err = s.retireTarget(tx, old, nil)
			if err != nil {
				return err
			}
		}
		for i, t := range targets {
			r := rows[i]
			if r.State != staged || r.Position != i || r.Bucket != t.Bucket || r.Key != t.Key {
				return fmt.Errorf("replica %d does not match staged target", i)
			}
			etag := t.ETag
			if etag == "" {
				etag = obj.ETag
			}
			result := tx.Model(&r).Where("state = ?", staged).Updates(map[string]any{"state": ready, "size": obj.Size, "e_tag": etag})
			if err := requireOne(result); err != nil {
				return err
			}
			if err := tx.Create(&Object{BucketName: t.Bucket, Key: t.Key, Size: obj.Size, ContentType: obj.ContentType, Metadata: obj.Metadata, ETag: etag}).Error; err != nil {
				return err
			}
		}
		if uploadID != "" {
			q := tx.Model(&UploadSession{}).Where(map[string]any{"upload_id": uploadID, "status": "pending", "virtual_bucket_name": virtual, "key": key, "bucket_name": primary.Bucket})
			if err := requireOne(q.Updates(map[string]any{"status": "completed", "size": obj.Size})); err != nil {
				return err
			}
		}
		return tx.Create(&VirtualBucketMapping{VirtualBucketName: virtual, ObjectKey: key, RealBucketName: primary.Bucket, RealObjectKey: primary.Key}).Error
	}, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err == nil {
		s.refreshReplicaStats(append(retired, targets...))
	}
	return err
}

func requireOne(result *gorm.DB) error {
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func (s *Service) refreshReplicaStats(rows []Replica) {
	seen := make(map[string]bool)
	for _, r := range rows {
		if !seen[r.Bucket] {
			_ = s.updateBucketStats(r.Bucket)
			seen[r.Bucket] = true
		}
	}
}

// retireTarget runs only after the last mapping is detached. A replacement
// queues even legacy objects; explicit legacy DELETE retains its callback.
func (s *Service) retireTarget(tx *gorm.DB, old *VirtualBucketMapping, deleteLegacy func(string, string) error) ([]Replica, error) {
	bucket, key := old.RealBucketName, old.RealObjectKey
	var rows []Replica
	if s.hasReplicas {
		var err error
		rows, err = readyReplicas(tx, bucket, key)
		if err != nil {
			return nil, err
		}
	}
	if len(rows) > 0 {
		result := tx.Model(&Replica{}).Where("generation = ? AND state = ?", key, ready).Update("state", cleanup)
		if result.Error != nil {
			return nil, result.Error
		}
		if result.RowsAffected != int64(len(rows)) {
			return nil, fmt.Errorf("generation changed during retirement")
		}
	} else {
		r := Replica{Bucket: bucket, Key: key, State: cleanup}
		if deleteLegacy == nil {
			var obj Object
			if err := tx.Where(map[string]any{"bucket_name": bucket, "key": key}).Limit(1).Find(&obj).Error; err != nil {
				return nil, err
			}
			r.Size, r.ETag = obj.Size, obj.ETag
			if err := tx.Create(&r).Error; err != nil {
				return nil, err
			}
		}
		rows = []Replica{r}
	}
	for _, r := range rows {
		if err := tx.Where(map[string]any{"bucket_name": r.Bucket, "key": r.Key}).Delete(&Object{}).Error; err != nil {
			return nil, err
		}
	}
	if rows[0].Generation == nil && deleteLegacy != nil {
		return rows, deleteLegacy(bucket, key)
	}
	return rows, nil
}

func (s *Service) DiscardReplicas(generationKey string) error {
	return s.db.Model(&Replica{}).Where("generation = ? AND state = ?", generationKey, staged).Update("state", cleanup).Error
}

func cleanupJob(db *gorm.DB, r Replica) *gorm.DB {
	return db.Model(&Replica{}).Where(map[string]any{"id": r.ID, "bucket": r.Bucket, "key": r.Key, "state": cleanup})
}

func (s *Service) FinishReplicaCleanup(target Replica) error {
	return requireOne(cleanupJob(s.db, target).Delete(&Replica{}))
}

// obsoleteJobs excludes targets that have been reused since retirement.
func obsoleteJobs(tx *gorm.DB) *gorm.DB {
	key := clause.Column{Table: "replicas", Name: "key"}
	mappings := tx.Model(&VirtualBucketMapping{}).Select("1").Where("real_bucket_name = replicas.bucket AND real_object_key = ?", key)
	objects := tx.Model(&Object{}).Select("1").Where("objects.bucket_name = replicas.bucket AND ? = ?", clause.Column{Table: "objects", Name: "key"}, key)
	return tx.Model(&Replica{}).Where("state = ? AND NOT EXISTS (?) AND NOT EXISTS (?)", cleanup, mappings, objects)
}

func (s *Service) PendingReplicaCleanup(limit int) ([]Replica, error) {
	var rows []Replica
	if !s.hasReplicas {
		return nil, nil
	}
	err := obsoleteJobs(s.db).Order("last_attempt ASC, id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

// ReplicaCleanupAllowed must be rechecked under the legacy writer's lock
// immediately before backend deletion. A stale job never authorizes a new ID.
func (s *Service) ReplicaCleanupAllowed(target Replica) (bool, error) {
	var n int64
	err := cleanupJob(obsoleteJobs(s.db), target).Count(&n).Error
	return n == 1, err
}

// Reusing a legacy location invalidates its old job, including snapshots
// already handed to a cleanup worker. A future retirement gets a fresh ID.
func (s *Service) withLegacyTarget(bucket, key string, write func(*gorm.DB) error) error {
	if !s.hasReplicas || key == "" {
		return write(s.db)
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where(map[string]any{"bucket": bucket, "key": key, "state": cleanup, "generation": nil}).Delete(&Replica{}).Error; err != nil {
			return err
		}
		return write(tx)
	})
}

// DeferReplicaCleanup moves failed work behind older or unattempted jobs.
func (s *Service) DeferReplicaCleanup(target Replica) error {
	return requireOne(cleanupJob(s.db, target).Update("last_attempt", time.Now().UnixNano()))
}
