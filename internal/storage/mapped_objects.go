package storage

import (
	"database/sql"
	"fmt"

	"gorm.io/gorm"
)

// detachMapping returns the old physical target only when its last reference is gone.
func detachMapping(tx *gorm.DB, virtualBucketName, objectKey string) (*VirtualBucketMapping, error) {
	var mappings []VirtualBucketMapping
	query := "virtual_bucket_name = ? AND object_key = ?"
	if tx.Dialector.Name() == "sqlite" {
		// Acquire the write lock before reading. A deferred read transaction
		// otherwise cannot upgrade if an access log commits in the meantime.
		if err := tx.Model(&VirtualBucketMapping{}).Where(query, virtualBucketName, objectKey).
			UpdateColumn("object_key", gorm.Expr("object_key")).Error; err != nil {
			return nil, err
		}
	}
	if err := tx.Where(query, virtualBucketName, objectKey).Find(&mappings).Error; err != nil {
		return nil, err
	}
	if len(mappings) == 0 {
		return nil, nil
	}
	target := mappings[0]
	for _, mapping := range mappings[1:] {
		if mapping.RealBucketName != target.RealBucketName || mapping.RealObjectKey != target.RealObjectKey {
			return nil, fmt.Errorf("conflicting mappings for %s/%s", virtualBucketName, objectKey)
		}
	}
	if err := tx.Where(query, virtualBucketName, objectKey).Delete(&VirtualBucketMapping{}).Error; err != nil {
		return nil, err
	}
	var remaining int64
	if err := tx.Model(&VirtualBucketMapping{}).
		Where("real_bucket_name = ? AND real_object_key = ?", target.RealBucketName, target.RealObjectKey).
		Count(&remaining).Error; err != nil {
		return nil, err
	}
	if remaining > 0 {
		return nil, nil
	}
	return &target, nil
}

// DeleteMappedObject queues replica cleanup atomically with removing the last
// mapping. Legacy objects keep synchronous deletion and rollback on failure.
func (s *Service) DeleteMappedObject(virtualBucketName, objectKey string, deletePhysical func(realBucket, realKey string) error) error {
	var retired []Replica
	err := s.db.Transaction(func(tx *gorm.DB) error {
		target, err := detachMapping(tx, virtualBucketName, objectKey)
		if err != nil || target == nil {
			return err
		}
		retired, err = s.retireTarget(tx, target, deletePhysical)
		return err
	}, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err == nil {
		s.refreshReplicaStats(retired)
	}
	return err
}

// ListMappedObjects returns metadata only for objects present in the exact
// mapped physical bucket. Bucket-level placeholder mappings are not objects.
func (s *Service) ListMappedObjects(virtualBucketName string) ([]*Object, error) {
	var rows []struct {
		Object
		MappedKey string
	}
	if err := s.db.Model(&Object{}).
		Select("objects.*, mappings.object_key AS mapped_key").
		Joins("JOIN virtual_bucket_mappings AS mappings ON mappings.real_bucket_name = objects.bucket_name AND mappings.real_object_key = objects.key").
		Where("mappings.virtual_bucket_name = ? AND mappings.object_key <> ''", virtualBucketName).
		Order("mappings.id ASC, objects.id ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to get objects for virtual bucket: %w", err)
	}
	objects := make([]*Object, 0, len(rows))
	for i := range rows {
		rows[i].Object.Key = rows[i].MappedKey
		objects = append(objects, &rows[i].Object)
	}
	return objects, nil
}
